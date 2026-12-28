package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestV1135DeletedSiteTrafficBatchDoesNotPoisonHeartbeat(t *testing.T) {
	app := newTestApp(t)
	if app.pm.edges == nil {
		app.pm.edges = newEdgeNodeRuntime(app.db, app.pm, app.ip2region)
	}
	res, err := app.db.db.Exec(
		`INSERT INTO edge_nodes(name, public_port, public_ip, tls_mode, token_hash, token_ciphertext, enabled, agent_version, last_seen_at)
		 VALUES('NodeFK', 19090, '198.51.100.9', 'http', ?, '', 1, ?, ?)`,
		edgeNodeTokenHash("tok-fk"), appVersion, time.Now().UTC().Format(time.RFC3339),
	)
	if err != nil {
		t.Fatalf("insert edge node: %v", err)
	}
	nodeID, _ := res.LastInsertId()
	if err := app.pm.edges.reload(); err != nil {
		t.Fatalf("reload edges: %v", err)
	}

	// Report traffic for non-existent / deleted site_id=99999 alongside a valid batch ID.
	hbPayload, _ := json.Marshal(agentHeartbeatRequest{
		Version:        appVersion,
		TrafficBatchID: "batch-deleted-site-1",
		TrafficReports: []agentTrafficReport{{
			SiteID:   99999,
			BytesIn:  1024,
			BytesOut: 4096,
			Requests: 2,
			Playing:  true,
		}},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/agent/heartbeat", bytes.NewReader(hbPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Yundu-Node-ID", strconv.FormatInt(nodeID, 10))
	req.Header.Set("X-Yundu-Node-Token", "tok-fk")
	rec := httptest.NewRecorder()
	app.handleAgentHeartbeat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("deleted-site traffic batch poisoned heartbeat: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp agentHeartbeatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode heartbeat resp: %v", err)
	}
	if resp.AckTrafficBatchID != "batch-deleted-site-1" {
		t.Fatalf("expected ack batch id, got %q", resp.AckTrafficBatchID)
	}
}

func TestV1135DisabledEdgeNodeHeartbeatOmitsSecretsAndIgnoresMutations(t *testing.T) {
	app := newTestApp(t)
	if app.pm.edges == nil {
		app.pm.edges = newEdgeNodeRuntime(app.db, app.pm, app.ip2region)
	}
	res, err := app.db.db.Exec(
		`INSERT INTO edge_nodes(name, public_port, public_host, tls_mode, token_hash, enabled, agent_version)
		 VALUES('DisabledNode', 19090, 'n1.example.com', 'auto', ?, 0, ?)`,
		edgeNodeTokenHash("tok-disabled"), appVersion,
	)
	if err != nil {
		t.Fatalf("insert node: %v", err)
	}
	nodeID, _ := res.LastInsertId()
	if err := app.pm.edges.reload(); err != nil {
		t.Fatalf("reload edges: %v", err)
	}

	hbPayload, _ := json.Marshal(agentHeartbeatRequest{
		Version:        appVersion,
		TrafficBatchID: "batch-should-ignore",
		TrafficReports: []agentTrafficReport{{SiteID: 1, BytesOut: 999999, Requests: 10}},
		QualityEvents:  []agentQualityEvent{{ShareUserID: 1, ISPGroup: "ct", Status: "stalled"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/agent/heartbeat", bytes.NewReader(hbPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Yundu-Node-ID", strconv.FormatInt(nodeID, 10))
	req.Header.Set("X-Yundu-Node-Token", "tok-disabled")
	rec := httptest.NewRecorder()
	app.handleAgentHeartbeat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled node heartbeat status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp agentHeartbeatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode resp: %v", err)
	}
	if resp.NodeEnabled || resp.TLSKeyPEM != "" || resp.TLSCertPEM != "" || len(resp.ProbeTargets) != 0 || resp.ISPProbeConfig != nil {
		t.Fatalf("disabled node received restricted fields: %+v", resp)
	}
	if resp.AckTrafficBatchID != "" {
		t.Fatalf("disabled node traffic batch must not be committed/acked, got %q", resp.AckTrafficBatchID)
	}
}

func TestV1135EdgeFetchUpstreamStripsCustomHeadersOnCrossOriginRedirect(t *testing.T) {
	var leakedHeader atomic.Value
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedHeader.Store(r.Header.Get("X-Origin-Secret"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer cdn.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cdn.URL+"/video.mp4", http.StatusFound)
	}))
	defer origin.Close()

	agent := newEdgeAgent(edgeAgentConfig{NodeID: 1, Token: "tok"})
	initialURL, _ := url.Parse(origin.URL + "/emby/Videos/1/stream.mp4")
	ticket := edgePlaybackTicket{
		NodeID:      1,
		SiteID:      1,
		FollowRedir: true,
		Headers: map[string]string{
			"X-Origin-Secret": "top-secret-header",
			"User-Agent":      "TestPlayer/1.0",
		},
	}
	inReq := httptest.NewRequest(http.MethodGet, "http://edge.local/stream", nil)
	resp, err := agent.fetchUpstream(context.Background(), inReq, initialURL, ticket)
	if err != nil {
		t.Fatalf("fetchUpstream error: %v", err)
	}
	defer resp.Body.Close()
	if got, _ := leakedHeader.Load().(string); got != "" {
		t.Fatalf("custom upstream header leaked across redirect origin: %q", got)
	}

	// Verify metadata IP redirect is unconditionally blocked even from loopback origin.
	metaOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer metaOrigin.Close()
	metaURL, _ := url.Parse(metaOrigin.URL + "/stream")
	if resp2, err2 := agent.fetchUpstream(context.Background(), inReq, metaURL, ticket); err2 == nil {
		resp2.Body.Close()
		t.Fatalf("expected SSRF redirect to 169.254.169.254 to be blocked")
	}
}

func TestV1135AdaptiveRoutingBeijingTimeRangeFilterAndInputClamping(t *testing.T) {
	// 12:00 UTC is 20:00 Beijing time (UTC+8) -> MUST classify as peak for 19:30-00:30!
	utcNoon := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	_, _, sMin, eMin := parseAdaptivePeakWindow("19:30-00:30")
	if got := classifyAdaptiveTimeBucket(utcNoon, sMin, eMin); got != adaptiveBucketPeak {
		t.Fatalf("12:00 UTC (20:00 CST) classified as %q, want peak", got)
	}

	// Bounded small probe (bytes=0-65535) must NOT trigger rapid zero-byte blackhole tracking.
	probeReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/1/stream.mkv", nil)
	probeReq.Header.Set("Range", "bytes=0-65535")
	if _, isStart := adaptiveDispatchMediaKey(probeReq); isStart {
		t.Fatalf("bounded 64KiB probe should not be classified as playback start")
	}
	fullReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/1/stream.mkv", nil)
	fullReq.Header.Set("Range", "bytes=0-")
	if _, isStart := adaptiveDispatchMediaKey(fullReq); !isStart {
		t.Fatalf("open-ended bytes=0- should be classified as playback start")
	}

	// Extreme RetransRate (1e308) must be clamped to <= 1.0 and serialize cleanly to JSON.
	app := newTestApp(t)
	if app.pm.edges == nil {
		app.pm.edges = newEdgeNodeRuntime(app.db, app.pm, app.ip2region)
	}
	art := app.pm.edges.adaptive
	art.recordQualityEvent(1, "ct", 2, "bad", strings.Repeat("A", 300)+"\x00\n", 999999, 1e308, 9e15, utcNoon)
	rec := httptest.NewRecorder()
	app.handleAdaptiveRouteScores(rec, httptest.NewRequest(http.MethodGet, "/api/isp-routes/adaptive-scores", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET adaptive-scores failed after extreme retransRate: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Malformed DELETE filter must return 400 (never wildcard delete!).
	badDel := httptest.NewRecorder()
	app.handleAdaptiveRouteScores(badDel, httptest.NewRequest(http.MethodDelete, "/api/isp-routes/adaptive-scores?user_id=abc", nil))
	if badDel.Code != http.StatusBadRequest {
		t.Fatalf("malformed DELETE user_id=abc returned %d, want 400", badDel.Code)
	}
}

func TestV1135FavoritesSeasonIsolationAndNamespaceSeparation(t *testing.T) {
	// Person TMDB 500 must NOT collide with Movie TMDB 500.
	personKey := buildCanonicalMediaKey("Person", "Actor", 0, "500", "", "", "", "", 0, 0, 1, "p1")
	movieKey := buildCanonicalMediaKey("Movie", "Film", 2020, "500", "", "", "", "", 0, 0, 1, "m1")
	if personKey == movieKey || !strings.HasPrefix(personKey, "person:") {
		t.Fatalf("namespace collision: person=%q movie=%q", personKey, movieKey)
	}

	// Season 1 of Show A must NOT match Season 1 of Show B.
	idx := &userFavoritesIndex{
		byMediaKey:  map[string]ShareFavoriteItem{"season:series:name:showa:s1": {Title: "Season 1", SeriesName: "Show A", SeasonNumber: 1, ItemType: "Season"}},
		bySeasonKey: map[string]ShareFavoriteItem{"name:showa:s1": {Title: "Season 1", SeriesName: "Show A", SeasonNumber: 1, ItemType: "Season"}},
		byOtherName: map[string]ShareFavoriteItem{},
	}
	if _, matched, _ := idx.matchEmbyItem(map[string]any{"Id": "other-s1", "Type": "Season", "Name": "Season 1", "SeriesName": "Show B", "IndexNumber": 1}); matched {
		t.Fatalf("Season 1 of Show B falsely matched Season 1 of Show A")
	}
	if _, matched, _ := idx.matchEmbyItem(map[string]any{"Id": "showa-s1", "Type": "Season", "Name": "Season 1", "SeriesName": "Show A", "IndexNumber": 1}); !matched {
		t.Fatalf("Season 1 of Show A failed to match")
	}
}

func TestV1135StreamResumeNormalizesEOFAndClosesDeadBodyBeforeRefetch(t *testing.T) {
	var oldClosed atomic.Bool
	var oldClosedAtRefetch atomic.Bool
	initialBody := &trackingReadCloser{
		Reader: bytes.NewReader([]byte("1234")),
		onClose: func() {
			oldClosed.Store(true)
		},
	}
	var calls int
	r := newResumableStreamBody(
		context.Background(),
		initialBody,
		streamResumeSpec{rangeStart: 0, rangeEnd: 9, expectedLen: 10, entityTotal: 10},
		func(ctx context.Context, startOffset, endOffset int64) (*http.Response, error) {
			calls++
			if calls == 1 {
				oldClosedAtRefetch.Store(oldClosed.Load())
				// Return transient 503 with nil Body -> must not panic and must retry!
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}}, nil
			}
			// Return non-206 404 -> must abort with io.ErrUnexpectedEOF (NEVER io.EOF!)
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("nope"))}, nil
		},
		nil,
	)
	r.backoffs = []time.Duration{0}
	buf := make([]byte, 16)
	n, err := r.Read(buf)
	if n != 4 || err != nil {
		t.Fatalf("first read = (%d, %v), want (4, nil)", n, err)
	}
	_, err = r.Read(buf)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("aborted truncated resume returned %v, want io.ErrUnexpectedEOF", err)
	}
	if !oldClosedAtRefetch.Load() {
		t.Fatalf("old dead upstream body was not closed before refetch")
	}
	if calls != 2 {
		t.Fatalf("expected 503 retry + 404 abort = 2 refetch calls, got %d", calls)
	}
}

type trackingReadCloser struct {
	io.Reader
	onClose func()
}

func (t *trackingReadCloser) Close() error {
	if t.onClose != nil {
		t.onClose()
	}
	return nil
}

func TestV1135AssetCacheBypassClosesOriginalBodyAndCSRFSchemeCheck(t *testing.T) {
	var closed atomic.Bool
	orig := &trackingReadCloser{
		Reader: bytes.NewReader(bytes.Repeat([]byte("x"), int(maxAssetCacheObject)+32)),
		onClose: func() {
			closed.Store(true)
		},
	}
	req := httptest.NewRequest(http.MethodGet, "http://example.com/emby/Items/1/Images/Primary", nil)
	req = req.WithContext(context.WithValue(req.Context(), assetCacheContextKey{}, &assetCacheRequest{method: http.MethodGet, key: "k"}))
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: -1, Request: req, Body: orig}
	if err := prepareAssetCacheResponse(resp, nil, Site{}); err != nil {
		t.Fatalf("prepareAssetCacheResponse: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("resp.Body.Close: %v", err)
	}
	if !closed.Load() {
		t.Fatalf("prepareAssetCacheResponse BYPASS leaked originalBody without closing")
	}

	// HTTPS request must reject http:// Origin!
	httpsReq := httptest.NewRequest(http.MethodPost, "https://panel.example.com/api/sites", nil)
	httpsReq.TLS = &tls.ConnectionState{}
	httpsReq.Header.Set("Origin", "http://panel.example.com")
	if originMatchesRequestFor("http://panel.example.com", httpsReq, nil) {
		t.Fatalf("HTTPS request accepted http:// Origin")
	}
	if !originMatchesRequestFor("https://panel.example.com", httpsReq, nil) {
		t.Fatalf("HTTPS request rejected valid https:// Origin")
	}
}

func TestV1135RedeemCodeValidatedBeforeAdminEnumAndDisabledShareBlocked(t *testing.T) {
	app := newTestApp(t)
	if _, err := app.db.db.Exec(`INSERT INTO users(username, password_hash) VALUES('superadmin', 'hash')`); err != nil {
		t.Fatalf("insert admin: %v", err)
	}
	// Submitting a dummy code with the real admin username must report invalid code, NOT username taken.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/redeem/register", strings.NewReader(`{"code":"INVALID-CODE","username":"superadmin","password":"password123"}`))
	req.Header.Set("Content-Type", "application/json")
	app.handleRedeemRegister(rec, req)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "已被占用") {
		t.Fatalf("admin username leaked before redeem code validation: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Disabled share user cannot log into /api/me/login.
	boolPtr := func(v bool) *bool { return &v }
	site, err := app.db.CreateSiteRecord(Site{
		Name: "S1", IngressMode: ingressModePath, PathPrefix: "/s1", TargetURL: "http://127.0.0.1:8096", Enabled: true, UAMode: passthroughUAMode,
	}, SiteAccountInput{AccountName: "a", Username: "a", Password: "p"})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	if _, err := app.saveShareUser(0, ShareUserInput{
		Username: "disableduser", Password: "userpass123", Enabled: boolPtr(false), Sites: []ShareUserSiteInput{{SiteID: site.ID}},
	}); err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	loginRec := httptest.NewRecorder()
	app.handleShareSelfLogin(loginRec, shareSelfRequest(http.MethodPost, "/api/me/login", `{"username":"disableduser","password":"userpass123"}`, nil))
	if loginRec.Code != http.StatusForbidden {
		t.Fatalf("disabled share user login status=%d body=%s, want 403", loginRec.Code, loginRec.Body.String())
	}
}
