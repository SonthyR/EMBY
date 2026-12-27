package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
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
)

const shareWatchHistorySchemaSQL = `
CREATE TABLE IF NOT EXISTS share_watch_history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	share_user_id INTEGER NOT NULL REFERENCES share_users(id) ON DELETE CASCADE,
	site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	item_id TEXT NOT NULL,
	item_type TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	series_id TEXT NOT NULL DEFAULT '',
	series_name TEXT NOT NULL DEFAULT '',
	season_number INTEGER NOT NULL DEFAULT 0,
	episode_number INTEGER NOT NULL DEFAULT 0,
	position_ticks INTEGER NOT NULL DEFAULT 0,
	runtime_ticks INTEGER NOT NULL DEFAULT 0,
	played INTEGER NOT NULL DEFAULT 0,
	play_count INTEGER NOT NULL DEFAULT 0,
	watched_seconds INTEGER NOT NULL DEFAULT 0,
	next_item_id TEXT NOT NULL DEFAULT '',
	last_played_at_ms INTEGER NOT NULL DEFAULT 0,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(share_user_id, site_id, item_id)
);
CREATE INDEX IF NOT EXISTS idx_share_watch_history_user_recent
	ON share_watch_history(share_user_id, last_played_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_share_watch_history_user_site_resume
	ON share_watch_history(share_user_id, site_id, played, last_played_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_share_watch_history_user_site_series
	ON share_watch_history(share_user_id, site_id, series_id, last_played_at_ms DESC);
`

func ensureShareWatchHistorySchema(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, shareWatchHistorySchemaSQL)
	return err
}

// ShareWatchHistoryItem represents one user's watch progress/history record
// for an Emby item on a specific site.
type ShareWatchHistoryItem struct {
	ID              int64   `json:"id"`
	ShareUserID     int64   `json:"share_user_id,omitempty"`
	SiteID          int64   `json:"site_id"`
	SiteName        string  `json:"site_name"`
	ItemID          string  `json:"item_id"`
	ItemType        string  `json:"item_type"`
	Title           string  `json:"title"`
	SeriesID        string  `json:"series_id,omitempty"`
	SeriesName      string  `json:"series_name,omitempty"`
	SeasonNumber    int     `json:"season_number,omitempty"`
	EpisodeNumber   int     `json:"episode_number,omitempty"`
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

func formatWatchHistoryDisplayTitle(item ShareWatchHistoryItem) string {
	name := strings.TrimSpace(item.Title)
	series := strings.TrimSpace(item.SeriesName)
	if strings.EqualFold(item.ItemType, "Episode") && series != "" {
		if item.SeasonNumber >= 0 && item.EpisodeNumber > 0 {
			ep := fmt.Sprintf("S%02dE%02d", item.SeasonNumber, item.EpisodeNumber)
			if name != "" && !strings.EqualFold(name, series) && !strings.Contains(name, ep) {
				return fmt.Sprintf("%s %s · %s", series, ep, name)
			}
			return fmt.Sprintf("%s %s", series, ep)
		}
		if name != "" && !strings.EqualFold(name, series) {
			return series + " · " + name
		}
		return series
	}
	if name != "" {
		return name
	}
	return item.ItemID
}

// ---------------------------------------------------------------------------
// Database persistence

type watchProgressUpsert struct {
	ShareUserID    int64
	SiteID         int64
	ItemID         string
	PositionTicks  int64
	HasPosition    bool
	WatchedDelta   int64
	MarkStopped    bool
	LastPlayedAtMS int64
}

func (d *DB) upsertShareWatchHistoryProgress(u watchProgressUpsert) (becamePlayed bool, seriesID string, err error) {
	if d == nil || d.db == nil || u.ShareUserID <= 0 || u.SiteID <= 0 || !validPlaybackTitlePathID(u.ItemID) {
		return false, "", nil
	}
	nowMS := u.LastPlayedAtMS
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	posTicks := max(int64(0), u.PositionTicks)
	deltaSec := max(int64(0), u.WatchedDelta)

	var existingRuntime, existingPos int64
	var existingPlayed, existingPlayCount int
	var existingSeriesID string
	scanErr := d.db.QueryRow(
		`SELECT runtime_ticks, position_ticks, played, play_count, series_id FROM share_watch_history WHERE share_user_id=? AND site_id=? AND item_id=?`,
		u.ShareUserID, u.SiteID, u.ItemID,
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
		// User actively resumed or rewound an item; make sure it shows as in-progress.
		if existingPlayed == 1 && (existingRuntime <= 0 || posTicks < existingRuntime*85/100) {
			nextPlayed = 0
		}
	}

	if scanErr == sql.ErrNoRows {
		_, err = d.db.Exec(
			`INSERT INTO share_watch_history(share_user_id, site_id, item_id, position_ticks, played, play_count, watched_seconds, last_played_at_ms, updated_at)
			 VALUES(?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP)`,
			u.ShareUserID, u.SiteID, u.ItemID, nextPos, nextPlayed, nextPlayCount, deltaSec, nowMS,
		)
		if err != nil {
			return false, "", err
		}
		d.pruneShareWatchHistoryForUser(u.ShareUserID)
		return becamePlayed, existingSeriesID, nil
	}

	_, err = d.db.Exec(
		`UPDATE share_watch_history
		 SET position_ticks=?, played=?, play_count=?, watched_seconds=watched_seconds+?, last_played_at_ms=MAX(last_played_at_ms, ?), updated_at=CURRENT_TIMESTAMP
		 WHERE share_user_id=? AND site_id=? AND item_id=?`,
		nextPos, nextPlayed, nextPlayCount, deltaSec, nowMS, u.ShareUserID, u.SiteID, u.ItemID,
	)
	return becamePlayed, existingSeriesID, err
}

func (d *DB) enrichShareWatchHistoryMetadata(userID, siteID int64, itemID string, meta playbackItemMetadata) (becamePlayed bool, err error) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return false, nil
	}
	if meta.title == "" && meta.itemName == "" && meta.runtimeTicks <= 0 && meta.seriesID == "" {
		return false, nil
	}
	var existingPos int64
	var existingPlayed, existingPlayCount int
	scanErr := d.db.QueryRow(
		`SELECT position_ticks, played, play_count FROM share_watch_history WHERE share_user_id=? AND site_id=? AND item_id=?`,
		userID, siteID, itemID,
	).Scan(&existingPos, &existingPlayed, &existingPlayCount)
	if scanErr == sql.ErrNoRows {
		return false, nil
	}
	if scanErr != nil {
		return false, scanErr
	}
	nextPos := existingPos
	nextPlayed := existingPlayed
	nextPlayCount := existingPlayCount
	if meta.runtimeTicks > 0 && existingPlayed == 0 && watchPositionMeetsAutoPlayed(existingPos, meta.runtimeTicks) {
		becamePlayed = true
		nextPlayed = 1
		nextPos = 0
		nextPlayCount = max(existingPlayCount+1, 1)
	}
	title := strings.TrimSpace(meta.itemName)
	if title == "" {
		title = strings.TrimSpace(meta.title)
	}
	_, err = d.db.Exec(
		`UPDATE share_watch_history
		 SET item_type=CASE WHEN ?<>'' THEN ? ELSE item_type END,
		     title=CASE WHEN ?<>'' THEN ? ELSE title END,
		     series_id=CASE WHEN ?<>'' THEN ? ELSE series_id END,
		     series_name=CASE WHEN ?<>'' THEN ? ELSE series_name END,
		     season_number=CASE WHEN ?>0 OR ?<>'' THEN ? ELSE season_number END,
		     episode_number=CASE WHEN ?>0 THEN ? ELSE episode_number END,
		     runtime_ticks=CASE WHEN ?>0 THEN ? ELSE runtime_ticks END,
		     position_ticks=?,
		     played=?,
		     play_count=?,
		     updated_at=CURRENT_TIMESTAMP
		 WHERE share_user_id=? AND site_id=? AND item_id=?`,
		meta.itemType, meta.itemType,
		title, title,
		meta.seriesID, meta.seriesID,
		meta.seriesName, meta.seriesName,
		meta.seasonNumber, meta.seriesID, meta.seasonNumber,
		meta.episodeNumber, meta.episodeNumber,
		meta.runtimeTicks, meta.runtimeTicks,
		nextPos, nextPlayed, nextPlayCount,
		userID, siteID, itemID,
	)
	return becamePlayed, err
}

func (d *DB) setShareWatchHistoryNextItem(userID, siteID int64, itemID, nextItemID string) error {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) || !validPlaybackTitlePathID(nextItemID) {
		return nil
	}
	_, err := d.db.Exec(
		`UPDATE share_watch_history SET next_item_id=?, updated_at=CURRENT_TIMESTAMP WHERE share_user_id=? AND site_id=? AND item_id=?`,
		nextItemID, userID, siteID, itemID,
	)
	return err
}

func (d *DB) setShareWatchHistoryPlayed(userID, siteID int64, itemID string, played bool, nowMS int64) (ShareWatchHistoryItem, error) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return ShareWatchHistoryItem{}, nil
	}
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	var existingPlayCount int
	var existingRuntime int64
	scanErr := d.db.QueryRow(
		`SELECT play_count, runtime_ticks FROM share_watch_history WHERE share_user_id=? AND site_id=? AND item_id=?`,
		userID, siteID, itemID,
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
			`INSERT INTO share_watch_history(share_user_id, site_id, item_id, position_ticks, played, play_count, last_played_at_ms, updated_at)
			 VALUES(?,?,?,0,?,?,?,CURRENT_TIMESTAMP)`,
			userID, siteID, itemID, nextPlayed, nextPlayCount, nowMS,
		)
		if err != nil {
			return ShareWatchHistoryItem{}, err
		}
		d.pruneShareWatchHistoryForUser(userID)
	} else {
		_, err := d.db.Exec(
			`UPDATE share_watch_history
			 SET position_ticks=0, played=?, play_count=?, last_played_at_ms=MAX(last_played_at_ms, ?), updated_at=CURRENT_TIMESTAMP
			 WHERE share_user_id=? AND site_id=? AND item_id=?`,
			nextPlayed, nextPlayCount, nowMS, userID, siteID, itemID,
		)
		if err != nil {
			return ShareWatchHistoryItem{}, err
		}
	}
	return ShareWatchHistoryItem{
		ShareUserID:    userID,
		SiteID:         siteID,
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

func (d *DB) lookupShareWatchHistoryByItemIDs(userID, siteID int64, itemIDs []string) (map[string]ShareWatchHistoryItem, error) {
	result := make(map[string]ShareWatchHistoryItem)
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || len(itemIDs) == 0 {
		return result, nil
	}
	dedup := make([]string, 0, len(itemIDs))
	seen := make(map[string]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		dedup = append(dedup, trimmed)
	}
	if len(dedup) == 0 {
		return result, nil
	}
	idsJSON, err := json.Marshal(dedup)
	if err != nil {
		return nil, err
	}
	rows, err := d.db.Query(
		`SELECT id, item_id, item_type, title, series_id, series_name, season_number, episode_number,
		        position_ticks, runtime_ticks, played, play_count, watched_seconds, next_item_id, last_played_at_ms
		 FROM share_watch_history
		 WHERE share_user_id=? AND site_id=? AND item_id IN (SELECT value FROM json_each(?))`,
		userID, siteID, string(idsJSON),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item ShareWatchHistoryItem
		var played int
		if err := rows.Scan(
			&item.ID, &item.ItemID, &item.ItemType, &item.Title, &item.SeriesID, &item.SeriesName,
			&item.SeasonNumber, &item.EpisodeNumber, &item.PositionTicks, &item.RuntimeTicks,
			&played, &item.PlayCount, &item.WatchedSeconds, &item.NextItemID, &item.LastPlayedAtMS,
		); err != nil {
			return nil, err
		}
		item.ShareUserID = userID
		item.SiteID = siteID
		item.Played = played != 0
		item.ProgressPercent = computeWatchProgressPercent(item.PositionTicks, item.RuntimeTicks, item.Played)
		if item.LastPlayedAtMS > 0 {
			item.LastPlayedAt = time.UnixMilli(item.LastPlayedAtMS).UTC().Format(time.RFC3339)
		}
		result[item.ItemID] = item
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (d *DB) listShareResumeItems(userID, siteID int64, limit int) ([]ShareWatchHistoryItem, error) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 {
		return nil, nil
	}
	if limit <= 0 || limit > watchHistoryMaxBatchIDs {
		limit = 20
	}
	rows, err := d.db.Query(
		`SELECT id, item_id, item_type, title, series_id, series_name, season_number, episode_number,
		        position_ticks, runtime_ticks, played, play_count, watched_seconds, next_item_id, last_played_at_ms
		 FROM share_watch_history
		 WHERE share_user_id=? AND site_id=? AND played=0 AND position_ticks>0
		 ORDER BY last_played_at_ms DESC
		 LIMIT ?`,
		userID, siteID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ShareWatchHistoryItem, 0)
	for rows.Next() {
		var item ShareWatchHistoryItem
		var played int
		if err := rows.Scan(
			&item.ID, &item.ItemID, &item.ItemType, &item.Title, &item.SeriesID, &item.SeriesName,
			&item.SeasonNumber, &item.EpisodeNumber, &item.PositionTicks, &item.RuntimeTicks,
			&played, &item.PlayCount, &item.WatchedSeconds, &item.NextItemID, &item.LastPlayedAtMS,
		); err != nil {
			return nil, err
		}
		item.ShareUserID = userID
		item.SiteID = siteID
		item.Played = played != 0
		item.ProgressPercent = computeWatchProgressPercent(item.PositionTicks, item.RuntimeTicks, item.Played)
		if item.LastPlayedAtMS > 0 {
			item.LastPlayedAt = time.UnixMilli(item.LastPlayedAtMS).UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (d *DB) listShareNextUpItemIDs(userID, siteID int64, seriesIDFilter string, limit int) ([]string, error) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 {
		return nil, nil
	}
	if limit <= 0 || limit > watchHistoryMaxBatchIDs {
		limit = 20
	}
	seriesIDFilter = strings.TrimSpace(seriesIDFilter)
	var rows *sql.Rows
	var err error
	if seriesIDFilter != "" {
		rows, err = d.db.Query(
			`SELECT item_id, series_id, played, position_ticks, next_item_id
			 FROM share_watch_history
			 WHERE share_user_id=? AND site_id=? AND series_id=?
			 ORDER BY last_played_at_ms DESC
			 LIMIT 20`,
			userID, siteID, seriesIDFilter,
		)
	} else {
		rows, err = d.db.Query(
			`SELECT item_id, series_id, played, position_ticks, next_item_id
			 FROM share_watch_history
			 WHERE share_user_id=? AND site_id=? AND series_id<>''
			 ORDER BY last_played_at_ms DESC
			 LIMIT 120`,
			userID, siteID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	seenSeries := make(map[string]struct{})
	seenItems := make(map[string]struct{})
	out := make([]string, 0, limit)
	for rows.Next() {
		var itemID, seriesID, nextItemID string
		var played int
		var positionTicks int64
		if err := rows.Scan(&itemID, &seriesID, &played, &positionTicks, &nextItemID); err != nil {
			return nil, err
		}
		if _, done := seenSeries[seriesID]; done {
			continue
		}
		seenSeries[seriesID] = struct{}{}
		var candidate string
		if played == 0 && positionTicks > 0 {
			candidate = itemID
		} else if played != 0 && strings.TrimSpace(nextItemID) != "" {
			candidate = strings.TrimSpace(nextItemID)
		}
		if candidate == "" {
			continue
		}
		if _, dup := seenItems[candidate]; dup {
			continue
		}
		seenItems[candidate] = struct{}{}
		out = append(out, candidate)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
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

	// 1. Overall summary for this user.
	_ = d.db.QueryRow(
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN played=0 AND position_ticks>0 THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN played=1 THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(watched_seconds), 0)
		 FROM share_watch_history WHERE share_user_id=?`,
		userID,
	).Scan(&resp.Summary.TotalItems, &resp.Summary.WatchingCount, &resp.Summary.PlayedCount, &resp.Summary.TotalWatchedSeconds)

	// 2. Site filter facets.
	siteRows, err := d.db.Query(
		`SELECT h.site_id, COALESCE(s.name, ''), COUNT(*)
		 FROM share_watch_history h
		 LEFT JOIN sites s ON s.id = h.site_id
		 WHERE h.share_user_id=?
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
			opt.SiteName = fmt.Sprintf("站点 #%d", opt.SiteID)
		}
		resp.Sites = append(resp.Sites, opt)
	}
	siteRows.Close()

	// 3. Filtered total & page items (fully static SQL for strict SQL safety).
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
		`SELECT h.id, h.site_id, COALESCE(s.name, ''), h.item_id, h.item_type, h.title,
		        h.series_id, h.series_name, h.season_number, h.episode_number,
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
			&item.ID, &item.SiteID, &item.SiteName, &item.ItemID, &item.ItemType, &item.Title,
			&item.SeriesID, &item.SeriesName, &item.SeasonNumber, &item.EpisodeNumber,
			&item.PositionTicks, &item.RuntimeTicks, &played, &item.PlayCount, &item.WatchedSeconds, &item.LastPlayedAtMS,
		); err != nil {
			return resp, err
		}
		if item.SiteName == "" {
			item.SiteName = fmt.Sprintf("站点 #%d", item.SiteID)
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

func (t *watchHistoryTracker) record(key watchThrottleKey, posTicks int64, hasPos bool, isStart, isStop bool, paused *bool, now time.Time) (watchProgressUpsert, bool) {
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

	// Accumulate real watched seconds (capped at 30s per report interval).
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
// Emby request classification & interception helpers

func isEmbyResumePath(pathValue string) bool {
	p := normalizeEmbyRelativePath(pathValue)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	return len(segs) == 4 && segs[0] == "users" && segs[1] != "" && segs[2] == "items" && segs[3] == "resume"
}

func isEmbyNextUpPath(pathValue string) bool {
	return normalizeEmbyRelativePath(pathValue) == "/shows/nextup"
}

// parseEmbyPlayedItemsPath matches POST/DELETE /Users/{uid}/PlayedItems/{itemId}.
func parseEmbyPlayedItemsPath(pathValue string) (string, bool) {
	p := normalizeEmbyRelativePath(pathValue)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(segs) == 4 && segs[0] == "users" && segs[1] != "" && segs[2] == "playeditems" && segs[3] != "" {
		// Preserve original item ID casing from the raw URL path!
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

// parseEmbyLegacyPlayingItemsPath matches legacy Emby endpoints:
// POST/DELETE /Users/{uid}/PlayingItems/{itemId} and
// POST /Users/{uid}/PlayingItems/{itemId}/Progress.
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
		// Try resolving from currently playing item in activity state (e.g. Stopped without ItemId).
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
	upsert, shouldFlush := rt.watchTracker.record(
		watchThrottleKey{userID: user.id, siteID: siteID, itemID: itemID},
		posTicks, hasPos, report.start, report.stop, report.paused, now,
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
			rt.pm.homeMetadataCache.invalidateSite(siteID)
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
	becamePlayed, err := rt.db.enrichShareWatchHistoryMetadata(userID, siteID, itemID, meta)
	if err != nil {
		return
	}
	if becamePlayed {
		if rt.pm != nil && rt.pm.homeMetadataCache != nil {
			rt.pm.homeMetadataCache.invalidateSite(siteID)
		}
		if meta.seriesID != "" && inst != nil {
			rt.scheduleNextEpisodeLookup(ctx, inst, tokenHash, userID, siteID, meta.seriesID, itemID, userAgent)
		}
	}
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
	if hdrs := shareHandoffClientHeadersFromContext(ctx); hdrs != (shareHandoffClientHeaders{}) {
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
		_, _ = rt.db.enrichShareWatchHistoryMetadata(userID, siteID, itemID, meta)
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
	if hdrs := shareHandoffClientHeadersFromContext(ctx); hdrs != (shareHandoffClientHeaders{}) {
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
	if inst == nil || inst.egressTransport == nil || inst.upstreamTarget == nil || token == "" || !validPlaybackTitlePathID(seriesID) || !validPlaybackTitlePathID(currentItemID) {
		return ""
	}
	endpoint := *inst.upstreamTarget
	endpoint.Path = singleJoiningSlash(inst.upstreamTarget.Path, "/Shows/"+seriesID+"/Episodes")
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
	// #nosec G704 -- authority comes from the configured site target; validated IDs only extend path/query and redirects are disabled.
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
// Layer B: Intercept write mutations & serve isolated Resume/NextUp

func (rt *shareUserRuntime) handleIsolatedWatchWrite(w http.ResponseWriter, r *http.Request, inst *ProxyInstance, user *shareUserState, tokenHash string) bool {
	if rt == nil || rt.db == nil || user == nil || inst == nil || r == nil || r.URL == nil {
		return false
	}
	siteID := inst.Site.ID
	isolated := rt.isWatchHistoryIsolated(user.id)

	// 1. PlayedItems mark/unmark: POST/DELETE /Users/{uid}/PlayedItems/{itemId}
	if (r.Method == http.MethodPost || r.Method == http.MethodDelete) && strings.Contains(strings.ToLower(r.URL.Path), "/playeditems/") {
		if itemID, ok := parseEmbyPlayedItemsPath(r.URL.Path); ok && !isShareSwitchAnyVirtualID(itemID) && !isShareProfileAnyVirtualID(itemID) {
			played := r.Method == http.MethodPost
			if !isolated {
				// Non-isolated: let upstream handle it, and record passively after handler succeeds via context callback?
				// We record right away with best-effort since PlayedItems is idempotent and tiny.
				_, _ = rt.db.setShareWatchHistoryPlayed(user.id, siteID, itemID, played, time.Now().UnixMilli())
				rt.scheduleWatchMetadataLookup(r.Context(), inst, tokenHash, user.id, siteID, itemID, r.UserAgent(), played)
				return false
			}
			rec, err := rt.db.setShareWatchHistoryPlayed(user.id, siteID, itemID, played, time.Now().UnixMilli())
			if err != nil {
				writeShareJSONError(w, http.StatusInternalServerError, "观影状态保存失败")
				return true
			}
			if rt.pm != nil && rt.pm.homeMetadataCache != nil {
				rt.pm.homeMetadataCache.invalidateSite(siteID)
			}
			rt.scheduleWatchMetadataLookup(r.Context(), inst, tokenHash, user.id, siteID, itemID, r.UserAgent(), played)
			ud := map[string]any{
				"PlaybackPositionTicks": int64(0),
				"PlayCount":             rec.PlayCount,
				"IsFavorite":            false,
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
			rt.recordPlaybackWatchEvent(r.Context(), inst, tokenHash, user, siteID, report, r.UserAgent())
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
			rt.recordPlaybackWatchEvent(r.Context(), inst, tokenHash, user, siteID, report, r.UserAgent())
			if report.start {
				rt.scheduleWatchMetadataLookup(r.Context(), inst, tokenHash, user.id, siteID, itemID, r.UserAgent(), false)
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
	isResume := isEmbyResumePath(r.URL.Path)
	isNextUp := !isResume && isEmbyNextUpPath(r.URL.Path)
	if !isResume && !isNextUp {
		return false
	}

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

	var orderedIDs []string
	if isResume {
		items, err := rt.db.listShareResumeItems(user.id, inst.Site.ID, watchHistoryMaxBatchIDs)
		if err != nil {
			return false
		}
		for _, item := range items {
			orderedIDs = append(orderedIDs, item.ItemID)
		}
	} else {
		seriesFilter := queryParamCaseInsensitive(r, "SeriesId")
		ids, err := rt.db.listShareNextUpItemIDs(user.id, inst.Site.ID, seriesFilter, watchHistoryMaxBatchIDs)
		if err != nil {
			return false
		}
		orderedIDs = ids
	}

	totalCount := len(orderedIDs)
	if startIndex >= totalCount || totalCount == 0 {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	pageIDs := orderedIDs[startIndex:min(startIndex+limit, totalCount)]

	rt.mu.RLock()
	entry, ok := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	if !ok || entry.upstreamUID == "" || entry.upstreamToken == "" {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}

	// Single batched upstream lookup for the user's own Resume / NextUp item IDs.
	endpoint := *inst.upstreamTarget
	endpoint.Path = singleJoiningSlash(inst.upstreamTarget.Path, "/Users/"+entry.upstreamUID+"/Items")
	endpoint.RawPath = ""
	q := url.Values{}
	q.Set("Ids", strings.Join(pageIDs, ","))
	for _, passKey := range []string{"Fields", "ImageTypeLimit", "EnableImageTypes", "EnableImages", "EnableUserData", "MediaTypes"} {
		if val := queryParamCaseInsensitive(r, passKey); val != "" {
			q.Set(passKey, val)
		}
	}
	if q.Get("EnableUserData") == "" {
		q.Set("EnableUserData", "true")
	}
	endpoint.RawQuery = q.Encode()

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, endpoint.String(), nil)
	if err != nil {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}
	applyUpstreamEmbyJSONHeaders(upReq, r.Context(), inst, entry.upstreamToken, r.UserAgent())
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

	historyMap, _ := rt.db.lookupShareWatchHistoryByItemIDs(user.id, inst.Site.ID, pageIDs)
	var virtualServerID string
	if routeUserID, isPersonal := shareRouteUserFromContext(r.Context()); isPersonal {
		virtualServerID = rt.personalVirtualServerID(routeUserID)
	}

	sorted := make([]any, 0, len(pageIDs))
	for _, id := range pageIDs {
		m, found := byID[id]
		if !found {
			continue
		}
		applyIsolatedUserDataToItem(m, historyMap)
		if virtualServerID != "" {
			if _, has := m["ServerId"]; has {
				m["ServerId"] = virtualServerID
			}
		}
		sorted = append(sorted, m)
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

func writeEmbyEmptyItemsList(w http.ResponseWriter, startIndex int) {
	body := fmt.Sprintf(`{"Items":[],"TotalRecordCount":0,"StartIndex":%d}`, startIndex)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// ---------------------------------------------------------------------------
// Layer B: ModifyResponse UserData isolation for general Emby item endpoints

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

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, watchHistoryRewriteBodyLimit+1))
	_ = resp.Body.Close()
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(rawBody))
		return nil
	}
	if int64(len(rawBody)) > watchHistoryRewriteBodyLimit {
		resp.Body = io.NopCloser(bytes.NewReader(rawBody))
		return nil
	}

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

	ids := make([]string, 0, len(itemMaps))
	for _, m := range itemMaps {
		if idStr, _ := m["Id"].(string); idStr != "" && !isShareSwitchAnyVirtualID(idStr) && !isShareProfileAnyVirtualID(idStr) {
			ids = append(ids, idStr)
		}
	}
	historyMap, err := rt.db.lookupShareWatchHistoryByItemIDs(user.id, siteID, ids)
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(rawBody))
		return nil
	}

	changed := false
	for _, m := range itemMaps {
		if idStr, _ := m["Id"].(string); idStr == "" || isShareSwitchAnyVirtualID(idStr) || isShareProfileAnyVirtualID(idStr) {
			continue
		}
		if applyIsolatedUserDataToItem(m, historyMap) {
			changed = true
		}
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

func applyIsolatedUserDataToItem(item map[string]any, historyMap map[string]ShareWatchHistoryItem) bool {
	idStr, _ := item["Id"].(string)
	if idStr == "" {
		return false
	}
	ud, ok := item["UserData"].(map[string]any)
	if !ok || ud == nil {
		// Only inject UserData if we have local watch state or item already exposed UserData.
		rec, hasRec := historyMap[idStr]
		if !hasRec {
			return false
		}
		ud = map[string]any{"IsFavorite": false, "Key": idStr}
		item["UserData"] = ud
		applyRecordToUserDataMap(ud, rec, item)
		return true
	}
	rec, hasRec := historyMap[idStr]
	if hasRec {
		applyRecordToUserDataMap(ud, rec, item)
		return true
	}
	// Reset shared upstream watch progress while preserving IsFavorite and Key.
	ud["PlaybackPositionTicks"] = int64(0)
	ud["Played"] = false
	ud["PlayCount"] = 0
	delete(ud, "PlayedPercentage")
	delete(ud, "LastPlayedDate")
	return true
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
				if siteID > 0 {
					a.pm.homeMetadataCache.invalidateSite(siteID)
				} else {
					a.pm.homeMetadataCache.clear()
				}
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
		siteID, ok, err := a.db.deleteShareWatchHistoryItem(user.ID, recordID)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "删除观影记录失败")
			return
		}
		if !ok {
			a.jsonErr(w, http.StatusNotFound, "观影记录不存在")
			return
		}
		if siteID > 0 && a.pm != nil && a.pm.homeMetadataCache != nil {
			a.pm.homeMetadataCache.invalidateSite(siteID)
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
		siteID, ok, err := a.db.toggleShareWatchHistoryPlayedByID(user.ID, recordID, req.Played)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "更新观影状态失败")
			return
		}
		if !ok {
			a.jsonErr(w, http.StatusNotFound, "观影记录不存在")
			return
		}
		if siteID > 0 && a.pm != nil && a.pm.homeMetadataCache != nil {
			a.pm.homeMetadataCache.invalidateSite(siteID)
		}
		a.jsonOK(w, map[string]any{"updated": true, "played": req.Played})
		return
	}
	a.jsonErr(w, http.StatusNotFound, "not found")
}
