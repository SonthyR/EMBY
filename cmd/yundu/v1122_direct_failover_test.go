package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestDirectSiteControlPlaneUsesFailoverLinesWhilePreservingDirectVideo(t *testing.T) {
	app := newTestApp(t)
	var primaryHits atomic.Int64
	var backupHits atomic.Int64

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		if r.URL.Path == "/emby/Videos/42/stream.mkv" {
			w.Header().Set("Location", "https://cdn.115.example/direct/video42.mkv")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":"primary overloaded"}`)
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ServerName":"BackupCF","Path":"`+r.URL.Path+`"}`)
	}))
	defer backup.Close()

	port := freePort(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:                "direct-failover",
		ListenPort:          port,
		IngressMode:         ingressModePort,
		TargetURL:           primary.URL,
		PrimaryLineName:     "主线路",
		FailoverTargets:     fmt.Sprintf("[%q]", backup.URL),
		PlaybackMode:        "direct",
		MainVideoStreamMode: mainVideoStreamModeDirect,
		StreamHosts:         "[]",
		UAMode:              passthroughUAMode,
		Enabled:             true,
	})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	releasePort(port)
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	t.Cleanup(func() { _ = app.pm.StopSite(site.ID) })

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	// 1. Control-plane API read hits primary (502) and automatically fails over to backup (200).
	resp, err := client.Get(baseURL + "/emby/System/Info/Public")
	if err != nil {
		t.Fatalf("GET System/Info/Public: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"ServerName":"BackupCF","Path":"/emby/System/Info/Public"}` {
		t.Fatalf("expected failover to backup on direct site, got status=%d body=%s", resp.StatusCode, string(body))
	}
	if primaryHits.Load() != 1 || backupHits.Load() != 1 {
		t.Fatalf("expected 1 primary + 1 backup hit, got primary=%d backup=%d", primaryHits.Load(), backupHits.Load())
	}

	// 2. Subsequent control-plane read goes straight to the preferred backup without waiting on primary.
	resp2, err := client.Get(baseURL + "/emby/Users/u1/Views")
	if err != nil {
		t.Fatalf("GET Views: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || string(body2) != `{"ServerName":"BackupCF","Path":"/emby/Users/u1/Views"}` {
		t.Fatalf("expected preferred backup on second call, got status=%d body=%s", resp2.StatusCode, string(body2))
	}
	if primaryHits.Load() != 1 || backupHits.Load() != 2 {
		t.Fatalf("expected primary to stay in cooldown (1) and backup=2, got primary=%d backup=%d", primaryHits.Load(), backupHits.Load())
	}

	// 3. Direct main video stream still preserves its direct 302/307 path untouched.
	vResp, err := client.Get(baseURL + "/emby/Videos/42/stream.mkv?Static=true")
	if err != nil {
		t.Fatalf("GET direct video: %v", err)
	}
	_ = vResp.Body.Close()
	if (vResp.StatusCode != http.StatusFound && vResp.StatusCode != http.StatusTemporaryRedirect) ||
		vResp.Header.Get("Location") != "https://cdn.115.example/direct/video42.mkv" {
		t.Fatalf("expected direct 302/307 to 115 CDN, got status=%d location=%q", vResp.StatusCode, vResp.Header.Get("Location"))
	}
}
