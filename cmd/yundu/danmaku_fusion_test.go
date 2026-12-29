package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDanmakuSlugAndLegacyRemoval(t *testing.T) {
	cases := []struct {
		username, prefix, want string
	}{
		{"ws", "/ws", "ws"},
		{"张三", "/zhangsan", "zhangsan"},
		{"alice_01", "", "alice_01"},
		{"中文名", "", "u"},
		{"bad name", "", "u"},
		{"888", "", "888"},
	}
	for _, tc := range cases {
		if got := shareUserDanmakuSlug(tc.username, tc.prefix); got != tc.want {
			t.Fatalf("shareUserDanmakuSlug(%q, %q) = %q, want %q", tc.username, tc.prefix, got, tc.want)
		}
	}

	app, site := setupDanmakuTestApp(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":1,"comments":[{"p":"1,1,25,16777215","m":"hi"}]}`))
	}))
	defer upstream.Close()

	body, _ := json.Marshal(map[string]any{"name": "S1", "upstream_url": upstream.URL, "enabled": true})
	rec := httptest.NewRecorder()
	app.handleDanmakuSources(rec, httptest.NewRequest(http.MethodPost, "/api/danmaku-sources", bytes.NewReader(body)))
	var src DanmakuSource
	_ = json.Unmarshal(rec.Body.Bytes(), &src)

	user := createDanmakuTestShareUser(t, app, site.ID, "中文用户", "", true, 0, []int64{src.ID})
	stored, _ := app.db.getShareUser(user.ID)
	meReq := httptest.NewRequest(http.MethodGet, "https://emby.example.com/api/me", nil)
	meReq.Host = "emby.example.com"
	view := app.buildShareSelfView(stored, meReq)
	if !strings.HasSuffix(view.DanmakuURL, "/dm/u/"+stored.danmakuToken) {
		t.Fatalf("expected CJK username fallback to /dm/u/, got %q", view.DanmakuURL)
	}

	// Legacy numeric route /dm/{source_id}/{token} MUST return 404.
	legacyRec := httptest.NewRecorder()
	app.handleDanmakuProxy(legacyRec, httptest.NewRequest(http.MethodGet, "/dm/1/"+stored.danmakuToken+"/api/v2/comment/100", nil))
	if legacyRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for legacy numeric route, got %d body=%s", legacyRec.Code, legacyRec.Body.String())
	}

	// Unified route works even after username rename.
	okRec := httptest.NewRecorder()
	app.handleDanmakuProxy(okRec, httptest.NewRequest(http.MethodGet, "/dm/renamed_ok/"+stored.danmakuToken+"/api/v2/comment/100", nil))
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for unified slug route, got %d body=%s", okRec.Code, okRec.Body.String())
	}
}

func TestDanmakuSecurityAllowlistBlocksSensitivePaths(t *testing.T) {
	app, site := setupDanmakuTestApp(t)
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	body, _ := json.Marshal(map[string]any{"name": "S1", "upstream_url": upstream.URL, "enabled": true})
	rec := httptest.NewRecorder()
	app.handleDanmakuSources(rec, httptest.NewRequest(http.MethodPost, "/api/danmaku-sources", bytes.NewReader(body)))
	var src DanmakuSource
	_ = json.Unmarshal(rec.Body.Bytes(), &src)

	user := createDanmakuTestShareUser(t, app, site.ID, "alice", "", true, 0, []int64{src.ID})
	stored, _ := app.db.getShareUser(user.ID)

	blocked := []struct {
		method string
		path   string
	}{
		{http.MethodGet, ""},
		{http.MethodGet, "/"},
		{http.MethodGet, "/api/logs"},
		{http.MethodPost, "/api/env/set"},
		{http.MethodPost, "/api/deploy"},
		{http.MethodPost, "/api/v2/favorite/add"},
		{http.MethodPost, "/api/v2/local-danmu/upload"},
		{http.MethodGet, "/api/v2/comment/../../api/logs"},
		{http.MethodGet, "/api/v2/comment/%2e%2e/logs"},
		{http.MethodPost, "/api/v2/search/anime"},
	}
	for _, tc := range blocked {
		r := httptest.NewRecorder()
		app.handleDanmakuProxy(r, httptest.NewRequest(tc.method, "/dm/alice/"+stored.danmakuToken+tc.path, nil))
		if r.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s %s, got %d body=%s", tc.method, tc.path, r.Code, r.Body.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked paths hit upstream %d times", hits.Load())
	}
}

func TestDanmakuFusionMatchFailoverSearchVirtualIDAndReorder(t *testing.T) {
	app, site := setupDanmakuTestApp(t)

	var s1MatchStatus atomic.Int32
	s1MatchStatus.Store(http.StatusTooManyRequests)
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/match":
			st := int(s1MatchStatus.Load())
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = w.Write([]byte(`{"errorCode":0,"success":true,"isMatched":true,"matches":[{"animeId":10,"episodeId":101,"animeTitle":"Source1 Show"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"error":"rate limited"}`))
			}
		case "/api/v2/search/anime":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errorCode":0,"success":true,"animes":[{"animeId":10,"animeTitle":"流浪地球2"}]}`))
		case "/api/v2/bangumi/10":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errorCode":0,"success":true,"bangumi":{"animeId":10,"animeTitle":"流浪地球2","episodes":[{"episodeId":101,"episodeTitle":"正片"}]}}`))
		case "/api/v2/comment/101":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"count":1,"comments":[{"p":"1,1,25,16777215","m":"from-s1"}]}`))
		}
	}))
	defer s1.Close()

	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/match":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errorCode":0,"success":true,"isMatched":true,"matches":[{"animeId":20,"episodeId":202,"animeTitle":"Source2 Show"}]}`))
		case "/api/v2/search/anime":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errorCode":0,"success":true,"animes":[{"animeId":20,"animeTitle":"三体"}]}`))
		case "/api/v2/bangumi/20":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errorCode":0,"success":true,"bangumi":{"animeId":20,"animeTitle":"三体","episodes":[{"episodeId":202,"episodeTitle":"EP1"}]}}`))
		case "/api/v2/comment/202":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"count":1,"comments":[{"p":"2,1,25,16777215","m":"from-s2"}]}`))
		}
	}))
	defer s2.Close()

	createSrc := func(name, u string) DanmakuSource {
		raw, _ := json.Marshal(map[string]any{"name": name, "upstream_url": u, "enabled": true})
		r := httptest.NewRecorder()
		app.handleDanmakuSources(r, httptest.NewRequest(http.MethodPost, "/api/danmaku-sources", bytes.NewReader(raw)))
		if r.Code != http.StatusCreated {
			t.Fatalf("create source %s status=%d body=%s", name, r.Code, r.Body.String())
		}
		var out DanmakuSource
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		return out
	}
	src1 := createSrc("源一", s1.URL)
	src2 := createSrc("源二", s2.URL)

	// User alice gets both sources; bob gets only src1 (for IDOR test).
	alice := createDanmakuTestShareUser(t, app, site.ID, "alice", "", true, 0, []int64{src1.ID, src2.ID})
	bob := createDanmakuTestShareUser(t, app, site.ID, "bob", "", true, 0, []int64{src1.ID})
	storedA, _ := app.db.getShareUser(alice.ID)
	storedB, _ := app.db.getShareUser(bob.ID)

	// 1. POST /api/v2/match fails over from src1 (429) to src2 and mints virtual int32 IDs.
	matchRec := httptest.NewRecorder()
	app.handleDanmakuProxy(matchRec, httptest.NewRequest(http.MethodPost, "/dm/alice/"+storedA.danmakuToken+"/api/v2/match", strings.NewReader(`{"fileName":"ThreeBody.E01.mkv"}`)))
	if matchRec.Code != http.StatusOK {
		t.Fatalf("match status=%d body=%s", matchRec.Code, matchRec.Body.String())
	}
	var matchResp struct {
		Matches []struct {
			AnimeID    int32  `json:"animeId"`
			EpisodeID  int32  `json:"episodeId"`
			AnimeTitle string `json:"animeTitle"`
		} `json:"matches"`
	}
	_ = json.Unmarshal(matchRec.Body.Bytes(), &matchResp)
	if len(matchResp.Matches) != 1 || matchResp.Matches[0].AnimeTitle != "Source2 Show" || matchResp.Matches[0].EpisodeID < danmakuVirtualIDStart {
		t.Fatalf("unexpected match response: %+v", matchResp)
	}
	s2VirtualEpID := matchResp.Matches[0].EpisodeID
	s2VirtualAnimeID := matchResp.Matches[0].AnimeID

	// 2. Virtual episode ID routes back to src2 for alice, but returns 404 (IDOR blocked) for bob.
	cRecA := httptest.NewRecorder()
	app.handleDanmakuProxy(cRecA, httptest.NewRequest(http.MethodGet, "/dm/alice/"+storedA.danmakuToken+"/api/v2/comment/"+jsonIDToString(s2VirtualEpID)+"?format=json", nil))
	if cRecA.Code != http.StatusOK || !strings.Contains(cRecA.Body.String(), "from-s2") {
		t.Fatalf("expected from-s2 for alice, got %d %s", cRecA.Code, cRecA.Body.String())
	}
	cRecB := httptest.NewRecorder()
	app.handleDanmakuProxy(cRecB, httptest.NewRequest(http.MethodGet, "/dm/bob/"+storedB.danmakuToken+"/api/v2/comment/"+jsonIDToString(s2VirtualEpID)+"?format=json", nil))
	if cRecB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 IDOR block for bob accessing src2 virtual id, got %d", cRecB.Code)
	}

	// 3. Bangumi lookup via virtual anime ID routes to src2 and rewrites nested episode IDs.
	bgRec := httptest.NewRecorder()
	app.handleDanmakuProxy(bgRec, httptest.NewRequest(http.MethodGet, "/dm/alice/"+storedA.danmakuToken+"/api/v2/bangumi/"+jsonIDToString(s2VirtualAnimeID), nil))
	if bgRec.Code != http.StatusOK || !strings.Contains(bgRec.Body.String(), `"三体"`) {
		t.Fatalf("unexpected bangumi response: %d %s", bgRec.Code, bgRec.Body.String())
	}

	// 4. Concurrent search aggregates both sources in priority order with source labels.
	searchRec := httptest.NewRecorder()
	app.handleDanmakuProxy(searchRec, httptest.NewRequest(http.MethodGet, "/dm/alice/"+storedA.danmakuToken+"/api/v2/search/anime?keyword=test", nil))
	if searchRec.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", searchRec.Code, searchRec.Body.String())
	}
	var searchResp struct {
		Animes []struct {
			AnimeID    int32  `json:"animeId"`
			AnimeTitle string `json:"animeTitle"`
		} `json:"animes"`
	}
	_ = json.Unmarshal(searchRec.Body.Bytes(), &searchResp)
	if len(searchResp.Animes) != 2 || searchResp.Animes[0].AnimeTitle != "流浪地球2 [源一]" || searchResp.Animes[1].AnimeTitle != "三体 [源二]" {
		t.Fatalf("unexpected aggregated search response: %+v", searchResp.Animes)
	}

	// 5. Reorder sources (src2 first) -> match immediately prefers src2 even when src1 returns 200.
	s1MatchStatus.Store(http.StatusOK)
	reorderBody, _ := json.Marshal(map[string]any{"source_ids": []int64{src2.ID, src1.ID}})
	roRec := httptest.NewRecorder()
	app.handleDanmakuSourceByID(roRec, httptest.NewRequest(http.MethodPut, "/api/danmaku-sources/reorder", bytes.NewReader(reorderBody)))
	if roRec.Code != http.StatusOK {
		t.Fatalf("reorder status=%d body=%s", roRec.Code, roRec.Body.String())
	}
	matchRec2 := httptest.NewRecorder()
	app.handleDanmakuProxy(matchRec2, httptest.NewRequest(http.MethodPost, "/dm/alice/"+storedA.danmakuToken+"/api/v2/match", strings.NewReader(`{"fileName":"OrderCheck.E01.mkv"}`)))
	if matchRec2.Code != http.StatusOK || !strings.Contains(matchRec2.Body.String(), "Source2 Show") {
		t.Fatalf("expected reordered src2 to win match, got %d %s", matchRec2.Code, matchRec2.Body.String())
	}
}

func TestDanmakuSharedCacheSingleFlightAndInvalidation(t *testing.T) {
	app, site := setupDanmakuTestApp(t)
	var hits atomic.Int32
	var returnStatus atomic.Int32
	returnStatus.Store(http.StatusOK)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		st := int(returnStatus.Load())
		w.WriteHeader(st)
		if st == http.StatusOK {
			_, _ = w.Write([]byte(`{"count":1,"comments":[{"p":"1,1,25,16777215","m":"cached"}]}`))
		} else {
			_, _ = w.Write([]byte(`{"error":"temp"}`))
		}
	}))
	defer upstream.Close()

	body, _ := json.Marshal(map[string]any{"name": "CacheSrc", "upstream_url": upstream.URL, "enabled": true})
	rec := httptest.NewRecorder()
	app.handleDanmakuSources(rec, httptest.NewRequest(http.MethodPost, "/api/danmaku-sources", bytes.NewReader(body)))
	var src DanmakuSource
	_ = json.Unmarshal(rec.Body.Bytes(), &src)

	user := createDanmakuTestShareUser(t, app, site.ID, "alice", "", true, 0, []int64{src.ID})
	stored, _ := app.db.getShareUser(user.ID)

	// 5 concurrent requests coalesce into 1 upstream hit.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRecorder()
			app.handleDanmakuProxy(r, httptest.NewRequest(http.MethodGet, "/dm/alice/"+stored.danmakuToken+"/api/v2/comment/777?format=json", nil))
			if r.Code != http.StatusOK {
				t.Errorf("expected 200, got %d", r.Code)
			}
		}()
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("expected SingleFlight to coalesce 5 calls into 1 upstream hit, got %d", hits.Load())
	}

	// Subsequent request hits cache (still 1 hit).
	r2 := httptest.NewRecorder()
	app.handleDanmakuProxy(r2, httptest.NewRequest(http.MethodGet, "/dm/alice/"+stored.danmakuToken+"/api/v2/comment/777?format=json", nil))
	if r2.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("expected cache hit with hits=1, got status=%d hits=%d", r2.Code, hits.Load())
	}

	// Updating source invalidates its cache entries.
	updBody, _ := json.Marshal(map[string]any{"name": "CacheSrc2", "upstream_url": upstream.URL, "enabled": true})
	updRec := httptest.NewRecorder()
	app.handleDanmakuSourceByID(updRec, httptest.NewRequest(http.MethodPut, "/api/danmaku-sources/"+jsonIDToString(src.ID), bytes.NewReader(updBody)))
	if updRec.Code != http.StatusOK {
		t.Fatalf("update source failed: %d %s", updRec.Code, updRec.Body.String())
	}
	r3 := httptest.NewRecorder()
	app.handleDanmakuProxy(r3, httptest.NewRequest(http.MethodGet, "/dm/alice/"+stored.danmakuToken+"/api/v2/comment/777?format=json", nil))
	if r3.Code != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("expected cache invalidated after update (hits=2), got status=%d hits=%d", r3.Code, hits.Load())
	}

	// 429 responses are NOT cached.
	returnStatus.Store(http.StatusTooManyRequests)
	for i := 0; i < 2; i++ {
		r := httptest.NewRecorder()
		app.handleDanmakuProxy(r, httptest.NewRequest(http.MethodGet, "/dm/alice/"+stored.danmakuToken+"/api/v2/comment/888?format=json", nil))
		if r.Code != http.StatusBadGateway {
			t.Fatalf("expected 502 on upstream 429, got %d", r.Code)
		}
	}
	if hits.Load() != 4 {
		t.Fatalf("expected 429 NOT cached (hits=4), got %d", hits.Load())
	}
}

func TestDanmakuAuditRegressions(t *testing.T) {
	app, site := setupDanmakuTestApp(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/comment/304test" {
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.Header().Set("ETag", `"v1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte(`{"count":1,"comments":[{"p":"1,1,25,16777215","m":"fresh"}]}`))
			return
		}
		if r.URL.Path == "/api/v2/match" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errorCode":0,"success":true,"isMatched":true,"matches":[{"animeId":1,"episodeId":2,"animeTitle":"TS"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errorCode":0,"success":true,"animes":[{"animeId":1,"animeTitle":"TS"}]}`))
	}))
	defer upstream.Close()

	body, _ := json.Marshal(map[string]any{"name": "AuditSrc", "upstream_url": upstream.URL, "enabled": true})
	rec := httptest.NewRecorder()
	app.handleDanmakuSources(rec, httptest.NewRequest(http.MethodPost, "/api/danmaku-sources", bytes.NewReader(body)))
	var src DanmakuSource
	_ = json.Unmarshal(rec.Body.Bytes(), &src)

	user := createDanmakuTestShareUser(t, app, site.ID, "alice", "", true, 0, []int64{src.ID})
	stored, _ := app.db.getShareUser(user.ID)

	// 1. Conditional If-None-Match (304) must NOT poison subsequent unconditional 200.
	condReq := httptest.NewRequest(http.MethodGet, "/dm/alice/"+stored.danmakuToken+"/api/v2/comment/304test", nil)
	condReq.Header.Set("If-None-Match", `"v1"`)
	condRec := httptest.NewRecorder()
	app.handleDanmakuProxy(condRec, condReq)
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 for conditional request, got %d", condRec.Code)
	}
	uncondRec := httptest.NewRecorder()
	app.handleDanmakuProxy(uncondRec, httptest.NewRequest(http.MethodGet, "/dm/alice/"+stored.danmakuToken+"/api/v2/comment/304test", nil))
	if uncondRec.Code != http.StatusOK || !strings.Contains(uncondRec.Body.String(), "fresh") {
		t.Fatalf("expected 200 fresh body after 304, got %d %s", uncondRec.Code, uncondRec.Body.String())
	}

	// 2. Trailing slashes on exact endpoints work cleanly.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v2/match/"},
		{http.MethodGet, "/api/v2/search/anime/?keyword=ts"},
		{http.MethodGet, "/api/v2/comment/?url=https://example.com/v"},
	} {
		var rBody *strings.Reader
		if tc.method == http.MethodPost {
			rBody = strings.NewReader(`{"fileName":"TS.mkv"}`)
		} else {
			rBody = strings.NewReader("")
		}
		trRec := httptest.NewRecorder()
		app.handleDanmakuProxy(trRec, httptest.NewRequest(tc.method, "/dm/alice/"+stored.danmakuToken+tc.path, rBody))
		if trRec.Code != http.StatusOK {
			t.Fatalf("expected 200 for trailing slash %s %s, got %d %s", tc.method, tc.path, trRec.Code, trRec.Body.String())
		}
	}

	// 3. Oversized POST body (> 2 MiB) returns 413 instead of silently truncating.
	big := bytes.Repeat([]byte("a"), int(danmakuMaxReqBodyBytes)+16)
	bigRec := httptest.NewRecorder()
	app.handleDanmakuProxy(bigRec, httptest.NewRequest(http.MethodPost, "/dm/alice/"+stored.danmakuToken+"/api/v2/match", bytes.NewReader(big)))
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized match body, got %d", bigRec.Code)
	}
}
