package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestV1123KeepAliveClientIdentityResolutionAnd403Diagnostics(t *testing.T) {
	app := newTestApp(t)
	db := app.db

	// Strict mock Emby server mimicking ChilledMelon: blocks "Emby Web" with HTTP 403 "client not allowed".
	var lastLoginUA, lastLoginAuth, lastStreamUA atomic.Value
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.Header.Get("User-Agent")
		auth := r.Header.Get("X-Emby-Authorization")
		if strings.Contains(strings.ToLower(auth), `client="emby web"`) || strings.Contains(strings.ToLower(ua), "chrome/131") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("client not allowed"))
			return
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			lastLoginUA.Store(ua)
			lastLoginAuth.Store(auth)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-v1123",
				"User":        map[string]any{"Id": "u-1500"},
			})
		case strings.HasSuffix(r.URL.Path, "/Views"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[]}`))
		case strings.HasSuffix(r.URL.Path, "/Items/Latest") || strings.HasSuffix(r.URL.Path, "/Users/u-1500"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(r.URL.Path, "/Items"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[{"Id":"item-1","Name":"Demo","RunTimeTicks":6000000000,"MediaSources":[{"Id":"ms-1","Bitrate":500000,"Container":"mp4"}]}]}`))
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"PlaySessionId":"ps-1","MediaSources":[{"Id":"ms-1","Bitrate":500000,"Container":"mp4"}]}`))
		case strings.Contains(r.URL.Path, "/Videos/item-1/stream"):
			lastStreamUA.Store(ua)
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(make([]byte, 16*1024))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer origin.Close()

	site, err := db.CreateSiteRecord(Site{
		Name:        "StrictMelon",
		IngressMode: ingressModePath,
		PathPrefix:  "/melon",
		TargetURL:   origin.URL,
		UAMode:      passthroughUAMode,
		Enabled:     true,
	}, SiteAccountInput{AccountName: "sonthy", Username: "sonthy", Password: "secret"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}

	// 1. Default auto without prior sessions falls back to Infuse (never Emby Web).
	cfg := db.getSiteKeepAliveConfig(site.ID)
	idDefault := resolveKeepAliveClientIdentity(db, *site, cfg)
	if idDefault.Client != "Infuse" || !strings.Contains(idDefault.UserAgent, "Infuse") {
		t.Fatalf("expected auto default Infuse, got %+v", idDefault)
	}

	// 2. When a real Hills Windows session + request_log exist alongside an older/newer Emby Web session,
	// auto skips Emby Web and reuses Hills Windows with its exact UA/version.
	if _, err := db.db.Exec(
		`INSERT INTO share_users(id, username, password_hash) VALUES(1, 'alice', 'hash')`,
	); err != nil {
		t.Fatalf("seed share_users: %v", err)
	}
	if _, err := db.db.Exec(
		`INSERT INTO share_user_sessions(token_hash, share_user_id, site_id, token_ciphertext, device_name, client, client_ip, last_seen_at)
		 VALUES('h-web', 1, ?, 'c', 'Chrome', 'Emby Web', '1.1.1.1', '2026-12-24 12:10:00'),
		       ('h-hills', 1, ?, 'c', 'DESKTOP-TEST', 'Hills Windows', '1.1.1.1', '2026-12-24 12:09:00')`,
		site.ID, site.ID,
	); err != nil {
		t.Fatalf("seed share_user_sessions: %v", err)
	}
	if _, err := db.db.Exec(
		`INSERT INTO request_logs(site_id, site_name, resource_category, status_code, client_ip, user_agent, method, path, recorded_at_ms, timeline_at_ms)
		 VALUES(?, ?, 'metadata', 200, '1.1.1.1', 'Hills Windows/1.7.3 (windows)', 'GET', '/emby/Views', ?, ?)`,
		site.ID, site.Name, time.Now().UnixMilli(), time.Now().UnixMilli(),
	); err != nil {
		t.Fatalf("seed request_logs: %v", err)
	}

	idAuto := resolveKeepAliveClientIdentity(db, *site, cfg)
	if idAuto.Client != "Hills Windows" || idAuto.Device != "DESKTOP-TEST" || idAuto.Version != "1.7.3" || !strings.Contains(idAuto.UserAgent, "Hills Windows/1.7.3") {
		t.Fatalf("expected auto to reuse Hills Windows, got %+v", idAuto)
	}

	mgr := newSiteKeepAliveManager(db, nil)
	mgr.playDurationOverride = 80 * time.Millisecond
	mgr.progressInterval = 40 * time.Millisecond

	// 3. Explicit web profile triggers HTTP 403 and surfaces the real origin reason "client not allowed".
	webProfile := keepAliveClientProfileWeb
	if _, err := mgr.saveSiteConfig(site.ID, SiteKeepAliveInput{ClientProfile: &webProfile}); err != nil {
		t.Fatalf("save web profile: %v", err)
	}
	if err := mgr.triggerSite(site.ID, true); err != nil {
		t.Fatalf("trigger web keepalive: %v", err)
	}
	if !mgr.waitSite(site.ID, 5*time.Second) {
		t.Fatalf("web keepalive did not finish in time")
	}
	stWeb, err := mgr.getSiteStatus(site.ID)
	if err != nil {
		t.Fatalf("getSiteStatus: %v", err)
	}
	if stWeb.LastStatus != "failed" || !strings.Contains(stWeb.LastMessage, "HTTP 403") || !strings.Contains(stWeb.LastMessage, "client not allowed") {
		t.Fatalf("expected 403 with 'client not allowed', got status=%q msg=%q", stWeb.LastStatus, stWeb.LastMessage)
	}

	// 4. Switching back to auto (reusing Hills Windows) succeeds end-to-end including real stream UA!
	autoProfile := keepAliveClientProfileAuto
	if _, err := mgr.saveSiteConfig(site.ID, SiteKeepAliveInput{ClientProfile: &autoProfile}); err != nil {
		t.Fatalf("save auto profile: %v", err)
	}
	if err := mgr.triggerSite(site.ID, true); err != nil {
		t.Fatalf("trigger auto keepalive: %v", err)
	}
	if !mgr.waitSite(site.ID, 5*time.Second) {
		t.Fatalf("auto keepalive did not finish in time")
	}
	stAuto, err := mgr.getSiteStatus(site.ID)
	if err != nil {
		t.Fatalf("getSiteStatus: %v", err)
	}
	if stAuto.LastStatus != "ok" {
		t.Fatalf("expected auto keepalive ok, got status=%q msg=%q", stAuto.LastStatus, stAuto.LastMessage)
	}
	if gotUA, _ := lastLoginUA.Load().(string); !strings.Contains(gotUA, "Hills Windows/1.7.3") {
		t.Fatalf("unexpected login UA: %q", gotUA)
	}
	if gotStreamUA, _ := lastStreamUA.Load().(string); !strings.Contains(gotStreamUA, "Hills Windows/1.7.3") {
		t.Fatalf("unexpected stream UA: %q", gotStreamUA)
	}

	// 5. Edge-local keepalive also honors explicit client identity and surfaces 403 reason.
	agent := &edgeAgent{
		cfg:            edgeAgentConfig{NodeID: 9, Token: "edge-tok"},
		egressClient:   &http.Client{Transport: http.DefaultTransport},
		upstreamClient: &http.Client{Transport: http.DefaultTransport},
		localKAPlayDur: 50 * time.Millisecond,
		localKAProgInt: 25 * time.Millisecond,
	}
	run := &edgeLocalKeepAliveRun{siteID: site.ID, done: make(chan struct{})}
	targetURL, _ := normalizeTargetURL(origin.URL)
	edgeRep := agent.executeLocalKeepAlive(context.Background(), run, edgeCtrlKeepAlive{
		SiteID:        site.ID,
		SiteName:      site.Name,
		TargetURL:     origin.URL,
		Mode:          keepAliveModeLogin,
		ClientProfile: keepAliveClientProfileHills,
		Accounts: []edgeCtrlKeepAliveAccount{
			{AccountID: 1, AccountName: "sonthy", Username: "sonthy", Password: "secret", DeviceID: "dev-edge-1"},
		},
	}, targetURL)
	if edgeRep.Status != "ok" {
		t.Fatalf("expected edge keepalive with hills profile ok, got %+v", edgeRep)
	}
}

func TestV1123HomeMetadataShortCachePolicyIsolationAndProxyHit(t *testing.T) {
	// 1. Path allowlist & denylist checks
	for _, tc := range []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodGet, "/emby/Users/u1/Views", true},
		{http.MethodGet, "/Users/u1/Items/Latest?ParentId=1&Limit=16", true},
		{http.MethodGet, "/emby/Items/Counts", true},
		{http.MethodGet, "/emby/Genres?Recursive=true", true},
		{http.MethodGet, "/emby/Years", true},
		{http.MethodGet, "/emby/Studios", true},
		{http.MethodGet, "/emby/Tags", true},
		{http.MethodGet, "/emby/OfficialRatings", true},
		// Dynamic personal state / mutations / search must NEVER be cached:
		{http.MethodGet, "/emby/Users/u1/Items/Resume", false},
		{http.MethodGet, "/emby/Shows/NextUp?UserId=u1", false},
		{http.MethodGet, "/emby/Users/u1/Items?ParentId=1", false},
		{http.MethodGet, "/emby/Users/u1/Items/Latest?SearchTerm=dune", false},
		{http.MethodPost, "/emby/Items/123/PlaybackInfo", false},
		{http.MethodPost, "/emby/Users/u1/FavoriteItems/123", false},
	} {
		req := httptest.NewRequest(tc.method, "http://example.local"+tc.path, nil)
		if got := isHomeMetadataCacheableRequest(req); got != tc.want {
			t.Fatalf("isHomeMetadataCacheableRequest(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}

	// 2. LRU byte cap eviction & per-site invalidation
	cache := newHomeMetadataCache(100, 10)
	now := time.Now()
	cache.put(homeMetadataCacheEntry{key: "k1", siteID: 1, body: make([]byte, 60), expiresAt: now.Add(time.Minute)})
	cache.put(homeMetadataCacheEntry{key: "k2", siteID: 2, body: make([]byte, 60), expiresAt: now.Add(time.Minute)})
	if _, hit := cache.get("k1", now); hit {
		t.Fatalf("expected k1 evicted when global byte cap (100B) exceeded")
	}
	if _, hit := cache.get("k2", now); !hit {
		t.Fatalf("expected k2 retained")
	}
	cache.invalidateSite(2)
	if _, hit := cache.get("k2", now); hit {
		t.Fatalf("expected k2 invalidated on site 2 invalidation")
	}

	// 3. End-to-end proxy test: cacheable Latest hits memory cache, Resume always hits upstream,
	// and different user tokens stay strictly isolated.
	var latestHits, resumeHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Emby-Token")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if strings.Contains(r.URL.Path, "/Items/Latest") {
			n := latestHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "hit": n})
			return
		}
		if strings.Contains(r.URL.Path, "/Items/Resume") {
			n := resumeHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"resume_hit": n})
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer origin.Close()

	app := newTestApp(t)
	db := app.db

	site, err := db.CreateSiteRecord(Site{
		Name:                 "Slow302",
		IngressMode:          ingressModePath,
		PathPrefix:           "/slow302",
		TargetURL:            origin.URL,
		UAMode:               passthroughUAMode,
		MainVideoStreamMode:  mainVideoStreamModeDirect,
		HomeMetadataCacheSec: 180,
		Enabled:              true,
	})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	if site.HomeMetadataCacheSec != 180 {
		t.Fatalf("persisted HomeMetadataCacheSec = %d, want 180", site.HomeMetadataCacheSec)
	}

	pm := app.pm
	if err := pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	defer pm.StopSite(site.ID)

	inst := pm.proxies[site.ID]
	doReq := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://panel.local"+path, nil)
		req.Header.Set("X-Emby-Token", token)
		rr := httptest.NewRecorder()
		inst.handler.ServeHTTP(rr, req)
		return rr
	}

	// First request for user A -> MISS
	r1 := doReq("/emby/Users/u1/Items/Latest?ParentId=10", "tok-user-a")
	if r1.Code != http.StatusOK || r1.Header().Get("X-Yundu-Meta-Cache") != "MISS" {
		t.Fatalf("r1 status=%d cache=%q body=%s", r1.Code, r1.Header().Get("X-Yundu-Meta-Cache"), r1.Body.String())
	}
	// Second request for user A -> HIT (upstream count stays 1)
	r2 := doReq("/emby/Users/u1/Items/Latest?ParentId=10", "tok-user-a")
	if r2.Code != http.StatusOK || r2.Header().Get("X-Yundu-Meta-Cache") != "HIT" {
		t.Fatalf("r2 status=%d cache=%q body=%s", r2.Code, r2.Header().Get("X-Yundu-Meta-Cache"), r2.Body.String())
	}
	if latestHits.Load() != 1 {
		t.Fatalf("expected upstream latestHits=1 after cache hit, got %d", latestHits.Load())
	}
	// Different user token B -> MUST NOT get user A's cached body!
	rB := doReq("/emby/Users/u1/Items/Latest?ParentId=10", "tok-user-b")
	if rB.Header().Get("X-Yundu-Meta-Cache") != "MISS" || !strings.Contains(rB.Body.String(), "tok-user-b") {
		t.Fatalf("user B cache isolation failed: cache=%q body=%s", rB.Header().Get("X-Yundu-Meta-Cache"), rB.Body.String())
	}
	if latestHits.Load() != 2 {
		t.Fatalf("expected upstream latestHits=2 after user B miss, got %d", latestHits.Load())
	}
	// Resume must NEVER be cached
	res1 := doReq("/emby/Users/u1/Items/Resume", "tok-user-a")
	res2 := doReq("/emby/Users/u1/Items/Resume", "tok-user-a")
	if res1.Header().Get("X-Yundu-Meta-Cache") != "" || res2.Header().Get("X-Yundu-Meta-Cache") != "" || resumeHits.Load() != 2 {
		t.Fatalf("Resume should never be cached: hits=%d h1=%q h2=%q", resumeHits.Load(), res1.Header().Get("X-Yundu-Meta-Cache"), res2.Header().Get("X-Yundu-Meta-Cache"))
	}
}
