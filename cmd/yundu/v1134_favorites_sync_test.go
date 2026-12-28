package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestV1134CrossServerUnifiedFavoritesSyncE2E(t *testing.T) {
	app := newTestApp(t)
	db := app.db

	var upstreamFavCallsA atomic.Int32
	var upstreamFavCallsB atomic.Int32

	siteAItems := map[string]map[string]any{
		"a-mv-1": {
			"Id":             "a-mv-1",
			"Type":           "Movie",
			"Name":           "Dune",
			"ProductionYear": 2021,
			"ProviderIds":    map[string]any{"Tmdb": "438631", "Imdb": "tt1160419"},
			"RunTimeTicks":   int64(9300 * embyTicksPerSecond),
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "a-mv-1"},
		},
		"a-only-1": {
			"Id":             "a-only-1",
			"Type":           "Movie",
			"Name":           "SiteA Exclusive Cut",
			"ProductionYear": 2025,
			"ProviderIds":    map[string]any{"Tmdb": "999998"},
			"RunTimeTicks":   int64(5400 * embyTicksPerSecond),
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "a-only-1"},
		},
		"a-ser-1": {
			"Id":             "a-ser-1",
			"Type":           "Series",
			"Name":           "Severance",
			"ProductionYear": 2022,
			"ProviderIds":    map[string]any{"Tmdb": "95396", "Imdb": "tt11280740"},
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "a-ser-1"},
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
	}

	siteBItems := map[string]map[string]any{
		"b-mv-99": {
			"Id":             "b-mv-99",
			"Type":           "Movie",
			"Name":           "Dune",
			"ProductionYear": 2021,
			"ProviderIds":    map[string]any{"Tmdb": "438631", "Imdb": "tt1160419"},
			"RunTimeTicks":   int64(9300 * embyTicksPerSecond),
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "b-mv-99"},
		},
		"b-ser-88": {
			"Id":             "b-ser-88",
			"Type":           "Series",
			"Name":           "Severance",
			"ProductionYear": 2022,
			"ProviderIds":    map[string]any{"Tmdb": "95396", "Imdb": "tt11280740"},
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "b-ser-88"},
		},
		"b-ep-881": {
			"Id":                "b-ep-881",
			"Type":              "Episode",
			"Name":              "Good News About Hell",
			"SeriesId":          "b-ser-88",
			"SeriesName":        "Severance",
			"ParentIndexNumber": 1,
			"IndexNumber":       1,
			"ProviderIds":       map[string]any{"Tmdb": "2635611"},
			"RunTimeTicks":      int64(3400 * embyTicksPerSecond),
			"UserData":          map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": false, "Key": "b-ep-881"},
		},
		"b-polluted-fav": {
			"Id":             "b-polluted-fav",
			"Type":           "Movie",
			"Name":           "Shared Account Favorite",
			"ProductionYear": 2020,
			"ProviderIds":    map[string]any{"Tmdb": "777001"},
			"RunTimeTicks":   int64(5000 * embyTicksPerSecond),
			"UserData":       map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "PlayCount": 0, "IsFavorite": true, "Key": "b-polluted-fav"},
		},
	}

	makeEmbyOrigin := func(serverID, uid, tok string, catalog map[string]map[string]any, seriesID string, epIDs []string, favCounter *atomic.Int32) *httptest.Server {
		var loginSeq atomic.Int32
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
				seq := loginSeq.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": tok + "-" + strconv.Itoa(int(seq)),
					"User":        map[string]any{"Id": uid},
					"ServerId":    serverID,
				})
			case (r.Method == http.MethodPost || r.Method == http.MethodDelete) && strings.Contains(strings.ToLower(p), "/favoriteitems/"):
				favCounter.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"IsFavorite": r.Method == http.MethodPost})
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
						if incType != "" && !strings.EqualFold(it["Type"].(string), incType) {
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
						if incType != "" && !strings.EqualFold(it["Type"].(string), incType) {
							continue
						}
						if name, _ := it["Name"].(string); strings.Contains(strings.ToLower(name), term) {
							out = append(out, clone(it))
						}
					}
				} else {
					for _, it := range catalog {
						out = append(out, clone(it))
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

	originA := makeEmbyOrigin("srv-a", "uid-a", "tok-a", siteAItems, "a-ser-1", []string{"a-ep-1"}, &upstreamFavCallsA)
	defer originA.Close()
	originB := makeEmbyOrigin("srv-b", "uid-b", "tok-b", siteBItems, "b-ser-88", []string{"b-ep-881"}, &upstreamFavCallsB)
	defer originB.Close()

	siteA, err := db.CreateSiteRecord(Site{
		Name:        "ServerA",
		ListenPort:  19201,
		IngressMode: ingressModePath,
		PathPrefix:  "/fava",
		TargetURL:   originA.URL,
		UAMode:      passthroughUAMode,
		Enabled:     true,
	}, SiteAccountInput{AccountName: "acc-a", Username: "acc-a", Password: "secret"})
	if err != nil {
		t.Fatalf("create siteA: %v", err)
	}
	siteB, err := db.CreateSiteRecord(Site{
		Name:        "ServerB",
		ListenPort:  19202,
		IngressMode: ingressModePath,
		PathPrefix:  "/favb",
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
		t.Fatalf("saveShareUser ws: %v", err)
	}
	bobID, err := app.saveShareUser(0, ShareUserInput{
		Username:            "bob",
		Password:            "pass1234",
		Enabled:             boolPtr(true),
		IsolateWatchHistory: boolPtr(true),
		Sites:               []ShareUserSiteInput{{SiteID: siteA.ID}, {SiteID: siteB.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser bob: %v", err)
	}
	app.reloadShareUsers()

	handlerA, _ := app.pm.SiteHandler(siteA.ID)
	handlerB, _ := app.pm.SiteHandler(siteB.ID)

	loginSite := func(h http.Handler, username string) string {
		body, _ := json.Marshal(map[string]string{"Username": username, "Pw": "pass1234"})
		req := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Infuse", Device="AppleTV", DeviceId="dev-`+username+`", Version="8.0"`)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("login %s status=%d body=%s", username, rec.Code, rec.Body.String())
		}
		var out struct {
			AccessToken string `json:"AccessToken"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.AccessToken
	}

	tokA := loginSite(handlerA, "ws")
	tokB := loginSite(handlerB, "ws")
	bobTokB := loginSite(handlerB, "bob")

	// 1. User watches a-mv-1 (Dune) to 300s on ServerA, then favorites a-mv-1, a-ser-1, a-only-1, a-ep-1.
	for _, path := range []string{"/emby/Sessions/Playing", "/emby/Sessions/Playing/Stopped"} {
		p, _ := json.Marshal(map[string]any{"ItemId": "a-mv-1", "PlaySessionId": "ps-dune", "PositionTicks": int64(300 * embyTicksPerSecond)})
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(p))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Token", tokA)
		rec := httptest.NewRecorder()
		handlerA.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s status=%d", path, rec.Code)
		}
	}

	favOn := func(h http.Handler, tok, uid, itemID string) map[string]any {
		req := httptest.NewRequest(http.MethodPost, "/emby/Users/"+uid+"/FavoriteItems/"+itemID, nil)
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST FavoriteItems/%s status=%d body=%s", itemID, rec.Code, rec.Body.String())
		}
		var ud map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &ud); err != nil {
			t.Fatalf("decode FavoriteItems response: %v", err)
		}
		return ud
	}

	udDune := favOn(handlerA, tokA, "uid-a", "a-mv-1")
	if udDune["IsFavorite"] != true {
		t.Fatalf("expected IsFavorite=true on Dune response, got %+v", udDune)
	}
	if int64(udDune["PlaybackPositionTicks"].(float64)) != 300*embyTicksPerSecond {
		t.Fatalf("favorite response clobbered watch position: %+v", udDune)
	}
	time.Sleep(10 * time.Millisecond)
	favOn(handlerA, tokA, "uid-a", "a-only-1")
	time.Sleep(10 * time.Millisecond)
	favOn(handlerA, tokA, "uid-a", "a-ser-1")
	time.Sleep(10 * time.Millisecond)
	favOn(handlerA, tokA, "uid-a", "a-ep-1")

	if got := upstreamFavCallsA.Load(); got != 0 {
		t.Fatalf("isolated user mutated upstream FavoriteItems on Site A %d times, want 0", got)
	}

	// Verify marking a favorited item as Played preserves IsFavorite=true in response.
	playedReq := httptest.NewRequest(http.MethodPost, "/emby/Users/uid-a/PlayedItems/a-ep-1", nil)
	playedReq.Header.Set("X-Emby-Token", tokA)
	playedRec := httptest.NewRecorder()
	handlerA.ServeHTTP(playedRec, playedReq)
	var playedUD map[string]any
	_ = json.Unmarshal(playedRec.Body.Bytes(), &playedUD)
	if playedUD["Played"] != true || playedUD["IsFavorite"] != true {
		t.Fatalf("PlayedItems response should preserve IsFavorite=true, got %+v", playedUD)
	}

	// Wait for async metadata enrichment to promote all 4 canonical keys.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		idx, _ := db.loadUserFavoritesIndexForSite(userID, siteA.ID)
		_, ok1 := idx.byMediaKey["movie:tmdb:438631"]
		_, ok2 := idx.byMediaKey["movie:tmdb:999998"]
		_, ok3 := idx.byMediaKey["series:tmdb:95396"]
		_, ok4 := idx.byMediaKey["ep:series:tmdb:95396:s1e1"]
		if ok1 && ok2 && ok3 && ok4 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 2. Switch to ServerB: GET /Items?Filters=IsFavorite MUST resolve b-ep-881, b-ser-88, b-mv-99 and skip a-only-1!
	getItems := func(h http.Handler, tok, pathWithQuery string) []map[string]any {
		req := httptest.NewRequest(http.MethodGet, pathWithQuery, nil)
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", pathWithQuery, rec.Code, rec.Body.String())
		}
		var env struct {
			Items []map[string]any `json:"Items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode %s: %v", pathWithQuery, err)
		}
		return env.Items
	}

	favItemsB := getItems(handlerB, tokB, "/emby/Users/uid-b/Items?Recursive=true&Filters=IsFavorite")
	if len(favItemsB) != 3 {
		dbFavs, _ := db.listAllUserFavorites(userID, 20)
		t.Fatalf("ServerB Filters=IsFavorite count=%d, want 3 (ep, series, movie), got %+v; dbFavs=%+v", len(favItemsB), favItemsB, dbFavs)
	}
	gotIDs := []string{favItemsB[0]["Id"].(string), favItemsB[1]["Id"].(string), favItemsB[2]["Id"].(string)}
	if gotIDs[0] != "b-ep-881" || gotIDs[1] != "b-ser-88" || gotIDs[2] != "b-mv-99" {
		t.Fatalf("ServerB favorites order/ids = %v, want [b-ep-881 b-ser-88 b-mv-99]", gotIDs)
	}
	for _, it := range favItemsB {
		ud, _ := it["UserData"].(map[string]any)
		if ud["IsFavorite"] != true {
			t.Fatalf("ServerB favorite item %v missing IsFavorite=true: %+v", it["Id"], ud)
		}
	}

	// Filtered by IncludeItemTypes=Series and IsFavorite=true query param.
	seriesFavB := getItems(handlerB, tokB, "/emby/Users/uid-b/Items?Recursive=true&Filters=IsFavorite&IncludeItemTypes=Series")
	if len(seriesFavB) != 1 || seriesFavB[0]["Id"] != "b-ser-88" {
		t.Fatalf("ServerB Series favorites = %+v, want [b-ser-88]", seriesFavB)
	}
	movieFavB := getItems(handlerB, tokB, "/emby/Users/uid-b/Items?Recursive=true&IsFavorite=true&IncludeItemTypes=Movie")
	if len(movieFavB) != 1 || movieFavB[0]["Id"] != "b-mv-99" {
		t.Fatalf("ServerB Movie favorites = %+v, want [b-mv-99]", movieFavB)
	}

	// 3. Normal library browse on ServerB:
	//    - ws sees IsFavorite=true on b-mv-99, b-ser-88, b-ep-881 AND IsFavorite=false on b-polluted-fav!
	//    - bob sees IsFavorite=false on ALL items and empty Filters=IsFavorite!
	wsAllB := getItems(handlerB, tokB, "/emby/Users/uid-b/Items")
	wsFavByID := map[string]bool{}
	for _, it := range wsAllB {
		ud, _ := it["UserData"].(map[string]any)
		wsFavByID[it["Id"].(string)], _ = ud["IsFavorite"].(bool)
	}
	if !wsFavByID["b-mv-99"] || !wsFavByID["b-ser-88"] || !wsFavByID["b-ep-881"] || wsFavByID["b-polluted-fav"] {
		t.Fatalf("ws ServerB UserData.IsFavorite mismatch: %+v", wsFavByID)
	}

	bobFavB := getItems(handlerB, bobTokB, "/emby/Users/uid-b/Items?Recursive=true&Filters=IsFavorite")
	if len(bobFavB) != 0 {
		t.Fatalf("bob should have 0 favorites on ServerB, got %+v", bobFavB)
	}
	bobAllB := getItems(handlerB, bobTokB, "/emby/Users/uid-b/Items")
	for _, it := range bobAllB {
		ud, _ := it["UserData"].(map[string]any)
		if fav, _ := ud["IsFavorite"].(bool); fav {
			t.Fatalf("bob leaked IsFavorite=true on %v", it["Id"])
		}
	}

	// 4. Un-favorite Dune on ServerB (DELETE /FavoriteItems/b-mv-99) -> removed on BOTH ServerB AND ServerA!
	delDuneReq := httptest.NewRequest(http.MethodDelete, "/emby/Users/uid-b/FavoriteItems/b-mv-99", nil)
	delDuneReq.Header.Set("X-Emby-Token", tokB)
	delDuneRec := httptest.NewRecorder()
	handlerB.ServeHTTP(delDuneRec, delDuneReq)
	if delDuneRec.Code != http.StatusOK {
		t.Fatalf("DELETE b-mv-99 status=%d body=%s", delDuneRec.Code, delDuneRec.Body.String())
	}
	if got := upstreamFavCallsB.Load(); got != 0 {
		t.Fatalf("isolated user mutated upstream FavoriteItems on Site B %d times, want 0", got)
	}
	movieFavA := getItems(handlerA, tokA, "/emby/Users/uid-a/Items?Recursive=true&Filters=IsFavorite&IncludeItemTypes=Movie")
	if len(movieFavA) != 1 || movieFavA[0]["Id"] != "a-only-1" {
		t.Fatalf("ServerA movie favorites after ServerB un-favorite = %+v, want only [a-only-1]", movieFavA)
	}

	// 5. Cold-cache cross-server un-favorite: wipe site_map for Site B and DELETE b-ser-88 directly.
	if _, err := db.db.Exec(`DELETE FROM share_watch_site_map WHERE site_id=?`, siteB.ID); err != nil {
		t.Fatalf("wipe site_map: %v", err)
	}
	delSerReq := httptest.NewRequest(http.MethodDelete, "/emby/Users/uid-b/FavoriteItems/b-ser-88", nil)
	delSerReq.Header.Set("X-Emby-Token", tokB)
	delSerRec := httptest.NewRecorder()
	handlerB.ServeHTTP(delSerRec, delSerReq)
	if delSerRec.Code != http.StatusOK {
		t.Fatalf("cold-cache DELETE b-ser-88 status=%d", delSerRec.Code)
	}
	seriesFavA := getItems(handlerA, tokA, "/emby/Users/uid-a/Items?Recursive=true&Filters=IsFavorite&IncludeItemTypes=Series")
	if len(seriesFavA) != 0 {
		t.Fatalf("ServerA series favorites after cold-cache ServerB un-favorite = %+v, want empty", seriesFavA)
	}

	// 6. Self-service /api/me/favorites & cross-user delete protection.
	var wsHash, bobHash string
	_ = db.db.QueryRow(`SELECT password_hash FROM share_users WHERE id=?`, userID).Scan(&wsHash)
	_ = db.db.QueryRow(`SELECT password_hash FROM share_users WHERE id=?`, bobID).Scan(&bobHash)
	wsCookie := &http.Cookie{Name: shareSessionCookie, Value: signShareSession(userID, wsHash, time.Now())}
	bobCookie := &http.Cookie{Name: shareSessionCookie, Value: signShareSession(bobID, bobHash, time.Now())}

	listReq := httptest.NewRequest(http.MethodGet, "/api/me/favorites", nil)
	listReq.Host = "panel.local"
	listReq.AddCookie(wsCookie)
	listRec := httptest.NewRecorder()
	app.handleShareSelf(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/me/favorites status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var favResp ShareFavoritesResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &favResp); err != nil {
		t.Fatalf("decode /api/me/favorites: %v", err)
	}
	if favResp.Total != 2 || favResp.Summary.MovieCount != 1 || favResp.Summary.EpisodeCount != 1 {
		t.Fatalf("unexpected /api/me/favorites summary/total: %+v", favResp)
	}

	// Bob tries to delete ws's favorite -> 404.
	crossDel := httptest.NewRequest(http.MethodDelete, "/api/me/favorites/"+strconv.FormatInt(favResp.Items[0].ID, 10), nil)
	crossDel.Host = "panel.local"
	crossDel.Header.Set("Origin", "http://panel.local")
	crossDel.AddCookie(bobCookie)
	crossRec := httptest.NewRecorder()
	app.handleShareSelf(crossRec, crossDel)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("cross-user favorite delete status=%d, want 404", crossRec.Code)
	}

	// 7. Deleting Site A preserves ws's favorites with site_name snapshot.
	app.pm.StopSite(siteA.ID)
	if err := db.DeleteSite(siteA.ID); err != nil {
		t.Fatalf("DeleteSite A: %v", err)
	}
	afterDelete, err := db.listShareFavorites(userID, shareFavoritesFilter{}, true)
	if err != nil || afterDelete.Total != 2 {
		t.Fatalf("favorites lost after site deletion: total=%d err=%v", afterDelete.Total, err)
	}
	for _, item := range afterDelete.Items {
		if item.SiteName != "ServerA" {
			t.Fatalf("site_name snapshot lost after site delete: %+v", item)
		}
	}

	// 8. Clear favorites via /api/me/favorites DELETE.
	clearReq := httptest.NewRequest(http.MethodDelete, "/api/me/favorites", nil)
	clearReq.Host = "panel.local"
	clearReq.Header.Set("Origin", "http://panel.local")
	clearReq.AddCookie(wsCookie)
	clearRec := httptest.NewRecorder()
	app.handleShareSelf(clearRec, clearReq)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/me/favorites status=%d body=%s", clearRec.Code, clearRec.Body.String())
	}
	afterClear, _ := db.listShareFavorites(userID, shareFavoritesFilter{}, true)
	if afterClear.Total != 0 {
		t.Fatalf("expected 0 favorites after clear, got %d", afterClear.Total)
	}
}

func TestV1134VirtualSwitchFavoriteNeverPollutesFavoritesTable(t *testing.T) {
	app := newTestApp(t)
	db := app.db

	makeOrigin := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": "tok-" + name,
					"User":        map[string]any{"Id": "uid-" + name},
					"ServerId":    "srv-" + name,
				})
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Items":[],"TotalRecordCount":0}`))
		}))
	}
	originA := makeOrigin("a")
	defer originA.Close()
	originB := makeOrigin("b")
	defer originB.Close()

	siteA, err := db.CreateSiteRecord(Site{
		Name: "LineA", ListenPort: 19211, IngressMode: ingressModePath, PathPrefix: "/la", TargetURL: originA.URL, UAMode: passthroughUAMode, Enabled: true,
	}, SiteAccountInput{AccountName: "a", Username: "a", Password: "secret"})
	if err != nil {
		t.Fatalf("create siteA: %v", err)
	}
	siteB, err := db.CreateSiteRecord(Site{
		Name: "LineB", ListenPort: 19212, IngressMode: ingressModePath, PathPrefix: "/lb", TargetURL: originB.URL, UAMode: passthroughUAMode, Enabled: true,
	}, SiteAccountInput{AccountName: "b", Username: "b", Password: "secret"})
	if err != nil {
		t.Fatalf("create siteB: %v", err)
	}
	_ = app.pm.StartSite(*siteA)
	_ = app.pm.StartSite(*siteB)

	boolPtr := func(v bool) *bool { return &v }
	userID, err := app.saveShareUser(0, ShareUserInput{
		Username:            "switcher",
		Password:            "pass1234",
		RoutePrefix:         "/sw",
		Enabled:             boolPtr(true),
		IsolateWatchHistory: boolPtr(true),
		Sites:               []ShareUserSiteInput{{SiteID: siteA.ID}, {SiteID: siteB.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()

	panel := newPersonalSharePanelServer(t, app)

	// Personal route login via panel HTTP server.
	loginBody, _ := json.Marshal(map[string]string{"Username": "switcher", "Pw": "pass1234"})
	loginReq, _ := http.NewRequest(http.MethodPost, panel.URL+"/sw/emby/Users/AuthenticateByName", bytes.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="iPhone", DeviceId="dev-sw", Version="1.0"`)
	loginRes, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatalf("personal login: %v", err)
	}
	defer loginRes.Body.Close()
	if loginRes.StatusCode != http.StatusOK {
		t.Fatalf("personal login status=%d", loginRes.StatusCode)
	}
	var loginOut struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID string `json:"Id"`
		} `json:"User"`
	}
	_ = json.NewDecoder(loginRes.Body).Decode(&loginOut)

	// Trigger in-player switch to siteB via virtual FavoriteItems ID.
	virtualID := shareSwitchSiteItemID(siteB.ID)
	swReq, _ := http.NewRequest(http.MethodPost, panel.URL+"/sw/emby/Users/"+loginOut.User.ID+"/FavoriteItems/"+virtualID, nil)
	swReq.Header.Set("X-Emby-Token", loginOut.AccessToken)
	swRes, err := http.DefaultClient.Do(swReq)
	if err != nil {
		t.Fatalf("virtual switch request: %v", err)
	}
	defer swRes.Body.Close()
	if swRes.StatusCode != http.StatusOK {
		t.Fatalf("virtual switch status=%d", swRes.StatusCode)
	}

	// share_favorites MUST remain completely empty!
	favs, err := db.listShareFavorites(userID, shareFavoritesFilter{}, true)
	if err != nil || favs.Total != 0 {
		t.Fatalf("virtual switch card polluted share_favorites: %+v err=%v", favs, err)
	}
}
