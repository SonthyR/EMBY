package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBalanceStrategyAutoPromotesScheduledHigherNodeWhenCapacityAvailable(t *testing.T) {
	origNow := routeScheduleNow
	defer func() { routeScheduleNow = origNow }()

	fixedNow := time.Date(2026, 12, 22, 13, 0, 0, 0, routeScheduleBeijingLoc)
	routeScheduleNow = func() time.Time { return fixedNow }

	db, err := openDB(t.TempDir() + "/balance-promote.db")
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	pm := NewProxyManager(db, nil)
	pm.edges = newEdgeNodeRuntime(db, pm, nil)
	app := &App{db: db, pm: pm}

	natID, _ := insertTestEdgeNode(t, pm.edges, "懒猫美国NAT", "1.2.3.4", 18080)
	ppfID, _ := insertTestEdgeNode(t, pm.edges, "PPF", "5.6.7.8", 19090)
	if err := pm.edges.reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	markOnline := func(now time.Time) {
		pm.edges.mu.Lock()
		for _, id := range []int64{natID, ppfID} {
			n := pm.edges.nodes[id]
			n.lastSeen = now
			n.agentVersion = appVersion
			n.supportsEgress = true
			n.maxBalanceStreams = 2
			n.activeStreams = 0
		}
		pm.edges.mu.Unlock()
	}
	markOnline(fixedNow)

	putRoutes := func(body any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "/api/isp-routes", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		app.handleISPRoutes(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT /api/isp-routes failed (%d): %s", rec.Code, rec.Body.String())
		}
	}

	// Configure "other" group (default when ip2region is nil) in balance mode:
	// #1 懒猫美国NAT (only 03:00-12:30, cap 2)
	// #2 PPF (always, cap 2)
	// #3 Master (always)
	putRoutes(map[string]any{
		"group":    ispGroupOther,
		"strategy": ispStrategyBalance,
		"nodes": []map[string]any{
			{"node_id": natID, "enabled": true, "schedule_mode": routeScheduleModeOnly, "schedule_start": "03:00", "schedule_end": "12:30"},
			{"node_id": ppfID, "enabled": true, "schedule_mode": routeScheduleModeAlways},
			{"node_id": 0, "enabled": true, "schedule_mode": routeScheduleModeAlways},
		},
	})
	markOnline(fixedNow)

	pm.edges.mu.RLock()
	rev := pm.edges.balanceOrderRevisions[ispGroupOther]
	pm.edges.mu.RUnlock()

	// 1. At 13:00 CST (outside 03:00-12:30): a session bound to 懒猫 must leave to PPF.
	evAfternoon := pm.edges.evaluateEdgeFullHandoff("27.196.255.191", natID, ispGroupOther, rev, "tok-a")
	if !evAfternoon.shouldHandoff || evAfternoon.targetLockedID != ppfID || evAfternoon.reason != "node_not_allowed_in_isp" {
		t.Fatalf("at 13:00 expected handoff from NAT to PPF (node_not_allowed_in_isp), got %+v", evAfternoon)
	}

	// Session on PPF at 13:00 stays on PPF.
	evPPFAfternoon := pm.edges.evaluateEdgeFullHandoff("27.196.255.191", ppfID, ispGroupOther, rev, "tok-a")
	if evPPFAfternoon.shouldHandoff {
		t.Fatalf("at 13:00 PPF session should stay pinned, got %+v", evPPFAfternoon)
	}

	// 2. Clock moves to 03:05 CST (inside 03:00-12:30) with NAT 0/2 streams ->
	//    idle session previously stranded on PPF MUST auto-promote back to NAT!
	fixedNow = time.Date(2026, 12, 22, 3, 5, 0, 0, routeScheduleBeijingLoc)
	markOnline(fixedNow)

	evMorning := pm.edges.evaluateEdgeFullHandoff("27.196.255.191", ppfID, ispGroupOther, rev, "tok-a")
	if !evMorning.shouldHandoff || !evMorning.balancePromotePending || evMorning.targetLockedID != natID || evMorning.reason != "balance_higher_node_available" {
		t.Fatalf("at 03:05 expected balance auto-promotion from PPF to NAT, got %+v", evMorning)
	}

	// Once promoted to NAT (#1), it stays pinned with zero thrashing.
	evOnNAT := pm.edges.evaluateEdgeFullHandoff("27.196.255.191", natID, ispGroupOther, rev, "tok-a")
	if evOnNAT.shouldHandoff {
		t.Fatalf("session already on #1 NAT should not hand off again, got %+v", evOnNAT)
	}

	// 3. When NAT is FULL (2/2 active watching streams), an idle session on PPF MUST NOT promote!
	pm.edges.mu.Lock()
	pm.edges.nodes[natID].activeStreams = 2
	pm.edges.mu.Unlock()

	evWhenFull := pm.edges.evaluateEdgeFullHandoff("27.196.255.191", ppfID, ispGroupOther, rev, "tok-b")
	if evWhenFull.shouldHandoff {
		t.Fatalf("when NAT is at 2/2 cap, PPF session must stay on PPF (no overload/thrashing), got %+v", evWhenFull)
	}

	// 4. Even when ALL nodes are over cap (NAT 2/2, PPF 3/2 -> Phase 2 picks NAT as least-excess),
	//    PPF session MUST NOT promote into an already-full NAT!
	pm.edges.mu.Lock()
	pm.edges.nodes[natID].activeStreams = 2
	pm.edges.nodes[ppfID].activeStreams = 3
	pm.edges.mu.Unlock()

	evAllFull := pm.edges.evaluateEdgeFullHandoff("27.196.255.191", ppfID, ispGroupOther, rev, "tok-c")
	if evAllFull.shouldHandoff {
		t.Fatalf("when all nodes are full, balance promotion must not move into a full higher node, got %+v", evAllFull)
	}

	// 5. When NAT drops back to 1/2 (spare capacity!), idle session on PPF promotes smoothly!
	pm.edges.mu.Lock()
	pm.edges.nodes[natID].activeStreams = 1
	pm.edges.nodes[ppfID].activeStreams = 1
	pm.edges.mu.Unlock()

	evSpare := pm.edges.evaluateEdgeFullHandoff("27.196.255.191", ppfID, ispGroupOther, rev, "tok-c")
	if !evSpare.shouldHandoff || !evSpare.balancePromotePending || evSpare.targetLockedID != natID {
		t.Fatalf("when NAT has 1/2 spare capacity, expected promotion to NAT, got %+v", evSpare)
	}
}
