package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestV1136ClassifyEmbyWatchListRequest(t *testing.T) {
	cases := []struct {
		name string
		path string
		want watchListQueryKind
	}{
		{"standard resume", "/emby/Users/u1/Items/Resume?Limit=20", watchListQueryResume},
		{"chaichai tv IsResumable", "/emby/Users/u1/Items?Limit=20&Filters=IsResumable&Recursive=true&SortBy=DatePlayed&SortOrder=Descending&Fields=PrimaryImageAspectRatio", watchListQueryResume},
		{"filters IsPlayed", "/emby/Users/u1/Items?Filters=IsPlayed&Recursive=true&Limit=20", watchListQueryPlayed},
		{"param IsPlayed=true", "/emby/Users/u1/Items?IsPlayed=true&Recursive=true", watchListQueryPlayed},
		{"combined resumable and played", "/emby/Users/u1/Items?Filters=IsResumable,IsPlayed&Recursive=true", watchListQueryRecentHistory},
		{"global SortBy=DatePlayed", "/emby/Users/u1/Items?SortBy=DatePlayed,SortName&SortOrder=Descending&Limit=20", watchListQueryRecentHistory},
		{"library scoped SortBy=DatePlayed", "/emby/Users/u1/Items?ParentId=lib1&SortBy=DatePlayed", watchListQueryNone},
		{"favorites combo stays with favorites handler", "/emby/Users/u1/Items?Filters=IsFavorite,IsPlayed&Recursive=true", watchListQueryNone},
		{"explicit Ids bypasses list isolation", "/emby/Users/u1/Items?Ids=123&Filters=IsResumable", watchListQueryNone},
		{"IsPlayed=false SortBy=DatePlayed is not history", "/emby/Users/u1/Items?IsPlayed=false&SortBy=DatePlayed", watchListQueryNone},
		{"virtual switch library", "/emby/Users/u1/Items?ParentId=" + shareSwitchLibraryID + "&Filters=IsResumable", watchListQueryNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.local"+tc.path, nil)
			if got := classifyEmbyWatchListRequest(req); got != tc.want {
				t.Fatalf("classifyEmbyWatchListRequest(%s) = %d, want %d", tc.path, got, tc.want)
			}
		})
	}
}

func TestV1136HomeMetadataCacheAllowsTVHomeShelves(t *testing.T) {
	cases := []struct {
		name string
		path string
		want bool
	}{
		{"chaichai series shelf", "/emby/Users/u1/Items?ParentId=c01KKC1&SortBy=DateLastContentAdded,DateCreated,SortName&SortOrder=Descending&Recursive=true&IncludeItemTypes=Series&Limit=10&StartIndex=0", true},
		{"movie shelf DateCreated", "/Users/u1/Items?ParentId=lib1&SortBy=DateCreated&Limit=20", true},
		{"blocked IsResumable", "/emby/Users/u1/Items?ParentId=c01KKC1&SortBy=DateLastContentAdded&Limit=10&Filters=IsResumable", false},
		{"blocked IsFavorite", "/emby/Users/u1/Items?ParentId=c01KKC1&SortBy=DateLastContentAdded&Limit=10&Filters=IsFavorite", false},
		{"blocked SortBy=DatePlayed", "/emby/Users/u1/Items?ParentId=c01KKC1&SortBy=DatePlayed&Limit=10", false},
		{"blocked Limit=100", "/emby/Users/u1/Items?ParentId=c01KKC1&SortBy=DateLastContentAdded&Limit=100", false},
		{"blocked StartIndex=10", "/emby/Users/u1/Items?ParentId=c01KKC1&SortBy=DateLastContentAdded&Limit=10&StartIndex=10", false},
		{"blocked SearchTerm", "/emby/Users/u1/Items?ParentId=c01KKC1&SortBy=DateLastContentAdded&Limit=10&SearchTerm=dune", false},
		{"blocked virtual switch lib", "/emby/Users/u1/Items?ParentId=" + shareSwitchLibraryID + "&SortBy=DateLastContentAdded&Limit=10", false},
		{"blocked missing SortBy and Limit", "/emby/Users/u1/Items?ParentId=1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.local"+tc.path, nil)
			if got := isHomeMetadataCacheableRequest(req); got != tc.want {
				t.Fatalf("isHomeMetadataCacheableRequest(%s) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestV1136WatchIndexSkipsSeriesMatchingMovieAndCanceledResolveNoNegativeCache(t *testing.T) {
	app := newTestApp(t)
	db := app.db

	site, err := db.CreateSiteRecord(Site{
		Name:        "TestTVSite",
		IngressMode: ingressModePath,
		PathPrefix:  "/tv",
		TargetURL:   "http://127.0.0.1:1",
		UAMode:      passthroughUAMode,
		Enabled:     true,
	}, SiteAccountInput{AccountName: "shared", Username: "shared", Password: "secret"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	boolPtr := func(v bool) *bool { return &v }
	uid, err := app.saveShareUser(0, ShareUserInput{
		Username:            "ceshi",
		Password:            "pass1234",
		Enabled:             boolPtr(true),
		IsolateWatchHistory: boolPtr(true),
		Sites:               []ShareUserSiteInput{{SiteID: site.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}

	if _, _, err := db.upsertShareWatchHistoryProgress(watchProgressUpsert{
		ShareUserID:    uid,
		SiteID:         site.ID,
		SiteName:       site.Name,
		ItemID:         "movie-dune",
		PositionTicks:  123456,
		HasPosition:    true,
		LastPlayedAtMS: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("upsertShareWatchHistoryProgress: %v", err)
	}
	if _, err := db.enrichShareWatchHistoryMetadata(uid, site.ID, site.Name, "movie-dune", playbackItemMetadata{
		itemType:       "Movie",
		itemName:       "沙丘",
		title:          "沙丘",
		productionYear: 2021,
	}); err != nil {
		t.Fatalf("enrichShareWatchHistoryMetadata: %v", err)
	}

	idx, err := db.loadUserWatchIndexForSite(uid, site.ID)
	if err != nil {
		t.Fatalf("loadUserWatchIndexForSite: %v", err)
	}
	if _, hasRec, _ := idx.matchEmbyItem(map[string]any{"Id": "series-dune", "Type": "Series", "Name": "沙丘", "ProductionYear": float64(2021)}); hasRec {
		t.Fatalf("expected Series '沙丘' NOT to match Movie '沙丘'")
	}
	if _, hasRec, _ := idx.matchEmbyItem(map[string]any{"Id": "movie-dune-copy", "Type": "Movie", "Name": "沙丘", "ProductionYear": float64(2021)}); !hasRec {
		t.Fatalf("expected Movie '沙丘' to match Movie watch record")
	}

	// Canceled context must never poison share_watch_site_map with an empty negative miss.
	inst := &ProxyInstance{Site: *site}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canonKey := "movie:tmdb:438631"
	got := app.pm.shares.resolveItemOnSite(canceledCtx, inst, "up-u1", "up-tok", "chaichai/0.3.2-alpha8", ShareWatchHistoryItem{
		SiteID:   site.ID + 999,
		ItemID:   "other-movie-id",
		ItemType: "Movie",
		Title:    "沙丘",
		TMDBID:   "438631",
		MediaKey: canonKey,
	}, canonKey, 0, 0, false)
	if got != "" {
		t.Fatalf("expected empty result on canceled ctx, got %q", got)
	}
	if _, _, found := db.lookupShareWatchSiteMap(site.ID, canonKey); found {
		t.Fatalf("canceled resolveItemOnSite poisoned share_watch_site_map negative cache")
	}
}

func TestV1136TVWatchQueriesIsolatedAndFlushedE2E(t *testing.T) {
	app := newTestApp(t)
	db := app.db

	allItems := map[string]map[string]any{
		"master-leak": {
			"Id":           "master-leak",
			"Type":         "Movie",
			"Name":         "MASTER_ACCOUNT_LEAK_MOVIE",
			"RunTimeTicks": int64(3600 * embyTicksPerSecond),
			"UserData": map[string]any{
				"PlaybackPositionTicks": int64(1800 * embyTicksPerSecond),
				"Played":                true,
				"PlayCount":             2,
				"IsFavorite":            false,
				"Key":                   "master-leak",
			},
		},
		"user-movie": {
			"Id":           "user-movie",
			"Type":         "Movie",
			"Name":         "CeshiOwnMovie",
			"RunTimeTicks": int64(3600 * embyTicksPerSecond),
			"UserData": map[string]any{
				"PlaybackPositionTicks": int64(0),
				"Played":                false,
				"PlayCount":             0,
				"IsFavorite":            false,
				"Key":                   "user-movie",
			},
		},
		"user-ep": {
			"Id":                "user-ep",
			"Type":              "Episode",
			"Name":              "CeshiOwnEpisode",
			"SeriesName":        "DemoSeries",
			"ParentIndexNumber": 1,
			"IndexNumber":       1,
			"RunTimeTicks":      int64(2400 * embyTicksPerSecond),
			"UserData": map[string]any{
				"PlaybackPositionTicks": int64(0),
				"Played":                false,
				"PlayCount":             0,
				"IsFavorite":            false,
				"Key":                   "user-ep",
			},
		},
	}
	cloneItem := func(id string) map[string]any {
		raw, _ := json.Marshal(allItems[id])
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/Users/AuthenticateByName"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "up-tok-tv",
				"User":        map[string]any{"Id": "up-uid-tv"},
				"ServerId":    "srv-tv",
			})
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/Items"):
			w.Header().Set("Content-Type", "application/json")
			idsParam := r.URL.Query().Get("Ids")
			var items []any
			if idsParam != "" {
				for _, id := range strings.Split(idsParam, ",") {
					if _, ok := allItems[id]; ok {
						items = append(items, cloneItem(id))
					}
				}
			} else {
				// Simulate shared master account leaking MASTER_ACCOUNT_LEAK_MOVIE on unfiltered/filtered upstream queries.
				items = []any{cloneItem("master-leak")}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            items,
				"TotalRecordCount": len(items),
				"StartIndex":       0,
			})
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer origin.Close()

	site, err := db.CreateSiteRecord(Site{
		Name:        "TVSite",
		IngressMode: ingressModePath,
		PathPrefix:  "/tv",
		TargetURL:   origin.URL,
		UAMode:      passthroughUAMode,
		Enabled:     true,
	}, SiteAccountInput{AccountName: "shared", Username: "shared", Password: "secret"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	boolPtr := func(v bool) *bool { return &v }
	ceshiID, err := app.saveShareUser(0, ShareUserInput{
		Username:            "ceshi",
		Password:            "pass1234",
		Enabled:             boolPtr(true),
		IsolateWatchHistory: boolPtr(true),
		Sites:               []ShareUserSiteInput{{SiteID: site.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()

	proxyHandler, ok := app.pm.SiteHandler(site.ID)
	if !ok {
		t.Fatalf("missing site handler")
	}
	loginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewBufferString(`{"Username":"ceshi","Pw":"pass1234"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="chaichai", Device="AndroidTV", DeviceId="tv-1", Version="0.3.2-alpha8"`)
	loginRec := httptest.NewRecorder()
	proxyHandler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID string `json:"Id"`
		} `json:"User"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("unmarshal login: %v", err)
	}

	doGet := func(rawPath string) []map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, rawPath, nil)
		req.Header.Set("X-Emby-Token", loginResp.AccessToken)
		rec := httptest.NewRecorder()
		proxyHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", rawPath, rec.Code, rec.Body.String())
		}
		var env struct {
			Items []map[string]any `json:"Items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal %s: %v body=%s", rawPath, err, rec.Body.String())
		}
		return env.Items
	}

	// 1. Fresh user MUST receive empty lists (zero master account leak!) on all TV watch endpoints.
	for _, path := range []string{
		"/emby/Users/" + loginResp.User.ID + "/Items?Limit=20&Filters=IsResumable&Recursive=true&SortBy=DatePlayed&SortOrder=Descending",
		"/emby/Users/" + loginResp.User.ID + "/Items?Filters=IsPlayed&Recursive=true&Limit=20",
		"/emby/Users/" + loginResp.User.ID + "/Items?IsPlayed=true&Recursive=true",
		"/emby/Users/" + loginResp.User.ID + "/Items?SortBy=DatePlayed&SortOrder=Descending&Limit=20",
	} {
		if items := doGet(path); len(items) != 0 {
			t.Fatalf("expected 0 items for fresh isolated user on %s, got %+v", path, items)
		}
	}

	// 2. Seed one played episode in DB and one IN-MEMORY throttled (unflushed) movie progress event.
	if _, _, err := db.upsertShareWatchHistoryProgress(watchProgressUpsert{
		ShareUserID:    ceshiID,
		SiteID:         site.ID,
		SiteName:       site.Name,
		ItemID:         "user-ep",
		PositionTicks:  0,
		HasPosition:    true,
		LastPlayedAtMS: time.Now().Add(-time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatalf("upsert episode: %v", err)
	}
	if _, err := db.setShareWatchHistoryPlayed(ceshiID, site.ID, site.Name, "user-ep", true, time.Now().Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatalf("mark episode played: %v", err)
	}
	if _, err := db.enrichShareWatchHistoryMetadata(ceshiID, site.ID, site.Name, "user-ep", playbackItemMetadata{
		itemType:      "Episode",
		itemName:      "CeshiOwnEpisode",
		seriesName:    "DemoSeries",
		seasonNumber:  1,
		episodeNumber: 1,
	}); err != nil {
		t.Fatalf("enrich episode: %v", err)
	}

	// Record initial start (flushed) then a throttled progress update (held in memory < 20s, NOT flushed).
	now := time.Now()
	app.pm.shares.watchTracker.record(
		watchThrottleKey{userID: ceshiID, siteID: site.ID, itemID: "user-movie"},
		site.Name, 500*embyTicksPerSecond, true, true, false, nil, now,
	)
	if _, _, err := db.upsertShareWatchHistoryProgress(watchProgressUpsert{
		ShareUserID:    ceshiID,
		SiteID:         site.ID,
		SiteName:       site.Name,
		ItemID:         "user-movie",
		PositionTicks:  500 * embyTicksPerSecond,
		HasPosition:    true,
		LastPlayedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatalf("seed movie: %v", err)
	}
	if _, err := db.enrichShareWatchHistoryMetadata(ceshiID, site.ID, site.Name, "user-movie", playbackItemMetadata{
		itemType: "Movie",
		itemName: "CeshiOwnMovie",
		title:    "CeshiOwnMovie",
	}); err != nil {
		t.Fatalf("enrich movie: %v", err)
	}
	// Simulate throttled in-memory update 5s later (delta < 25s seek threshold, interval < 20s).
	if _, flushed := app.pm.shares.watchTracker.record(
		watchThrottleKey{userID: ceshiID, siteID: site.ID, itemID: "user-movie"},
		site.Name, 505*embyTicksPerSecond, true, false, false, nil, now.Add(5*time.Second),
	); flushed {
		t.Fatalf("expected 5s progress update to stay throttled in memory before query")
	}

	// 3. Querying Filters=IsResumable must flush immediately and return ONLY user-movie with updated 505s ticks.
	resumeItems := doGet("/emby/Users/" + loginResp.User.ID + "/Items?Limit=20&Filters=IsResumable&Recursive=true&SortBy=DatePlayed&SortOrder=Descending")
	if len(resumeItems) != 1 || resumeItems[0]["Id"] != "user-movie" {
		t.Fatalf("expected only user-movie in IsResumable, got %+v", resumeItems)
	}
	ud, _ := resumeItems[0]["UserData"].(map[string]any)
	if gotTicks := int64(ud["PlaybackPositionTicks"].(float64)); gotTicks != 505*embyTicksPerSecond {
		t.Fatalf("expected flushed PlaybackPositionTicks=%d, got %d", 505*embyTicksPerSecond, gotTicks)
	}

	// 4. Querying Filters=IsPlayed must return ONLY user-ep.
	playedItems := doGet("/emby/Users/" + loginResp.User.ID + "/Items?Filters=IsPlayed&Recursive=true&Limit=20")
	if len(playedItems) != 1 || playedItems[0]["Id"] != "user-ep" {
		t.Fatalf("expected only user-ep in IsPlayed, got %+v", playedItems)
	}

	// 5. IncludeItemTypes filter works on RecentHistory (SortBy=DatePlayed).
	movieOnly := doGet("/emby/Users/" + loginResp.User.ID + "/Items?SortBy=DatePlayed&SortOrder=Descending&IncludeItemTypes=Movie&Limit=20")
	if len(movieOnly) != 1 || movieOnly[0]["Id"] != "user-movie" {
		t.Fatalf("expected only user-movie with IncludeItemTypes=Movie, got %+v", movieOnly)
	}
}
