package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestKeepAliveRealStreamFullFlowAndCrossHost302StripsAuth(t *testing.T) {
	var cdnMu sync.Mutex
	var cdnHits int
	var cdnSawAuth bool
	cdnPayload := bytes.Repeat([]byte("V"), 64<<10)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnMu.Lock()
		cdnHits++
		if r.Header.Get("X-Emby-Token") != "" || r.Header.Get("X-Emby-Authorization") != "" || r.Header.Get("Authorization") != "" {
			cdnSawAuth = true
		}
		cdnMu.Unlock()
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(cdnPayload)
	}))
	defer cdn.Close()

	var mu sync.Mutex
	var events []string
	var deviceIDs []string
	var progressTicks []int64
	var pickedPlaybackItem string
	emby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/Users/AuthenticateByName":
			mu.Lock()
			events = append(events, "login")
			deviceIDs = append(deviceIDs, embyRequestAuthorizationAttribute(r, "DeviceId"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-ka-1","User":{"Id":"uid-1"}}`))
		case p == "/Users/uid-1/Views":
			mu.Lock()
			events = append(events, "views")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[{"Id":"v1","Name":"Movies"}]}`))
		case p == "/Users/uid-1/Items":
			// 3 candidates:
			// 1) short clip (1 min, low bitrate) -> too short
			// 2) 4K remux (20 min, 40 Mbps) -> high bitrate
			// 3) 720p episode (20 min, 1.5 Mbps) -> should be picked!
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[
				{"Id":"short1","Name":"Trailer","MediaType":"Video","RunTimeTicks":600000000,"MediaSources":[{"Id":"ms-short","Bitrate":500000,"Container":"mp4"}]},
				{"Id":"remux1","Name":"4K Remux","MediaType":"Video","RunTimeTicks":12000000000,"MediaSources":[{"Id":"ms-remux","Bitrate":40000000,"Container":"mkv"}]},
				{"Id":"low720","Name":"Calm Documentary","MediaType":"Video","RunTimeTicks":12000000000,"MediaSources":[{"Id":"ms-low","Bitrate":1500000,"Container":"mp4"}]}
			]}`))
		case strings.HasPrefix(p, "/Items/") && strings.HasSuffix(p, "/PlaybackInfo"):
			itemID := strings.TrimSuffix(strings.TrimPrefix(p, "/Items/"), "/PlaybackInfo")
			mu.Lock()
			pickedPlaybackItem = itemID
			events = append(events, "playbackinfo")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"PlaySessionId":"ps-ka-1","MediaSources":[{"Id":"ms-low","Bitrate":1500000,"Container":"mp4","DirectStreamUrl":"/Videos/` + itemID + `/stream.mp4?Static=true&MediaSourceId=ms-low"}]}`))
		case strings.HasPrefix(p, "/Videos/"):
			mu.Lock()
			events = append(events, "stream302")
			mu.Unlock()
			http.Redirect(w, r, cdn.URL+"/signed-media.mp4?sig=abc", http.StatusFound)
		case p == "/Sessions/Playing":
			mu.Lock()
			events = append(events, "playing")
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case p == "/Sessions/Playing/Progress":
			var body struct {
				PositionTicks int64 `json:"PositionTicks"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			events = append(events, "progress")
			progressTicks = append(progressTicks, body.PositionTicks)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case p == "/Sessions/Playing/Stopped":
			mu.Lock()
			events = append(events, "stopped")
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case p == "/Sessions/Logout":
			mu.Lock()
			events = append(events, "logout")
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer emby.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:            "KeepAliveEmby",
		TargetURL:       emby.URL,
		ListenPort:      freePort(t),
		IngressMode:     ingressModePath,
		PathPrefix:      "/ka-emby",
		StreamHosts:     "[]",
		FailoverTargets: "[]",
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := app.db.saveSiteAccount(site.ID, 0, SiteAccountInput{
		AccountName: "MainAcc",
		Username:    "kauser",
		Password:    "kapass123",
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr := app.keepAliveManager()
	mgr.playDurationOverride = 120 * time.Millisecond
	mgr.progressInterval = 35 * time.Millisecond

	enabled := true
	interval := 7
	mins := 10
	if _, err := mgr.saveSiteConfig(site.ID, SiteKeepAliveInput{
		Enabled:     &enabled,
		Mode:        keepAliveModeStream,
		IntervalDay: &interval,
		PlayMinutes: &mins,
	}); err != nil {
		t.Fatal(err)
	}

	if err := mgr.triggerSite(site.ID, true); err != nil {
		t.Fatal(err)
	}
	if !mgr.waitSite(site.ID, 5*time.Second) {
		t.Fatal("keep-alive did not finish in time")
	}

	// Run a second time to verify persistent per-account DeviceId stays identical.
	if err := mgr.triggerSite(site.ID, true); err != nil {
		t.Fatal(err)
	}
	if !mgr.waitSite(site.ID, 5*time.Second) {
		t.Fatal("second keep-alive run did not finish")
	}

	status, err := mgr.getSiteStatus(site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.LastStatus != "ok" {
		t.Fatalf("expected ok status, got %q (%s)", status.LastStatus, status.LastMessage)
	}
	if len(status.Accounts) != 1 || status.Accounts[0].AccountID != acc.ID {
		t.Fatalf("unexpected account statuses: %+v", status.Accounts)
	}
	if status.Accounts[0].LastItemName != "Calm Documentary" || status.Accounts[0].LastBytes == 0 {
		t.Fatalf("expected real stream stats for Calm Documentary, got %+v", status.Accounts[0])
	}

	cdnMu.Lock()
	if cdnHits < 2 || cdnSawAuth {
		t.Fatalf("cdnHits=%d cdnSawAuth=%v", cdnHits, cdnSawAuth)
	}
	cdnMu.Unlock()

	mu.Lock()
	defer mu.Unlock()
	if pickedPlaybackItem != "low720" {
		t.Fatalf("expected low720 low-bitrate item, got %q", pickedPlaybackItem)
	}
	if len(deviceIDs) != 2 || deviceIDs[0] == "" || deviceIDs[0] != deviceIDs[1] {
		t.Fatalf("expected stable persistent device_id across runs, got %v", deviceIDs)
	}
	if len(progressTicks) == 0 {
		t.Fatalf("expected progress heartbeats, events=%v", events)
	}
	joined := strings.Join(events, ",")
	for _, want := range []string{"login", "views", "playbackinfo", "playing", "stream302", "progress", "stopped", "logout"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing lifecycle event %q in %v", want, events)
		}
	}
}

func TestKeepAlivePreemptedByRealUserYieldsAndReschedules(t *testing.T) {
	streamStarted := make(chan struct{}, 1)
	var stoppedCount, logoutCount atomic.Int32
	emby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users/AuthenticateByName":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-preempt","User":{"Id":"u1"}}`))
		case r.URL.Path == "/Users/u1/Views":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[]}`))
		case r.URL.Path == "/Users/u1/Items":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[{"Id":"m1","Name":"Long Film","MediaType":"Video","RunTimeTicks":36000000000,"MediaSources":[{"Id":"ms1","Bitrate":1000000,"Container":"mp4"}]}]}`))
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"PlaySessionId":"ps1","MediaSources":[{"Id":"ms1","DirectStreamUrl":"/Videos/m1/stream.mp4"}]}`))
		case strings.HasPrefix(r.URL.Path, "/Videos/"):
			select {
			case streamStarted <- struct{}{}:
			default:
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			chunk := bytes.Repeat([]byte("A"), 8192)
			for i := 0; i < 100; i++ {
				if _, err := w.Write(chunk); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(25 * time.Millisecond):
				}
			}
		case r.URL.Path == "/Sessions/Playing":
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/Sessions/Playing/Progress":
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/Sessions/Playing/Stopped":
			stoppedCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/Sessions/Logout":
			logoutCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer emby.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:            "PreemptSite",
		TargetURL:       emby.URL,
		ListenPort:      freePort(t),
		IngressMode:     ingressModePath,
		PathPrefix:      "/preempt",
		StreamHosts:     "[]",
		FailoverTargets: "[]",
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.saveSiteAccount(site.ID, 0, SiteAccountInput{Username: "u1", Password: "p1"}); err != nil {
		t.Fatal(err)
	}

	mgr := app.keepAliveManager()
	mgr.playDurationOverride = 4 * time.Second
	mgr.progressInterval = 200 * time.Millisecond
	var alerted atomic.Int32
	mgr.alertSender = func(_ context.Context, _ Site, _ string) { alerted.Add(1) }

	enabled := true
	if _, err := mgr.saveSiteConfig(site.ID, SiteKeepAliveInput{Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.triggerSite(site.ID, false); err != nil {
		t.Fatal(err)
	}

	select {
	case <-streamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("keep-alive stream never started")
	}

	if !mgr.preemptSite(site.ID) {
		t.Fatal("expected preemptSite to cancel running keep-alive")
	}
	if !mgr.waitSite(site.ID, 3*time.Second) {
		t.Fatal("preempted keep-alive did not exit promptly")
	}

	if stoppedCount.Load() == 0 || logoutCount.Load() == 0 {
		t.Fatalf("expected clean Stopped (%d) and Logout (%d) on preemption", stoppedCount.Load(), logoutCount.Load())
	}
	if alerted.Load() != 0 {
		t.Fatalf("preemption must not send failure alert, got %d", alerted.Load())
	}
	status, err := mgr.getSiteStatus(site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.LastStatus != "preempted" {
		t.Fatalf("expected preempted status, got %q (%s)", status.LastStatus, status.LastMessage)
	}
	nextAt, err := time.Parse(time.RFC3339, status.NextRunAt)
	if err != nil || time.Until(nextAt) > 65*time.Minute || time.Until(nextAt) < 50*time.Minute {
		t.Fatalf("expected next_run_at ~1h retry, got %q", status.NextRunAt)
	}
}

func TestKeepAliveEdgeFullFailClosedBlocksMasterIPFallback(t *testing.T) {
	var originHits atomic.Int32
	emby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer emby.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:             "StrictEdgeSite",
		TargetURL:        emby.URL,
		ListenPort:       freePort(t),
		IngressMode:      ingressModePath,
		PathPrefix:       "/strict-edge",
		EdgeRoutingMode:  edgeRoutingModeEdgeFull,
		EdgePinnedNodeID: 9999, // offline / missing node
		StreamHosts:      "[]",
		FailoverTargets:  "[]",
		Enabled:          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.saveSiteAccount(site.ID, 0, SiteAccountInput{Username: "u1", Password: "p1"}); err != nil {
		t.Fatal(err)
	}

	mgr := app.keepAliveManager()
	var alertMsg string
	mgr.alertSender = func(_ context.Context, _ Site, summary string) { alertMsg = summary }

	if err := mgr.triggerSite(site.ID, true); err != nil {
		t.Fatal(err)
	}
	if !mgr.waitSite(site.ID, 3*time.Second) {
		t.Fatal("fail-closed run did not finish")
	}
	if originHits.Load() != 0 {
		t.Fatalf("edge_full fail-closed leaked %d requests via master IP!", originHits.Load())
	}
	status, _ := mgr.getSiteStatus(site.ID)
	if status.LastStatus != "failed" || !strings.Contains(status.LastMessage, "未回落主控") {
		t.Fatalf("unexpected fail-closed status: %+v", status)
	}
	if alertMsg == "" {
		t.Fatal("expected Telegram failure alert on edge_full fail-closed failure")
	}
}

func TestKeepAliveFixedScheduleAndAPIAndLoginMode(t *testing.T) {
	var hits atomic.Int32
	emby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-login","User":{"Id":"u2"}}`))
		case "/Users/u2", "/Users/u2/Views", "/Users/u2/Items/Latest":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case "/Sessions/Logout":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer emby.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:            "FixedScheduleSite",
		TargetURL:       emby.URL,
		ListenPort:      freePort(t),
		IngressMode:     ingressModePath,
		PathPrefix:      "/fixed-ka",
		StreamHosts:     "[]",
		FailoverTargets: "[]",
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.saveSiteAccount(site.ID, 0, SiteAccountInput{Username: "u2", Password: "p2"}); err != nil {
		t.Fatal(err)
	}

	// Test HTTP API PUT /api/sites/{id}/keepalive
	body := `{"enabled":true,"mode":"login","interval_days":5,"play_minutes":10,"max_rate_kbps":512}`
	req := httptest.NewRequest(http.MethodPut, "/api/sites/"+strconv.FormatInt(site.ID, 10)+"/keepalive", strings.NewReader(body))
	rec := httptest.NewRecorder()
	app.handleSiteByID(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT keepalive failed: %d %s", rec.Code, rec.Body.String())
	}

	// Make next_run_at due in the past and invoke checkDueSites() directly
	app.db.setSiteKeepAliveNextRun(site.ID, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339))
	mgr := app.keepAliveManager()
	mgr.checkDueSites()
	if !mgr.waitSite(site.ID, 5*time.Second) {
		t.Fatal("scheduled keep-alive did not finish")
	}

	status, err := mgr.getSiteStatus(site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.LastStatus != "ok" || hits.Load() < 4 {
		t.Fatalf("expected fixed schedule login keep-alive ok, status=%+v hits=%d", status, hits.Load())
	}

	// Test GET /api/keepalive
	listReq := httptest.NewRequest(http.MethodGet, "/api/keepalive", nil)
	listRec := httptest.NewRecorder()
	app.handleKeepAliveList(listRec, listReq)
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), "FixedScheduleSite") {
		t.Fatalf("GET /api/keepalive failed: %d %s", listRec.Code, listRec.Body.String())
	}
}
