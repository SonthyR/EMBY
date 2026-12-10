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

func TestEdgeAgentCtrlAuthAndActions(t *testing.T) {
	token := "edge-secret-token-123456"
	agent := newEdgeAgent(edgeAgentConfig{
		NodeID: 7,
		Token:  token,
	})
	srv := httptest.NewServer(agent.handler())
	defer srv.Close()

	// 1. Reject missing or wrong-token ticket
	badReq, _ := http.NewRequest(http.MethodPost, srv.URL+edgeCtrlPath, strings.NewReader("not-valid"))
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad ticket, got %d", badResp.StatusCode)
	}

	// 2. Valid ping
	sealed, err := sealEdgeCtrlEnvelope(token, edgeCtrlEnvelope{
		NodeID:    7,
		Action:    "ping",
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+edgeCtrlPath, nil)
	req.Header.Set(edgeCtrlTicketHeader, sealed)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 ping, got %d", resp.StatusCode)
	}
	var pingBody map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&pingBody); err != nil {
		t.Fatal(err)
	}
	if ok, _ := pingBody["ok"].(bool); !ok || pingBody["node_id"] != float64(7) {
		t.Fatalf("unexpected ping response: %+v", pingBody)
	}

	// 3. set_enabled false + revoke_session
	disabled := false
	sealedDis, _ := sealEdgeCtrlEnvelope(token, edgeCtrlEnvelope{
		NodeID:    7,
		Action:    "set_enabled",
		Enabled:   &disabled,
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
	})
	r2, _ := http.NewRequest(http.MethodPost, srv.URL+edgeCtrlPath, strings.NewReader(sealedDis))
	resp2, err := http.DefaultClient.Do(r2)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("set_enabled failed: err=%v", err)
	}
	resp2.Body.Close()
	if agent.nodeEnabled.Load() {
		t.Fatal("expected nodeEnabled to be false")
	}

	sealedRev, _ := sealEdgeCtrlEnvelope(token, edgeCtrlEnvelope{
		NodeID:    7,
		Action:    "revoke_session",
		Revoke:    "hash-abc-123",
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
	})
	r3, _ := http.NewRequest(http.MethodPost, srv.URL+edgeCtrlPath, strings.NewReader(sealedRev))
	resp3, err := http.DefaultClient.Do(r3)
	if err != nil || resp3.StatusCode != http.StatusOK {
		t.Fatalf("revoke_session failed: err=%v", err)
	}
	resp3.Body.Close()
	agent.policyMu.RLock()
	revoked := agent.revoked["hash-abc-123"]
	agent.policyMu.RUnlock()
	if !revoked {
		t.Fatal("expected hash-abc-123 to be revoked")
	}
}

func TestEdgeAgentLocalKeepAliveStreamAndPreemption(t *testing.T) {
	var cdnSawAuth atomic.Bool
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != "" || r.Header.Get("X-Emby-Authorization") != "" {
			cdnSawAuth.Store(true)
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(bytes.Repeat([]byte("M"), 32<<10))
	}))
	defer cdn.Close()

	streamStarted := make(chan struct{}, 2)
	var stoppedCount, logoutCount atomic.Int32
	var slowStream atomic.Bool
	emby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users/AuthenticateByName":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"edge-ka-tok","User":{"Id":"u9"}}`))
		case r.URL.Path == "/Users/u9/Views":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[]}`))
		case r.URL.Path == "/Users/u9/Items":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[{"Id":"vid1","Name":"Edge Test Movie","MediaType":"Video","RunTimeTicks":18000000000,"MediaSources":[{"Id":"ms1","Bitrate":1200000,"Container":"mp4"}]}]}`))
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"PlaySessionId":"ps-edge","MediaSources":[{"Id":"ms1","DirectStreamUrl":"/Videos/vid1/stream.mp4"}]}`))
		case strings.HasPrefix(r.URL.Path, "/Videos/"):
			select {
			case streamStarted <- struct{}{}:
			default:
			}
			if slowStream.Load() {
				w.Header().Set("Content-Type", "video/mp4")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				chunk := bytes.Repeat([]byte("S"), 4096)
				for i := 0; i < 80; i++ {
					if _, err := w.Write(chunk); err != nil {
						return
					}
					if flusher != nil {
						flusher.Flush()
					}
					select {
					case <-r.Context().Done():
						return
					case <-time.After(20 * time.Millisecond):
					}
				}
				return
			}
			http.Redirect(w, r, cdn.URL+"/video.mp4", http.StatusFound)
		case r.URL.Path == "/Sessions/Playing", r.URL.Path == "/Sessions/Playing/Progress":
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

	var repMu sync.Mutex
	var reports []edgeKeepAliveSiteReport
	reportCh := make(chan edgeKeepAliveSiteReport, 4)
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/agent/keepalive-report" {
			var rep edgeKeepAliveSiteReport
			if err := json.NewDecoder(r.Body).Decode(&rep); err == nil {
				repMu.Lock()
				reports = append(reports, rep)
				repMu.Unlock()
				reportCh <- rep
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer master.Close()

	token := "edge-ka-token-999"
	agent := newEdgeAgent(edgeAgentConfig{
		MasterURL: master.URL,
		NodeID:    3,
		Token:     token,
	})
	agent.localKAPlayDur = 100 * time.Millisecond
	agent.localKAProgInt = 30 * time.Millisecond
	srv := httptest.NewServer(agent.handler())
	defer srv.Close()

	// 1. Trigger normal real-stream local keep-alive via /_yundu/ctrl
	sealed, err := sealEdgeCtrlEnvelope(token, edgeCtrlEnvelope{
		NodeID:    3,
		Action:    "keepalive_run",
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
		KeepAlive: &edgeCtrlKeepAlive{
			SiteID:      11,
			SiteName:    "EdgeSite",
			TargetURL:   emby.URL,
			Mode:        keepAliveModeStream,
			PlayMinutes: 10,
			MaxRateKBps: 512,
			Accounts: []edgeCtrlKeepAliveAccount{
				{AccountID: 101, AccountName: "Acc1", Username: "u9", Password: "p9", DeviceID: "dev-fixed-1"},
			},
			CallbackURL: master.URL + "/api/agent/keepalive-report",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+edgeCtrlPath, strings.NewReader(sealed))
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("keepalive_run ctrl failed: err=%v", err)
	}
	resp.Body.Close()

	select {
	case rep := <-reportCh:
		if rep.Status != "ok" || rep.SiteID != 11 || len(rep.Accounts) != 1 || rep.Accounts[0].BytesRead == 0 {
			t.Fatalf("unexpected keepalive report: %+v", rep)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for edge keepalive report")
	}
	if cdnSawAuth.Load() {
		t.Fatal("cross-host 302 leaked Emby auth headers to CDN!")
	}

	// 2. Test 0ms local real-user preemption when a playback ticket hits /_yundu/p/
	slowStream.Store(true)
	agent.localKAPlayDur = 3 * time.Second
	sealed2, _ := sealEdgeCtrlEnvelope(token, edgeCtrlEnvelope{
		NodeID:    3,
		Action:    "keepalive_run",
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
		KeepAlive: &edgeCtrlKeepAlive{
			SiteID:      11,
			SiteName:    "EdgeSite",
			TargetURL:   emby.URL,
			Mode:        keepAliveModeStream,
			PlayMinutes: 10,
			MaxRateKBps: 512,
			Accounts: []edgeCtrlKeepAliveAccount{
				{AccountID: 101, Username: "u9", Password: "p9", DeviceID: "dev-fixed-1"},
			},
			CallbackURL: master.URL + "/api/agent/keepalive-report",
		},
	})
	// Drain any leftover signal
	select {
	case <-streamStarted:
	default:
	}
	r2, _ := http.NewRequest(http.MethodPost, srv.URL+edgeCtrlPath, strings.NewReader(sealed2))
	resp2, err := http.DefaultClient.Do(r2)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("second keepalive_run failed: err=%v", err)
	}
	resp2.Body.Close()

	select {
	case <-streamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("second stream did not start")
	}

	// Simulate real user playback hitting /_yundu/p/<ticket> for site 11
	pbTicket, _ := sealEdgePlaybackTicket(token, edgePlaybackTicket{
		NodeID:    3,
		SiteID:    11,
		TargetURL: emby.URL + "/Videos/real/stream.mp4",
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
	})
	pbReq, _ := http.NewRequest(http.MethodHead, srv.URL+edgeTicketPathPrefix+pbTicket, nil)
	pbResp, err := http.DefaultClient.Do(pbReq)
	if err == nil {
		pbResp.Body.Close()
	}

	select {
	case rep := <-reportCh:
		if rep.Status != "preempted" {
			t.Fatalf("expected preempted status on local real-user playback, got %+v", rep)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for preempted report")
	}
	if stoppedCount.Load() < 2 || logoutCount.Load() < 2 {
		t.Fatalf("expected Stopped (%d) and Logout (%d) for both runs", stoppedCount.Load(), logoutCount.Load())
	}
}

func TestEdgeAgentAdaptiveHeartbeatIntervals(t *testing.T) {
	agent := newEdgeAgent(edgeAgentConfig{NodeID: 1, Token: "tok"})
	if got := agent.nextHeartbeatInterval(); got != edgeAgentHeartbeatInterval {
		t.Fatalf("default interval = %v, want %v", got, edgeAgentHeartbeatInterval)
	}
	agent.updateHeartbeatIntervals(300, 60)
	if got := agent.nextHeartbeatInterval(); got != 300*time.Second {
		t.Fatalf("idle interval = %v, want 300s", got)
	}
	agent.activeStreams.Store(1)
	if got := agent.nextHeartbeatInterval(); got != 60*time.Second {
		t.Fatalf("active interval = %v, want 60s", got)
	}
}
