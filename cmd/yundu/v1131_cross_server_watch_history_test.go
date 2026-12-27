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

func TestV1131CrossServerUnifiedWatchHistoryAndResumeSync(t *testing.T) {
	app := newTestApp(t)
	db := app.db

	// Site A (e.g. Roseveil) with numeric Emby item IDs.
	siteAItems := map[string]map[string]any{
		"a-mv-1": {
			"Id":             "a-mv-1",
			"Type":           "Movie",
			"Name":           "Inception",
			"ProductionYear": 2010,
			"ProviderIds":    map[string]any{"Tmdb": "27205", "Imdb": "tt1375666"},
			"RunTimeTicks":   int64(8880 * embyTicksPerSecond),
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "a-mv-1"},
		},
		"a-only-1": {
			"Id":             "a-only-1",
			"Type":           "Movie",
			"Name":           "SiteA Exclusive Film",
			"ProductionYear": 2024,
			"ProviderIds":    map[string]any{"Tmdb": "999991"},
			"RunTimeTicks":   int64(5400 * embyTicksPerSecond),
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "a-only-1"},
		},
		"a-ser-1": {
			"Id":          "a-ser-1",
			"Type":        "Series",
			"Name":        "Severance",
			"ProviderIds": map[string]any{"Tmdb": "95396"},
		},
		"a-ep-1": {
			"Id":                "a-ep-1",
			"Type":              "Episode",
			"Name":              "Good News About Hell",
			"SeriesId":          "a-ser-1",
			"SeriesName":        "Severance",
			"ParentIndexNumber": 1,
			"IndexNumber":       1,
			"ProviderIds":       map[string]any{"Tmdb": "2635611"},
			"RunTimeTicks":      int64(3400 * embyTicksPerSecond),
			"UserData":          map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "a-ep-1"},
		},
		"a-ep-2": {
			"Id":                "a-ep-2",
			"Type":              "Episode",
			"Name":              "Half Loop",
			"SeriesId":          "a-ser-1",
			"SeriesName":        "Severance",
			"ParentIndexNumber": 1,
			"IndexNumber":       2,
			"RunTimeTicks":      int64(3300 * embyTicksPerSecond),
			"UserData":          map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "a-ep-2"},
		},
	}

	// Site B (e.g. RFC-UHD) with COMPLETELY DIFFERENT Emby item IDs, no a-only-1, and polluted shared upstream UserData!
	siteBItems := map[string]map[string]any{
		"b-mv-99": {
			"Id":             "b-mv-99",
			"Type":           "Movie",
			"Name":           "Inception",
			"ProductionYear": 2010,
			"ProviderIds":    map[string]any{"Tmdb": "27205", "Imdb": "tt1375666"},
			"RunTimeTicks":   int64(8880 * embyTicksPerSecond),
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "b-mv-99"},
		},
		"b-ser-88": {
			"Id":          "b-ser-88",
			"Type":        "Series",
			"Name":        "Severance",
			"ProviderIds": map[string]any{"Tmdb": "95396"},
		},
		"b-ep-881": {
			"Id":                "b-ep-881",
			"Type":              "Episode",
			"Name":              "Good News About Hell",
			"SeriesId":          "b-ser-88",
			"SeriesName":        "Severance",
			"ParentIndexNumber": 1,
			"IndexNumber":       1,
			"RunTimeTicks":      int64(3400 * embyTicksPerSecond),
			"UserData":          map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "b-ep-881"},
		},
		"b-ep-882": {
			"Id":                "b-ep-882",
			"Type":              "Episode",
			"Name":              "Half Loop",
			"SeriesId":          "b-ser-88",
			"SeriesName":        "Severance",
			"ParentIndexNumber": 1,
			"IndexNumber":       2,
			"RunTimeTicks":      int64(3300 * embyTicksPerSecond),
			"UserData":          map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "b-ep-882"},
		},
		"b-other-user-movie": {
			"Id":             "b-other-user-movie",
			"Type":           "Movie",
			"Name":           "Someone Elses Movie",
			"ProductionYear": 2022,
			"RunTimeTicks":   int64(5000 * embyTicksPerSecond),
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(777 * embyTicksPerSecond), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "b-other-user-movie"},
		},
	}

	makeEmbyOrigin := func(serverID, uid, tok string, catalog map[string]map[string]any, seriesID string, epIDs []string) *httptest.Server {
		clone := func(m map[string]any) map[string]any {
			raw, _ := json.Marshal(m)
			var out map[string]any
			_ = json.Unmarshal(raw, &out)
			return out
		}
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(p, "/Users/AuthenticateByName"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": tok,
					"User":        map[string]any{"Id": uid},
					"ServerId":    serverID,
				})
			case r.Method == http.MethodGet && strings.HasSuffix(p, "/Shows/"+seriesID+"/Episodes"):
				eps := make([]any, 0, len(epIDs))
				for _, eid := range epIDs {
					eps = append(eps, clone(catalog[eid]))
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": eps, "TotalRecordCount": len(eps)})
			case r.Method == http.MethodGet && strings.HasSuffix(p, "/Items"):
				q := r.URL.Query()
				var out []any
				if ids := q.Get("Ids"); ids != "" {
					for _, id := range strings.Split(ids, ",") {
						if it, ok := catalog[id]; ok {
							out = append(out, clone(it))
						}
					}
				} else if anyProv := q.Get("AnyProviderIdEquals"); anyProv != "" {
					incType := q.Get("IncludeItemTypes")
					parts := strings.SplitN(anyProv, ".", 2)
					for _, it := range catalog {
						if incType != "" && it["Type"] != incType {
							continue
						}
						tID, iID := extractProviderIDsFromMap(it["ProviderIds"])
						if len(parts) == 2 && ((strings.EqualFold(parts[0], "tmdb") && tID == parts[1]) || (strings.EqualFold(parts[0], "imdb") && strings.EqualFold(iID, parts[1]))) {
							out = append(out, clone(it))
						}
					}
				} else if term := strings.ToLower(q.Get("SearchTerm")); term != "" {
					incType := q.Get("IncludeItemTypes")
					for _, it := range catalog {
						if incType != "" && it["Type"] != incType {
							continue
						}
						if name, _ := it["Name"].(string); strings.Contains(strings.ToLower(name), term) {
							out = append(out, clone(it))
						}
					}
				} else {
					for _, it := range catalog {
						if it["Type"] != "Series" {
							out = append(out, clone(it))
						}
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": out, "TotalRecordCount": len(out), "StartIndex": 0})
			case r.Method == http.MethodGet && strings.Contains(p, "/Items/"):
				segs := strings.Split(strings.Trim(p, "/"), "/")
				id := segs[len(segs)-1]
				if it, ok := catalog[id]; ok {
					_ = json.NewEncoder(w).Encode(clone(it))
					return
				}
				w.WriteHeader(http.StatusNotFound)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
	}

	originA := makeEmbyOrigin("srv-a", "uid-a", "tok-a", siteAItems, "a-ser-1", []string{"a-ep-1", "a-ep-2"})
	defer originA.Close()
	originB := makeEmbyOrigin("srv-b", "uid-b", "tok-b", siteBItems, "b-ser-88", []string{"b-ep-881", "b-ep-882"})
	defer originB.Close()

	siteA, err := db.CreateSiteRecord(Site{
		Name:        "ServerA",
		ListenPort:  19101,
		IngressMode: ingressModePath,
		PathPrefix:  "/srva",
		TargetURL:   originA.URL,
		UAMode:      passthroughUAMode,
		Enabled:     true,
	}, SiteAccountInput{AccountName: "acc-a", Username: "acc-a", Password: "secret"})
	if err != nil {
		t.Fatalf("create siteA: %v", err)
	}
	siteB, err := db.CreateSiteRecord(Site{
		Name:        "ServerB",
		ListenPort:  19102,
		IngressMode: ingressModePath,
		PathPrefix:  "/srvb",
		TargetURL:   originB.URL,
		UAMode:      passthroughUAMode,
		Enabled:     true,
	}, SiteAccountInput{AccountName: "acc-b", Username: "acc-b", Password: "secret"})
	if err != nil {
		t.Fatalf("create siteB: %v", err)
	}
	if err := app.pm.StartSite(*siteA); err != nil {
		t.Fatalf("start siteA: %v", err)
	}
	if err := app.pm.StartSite(*siteB); err != nil {
		t.Fatalf("start siteB: %v", err)
	}

	boolPtr := func(v bool) *bool { return &v }
	userID, err := app.saveShareUser(0, ShareUserInput{
		Username:            "ws",
		Password:            "pass1234",
		Enabled:             boolPtr(true),
		IsolateWatchHistory: boolPtr(true),
		Sites:               []ShareUserSiteInput{{SiteID: siteA.ID}, {SiteID: siteB.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()

	handlerA, _ := app.pm.SiteHandler(siteA.ID)
	handlerB, _ := app.pm.SiteHandler(siteB.ID)

	loginSite := func(h http.Handler) string {
		body, _ := json.Marshal(map[string]string{"Username": "ws", "Pw": "pass1234"})
		req := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="Phone", DeviceId="dev-ws", Version="1.0.0"`)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("login status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			AccessToken string `json:"AccessToken"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.AccessToken
	}

	tokA := loginSite(handlerA)
	tokB := loginSite(handlerB)

	// 1. On ServerA: watch Inception (a-mv-1) to 450s, watch SiteA Exclusive (a-only-1) to 120s, finish Severance S01E01 (a-ep-1).
	sendStop := func(h http.Handler, tok, itemID string, posSec int64) {
		for _, path := range []string{"/emby/Sessions/Playing", "/emby/Sessions/Playing/Stopped"} {
			p, _ := json.Marshal(map[string]any{"ItemId": itemID, "PlaySessionId": "ps-" + itemID, "PositionTicks": posSec * embyTicksPerSecond})
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(p))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Emby-Token", tok)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("%s status=%d", path, rec.Code)
			}
		}
	}
	sendStop(handlerA, tokA, "a-only-1", 120)
	time.Sleep(15 * time.Millisecond)
	sendStop(handlerA, tokA, "a-mv-1", 450)

	playedReq := httptest.NewRequest(http.MethodPost, "/emby/Users/uid-a/PlayedItems/a-ep-1", nil)
	playedReq.Header.Set("X-Emby-Token", tokA)
	playedRec := httptest.NewRecorder()
	handlerA.ServeHTTP(playedRec, playedReq)
	if playedRec.Code != http.StatusOK {
		t.Fatalf("a-ep-1 played status=%d", playedRec.Code)
	}

	// Wait for async metadata enrichment (TMDB + Series TMDB) to promote canonical keys.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		idx, _ := db.loadUserWatchIndexForSite(userID, siteA.ID)
		_, ok1 := idx.byMediaKey["movie:tmdb:27205"]
		_, ok2 := idx.byMediaKey["movie:tmdb:999991"]
		_, ok3 := idx.byMediaKey["ep:series:tmdb:95396:s1e1"]
		if ok1 && ok2 && ok3 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 2. Now user switches to ServerB!
	//    GET /Items/Resume on ServerB MUST show b-mv-99 (Inception) at 450s and skip a-only-1 cleanly!
	reqResumeB := httptest.NewRequest(http.MethodGet, "/emby/Users/uid-b/Items/Resume?Limit=12", nil)
	reqResumeB.Header.Set("X-Emby-Token", tokB)
	recResumeB := httptest.NewRecorder()
	handlerB.ServeHTTP(recResumeB, reqResumeB)
	if recResumeB.Code != http.StatusOK {
		t.Fatalf("ServerB Resume status=%d body=%s", recResumeB.Code, recResumeB.Body.String())
	}
	var resumeB struct {
		Items []struct {
			ID       string `json:"Id"`
			Name     string `json:"Name"`
			UserData struct {
				PlaybackPositionTicks int64 `json:"PlaybackPositionTicks"`
				Played                bool  `json:"Played"`
			} `json:"UserData"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(recResumeB.Body.Bytes(), &resumeB); err != nil {
		t.Fatalf("decode ServerB resume: %v", err)
	}
	if len(resumeB.Items) != 1 || resumeB.Items[0].ID != "b-mv-99" {
		t.Fatalf("ServerB Resume items = %+v, want only [b-mv-99]", resumeB.Items)
	}
	if resumeB.Items[0].UserData.PlaybackPositionTicks != 450*embyTicksPerSecond {
		t.Fatalf("ServerB Resume ticks = %d, want 450s", resumeB.Items[0].UserData.PlaybackPositionTicks)
	}

	// 3. GET /Shows/NextUp on ServerB MUST resolve Severance S01E02 (b-ep-882) automatically!
	reqNextUpB := httptest.NewRequest(http.MethodGet, "/emby/Shows/NextUp?Limit=10", nil)
	reqNextUpB.Header.Set("X-Emby-Token", tokB)
	recNextUpB := httptest.NewRecorder()
	handlerB.ServeHTTP(recNextUpB, reqNextUpB)
	if recNextUpB.Code != http.StatusOK {
		t.Fatalf("ServerB NextUp status=%d body=%s", recNextUpB.Code, recNextUpB.Body.String())
	}
	var nextUpB struct {
		Items []struct {
			ID string `json:"Id"`
		} `json:"Items"`
	}
	_ = json.Unmarshal(recNextUpB.Body.Bytes(), &nextUpB)
	if len(nextUpB.Items) != 1 || nextUpB.Items[0].ID != "b-ep-882" {
		t.Fatalf("ServerB NextUp items = %+v, want [b-ep-882]", nextUpB.Items)
	}

	// 4. GET /Users/uid-b/Items on ServerB: b-mv-99 shows 450s, b-ep-881 shows Played=true, b-other-user-movie is zeroed!
	reqItemsB := httptest.NewRequest(http.MethodGet, "/emby/Users/uid-b/Items", nil)
	reqItemsB.Header.Set("X-Emby-Token", tokB)
	recItemsB := httptest.NewRecorder()
	handlerB.ServeHTTP(recItemsB, reqItemsB)
	var itemsB struct {
		Items []struct {
			ID       string `json:"Id"`
			UserData struct {
				PlaybackPositionTicks int64 `json:"PlaybackPositionTicks"`
				Played                bool  `json:"Played"`
			} `json:"UserData"`
		} `json:"Items"`
	}
	_ = json.Unmarshal(recItemsB.Body.Bytes(), &itemsB)
	byIDB := map[string]struct {
		pos    int64
		played bool
	}{}
	for _, it := range itemsB.Items {
		byIDB[it.ID] = struct {
			pos    int64
			played bool
		}{it.UserData.PlaybackPositionTicks, it.UserData.Played}
	}
	if byIDB["b-mv-99"].pos != 450*embyTicksPerSecond {
		t.Fatalf("b-mv-99 on ServerB = %+v, want 450s", byIDB["b-mv-99"])
	}
	if !byIDB["b-ep-881"].played {
		t.Fatalf("b-ep-881 on ServerB should be Played=true from ServerA")
	}
	if byIDB["b-other-user-movie"].pos != 0 {
		t.Fatalf("b-other-user-movie should be zeroed, got %+v", byIDB["b-other-user-movie"])
	}

	// 5. Continue watching Inception on ServerB to 1200s -> MUST merge into the SAME single row (total still 3),
	//    and switching BACK to ServerA MUST show a-mv-1 at 1200s!
	sendStop(handlerB, tokB, "b-mv-99", 1200)
	hist, err := db.listShareWatchHistory(userID, shareWatchHistoryFilter{}, true)
	if err != nil {
		t.Fatalf("listShareWatchHistory: %v", err)
	}
	if hist.Total != 3 {
		t.Fatalf("unified history should stay 3 records (no duplicate across A & B), got %d: %+v", hist.Total, hist.Items)
	}

	reqResumeA := httptest.NewRequest(http.MethodGet, "/emby/Users/uid-a/Items/Resume?Limit=12", nil)
	reqResumeA.Header.Set("X-Emby-Token", tokA)
	recResumeA := httptest.NewRecorder()
	handlerA.ServeHTTP(recResumeA, reqResumeA)
	var resumeA struct {
		Items []struct {
			ID       string `json:"Id"`
			UserData struct {
				PlaybackPositionTicks int64 `json:"PlaybackPositionTicks"`
			} `json:"UserData"`
		} `json:"Items"`
	}
	_ = json.Unmarshal(recResumeA.Body.Bytes(), &resumeA)
	if len(resumeA.Items) < 1 || resumeA.Items[0].ID != "a-mv-1" || resumeA.Items[0].UserData.PlaybackPositionTicks != 1200*embyTicksPerSecond {
		t.Fatalf("ServerA Resume after ServerB watch = %+v, want a-mv-1 at 1200s first", resumeA.Items)
	}

	// 6. Deleting ServerA completely MUST NOT delete the user's unified watch history!
	app.pm.StopSite(siteA.ID)
	if _, err := db.db.Exec(`DELETE FROM sites WHERE id=?`, siteA.ID); err != nil {
		t.Fatalf("delete siteA: %v", err)
	}
	histAfterDelete, err := db.listShareWatchHistory(userID, shareWatchHistoryFilter{}, true)
	if err != nil {
		t.Fatalf("listShareWatchHistory after site delete: %v", err)
	}
	if histAfterDelete.Total != 3 {
		t.Fatalf("watch history should survive site deletion: got %d, want 3", histAfterDelete.Total)
	}
	foundSiteAOnly := false
	for _, it := range histAfterDelete.Items {
		if it.Title == "SiteA Exclusive Film" && it.SiteName == "ServerA" {
			foundSiteAOnly = true
		}
	}
	if !foundSiteAOnly {
		t.Fatalf("expected SiteA Exclusive Film with preserved SiteName='ServerA', got %+v", histAfterDelete.Items)
	}
}

func TestV1131SchemaMigrationFromV1130IsLossless(t *testing.T) {
	app := newTestApp(t)
	db := app.db

	// Simulate a v1.13.0 legacy share_watch_history table (without media_key).
	if _, err := db.db.Exec(`DROP TABLE IF EXISTS share_watch_site_map; DROP TABLE IF EXISTS share_watch_history;`); err != nil {
		t.Fatalf("drop new tables: %v", err)
	}
	if _, err := db.db.Exec(`
		CREATE TABLE share_watch_history (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			share_user_id INTEGER NOT NULL,
			site_id INTEGER NOT NULL,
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
		)
	`); err != nil {
		t.Fatalf("create v1.13.0 table: %v", err)
	}
	site, err := db.CreateSiteRecord(Site{Name: "OldSite", ListenPort: 19103, IngressMode: ingressModePath, PathPrefix: "/old", TargetURL: "https://old.example", Enabled: true}, SiteAccountInput{AccountName: "old", Username: "old", Password: "secret"})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	boolPtr := func(v bool) *bool { return &v }
	uid, err := app.saveShareUser(0, ShareUserInput{
		Username: "migrated", Password: "pass1234", Enabled: boolPtr(true), Sites: []ShareUserSiteInput{{SiteID: site.ID}},
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if _, err := db.db.Exec(`
		INSERT INTO share_watch_history(share_user_id, site_id, item_id, item_type, title, position_ticks, runtime_ticks, played, watched_seconds, last_played_at_ms)
		VALUES(?, ?, 'legacy-1', 'Movie', 'Dune', 6000000000, 90000000000, 0, 600, 1798000000000)
	`, uid, site.ID); err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}

	conn, err := db.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("db conn: %v", err)
	}
	err = ensureShareWatchHistorySchema(context.Background(), conn)
	_ = conn.Close()
	if err != nil {
		t.Fatalf("migrate v1.13.0 -> v1.13.1: %v", err)
	}

	hist, err := db.listShareWatchHistory(uid, shareWatchHistoryFilter{}, true)
	if err != nil || hist.Total != 1 || hist.Items[0].Title != "Dune" || hist.Items[0].SiteName != "OldSite" {
		t.Fatalf("migrated history mismatch: err=%v hist=%+v", err, hist)
	}
	if mapped, _, ok := db.lookupShareWatchSiteMap(site.ID, hist.Items[0].MediaKey); !ok || mapped != "legacy-1" {
		t.Fatalf("expected site_map entry for legacy-1, got ok=%v mapped=%q", ok, mapped)
	}
}
