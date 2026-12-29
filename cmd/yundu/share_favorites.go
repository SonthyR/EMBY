package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	shareFavoritesMaxRowsPerUser     = 1000
	shareFavoritesMaxBatchIDs        = 60
	shareFavoritesMaxCrossResolve    = 12
	shareFavoritesResolveConcurrency = 4
)

var shareFavoritesWriteMu sync.Mutex

const shareFavoritesSchemaSQL = `
CREATE TABLE IF NOT EXISTS share_favorites (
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
	favorited_at_ms INTEGER NOT NULL DEFAULT 0,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(share_user_id, media_key)
);
CREATE INDEX IF NOT EXISTS idx_share_favorites_user_recent
	ON share_favorites(share_user_id, favorited_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_share_favorites_user_type
	ON share_favorites(share_user_id, item_type, favorited_at_ms DESC);
`

func ensureShareFavoritesSchema(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, shareFavoritesSchemaSQL)
	return err
}

// ---------------------------------------------------------------------------
// Data DTOs

// ShareFavoriteItem represents one user's unified cross-server favorite / watchlist entry.
type ShareFavoriteItem struct {
	ID             int64  `json:"id"`
	ShareUserID    int64  `json:"share_user_id,omitempty"`
	MediaKey       string `json:"media_key,omitempty"`
	SeriesKey      string `json:"-"`
	SiteID         int64  `json:"site_id"`
	SiteName       string `json:"site_name"`
	ItemID         string `json:"item_id"`
	ItemType       string `json:"item_type"`
	Title          string `json:"title"`
	SeriesID       string `json:"series_id,omitempty"`
	SeriesName     string `json:"series_name,omitempty"`
	SeasonNumber   int    `json:"season_number,omitempty"`
	EpisodeNumber  int    `json:"episode_number,omitempty"`
	ProductionYear int    `json:"production_year,omitempty"`
	TMDBID         string `json:"tmdb_id,omitempty"`
	IMDBID         string `json:"imdb_id,omitempty"`
	SeriesTMDBID   string `json:"series_tmdb_id,omitempty"`
	SeriesIMDBID   string `json:"series_imdb_id,omitempty"`
	FavoritedAtMS  int64  `json:"favorited_at_ms"`
	FavoritedAt    string `json:"favorited_at,omitempty"`
}

type ShareFavoritesSummary struct {
	TotalItems   int `json:"total_items"`
	MovieCount   int `json:"movie_count"`
	SeriesCount  int `json:"series_count"`
	EpisodeCount int `json:"episode_count"`
	OtherCount   int `json:"other_count"`
}

type ShareFavoritesResponse struct {
	Items               []ShareFavoriteItem           `json:"items"`
	Total               int                           `json:"total"`
	Summary             ShareFavoritesSummary         `json:"summary"`
	Sites               []ShareWatchHistorySiteOption `json:"sites"`
	IsolateWatchHistory bool                          `json:"isolate_watch_history"`
}

type shareFavoritesFilter struct {
	SiteID   int64
	ItemType string // "", "all", "movie", "series", "episode", "other"
	Query    string
	Limit    int
	Offset   int
}

// ---------------------------------------------------------------------------
// Database persistence

func (d *DB) resolveUserFavoriteMediaKeyForSiteItem(userID, siteID int64, itemID string) string {
	if mapped := d.lookupMediaKeyBySiteItem(siteID, itemID); mapped != "" {
		return mapped
	}
	var key string
	if err := d.db.QueryRow(
		`SELECT media_key FROM share_favorites WHERE share_user_id=? AND site_id=? AND item_id=? LIMIT 1`,
		userID, siteID, itemID,
	).Scan(&key); err == nil && key != "" {
		return key
	}
	return tempWatchMediaKey(siteID, itemID)
}

func (d *DB) upsertShareFavorite(userID, siteID int64, siteName, itemID string, nowMS int64) (ShareFavoriteItem, error) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return ShareFavoriteItem{}, nil
	}
	shareFavoritesWriteMu.Lock()
	defer shareFavoritesWriteMu.Unlock()

	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	mediaKey := d.resolveUserFavoriteMediaKeyForSiteItem(userID, siteID, itemID)
	siteName = d.siteNameSnapshot(siteID, siteName)

	var existingID int64
	scanErr := d.db.QueryRow(
		`SELECT id FROM share_favorites WHERE share_user_id=? AND media_key=?`,
		userID, mediaKey,
	).Scan(&existingID)
	if scanErr != nil && scanErr != sql.ErrNoRows {
		return ShareFavoriteItem{}, scanErr
	}

	if scanErr == sql.ErrNoRows {
		res, err := d.db.Exec(
			`INSERT INTO share_favorites(
				share_user_id, media_key, site_id, site_name, item_id, favorited_at_ms, updated_at
			) VALUES(?,?,?,?,?,?,CURRENT_TIMESTAMP)`,
			userID, mediaKey, siteID, siteName, itemID, nowMS,
		)
		if err != nil {
			return ShareFavoriteItem{}, err
		}
		existingID, _ = res.LastInsertId()
		d.upsertShareWatchSiteMap(siteID, mediaKey, itemID, nowMS)
		d.pruneShareFavoritesForUser(userID)
	} else {
		_, err := d.db.Exec(
			`UPDATE share_favorites
			 SET site_id=?, site_name=CASE WHEN ?<>'' THEN ? ELSE site_name END, item_id=?,
			     favorited_at_ms=MAX(favorited_at_ms, ?), updated_at=CURRENT_TIMESTAMP
			 WHERE share_user_id=? AND media_key=?`,
			siteID, siteName, siteName, itemID, nowMS, userID, mediaKey,
		)
		if err != nil {
			return ShareFavoriteItem{}, err
		}
		d.upsertShareWatchSiteMap(siteID, mediaKey, itemID, nowMS)
	}

	return ShareFavoriteItem{
		ID:            existingID,
		ShareUserID:   userID,
		MediaKey:      mediaKey,
		SiteID:        siteID,
		SiteName:      siteName,
		ItemID:        itemID,
		FavoritedAtMS: nowMS,
		FavoritedAt:   time.UnixMilli(nowMS).UTC().Format(time.RFC3339),
	}, nil
}

func canonicalKeysForMetadata(siteID int64, itemID string, meta playbackItemMetadata) (canonicalKey, seriesKey, title string) {
	title = strings.TrimSpace(meta.itemName)
	if title == "" {
		title = strings.TrimSpace(meta.title)
	}
	switch strings.ToLower(strings.TrimSpace(meta.itemType)) {
	case "series":
		seriesKey = buildCanonicalSeriesKey(firstNonEmptyString(meta.tmdbID, meta.seriesTmdbID), firstNonEmptyString(meta.imdbID, meta.seriesImdbID), firstNonEmptyString(title, meta.seriesName))
	case "episode", "season":
		seriesKey = buildCanonicalSeriesKey(meta.seriesTmdbID, meta.seriesImdbID, meta.seriesName)
	}
	canonicalKey = buildCanonicalMediaKey(
		meta.itemType, title, meta.productionYear,
		meta.tmdbID, meta.imdbID,
		meta.seriesTmdbID, meta.seriesImdbID, meta.seriesName,
		meta.seasonNumber, meta.episodeNumber,
		siteID, itemID,
	)
	return canonicalKey, seriesKey, title
}

func (d *DB) enrichShareFavoriteMetadata(userID, siteID int64, siteName, itemID string, meta playbackItemMetadata) error {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return nil
	}
	if meta.title == "" && meta.itemName == "" && meta.seriesID == "" && meta.tmdbID == "" && meta.imdbID == "" && meta.itemType == "" {
		return nil
	}
	shareFavoritesWriteMu.Lock()
	defer shareFavoritesWriteMu.Unlock()

	nowMS := time.Now().UnixMilli()
	canonicalKey, seriesKey, title := canonicalKeysForMetadata(siteID, itemID, meta)
	tempKey := tempWatchMediaKey(siteID, itemID)
	siteName = d.siteNameSnapshot(siteID, siteName)

	type rowState struct {
		id            int64
		favoritedAtMS int64
	}
	readRow := func(k string) (*rowState, error) {
		var s rowState
		err := d.db.QueryRow(
			`SELECT id, favorited_at_ms FROM share_favorites WHERE share_user_id=? AND media_key=?`,
			userID, k,
		).Scan(&s.id, &s.favoritedAtMS)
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
		return err
	}
	var tempRow *rowState
	if tempKey != canonicalKey {
		tempRow, err = readRow(tempKey)
		if err != nil {
			return err
		}
	}
	if canonRow == nil && tempRow == nil {
		// Favorite may have been removed before async enrichment completed.
		return nil
	}

	var finalFavMS int64
	switch {
	case canonRow != nil && tempRow != nil:
		finalFavMS = max(canonRow.favoritedAtMS, tempRow.favoritedAtMS)
		_, _ = d.db.Exec(`DELETE FROM share_favorites WHERE id=?`, tempRow.id)
		_, _ = d.db.Exec(`DELETE FROM share_watch_site_map WHERE site_id=? AND media_key=?`, siteID, tempKey)
	case canonRow != nil:
		finalFavMS = canonRow.favoritedAtMS
	default:
		finalFavMS = tempRow.favoritedAtMS
		if _, err := d.db.Exec(`UPDATE share_favorites SET media_key=? WHERE id=?`, canonicalKey, tempRow.id); err != nil {
			return err
		}
		_, _ = d.db.Exec(`DELETE FROM share_watch_site_map WHERE site_id=? AND media_key=?`, siteID, tempKey)
	}

	seriesID := meta.seriesID
	seriesName := meta.seriesName
	seriesTmdbID := meta.seriesTmdbID
	seriesImdbID := meta.seriesImdbID
	if strings.EqualFold(meta.itemType, "Series") {
		if seriesID == "" {
			seriesID = itemID
		}
		if seriesName == "" {
			seriesName = title
		}
		if seriesTmdbID == "" {
			seriesTmdbID = meta.tmdbID
		}
		if seriesImdbID == "" {
			seriesImdbID = meta.imdbID
		}
	}

	_, err = d.db.Exec(
		`UPDATE share_favorites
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
		     favorited_at_ms=MAX(favorited_at_ms, ?),
		     updated_at=CURRENT_TIMESTAMP
		 WHERE share_user_id=? AND media_key=?`,
		seriesKey, seriesKey,
		siteID,
		siteName, siteName,
		itemID,
		meta.itemType, meta.itemType,
		title, title,
		seriesID, seriesID,
		seriesName, seriesName,
		meta.seasonNumber, meta.seriesID, meta.seasonNumber,
		meta.episodeNumber, meta.episodeNumber,
		meta.productionYear, meta.productionYear,
		meta.tmdbID, meta.tmdbID,
		meta.imdbID, meta.imdbID,
		seriesTmdbID, seriesTmdbID,
		seriesImdbID, seriesImdbID,
		finalFavMS,
		userID, canonicalKey,
	)
	if err == nil {
		d.upsertShareWatchSiteMap(siteID, canonicalKey, itemID, nowMS)
		if seriesKey != "" && validPlaybackTitlePathID(seriesID) {
			d.upsertShareWatchSiteMap(siteID, seriesKey, seriesID, nowMS)
		}
	}
	return err
}

func (d *DB) deleteShareFavoriteBySiteItem(userID, siteID int64, itemID string) (bool, error) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return false, nil
	}
	shareFavoritesWriteMu.Lock()
	defer shareFavoritesWriteMu.Unlock()

	mappedKey := d.lookupMediaKeyBySiteItem(siteID, itemID)
	tempKey := tempWatchMediaKey(siteID, itemID)

	res, err := d.db.Exec(
		`DELETE FROM share_favorites
		 WHERE share_user_id=?
		   AND ((site_id=? AND item_id=?) OR media_key=? OR (?<>'' AND media_key=?))`,
		userID, siteID, itemID, tempKey, mappedKey, mappedKey,
	)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

func (d *DB) deleteShareFavoriteByMetadata(userID, siteID int64, itemID string, meta playbackItemMetadata) (bool, error) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return false, nil
	}
	canonicalKey, _, title := canonicalKeysForMetadata(siteID, itemID, meta)
	nowMS := time.Now().UnixMilli()
	if canonicalKey != "" && !isTempWatchMediaKey(canonicalKey) {
		d.upsertShareWatchSiteMap(siteID, canonicalKey, itemID, nowMS)
	}

	shareFavoritesWriteMu.Lock()
	defer shareFavoritesWriteMu.Unlock()

	res, err := d.db.Exec(
		`DELETE FROM share_favorites WHERE share_user_id=? AND media_key=?`,
		userID, canonicalKey,
	)
	if err != nil {
		return false, err
	}
	if affected, _ := res.RowsAffected(); affected > 0 {
		return true, nil
	}

	// Secondary match by provider IDs or normalized title for cases where Site A lacked TMDB/IMDB.
	rows, err := d.db.Query(
		`SELECT id, media_key, item_type, title, series_name, season_number, episode_number, production_year, tmdb_id, imdb_id
		 FROM share_favorites WHERE share_user_id=?`,
		userID,
	)
	if err != nil {
		return false, err
	}
	var matchedID int64
	var matchedKey string
	normTitle := normalizeWatchKeyText(title)
	normSeries := normalizeWatchKeyText(meta.seriesName)
	for rows.Next() {
		var id int64
		var mk, itype, rTitle, rSeries, rTMDB, rIMDB string
		var rSeason, rEp, rYear int
		if rows.Scan(&id, &mk, &itype, &rTitle, &rSeries, &rSeason, &rEp, &rYear, &rTMDB, &rIMDB) != nil {
			continue
		}
		if itype != "" && meta.itemType != "" && !strings.EqualFold(itype, meta.itemType) {
			continue
		}
		if meta.tmdbID != "" && rTMDB == meta.tmdbID {
			matchedID, matchedKey = id, mk
			break
		}
		if meta.imdbID != "" && strings.EqualFold(rIMDB, meta.imdbID) {
			matchedID, matchedKey = id, mk
			break
		}
		if strings.EqualFold(meta.itemType, "Episode") {
			if normSeries != "" && normalizeWatchKeyText(rSeries) == normSeries && rSeason == meta.seasonNumber && rEp == meta.episodeNumber && meta.episodeNumber > 0 {
				matchedID, matchedKey = id, mk
				break
			}
		} else if strings.EqualFold(meta.itemType, "Season") {
			if normSeries != "" && normalizeWatchKeyText(rSeries) == normSeries && meta.seasonNumber > 0 && rSeason == meta.seasonNumber {
				matchedID, matchedKey = id, mk
				break
			}
		} else if normTitle != "" && normalizeWatchKeyText(rTitle) == normTitle {
			if meta.productionYear <= 1800 || rYear <= 1800 || meta.productionYear == rYear {
				matchedID, matchedKey = id, mk
				break
			}
		}
	}
	rows.Close()
	if matchedID <= 0 {
		return false, nil
	}
	res, err = d.db.Exec(`DELETE FROM share_favorites WHERE id=? AND share_user_id=?`, matchedID, userID)
	if err != nil {
		return false, err
	}
	if matchedKey != "" && !isTempWatchMediaKey(matchedKey) {
		d.upsertShareWatchSiteMap(siteID, matchedKey, itemID, nowMS)
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

func (d *DB) isShareFavoriteForSiteItem(userID, siteID int64, itemID string) bool {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return false
	}
	mappedKey := d.lookupMediaKeyBySiteItem(siteID, itemID)
	tempKey := tempWatchMediaKey(siteID, itemID)
	var found int
	err := d.db.QueryRow(
		`SELECT 1 FROM share_favorites
		 WHERE share_user_id=?
		   AND ((site_id=? AND item_id=?) OR media_key=? OR (?<>'' AND media_key=?))
		 LIMIT 1`,
		userID, siteID, itemID, tempKey, mappedKey, mappedKey,
	).Scan(&found)
	return err == nil && found == 1
}

func (d *DB) getShareWatchProgressForSiteItem(userID, siteID int64, itemID string) (ShareWatchHistoryItem, bool) {
	if d == nil || d.db == nil || userID <= 0 || siteID <= 0 || !validPlaybackTitlePathID(itemID) {
		return ShareWatchHistoryItem{}, false
	}
	mappedKey := d.lookupMediaKeyBySiteItem(siteID, itemID)
	tempKey := tempWatchMediaKey(siteID, itemID)
	var item ShareWatchHistoryItem
	var played int
	err := d.db.QueryRow(
		`SELECT position_ticks, runtime_ticks, played, play_count, last_played_at_ms
		 FROM share_watch_history
		 WHERE share_user_id=?
		   AND ((site_id=? AND item_id=?) OR media_key=? OR (?<>'' AND media_key=?))
		 ORDER BY last_played_at_ms DESC LIMIT 1`,
		userID, siteID, itemID, tempKey, mappedKey, mappedKey,
	).Scan(&item.PositionTicks, &item.RuntimeTicks, &played, &item.PlayCount, &item.LastPlayedAtMS)
	if err != nil {
		return ShareWatchHistoryItem{}, false
	}
	item.Played = played != 0
	return item, true
}

func (d *DB) pruneShareFavoritesForUser(userID int64) {
	if d == nil || d.db == nil || userID <= 0 {
		return
	}
	var count int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM share_favorites WHERE share_user_id=?`, userID).Scan(&count); err != nil || count <= shareFavoritesMaxRowsPerUser {
		return
	}
	_, _ = d.db.Exec(
		`DELETE FROM share_favorites WHERE id IN (
			SELECT id FROM share_favorites WHERE share_user_id=? ORDER BY favorited_at_ms DESC LIMIT -1 OFFSET ?
		)`,
		userID, shareFavoritesMaxRowsPerUser,
	)
}

func (d *DB) listAllUserFavorites(userID int64, limit int) ([]ShareFavoriteItem, error) {
	if d == nil || d.db == nil || userID <= 0 {
		return nil, nil
	}
	if limit <= 0 || limit > shareFavoritesMaxRowsPerUser {
		limit = shareFavoritesMaxRowsPerUser
	}
	rows, err := d.db.Query(
		`SELECT id, media_key, series_key, site_id, site_name, item_id, item_type, title,
		        series_id, series_name, season_number, episode_number, production_year,
		        tmdb_id, imdb_id, series_tmdb_id, series_imdb_id, favorited_at_ms
		 FROM share_favorites
		 WHERE share_user_id=?
		 ORDER BY favorited_at_ms DESC, id DESC
		 LIMIT ?`,
		userID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ShareFavoriteItem, 0)
	for rows.Next() {
		var item ShareFavoriteItem
		if err := rows.Scan(
			&item.ID, &item.MediaKey, &item.SeriesKey, &item.SiteID, &item.SiteName, &item.ItemID,
			&item.ItemType, &item.Title, &item.SeriesID, &item.SeriesName,
			&item.SeasonNumber, &item.EpisodeNumber, &item.ProductionYear,
			&item.TMDBID, &item.IMDBID, &item.SeriesTMDBID, &item.SeriesIMDBID, &item.FavoritedAtMS,
		); err != nil {
			return nil, err
		}
		item.ShareUserID = userID
		if item.FavoritedAtMS > 0 {
			item.FavoritedAt = time.UnixMilli(item.FavoritedAtMS).UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (d *DB) listShareFavorites(userID int64, filter shareFavoritesFilter, isolate bool) (ShareFavoritesResponse, error) {
	resp := ShareFavoritesResponse{
		Items:               []ShareFavoriteItem{},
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
		        COALESCE(SUM(CASE WHEN lower(item_type)='movie' THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN lower(item_type)='series' THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN lower(item_type)='episode' THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN lower(item_type) NOT IN ('movie','series','episode') THEN 1 ELSE 0 END), 0)
		 FROM share_favorites WHERE share_user_id=?`,
		userID,
	).Scan(&resp.Summary.TotalItems, &resp.Summary.MovieCount, &resp.Summary.SeriesCount, &resp.Summary.EpisodeCount, &resp.Summary.OtherCount)

	// 2. Site facets (survives deleted sites via site_name snapshot).
	siteRows, err := d.db.Query(
		`SELECT f.site_id, COALESCE(NULLIF(s.name, ''), NULLIF(f.site_name, ''), ''), COUNT(*)
		 FROM share_favorites f
		 LEFT JOIN sites s ON s.id = f.site_id
		 WHERE f.share_user_id=? AND f.site_id > 0
		 GROUP BY f.site_id
		 ORDER BY COUNT(*) DESC, f.site_id ASC`,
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
	typeFilter := strings.ToLower(strings.TrimSpace(filter.ItemType))
	if typeFilter != "movie" && typeFilter != "series" && typeFilter != "episode" && typeFilter != "other" {
		typeFilter = ""
	}
	queryFilter := strings.ToLower(strings.TrimSpace(filter.Query))
	likeFilter := ""
	if queryFilter != "" {
		likeFilter = "%" + queryFilter + "%"
	}

	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM share_favorites f
		 WHERE f.share_user_id=?
		   AND (?=0 OR f.site_id=?)
		   AND (?=''
		        OR (?='movie' AND lower(f.item_type)='movie')
		        OR (?='series' AND lower(f.item_type)='series')
		        OR (?='episode' AND lower(f.item_type)='episode')
		        OR (?='other' AND lower(f.item_type) NOT IN ('movie','series','episode')))
		   AND (?='' OR lower(f.title) LIKE ? OR lower(f.series_name) LIKE ?)`,
		userID, filter.SiteID, filter.SiteID,
		typeFilter, typeFilter, typeFilter, typeFilter, typeFilter,
		likeFilter, likeFilter, likeFilter,
	).Scan(&resp.Total); err != nil {
		return resp, err
	}

	rows, err := d.db.Query(
		`SELECT f.id, f.media_key, f.site_id, COALESCE(NULLIF(s.name, ''), NULLIF(f.site_name, ''), ''),
		        f.item_id, f.item_type, f.title,
		        f.series_id, f.series_name, f.season_number, f.episode_number, f.production_year,
		        f.tmdb_id, f.imdb_id, f.series_tmdb_id, f.series_imdb_id, f.favorited_at_ms
		 FROM share_favorites f
		 LEFT JOIN sites s ON s.id = f.site_id
		 WHERE f.share_user_id=?
		   AND (?=0 OR f.site_id=?)
		   AND (?=''
		        OR (?='movie' AND lower(f.item_type)='movie')
		        OR (?='series' AND lower(f.item_type)='series')
		        OR (?='episode' AND lower(f.item_type)='episode')
		        OR (?='other' AND lower(f.item_type) NOT IN ('movie','series','episode')))
		   AND (?='' OR lower(f.title) LIKE ? OR lower(f.series_name) LIKE ?)
		 ORDER BY f.favorited_at_ms DESC, f.id DESC
		 LIMIT ? OFFSET ?`,
		userID, filter.SiteID, filter.SiteID,
		typeFilter, typeFilter, typeFilter, typeFilter, typeFilter,
		likeFilter, likeFilter, likeFilter,
		limit, offset,
	)
	if err != nil {
		return resp, err
	}
	defer rows.Close()
	for rows.Next() {
		var item ShareFavoriteItem
		if err := rows.Scan(
			&item.ID, &item.MediaKey, &item.SiteID, &item.SiteName, &item.ItemID, &item.ItemType, &item.Title,
			&item.SeriesID, &item.SeriesName, &item.SeasonNumber, &item.EpisodeNumber, &item.ProductionYear,
			&item.TMDBID, &item.IMDBID, &item.SeriesTMDBID, &item.SeriesIMDBID, &item.FavoritedAtMS,
		); err != nil {
			return resp, err
		}
		if item.SiteName == "" && item.SiteID > 0 {
			item.SiteName = fmt.Sprintf("已移除站点 #%d", item.SiteID)
		}
		if item.FavoritedAtMS > 0 {
			item.FavoritedAt = time.UnixMilli(item.FavoritedAtMS).UTC().Format(time.RFC3339)
		}
		resp.Items = append(resp.Items, item)
	}
	return resp, rows.Err()
}

func (d *DB) deleteShareFavoriteByID(userID, recordID int64) (bool, error) {
	if d == nil || d.db == nil || userID <= 0 || recordID <= 0 {
		return false, nil
	}
	res, err := d.db.Exec(`DELETE FROM share_favorites WHERE id=? AND share_user_id=?`, recordID, userID)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

func (d *DB) clearShareFavorites(userID, siteID int64) (int64, error) {
	if d == nil || d.db == nil || userID <= 0 {
		return 0, nil
	}
	var res sql.Result
	var err error
	if siteID > 0 {
		res, err = d.db.Exec(`DELETE FROM share_favorites WHERE share_user_id=? AND site_id=?`, userID, siteID)
	} else {
		res, err = d.db.Exec(`DELETE FROM share_favorites WHERE share_user_id=?`, userID)
	}
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

// ---------------------------------------------------------------------------
// O(1) cross-server favorites index for UserData rewriting

type userFavoritesIndex struct {
	byMediaKey      map[string]ShareFavoriteItem
	bySiteItemID    map[string]ShareFavoriteItem
	bySeriesTMDB    map[string]ShareFavoriteItem
	bySeriesIMDB    map[string]ShareFavoriteItem
	bySeriesName    map[string]ShareFavoriteItem
	bySeasonKey     map[string]ShareFavoriteItem
	byMovieTMDB     map[string]ShareFavoriteItem
	byMovieIMDB     map[string]ShareFavoriteItem
	byMovieNameYear map[string]ShareFavoriteItem
	byMovieName     map[string]ShareFavoriteItem
	byEpTMDB        map[string]ShareFavoriteItem
	byEpIMDB        map[string]ShareFavoriteItem
	byEpSeriesName  map[string]ShareFavoriteItem
	byOtherTMDB     map[string]ShareFavoriteItem
	byOtherIMDB     map[string]ShareFavoriteItem
	byOtherName     map[string]ShareFavoriteItem
}

func (d *DB) loadUserFavoritesIndexForSite(userID, siteID int64) (*userFavoritesIndex, error) {
	idx := &userFavoritesIndex{
		byMediaKey:      make(map[string]ShareFavoriteItem),
		bySiteItemID:    make(map[string]ShareFavoriteItem),
		bySeriesTMDB:    make(map[string]ShareFavoriteItem),
		bySeriesIMDB:    make(map[string]ShareFavoriteItem),
		bySeriesName:    make(map[string]ShareFavoriteItem),
		bySeasonKey:     make(map[string]ShareFavoriteItem),
		byMovieTMDB:     make(map[string]ShareFavoriteItem),
		byMovieIMDB:     make(map[string]ShareFavoriteItem),
		byMovieNameYear: make(map[string]ShareFavoriteItem),
		byMovieName:     make(map[string]ShareFavoriteItem),
		byEpTMDB:        make(map[string]ShareFavoriteItem),
		byEpIMDB:        make(map[string]ShareFavoriteItem),
		byEpSeriesName:  make(map[string]ShareFavoriteItem),
		byOtherTMDB:     make(map[string]ShareFavoriteItem),
		byOtherIMDB:     make(map[string]ShareFavoriteItem),
		byOtherName:     make(map[string]ShareFavoriteItem),
	}
	if d == nil || d.db == nil || userID <= 0 {
		return idx, nil
	}

	rows, err := d.db.Query(
		`SELECT id, media_key, series_key, site_id, site_name, item_id, item_type, title,
		        series_id, series_name, season_number, episode_number, production_year,
		        tmdb_id, imdb_id, series_tmdb_id, series_imdb_id, favorited_at_ms
		 FROM share_favorites
		 WHERE share_user_id=?
		 ORDER BY favorited_at_ms DESC`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var item ShareFavoriteItem
		if err := rows.Scan(
			&item.ID, &item.MediaKey, &item.SeriesKey, &item.SiteID, &item.SiteName, &item.ItemID,
			&item.ItemType, &item.Title, &item.SeriesID, &item.SeriesName,
			&item.SeasonNumber, &item.EpisodeNumber, &item.ProductionYear,
			&item.TMDBID, &item.IMDBID, &item.SeriesTMDBID, &item.SeriesIMDBID, &item.FavoritedAtMS,
		); err != nil {
			rows.Close()
			return nil, err
		}
		item.ShareUserID = userID
		idx.byMediaKey[item.MediaKey] = item
		if item.SiteID == siteID && item.ItemID != "" {
			idx.bySiteItemID[item.ItemID] = item
		}
		typeLow := strings.ToLower(strings.TrimSpace(item.ItemType))
		switch typeLow {
		case "series":
			if id := firstNonEmptyString(item.TMDBID, item.SeriesTMDBID); id != "" {
				idx.bySeriesTMDB[id] = item
			}
			if id := strings.ToLower(firstNonEmptyString(item.IMDBID, item.SeriesIMDBID)); id != "" {
				idx.bySeriesIMDB[id] = item
			}
			if norm := normalizeWatchKeyText(firstNonEmptyString(item.Title, item.SeriesName)); norm != "" {
				if _, exists := idx.bySeriesName[norm]; !exists {
					idx.bySeriesName[norm] = item
				}
			}
		case "episode":
			if item.TMDBID != "" {
				idx.byEpTMDB[item.TMDBID] = item
			}
			if item.IMDBID != "" {
				idx.byEpIMDB[strings.ToLower(item.IMDBID)] = item
			}
			if normSeries := normalizeWatchKeyText(item.SeriesName); normSeries != "" && item.EpisodeNumber > 0 {
				epNameKey := fmt.Sprintf("%s:s%de%d", normSeries, max(0, item.SeasonNumber), item.EpisodeNumber)
				if _, exists := idx.byEpSeriesName[epNameKey]; !exists {
					idx.byEpSeriesName[epNameKey] = item
				}
			}
		case "season":
			sNum := item.SeasonNumber
			if sNum > 0 {
				if item.SeriesTMDBID != "" {
					idx.bySeasonKey[fmt.Sprintf("tmdb:%s:s%d", item.SeriesTMDBID, sNum)] = item
				}
				if item.SeriesIMDBID != "" {
					idx.bySeasonKey[fmt.Sprintf("imdb:%s:s%d", strings.ToLower(item.SeriesIMDBID), sNum)] = item
				}
				if normSeries := normalizeWatchKeyText(item.SeriesName); normSeries != "" {
					k := fmt.Sprintf("name:%s:s%d", normSeries, sNum)
					if _, exists := idx.bySeasonKey[k]; !exists {
						idx.bySeasonKey[k] = item
					}
				}
			}
		case "", "movie":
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
		default:
			if item.TMDBID != "" {
				idx.byOtherTMDB[typeLow+":"+item.TMDBID] = item
			}
			if item.IMDBID != "" {
				idx.byOtherIMDB[typeLow+":"+strings.ToLower(item.IMDBID)] = item
			}
			if norm := normalizeWatchKeyText(item.Title); norm != "" {
				k := typeLow + ":" + norm
				if _, exists := idx.byOtherName[k]; !exists {
					idx.byOtherName[k] = item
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
			for mRows.Next() {
				var mk, iid string
				if mRows.Scan(&mk, &iid) == nil {
					if rec, ok := idx.byMediaKey[mk]; ok {
						idx.bySiteItemID[iid] = rec
					}
				}
			}
			mRows.Close()
		}
	}
	return idx, nil
}

func (idx *userFavoritesIndex) matchEmbyItem(item map[string]any) (ShareFavoriteItem, bool, bool) {
	if idx == nil || len(idx.byMediaKey) == 0 {
		return ShareFavoriteItem{}, false, false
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
	case "series":
		if tmdbID != "" {
			if rec, ok := idx.bySeriesTMDB[tmdbID]; ok {
				return rec, true, true
			}
		}
		if imdbID != "" {
			if rec, ok := idx.bySeriesIMDB[imdbID]; ok {
				return rec, true, true
			}
		}
		name, _ := item["Name"].(string)
		year := jsonIntField(item["ProductionYear"])
		if norm := normalizeWatchKeyText(name); norm != "" {
			if rec, ok := idx.bySeriesName[norm]; ok {
				if year <= 1800 || rec.ProductionYear <= 1800 || year == rec.ProductionYear {
					return rec, true, true
				}
			}
		}
		return ShareFavoriteItem{}, false, false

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
		return ShareFavoriteItem{}, false, false

	case "season":
		seasonNum := jsonIntField(item["IndexNumber"])
		if seasonNum <= 0 {
			return ShareFavoriteItem{}, false, false
		}
		seriesName, _ := item["SeriesName"].(string)
		if normSeries := normalizeWatchKeyText(seriesName); normSeries != "" {
			if rec, ok := idx.bySeasonKey[fmt.Sprintf("name:%s:s%d", normSeries, seasonNum)]; ok {
				return rec, true, true
			}
		}
		return ShareFavoriteItem{}, false, false

	case "", "movie":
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
				if year <= 1800 || rec.ProductionYear <= 1800 || year == rec.ProductionYear {
					return rec, true, true
				}
			}
		}
		return ShareFavoriteItem{}, false, false

	default:
		if tmdbID != "" {
			if rec, ok := idx.byOtherTMDB[typeLow+":"+tmdbID]; ok {
				return rec, true, true
			}
		}
		if imdbID != "" {
			if rec, ok := idx.byOtherIMDB[typeLow+":"+imdbID]; ok {
				return rec, true, true
			}
		}
		name, _ := item["Name"].(string)
		if norm := normalizeWatchKeyText(name); norm != "" {
			if rec, ok := idx.byOtherName[typeLow+":"+norm]; ok {
				return rec, true, true
			}
		}
		return ShareFavoriteItem{}, false, false
	}
}

// ---------------------------------------------------------------------------
// Emby request parsing & protocol interception

func parseEmbyFavoriteItemsPath(pathValue string) (string, bool) {
	p := normalizeEmbyRelativePath(pathValue)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(segs) == 4 && segs[0] == "users" && segs[1] != "" && segs[2] == "favoriteitems" && segs[3] != "" {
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

func isEmbyItemsCollectionPath(pathValue string) bool {
	p := normalizeEmbyRelativePath(pathValue)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(segs) == 1 && segs[0] == "items" {
		return true
	}
	return len(segs) == 3 && segs[0] == "users" && segs[1] != "" && segs[2] == "items"
}

func parseCSVTokensLower(raw string) map[string]bool {
	out := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		tok := strings.ToLower(strings.TrimSpace(part))
		if tok != "" {
			out[tok] = true
		}
	}
	return out
}

func isEmbyFavoritesListRequest(r *http.Request) bool {
	if r == nil || r.URL == nil || r.Method != http.MethodGet {
		return false
	}
	if !isEmbyItemsCollectionPath(r.URL.Path) {
		return false
	}
	if strings.TrimSpace(queryParamCaseInsensitive(r, "Ids")) != "" {
		return false
	}
	if parentID := strings.TrimSpace(queryParamCaseInsensitive(r, "ParentId")); parentID != "" {
		if isShareSwitchAnyVirtualID(parentID) || isShareProfileAnyVirtualID(parentID) {
			return false
		}
	}
	if strings.EqualFold(strings.TrimSpace(queryParamCaseInsensitive(r, "IsFavorite")), "true") {
		return true
	}
	filters := parseCSVTokensLower(queryParamCaseInsensitive(r, "Filters"))
	return filters["isfavorite"]
}

func (rt *shareUserRuntime) scheduleFavoriteMetadataLookup(ctx context.Context, inst *ProxyInstance, tokenHash string, userID, siteID int64, itemID, userAgent string) {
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
		_ = rt.db.enrichShareFavoriteMetadata(userID, siteID, inst.Site.Name, itemID, meta)
	}()
}

func (rt *shareUserRuntime) handleIsolatedFavoriteWrite(w http.ResponseWriter, r *http.Request, inst *ProxyInstance, user *shareUserState, tokenHash string) bool {
	if rt == nil || rt.db == nil || user == nil || inst == nil || r == nil || r.URL == nil {
		return false
	}
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		return false
	}
	if !strings.Contains(strings.ToLower(r.URL.Path), "/favoriteitems/") {
		return false
	}
	itemID, ok := parseEmbyFavoriteItemsPath(r.URL.Path)
	if !ok || isShareSwitchAnyVirtualID(itemID) || isShareProfileAnyVirtualID(itemID) {
		return false
	}

	siteID := inst.Site.ID
	isolated := rt.isWatchHistoryIsolated(user.id)
	if !isolated {
		if allowed, _ := isShareEmbyRequestAllowed(r); !allowed {
			return false
		}
	}
	rt.mu.RLock()
	sessEntry := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	watchCtx := withWatchClientHeadersContext(r.Context(), r, sessEntry)

	isFavorite := r.Method == http.MethodPost
	if isFavorite {
		if _, err := rt.db.upsertShareFavorite(user.id, siteID, inst.Site.Name, itemID, time.Now().UnixMilli()); err != nil && isolated {
			writeShareJSONError(w, http.StatusInternalServerError, "收藏状态保存失败")
			return true
		}
		rt.scheduleFavoriteMetadataLookup(watchCtx, inst, tokenHash, user.id, siteID, itemID, r.UserAgent())
	} else {
		deleted, err := rt.db.deleteShareFavoriteBySiteItem(user.id, siteID, itemID)
		if err != nil && isolated {
			writeShareJSONError(w, http.StatusInternalServerError, "取消收藏失败")
			return true
		}
		// Cold-cache cross-server un-favorite fallback: resolve item metadata on current site and delete matching unified favorite.
		if !deleted && inst.fetchPlaybackTitle != nil && sessEntry.siteID == siteID && sessEntry.upstreamUID != "" && sessEntry.upstreamToken != "" {
			lookupCtx, cancel := context.WithTimeout(watchCtx, watchHistoryResolveTimeout)
			meta := inst.fetchPlaybackTitle(lookupCtx, sessEntry.upstreamUID, sessEntry.upstreamToken, itemID, r.UserAgent())
			cancel()
			if meta != (playbackItemMetadata{}) {
				_, _ = rt.db.deleteShareFavoriteByMetadata(user.id, siteID, itemID, meta)
			}
		}
	}

	if rt.pm != nil && rt.pm.homeMetadataCache != nil {
		rt.pm.homeMetadataCache.clear()
	}

	if !isolated {
		return false
	}

	ud := map[string]any{
		"PlaybackPositionTicks": int64(0),
		"PlayCount":             0,
		"IsFavorite":            isFavorite,
		"Played":                false,
		"Key":                   itemID,
	}
	if rec, found := rt.db.getShareWatchProgressForSiteItem(user.id, siteID, itemID); found {
		posTicks := rec.PositionTicks
		if rec.Played {
			posTicks = 0
		}
		ud["PlaybackPositionTicks"] = posTicks
		ud["PlayCount"] = rec.PlayCount
		ud["Played"] = rec.Played
		if rec.LastPlayedAtMS > 0 {
			ud["LastPlayedDate"] = time.UnixMilli(rec.LastPlayedAtMS).UTC().Format(time.RFC3339)
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(ud)
	return true
}

func (rt *shareUserRuntime) resolveFavoriteOnSite(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent string, fav ShareFavoriteItem) string {
	if rt == nil || rt.db == nil || inst == nil {
		return ""
	}
	siteID := inst.Site.ID
	nowMS := time.Now().UnixMilli()

	// 1. Same-site direct ID fast path.
	if fav.SiteID == siteID && validPlaybackTitlePathID(fav.ItemID) {
		return fav.ItemID
	}

	// 2. Persistent site_map cache (hits and recent negative misses).
	if fav.MediaKey != "" {
		if mappedID, checkedMS, found := rt.db.lookupShareWatchSiteMap(siteID, fav.MediaKey); found {
			if mappedID != "" {
				return mappedID
			}
			if nowMS-checkedMS < watchSiteMapMissTTL.Milliseconds() {
				return ""
			}
		}
	}

	// Temp site-local keys without canonical metadata cannot be resolved on another site.
	if isTempWatchMediaKey(fav.MediaKey) && fav.TMDBID == "" && fav.IMDBID == "" && strings.TrimSpace(fav.Title) == "" {
		return ""
	}

	var foundID string
	switch strings.ToLower(strings.TrimSpace(fav.ItemType)) {
	case "series":
		foundID = rt.resolveSeriesIDOnSite(ctx, inst, upstreamUID, token, userAgent, ShareWatchHistoryItem{
			SiteID:       fav.SiteID,
			SeriesID:     firstNonEmptyString(fav.SeriesID, fav.ItemID),
			SeriesKey:    firstNonEmptyString(fav.SeriesKey, fav.MediaKey),
			SeriesTMDBID: firstNonEmptyString(fav.TMDBID, fav.SeriesTMDBID),
			SeriesIMDBID: firstNonEmptyString(fav.IMDBID, fav.SeriesIMDBID),
			SeriesName:   firstNonEmptyString(fav.Title, fav.SeriesName),
		})
	case "episode":
		foundID, _ = rt.resolveEpisodeOnSite(ctx, inst, upstreamUID, token, userAgent, ShareWatchHistoryItem{
			SiteID:        fav.SiteID,
			ItemID:        fav.ItemID,
			ItemType:      "Episode",
			Title:         fav.Title,
			SeriesID:      fav.SeriesID,
			SeriesKey:     fav.SeriesKey,
			SeriesName:    fav.SeriesName,
			SeasonNumber:  fav.SeasonNumber,
			EpisodeNumber: fav.EpisodeNumber,
			TMDBID:        fav.TMDBID,
			IMDBID:        fav.IMDBID,
			SeriesTMDBID:  fav.SeriesTMDBID,
			SeriesIMDBID:  fav.SeriesIMDBID,
		}, fav.SeasonNumber, fav.EpisodeNumber, false)
	case "season":
		foundID = rt.resolveSeasonOnSite(ctx, inst, upstreamUID, token, userAgent, fav)
	case "", "movie":
		foundID = rt.resolveMovieOnSite(ctx, inst, upstreamUID, token, userAgent, ShareWatchHistoryItem{
			SiteID:         fav.SiteID,
			ItemID:         fav.ItemID,
			ItemType:       "Movie",
			Title:          fav.Title,
			ProductionYear: fav.ProductionYear,
			TMDBID:         fav.TMDBID,
			IMDBID:         fav.IMDBID,
		})
	default:
		foundID = rt.resolveGenericFavoriteOnSite(ctx, inst, upstreamUID, token, userAgent, fav)
	}

	if fav.MediaKey != "" && !isTempWatchMediaKey(fav.MediaKey) {
		// Only persist a negative miss when the context completed cleanly without timeout/cancel;
		// transient upstream timeouts/cancels must never poison the 15m negative cache.
		if foundID != "" || ctx.Err() == nil {
			rt.db.upsertShareWatchSiteMap(siteID, fav.MediaKey, foundID, nowMS)
		}
	}
	return foundID
}

func (rt *shareUserRuntime) resolveSeasonOnSite(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent string, fav ShareFavoriteItem) string {
	seriesID := rt.resolveSeriesIDOnSite(ctx, inst, upstreamUID, token, userAgent, ShareWatchHistoryItem{
		SiteID:       fav.SiteID,
		SeriesID:     fav.SeriesID,
		SeriesKey:    fav.SeriesKey,
		SeriesTMDBID: fav.SeriesTMDBID,
		SeriesIMDBID: fav.SeriesIMDBID,
		SeriesName:   fav.SeriesName,
	})
	if seriesID == "" {
		return ""
	}
	target := inst.activeUpstreamTarget()
	if inst == nil || inst.egressTransport == nil || target == nil || token == "" {
		return ""
	}
	endpoint := *target
	endpoint.Path = singleJoiningSlash(target.Path, "/Shows/"+seriesID+"/Seasons")
	endpoint.RawPath = ""
	q := url.Values{}
	q.Set("UserId", upstreamUID)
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
	var env struct {
		Items []map[string]any `json:"Items"`
	}
	if json.Unmarshal(data, &env) != nil {
		return ""
	}
	for _, s := range env.Items {
		id, _ := s["Id"].(string)
		if !validPlaybackTitlePathID(id) {
			continue
		}
		if fav.SeasonNumber > 0 && jsonIntField(s["IndexNumber"]) == fav.SeasonNumber {
			return id
		}
		if name, _ := s["Name"].(string); fav.Title != "" && normalizeWatchKeyText(name) == normalizeWatchKeyText(fav.Title) {
			return id
		}
	}
	return ""
}

func (rt *shareUserRuntime) resolveGenericFavoriteOnSite(ctx context.Context, inst *ProxyInstance, upstreamUID, token, userAgent string, fav ShareFavoriteItem) string {
	itemType := strings.TrimSpace(fav.ItemType)
	if fav.TMDBID != "" {
		q := url.Values{
			"Recursive":           {"true"},
			"AnyProviderIdEquals": {"tmdb." + fav.TMDBID},
			"Fields":              {"ProviderIds"},
			"Limit":               {"5"},
		}
		if itemType != "" {
			q.Set("IncludeItemTypes", itemType)
		}
		if items := queryUpstreamEmbyItems(ctx, inst, upstreamUID, token, userAgent, q); len(items) > 0 {
			if id, _ := items[0]["Id"].(string); validPlaybackTitlePathID(id) {
				return id
			}
		}
	}
	if fav.IMDBID != "" {
		q := url.Values{
			"Recursive":           {"true"},
			"AnyProviderIdEquals": {"imdb." + fav.IMDBID},
			"Fields":              {"ProviderIds"},
			"Limit":               {"5"},
		}
		if itemType != "" {
			q.Set("IncludeItemTypes", itemType)
		}
		if items := queryUpstreamEmbyItems(ctx, inst, upstreamUID, token, userAgent, q); len(items) > 0 {
			if id, _ := items[0]["Id"].(string); validPlaybackTitlePathID(id) {
				return id
			}
		}
	}
	if strings.TrimSpace(fav.Title) != "" {
		wantNorm := normalizeWatchKeyText(fav.Title)
		q := url.Values{
			"Recursive":  {"true"},
			"SearchTerm": {fav.Title},
			"Fields":     {"ProviderIds"},
			"Limit":      {"10"},
		}
		if itemType != "" {
			q.Set("IncludeItemTypes", itemType)
		}
		for _, it := range queryUpstreamEmbyItems(ctx, inst, upstreamUID, token, userAgent, q) {
			id, _ := it["Id"].(string)
			if !validPlaybackTitlePathID(id) {
				continue
			}
			name, _ := it["Name"].(string)
			if normalizeWatchKeyText(name) == wantNorm {
				return id
			}
		}
	}
	return ""
}

func (rt *shareUserRuntime) handleIsolatedFavoritesList(w http.ResponseWriter, r *http.Request, inst *ProxyInstance, user *shareUserState, tokenHash string) bool {
	if rt == nil || rt.db == nil || user == nil || inst == nil || r == nil || r.URL == nil {
		return false
	}
	if !rt.isWatchHistoryIsolated(user.id) || !isEmbyFavoritesListRequest(r) {
		return false
	}

	limit := 50
	if rawLim := strings.TrimSpace(queryParamCaseInsensitive(r, "Limit")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > shareFavoritesMaxBatchIDs {
		limit = shareFavoritesMaxBatchIDs
	}
	startIndex := 0
	if rawStart := strings.TrimSpace(queryParamCaseInsensitive(r, "StartIndex")); rawStart != "" {
		if n, err := strconv.Atoi(rawStart); err == nil && n > 0 {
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

	allFavs, err := rt.db.listAllUserFavorites(user.id, shareFavoritesMaxRowsPerUser)
	if err != nil || len(allFavs) == 0 {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}

	includeTypes := parseCSVTokensLower(queryParamCaseInsensitive(r, "IncludeItemTypes"))
	searchTerm := strings.ToLower(strings.TrimSpace(queryParamCaseInsensitive(r, "SearchTerm")))
	filterTokens := parseCSVTokensLower(queryParamCaseInsensitive(r, "Filters"))
	wantPlayed := filterTokens["isplayed"]
	wantUnplayed := filterTokens["isunplayed"]
	wantResumable := filterTokens["isresumable"]

	watchIdx, _ := rt.db.loadUserWatchIndexForSite(user.id, inst.Site.ID)
	favIdx, _ := rt.db.loadUserFavoritesIndexForSite(user.id, inst.Site.ID)

	candidates := make([]ShareFavoriteItem, 0, len(allFavs))
	for _, fav := range allFavs {
		if len(includeTypes) > 0 {
			tLow := strings.ToLower(strings.TrimSpace(fav.ItemType))
			if tLow == "" {
				// Still-enriching favorites match multi-type video queries, not single-type or Person/Audio tabs.
				if len(includeTypes) == 1 || (!includeTypes["movie"] && !includeTypes["series"] && !includeTypes["episode"] && !includeTypes["video"]) {
					continue
				}
			} else if !includeTypes[tLow] {
				continue
			}
		}
		if searchTerm != "" {
			if !strings.Contains(strings.ToLower(fav.Title), searchTerm) && !strings.Contains(strings.ToLower(fav.SeriesName), searchTerm) {
				continue
			}
		}
		if wantPlayed || wantUnplayed || wantResumable {
			var wRec ShareWatchHistoryItem
			var hasWatch bool
			if watchIdx != nil {
				wRec, hasWatch = watchIdx.byMediaKey[fav.MediaKey]
			}
			if wantPlayed && (!hasWatch || !wRec.Played) {
				continue
			}
			if wantUnplayed && hasWatch && wRec.Played {
				continue
			}
			if wantResumable && (!hasWatch || wRec.Played || wRec.PositionTicks <= 0) {
				continue
			}
		}
		candidates = append(candidates, fav)
	}
	if len(candidates) == 0 {
		writeEmbyEmptyItemsList(w, startIndex)
		return true
	}

	reqCtx := withWatchClientHeadersContext(r.Context(), r, entry)
	siteID := inst.Site.ID
	nowMS := time.Now().UnixMilli()

	// Resolve candidates onto the current site with bounded concurrency & remote budget.
	resolved := make([]string, len(candidates))
	type pendingResolve struct {
		idx int
		fav ShareFavoriteItem
	}
	var toResolve []pendingResolve
	for i, fav := range candidates {
		if fav.SiteID == siteID && validPlaybackTitlePathID(fav.ItemID) {
			resolved[i] = fav.ItemID
			continue
		}
		if fav.MediaKey != "" {
			if mappedID, checkedMS, found := rt.db.lookupShareWatchSiteMap(siteID, fav.MediaKey); found {
				if mappedID != "" {
					resolved[i] = mappedID
					continue
				}
				if nowMS-checkedMS < watchSiteMapMissTTL.Milliseconds() {
					continue
				}
			}
		}
		if len(toResolve) < shareFavoritesMaxCrossResolve {
			toResolve = append(toResolve, pendingResolve{idx: i, fav: fav})
		}
	}

	if len(toResolve) > 0 {
		resolveCtx, cancel := context.WithTimeout(reqCtx, watchHistoryResolveTimeout)
		sem := make(chan struct{}, shareFavoritesResolveConcurrency)
		var wg sync.WaitGroup
		for _, job := range toResolve {
			wg.Add(1)
			go func(j pendingResolve) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-resolveCtx.Done():
					return
				}
				resolved[j.idx] = rt.resolveFavoriteOnSite(resolveCtx, inst, entry.upstreamUID, entry.upstreamToken, r.UserAgent(), j.fav)
			}(job)
		}
		wg.Wait()
		cancel()
	}

	orderedIDs := make([]string, 0, len(resolved))
	seen := make(map[string]struct{}, len(resolved))
	for _, id := range resolved {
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
	for _, passKey := range []string{"ParentId", "Fields", "ImageTypeLimit", "EnableImageTypes", "EnableImages", "EnableUserData", "MediaTypes"} {
		if val := queryParamCaseInsensitive(r, passKey); val != "" {
			q.Set(passKey, val)
		}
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
		// Guarantee IsFavorite=true for every item returned by the user's unified Favorites list.
		ud, ok := m["UserData"].(map[string]any)
		if !ok || ud == nil {
			ud = map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "Key": id}
			m["UserData"] = ud
		}
		ud["IsFavorite"] = true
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

	dropped := len(pageIDs) - len(sorted)
	effectiveTotal := totalCount
	if dropped > 0 {
		effectiveTotal = max(len(sorted), totalCount-dropped)
	}
	envelope["Items"] = sorted
	envelope["TotalRecordCount"] = effectiveTotal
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

// ---------------------------------------------------------------------------
// HTTP Handlers for /api/me/favorites and /api/share-users/{id}/favorites

func parseShareFavoritesFilter(r *http.Request) shareFavoritesFilter {
	q := r.URL.Query()
	siteID, _ := strconv.ParseInt(strings.TrimSpace(q.Get("site_id")), 10, 64)
	limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(q.Get("offset")))
	return shareFavoritesFilter{
		SiteID:   siteID,
		ItemType: strings.TrimSpace(q.Get("type")),
		Query:    strings.TrimSpace(q.Get("q")),
		Limit:    limit,
		Offset:   offset,
	}
}

func (a *App) handleShareFavoritesAction(w http.ResponseWriter, r *http.Request, user *storedShareUser, subPath string) {
	subPath = strings.Trim(subPath, "/")
	if subPath == "" {
		switch r.Method {
		case http.MethodGet:
			resp, err := a.db.listShareFavorites(user.ID, parseShareFavoritesFilter(r), user.IsolateWatchHistory)
			if err != nil {
				a.jsonErr(w, http.StatusInternalServerError, "收藏清单读取失败")
				return
			}
			a.jsonOK(w, resp)
		case http.MethodDelete:
			var siteID int64
			if rawSiteID := strings.TrimSpace(r.URL.Query().Get("site_id")); rawSiteID != "" {
				parsed, err := strconv.ParseInt(rawSiteID, 10, 64)
				if err != nil || parsed <= 0 {
					a.jsonErr(w, http.StatusBadRequest, "无效的 site_id 参数")
					return
				}
				siteID = parsed
			}
			deleted, err := a.db.clearShareFavorites(user.ID, siteID)
			if err != nil {
				a.jsonErr(w, http.StatusInternalServerError, "清空收藏清单失败")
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

	if strings.Contains(subPath, "/") {
		a.jsonErr(w, http.StatusNotFound, "not found")
		return
	}
	recordID, err := strconv.ParseInt(subPath, 10, 64)
	if err != nil || recordID <= 0 {
		a.jsonErr(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodDelete {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ok, err := a.db.deleteShareFavoriteByID(user.ID, recordID)
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "移除收藏失败")
		return
	}
	if !ok {
		a.jsonErr(w, http.StatusNotFound, "收藏记录不存在")
		return
	}
	if a.pm != nil && a.pm.homeMetadataCache != nil {
		a.pm.homeMetadataCache.clear()
	}
	a.jsonOK(w, map[string]bool{"deleted": true})
}
