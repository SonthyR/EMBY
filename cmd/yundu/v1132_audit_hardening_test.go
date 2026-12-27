package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestV1132AutoTLSListenerSilentClientDoesNotBlockParallelAccept(t *testing.T) {
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln := &autoTLSListener{
		Listener: rawLn,
		getCert:  nil, // plain HTTP path, still peeks first byte asynchronously
	}
	defer ln.Close()

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("fast-ok"))
		}),
	}
	defer srv.Close()
	go func() { _ = srv.Serve(ln) }()

	// Open a silent client that sends zero bytes (previously blocked Accept() for 5s).
	silent, err := net.DialTimeout("tcp", rawLn.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial silent: %v", err)
	}
	defer silent.Close()

	// Immediately issue a real HTTP request and ensure it finishes well under 1.5s.
	start := time.Now()
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + rawLn.Addr().String() + "/ping")
	if err != nil {
		t.Fatalf("parallel HTTP request blocked or failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "fast-ok" {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("silent connection stalled parallel accept: elapsed=%v", elapsed)
	}
}

func TestV1132ResolveAgentTicketURLBlocksTraversalAndQueryInjection(t *testing.T) {
	// 1. Single-file stream ticket must ignore client query injection and reject traversal.
	baseStream := "https://origin.example.com/Videos/42/stream.mp4?Static=true&api_key=sealed"
	u, err := resolveAgentTicketURL(baseStream, "movie.mp4", "api_key=attacker&evil=1")
	if err != nil {
		t.Fatalf("expected cosmetic filename suffix allowed, got error: %v", err)
	}
	if u.String() != baseStream {
		t.Fatalf("single-file ticket mutated URL: got %q want %q", u.String(), baseStream)
	}
	for _, badSub := range []string{"../secret", "/etc/passwd", "//evil.com/a", `a\b`, "a/b.mp4", "%2e%2e/x"} {
		if _, err := resolveAgentTicketURL(baseStream, badSub, ""); err == nil {
			t.Fatalf("expected error for single-file subPath %q, got nil", badSub)
		}
	}

	// 2. Manifest ticket allows relative segment inside same directory, blocks parent escape.
	baseHLS := "https://origin.example.com/Videos/42/live/master.m3u8?PlaySessionId=abc"
	segURL, err := resolveAgentTicketURL(baseHLS, "seg001.ts", "")
	if err != nil {
		t.Fatalf("expected manifest relative segment allowed, got: %v", err)
	}
	if segURL.Host != "origin.example.com" || segURL.Path != "/Videos/42/live/seg001.ts" {
		t.Fatalf("unexpected manifest segment URL: %q", segURL.String())
	}
	for _, badSub := range []string{"../other/seg.ts", "../../Users/Me", "//evil.com/seg.ts", "/Videos/99/seg.ts", "%2e%2e%2fsecret"} {
		if _, err := resolveAgentTicketURL(baseHLS, badSub, ""); err == nil {
			t.Fatalf("expected error for manifest subPath %q, got nil", badSub)
		}
	}
}

func TestV1132ShareSessionCookieStrippedFromUpstreamAndSetCookie(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://panel.example.com/Users/Me", nil)
	req.Header.Set("Cookie", "meridian_session=admin-tok; yundu_share_session=share-tok; emby_pref=dark")

	out := req.Header.Clone()
	prepareUpstreamHeadersWithClientIPMode(out, req, UAHeaderPolicy{}, "both", nil)
	gotCookie := out.Get("Cookie")
	if strings.Contains(gotCookie, "meridian_session") || strings.Contains(gotCookie, "yundu_share_session") {
		t.Fatalf("panel/share session cookies leaked to upstream: %q", gotCookie)
	}
	if !strings.Contains(gotCookie, "emby_pref=dark") {
		t.Fatalf("non-panel cookie unexpectedly dropped: %q", gotCookie)
	}

	respHdr := make(http.Header)
	respHdr.Add("Set-Cookie", "meridian_session=spoof; Path=/")
	respHdr.Add("Set-Cookie", "yundu_share_session=spoof; Path=/")
	respHdr.Add("Set-Cookie", "emby_lang=zh; Path=/")
	stripPanelSessionSetCookies(respHdr)
	gotSet := respHdr.Values("Set-Cookie")
	if len(gotSet) != 1 || !strings.HasPrefix(gotSet[0], "emby_lang=zh") {
		t.Fatalf("unexpected Set-Cookie after strip: %v", gotSet)
	}
}

func TestV1132UpstreamFailoverBackupSuccessPreservesPrimaryProbeCooldown(t *testing.T) {
	st := newUpstreamFailoverState()
	primary, _ := url.Parse("https://primary.example.com")
	backup, _ := url.Parse("https://backup.example.com")
	targets := []*url.URL{primary, backup}
	primaryKey := upstreamTargetKey(primary)

	now := time.Now()
	st.markFailure(primary, now)
	st.markSuccessForPrimary(backup, primaryKey, now.Add(time.Second))

	// Primary cooldown expires at now+30s; first request at now+31s probes primary
	// and pushes primaryProbeAt to now+61s.
	probeAt := now.Add(failoverCooldown + time.Second)
	order1 := st.ordered(targets, probeAt)
	if order1[0].Host != "primary.example.com" {
		t.Fatalf("expected recovery probe on primary, got %s", order1[0].Host)
	}

	// Concurrent request succeeding on backup must NOT clear primaryProbeAt!
	st.markSuccessForPrimary(backup, primaryKey, probeAt.Add(100*time.Millisecond))

	order2 := st.ordered(targets, probeAt.Add(200*time.Millisecond))
	if order2[0].Host != "backup.example.com" {
		t.Fatalf("backup success wiped primaryProbeAt and caused primary stampede: got %s", order2[0].Host)
	}
}

func TestV1132HomeMetadataCacheGzipQZeroAndCORS(t *testing.T) {
	reqZero := httptest.NewRequest(http.MethodGet, "https://emby.example.com/Users/u1/Views", nil)
	reqZero.Header.Set("Accept-Encoding", "gzip;q=0, deflate")
	if homeMetadataAcceptsGzip(reqZero) {
		t.Fatalf("expected gzip;q=0 to be rejected")
	}
	reqOK := httptest.NewRequest(http.MethodGet, "https://emby.example.com/Users/u1/Views", nil)
	reqOK.Header.Set("Accept-Encoding", "br, gzip;q=0.8")
	if !homeMetadataAcceptsGzip(reqOK) {
		t.Fatalf("expected gzip;q=0.8 to be accepted")
	}

	cache := newHomeMetadataCache(1<<20, 64)
	reqA := httptest.NewRequest(http.MethodGet, "https://emby.example.com/Users/u1/Views", nil)
	reqA.Header.Set("Origin", "https://app-a.example.com")
	reqB := httptest.NewRequest(http.MethodGet, "https://emby.example.com/Users/u1/Views", nil)
	reqB.Header.Set("Origin", "https://app-b.example.com")

	keyA := buildHomeMetadataCacheKey(1, "/s1", 0, 2, "u1", "00", reqA)
	keyB := buildHomeMetadataCacheKey(1, "/s1", 0, 2, "u1", "00", reqB)
	if keyA == keyB {
		t.Fatalf("expected Origin to partition home metadata cache keys")
	}
	cache.put(homeMetadataCacheEntry{
		key:                      keyA,
		siteID:                   1,
		contentType:              "application/json",
		accessControlAllowOrigin: "https://app-a.example.com",
		vary:                     "Origin, Accept-Encoding",
		body:                     []byte(`{"Items":[]}`),
		expiresAt:                time.Now().Add(time.Minute),
	})

	entry, ok := cache.get(keyA, time.Now())
	if !ok {
		t.Fatalf("expected cache hit for origin A")
	}
	if entry.accessControlAllowOrigin != "https://app-a.example.com" || !strings.Contains(entry.vary, "Origin") {
		t.Fatalf("CORS headers lost on cache entry: allowOrigin=%q vary=%q", entry.accessControlAllowOrigin, entry.vary)
	}
}

func makeFakePNGHeader(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], 13)
	buf.Write(lenBuf[:])
	buf.WriteString("IHDR")
	buf.Write(ihdr[:])
	crc := crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr[:]...))
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc)
	buf.Write(crcBuf[:])
	return buf.Bytes()
}

func TestV1132SiteIconRejectsDecompressionBombDimensions(t *testing.T) {
	bomb := makeFakePNGHeader(10000, 10000)
	if ct, ok := detectSiteIconContentType(bomb); ok {
		t.Fatalf("expected 10000x10000 PNG bomb to be rejected, got %q", ct)
	}
	valid := makeFakePNGHeader(256, 256)
	if ct, ok := detectSiteIconContentType(valid); !ok || ct != "image/png" {
		t.Fatalf("expected 256x256 PNG to be accepted, got ok=%v ct=%q", ok, ct)
	}
}

func TestV1132ShareSelfCookieEpochShadowingAndLogoutCSRF(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSite("s1", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "passthrough", 0, 0)
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	uid, err := app.saveShareUser(0, ShareUserInput{
		Username: "alice",
		Password: "secret123",
		Sites:    []ShareUserSiteInput{{SiteID: site.ID}},
	})
	if err != nil {
		t.Fatalf("create share user: %v", err)
	}
	var hash string
	if err := app.db.db.QueryRow(`SELECT password_hash FROM share_users WHERE id=?`, uid).Scan(&hash); err != nil {
		t.Fatalf("read hash: %v", err)
	}
	validCookieVal := signShareSession(uid, hash, time.Now())

	// 1. Cookie shadowing: leading bogus cookie must NOT block valid second cookie.
	reqShadow := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	reqShadow.AddCookie(&http.Cookie{Name: shareSessionCookie, Value: "bogus.sig"})
	reqShadow.AddCookie(&http.Cookie{Name: shareSessionCookie, Value: validCookieVal})
	u, err := app.shareSessionUser(reqShadow)
	if err != nil || u == nil || u.ID != uid {
		t.Fatalf("expected shadowed valid share cookie to succeed, got user=%v err=%v", u, err)
	}

	// 2. Bumping global sessionGeneration must invalidate existing share session cookies.
	prevGen := sessionGeneration.Load()
	defer setSessionGeneration(prevGen)
	setSessionGeneration(prevGen + 1)
	if _, err := app.shareSessionUser(reqShadow); err == nil {
		t.Fatalf("expected share session cookie to be invalidated after epoch bump")
	}

	// 3. Cross-origin POST to /api/me/logout must be blocked by csrfMiddleware.
	reqCSRF := httptest.NewRequest(http.MethodPost, "http://panel.example.com/api/me/logout", nil)
	reqCSRF.Host = "panel.example.com"
	reqCSRF.Header.Set("Origin", "https://evil.example.com")
	rec := httptest.NewRecorder()
	app.csrfMiddleware(app.handleShareSelfLogout)(rec, reqCSRF)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF rejection on /api/me/logout, got %d", rec.Code)
	}
}

func TestV1132WatchHistoryUpstreamUsesRealClientIdentity(t *testing.T) {
	inReq := httptest.NewRequest(http.MethodPost, "https://panel.example.com/Sessions/Playing", nil)
	inReq.Header.Set("User-Agent", "Hills/1.7.3")
	inReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Hills", Device="Windows-PC", DeviceId="dev-real-123", Version="1.7.3"`)

	ctx := withWatchClientHeadersContext(context.Background(), inReq, shareSessionEntry{
		clientName: "FallbackClient",
		deviceName: "FallbackDevice",
		deviceID:   "fallback-id",
	})
	hdrs := shareHandoffClientHeadersFromContext(ctx)
	if hdrs.ClientName != "Hills" || hdrs.DeviceName != "Windows-PC" || hdrs.DeviceID != "dev-real-123" || hdrs.UserAgent != "Hills/1.7.3" {
		t.Fatalf("unexpected extracted watch client identity: %+v", hdrs)
	}

	// Fallback to session entry when inbound request carries no X-Emby-Authorization.
	bareReq := httptest.NewRequest(http.MethodGet, "https://panel.example.com/Users/u1/Items/Resume", nil)
	ctx2 := withWatchClientHeadersContext(context.Background(), bareReq, shareSessionEntry{
		clientName: "Infuse",
		deviceName: "AppleTV",
		deviceID:   "atv-456",
	})
	hdrs2 := shareHandoffClientHeadersFromContext(ctx2)
	if hdrs2.ClientName != "Infuse" || hdrs2.DeviceName != "AppleTV" || hdrs2.DeviceID != "atv-456" {
		t.Fatalf("expected fallback to session entry identity, got %+v", hdrs2)
	}
}
