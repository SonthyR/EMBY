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

func TestV1130WatchHistoryAndPlayerIsolationE2E(t *testing.T) {
	app := newTestApp(t)
	db := app.db

	var upstreamProgressCalls atomic.Int32
	var upstreamPlayedCalls atomic.Int32

	allItems := map[string]map[string]any{
		"movie-a": {
			"Id":           "movie-a",
			"Type":         "Movie",
			"Name":         "Interstellar",
			"RunTimeTicks": int64(3600 * embyTicksPerSecond),
			"UserData": map[string]any{
				"PlaybackPositionTicks": int64(900 * embyTicksPerSecond),
				"Played":                false,
				"PlayCount":             0,
				"IsFavorite":            true,
				"Key":                   "movie-a",
			},
		},
		"movie-b": {
			"Id":           "movie-b",
			"Type":         "Movie",
			"Name":         "Inception",
			"RunTimeTicks": int64(3600 * embyTicksPerSecond),
			"UserData": map[string]any{
				"PlaybackPositionTicks": int64(0),
				"Played":                false,
				"PlayCount":             0,
				"IsFavorite":            false,
				"Key":                   "movie-b",
			},
		},
		"ep-1": {
			"Id":                "ep-1",
			"Type":              "Episode",
			"Name":              "Pilot",
			"SeriesId":          "series-1",
			"SeriesName":        "Severance",
			"ParentIndexNumber": 1,
			"IndexNumber":       1,
			"RunTimeTicks":      int64(2400 * embyTicksPerSecond),
			"UserData": map[string]any{
				"PlaybackPositionTicks": int64(0),
				"Played":                false,
				"PlayCount":             0,
				"IsFavorite":            false,
				"Key":                   "ep-1",
			},
		},
		"ep-2": {
			"Id":                "ep-2",
			"Type":              "Episode",
			"Name":              "Half Loop",
			"SeriesId":          "series-1",
			"SeriesName":        "Severance",
			"ParentIndexNumber": 1,
			"IndexNumber":       2,
			"RunTimeTicks":      int64(2400 * embyTicksPerSecond),
			"UserData": map[string]any{
				"PlaybackPositionTicks": int64(0),
				"Played":                false,
				"PlayCount":             0,
				"IsFavorite":            false,
				"Key":                   "ep-2",
			},
		},
		"ep-99": {
			"Id":           "ep-99",
			"Type":         "Movie",
			"Name":         "Shared Account Completed Movie",
			"RunTimeTicks": int64(3000 * embyTicksPerSecond),
			"UserData": map[string]any{
				"PlaybackPositionTicks": int64(0),
				"Played":                true,
				"PlayCount":             3,
				"PlayedPercentage":      float64(100),
				"LastPlayedDate":        "2026-12-20T10:00:00Z",
				"IsFavorite":            false,
				"Key":                   "ep-99",
			},
		},
	}

	cloneItem := func(id string) map[string]any {
		raw, _ := json.Marshal(allItems[id])
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}

	var loginSeq atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/Users/AuthenticateByName"):
			seq := loginSeq.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "up-tok-" + strconv.Itoa(int(seq)),
				"User":        map[string]any{"Id": "up-uid-shared"},
				"ServerId":    "srv-1",
			})
		case r.Method == http.MethodPost && (strings.HasSuffix(p, "/Sessions/Playing") || strings.HasSuffix(p, "/Sessions/Playing/Progress") || strings.HasSuffix(p, "/Sessions/Playing/Stopped")):
			upstreamProgressCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case (r.Method == http.MethodPost || r.Method == http.MethodDelete) && strings.Contains(p, "/PlayedItems/"):
			upstreamPlayedCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Played": r.Method == http.MethodPost})
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/Items/Resume"):
			// Shared upstream account has movie-a in Resume.
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            []any{cloneItem("movie-a")},
				"TotalRecordCount": 1,
				"StartIndex":       0,
			})
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/Shows/series-1/Episodes"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []any{cloneItem("ep-1"), cloneItem("ep-2")},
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
				items = []any{cloneItem("movie-a"), cloneItem("movie-b"), cloneItem("ep-1"), cloneItem("ep-99")}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            items,
				"TotalRecordCount": len(items),
				"StartIndex":       0,
			})
		case r.Method == http.MethodGet && strings.Contains(p, "/Items/"):
			parts := strings.Split(strings.Trim(p, "/"), "/")
			itemID := parts[len(parts)-1]
			if _, ok := allItems[itemID]; ok {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(cloneItem(itemID))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer origin.Close()

	site, err := db.CreateSiteRecord(Site{
		Name:        "SharedCinema",
		IngressMode: ingressModePath,
		PathPrefix:  "/cinema",
		TargetURL:   origin.URL,
		UAMode:      passthroughUAMode,
		Enabled:     true,
	}, SiteAccountInput{AccountName: "shared-emby", Username: "shared-emby", Password: "secret"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}

	boolPtr := func(v bool) *bool { return &v }
	aliceID, err := app.saveShareUser(0, ShareUserInput{
		Username:            "alice",
		Password:            "pass1234",
		Enabled:             boolPtr(true),
		IsolateWatchHistory: boolPtr(false),
		Sites:               []ShareUserSiteInput{{SiteID: site.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser alice: %v", err)
	}
	bobID, err := app.saveShareUser(0, ShareUserInput{
		Username:            "bob",
		Password:            "pass1234",
		Enabled:             boolPtr(true),
		IsolateWatchHistory: boolPtr(true),
		Sites:               []ShareUserSiteInput{{SiteID: site.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser bob: %v", err)
	}
	app.reloadShareUsers()

	proxyHandler, ok := app.pm.SiteHandler(site.ID)
	if !ok {
		t.Fatalf("missing site handler")
	}

	doLogin := func(username string) string {
		body, _ := json.Marshal(map[string]string{"Username": username, "Pw": "pass1234"})
		req := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="iPhone", DeviceId="dev-`+username+`", Version="1.0.0"`)
		rec := httptest.NewRecorder()
		proxyHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("login %s status=%d body=%s", username, rec.Code, rec.Body.String())
		}
		var out struct {
			AccessToken string `json:"AccessToken"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.AccessToken == "" {
			t.Fatalf("login %s decode: %v body=%s", username, err, rec.Body.String())
		}
		return out.AccessToken
	}

	aliceTok := doLogin("alice")
	bobTok := doLogin("bob")

	// 1. Bob (isolated=true) starts, progresses, and stops movie-b at 300s.
	// Upstream MUST NOT receive any playback progress mutations from Bob.
	for _, step := range []struct {
		path string
		pos  int64
	}{
		{"/emby/Sessions/Playing", 0},
		{"/emby/Sessions/Playing/Progress", 300 * embyTicksPerSecond},
		{"/emby/Sessions/Playing/Stopped", 300 * embyTicksPerSecond},
	} {
		payload, _ := json.Marshal(map[string]any{
			"ItemId":        "movie-b",
			"PlaySessionId": "ps-bob-1",
			"PositionTicks": step.pos,
		})
		req := httptest.NewRequest(http.MethodPost, step.path, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Token", bobTok)
		rec := httptest.NewRecorder()
		proxyHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("bob %s status=%d, want 204", step.path, rec.Code)
		}
	}
	if got := upstreamProgressCalls.Load(); got != 0 {
		t.Fatalf("isolated bob mutated upstream progress %d times, want 0", got)
	}

	// 2. Bob marks ep-1 as played -> upstream MUST NOT receive PlayedItems mutation.
	reqPlayed := httptest.NewRequest(http.MethodPost, "/emby/Users/up-uid-shared/PlayedItems/ep-1", nil)
	reqPlayed.Header.Set("X-Emby-Token", bobTok)
	recPlayed := httptest.NewRecorder()
	proxyHandler.ServeHTTP(recPlayed, reqPlayed)
	if recPlayed.Code != http.StatusOK {
		t.Fatalf("bob PlayedItems status=%d body=%s", recPlayed.Code, recPlayed.Body.String())
	}
	if got := upstreamPlayedCalls.Load(); got != 0 {
		t.Fatalf("isolated bob mutated upstream PlayedItems %d times, want 0", got)
	}

	// Wait briefly for async metadata + next-episode lookup to settle.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		idx, _ := db.loadUserWatchIndexForSite(bobID, site.ID)
		if idx != nil && idx.bySiteItemID["movie-b"].Title == "Inception" && idx.bySiteItemID["ep-1"].NextItemID == "ep-2" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 3. Alice (isolated=false) plays movie-a -> upstream DOES receive progress AND Alice's watch history is recorded.
	aliceStopBody, _ := json.Marshal(map[string]any{
		"ItemId":        "movie-a",
		"PlaySessionId": "ps-alice-1",
		"PositionTicks": int64(600 * embyTicksPerSecond),
	})
	reqAlice := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Stopped", bytes.NewReader(aliceStopBody))
	reqAlice.Header.Set("Content-Type", "application/json")
	reqAlice.Header.Set("X-Emby-Token", aliceTok)
	recAlice := httptest.NewRecorder()
	proxyHandler.ServeHTTP(recAlice, reqAlice)
	if recAlice.Code != http.StatusNoContent {
		t.Fatalf("alice Stopped status=%d", recAlice.Code)
	}
	if got := upstreamProgressCalls.Load(); got != 1 {
		t.Fatalf("non-isolated alice upstream progress calls=%d, want 1", got)
	}

	// 4. Bob reads /Items/Resume -> MUST see ONLY movie-b (300s), NEVER shared movie-a!
	reqResume := httptest.NewRequest(http.MethodGet, "/emby/Users/up-uid-shared/Items/Resume?Limit=12", nil)
	reqResume.Header.Set("X-Emby-Token", bobTok)
	recResume := httptest.NewRecorder()
	proxyHandler.ServeHTTP(recResume, reqResume)
	if recResume.Code != http.StatusOK {
		t.Fatalf("bob Resume status=%d body=%s", recResume.Code, recResume.Body.String())
	}
	var resumePayload struct {
		Items []struct {
			ID       string `json:"Id"`
			UserData struct {
				PlaybackPositionTicks int64 `json:"PlaybackPositionTicks"`
				Played                bool  `json:"Played"`
			} `json:"UserData"`
		} `json:"Items"`
		TotalRecordCount int `json:"TotalRecordCount"`
	}
	if err := json.Unmarshal(recResume.Body.Bytes(), &resumePayload); err != nil {
		t.Fatalf("decode bob resume: %v", err)
	}
	if len(resumePayload.Items) != 1 || resumePayload.Items[0].ID != "movie-b" {
		t.Fatalf("bob resume items=%+v, want only movie-b", resumePayload.Items)
	}
	if resumePayload.Items[0].UserData.PlaybackPositionTicks != 300*embyTicksPerSecond {
		t.Fatalf("bob resume ticks=%d, want %d", resumePayload.Items[0].UserData.PlaybackPositionTicks, 300*embyTicksPerSecond)
	}

	// 5. Bob reads /Shows/NextUp -> MUST see ep-2 (next episode after bob finished ep-1)!
	reqNextUp := httptest.NewRequest(http.MethodGet, "/emby/Shows/NextUp?Limit=10", nil)
	reqNextUp.Header.Set("X-Emby-Token", bobTok)
	recNextUp := httptest.NewRecorder()
	proxyHandler.ServeHTTP(recNextUp, reqNextUp)
	if recNextUp.Code != http.StatusOK {
		t.Fatalf("bob NextUp status=%d body=%s", recNextUp.Code, recNextUp.Body.String())
	}
	var nextUpPayload struct {
		Items []struct {
			ID string `json:"Id"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(recNextUp.Body.Bytes(), &nextUpPayload); err != nil {
		t.Fatalf("decode bob nextup: %v", err)
	}
	if len(nextUpPayload.Items) != 1 || nextUpPayload.Items[0].ID != "ep-2" {
		t.Fatalf("bob NextUp items=%+v, want [ep-2]", nextUpPayload.Items)
	}

	// 6. Bob reads /Users/{uid}/Items -> shared upstream progress on movie-a & ep-99 MUST be zeroed,
	// while Bob's own movie-b (300s) and ep-1 (Played=true) MUST be injected!
	reqItems := httptest.NewRequest(http.MethodGet, "/emby/Users/up-uid-shared/Items", nil)
	reqItems.Header.Set("X-Emby-Token", bobTok)
	recItems := httptest.NewRecorder()
	proxyHandler.ServeHTTP(recItems, reqItems)
	if recItems.Code != http.StatusOK {
		t.Fatalf("bob Items status=%d", recItems.Code)
	}
	var itemsPayload struct {
		Items []struct {
			ID       string `json:"Id"`
			UserData struct {
				PlaybackPositionTicks int64 `json:"PlaybackPositionTicks"`
				Played                bool  `json:"Played"`
				IsFavorite            bool  `json:"IsFavorite"`
			} `json:"UserData"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(recItems.Body.Bytes(), &itemsPayload); err != nil {
		t.Fatalf("decode bob items: %v", err)
	}
	byID := map[string]struct {
		pos    int64
		played bool
		fav    bool
	}{}
	for _, it := range itemsPayload.Items {
		byID[it.ID] = struct {
			pos    int64
			played bool
			fav    bool
		}{it.UserData.PlaybackPositionTicks, it.UserData.Played, it.UserData.IsFavorite}
	}
	if byID["movie-a"].pos != 0 || byID["movie-a"].played || !byID["movie-a"].fav {
		t.Fatalf("movie-a for bob = %+v, want pos=0 played=false fav=true(preserved)", byID["movie-a"])
	}
	if byID["ep-99"].played {
		t.Fatalf("ep-99 for bob should NOT inherit upstream Played=true")
	}
	if byID["movie-b"].pos != 300*embyTicksPerSecond || byID["movie-b"].played {
		t.Fatalf("movie-b for bob = %+v, want pos=300s played=false", byID["movie-b"])
	}
	if !byID["ep-1"].played {
		t.Fatalf("ep-1 for bob should be Played=true")
	}

	// 7. Self-service /api/me/history isolation: Bob sees ONLY Bob's records and cannot delete Alice's.
	aliceHist, err := db.listShareWatchHistory(aliceID, shareWatchHistoryFilter{}, false)
	if err != nil || len(aliceHist.Items) != 1 || aliceHist.Items[0].ItemID != "movie-a" {
		t.Fatalf("alice history = %+v err=%v", aliceHist, err)
	}
	bobHist, err := db.listShareWatchHistory(bobID, shareWatchHistoryFilter{}, true)
	if err != nil || bobHist.Total != 2 || !bobHist.IsolateWatchHistory {
		t.Fatalf("bob history = %+v err=%v", bobHist, err)
	}

	// Bob tries to delete Alice's history row via /api/me/history/{aliceRecordID} -> MUST 404.
	var bobHash string
	if err := db.db.QueryRow(`SELECT password_hash FROM share_users WHERE id=?`, bobID).Scan(&bobHash); err != nil {
		t.Fatalf("read bob hash: %v", err)
	}
	bobCookie := &http.Cookie{Name: shareSessionCookie, Value: signShareSession(bobID, bobHash, time.Now())}

	delCrossReq := httptest.NewRequest(http.MethodDelete, "/api/me/history/"+strconv.FormatInt(aliceHist.Items[0].ID, 10), nil)
	delCrossReq.Host = "panel.local"
	delCrossReq.Header.Set("Origin", "http://panel.local")
	delCrossReq.AddCookie(bobCookie)
	delCrossRec := httptest.NewRecorder()
	app.handleShareSelf(delCrossRec, delCrossReq)
	if delCrossRec.Code != http.StatusNotFound {
		t.Fatalf("cross-user delete status=%d, want 404", delCrossRec.Code)
	}

	// Bob marks his own movie-b as played via /api/me/history/{id}/played -> Resume becomes empty!
	var bobMovieBRecordID int64
	for _, it := range bobHist.Items {
		if it.ItemID == "movie-b" {
			bobMovieBRecordID = it.ID
		}
	}
	toggleReq := httptest.NewRequest(http.MethodPost, "/api/me/history/"+strconv.FormatInt(bobMovieBRecordID, 10)+"/played", strings.NewReader(`{"played":true}`))
	toggleReq.Host = "panel.local"
	toggleReq.Header.Set("Origin", "http://panel.local")
	toggleReq.Header.Set("Content-Type", "application/json")
	toggleReq.AddCookie(bobCookie)
	toggleRec := httptest.NewRecorder()
	app.handleShareSelf(toggleRec, toggleReq)
	if toggleRec.Code != http.StatusOK {
		t.Fatalf("bob toggle played status=%d body=%s", toggleRec.Code, toggleRec.Body.String())
	}

	recResumeAfter := httptest.NewRecorder()
	proxyHandler.ServeHTTP(recResumeAfter, httptest.NewRequest(http.MethodGet, "/emby/Users/up-uid-shared/Items/Resume", nil).WithContext(reqResume.Context()))
	reqResume2 := httptest.NewRequest(http.MethodGet, "/emby/Users/up-uid-shared/Items/Resume", nil)
	reqResume2.Header.Set("X-Emby-Token", bobTok)
	recResume2 := httptest.NewRecorder()
	proxyHandler.ServeHTTP(recResume2, reqResume2)
	var resumeAfter struct {
		Items []any `json:"Items"`
	}
	_ = json.Unmarshal(recResume2.Body.Bytes(), &resumeAfter)
	if len(resumeAfter.Items) != 0 {
		t.Fatalf("bob resume after marking played should be empty, got %+v", resumeAfter.Items)
	}
}

func TestV1130WatchHistoryThrottleAndAutoPlayed(t *testing.T) {
	tracker := newWatchHistoryTracker()
	key := watchThrottleKey{userID: 7, siteID: 2, itemID: "mv-1"}
	t0 := time.Date(2026, 12, 27, 16, 0, 0, 0, time.UTC)

	// Start flushes immediately.
	u, flush := tracker.record(key, "SiteA", 0, true, true, false, nil, t0)
	if !flush || u.PositionTicks != 0 {
		t.Fatalf("start should flush immediately: flush=%v u=%+v", flush, u)
	}
	// +10s steady heartbeat is throttled (no SQLite write yet), accumulates 10s.
	_, flush = tracker.record(key, "SiteA", 10*embyTicksPerSecond, true, false, false, nil, t0.Add(10*time.Second))
	if flush {
		t.Fatalf("10s steady progress should be throttled")
	}
	// +20s steady heartbeat flushes with accumulated 20s watched time.
	u, flush = tracker.record(key, "SiteA", 20*embyTicksPerSecond, true, false, false, nil, t0.Add(20*time.Second))
	if !flush || u.WatchedDelta != 20 || u.PositionTicks != 20*embyTicksPerSecond {
		t.Fatalf("20s progress flush mismatch: flush=%v u=%+v", flush, u)
	}
	// Seek forward by 60s flushes immediately.
	u, flush = tracker.record(key, "SiteA", 80*embyTicksPerSecond, true, false, false, nil, t0.Add(25*time.Second))
	if !flush || u.PositionTicks != 80*embyTicksPerSecond {
		t.Fatalf("seek should flush immediately: flush=%v u=%+v", flush, u)
	}

	// Auto-played >= 90% runtime threshold check.
	if watchPositionMeetsAutoPlayed(89*embyTicksPerSecond, 100*embyTicksPerSecond) {
		t.Fatalf("89%% should not auto-mark played")
	}
	if !watchPositionMeetsAutoPlayed(90*embyTicksPerSecond, 100*embyTicksPerSecond) {
		t.Fatalf("90%% should auto-mark played")
	}
}
