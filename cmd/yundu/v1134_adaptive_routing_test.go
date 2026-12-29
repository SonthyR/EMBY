package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestV1134AdaptiveRoutingPeakOffpeakAndBothStrategies(t *testing.T) {
	app := newTestApp(t)
	db := app.db
	if app.pm.edges == nil {
		app.pm.edges = newEdgeNodeRuntime(db, app.pm, app.ip2region)
	}

	// Control routeScheduleNow deterministically in Asia/Shanghai time.
	shLoc := time.FixedZone("CST", 8*3600)
	curNow := time.Date(2026, 12, 28, 14, 0, 0, 0, shLoc) // Day 1 14:00 (offpeak)
	origNowFn := routeScheduleNow
	routeScheduleNow = func() time.Time { return curNow }
	t.Cleanup(func() { routeScheduleNow = origNowFn })

	// Create 2 online edge nodes (Node A = daytime dragon / night worm, Node B = stable backup).
	createOnlineNode := func(name, ip string) int64 {
		res, err := db.db.Exec(
			`INSERT INTO edge_nodes(name, public_port, public_ip, tls_mode, token_hash, token_ciphertext, enabled, max_balance_streams, agent_version, last_seen_at)
			 VALUES(?, 19090, ?, 'http', ?, ?, 1, 2, ?, ?)`,
			name, ip, edgeNodeTokenHash("tok-"+name), func() string { c, _ := encryptSiteAccountSecret("tok-" + name); return c }(),
			appVersion, time.Now().UTC().Format(time.RFC3339),
		)
		if err != nil {
			t.Fatalf("insert edge node %s: %v", name, err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	nodeA := createOnlineNode("DayDragon-A", "198.51.100.11")
	nodeB := createOnlineNode("Stable-B", "198.51.100.22")

	// Create 2 share users so we verify per-user independence (no VIP tiers, fair equal routing).
	boolPtr := func(v bool) *bool { return &v }
	site, err := db.CreateSiteRecord(Site{
		Name:            "TestEmby",
		IngressMode:     ingressModePath,
		PathPrefix:      "/t1",
		TargetURL:       "http://127.0.0.1:8096",
		EdgeRoutingMode: edgeRoutingModeGlobal,
		UAMode:          passthroughUAMode,
		Enabled:         true,
	}, SiteAccountInput{AccountName: "src", Username: "src", Password: "secret"})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	user1, err := app.saveShareUser(0, ShareUserInput{
		Username: "u1", Password: "pass1234", Enabled: boolPtr(true),
		Sites: []ShareUserSiteInput{{SiteID: site.ID}},
	})
	if err != nil {
		t.Fatalf("save u1: %v", err)
	}
	user2, err := app.saveShareUser(0, ShareUserInput{
		Username: "u2", Password: "pass1234", Enabled: boolPtr(true),
		Sites: []ShareUserSiteInput{{SiteID: site.ID}},
	})
	if err != nil {
		t.Fatalf("save u2: %v", err)
	}

	if err := app.pm.edges.reload(); err != nil {
		t.Fatalf("reload edges: %v", err)
	}
	setNow := func(t time.Time) {
		curNow = t
		app.pm.edges.mu.Lock()
		for _, nid := range []int64{nodeA, nodeB} {
			if n := app.pm.edges.nodes[nid]; n != nil {
				n.lastSeen = curNow
				n.supportsEgress = true
			}
		}
		app.pm.edges.mu.Unlock()
	}
	setNow(curNow)

	// Configure 'other' group (loopback/test IPs fall into 'other') in Priority order: Node A -> Node B -> Master.
	putRoute := func(body string) {
		rec := httptest.NewRecorder()
		app.handleISPRoutes(rec, httptest.NewRequest(http.MethodPut, "/api/isp-routes", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT /api/isp-routes status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	putRoute(`{"group":"other","strategy":"priority","nodes":[{"node_id":` + strconv.FormatInt(nodeA, 10) + `,"enabled":true},{"node_id":` + strconv.FormatInt(nodeB, 10) + `,"enabled":true},{"node_id":0,"enabled":false}]}`)

	clientIP := "203.0.113.55"

	// 1. Day 1 14:00 (offpeak): User 1 plays smoothly on Node A.
	d := app.pm.edges.selectNodeForUserSessionDispatch(clientIP, "", user1)
	if d.NodeID != nodeA {
		t.Fatalf("Day1 offpeak u1 = node %d, want NodeA (%d)", d.NodeID, nodeA)
	}
	app.pm.edges.adaptive.recordQualityEvent(user1, d.ISPGroup, nodeA, "good", "播放流畅", 55, 0.001, 60_000_000, curNow)

	// 2. Day 1 20:30 (peak): Node A turns into a worm and stalls via Edge Agent heartbeat!
	setNow(time.Date(2026, 12, 28, 20, 30, 0, 0, shLoc))
	hbPayload, _ := json.Marshal(agentHeartbeatRequest{
		Version:   appVersion,
		TLSActive: false,
		QualityEvents: []agentQualityEvent{{
			ShareUserID: user1,
			SiteID:      site.ID,
			ClientIP:    clientIP,
			Status:      "stalled",
			Reason:      "起播高重传 12.0%",
			RTTMs:       240,
			RetransRate: 0.12,
			AvgBps:      1_100_000,
			AtUnix:      curNow.Unix(),
		}},
	})
	hbReq := httptest.NewRequest(http.MethodPost, "/api/agent/heartbeat", bytes.NewReader(hbPayload))
	hbReq.Header.Set("Content-Type", "application/json")
	hbReq.Header.Set("X-Yundu-Node-ID", strconv.FormatInt(nodeA, 10))
	hbReq.Header.Set("X-Yundu-Node-Token", "tok-DayDragon-A")
	hbRec := httptest.NewRecorder()
	app.handleAgentHeartbeat(hbRec, hbReq)
	if hbRec.Code != http.StatusOK {
		t.Fatalf("heartbeat status=%d body=%s", hbRec.Code, hbRec.Body.String())
	}
	// Heartbeat sets nodeA.lastSeen to wall-clock time.Now(); restore fake clock lastSeen.
	setNow(curNow)

	// User 1 immediately switches to Node B during evening peak!
	d1Peak := app.pm.edges.selectNodeForUserSessionDispatch(clientIP, "", user1)
	if d1Peak.NodeID != nodeB {
		t.Fatalf("Day1 peak u1 after NodeA stall = node %d, want NodeB (%d)", d1Peak.NodeID, nodeB)
	}
	// User 2 (not affected) still gets Node A!
	d2Peak := app.pm.edges.selectNodeForUserSessionDispatch(clientIP, "", user2)
	if d2Peak.NodeID != nodeA {
		t.Fatalf("Day1 peak u2 (unaffected) = node %d, want NodeA (%d)", d2Peak.NodeID, nodeA)
	}

	// 3. Day 2 14:00 (offpeak): User 1 returns to Node A ("白天龙" memory untouched!).
	setNow(time.Date(2026, 12, 29, 14, 0, 0, 0, shLoc))
	d1Day2Off := app.pm.edges.selectNodeForUserSessionDispatch(clientIP, "", user1)
	if d1Day2Off.NodeID != nodeA {
		t.Fatalf("Day2 offpeak u1 = node %d, want NodeA (%d)", d1Day2Off.NodeID, nodeA)
	}

	// 4. Day 2 20:30 (peak, +24h): remembers yesterday's evening worm and skips Node A from second 0!
	setNow(time.Date(2026, 12, 29, 20, 30, 0, 0, shLoc))
	d1Day2Peak := app.pm.edges.selectNodeForUserSessionDispatch(clientIP, "", user1)
	if d1Day2Peak.NodeID != nodeB {
		t.Fatalf("Day2 peak u1 = node %d, want NodeB (%d) remembered from Day1 peak", d1Day2Peak.NodeID, nodeB)
	}

	// 5. Switch group strategy to Balance: Node A (0 load) is STILL skipped for User 1 in peak!
	putRoute(`{"group":"other","strategy":"balance"}`)
	setNow(curNow)
	d1BalPeak := app.pm.edges.selectNodeForUserSessionDispatch(clientIP, "", user1)
	if d1BalPeak.NodeID != nodeB {
		t.Fatalf("Day2 peak Balance u1 = node %d, want NodeB (%d)", d1BalPeak.NodeID, nodeB)
	}

	// Also verify edge_full handoff triggers adaptive_node_degraded when User 1 is on degraded Node A!
	eval := app.pm.edges.evaluateEdgeFullHandoffForUser(clientIP, user1, nodeA, "other", 0, "")
	if !eval.shouldHandoff || eval.reason != "adaptive_node_degraded" || eval.targetLockedID != nodeB {
		t.Fatalf("edge_full adaptive handoff eval = %+v, want shouldHandoff=true reason=adaptive_node_degraded target=%d", eval, nodeB)
	}

	// Verify site-pinned edge_full strictly obeys site pin and NEVER overrides Node A!
	// nodeDecisionByID compares against wall-clock time.Now(), so keep Node A fresh during this check.
	app.pm.edges.mu.Lock()
	if n := app.pm.edges.nodes[nodeA]; n != nil {
		n.lastSeen = time.Now()
	}
	app.pm.edges.mu.Unlock()
	pinnedSite := *site
	pinnedSite.EdgeRoutingMode = edgeRoutingModeEdgeFull
	pinnedSite.EdgePinnedNodeID = nodeA
	pinnedDec, pinnedLocked, err := resolveEdgeFullDecisionForUser(app.pm, pinnedSite, clientIP, user1, 0, false)
	if err != nil || pinnedDec.NodeID != nodeA || pinnedLocked != nodeA {
		t.Fatalf("site-pinned edge_full violated pin: dec=%+v locked=%d err=%v", pinnedDec, pinnedLocked, err)
	}
	setNow(curNow)

	// 6. Day 7 20:30 (+6 days): 72h half-life natural decay restores Node A into healthy tier so it gets a fair retry!
	setNow(time.Date(2027, 1, 3, 20, 30, 0, 0, shLoc))
	putRoute(`{"group":"other","strategy":"priority"}`)
	setNow(curNow)
	d1Recovered := app.pm.edges.selectNodeForUserSessionDispatch(clientIP, "", user1)
	if d1Recovered.NodeID != nodeA {
		t.Fatalf("Day7 peak u1 after natural decay = node %d, want NodeA (%d)", d1Recovered.NodeID, nodeA)
	}

	// 7. Admin API: GET /api/isp-routes/adaptive-scores & DELETE reset & toggle peak window.
	scoresRec := httptest.NewRecorder()
	app.handleAdaptiveRouteScores(scoresRec, httptest.NewRequest(http.MethodGet, "/api/isp-routes/adaptive-scores", nil))
	if scoresRec.Code != http.StatusOK {
		t.Fatalf("GET adaptive-scores status=%d body=%s", scoresRec.Code, scoresRec.Body.String())
	}
	var scoresResp struct {
		Enabled bool                   `json:"enabled"`
		Items   []adaptiveScoreRowView `json:"items"`
	}
	if err := json.Unmarshal(scoresRec.Body.Bytes(), &scoresResp); err != nil || !scoresResp.Enabled || len(scoresResp.Items) < 2 {
		t.Fatalf("unexpected adaptive-scores payload: %+v err=%v", scoresResp, err)
	}

	delRec := httptest.NewRecorder()
	app.handleAdaptiveRouteScores(delRec, httptest.NewRequest(http.MethodDelete, "/api/isp-routes/adaptive-scores", nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE adaptive-scores status=%d", delRec.Code)
	}
	putRoute(`{"user_adaptive_routing":false,"adaptive_peak_start":"20:00","adaptive_peak_end":"23:30"}`)
	getRec := httptest.NewRecorder()
	app.handleISPRoutes(getRec, httptest.NewRequest(http.MethodGet, "/api/isp-routes", nil))
	var routePayload map[string]any
	_ = json.Unmarshal(getRec.Body.Bytes(), &routePayload)
	if routePayload["user_adaptive_routing"] != false || routePayload["adaptive_peak_start"] != "20:00" || routePayload["adaptive_peak_end"] != "23:30" {
		t.Fatalf("unexpected updated adaptive route settings: %+v", routePayload)
	}
}

func TestV1134RapidZeroByteRetrySwitchesNodeAutomatically(t *testing.T) {
	app := newTestApp(t)
	db := app.db
	if app.pm.edges == nil {
		app.pm.edges = newEdgeNodeRuntime(db, app.pm, app.ip2region)
	}

	shLoc := time.FixedZone("CST", 8*3600)
	curNow := time.Date(2026, 12, 28, 21, 0, 0, 0, shLoc)
	origNowFn := routeScheduleNow
	routeScheduleNow = func() time.Time { return curNow }
	t.Cleanup(func() { routeScheduleNow = origNowFn })

	createNode := func(name, ip string) int64 {
		res, err := db.db.Exec(
			`INSERT INTO edge_nodes(name, public_port, public_ip, tls_mode, token_hash, token_ciphertext, enabled, max_balance_streams, agent_version, last_seen_at)
			 VALUES(?, 19090, ?, 'http', ?, ?, 1, 2, ?, ?)`,
			name, ip, edgeNodeTokenHash("tok-"+name), func() string { c, _ := encryptSiteAccountSecret("tok-" + name); return c }(),
			appVersion, time.Now().UTC().Format(time.RFC3339),
		)
		if err != nil {
			t.Fatalf("insert node: %v", err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	nodeA := createNode("Blackhole-A", "198.51.100.31")
	nodeB := createNode("Healthy-B", "198.51.100.32")

	site, err := db.CreateSiteRecord(Site{
		Name:            "RetryTestSite",
		IngressMode:     ingressModePath,
		PathPrefix:      "/rt",
		TargetURL:       "http://127.0.0.1:8096",
		EdgeRoutingMode: edgeRoutingModeGlobal,
		UAMode:          passthroughUAMode,
		Enabled:         true,
	}, SiteAccountInput{AccountName: "src", Username: "src", Password: "secret"})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	boolPtr := func(v bool) *bool { return &v }
	userID, err := app.saveShareUser(0, ShareUserInput{
		Username: "cmuser", Password: "pass1234", Enabled: boolPtr(true),
		Sites: []ShareUserSiteInput{{SiteID: site.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	_ = app.pm.edges.reload()
	app.pm.edges.mu.Lock()
	app.pm.edges.nodes[nodeA].lastSeen = curNow
	app.pm.edges.nodes[nodeB].lastSeen = curNow
	app.pm.edges.mu.Unlock()

	rec := httptest.NewRecorder()
	app.handleISPRoutes(rec, httptest.NewRequest(http.MethodPut, "/api/isp-routes", strings.NewReader(
		`{"group":"other","strategy":"priority","nodes":[{"node_id":`+strconv.FormatInt(nodeA, 10)+`,"enabled":true},{"node_id":`+strconv.FormatInt(nodeB, 10)+`,"enabled":true},{"node_id":0,"enabled":false}]}`,
	)))
	app.pm.edges.mu.Lock()
	app.pm.edges.nodes[nodeA].lastSeen = curNow
	app.pm.edges.nodes[nodeB].lastSeen = curNow
	app.pm.edges.mu.Unlock()

	art := app.pm.edges.adaptive
	req1 := httptest.NewRequest(http.MethodGet, "/emby/Videos/movie-42/stream.mkv", nil)
	req1.Header.Set("Range", "bytes=0-")
	mediaKey, isStart := adaptiveDispatchMediaKey(req1)
	if !isStart || mediaKey == "" {
		t.Fatalf("expected valid start-of-stream mediaKey")
	}

	// Attempt 1 (t=0s): picks Node A and records dispatch.
	d1 := app.pm.edges.selectNodeForUserSessionDispatch("203.0.113.88", "", userID)
	if d1.NodeID != nodeA {
		t.Fatalf("attempt 1 = node %d, want NodeA (%d)", d1.NodeID, nodeA)
	}
	art.recordDispatch(userID, site.ID, d1.ISPGroup, mediaKey, d1.NodeID, true, curNow)

	// Sub-second parallel player probe (t=+1s): MUST NOT trigger blackhole penalty!
	curNow = curNow.Add(1 * time.Second)
	if _, pen := art.checkAndPenalizeRapidZeroByteRetry(userID, site.ID, d1.ISPGroup, mediaKey, true, curNow); pen {
		t.Fatalf("1s parallel probe should NOT trigger blackhole penalty")
	}

	// Genuine retry after 8s with 0 bytes received from Node A -> MUST penalize Node A & immediately dispatch Node B!
	curNow = curNow.Add(8 * time.Second)
	penNode, pen := art.checkAndPenalizeRapidZeroByteRetry(userID, site.ID, d1.ISPGroup, mediaKey, true, curNow)
	if !pen || penNode != nodeA {
		t.Fatalf("expected blackhole penalty on NodeA (%d), got pen=%v node=%d", nodeA, pen, penNode)
	}
	d2 := app.pm.edges.selectNodeForUserSessionDispatch("203.0.113.88", "", userID)
	if d2.NodeID != nodeB {
		t.Fatalf("retry dispatch after blackhole = node %d, want NodeB (%d)", d2.NodeID, nodeB)
	}
}

func TestV1134TCPStreamQualityClassifierGuardsRwndLimited(t *testing.T) {
	// Case 1: Silky smooth stream with 94% rwnd_limited (player buffer full) and 0.07% retrans -> GOOD, never stalled!
	start := tcpStreamMetrics{TotalRetrans: 1, DataSegsOut: 100, BusyTimeUs: 1_000_000, RwndLimitedUs: 500_000}
	endSmooth := tcpStreamMetrics{
		TotalRetrans:    3,
		DataSegsOut:     3100,
		RTTMs:           68,
		DeliveryRateBps: 115_000_000,
		BusyTimeUs:      11_000_000,
		RwndLimitedUs:   9_900_000, // 94% rwnd_limited!
	}
	earlySmooth := evaluateStreamQualitySample(start, endSmooth, true, 12<<20, 8*time.Second, 0, true)
	if earlySmooth.Status != "" {
		t.Fatalf("rwnd_limited smooth stream triggered early stall: %+v", earlySmooth)
	}
	finalSmooth := evaluateStreamQualitySample(start, endSmooth, true, 24<<20, 15*time.Second, 0, false)
	if finalSmooth.Status != "good" {
		t.Fatalf("rwnd_limited smooth stream final status=%q, want 'good'", finalSmooth.Status)
	}

	// Case 2: Genuine early stall (11% retrans, 1.4 Mbps, rwnd_limited only 5%) -> STALLED!
	endStalled := tcpStreamMetrics{
		TotalRetrans:    111,
		DataSegsOut:     1100,
		RTTMs:           280,
		DeliveryRateBps: 1_400_000,
		BusyTimeUs:      8_000_000,
		RwndLimitedUs:   850_000, // ~5% rwnd_limited
	}
	earlyStall := evaluateStreamQualitySample(start, endStalled, true, 1_200_000, 7*time.Second, 0, true)
	if earlyStall.Status != "stalled" {
		t.Fatalf("congested early stream status=%q, want 'stalled'", earlyStall.Status)
	}
}
