package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	watchHistoryProgressFlushInterval = 20 * time.Second
	watchHistorySeekFlushDeltaTicks   = 25 * embyTicksPerSecond
	watchHistoryMaxRowsPerUser        = 2000
	watchHistoryRewriteBodyLimit      = 4 << 20 // 4 MiB max JSON body rewritten
	watchHistoryAutoPlayedRatioNum    = 90
	watchHistoryAutoPlayedRatioDen    = 100
	watchHistoryMaxBatchIDs           = 40
	watchHistoryMaxTrackedKeys        = 4096
	watchHistoryMaxCrossResolve       = 8
	watchHistoryResolveConcurrency    = 3
	watchHistoryResolveTimeout        = 4 * time.Second
	watchSiteMapMissTTL               = 15 * time.Minute
)

var watchHistoryWriteMu sync.Mutex

const shareWatchHistoryV2SchemaSQL = `
CREATE TABLE IF NOT EXISTS share_watch_history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	share_user_id INTEGER NOT NULL REFERENCES share_users(id) ON DELETE CASCADE,
	media_key TEXT NOT NULL,
	series_key TEXT NOT NULL DEFAULT '',
	site_id INTEGER NOT NULL DEFAULT 0,
	site_name TEXT NOT NULL DEFAULT '',
	item_id TEXT NOT NULL DEFAULT '',
	item_type TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	series_id TEXT NOT NULL DEFAULT '',
	series_name TEXT NOT NULL DEFAULT '',
	season_number INTEGER NOT NULL DEFAULT 0,
	episode_number INTEGER NOT NULL DEFAULT 0,
	production_year INTEGER NOT NULL DEFAULT 0,
	tmdb_id TEXT NOT NULL DEFAULT '',
	imdb_id TEXT NOT NULL DEFAULT '',
	series_tmdb_id TEXT NOT NULL DEFAULT '',
	series_imdb_id TEXT NOT NULL DEFAULT '',
	position_ticks INTEGER NOT NULL DEFAULT 0,
	runtime_ticks INTEGER NOT NULL DEFAULT 0,
	played INTEGER NOT NULL DEFAULT 0,
	play_count INTEGER NOT NULL DEFAULT 0,
	watched_seconds INTEGER NOT NULL DEFAULT 0,
	next_item_id TEXT NOT NULL DEFAULT '',
	last_played_at_ms INTEGER NOT NULL DEFAULT 0,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(share_user_id, media_key)
);
CREATE INDEX IF NOT EXISTS idx_share_watch_history_user_recent
	ON share_watch_history(share_user_id, last_played_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_share_watch_history_user_resume
	ON share_watch_history(share_user_id, played, last_played_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_share_watch_history_user_series
	ON share_watch_history(share_user_id, series_key, last_played_at_ms DESC);

CREATE TABLE IF NOT EXISTS share_watch_site_map (
	site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	media_key TEXT NOT NULL,
	item_id TEXT NOT NULL DEFAULT '',
	checked_at_ms INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(site_id, media_key)
);
CREATE INDEX IF NOT EXISTS idx_share_watch_site_map_item
	ON share_watch_site_map(site_id, item_id);
`

func ensureShareWatchHistorySchema(ctx context.Context, conn *sql.Conn) error {
	var tableExists int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='share_watch_history'`).Scan(&tableExists); err != nil {
		return err
	}
	if tableExists == 0 {
		_, err := conn.ExecContext(ctx, shareWatchHistoryV2SchemaSQL)
		return err
	}

	var hasMediaKey int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('share_watch_history') WHERE name='media_key'`).Scan(&hasMediaKey); err != nil {
		return err
	}
	if hasMediaKey > 0 {
		// Already on v2 unified schema; ensure site_map & indexes exist.
		_, err := conn.ExecContext(ctx, shareWatchHistoryV2SchemaSQL)
		return err
	}

	// Upgrade v1.13.0 per-site schema into v1.13.1 user-centric unified schema losslessly.
	type legacyRow struct {
		shareUserID, siteID                   int64
		siteName, itemID, itemType, title     string
		seriesID, seriesName                  string
		seasonNum, episodeNum                 int
		posTicks, runtimeTicks                int64
		played, playCount                     int
		watchedSec                            int64
		nextItemID                            string
		lastPlayedMS                          int64
	}
	rows, err := conn.QueryContext(ctx,
		`SELECT h.share_user_id, h.site_id, COALESCE(s.name, ''), h.item_id, h.item_type, h.title,
		        h.series_id, h.series_name, h.season_number, h.episode_number,
		        h.position_ticks, h.runtime_ticks, h.played, h.play_count, h.watched_seconds,
		        h.next_item_id, h.last_played_at_ms
		 FROM share_watch_history h
		 LEFT JOIN sites s ON s.id = h.site_id
		 ORDER BY h.last_played_at_ms ASC, h.id ASC`,
	)
	if err != nil {
		return err
	}
	var legacy []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(
			&r.shareUserID, &r.siteID, &r.siteName, &r.itemID, &r.itemType, &r.title,
			&r.seriesID, &r.seriesName, &r.seasonNum, &r.episodeNum,
			&r.posTicks, &r.runtimeTicks, &r.played, &r.playCount, &r.watchedSec,
			&r.nextItemID, &r.lastPlayedMS,
		); err != nil {
			rows.Close()
			return err
		}
		legacy = append(legacy, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if _, err := conn.ExecContext(ctx, `DROP TABLE IF EXISTS share_watch_history_v2`); err != nil {
		return err
	}
	createV2 := strings.Replace(shareWatchHistoryV2SchemaSQL, "CREATE TABLE IF NOT EXISTS share_watch_history (", "CREATE TABLE share_watch_history_v2 (", 1)
	// Strip index creation until after rename.
	if idx := strings.Index(createV2, "CREATE INDEX"); idx > 0 {
		createV2 = createV2[:idx]
	}
	if _, err := conn.ExecContext(ctx, createV2); err != nil {
		return err
	}

	nowMS := time.Now().UnixMilli()
	type mapEntry struct {
		siteID   int64
		mediaKey string
		itemID   string
	}
	var mapEntries []mapEntry

	for _, r := range legacy {
		seriesKey := buildCanonicalSeriesKey("", "", r.seriesName)
		mediaKey := buildCanonicalMediaKey(r.itemType, r.title, 0, "", "", "", "", r.seriesName, r.seasonNum, r.episodeNum, r.siteID, r.itemID)
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO share_watch_history_v2(
				share_user_id, media_key, series_key, site_id, site_name, item_id, item_type, title,
				series_id, series_name, season_number, episode_number,
				position_ticks, runtime_ticks, played, play_count, watched_seconds, next_item_id, last_played_at_ms
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(share_user_id, media_key) DO UPDATE SET
				site_id=CASE WHEN excluded.last_played_at_ms >= share_watch_history_v2.last_played_at_ms THEN excluded.site_id ELSE share_watch_history_v2.site_id END,
				site_name=CASE WHEN excluded.last_played_at_ms >= share_watch_history_v2.last_played_at_ms THEN excluded.site_name ELSE share_watch_history_v2.site_name END,
				item_id=CASE WHEN excluded.last_played_at_ms >= share_watch_history_v2.last_played_at_ms THEN excluded.item_id ELSE share_watch_history_v2.item_id END,
				position_ticks=CASE WHEN excluded.last_played_at_ms >= share_watch_history_v2.last_played_at_ms THEN excluded.position_ticks ELSE share_watch_history_v2.position_ticks END,
				runtime_ticks=MAX(share_watch_history_v2.runtime_ticks, excluded.runtime_ticks),
				played=CASE WHEN excluded.last_played_at_ms >= share_watch_history_v2.last_played_at_ms THEN excluded.played ELSE share_watch_history_v2.played END,
				play_count=MAX(share_watch_history_v2.play_count, excluded.play_count),
				watched_seconds=share_watch_history_v2.watched_seconds + excluded.watched_seconds,
				last_played_at_ms=MAX(share_watch_history_v2.last_played_at_ms, excluded.last_played_at_ms)`,
			r.shareUserID, mediaKey, seriesKey, r.siteID, r.siteName, r.itemID, r.itemType, r.title,
			r.seriesID, r.seriesName, r.seasonNum, r.episodeNum,
			r.posTicks, r.runtimeTicks, r.played, r.playCount, r.watchedSec, r.nextItemID, r.lastPlayedMS,
		); err != nil {
			return err
		}
		if r.siteID > 0 && r.itemID != "" {
			mapEntries = append(mapEntries, mapEntry{siteID: r.siteID, mediaKey: mediaKey, itemID: r.itemID})
			if seriesKey != "" && r.seriesID != "" {
				mapEntries = append(mapEntries, mapEntry{siteID: r.siteID, mediaKey: seriesKey, itemID: r.seriesID})
			}
		}
	}

	if _, err := conn.ExecContext(ctx, `DROP TABLE share_watch_history`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `ALTER TABLE share_watch_history_v2 RENAME TO share_watch_history`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, shareWatchHistoryV2SchemaSQL); err != nil {
		return err
	}
	for _, m := range mapEntries {
		_, _ = conn.ExecContext(ctx,
			`INSERT INTO share_watch_site_map(site_id, media_key, item_id, checked_at_ms) VALUES(?,?,?,?)
			 ON CONFLICT(site_id, media_key) DO UPDATE SET item_id=excluded.item_id, checked_at_ms=excluded.checked_at_ms`,
			m.siteID, m.mediaKey, m.itemID, nowMS,
		)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Canonical cross-server media identity helpers

func normalizeWatchKeyText(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func normalizeProviderID(raw string) string {
	return strings.TrimSpace(raw)
}

func extractProviderIDsFromMap(raw any) (tmdbID, imdbID string) {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return "", ""
	}
	for k, v := range m {
		strVal, _ := v.(string)
		strVal = strings.TrimSpace(strVal)
		if strVal == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "tmdb":
			if tmdbID == "" {
				tmdbID = strVal
			}
		case "imdb":
			if imdbID == "" {
				imdbID = strings.ToLower(strVal)
			}
		}
	}
	return tmdbID, imdbID
}

func tempWatchMediaKey(siteID int64, itemID string) string {
	return fmt.Sprintf("site:%d:item:%s", siteID, strings.TrimSpace(itemID))
}

func isTempWatchMediaKey(key string) bool {
	return strings.HasPrefix(key, "site:")
}

func buildCanonicalSeriesKey(seriesTMDB, seriesIMDB, seriesName string) string {
	if id := normalizeProviderID(seriesTMDB); id != "" {
		return "series:tmdb:" + id
	}
	if id := strings.ToLower(normalizeProviderID(seriesIMDB)); id != "" {
		return "series:imdb:" + id
	}
	if norm := normalizeWatchKeyText(seriesName); norm != "" {
		return "series:name:" + norm
	}
	return ""
}

func buildEpisodeMediaKey(seriesKey string, seasonNum, episodeNum int) string {
	if seriesKey == "" || episodeNum <= 0 {
		return ""
	}
	return fmt.Sprintf("ep:%s:s%de%d", seriesKey, max(0, seasonNum), episodeNum)
}

func buildCanonicalMediaKey(itemType, title string, year int, tmdbID, imdbID, seriesTMDB, seriesIMDB, seriesName string, seasonNum, episodeNum int, siteID int64, itemID string) string {
	typeLow := strings.ToLower(strings.TrimSpace(itemType))
	switch typeLow {
	case "episode":
		sKey := buildCanonicalSeriesKey(seriesTMDB, seriesIMDB, seriesName)
		if epKey := buildEpisodeMediaKey(sKey, seasonNum, episodeNum); epKey != "" {
			return epKey
		}
		if id := normalizeProviderID(tmdbID); id != "" {
			return "ep:tmdb:" + id
		}
		if id := strings.ToLower(normalizeProviderID(imdbID)); id != "" {
			return "ep:imdb:" + id
		}
		return tempWatchMediaKey(siteID, itemID)
	case "series":
		if sKey := buildCanonicalSeriesKey(firstNonEmptyString(tmdbID, seriesTMDB), firstNonEmptyString(imdbID, seriesIMDB), firstNonEmptyString(title, seriesName)); sKey != "" {
			return sKey
		}
		return tempWatchMediaKey(siteID, itemID)
	case "season":
		sKey := buildCanonicalSeriesKey(seriesTMDB, seriesIMDB, seriesName)
		sNum := seasonNum
		if sNum <= 0 {
			sNum = episodeNum
		}
		if sKey != "" && sNum > 0 {
			return fmt.Sprintf("season:%s:s%d", sKey, sNum)
		}
		return tempWatchMediaKey(siteID, itemID)
	case "boxset":
		if id := normalizeProviderID(tmdbID); id != "" {
			return "boxset:tmdb:" + id
		}
		if id := strings.ToLower(normalizeProviderID(imdbID)); id != "" {
			return "boxset:imdb:" + id
		}
		if norm := normalizeWatchKeyText(title); norm != "" {
			return "boxset:name:" + norm
		}
		return tempWatchMediaKey(siteID, itemID)
	}
	ns := "movie"
	if typeLow != "" && typeLow != "movie" {
		ns = typeLow
	}
	if id := normalizeProviderID(tmdbID); id != "" {
		return ns + ":tmdb:" + id
	}
	if id := strings.ToLower(normalizeProviderID(imdbID)); id != "" {
		return ns + ":imdb:" + id
	}
	if norm := normalizeWatchKeyText(title); norm != "" {
		if ns == "movie" && year > 1800 && year < 2200 {
			return fmt.Sprintf("movie:name:%s:%d", norm, year)
		}
		return ns + ":name:" + norm
	}
	return tempWatchMediaKey(siteID, itemID)
}

// ---------------------------------------------------------------------------
// Data DTOs

// ShareWatchHistoryItem represents one user's unified cross-server watch
// progress/history record for a movie or episode.
type ShareWatchHistoryItem struct {
	ID              int64   `json:"id"`
	ShareUserID     int64   `json:"share_user_id,omitempty"`
	MediaKey        string  `json:"media_key,omitempty"`
	SeriesKey       string  `json:"-"`
	SiteID          int64   `json:"site_id"`
	SiteName        string  `json:"site_name"`
	ItemID          string  `json:"item_id"`
	ItemType        string  `json:"item_type"`
	Title           string  `json:"title"`
	SeriesID        string  `json:"series_id,omitempty"`
	SeriesName      string  `json:"series_name,omitempty"`
	SeasonNumber    int     `json:"season_number,omitempty"`
	EpisodeNumber   int     `json:"episode_number,omitempty"`
	ProductionYear  int     `json:"production_year,omitempty"`
	TMDBID          string  `json:"tmdb_id,omitempty"`
	IMDBID          string  `json:"imdb_id,omitempty"`
	SeriesTMDBID    string  `json:"series_tmdb_id,omitempty"`
	SeriesIMDBID    string  `json:"series_imdb_id,omitempty"`
	PositionTicks   int64   `json:"position_ticks"`
	RuntimeTicks    int64   `json:"runtime_ticks"`
	ProgressPercent float64 `json:"progress_percent"`
	Played          bool    `json:"played"`
	PlayCount       int     `json:"play_count"`
	WatchedSeconds  int64   `json:"watched_seconds"`
	NextItemID      string  `json:"-"`
	LastPlayedAtMS  int64   `json:"last_played_at_ms"`
	LastPlayedAt    string  `json:"last_played_at,omitempty"`
}

type ShareWatchHistorySummary struct {
	TotalItems          int   `json:"total_items"`
	WatchingCount       int   `json:"watching_count"`
	PlayedCount         int   `json:"played_count"`
	TotalWatchedSeconds int64 `json:"total_watched_seconds"`
}

type ShareWatchHistorySiteOption struct {
	SiteID   int64  `json:"site_id"`
	SiteName string `json:"site_name"`
	Count    int    `json:"count"`
}

type ShareWatchHistoryResponse struct {
	Items               []ShareWatchHistoryItem       `json:"items"`
	Total               int                           `json:"total"`
	Summary             ShareWatchHistorySummary      `json:"summary"`
	Sites               []ShareWatchHistorySiteOption `json:"sites"`
	IsolateWatchHistory bool                          `json:"isolate_watch_history"`
}

type shareWatchHistoryFilter struct {
	SiteID int64
	Status string // "", "all", "watching", "played"
	Query  string
	Limit  int
	Offset int
}

func computeWatchProgressPercent(positionTicks, runtimeTicks int64, played bool) float64 {
	if played {
		return 100
	}
	if runtimeTicks <= 0 || positionTicks <= 0 {
		return 0
	}
	pct := float64(positionTicks) * 100.0 / float64(runtimeTicks)
	if pct > 100 {
		pct = 100
	}
	return float64(int(pct*10+0.5)) / 10
}

func watchPositionMeetsAutoPlayed(positionTicks, runtimeTicks int64) bool {
	if runtimeTicks <= 0 || positionTicks <= 0 {
		return false
	}
	return positionTicks*watchHistoryAutoPlayedRatioDen >= runtimeTicks*watchHistoryAutoPlayedRatioNum
}

// ---------------------------------------------------------------------------
// Database persistence (unified per-user watch history + per-site item_id map)

type watchProgressUpsert struct {
	ShareUserID    int64
	SiteID         int64
	SiteName       string
	ItemID         string
	PositionTicks  int64
	HasPosition    bool
	WatchedDelta   int64
	MarkStopped    bool
	LastPlayedAtMS int64
}

func (d *DB) lookupMediaKeyBySiteItem(siteID int64, itemID string) string {
	if d == nil || d.db == nil || siteID <= 0 || itemID == "" {
		return ""
	}
	var key string
	err := d.db.QueryRow(
		`SELECT media_key FROM share_watch_site_map WHERE site_id=? AND item_id=? ORDER BY checked_at_ms DESC LIMIT 1`,
		siteID, itemID,
	).Scan(&key)
	if err != nil {
		return ""
	}
	return key
}

type watchSiteMapEntry struct {
	MediaKey string
	ItemID   string
}

func (d *DB) batchUpsertShareWatchSiteMap(siteID int64, entries []watchSiteMapEntry, checkedAtMS int64) {
	if d == nil || d.db == nil || siteID <= 0 || len(entries) == 0 {
		return
	}
	if checkedAtMS <= 0 {
		checkedAtMS = time.Now().UnixMilli()
	}
	watchHistoryWriteMu.Lock()
	defer watchHistoryWriteMu.Unlock()
	tx, err := d.db.Begin()
	if err != nil {
		return
	}
	stmt, err := tx.Prepare(
		`INSERT INTO share_watch_site_map(site_id, media_key, item_id, checked_at_ms) VALUES(?,?,?,?)
		 ON CONFLICT(site_id, media_key) DO UPDATE SET item_id=excluded.item_id, checked_at_ms=excluded.checked_at_ms`,
	)
	if err != nil {
		_ = tx.Rollback()
		return
	}
	defer stmt.Close()
	for _, e := range entries {
		mk := strings.TrimSpace(e.MediaKey)
		if mk == "" {
			continue
		}
		_, _ = stmt.Exec(siteID, mk, strings.TrimSpace(e.ItemID), checkedAtMS)
	}
	_ = tx.Commit()
}

func (d *DB) upsertShareWatchSiteMap(siteID int64, mediaKey, itemID string, checkedAtMS int64) {
	if d == nil || d.db == nil || siteID <= 0 || strings.TrimSpace(mediaKey) == "" {
		return
	}
	if checkedAtMS <= 0 {
		checkedAtMS = time.Now().UnixMilli()
	}
	_, _ = d.db.Exec(
		`INSERT INTO share_watch_site_map(site_id, media_key, item_id, checked_at_ms) VALUES(?,?,?,?)
		 ON CONFLICT(site_id, media_key) DO UPDATE SET item_id=excluded.item_id, checked_at_ms=excluded.checked_at_ms`,
		siteID, mediaKey, strings.TrimSpace(itemID), checkedAtMS,
	)
}

func (d *DB) lookupShareWatchSiteMap(siteID int64, mediaKey string) (itemID string, checkedAtMS int64, found bool) {
	if d == nil || d.db == nil || siteID <= 0 || strings.TrimSpace(mediaKey) == "" {
		return "", 0, false
	}
	err := d.db.QueryRow(
		`SELECT item_id, checked_at_ms FROM share_watch_site_map WHERE site_id=? AND media_key=?`,
		siteID, mediaKey,
	).Scan(&itemID, &checkedAtMS)
	if err != nil {
		return "", 0, false
	}
	return itemID, checkedAtMS, true
}

func (d *DB) resolveUserMediaKeyForSiteItem(userID, siteID int64, itemID string) string {
	if mapped := d.lookupMediaKeyBySiteItem(siteID, itemID); mapped != "" {
		// Verify user actually has this key or use canonical mapped key so cross-server plays merge immediately.
		return mapped
	}
	// Also check if user already has a row whose last site_id+item_id matches.
	var key string
	if err := d.db.QueryRow(
		`SELECT media_key FROM share_watch_history WHERE share_user_id=? AND site_id=? AND item_id=? LIMIT 1`,
		userID, siteID, itemID,
	).Scan(&key); err == nil && key != "" {
		return key
	}
	return tempWatchMediaKey(siteID, itemID)
}

func (d *DB) siteNameSnapshot(siteID int64, fallback string) string {
	if strings.TrimSpace(fallback) != "" {
		return strings.TrimSpace(fallback)
	}
	if d == nil || d.db == nil || siteID <= 0 {
		return ""
	}
	var name string
	if err := d.db.QueryRow(`SELECT name FROM sites WHERE id=?`, siteID).Scan(&name); err == nil {
		return name
	}
	return ""
}

func (d *DB) upsertShareWatchHistoryProgress(u watchProgressUpsert) (becamePlayed bool, seriesID string, err error) {
	if d == nil || d.db == nil || u.ShareUserID <= 0 || u.SiteID <= 0 || !validPlaybackTitlePathID(u.ItemID) {
		return false, "", nil
	}
	watchHistoryWriteMu.Lock()
	defer watchHistoryWriteMu.Unlock()
	nowMS := u.LastPlayedAtMS
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	posTicks := max(int64(0), u.PositionTicks)
	deltaSec := max(int64(0), u.WatchedDelta)
	mediaKey := d.resolveUserMediaKeyForSiteItem(u.ShareUserID, u.SiteID, u.ItemID)
	siteName := d.siteNameSnapshot(u.SiteID, u.SiteName)

	var existingRuntime, existingPos int64
	var existingPlayed, existingPlayCount int
	var existingSeriesID string
	scanErr := d.db.QueryRow(
		`SELECT runtime_ticks, position_ticks, played, play_count, series_id FROM share_watch_history WHERE share_user_id=? AND media_key=?`,
		u.ShareUserID, mediaKey,
	).Scan(&existingRuntime, &existingPos, &existingPlayed, &existingPlayCount, &existingSeriesID)
	if scanErr != nil && scanErr != sql.ErrNoRows {
		return false, "", scanErr
	}

	nextPos := existingPos
	if u.HasPosition {
		nextPos = posTicks
	}
	nextPlayed := existingPlayed
	nextPlayCount := existingPlayCount

	if watchPositionMeetsAutoPlayed(nextPos, existingRuntime) {
		if existingPlayed == 0 {
			becamePlayed = true
			nextPlayCount = max(existingPlayCount+1, 1)
		}
		nextPlayed = 1
		nextPos = 0
	} else if u.HasPosition && posTicks > 0 && !watchPositionMeetsAutoPlayed(posTicks, existingRuntime) {
		if existingPlayed == 1 && (existingRuntime <= 0 || posTicks < existingRuntime*85/100) {
			nextPlayed = 0
		}
	}

	if scanErr == sql.ErrNoRows {
		_, err = d.db.Exec(
			`INSERT INTO share_watch_history(
				share_user_id, media_key, site_id, site_name, item_id,
				position_ticks, played, play_count, watched_seconds, last_played_at_ms, updated_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP)`,
			u.ShareUserID, mediaKey, u.SiteID, siteName, u.ItemID,
			nextPos, nextPlayed, nextPlayCount, deltaSec, nowMS,
		)
		if err != nil {
			return false, "", err
		}
		d.upsertShareWatchSiteMap(u.SiteID, mediaKey, u.ItemID, nowMS)
		d.pruneShareWatchHistoryForUser(u.ShareUserID)
		return becamePlayed, existingSeriesID, nil
	}

	_, err = d.db.Exec(
		`UPDATE share_watch_history
		 SET site_id=?, site_name=CASE WHEN ?<>'' THEN ? ELSE site_name END, item_id=?,
		     position_ticks=?, played=?, play_count=?, watched_seconds=watched_seconds+?,
		     last_played_at_ms=MAX(last_played_at_ms, ?), updated_at=CURRENT_TIMESTAMP
		 WHERE share_user_id=? AND media_key=?`,
		u.SiteID, siteName, siteName, u.ItemID,
		nextPos, nextPlayed, nextPlayCount, deltaSec, nowMS,
		u.ShareUserID, mediaKey,
	)
	if err == nil {
		d.upsertShareWatchSiteMap(u.SiteID, mediaKey, u.ItemID, nowMS)
	}
	return becamePlayed, existingSeriesID, err
}

func (d *DB) enrichShareWatchHistoryMetadata(userID, siteID int64, siteName, itemID string, meta playbackItemMetadata) (becamePlayed bool, err error) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return false, nil
	}
	if meta.title == "" && meta.itemName == "" && meta.runtimeTicks <= 0 && meta.seriesID == "" && meta.tmdbID == "" {
		return false, nil
	}
	watchHistoryWriteMu.Lock()
	defer watchHistoryWriteMu.Unlock()

	nowMS := time.Now().UnixMilli()
	title := strings.TrimSpace(meta.itemName)
	if title == "" {
		title = strings.TrimSpace(meta.title)
	}
	seriesKey := buildCanonicalSeriesKey(meta.seriesTmdbID, meta.seriesImdbID, meta.seriesName)
	canonicalKey := buildCanonicalMediaKey(
		meta.itemType, title, meta.productionYear,
		meta.tmdbID, meta.imdbID,
		meta.seriesTmdbID, meta.seriesImdbID, meta.seriesName,
		meta.seasonNumber, meta.episodeNumber,
		siteID, itemID,
	)
	tempKey := tempWatchMediaKey(siteID, itemID)
	siteName = d.siteNameSnapshot(siteID, siteName)

	// Locate current row (either already under canonicalKey, or still under tempKey).
	type rowState struct {
		id, posTicks, runtimeTicks, watchedSec, lastPlayedMS int64
		played, playCount                                    int
	}
	readRow := func(k string) (*rowState, error) {
		var s rowState
		err := d.db.QueryRow(
			`SELECT id, position_ticks, runtime_ticks, played, play_count, watched_seconds, last_played_at_ms
			 FROM share_watch_history WHERE share_user_id=? AND media_key=?`,
			userID, k,
		).Scan(&s.id, &s.posTicks, &s.runtimeTicks, &s.played, &s.playCount, &s.watchedSec, &s.lastPlayedMS)
		if err == sql.ErrNoRows {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &s, nil
	}

	canonRow, err := readRow(canonicalKey)
	if err != nil {
		return false, err
	}
	var tempRow *rowState
	if tempKey != canonicalKey {
		tempRow, err = readRow(tempKey)
		if err != nil {
			return false, err
		}
	}
	if canonRow == nil && tempRow == nil {
		return false, nil
	}

	// Merge tempRow into canonRow if both exist (cross-server merge!), or promote tempRow -> canonicalKey!
	var finalPos, finalWatched, finalLastMS int64
	var finalPlayed, finalPlayCount int
	var prevPlayed int

	switch {
	case canonRow != nil && tempRow != nil:
		prevPlayed = canonRow.played
		if tempRow.lastPlayedMS >= canonRow.lastPlayedMS {
			finalPos = tempRow.posTicks
			finalPlayed = tempRow.played
			finalLastMS = tempRow.lastPlayedMS
		} else {
			finalPos = canonRow.posTicks
			finalPlayed = canonRow.played
			finalLastMS = canonRow.lastPlayedMS
		}
		finalPlayCount = max(canonRow.playCount, tempRow.playCount)
		finalWatched = canonRow.watchedSec + tempRow.watchedSec
		_, _ = d.db.Exec(`DELETE FROM share_watch_history WHERE id=?`, tempRow.id)
		_, _ = d.db.Exec(`DELETE FROM share_watch_site_map WHERE site_id=? AND media_key=?`, siteID, tempKey)
	case canonRow != nil:
		prevPlayed = canonRow.played
		finalPos = canonRow.posTicks
		finalPlayed = canonRow.played
		finalPlayCount = canonRow.playCount
		finalWatched = canonRow.watchedSec
		finalLastMS = canonRow.lastPlayedMS
	default:
		// Only tempRow exists -> promote media_key in place to canonicalKey!
		prevPlayed = tempRow.played
		finalPos = tempRow.posTicks
		finalPlayed = tempRow.played
		finalPlayCount = tempRow.playCount
		finalWatched = tempRow.watchedSec
		finalLastMS = tempRow.lastPlayedMS
		if _, err := d.db.Exec(`UPDATE share_watch_history SET media_key=? WHERE id=?`, canonicalKey, tempRow.id); err != nil {
			return false, err
		}
		_, _ = d.db.Exec(`DELETE FROM share_watch_site_map WHERE site_id=? AND media_key=?`, siteID, tempKey)
	}

	if meta.runtimeTicks > 0 && finalPlayed == 0 && watchPositionMeetsAutoPlayed(finalPos, meta.runtimeTicks) {
		if prevPlayed == 0 {
			becamePlayed = true
		}
		finalPlayed = 1
		finalPos = 0
		finalPlayCount = max(finalPlayCount+1, 1)
	}

	_, err = d.db.Exec(
		`UPDATE share_watch_history
		 SET series_key=CASE WHEN ?<>'' THEN ? ELSE series_key END,
		     site_id=?,
		     site_name=CASE WHEN ?<>'' THEN ? ELSE site_name END,
		     item_id=?,
		     item_type=CASE WHEN ?<>'' THEN ? ELSE item_type END,
		     title=CASE WHEN ?<>'' THEN ? ELSE title END,
		     series_id=CASE WHEN ?<>'' THEN ? ELSE series_id END,
		     series_name=CASE WHEN ?<>'' THEN ? ELSE series_name END,
		     season_number=CASE WHEN ?>0 OR ?<>'' THEN ? ELSE season_number END,
		     episode_number=CASE WHEN ?>0 THEN ? ELSE episode_number END,
		     production_year=CASE WHEN ?>0 THEN ? ELSE production_year END,
		     tmdb_id=CASE WHEN ?<>'' THEN ? ELSE tmdb_id END,
		     imdb_id=CASE WHEN ?<>'' THEN ? ELSE imdb_id END,
		     series_tmdb_id=CASE WHEN ?<>'' THEN ? ELSE series_tmdb_id END,
		     series_imdb_id=CASE WHEN ?<>'' THEN ? ELSE series_imdb_id END,
		     runtime_ticks=CASE WHEN ?>0 THEN ? ELSE runtime_ticks END,
		     position_ticks=?,
		     played=?,
		     play_count=?,
		     watched_seconds=?,
		     last_played_at_ms=MAX(last_played_at_ms, ?),
		     updated_at=CURRENT_TIMESTAMP
		 WHERE share_user_id=? AND media_key=?`,
		seriesKey, seriesKey,
		siteID,
		siteName, siteName,
		itemID,
		meta.itemType, meta.itemType,
		title, title,
		meta.seriesID, meta.seriesID,
		meta.seriesName, meta.seriesName,
		meta.seasonNumber, meta.seriesID, meta.seasonNumber,
		meta.episodeNumber, meta.episodeNumber,
		meta.productionYear, meta.productionYear,
		meta.tmdbID, meta.tmdbID,
		meta.imdbID, meta.imdbID,
		meta.seriesTmdbID, meta.seriesTmdbID,
		meta.seriesImdbID, meta.seriesImdbID,
		meta.runtimeTicks, meta.runtimeTicks,
		finalPos, finalPlayed, finalPlayCount, finalWatched, finalLastMS,
		userID, canonicalKey,
	)
	if err == nil {
		d.upsertShareWatchSiteMap(siteID, canonicalKey, itemID, nowMS)
		if seriesKey != "" && validPlaybackTitlePathID(meta.seriesID) {
			d.upsertShareWatchSiteMap(siteID, seriesKey, meta.seriesID, nowMS)
		}
	}
	return becamePlayed, err
}

func (d *DB) setShareWatchHistoryNextItem(userID, siteID int64, itemID, nextItemID string) error {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) || !validPlaybackTitlePathID(nextItemID) {
		return nil
	}
	mediaKey := d.resolveUserMediaKeyForSiteItem(userID, siteID, itemID)
	_, err := d.db.Exec(
		`UPDATE share_watch_history SET next_item_id=?, updated_at=CURRENT_TIMESTAMP WHERE share_user_id=? AND media_key=?`,
		nextItemID, userID, mediaKey,
	)
	return err
}

func (d *DB) setShareWatchHistoryPlayed(userID, siteID int64, siteName, itemID string, played bool, nowMS int64) (ShareWatchHistoryItem, error) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return ShareWatchHistoryItem{}, nil
	}
	watchHistoryWriteMu.Lock()
	defer watchHistoryWriteMu.Unlock()
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	mediaKey := d.resolveUserMediaKeyForSiteItem(userID, siteID, itemID)
	siteName = d.siteNameSnapshot(siteID, siteName)

	var existingPlayCount int
	var existingRuntime int64
	scanErr := d.db.QueryRow(
		`SELECT play_count, runtime_ticks FROM share_watch_history WHERE share_user_id=? AND media_key=?`,
		userID, mediaKey,
	).Scan(&existingPlayCount, &existingRuntime)
	if scanErr != nil && scanErr != sql.ErrNoRows {
		return ShareWatchHistoryItem{}, scanErr
	}
	nextPlayed := 0
	nextPlayCount := existingPlayCount
	if played {
		nextPlayed = 1
		nextPlayCount = max(existingPlayCount+1, 1)
	}
	if scanErr == sql.ErrNoRows {
		_, err := d.db.Exec(
			`INSERT INTO share_watch_history(
				share_user_id, media_key, site_id, site_name, item_id,
				position_ticks, played, play_count, last_played_at_ms, updated_at
			) VALUES(?,?,?,?,?,0,?,?,?,CURRENT_TIMESTAMP)`,
			userID, mediaKey, siteID, siteName, itemID, nextPlayed, nextPlayCount, nowMS,
		)
		if err != nil {
			return ShareWatchHistoryItem{}, err
		}
		d.upsertShareWatchSiteMap(siteID, mediaKey, itemID, nowMS)
		d.pruneShareWatchHistoryForUser(userID)
	} else {
		_, err := d.db.Exec(
			`UPDATE share_watch_history
			 SET site_id=?, site_name=CASE WHEN ?<>'' THEN ? ELSE site_name END, item_id=?,
			     position_ticks=0, played=?, play_count=?, last_played_at_ms=MAX(last_played_at_ms, ?), updated_at=CURRENT_TIMESTAMP
			 WHERE share_user_id=? AND media_key=?`,
			siteID, siteName, siteName, itemID, nextPlayed, nextPlayCount, nowMS, userID, mediaKey,
		)
		if err != nil {
			return ShareWatchHistoryItem{}, err
		}
		d.upsertShareWatchSiteMap(siteID, mediaKey, itemID, nowMS)
	}
	return ShareWatchHistoryItem{
		ShareUserID:    userID,
		MediaKey:       mediaKey,
		SiteID:         siteID,
		SiteName:       siteName,
		ItemID:         itemID,
		PositionTicks:  0,
		RuntimeTicks:   existingRuntime,
		Played:         played,
		PlayCount:      nextPlayCount,
		LastPlayedAtMS: nowMS,
	}, nil
}

func (d *DB) pruneShareWatchHistoryForUser(userID int64) {
	if d == nil || d.db == nil || userID <= 0 {
		return
	}
	var count int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM share_watch_history WHERE share_user_id=?`, userID).Scan(&count); err != nil || count <= watchHistoryMaxRowsPerUser {
		return
	}
	_, _ = d.db.Exec(
		`DELETE FROM share_watch_history WHERE id IN (
			SELECT id FROM share_watch_history WHERE share_user_id=? ORDER BY last_played_at_ms DESC LIMIT -1 OFFSET ?
		)`,
		userID, watchHistoryMaxRowsPerUser,
	)
}

type seriesWatchAggregate struct {
	playedCount  int
	lastPlayedMS int64
}

// userWatchIndex provides O(1) cross-server matching of Emby response items
// against a user's single unified watch history.
type userWatchIndex struct {
	byMediaKey        map[string]ShareWatchHistoryItem
	bySiteItemID      map[string]ShareWatchHistoryItem
	byMovieTMDB       map[string]ShareWatchHistoryItem
	byMovieIMDB       map[string]ShareWatchHistoryItem
	byMovieNameYear   map[string]ShareWatchHistoryItem
	byMovieName       map[string]ShareWatchHistoryItem
	byEpSeriesName    map[string]ShareWatchHistoryItem
	byEpTMDB          map[string]ShareWatchHistoryItem
	byEpIMDB          map[string]ShareWatchHistoryItem
	seriesBySiteID    map[string]*seriesWatchAggregate
	seriesByKey       map[string]*seriesWatchAggregate
	seriesKeyBySiteID map[string]string
	seriesByTMDB      map[string]*seriesWatchAggregate
	seriesByIMDB      map[string]*seriesWatchAggregate
	seriesByName      map[string]*seriesWatchAggregate
	seasonBySiteKey   map[string]*seriesWatchAggregate
	seasonBySeriesKey map[string]*seriesWatchAggregate
	seasonByName      map[string]*seriesWatchAggregate
}

func (d *DB) loadUserWatchIndexForSite(userID, siteID int64) (*userWatchIndex, error) {
	idx := &userWatchIndex{
		byMediaKey:        make(map[string]ShareWatchHistoryItem),
		bySiteItemID:      make(map[string]ShareWatchHistoryItem),
		byMovieTMDB:       make(map[string]ShareWatchHistoryItem),
		byMovieIMDB:       make(map[string]ShareWatchHistoryItem),
		byMovieNameYear:   make(map[string]ShareWatchHistoryItem),
		byMovieName:       make(map[string]ShareWatchHistoryItem),
		byEpSeriesName:    make(map[string]ShareWatchHistoryItem),
		byEpTMDB:          make(map[string]ShareWatchHistoryItem),
		byEpIMDB:          make(map[string]ShareWatchHistoryItem),
		seriesBySiteID:    make(map[string]*seriesWatchAggregate),
		seriesByKey:       make(map[string]*seriesWatchAggregate),
		seriesKeyBySiteID: make(map[string]string),
		seriesByTMDB:      make(map[string]*seriesWatchAggregate),
		seriesByIMDB:      make(map[string]*seriesWatchAggregate),
		seriesByName:      make(map[string]*seriesWatchAggregate),
		seasonBySiteKey:   make(map[string]*seriesWatchAggregate),
		seasonBySeriesKey: make(map[string]*seriesWatchAggregate),
		seasonByName:      make(map[string]*seriesWatchAggregate),
	}
	if d == nil || d.db == nil || userID <= 0 {
		return idx, nil
	}

	rows, err := d.db.Query(
		`SELECT id, media_key, series_key, site_id, site_name, item_id, item_type, title,
		        series_id, series_name, season_number, episode_number, production_year,
		        tmdb_id, imdb_id, series_tmdb_id, series_imdb_id,
		        position_ticks, runtime_ticks, played, play_count, watched_seconds, next_item_id, last_played_at_ms
		 FROM share_watch_history
		 WHERE share_user_id=?
		 ORDER BY last_played_at_ms DESC`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	countedEpKeys := make(map[string]map[string]struct{})
	addAgg := func(bucketName string, m map[string]*seriesWatchAggregate, k string, epToken string, played bool, lastMS int64) {
		if k == "" {
			return
		}
		agg := m[k]
		if agg == nil {
			agg = &seriesWatchAggregate{}
			m[k] = agg
		}
		if lastMS > agg.lastPlayedMS {
			agg.lastPlayedMS = lastMS
		}
		if !played {
			return
		}
		ck := bucketName + "\x00" + k
		seen := countedEpKeys[ck]
		if seen == nil {
			seen = make(map[string]struct{})
			countedEpKeys[ck] = seen
		}
		if _, dup := seen[epToken]; dup {
			return
		}
		seen[epToken] = struct{}{}
		agg.playedCount++
	}
	for rows.Next() {
		var item ShareWatchHistoryItem
		var played int
		if err := rows.Scan(
			&item.ID, &item.MediaKey, &item.SeriesKey, &item.SiteID, &item.SiteName, &item.ItemID,
			&item.ItemType, &item.Title, &item.SeriesID, &item.SeriesName,
			&item.SeasonNumber, &item.EpisodeNumber, &item.ProductionYear,
			&item.TMDBID, &item.IMDBID, &item.SeriesTMDBID, &item.SeriesIMDBID,
			&item.PositionTicks, &item.RuntimeTicks, &played, &item.PlayCount,
			&item.WatchedSeconds, &item.NextItemID, &item.LastPlayedAtMS,
		); err != nil {
			rows.Close()
			return nil, err
		}
		item.ShareUserID = userID
		item.Played = played != 0
		item.ProgressPercent = computeWatchProgressPercent(item.PositionTicks, item.RuntimeTicks, item.Played)
		if item.LastPlayedAtMS > 0 {
			item.LastPlayedAt = time.UnixMilli(item.LastPlayedAtMS).UTC().Format(time.RFC3339)
		}
		idx.byMediaKey[item.MediaKey] = item
		if item.SiteID == siteID && item.ItemID != "" {
			idx.bySiteItemID[item.ItemID] = item
		}
		if strings.EqualFold(item.ItemType, "Episode") {
			if item.TMDBID != "" {
				idx.byEpTMDB[item.TMDBID] = item
			}
			if item.IMDBID != "" {
				idx.byEpIMDB[strings.ToLower(item.IMDBID)] = item
			}
			normSeries := normalizeWatchKeyText(item.SeriesName)
			if normSeries != "" && item.EpisodeNumber > 0 {
				epNameKey := fmt.Sprintf("%s:s%de%d", normSeries, max(0, item.SeasonNumber), item.EpisodeNumber)
				if _, exists := idx.byEpSeriesName[epNameKey]; !exists {
					idx.byEpSeriesName[epNameKey] = item
				}
			}
			if item.Played || item.PositionTicks > 0 {
				epToken := item.MediaKey
				if epToken == "" {
					epToken = fmt.Sprintf("site:%d:item:%s", item.SiteID, item.ItemID)
				}
				if item.SiteID == siteID && item.SeriesID != "" {
					addAgg("s_site", idx.seriesBySiteID, item.SeriesID, epToken, item.Played, item.LastPlayedAtMS)
					if item.SeriesKey != "" {
						idx.seriesKeyBySiteID[item.SeriesID] = item.SeriesKey
					}
				}
				if item.SeriesKey != "" {
					addAgg("s_key", idx.seriesByKey, item.SeriesKey, epToken, item.Played, item.LastPlayedAtMS)
				}
				if item.SeriesTMDBID != "" {
					addAgg("s_tmdb", idx.seriesByTMDB, item.SeriesTMDBID, epToken, item.Played, item.LastPlayedAtMS)
				}
				if item.SeriesIMDBID != "" {
					addAgg("s_imdb", idx.seriesByIMDB, strings.ToLower(item.SeriesIMDBID), epToken, item.Played, item.LastPlayedAtMS)
				}
				if normSeries != "" {
					addAgg("s_name", idx.seriesByName, normSeries, epToken, item.Played, item.LastPlayedAtMS)
				}
				if item.SeasonNumber >= 0 {
					if item.SiteID == siteID && item.SeriesID != "" {
						addAgg("se_site", idx.seasonBySiteKey, fmt.Sprintf("%s:s%d", item.SeriesID, item.SeasonNumber), epToken, item.Played, item.LastPlayedAtMS)
					}
					if item.SeriesKey != "" {
						addAgg("se_key", idx.seasonBySeriesKey, fmt.Sprintf("%s:s%d", item.SeriesKey, item.SeasonNumber), epToken, item.Played, item.LastPlayedAtMS)
					}
					if normSeries != "" {
						addAgg("se_name", idx.seasonByName, fmt.Sprintf("%s:s%d", normSeries, item.SeasonNumber), epToken, item.Played, item.LastPlayedAtMS)
					}
				}
			}
		} else {
			if item.TMDBID != "" {
				idx.byMovieTMDB[item.TMDBID] = item
			}
			if item.IMDBID != "" {
				idx.byMovieIMDB[strings.ToLower(item.IMDBID)] = item
			}
			if normTitle := normalizeWatchKeyText(item.Title); normTitle != "" {
				if item.ProductionYear > 1800 {
					idx.byMovieNameYear[fmt.Sprintf("%s:%d", normTitle, item.ProductionYear)] = item
				}
				if _, exists := idx.byMovieName[normTitle]; !exists {
					idx.byMovieName[normTitle] = item
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if siteID > 0 && len(idx.byMediaKey) > 0 {
		mRows, err := d.db.Query(
			`SELECT media_key, item_id FROM share_watch_site_map WHERE site_id=? AND item_id<>''`,
			siteID,
		)
		if err == nil {
			seriesPriority := func(mk string) int {
				switch {
				case strings.HasPrefix(mk, "series:tmdb:"):
					return 3
				case strings.HasPrefix(mk, "series:imdb:"):
					return 2
				case strings.HasPrefix(mk, "series:name:"):
					return 1
				default:
					return 0
				}
			}
			siteSeriesPri := make(map[string]int)
			for mRows.Next() {
				var mk, iid string
				if mRows.Scan(&mk, &iid) == nil {
					if rec, ok := idx.byMediaKey[mk]; ok {
						idx.bySiteItemID[iid] = rec
					}
					if pri := seriesPriority(mk); pri > 0 {
						if pri >= siteSeriesPri[iid] {
							if agg, ok := idx.seriesByKey[mk]; ok {
								idx.seriesKeyBySiteID[iid] = mk
								idx.seriesBySiteID[iid] = agg
								siteSeriesPri[iid] = pri
							} else if _, hasKey := idx.seriesKeyBySiteID[iid]; !hasKey {
								idx.seriesKeyBySiteID[iid] = mk
								siteSeriesPri[iid] = pri
							}
						}
					}
				}
			}
			mRows.Close()
		}
	}
	return idx, nil
}

func (idx *userWatchIndex) matchSeriesAggregate(item map[string]any) (*seriesWatchAggregate, string) {
	if idx == nil {
		return nil, ""
	}
	idStr, _ := item["Id"].(string)
	if idStr != "" {
		if agg, ok := idx.seriesBySiteID[idStr]; ok {
			return agg, ""
		}
	}
	tmdbID, imdbID := extractProviderIDsFromMap(item["ProviderIds"])
	if tmdbID != "" {
		if agg, ok := idx.seriesByTMDB[tmdbID]; ok {
			return agg, "series:tmdb:" + tmdbID
		}
	}
	if imdbID != "" {
		if agg, ok := idx.seriesByIMDB[imdbID]; ok {
			return agg, "series:imdb:" + imdbID
		}
	}
	name, _ := item["Name"].(string)
	if normName := normalizeWatchKeyText(name); normName != "" {
		if agg, ok := idx.seriesByName[normName]; ok {
			return agg, "series:name:" + normName
		}
	}
	return nil, ""
}

func (idx *userWatchIndex) matchSeasonAggregate(item map[string]any) *seriesWatchAggregate {
	if idx == nil {
		return nil
	}
	if _, exists := item["IndexNumber"]; !exists || item["IndexNumber"] == nil {
		return nil
	}
	seasonNum := jsonIntField(item["IndexNumber"])
	if seasonNum < 0 {
		return nil
	}
	seriesID, _ := item["SeriesId"].(string)
	if seriesID != "" {
		if sKey, ok := idx.seriesKeyBySiteID[seriesID]; ok && sKey != "" {
			if agg, ok := idx.seasonBySeriesKey[fmt.Sprintf("%s:s%d", sKey, seasonNum)]; ok {
				return agg
			}
		}
	}
	seriesName, _ := item["SeriesName"].(string)
	if normSeries := normalizeWatchKeyText(seriesName); normSeries != "" {
		if agg, ok := idx.seasonByName[fmt.Sprintf("%s:s%d", normSeries, seasonNum)]; ok {
			return agg
		}
	}
	if seriesID != "" {
		if agg, ok := idx.seasonBySiteKey[fmt.Sprintf("%s:s%d", seriesID, seasonNum)]; ok {
			return agg
		}
	}
	return nil
}

func jsonFloatField(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

// inferContainerTotalEpisodes determines the total episode count for a Series
// or Season without making extra upstream API calls. ChildCount is only valid
// for Season items (for Series it represents the number of seasons, not episodes).
func inferContainerTotalEpisodes(item map[string]any, ud map[string]any, isSeason bool) int {
	if rc := jsonIntField(item["RecursiveItemCount"]); rc > 0 {
		return rc
	}
	if isSeason {
		if cc := jsonIntField(item["ChildCount"]); cc > 0 {
			return cc
		}
	}
	if ud != nil {
		upUnplayed := jsonIntField(ud["UnplayedItemCount"])
		upPlayed, _ := ud["Played"].(bool)
		upPct := jsonFloatField(ud["PlayedPercentage"])
		if !upPlayed && upPct <= 0.01 && upUnplayed > 0 {
			return upUnplayed
		}
		if !upPlayed && upPct > 0.01 && upPct < 99.5 && upUnplayed > 0 {
			inferred := int(math.Round(float64(upUnplayed) / (1.0 - upPct/100.0)))
			if inferred >= upUnplayed {
				return inferred
			}
		}
	}
	return 0
}

func (idx *userWatchIndex) matchEmbyItem(item map[string]any) (ShareWatchHistoryItem, bool, bool) {
	if idx == nil || len(idx.byMediaKey) == 0 {
		return ShareWatchHistoryItem{}, false, false
	}
	idStr, _ := item["Id"].(string)
	if idStr != "" {
		if rec, ok := idx.bySiteItemID[idStr]; ok {
			return rec, true, false
		}
	}
	itemType, _ := item["Type"].(string)
	typeLow := strings.ToLower(strings.TrimSpace(itemType))
	tmdbID, imdbID := extractProviderIDsFromMap(item["ProviderIds"])

	switch typeLow {
	case "episode":
		if tmdbID != "" {
			if rec, ok := idx.byEpTMDB[tmdbID]; ok {
				return rec, true, true
			}
		}
		if imdbID != "" {
			if rec, ok := idx.byEpIMDB[imdbID]; ok {
				return rec, true, true
			}
		}
		seriesName, _ := item["SeriesName"].(string)
		seasonNum := jsonIntField(item["ParentIndexNumber"])
		epNum := jsonIntField(item["IndexNumber"])
		if normSeries := normalizeWatchKeyText(seriesName); normSeries != "" && epNum > 0 {
			epNameKey := fmt.Sprintf("%s:s%de%d", normSeries, max(0, seasonNum), epNum)
			if rec, ok := idx.byEpSeriesName[epNameKey]; ok {
				return rec, true, true
			}
		}
		return ShareWatchHistoryItem{}, false, false
	case "series", "season", "boxset", "folder", "collectionfolder", "person", "musicartist", "musicalbum", "playlist":
		// Never cross-match container/non-video items against movie titles (prevents e.g. Dune movie matching Dune series).
		return ShareWatchHistoryItem{}, false, false
	}

	// Movie or other video item.
	if tmdbID != "" {
		if rec, ok := idx.byMovieTMDB[tmdbID]; ok {
			return rec, true, true
		}
	}
	if imdbID != "" {
		if rec, ok := idx.byMovieIMDB[imdbID]; ok {
			return rec, true, true
		}
	}
	name, _ := item["Name"].(string)
	year := jsonIntField(item["ProductionYear"])
	if normTitle := normalizeWatchKeyText(name); normTitle != "" {
		if year > 1800 {
			if rec, ok := idx.byMovieNameYear[fmt.Sprintf("%s:%d", normTitle, year)]; ok {
				return rec, true, true
			}
		}
		if rec, ok := idx.byMovieName[normTitle]; ok {
			// If both have years and they disagree, avoid false match across remakes.
			if year <= 1800 || rec.ProductionYear <= 1800 || year == rec.ProductionYear {
				return rec, true, true
			}
		}
	}
	return ShareWatchHistoryItem{}, false, false
}

func jsonIntField(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}

func (d *DB) listUserGlobalWatchItemsByMode(userID int64, mode string, limit int) ([]ShareWatchHistoryItem, error) {
	if d == nil || d.db == nil || userID <= 0 {
		return nil, nil
	}
	if limit <= 0 || limit > watchHistoryMaxBatchIDs {
		limit = 20
	}
	var query string
	switch mode {
	case "played":
		query = `SELECT id, media_key, series_key, site_id, site_name, item_id, item_type, title,
		                series_id, series_name, season_number, episode_number, production_year,
		                tmdb_id, imdb_id, series_tmdb_id, series_imdb_id,
		                position_ticks, runtime_ticks, played, play_count, watched_seconds, next_item_id, last_played_at_ms
		         FROM share_watch_history
		         WHERE share_user_id=? AND played=1
		         ORDER BY last_played_at_ms DESC, id DESC
		         LIMIT ?`
	case "all":
		query = `SELECT id, media_key, series_key, site_id, site_name, item_id, item_type, title,
		                series_id, series_name, season_number, episode_number, production_year,
		                tmdb_id, imdb_id, series_tmdb_id, series_imdb_id,
		                position_ticks, runtime_ticks, played, play_count, watched_seconds, next_item_id, last_played_at_ms
		         FROM share_watch_history
		         WHERE share_user_id=? AND (played=1 OR position_ticks>0)
		         ORDER BY last_played_at_ms DESC, id DESC
		         LIMIT ?`
	default:
		query = `SELECT id, media_key, series_key, site_id, site_name, item_id, item_type, title,
		                series_id, series_name, season_number, episode_number, production_year,
		                tmdb_id, imdb_id, series_tmdb_id, series_imdb_id,
		                position_ticks, runtime_ticks, played, play_count, watched_seconds, next_item_id, last_played_at_ms
		         FROM share_watch_history
		         WHERE share_user_id=? AND played=0 AND position_ticks>0
		         ORDER BY last_played_at_ms DESC, id DESC
		         LIMIT ?`
	}
	rows, err := d.db.Query(query, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ShareWatchHistoryItem, 0)
	for rows.Next() {
		var item ShareWatchHistoryItem
		var played int
		if err := rows.Scan(
			&item.ID, &item.MediaKey, &item.SeriesKey, &item.SiteID, &item.SiteName, &item.ItemID,
			&item.ItemType, &item.Title, &item.SeriesID, &item.SeriesName,
			&item.SeasonNumber, &item.EpisodeNumber, &item.ProductionYear,
			&item.TMDBID, &item.IMDBID, &item.SeriesTMDBID, &item.SeriesIMDBID,
			&item.PositionTicks, &item.RuntimeTicks, &played, &item.PlayCount,
			&item.WatchedSeconds, &item.NextItemID, &item.LastPlayedAtMS,
		); err != nil {
			return nil, err
		}
		item.ShareUserID = userID
		item.Played = played != 0
		item.ProgressPercent = computeWatchProgressPercent(item.PositionTicks, item.RuntimeTicks, item.Played)
		if item.LastPlayedAtMS > 0 {
			item.LastPlayedAt = time.UnixMilli(item.LastPlayedAtMS).UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (d *DB) listUserGlobalResumeItems(userID int64, limit int) ([]ShareWatchHistoryItem, error) {
	return d.listUserGlobalWatchItemsByMode(userID, "resume", limit)
}

func (d *DB) listUserGlobalPlayedItems(userID int64, limit int) ([]ShareWatchHistoryItem, error) {
	return d.listUserGlobalWatchItemsByMode(userID, "played", limit)
}

func (d *DB) listUserGlobalHistoryItems(userID int64, limit int) ([]ShareWatchHistoryItem, error) {
	return d.listUserGlobalWatchItemsByMode(userID, "all", limit)
}

type nextUpTarget struct {
	baseItem      ShareWatchHistoryItem
	targetMedia   string // canonical media_key of the episode to show
	targetSeason  int
	targetEpisode int
	wantNextAfter bool // true if baseItem was played and we want the next episode
}

func (d *DB) listUserGlobalNextUpTargets(userID int64, seriesKeyFilter string, limit int) ([]nextUpTarget, error) {
	if d == nil || d.db == nil || userID <= 0 {
		return nil, nil
	}
	if limit <= 0 || limit > watchHistoryMaxBatchIDs {
		limit = 20
	}
	seriesKeyFilter = strings.TrimSpace(seriesKeyFilter)
	rows, err := d.db.Query(
		`SELECT id, media_key, series_key, site_id, site_name, item_id, item_type, title,
		        series_id, series_name, season_number, episode_number, production_year,
		        tmdb_id, imdb_id, series_tmdb_id, series_imdb_id,
		        position_ticks, runtime_ticks, played, play_count, watched_seconds, next_item_id, last_played_at_ms
		 FROM share_watch_history
		 WHERE share_user_id=? AND series_key<>'' AND (?='' OR series_key=?)
		 ORDER BY last_played_at_ms DESC
		 LIMIT 160`,
		userID, seriesKeyFilter, seriesKeyFilter,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	seenSeries := make(map[string]struct{})
	playedKeys := make(map[string]struct{})
	var rawList []ShareWatchHistoryItem
	for rows.Next() {
		var item ShareWatchHistoryItem
		var played int
		if err := rows.Scan(
			&item.ID, &item.MediaKey, &item.SeriesKey, &item.SiteID, &item.SiteName, &item.ItemID,
			&item.ItemType, &item.Title, &item.SeriesID, &item.SeriesName,
			&item.SeasonNumber, &item.EpisodeNumber, &item.ProductionYear,
			&item.TMDBID, &item.IMDBID, &item.SeriesTMDBID, &item.SeriesIMDBID,
			&item.PositionTicks, &item.RuntimeTicks, &played, &item.PlayCount,
			&item.WatchedSeconds, &item.NextItemID, &item.LastPlayedAtMS,
		); err != nil {
			return nil, err
		}
		item.ShareUserID = userID
		item.Played = played != 0
		if item.Played && item.MediaKey != "" {
			playedKeys[item.MediaKey] = struct{}{}
		}
		rawList = append(rawList, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]nextUpTarget, 0, limit)
	for _, item := range rawList {
		if _, done := seenSeries[item.SeriesKey]; done {
			continue
		}
		seenSeries[item.SeriesKey] = struct{}{}
		if !item.Played && item.PositionTicks > 0 {
			out = append(out, nextUpTarget{
				baseItem:      item,
				targetMedia:   item.MediaKey,
				targetSeason:  item.SeasonNumber,
				targetEpisode: item.EpisodeNumber,
				wantNextAfter: false,
			})
		} else if item.Played {
			// Advance past episodes already marked played in this season (e.g. user rewatched an earlier episode).
			nextEp := item.EpisodeNumber + 1
			targetMK := buildEpisodeMediaKey(item.SeriesKey, item.SeasonNumber, nextEp)
			for steps := 0; steps < 50; steps++ {
				if _, alreadyPlayed := playedKeys[targetMK]; !alreadyPlayed {
					break
				}
				nextEp++
				targetMK = buildEpisodeMediaKey(item.SeriesKey, item.SeasonNumber, nextEp)
			}
			out = append(out, nextUpTarget{
				baseItem:      item,
				targetMedia:   targetMK,
				targetSeason:  item.SeasonNumber,
				targetEpisode: nextEp,
				wantNextAfter: true,
			})
		}
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (d *DB) listShareWatchHistory(userID int64, filter shareWatchHistoryFilter, isolate bool) (ShareWatchHistoryResponse, error) {
	resp := ShareWatchHistoryResponse{
		Items:               []ShareWatchHistoryItem{},
		Sites:               []ShareWatchHistorySiteOption{},
		IsolateWatchHistory: isolate,
	}
	if d == nil || d.db == nil || userID <= 0 {
		return resp, nil
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := max(0, filter.Offset)

	// 1. Overall summary for this user (unified across all servers).
	_ = d.db.QueryRow(
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN played=0 AND position_ticks>0 THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN played=1 THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(watched_seconds), 0)
		 FROM share_watch_history WHERE share_user_id=?`,
		userID,
	).Scan(&resp.Summary.TotalItems, &resp.Summary.WatchingCount, &resp.Summary.PlayedCount, &resp.Summary.TotalWatchedSeconds)

	// 2. Last-watched site facets (survives deleted sites via site_name snapshot).
	siteRows, err := d.db.Query(
		`SELECT h.site_id, COALESCE(NULLIF(s.name, ''), NULLIF(h.site_name, ''), ''), COUNT(*)
		 FROM share_watch_history h
		 LEFT JOIN sites s ON s.id = h.site_id
		 WHERE h.share_user_id=? AND h.site_id > 0
		 GROUP BY h.site_id
		 ORDER BY COUNT(*) DESC, h.site_id ASC`,
		userID,
	)
	if err != nil {
		return resp, err
	}
	for siteRows.Next() {
		var opt ShareWatchHistorySiteOption
		if err := siteRows.Scan(&opt.SiteID, &opt.SiteName, &opt.Count); err != nil {
			siteRows.Close()
			return resp, err
		}
		if opt.SiteName == "" {
			opt.SiteName = fmt.Sprintf("已移除站点 #%d", opt.SiteID)
		}
		resp.Sites = append(resp.Sites, opt)
	}
	siteRows.Close()

	// 3. Filtered total & page items (fully static SQL).
	statusFilter := strings.ToLower(strings.TrimSpace(filter.Status))
	if statusFilter != "watching" && statusFilter != "played" {
		statusFilter = ""
	}
	queryFilter := strings.ToLower(strings.TrimSpace(filter.Query))
	likeFilter := ""
	if queryFilter != "" {
		likeFilter = "%" + queryFilter + "%"
	}

	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM share_watch_history h
		 WHERE h.share_user_id=?
		   AND (?=0 OR h.site_id=?)
		   AND (?='' OR (?='watching' AND h.played=0 AND h.position_ticks>0) OR (?='played' AND h.played=1))
		   AND (?='' OR lower(h.title) LIKE ? OR lower(h.series_name) LIKE ?)`,
		userID, filter.SiteID, filter.SiteID,
		statusFilter, statusFilter, statusFilter,
		likeFilter, likeFilter, likeFilter,
	).Scan(&resp.Total); err != nil {
		return resp, err
	}

	rows, err := d.db.Query(
		`SELECT h.id, h.media_key, h.site_id, COALESCE(NULLIF(s.name, ''), NULLIF(h.site_name, ''), ''),
		        h.item_id, h.item_type, h.title,
		        h.series_id, h.series_name, h.season_number, h.episode_number, h.production_year,
		        h.tmdb_id, h.imdb_id, h.series_tmdb_id, h.series_imdb_id,
		        h.position_ticks, h.runtime_ticks, h.played, h.play_count, h.watched_seconds, h.last_played_at_ms
		 FROM share_watch_history h
		 LEFT JOIN sites s ON s.id = h.site_id
		 WHERE h.share_user_id=?
		   AND (?=0 OR h.site_id=?)
		   AND (?='' OR (?='watching' AND h.played=0 AND h.position_ticks>0) OR (?='played' AND h.played=1))
		   AND (?='' OR lower(h.title) LIKE ? OR lower(h.series_name) LIKE ?)
		 ORDER BY h.last_played_at_ms DESC, h.id DESC
		 LIMIT ? OFFSET ?`,
		userID, filter.SiteID, filter.SiteID,
		statusFilter, statusFilter, statusFilter,
		likeFilter, likeFilter, likeFilter,
		limit, offset,
	)
	if err != nil {
		return resp, err
	}
	defer rows.Close()
	for rows.Next() {
		var item ShareWatchHistoryItem
		var played int
		if err := rows.Scan(
			&item.ID, &item.MediaKey, &item.SiteID, &item.SiteName, &item.ItemID, &item.ItemType, &item.Title,
			&item.SeriesID, &item.SeriesName, &item.SeasonNumber, &item.EpisodeNumber, &item.ProductionYear,
			&item.TMDBID, &item.IMDBID, &item.SeriesTMDBID, &item.SeriesIMDBID,
			&item.PositionTicks, &item.RuntimeTicks, &played, &item.PlayCount, &item.WatchedSeconds, &item.LastPlayedAtMS,
		); err != nil {
			return resp, err
		}
		if item.SiteName == "" && item.SiteID > 0 {
			item.SiteName = fmt.Sprintf("已移除站点 #%d", item.SiteID)
		}
		item.Played = played != 0
		item.ProgressPercent = computeWatchProgressPercent(item.PositionTicks, item.RuntimeTicks, item.Played)
		if item.LastPlayedAtMS > 0 {
			item.LastPlayedAt = time.UnixMilli(item.LastPlayedAtMS).UTC().Format(time.RFC3339)
		}
		resp.Items = append(resp.Items, item)
	}
	return resp, rows.Err()
}

func (d *DB) deleteShareWatchHistoryItem(userID, recordID int64) (int64, bool, error) {
	if d == nil || d.db == nil || userID <= 0 || recordID <= 0 {
		return 0, false, nil
	}
	var siteID int64
	err := d.db.QueryRow(`SELECT site_id FROM share_watch_history WHERE id=? AND share_user_id=?`, recordID, userID).Scan(&siteID)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	res, err := d.db.Exec(`DELETE FROM share_watch_history WHERE id=? AND share_user_id=?`, recordID, userID)
	if err != nil {
		return 0, false, err
	}
	affected, _ := res.RowsAffected()
	return siteID, affected > 0, nil
}

func (d *DB) clearShareWatchHistory(userID, siteID int64) (int64, error) {
	if d == nil || d.db == nil || userID <= 0 {
		return 0, nil
	}
	var res sql.Result
	var err error
	if siteID > 0 {
		res, err = d.db.Exec(`DELETE FROM share_watch_history WHERE share_user_id=? AND site_id=?`, userID, siteID)
	} else {
		res, err = d.db.Exec(`DELETE FROM share_watch_history WHERE share_user_id=?`, userID)
	}
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

func (d *DB) toggleShareWatchHistoryPlayedByID(userID, recordID int64, played bool) (int64, bool, error) {
	if d == nil || d.db == nil || userID <= 0 || recordID <= 0 {
		return 0, false, nil
	}
	var siteID int64
	var playCount int
	err := d.db.QueryRow(`SELECT site_id, play_count FROM share_watch_history WHERE id=? AND share_user_id=?`, recordID, userID).Scan(&siteID, &playCount)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	nextPlayed := 0
	nextPlayCount := playCount
	if played {
		nextPlayed = 1
		nextPlayCount = max(playCount+1, 1)
	}
	_, err = d.db.Exec(
		`UPDATE share_watch_history SET played=?, position_ticks=0, play_count=?, updated_at=CURRENT_TIMESTAMP WHERE id=? AND share_user_id=?`,
		nextPlayed, nextPlayCount, recordID, userID,
	)
	return siteID, err == nil, err
}

// ---------------------------------------------------------------------------
// In-memory write throttler (keeps SQLite write I/O minimal during 10s heartbeats)

type watchThrottleKey struct {
	userID int64
	siteID int64
	itemID string
}

type watchThrottleEntry struct {
	siteName      string
	lastFlushAt   time.Time
	lastReportAt  time.Time
	lastPosTicks  int64
	hasPos        bool
	lastPaused    bool
	pendingSec    int64
	dirty         bool
	lastUpdatedMS int64
}

type watchHistoryTracker struct {
	mu      sync.Mutex
	entries map[watchThrottleKey]*watchThrottleEntry
}

func newWatchHistoryTracker() *watchHistoryTracker {
	return &watchHistoryTracker{entries: make(map[watchThrottleKey]*watchThrottleEntry)}
}

func (t *watchHistoryTracker) record(key watchThrottleKey, siteName string, posTicks int64, hasPos bool, isStart, isStop bool, paused *bool, now time.Time) (watchProgressUpsert, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) >= watchHistoryMaxTrackedKeys {
		cutoff := now.Add(-10 * time.Minute)
		for k, e := range t.entries {
			if e.lastReportAt.Before(cutoff) && !e.dirty {
				delete(t.entries, k)
			}
		}
	}
	entry := t.entries[key]
	if entry == nil {
		entry = &watchThrottleEntry{}
		t.entries[key] = entry
	}
	if siteName != "" {
		entry.siteName = siteName
	}

	isPaused := entry.lastPaused
	pausedChanged := false
	if paused != nil {
		if *paused != entry.lastPaused {
			pausedChanged = true
		}
		isPaused = *paused
	}
	if isStart {
		isPaused = false
	}

	if !entry.lastReportAt.IsZero() && !entry.lastPaused && !isStart {
		elapsedSec := int64(now.Sub(entry.lastReportAt).Seconds())
		if elapsedSec > 0 && elapsedSec <= 30 {
			entry.pendingSec += elapsedSec
		}
	}

	jumped := false
	if hasPos && entry.hasPos {
		diff := posTicks - entry.lastPosTicks
		if diff < 0 {
			diff = -diff
		}
		if diff >= watchHistorySeekFlushDeltaTicks {
			jumped = true
		}
	}

	if hasPos {
		entry.lastPosTicks = posTicks
		entry.hasPos = true
	}
	entry.lastPaused = isPaused
	entry.lastReportAt = now
	entry.lastUpdatedMS = now.UnixMilli()
	entry.dirty = true

	shouldFlush := isStart || isStop || pausedChanged || jumped ||
		entry.lastFlushAt.IsZero() || now.Sub(entry.lastFlushAt) >= watchHistoryProgressFlushInterval
	if !shouldFlush {
		return watchProgressUpsert{}, false
	}
	upsert := watchProgressUpsert{
		ShareUserID:    key.userID,
		SiteID:         key.siteID,
		SiteName:       entry.siteName,
		ItemID:         key.itemID,
		PositionTicks:  entry.lastPosTicks,
		HasPosition:    entry.hasPos,
		WatchedDelta:   entry.pendingSec,
		MarkStopped:    isStop,
		LastPlayedAtMS: entry.lastUpdatedMS,
	}
	entry.pendingSec = 0
	entry.lastFlushAt = now
	entry.dirty = false
	if isStop {
		delete(t.entries, key)
	}
	return upsert, true
}

func (t *watchHistoryTracker) drainDirty() []watchProgressUpsert {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]watchProgressUpsert, 0)
	now := time.Now()
	for k, e := range t.entries {
		if !e.dirty {
			continue
		}
		out = append(out, watchProgressUpsert{
			ShareUserID:    k.userID,
			SiteID:         k.siteID,
			SiteName:       e.siteName,
			ItemID:         k.itemID,
			PositionTicks:  e.lastPosTicks,
			HasPosition:    e.hasPos,
			WatchedDelta:   e.pendingSec,
			LastPlayedAtMS: e.lastUpdatedMS,
		})
		e.pendingSec = 0
		e.lastFlushAt = now
		e.dirty = false
	}
	return out
}

// ---------------------------------------------------------------------------
// Emby request classification helpers

func isEmbyResumePath(pathValue string) bool {
	p := normalizeEmbyRelativePath(pathValue)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	return len(segs) == 4 && segs[0] == "users" && segs[1] != "" && segs[2] == "items" && segs[3] == "resume"
}

func isEmbyNextUpPath(pathValue string) bool {
	return normalizeEmbyRelativePath(pathValue) == "/shows/nextup"
}

type watchListQueryKind int

const (
	watchListQueryNone watchListQueryKind = iota
	watchListQueryResume                  // /Users/{uid}/Items/Resume or /Items?Filters=IsResumable
	watchListQueryNextUp                  // /Shows/NextUp
	watchListQueryPlayed                  // /Items?Filters=IsPlayed or IsPlayed=true
	watchListQueryRecentHistory           // /Items?Filters=IsResumable,IsPlayed or global SortBy=DatePlayed
)

func classifyEmbyWatchListRequest(r *http.Request) watchListQueryKind {
	if r == nil || r.URL == nil || r.Method != http.MethodGet {
		return watchListQueryNone
	}
	if isEmbyResumePath(r.URL.Path) {
		return watchListQueryResume
	}
	if isEmbyNextUpPath(r.URL.Path) {
		return watchListQueryNextUp
	}
	if !isEmbyItemsCollectionPath(r.URL.Path) {
		return watchListQueryNone
	}
	// Let handleIsolatedFavoritesList handle IsFavorite queries (including IsFavorite+IsPlayed/IsResumable).
	if isEmbyFavoritesListRequest(r) {
		return watchListQueryNone
	}
	if strings.TrimSpace(queryParamCaseInsensitive(r, "Ids")) != "" ||
		strings.TrimSpace(queryParamCaseInsensitive(r, "ListItemIds")) != "" {
		return watchListQueryNone
	}
	parentID := strings.TrimSpace(queryParamCaseInsensitive(r, "ParentId"))
	if parentID != "" && (isShareSwitchAnyVirtualID(parentID) || isShareProfileAnyVirtualID(parentID)) {
		return watchListQueryNone
	}

	filters := parseCSVTokensLower(queryParamCaseInsensitive(r, "Filters"))
	rawIsPlayed := strings.TrimSpace(queryParamCaseInsensitive(r, "IsPlayed"))
	wantResumable := filters["isresumable"]
	wantPlayed := filters["isplayed"] || strings.EqualFold(rawIsPlayed, "true")

	if wantResumable && wantPlayed {
		return watchListQueryRecentHistory
	}
	if wantResumable {
		return watchListQueryResume
	}
	if wantPlayed {
		return watchListQueryPlayed
	}

	// Global "recently watched" queries using SortBy=DatePlayed without library/filter scoping.
	if !filters["isunplayed"] && !strings.EqualFold(rawIsPlayed, "false") &&
		parentID == "" &&
		strings.TrimSpace(queryParamCaseInsensitive(r, "SearchTerm")) == "" &&
		strings.TrimSpace(queryParamCaseInsensitive(r, "GenreIds")) == "" &&
		strings.TrimSpace(queryParamCaseInsensitive(r, "Genres")) == "" &&
		strings.TrimSpace(queryParamCaseInsensitive(r, "PersonIds")) == "" &&
		strings.TrimSpace(queryParamCaseInsensitive(r, "StudioIds")) == "" &&
		strings.TrimSpace(queryParamCaseInsensitive(r, "Years")) == "" {
		sortBy := strings.TrimSpace(queryParamCaseInsensitive(r, "SortBy"))
		if sortBy != "" {
			firstSort := strings.ToLower(strings.TrimSpace(strings.Split(sortBy, ",")[0]))
			if firstSort == "dateplayed" {
				return watchListQueryRecentHistory
			}
		}
	}
	return watchListQueryNone
}

func watchHistoryItemMatchesRequestFilters(item ShareWatchHistoryItem, includeTypes, mediaTypes map[string]bool, searchTerm string) bool {
	if len(includeTypes) > 0 {
		tLow := strings.ToLower(strings.TrimSpace(item.ItemType))
		if tLow == "" {
			if !includeTypes["movie"] && !includeTypes["episode"] && !includeTypes["video"] {
				return false
			}
		} else if !includeTypes[tLow] && !(includeTypes["video"] && (tLow == "movie" || tLow == "episode")) {
			return false
		}
	}
	if len(mediaTypes) > 0 && !mediaTypes["video"] {
		// All tracked watch history rows are video items (movies/episodes); exclude for audio/book-only queries.
		return false
	}
	if searchTerm != "" {
		if !strings.Contains(strings.ToLower(item.Title), searchTerm) &&
			!strings.Contains(strings.ToLower(item.SeriesName), searchTerm) {
			return false
		}
	}
	return true
}

func parseEmbyPlayedItemsPath(pathValue string) (string, bool) {
	p := normalizeEmbyRelativePath(pathValue)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(segs) == 4 && segs[0] == "users" && segs[1] != "" && segs[2] == "playeditems" && segs[3] != "" {
		rawParts := strings.Split(strings.Trim(pathValue, "/"), "/")
		if len(rawParts) > 0 {
			id := rawParts[len(rawParts)-1]
			if validPlaybackTitlePathID(id) {
				return id, true
			}
		}
	}
	return "", false
}

func parseEmbyLegacyPlayingItemsPath(pathValue string) (itemID string, isProgress bool, ok bool) {
	p := normalizeEmbyRelativePath(pathValue)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	rawParts := strings.Split(strings.Trim(pathValue, "/"), "/")
	if len(segs) == 4 && segs[0] == "users" && segs[1] != "" && segs[2] == "playingitems" && segs[3] != "" {
		if len(rawParts) >= 1 && validPlaybackTitlePathID(rawParts[len(rawParts)-1]) {
			return rawParts[len(rawParts)-1], false, true
		}
	}
	if len(segs) == 5 && segs[0] == "users" && segs[1] != "" && segs[2] == "playingitems" && segs[3] != "" && segs[4] == "progress" {
		if len(rawParts) >= 2 && validPlaybackTitlePathID(rawParts[len(rawParts)-2]) {
			return rawParts[len(rawParts)-2], true, true
		}
	}
	return "", false, false
}

func isEmbyWatchUserDataPath(pathValue string) bool {
	p := normalizeEmbyRelativePath(pathValue)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	switch len(segs) {
	case 1:
		return segs[0] == "items"
	case 2:
		return segs[0] == "items" && segs[1] != "" && segs[1] != "counts" && segs[1] != "filters" && segs[1] != "filters2"
	case 3:
		if segs[0] == "users" && segs[1] != "" && segs[2] == "items" {
			return true
		}
		if segs[0] == "shows" && segs[1] != "" && (segs[2] == "episodes" || segs[2] == "seasons") {
			return true
		}
		if segs[0] == "items" && segs[1] != "" && segs[2] == "similar" {
			return true
		}
	case 4:
		if segs[0] == "users" && segs[1] != "" && segs[2] == "items" && segs[3] != "" && segs[3] != "resume" {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Cross-server item resolution on target Emby server

func (rt *shareUserRuntime) resolveItemOnSite(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent string, rec ShareWatchHistoryItem, targetMediaKey string, targetSeason, targetEpisode int, wantNextAfter bool) string {
	if rt == nil || rt.db == nil || inst == nil {
		return ""
	}
	siteID := inst.Site.ID
	nowMS := time.Now().UnixMilli()

	// 1. Check same-site direct ID when no next-episode jump is needed.
	if !wantNextAfter && rec.SiteID == siteID && validPlaybackTitlePathID(rec.ItemID) {
		return rec.ItemID
	}

	// 2. Check persistent site_map cache (both hits and negative misses).
	if targetMediaKey != "" {
		if mappedID, checkedMS, found := rt.db.lookupShareWatchSiteMap(siteID, targetMediaKey); found {
			if mappedID != "" {
				return mappedID
			}
			if nowMS-checkedMS < watchSiteMapMissTTL.Milliseconds() {
				return ""
			}
		}
	}

	// 3. Same-site next_item_id fast path if already cached on baseItem.
	if wantNextAfter && rec.SiteID == siteID && validPlaybackTitlePathID(rec.NextItemID) {
		if targetMediaKey != "" {
			rt.db.upsertShareWatchSiteMap(siteID, targetMediaKey, rec.NextItemID, nowMS)
		}
		return rec.NextItemID
	}

	// 4. Live lookup against target site's Emby API (only for canonical cross-server items).
	var foundID string
	var matchedKey string
	if strings.EqualFold(rec.ItemType, "Episode") || rec.SeriesKey != "" {
		foundID, matchedKey = rt.resolveEpisodeOnSite(ctx, inst, upstreamUID, token, userAgent, rec, targetSeason, targetEpisode, wantNextAfter)
	} else {
		foundID = rt.resolveMovieOnSite(ctx, inst, upstreamUID, token, userAgent, rec)
		matchedKey = targetMediaKey
	}

	if foundID != "" {
		// Record under the actual matched canonical key (never poison s1e11 -> s2e1ID on season rollover).
		saveKey := matchedKey
		if saveKey == "" {
			saveKey = targetMediaKey
		}
		if saveKey != "" && !isTempWatchMediaKey(saveKey) {
			rt.db.upsertShareWatchSiteMap(siteID, saveKey, foundID, nowMS)
		}
	} else if targetMediaKey != "" && !isTempWatchMediaKey(targetMediaKey) && ctx.Err() == nil {
		// Only cache negative miss when resolution completed without timeout/cancel so transient timeouts never poison the 15m cache.
		rt.db.upsertShareWatchSiteMap(siteID, targetMediaKey, "", nowMS)
	}
	return foundID
}

func (rt *shareUserRuntime) resolveMovieOnSite(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent string, rec ShareWatchHistoryItem) string {
	// Tier 1: TMDB ProviderId
	if rec.TMDBID != "" {
		if items := queryUpstreamEmbyItems(ctx, inst, upstreamUID, token, userAgent, url.Values{
			"Recursive":           {"true"},
			"IncludeItemTypes":    {"Movie"},
			"AnyProviderIdEquals": {"tmdb." + rec.TMDBID},
			"Fields":              {"ProviderIds"},
			"Limit":               {"5"},
		}); len(items) > 0 {
			if id, _ := items[0]["Id"].(string); validPlaybackTitlePathID(id) {
				return id
			}
		}
	}
	// Tier 2: IMDB ProviderId
	if rec.IMDBID != "" {
		if items := queryUpstreamEmbyItems(ctx, inst, upstreamUID, token, userAgent, url.Values{
			"Recursive":           {"true"},
			"IncludeItemTypes":    {"Movie"},
			"AnyProviderIdEquals": {"imdb." + rec.IMDBID},
			"Fields":              {"ProviderIds"},
			"Limit":               {"5"},
		}); len(items) > 0 {
			if id, _ := items[0]["Id"].(string); validPlaybackTitlePathID(id) {
				return id
			}
		}
	}
	// Tier 3: SearchTerm exact normalized title (+ year when present)
	if strings.TrimSpace(rec.Title) != "" {
		wantNorm := normalizeWatchKeyText(rec.Title)
		items := queryUpstreamEmbyItems(ctx, inst, upstreamUID, token, userAgent, url.Values{
			"Recursive":        {"true"},
			"IncludeItemTypes": {"Movie"},
			"SearchTerm":       {rec.Title},
			"Fields":           {"ProviderIds"},
			"Limit":            {"10"},
		})
		for _, it := range items {
			id, _ := it["Id"].(string)
			if !validPlaybackTitlePathID(id) {
				continue
			}
			tID, iID := extractProviderIDsFromMap(it["ProviderIds"])
			if (rec.TMDBID != "" && tID == rec.TMDBID) || (rec.IMDBID != "" && iID == strings.ToLower(rec.IMDBID)) {
				return id
			}
			name, _ := it["Name"].(string)
			year := jsonIntField(it["ProductionYear"])
			if normalizeWatchKeyText(name) == wantNorm {
				if rec.ProductionYear <= 1800 || year <= 1800 || year == rec.ProductionYear {
					return id
				}
			}
		}
	}
	return ""
}

func (rt *shareUserRuntime) resolveSeriesIDOnSite(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent string, rec ShareWatchHistoryItem) string {
	siteID := inst.Site.ID
	if rec.SiteID == siteID && validPlaybackTitlePathID(rec.SeriesID) {
		return rec.SeriesID
	}
	nowMS := time.Now().UnixMilli()
	if rec.SeriesKey != "" {
		if mappedID, checkedMS, found := rt.db.lookupShareWatchSiteMap(siteID, rec.SeriesKey); found {
			if mappedID != "" {
				return mappedID
			}
			if nowMS-checkedMS < watchSiteMapMissTTL.Milliseconds() {
				return ""
			}
		}
	}

	var foundSeriesID string
	if rec.SeriesTMDBID != "" {
		if items := queryUpstreamEmbyItems(ctx, inst, upstreamUID, token, userAgent, url.Values{
			"Recursive":           {"true"},
			"IncludeItemTypes":    {"Series"},
			"AnyProviderIdEquals": {"tmdb." + rec.SeriesTMDBID},
			"Fields":              {"ProviderIds"},
			"Limit":               {"5"},
		}); len(items) > 0 {
			if id, _ := items[0]["Id"].(string); validPlaybackTitlePathID(id) {
				foundSeriesID = id
			}
		}
	}
	if foundSeriesID == "" && rec.SeriesIMDBID != "" {
		if items := queryUpstreamEmbyItems(ctx, inst, upstreamUID, token, userAgent, url.Values{
			"Recursive":           {"true"},
			"IncludeItemTypes":    {"Series"},
			"AnyProviderIdEquals": {"imdb." + rec.SeriesIMDBID},
			"Fields":              {"ProviderIds"},
			"Limit":               {"5"},
		}); len(items) > 0 {
			if id, _ := items[0]["Id"].(string); validPlaybackTitlePathID(id) {
				foundSeriesID = id
			}
		}
	}
	if foundSeriesID == "" && strings.TrimSpace(rec.SeriesName) != "" {
		wantNorm := normalizeWatchKeyText(rec.SeriesName)
		items := queryUpstreamEmbyItems(ctx, inst, upstreamUID, token, userAgent, url.Values{
			"Recursive":        {"true"},
			"IncludeItemTypes": {"Series"},
			"SearchTerm":       {rec.SeriesName},
			"Fields":           {"ProviderIds"},
			"Limit":            {"10"},
		})
		for _, it := range items {
			id, _ := it["Id"].(string)
			if !validPlaybackTitlePathID(id) {
				continue
			}
			tID, iID := extractProviderIDsFromMap(it["ProviderIds"])
			if (rec.SeriesTMDBID != "" && tID == rec.SeriesTMDBID) || (rec.SeriesIMDBID != "" && iID == strings.ToLower(rec.SeriesIMDBID)) {
				foundSeriesID = id
				break
			}
			name, _ := it["Name"].(string)
			if normalizeWatchKeyText(name) == wantNorm {
				foundSeriesID = id
				break
			}
		}
	}

	if rec.SeriesKey != "" {
		rt.db.upsertShareWatchSiteMap(siteID, rec.SeriesKey, foundSeriesID, nowMS)
	}
	return foundSeriesID
}

func (rt *shareUserRuntime) resolveEpisodeOnSite(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent string, rec ShareWatchHistoryItem, targetSeason, targetEpisode int, wantNextAfter bool) (string, string) {
	seriesID := rt.resolveSeriesIDOnSite(ctx, inst, upstreamUID, token, userAgent, rec)
	if seriesID == "" {
		return "", ""
	}
	siteID := inst.Site.ID
	nowMS := time.Now().UnixMilli()

	var batch []watchSiteMapEntry
	findInEpisodes := func(eps []map[string]any, wantSeason, wantEp int) (string, string) {
		var matchedID, matchedMK string
		for _, ep := range eps {
			id, _ := ep["Id"].(string)
			if !validPlaybackTitlePathID(id) {
				continue
			}
			sNum := jsonIntField(ep["ParentIndexNumber"])
			eNum := jsonIntField(ep["IndexNumber"])
			var epMK string
			if rec.SeriesKey != "" && eNum > 0 {
				epMK = buildEpisodeMediaKey(rec.SeriesKey, sNum, eNum)
				batch = append(batch, watchSiteMapEntry{MediaKey: epMK, ItemID: id})
			}
			if sNum == wantSeason && eNum == wantEp && matchedID == "" {
				matchedID = id
				matchedMK = epMK
			}
		}
		return matchedID, matchedMK
	}

	eps := queryUpstreamShowEpisodes(ctx, inst, upstreamUID, token, userAgent, seriesID, targetSeason, targetEpisode)
	if len(eps) == 0 {
		return "", ""
	}
	matchedID, matchedMK := findInEpisodes(eps, targetSeason, targetEpisode)
	if matchedID == "" && wantNextAfter {
		// Check S+1 E1 on season rollover (fetch S+1 if not present in the first batch).
		matchedID, matchedMK = findInEpisodes(eps, targetSeason+1, 1)
		if matchedID == "" {
			nextSeasonEps := queryUpstreamShowEpisodes(ctx, inst, upstreamUID, token, userAgent, seriesID, targetSeason+1, 1)
			if len(nextSeasonEps) > 0 {
				matchedID, matchedMK = findInEpisodes(nextSeasonEps, targetSeason+1, 1)
			}
		}
	}
	if len(batch) > 0 {
		rt.db.batchUpsertShareWatchSiteMap(siteID, batch, nowMS)
	}
	return matchedID, matchedMK
}

func queryUpstreamEmbyItems(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent string, query url.Values) []map[string]any {
	target := inst.activeUpstreamTarget()
	if inst == nil || inst.egressTransport == nil || target == nil || token == "" || !validPlaybackTitlePathID(upstreamUID) {
		return nil
	}
	endpoint := *target
	endpoint.Path = singleJoiningSlash(target.Path, "/Users/"+upstreamUID+"/Items")
	endpoint.RawPath = ""
	endpoint.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil
	}
	applyUpstreamEmbyJSONHeaders(req, ctx, inst, token, userAgent)
	client := &http.Client{
		Transport: inst.egressTransport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	// #nosec G704 -- authority comes from configured site upstreamTarget; redirects disabled.
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := readDecompressedLimited(resp, playbackTitleBodyLimit)
	if err != nil {
		return nil
	}
	var env struct {
		Items []map[string]any `json:"Items"`
	}
	if json.Unmarshal(data, &env) != nil {
		return nil
	}
	return env.Items
}

func queryUpstreamShowEpisodes(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent, seriesID string, targetSeason, targetEpisode int) []map[string]any {
	target := inst.activeUpstreamTarget()
	if inst == nil || inst.egressTransport == nil || target == nil || token == "" || !validPlaybackTitlePathID(seriesID) {
		return nil
	}
	client := &http.Client{
		Transport: inst.egressTransport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	fetchPage := func(season int, startIndex int) ([]map[string]any, int) {
		endpoint := *target
		endpoint.Path = singleJoiningSlash(target.Path, "/Shows/"+seriesID+"/Episodes")
		endpoint.RawPath = ""
		q := url.Values{}
		q.Set("UserId", upstreamUID)
		q.Set("Fields", "ProviderIds")
		q.Set("Limit", "200")
		if season > 0 {
			q.Set("Season", strconv.Itoa(season))
		}
		if startIndex > 0 {
			q.Set("StartIndex", strconv.Itoa(startIndex))
		}
		endpoint.RawQuery = q.Encode()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			return nil, 0
		}
		applyUpstreamEmbyJSONHeaders(req, ctx, inst, token, userAgent)
		// #nosec G704 -- authority comes from configured site upstreamTarget; redirects disabled.
		resp, err := client.Do(req)
		if err != nil {
			return nil, 0
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, 0
		}
		data, err := readDecompressedLimited(resp, playbackTitleBodyLimit)
		if err != nil {
			return nil, 0
		}
		var env struct {
			Items            []map[string]any `json:"Items"`
			TotalRecordCount int              `json:"TotalRecordCount"`
		}
		if json.Unmarshal(data, &env) != nil {
			return nil, 0
		}
		return env.Items, env.TotalRecordCount
	}

	// Calculate an appropriate starting offset for long-running seasons (>200 episodes, e.g., One Piece/Conan).
	startIdx := 0
	if targetEpisode > 180 {
		startIdx = ((targetEpisode - 1) / 200) * 200
	}
	items, total := fetchPage(targetSeason, startIdx)
	if len(items) == 0 && startIdx > 0 {
		items, total = fetchPage(targetSeason, 0)
		startIdx = 0
	}
	// If season filter returned nothing (some Emby variants expect unfiltered), retry without Season filter.
	if len(items) == 0 && targetSeason > 0 {
		items, total = fetchPage(0, startIdx)
	}
	// If we didn't find the target in the first page and more pages exist, fetch up to 2 additional pages.
	hasTarget := func(list []map[string]any) bool {
		for _, ep := range list {
			if jsonIntField(ep["ParentIndexNumber"]) == targetSeason && jsonIntField(ep["IndexNumber"]) == targetEpisode {
				return true
			}
		}
		return false
	}
	for page := 1; page <= 2 && len(items) > 0 && !hasTarget(items) && startIdx+len(items) < total; page++ {
		more, _ := fetchPage(targetSeason, startIdx+len(items))
		if len(more) == 0 {
			break
		}
		items = append(items, more...)
	}
	return items
}

// ---------------------------------------------------------------------------
// Runtime methods on shareUserRuntime

func (rt *shareUserRuntime) isWatchHistoryIsolated(userID int64) bool {
	if rt == nil || userID <= 0 {
		return false
	}
	rt.mu.RLock()
	st := rt.users[userID]
	isolated := st != nil && st.isolateWatchHistory
	rt.mu.RUnlock()
	return isolated
}

func (rt *shareUserRuntime) flushWatchHistory() {
	if rt == nil || rt.db == nil || rt.watchTracker == nil {
		return
	}
	for _, u := range rt.watchTracker.drainDirty() {
		_, _, _ = rt.db.upsertShareWatchHistoryProgress(u)
	}
}

func (rt *shareUserRuntime) recordPlaybackWatchEvent(ctx context.Context, inst *ProxyInstance, tokenHash string, user *shareUserState, siteID int64, report playbackTitleReport, userAgent string) {
	if rt == nil || rt.db == nil || rt.watchTracker == nil || user == nil || siteID <= 0 {
		return
	}
	itemID := strings.TrimSpace(report.identity.itemID)
	if itemID == "" {
		rt.mu.RLock()
		if act := rt.activity[tokenHash]; act != nil && act.mediaTitle.current != nil {
			itemID = act.mediaTitle.current.identity.itemID
		}
		rt.mu.RUnlock()
	}
	if !validPlaybackTitlePathID(itemID) || isShareSwitchAnyVirtualID(itemID) || isShareProfileAnyVirtualID(itemID) {
		return
	}
	var posTicks int64
	hasPos := false
	if report.hasPositionTicks {
		posTicks = report.positionTicks
		hasPos = true
	} else if report.positionSeconds != nil {
		posTicks = *report.positionSeconds * embyTicksPerSecond
		hasPos = true
	}
	now := report.at
	if now.IsZero() {
		now = time.Now()
	}
	siteName := ""
	if inst != nil {
		siteName = inst.Site.Name
	}
	upsert, shouldFlush := rt.watchTracker.record(
		watchThrottleKey{userID: user.id, siteID: siteID, itemID: itemID},
		siteName, posTicks, hasPos, report.start, report.stop, report.paused, now,
	)
	if !shouldFlush {
		return
	}
	becamePlayed, seriesID, err := rt.db.upsertShareWatchHistoryProgress(upsert)
	if err != nil {
		return
	}
	if becamePlayed || report.stop {
		if rt.pm != nil && rt.pm.homeMetadataCache != nil {
			rt.pm.homeMetadataCache.clear()
		}
	}
	if becamePlayed && seriesID != "" && inst != nil {
		rt.scheduleNextEpisodeLookup(ctx, inst, tokenHash, user.id, siteID, seriesID, itemID, userAgent)
	}
}

func (rt *shareUserRuntime) enrichWatchHistoryFromMetadata(ctx context.Context, inst *ProxyInstance, tokenHash string, userID, siteID int64, itemID string, meta playbackItemMetadata, userAgent string) {
	if rt == nil || rt.db == nil || userID <= 0 || siteID <= 0 {
		return
	}
	siteName := ""
	if inst != nil {
		siteName = inst.Site.Name
	}
	becamePlayed, err := rt.db.enrichShareWatchHistoryMetadata(userID, siteID, siteName, itemID, meta)
	if err != nil {
		return
	}
	if becamePlayed {
		if rt.pm != nil && rt.pm.homeMetadataCache != nil {
			rt.pm.homeMetadataCache.clear()
		}
		if meta.seriesID != "" && inst != nil {
			rt.scheduleNextEpisodeLookup(ctx, inst, tokenHash, userID, siteID, meta.seriesID, itemID, userAgent)
		}
	}
}

func withWatchClientHeadersContext(ctx context.Context, r *http.Request, entry shareSessionEntry) context.Context {
	hdrs := shareHandoffClientHeadersFromContext(ctx)
	if r != nil {
		extracted := extractShareHandoffClientHeaders(r)
		hdrs.ClientName = firstNonEmptyString(extracted.ClientName, hdrs.ClientName)
		hdrs.DeviceName = firstNonEmptyString(extracted.DeviceName, hdrs.DeviceName)
		hdrs.DeviceID = firstNonEmptyString(extracted.DeviceID, hdrs.DeviceID)
		hdrs.ClientVersion = firstNonEmptyString(extracted.ClientVersion, hdrs.ClientVersion)
		hdrs.UserAgent = firstNonEmptyString(extracted.UserAgent, hdrs.UserAgent)
	}
	hdrs.ClientName = firstNonEmptyString(hdrs.ClientName, entry.clientName)
	hdrs.DeviceName = firstNonEmptyString(hdrs.DeviceName, entry.deviceName)
	hdrs.DeviceID = firstNonEmptyString(hdrs.DeviceID, entry.deviceID)
	if hdrs != (shareHandoffClientHeaders{}) {
		return context.WithValue(ctx, shareHandoffClientHeadersKey{}, hdrs)
	}
	return ctx
}

func (rt *shareUserRuntime) scheduleWatchMetadataLookup(ctx context.Context, inst *ProxyInstance, tokenHash string, userID, siteID int64, itemID, userAgent string, fetchNextIfEpisode bool) {
	if rt == nil || inst == nil || inst.fetchPlaybackTitle == nil || rt.playbackTitleSlots == nil || !validPlaybackTitlePathID(itemID) {
		return
	}
	rt.mu.RLock()
	entry, ok := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	if !ok || entry.siteID != siteID || entry.upstreamUID == "" || entry.upstreamToken == "" {
		return
	}
	select {
	case rt.playbackTitleSlots <- struct{}{}:
	default:
		return
	}
	bgCtx := inst.ctx
	if egress, ok := edgeEgressTargetFrom(ctx); ok {
		bgCtx = withEdgeEgressTarget(bgCtx, egress)
	}
	hdrs := shareHandoffClientHeadersFromContext(ctx)
	hdrs.ClientName = firstNonEmptyString(hdrs.ClientName, entry.clientName)
	hdrs.DeviceName = firstNonEmptyString(hdrs.DeviceName, entry.deviceName)
	hdrs.DeviceID = firstNonEmptyString(hdrs.DeviceID, entry.deviceID)
	if hdrs != (shareHandoffClientHeaders{}) {
		bgCtx = context.WithValue(bgCtx, shareHandoffClientHeadersKey{}, hdrs)
	}
	go func() {
		defer func() { <-rt.playbackTitleSlots }()
		lookupCtx, cancel := context.WithTimeout(bgCtx, playbackTitleLookupTimeout)
		defer cancel()
		meta := inst.fetchPlaybackTitle(lookupCtx, entry.upstreamUID, entry.upstreamToken, itemID, userAgent)
		if meta == (playbackItemMetadata{}) || lookupCtx.Err() != nil {
			return
		}
		_, _ = rt.db.enrichShareWatchHistoryMetadata(userID, siteID, inst.Site.Name, itemID, meta)
		if fetchNextIfEpisode && meta.seriesID != "" {
			if nextID := fetchNextEpisodeID(lookupCtx, inst, entry.upstreamUID, entry.upstreamToken, meta.seriesID, itemID, userAgent); nextID != "" {
				_ = rt.db.setShareWatchHistoryNextItem(userID, siteID, itemID, nextID)
			}
		}
	}()
}

func (rt *shareUserRuntime) scheduleNextEpisodeLookup(ctx context.Context, inst *ProxyInstance, tokenHash string, userID, siteID int64, seriesID, itemID, userAgent string) {
	if rt == nil || inst == nil || rt.playbackTitleSlots == nil || !validPlaybackTitlePathID(seriesID) || !validPlaybackTitlePathID(itemID) {
		return
	}
	rt.mu.RLock()
	entry, ok := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	if !ok || entry.siteID != siteID || entry.upstreamUID == "" || entry.upstreamToken == "" {
		return
	}
	select {
	case rt.playbackTitleSlots <- struct{}{}:
	default:
		return
	}
	bgCtx := inst.ctx
	if egress, ok := edgeEgressTargetFrom(ctx); ok {
		bgCtx = withEdgeEgressTarget(bgCtx, egress)
	}
	hdrs := shareHandoffClientHeadersFromContext(ctx)
	hdrs.ClientName = firstNonEmptyString(hdrs.ClientName, entry.clientName)
	hdrs.DeviceName = firstNonEmptyString(hdrs.DeviceName, entry.deviceName)
	hdrs.DeviceID = firstNonEmptyString(hdrs.DeviceID, entry.deviceID)
	if hdrs != (shareHandoffClientHeaders{}) {
		bgCtx = context.WithValue(bgCtx, shareHandoffClientHeadersKey{}, hdrs)
	}
	go func() {
		defer func() { <-rt.playbackTitleSlots }()
		lookupCtx, cancel := context.WithTimeout(bgCtx, playbackTitleLookupTimeout)
		defer cancel()
		if nextID := fetchNextEpisodeID(lookupCtx, inst, entry.upstreamUID, entry.upstreamToken, seriesID, itemID, userAgent); nextID != "" {
			_ = rt.db.setShareWatchHistoryNextItem(userID, siteID, itemID, nextID)
		}
	}()
}

func fetchNextEpisodeID(ctx context.Context, inst *ProxyInstance, upstreamUID, token, seriesID, currentItemID, userAgent string) string {
	target := inst.activeUpstreamTarget()
	if inst == nil || inst.egressTransport == nil || target == nil || token == "" || !validPlaybackTitlePathID(seriesID) || !validPlaybackTitlePathID(currentItemID) {
		return ""
	}
	endpoint := *target
	endpoint.Path = singleJoiningSlash(target.Path, "/Shows/"+seriesID+"/Episodes")
	endpoint.RawPath = ""
	q := url.Values{}
	q.Set("UserId", upstreamUID)
	q.Set("StartItemId", currentItemID)
	q.Set("Limit", "2")
	endpoint.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return ""
	}
	applyUpstreamEmbyJSONHeaders(req, ctx, inst, token, userAgent)
	client := &http.Client{
		Transport: inst.egressTransport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	// #nosec G704 -- authority comes from configured site upstreamTarget; redirects disabled.
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	data, err := readDecompressedLimited(resp, playbackTitleBodyLimit)
	if err != nil {
		return ""
	}
	var payload struct {
		Items []struct {
			ID string `json:"Id"`
		} `json:"Items"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return ""
	}
	for _, ep := range payload.Items {
		if ep.ID != "" && ep.ID != currentItemID && validPlaybackTitlePathID(ep.ID) {
			return ep.ID
		}
	}
	return ""
}

func applyUpstreamEmbyJSONHeaders(req *http.Request, ctx context.Context, inst *ProxyInstance, token, userAgent string) {
	clientHdrs := shareHandoffClientHeadersFromContext(ctx)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("User-Agent", sanitizeShareHandoffUserAgent(firstNonEmptyString(userAgent, clientHdrs.UserAgent)))
	authClient := quoteEmbyAuthValue(clientHdrs.ClientName, defaultUpstreamEmbyClient)
	authDevice := quoteEmbyAuthValue(clientHdrs.DeviceName, defaultUpstreamEmbyDevice)
	rawDeviceID := strings.TrimSpace(clientHdrs.DeviceID)
	if rawDeviceID == "" {
		rawDeviceID = newNeutralEmbyDeviceID()
	}
	authDeviceID := quoteEmbyAuthValue(rawDeviceID, defaultUpstreamEmbyDevice)
	authVersion := quoteEmbyAuthValue(clientHdrs.ClientVersion, defaultUpstreamEmbyClientVersion)
	req.Header.Set("X-Emby-Authorization", fmt.Sprintf(
		`MediaBrowser Client="%s", Device="%s", DeviceId="%s", Version="%s"`,
		authClient, authDevice, authDeviceID, authVersion,
	))
	req.Header.Set("X-Emby-Token", token)
	applyUAHeaderPolicy(req.Header, inst.uaPolicy)
	inst.configuredHeaders.apply(req.Header, req.URL)
}

func readDecompressedLimited(resp *http.Response, limit int64) ([]byte, error) {
	var bodyReader io.Reader = resp.Body
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gr, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		defer gr.Close()
		bodyReader = gr
	}
	data, err := io.ReadAll(io.LimitReader(bodyReader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes", limit)
	}
	return data, nil
}

// ---------------------------------------------------------------------------
// Layer B: Intercept write mutations & serve unified cross-server Resume/NextUp

func (rt *shareUserRuntime) handleIsolatedWatchWrite(w http.ResponseWriter, r *http.Request, inst *ProxyInstance, user *shareUserState, tokenHash string) bool {
	if rt == nil || rt.db == nil || user == nil || inst == nil || r == nil || r.URL == nil {
		return false
	}
	siteID := inst.Site.ID
	isolated := rt.isWatchHistoryIsolated(user.id)
	rt.mu.RLock()
	sessEntry := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	watchCtx := withWatchClientHeadersContext(r.Context(), r, sessEntry)

	if !isolated {
		if allowed, _ := isShareEmbyRequestAllowed(r); !allowed {
			return false
		}
	}
	// 1. PlayedItems mark/unmark: POST/DELETE /Users/{uid}/PlayedItems/{itemId}
	if (r.Method == http.MethodPost || r.Method == http.MethodDelete) && strings.Contains(strings.ToLower(r.URL.Path), "/playeditems/") {
		if itemID, ok := parseEmbyPlayedItemsPath(r.URL.Path); ok && !isShareSwitchAnyVirtualID(itemID) && !isShareProfileAnyVirtualID(itemID) {
			played := r.Method == http.MethodPost
			if !isolated {
				_, _ = rt.db.setShareWatchHistoryPlayed(user.id, siteID, inst.Site.Name, itemID, played, time.Now().UnixMilli())
				rt.scheduleWatchMetadataLookup(watchCtx, inst, tokenHash, user.id, siteID, itemID, r.UserAgent(), played)
				return false
			}
			rec, err := rt.db.setShareWatchHistoryPlayed(user.id, siteID, inst.Site.Name, itemID, played, time.Now().UnixMilli())
			if err != nil {
				writeShareJSONError(w, http.StatusInternalServerError, "观影状态保存失败")
				return true
			}
			if rt.pm != nil && rt.pm.homeMetadataCache != nil {
				rt.pm.homeMetadataCache.clear()
			}
			rt.scheduleWatchMetadataLookup(watchCtx, inst, tokenHash, user.id, siteID, itemID, r.UserAgent(), played)
			isFav := rt.db.isShareFavoriteForSiteItem(user.id, siteID, itemID)
			ud := map[string]any{
				"PlaybackPositionTicks": int64(0),
				"PlayCount":             rec.PlayCount,
				"IsFavorite":            isFav,
				"Played":                rec.Played,
				"Key":                   itemID,
			}
			if rec.Played && rec.LastPlayedAtMS > 0 {
				ud["LastPlayedDate"] = time.UnixMilli(rec.LastPlayedAtMS).UTC().Format(time.RFC3339)
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(ud)
			return true
		}
	}

	// 2. Standard Emby Sessions/Playing, Progress, Stopped
	if r.Method == http.MethodPost && (isSharePlaybackStartRequest(r) || isSharePlaybackProgressRequest(r) || isSharePlaybackStoppedRequest(r)) {
		report, ok := r.Context().Value(playbackTitleReportKey{}).(playbackTitleReport)
		if !ok {
			report, ok = readPlaybackTitleReport(r)
			if ok {
				report.at = time.Now()
			}
		}
		if ok {
			rt.recordPlaybackWatchEvent(watchCtx, inst, tokenHash, user, siteID, report, r.UserAgent())
			if isolated && report.start && validPlaybackTitlePathID(report.identity.itemID) {
				rt.scheduleWatchMetadataLookup(watchCtx, inst, tokenHash, user.id, siteID, report.identity.itemID, r.UserAgent(), false)
			}
		}
		if isolated {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
			return true
		}
		return false
	}

	// 3. Legacy Emby /Users/{uid}/PlayingItems/{itemId}[/Progress]
	if r.Method == http.MethodPost || r.Method == http.MethodDelete {
		if itemID, isProg, ok := parseEmbyLegacyPlayingItemsPath(r.URL.Path); ok {
			var posTicks int64
			hasPos := false
			if rawTicks := queryParamCaseInsensitive(r, "PositionTicks"); rawTicks != "" {
				if parsed, err := strconv.ParseInt(strings.TrimSpace(rawTicks), 10, 64); err == nil && parsed >= 0 {
					posTicks = parsed
					hasPos = true
				}
			}
			var paused *bool
			if rawPaused := queryParamCaseInsensitive(r, "IsPaused"); rawPaused != "" {
				p := strings.EqualFold(strings.TrimSpace(rawPaused), "true")
				paused = &p
			}
			report := playbackTitleReport{
				identity:         playbackTitleIdentity{itemID: itemID},
				start:            r.Method == http.MethodPost && !isProg,
				stop:             r.Method == http.MethodDelete,
				at:               time.Now(),
				positionTicks:    posTicks,
				hasPositionTicks: hasPos,
				paused:           paused,
			}
			rt.recordPlaybackWatchEvent(watchCtx, inst, tokenHash, user, siteID, report, r.UserAgent())
			if report.start {
				rt.scheduleWatchMetadataLookup(watchCtx, inst, tokenHash, user.id, siteID, itemID, r.UserAgent(), false)
			}
			if isolated {
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusNoContent)
				return true
			}
		}
	}
	return false
}

func (rt *shareUserRuntime) handleIsolatedResumeOrNextUp(w http.ResponseWriter, r *http.Request, inst *ProxyInstance, user *shareUserState, tokenHash string) bool {
	if rt == nil || rt.db == nil || user == nil || inst == nil || r == nil || r.URL == nil || r.Method != http.MethodGet {
		return false
	}
	if !rt.isWatchHistoryIsolated(user.id) {
		return false
	}
	kind := classifyEmbyWatchListRequest(r)
	if kind == watchListQueryNone {
		return false
	}

	// Flush in-memory throttled playback progress before reading so home screen refreshes immediately reflect latest position.
	rt.flushWatchHistory()

	limit := 20
	if rawLimit := queryParamCaseInsensitive(r, "Limit"); rawLimit != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(rawLimit)); err == nil && n > 0 {
			limit = min(n, watchHistoryMaxBatchIDs)
		}
	}
	startIndex := 0
	if rawStart := queryParamCaseInsensitive(r, "StartIndex"); rawStart != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(rawStart)); err == nil && n > 0 {
			startIndex = n
		}
	}

	rt.mu.RLock()
	entry, ok := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	if !ok || entry.siteID != inst.Site.ID || entry.upstreamUID == "" || entry.upstreamToken == "" {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	reqCtx := withWatchClientHeadersContext(r.Context(), r, entry)

	includeTypes := parseCSVTokensLower(queryParamCaseInsensitive(r, "IncludeItemTypes"))
	mediaTypes := parseCSVTokensLower(queryParamCaseInsensitive(r, "MediaTypes"))
	searchTerm := strings.ToLower(strings.TrimSpace(queryParamCaseInsensitive(r, "SearchTerm")))

	type resolveJob struct {
		rec           ShareWatchHistoryItem
		targetMedia   string
		targetSeason  int
		targetEpisode int
		wantNextAfter bool
	}
	var jobs []resolveJob

	switch kind {
	case watchListQueryResume, watchListQueryPlayed, watchListQueryRecentHistory:
		var (
			items []ShareWatchHistoryItem
			err   error
		)
		switch kind {
		case watchListQueryPlayed:
			items, err = rt.db.listUserGlobalPlayedItems(user.id, watchHistoryMaxBatchIDs)
		case watchListQueryRecentHistory:
			items, err = rt.db.listUserGlobalHistoryItems(user.id, watchHistoryMaxBatchIDs)
		default:
			items, err = rt.db.listUserGlobalResumeItems(user.id, watchHistoryMaxBatchIDs)
		}
		if err != nil {
			return false
		}
		for _, item := range items {
			if !watchHistoryItemMatchesRequestFilters(item, includeTypes, mediaTypes, searchTerm) {
				continue
			}
			jobs = append(jobs, resolveJob{
				rec:           item,
				targetMedia:   item.MediaKey,
				targetSeason:  item.SeasonNumber,
				targetEpisode: item.EpisodeNumber,
				wantNextAfter: false,
			})
		}
	case watchListQueryNextUp:
		seriesKeyFilter := ""
		if rawSeriesID := strings.TrimSpace(queryParamCaseInsensitive(r, "SeriesId")); rawSeriesID != "" && validPlaybackTitlePathID(rawSeriesID) {
			seriesKeyFilter = rt.resolveSeriesKeyForSiteSeriesID(reqCtx, inst, entry.upstreamUID, entry.upstreamToken, r.UserAgent(), rawSeriesID)
			if seriesKeyFilter == "" {
				writeEmbyEmptyItemsList(w, startIndex)
				return true
			}
		}
		targets, err := rt.db.listUserGlobalNextUpTargets(user.id, seriesKeyFilter, watchHistoryMaxBatchIDs)
		if err != nil {
			return false
		}
		for _, tgt := range targets {
			jobs = append(jobs, resolveJob{
				rec:           tgt.baseItem,
				targetMedia:   tgt.targetMedia,
				targetSeason:  tgt.targetSeason,
				targetEpisode: tgt.targetEpisode,
				wantNextAfter: tgt.wantNextAfter,
			})
		}
	}

	if len(jobs) == 0 {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}

	// Resolve each unified history target into an item_id on the CURRENT site (bounded concurrency + timeout).
	resolvedIDs := make([]string, len(jobs))
	resolveCtx, cancelResolve := context.WithTimeout(reqCtx, watchHistoryResolveTimeout)
	defer cancelResolve()

	sem := make(chan struct{}, watchHistoryResolveConcurrency)
	var wg sync.WaitGroup
	remoteBudget := 0

	for i, job := range jobs {
		// Fast local path without spawning goroutines: same site direct or already cached in site_map.
		if !job.wantNextAfter && job.rec.SiteID == inst.Site.ID && validPlaybackTitlePathID(job.rec.ItemID) {
			resolvedIDs[i] = job.rec.ItemID
			continue
		}
		if job.targetMedia != "" {
			if mappedID, checkedMS, found := rt.db.lookupShareWatchSiteMap(inst.Site.ID, job.targetMedia); found {
				if mappedID != "" {
					resolvedIDs[i] = mappedID
					continue
				}
				if time.Now().UnixMilli()-checkedMS < watchSiteMapMissTTL.Milliseconds() {
					continue
				}
			}
		}
		if job.wantNextAfter && job.rec.SiteID == inst.Site.ID && validPlaybackTitlePathID(job.rec.NextItemID) {
			resolvedIDs[i] = job.rec.NextItemID
			continue
		}
		if remoteBudget >= watchHistoryMaxCrossResolve {
			continue
		}
		remoteBudget++
		wg.Add(1)
		go func(idx int, jb resolveJob) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-resolveCtx.Done():
				return
			}
			resolvedIDs[idx] = rt.resolveItemOnSite(
				resolveCtx, inst, entry.upstreamUID, entry.upstreamToken, r.UserAgent(),
				jb.rec, jb.targetMedia, jb.targetSeason, jb.targetEpisode, jb.wantNextAfter,
			)
		}(i, job)
	}
	wg.Wait()

	// Deduplicate resolved item IDs while preserving the user's exact recency order.
	seen := make(map[string]struct{}, len(resolvedIDs))
	orderedIDs := make([]string, 0, len(resolvedIDs))
	for _, id := range resolvedIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		orderedIDs = append(orderedIDs, id)
	}

	totalCount := len(orderedIDs)
	if startIndex >= totalCount || totalCount == 0 {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	pageIDs := orderedIDs[startIndex:min(startIndex+limit, totalCount)]

	// Single batched upstream fetch for the resolved item IDs on the current site.
	activeTarget := inst.activeUpstreamTarget()
	if activeTarget == nil {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	endpoint := *activeTarget
	endpoint.Path = singleJoiningSlash(activeTarget.Path, "/Users/"+entry.upstreamUID+"/Items")
	endpoint.RawPath = ""
	q := url.Values{}
	q.Set("Ids", strings.Join(pageIDs, ","))
	for _, passKey := range []string{"Fields", "ImageTypeLimit", "EnableImageTypes", "EnableImages", "EnableUserData", "MediaTypes"} {
		if val := queryParamCaseInsensitive(r, passKey); val != "" {
			q.Set(passKey, val)
		}
	}
	if parentID := strings.TrimSpace(queryParamCaseInsensitive(r, "ParentId")); parentID != "" &&
		!isShareSwitchAnyVirtualID(parentID) && !isShareProfileAnyVirtualID(parentID) {
		q.Set("ParentId", parentID)
		q.Set("Recursive", "true")
	}
	if q.Get("EnableUserData") == "" {
		q.Set("EnableUserData", "true")
	}
	endpoint.RawQuery = q.Encode()

	upReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	applyUpstreamEmbyJSONHeaders(upReq, reqCtx, inst, entry.upstreamToken, r.UserAgent())
	client := &http.Client{
		Transport: inst.egressTransport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	// #nosec G704 -- authority comes from configured site upstreamTarget; redirects disabled.
	upResp, err := client.Do(upReq)
	if err != nil {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	defer upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	data, err := readDecompressedLimited(upResp, watchHistoryRewriteBodyLimit)
	if err != nil {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}

	var envelope map[string]any
	if json.Unmarshal(data, &envelope) != nil {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	rawItems, _ := envelope["Items"].([]any)
	byID := make(map[string]map[string]any, len(rawItems))
	for _, elem := range rawItems {
		m, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		if idStr, _ := m["Id"].(string); idStr != "" {
			byID[idStr] = m
		}
	}

	watchIdx, _ := rt.db.loadUserWatchIndexForSite(user.id, inst.Site.ID)
	favIdx, _ := rt.db.loadUserFavoritesIndexForSite(user.id, inst.Site.ID)
	var virtualServerID string
	if routeUserID, isPersonal := shareRouteUserFromContext(r.Context()); isPersonal {
		virtualServerID = rt.personalVirtualServerID(routeUserID)
	}

	var newlyMapped []watchSiteMapEntry
	sorted := make([]any, 0, len(pageIDs))
	for _, id := range pageIDs {
		m, found := byID[id]
		if !found {
			continue
		}
		if _, entries := applyIsolatedUserDataToItem(m, watchIdx, favIdx); len(entries) > 0 {
			newlyMapped = append(newlyMapped, entries...)
		}
		if virtualServerID != "" {
			if _, has := m["ServerId"]; has {
				m["ServerId"] = virtualServerID
			}
		}
		sorted = append(sorted, m)
	}
	if len(newlyMapped) > 0 {
		rt.db.batchUpsertShareWatchSiteMap(inst.Site.ID, newlyMapped, time.Now().UnixMilli())
	}

	if missing := len(pageIDs) - len(sorted); missing > 0 {
		totalCount = max(len(sorted), totalCount-missing)
	}
	envelope["Items"] = sorted
	envelope["TotalRecordCount"] = totalCount
	envelope["StartIndex"] = startIndex
	encoded, err := json.Marshal(envelope)
	if err != nil {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
	return true
}

func (rt *shareUserRuntime) resolveSeriesKeyForSiteSeriesID(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent, seriesID string) string {
	if mapped := rt.db.lookupMediaKeyBySiteItem(inst.Site.ID, seriesID); strings.HasPrefix(mapped, "series:") {
		return mapped
	}
	if inst.fetchPlaybackTitle == nil {
		return ""
	}
	lookupCtx, cancel := context.WithTimeout(ctx, watchHistoryResolveTimeout)
	defer cancel()
	meta := inst.fetchPlaybackTitle(lookupCtx, upstreamUID, token, seriesID, userAgent)
	seriesKey := buildCanonicalSeriesKey(meta.tmdbID, meta.imdbID, firstNonEmptyString(meta.itemName, meta.title))
	if seriesKey != "" {
		rt.db.upsertShareWatchSiteMap(inst.Site.ID, seriesKey, seriesID, time.Now().UnixMilli())
	}
	return seriesKey
}

func writeEmbyEmptyItemsList(w http.ResponseWriter, startIndex int) {
	body := fmt.Sprintf(`{"Items":[],"TotalRecordCount":0,"StartIndex":%d}`, startIndex)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// ---------------------------------------------------------------------------
// Layer B: ModifyResponse UserData isolation & opportunistic cross-server matching

func (rt *shareUserRuntime) shouldForceWatchIsolationIdentity(r *http.Request, user *shareUserState) bool {
	if rt == nil || r == nil || r.URL == nil || user == nil || r.Method != http.MethodGet {
		return false
	}
	if !rt.isWatchHistoryIsolated(user.id) {
		return false
	}
	return isEmbyWatchUserDataPath(r.URL.Path)
}

func (rt *shareUserRuntime) rewriteIsolatedUserDataResponse(resp *http.Response, upstreamBasePath string, user *shareUserState, siteID int64) error {
	if rt == nil || rt.db == nil || resp == nil || resp.Request == nil || resp.Request.URL == nil || user == nil || siteID <= 0 {
		return nil
	}
	if resp.StatusCode != http.StatusOK || resp.Request.Method != http.MethodGet {
		return nil
	}
	if !rt.isWatchHistoryIsolated(user.id) {
		return nil
	}
	relPath := stripUpstreamBasePath(resp.Request.URL.Path, upstreamBasePath)
	if !isEmbyWatchUserDataPath(relPath) {
		return nil
	}
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if !strings.Contains(ct, "json") {
		return nil
	}
	if resp.ContentLength > watchHistoryRewriteBodyLimit {
		return nil
	}

	origBody := resp.Body
	rawBody, err := io.ReadAll(io.LimitReader(origBody, watchHistoryRewriteBodyLimit+1))
	if err != nil {
		_ = origBody.Close()
		return err
	}
	if int64(len(rawBody)) > watchHistoryRewriteBodyLimit {
		// Restore complete un-truncated response stream for large chunked library syncs (>4 MiB).
		resp.Body = struct {
			io.Reader
			io.Closer
		}{Reader: io.MultiReader(bytes.NewReader(rawBody), origBody), Closer: origBody}
		return nil
	}
	_ = origBody.Close()

	decodedBody := rawBody
	wasGzip := strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip")
	if wasGzip {
		gr, gerr := gzip.NewReader(bytes.NewReader(rawBody))
		if gerr != nil {
			resp.Body = io.NopCloser(bytes.NewReader(rawBody))
			return nil
		}
		plain, rerr := io.ReadAll(io.LimitReader(gr, watchHistoryRewriteBodyLimit+1))
		_ = gr.Close()
		if rerr != nil || int64(len(plain)) > watchHistoryRewriteBodyLimit {
			resp.Body = io.NopCloser(bytes.NewReader(rawBody))
			return nil
		}
		decodedBody = plain
	}

	var parsed any
	if json.Unmarshal(decodedBody, &parsed) != nil {
		resp.Body = io.NopCloser(bytes.NewReader(rawBody))
		return nil
	}

	itemMaps := collectEmbyItemMaps(parsed)
	if len(itemMaps) == 0 {
		resp.Body = io.NopCloser(bytes.NewReader(rawBody))
		return nil
	}

	watchIdx, err := rt.db.loadUserWatchIndexForSite(user.id, siteID)
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(rawBody))
		return nil
	}
	favIdx, _ := rt.db.loadUserFavoritesIndexForSite(user.id, siteID)

	changed := false
	var newlyMapped []watchSiteMapEntry
	for _, m := range itemMaps {
		if idStr, _ := m["Id"].(string); idStr == "" || isShareSwitchAnyVirtualID(idStr) || isShareProfileAnyVirtualID(idStr) {
			continue
		}
		if didChange, mapEntries := applyIsolatedUserDataToItem(m, watchIdx, favIdx); didChange {
			changed = true
			if len(mapEntries) > 0 {
				newlyMapped = append(newlyMapped, mapEntries...)
			}
		}
	}
	if len(newlyMapped) > 0 {
		rt.db.batchUpsertShareWatchSiteMap(siteID, newlyMapped, time.Now().UnixMilli())
	}
	if !changed {
		resp.Body = io.NopCloser(bytes.NewReader(rawBody))
		return nil
	}

	rewritten, err := json.Marshal(parsed)
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(rawBody))
		return nil
	}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("ETag")
	resp.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
	resp.ContentLength = int64(len(rewritten))
	resp.Body = io.NopCloser(bytes.NewReader(rewritten))
	return nil
}

func collectEmbyItemMaps(parsed any) []map[string]any {
	switch v := parsed.(type) {
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, elem := range v {
			if m, ok := elem.(map[string]any); ok {
				if _, hasID := m["Id"]; hasID {
					out = append(out, m)
				}
			}
		}
		return out
	case map[string]any:
		if items, ok := v["Items"].([]any); ok {
			out := make([]map[string]any, 0, len(items))
			for _, elem := range items {
				if m, ok := elem.(map[string]any); ok {
					if _, hasID := m["Id"]; hasID {
						out = append(out, m)
					}
				}
			}
			return out
		}
		if _, hasID := v["Id"]; hasID {
			if _, hasUD := v["UserData"]; hasUD {
				return []map[string]any{v}
			}
			if t, _ := v["Type"].(string); t != "" {
				return []map[string]any{v}
			}
		}
	}
	return nil
}

func applyIsolatedUserDataToItem(item map[string]any, watchIdx *userWatchIndex, favIdx *userFavoritesIndex) (bool, []watchSiteMapEntry) {
	idStr, _ := item["Id"].(string)
	if idStr == "" {
		return false, nil
	}
	rec, hasRec, newlyMappedWatch := watchIdx.matchEmbyItem(item)
	favRec, isFav, newlyMappedFav := favIdx.matchEmbyItem(item)

	var mapEntries []watchSiteMapEntry
	if hasRec && newlyMappedWatch && rec.MediaKey != "" {
		mapEntries = append(mapEntries, watchSiteMapEntry{MediaKey: rec.MediaKey, ItemID: idStr})
	}
	if isFav && newlyMappedFav && favRec.MediaKey != "" && (!hasRec || favRec.MediaKey != rec.MediaKey) {
		mapEntries = append(mapEntries, watchSiteMapEntry{MediaKey: favRec.MediaKey, ItemID: idStr})
	}

	itemType, _ := item["Type"].(string)
	typeLow := strings.ToLower(strings.TrimSpace(itemType))
	if typeLow == "series" || typeLow == "season" {
		ud, hasUD := item["UserData"].(map[string]any)
		// Infer total episodes BEFORE clearing upstream UserData fields.
		totalEps := inferContainerTotalEpisodes(item, ud, typeLow == "season")
		var agg *seriesWatchAggregate
		if typeLow == "series" {
			var mappedSeriesKey string
			agg, mappedSeriesKey = watchIdx.matchSeriesAggregate(item)
			if agg != nil && mappedSeriesKey != "" {
				mapEntries = append(mapEntries, watchSiteMapEntry{MediaKey: mappedSeriesKey, ItemID: idStr})
			}
		} else {
			agg = watchIdx.matchSeasonAggregate(item)
		}
		playedCount := 0
		var lastPlayedMS int64
		if agg != nil {
			playedCount = agg.playedCount
			lastPlayedMS = agg.lastPlayedMS
		}
		if hasRec && rec.LastPlayedAtMS > lastPlayedMS {
			lastPlayedMS = rec.LastPlayedAtMS
		}
		if !hasUD || ud == nil {
			if !isFav && !hasRec && playedCount == 0 && lastPlayedMS == 0 {
				return false, mapEntries
			}
			ud = map[string]any{
				"PlaybackPositionTicks": int64(0),
				"Played":                false,
				"PlayCount":             0,
				"IsFavorite":            isFav,
				"Key":                   idStr,
			}
			item["UserData"] = ud
		}
		ud["IsFavorite"] = isFav
		ud["PlaybackPositionTicks"] = int64(0)
		ud["PlayCount"] = 0
		if hasRec && rec.Played {
			ud["Played"] = true
			ud["PlayedPercentage"] = float64(100)
			ud["UnplayedItemCount"] = 0
			ud["PlayCount"] = max(1, rec.PlayCount)
		} else if totalEps > 0 {
			unplayed := max(0, totalEps-playedCount)
			ud["UnplayedItemCount"] = unplayed
			if unplayed == 0 && playedCount > 0 {
				ud["Played"] = true
				ud["PlayedPercentage"] = float64(100)
				ud["PlayCount"] = 1
			} else {
				ud["Played"] = false
				if playedCount > 0 {
					ud["PlayedPercentage"] = float64(int((float64(playedCount)*100.0/float64(totalEps))*10+0.5)) / 10
				} else {
					delete(ud, "PlayedPercentage")
				}
			}
		} else {
			ud["Played"] = false
			delete(ud, "PlayedPercentage")
			delete(ud, "UnplayedItemCount")
		}
		if lastPlayedMS > 0 {
			ud["LastPlayedDate"] = time.UnixMilli(lastPlayedMS).UTC().Format(time.RFC3339)
		} else {
			delete(ud, "LastPlayedDate")
		}
		return true, mapEntries
	}

	ud, ok := item["UserData"].(map[string]any)
	if !ok || ud == nil {
		if !hasRec && !isFav {
			return false, mapEntries
		}
		ud = map[string]any{
			"PlaybackPositionTicks": int64(0),
			"Played":                false,
			"PlayCount":             0,
			"IsFavorite":            isFav,
			"Key":                   idStr,
		}
		item["UserData"] = ud
		if hasRec {
			applyRecordToUserDataMap(ud, rec, item)
		}
		return true, mapEntries
	}
	ud["IsFavorite"] = isFav
	if hasRec {
		applyRecordToUserDataMap(ud, rec, item)
		return true, mapEntries
	}
	// Reset shared upstream watch progress (including Series/Season UnplayedItemCount)
	// and isolate IsFavorite to this user's unified favorites.
	ud["PlaybackPositionTicks"] = int64(0)
	ud["Played"] = false
	ud["PlayCount"] = 0
	delete(ud, "PlayedPercentage")
	delete(ud, "LastPlayedDate")
	delete(ud, "UnplayedItemCount")
	return true, mapEntries
}

func applyRecordToUserDataMap(ud map[string]any, rec ShareWatchHistoryItem, item map[string]any) {
	posTicks := rec.PositionTicks
	if rec.Played {
		posTicks = 0
	}
	ud["PlaybackPositionTicks"] = posTicks
	ud["Played"] = rec.Played
	ud["PlayCount"] = rec.PlayCount
	runtimeTicks := rec.RuntimeTicks
	if runtimeTicks <= 0 {
		if rawRT, ok := item["RunTimeTicks"].(float64); ok && rawRT > 0 {
			runtimeTicks = int64(rawRT)
		}
	}
	if rec.Played {
		ud["PlayedPercentage"] = float64(100)
	} else if pct := computeWatchProgressPercent(posTicks, runtimeTicks, false); pct > 0 {
		ud["PlayedPercentage"] = pct
	} else {
		delete(ud, "PlayedPercentage")
	}
	if rec.LastPlayedAtMS > 0 {
		ud["LastPlayedDate"] = time.UnixMilli(rec.LastPlayedAtMS).UTC().Format(time.RFC3339)
	}
}

// ---------------------------------------------------------------------------
// HTTP Handlers for /api/me/history and /api/share-users/{id}/history

func parseWatchHistoryFilter(r *http.Request) shareWatchHistoryFilter {
	q := r.URL.Query()
	siteID, _ := strconv.ParseInt(strings.TrimSpace(q.Get("site_id")), 10, 64)
	limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(q.Get("offset")))
	return shareWatchHistoryFilter{
		SiteID: siteID,
		Status: strings.TrimSpace(q.Get("status")),
		Query:  strings.TrimSpace(q.Get("q")),
		Limit:  limit,
		Offset: offset,
	}
}

func (a *App) handleShareWatchHistoryAction(w http.ResponseWriter, r *http.Request, user *storedShareUser, subPath string) {
	if a.pm != nil && a.pm.shares != nil {
		a.pm.shares.flushWatchHistory()
	}
	subPath = strings.Trim(subPath, "/")
	if subPath == "" {
		switch r.Method {
		case http.MethodGet:
			resp, err := a.db.listShareWatchHistory(user.ID, parseWatchHistoryFilter(r), user.IsolateWatchHistory)
			if err != nil {
				a.jsonErr(w, http.StatusInternalServerError, "观影记录读取失败")
				return
			}
			a.jsonOK(w, resp)
		case http.MethodDelete:
			siteID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("site_id")), 10, 64)
			deleted, err := a.db.clearShareWatchHistory(user.ID, siteID)
			if err != nil {
				a.jsonErr(w, http.StatusInternalServerError, "清空观影记录失败")
				return
			}
			if a.pm != nil && a.pm.homeMetadataCache != nil {
				a.pm.homeMetadataCache.clear()
			}
			a.jsonOK(w, map[string]any{"deleted": deleted})
		default:
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}

	parts := strings.Split(subPath, "/")
	recordID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || recordID <= 0 {
		a.jsonErr(w, http.StatusNotFound, "not found")
		return
	}
	if len(parts) == 1 {
		if r.Method != http.MethodDelete {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		_, ok, err := a.db.deleteShareWatchHistoryItem(user.ID, recordID)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "删除观影记录失败")
			return
		}
		if !ok {
			a.jsonErr(w, http.StatusNotFound, "观影记录不存在")
			return
		}
		if a.pm != nil && a.pm.homeMetadataCache != nil {
			a.pm.homeMetadataCache.clear()
		}
		a.jsonOK(w, map[string]bool{"deleted": true})
		return
	}
	if len(parts) == 2 && parts[1] == "played" {
		if r.Method != http.MethodPost {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			Played bool `json:"played"`
		}
		if err := decodeJSONBody(w, r, &req); err != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid request")
			return
		}
		_, ok, err := a.db.toggleShareWatchHistoryPlayedByID(user.ID, recordID, req.Played)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "更新观影状态失败")
			return
		}
		if !ok {
			a.jsonErr(w, http.StatusNotFound, "观影记录不存在")
			return
		}
		if a.pm != nil && a.pm.homeMetadataCache != nil {
			a.pm.homeMetadataCache.clear()
		}
		a.jsonOK(w, map[string]any{"updated": true, "played": req.Played})
		return
	}
	a.jsonErr(w, http.StatusNotFound, "not found")
}
