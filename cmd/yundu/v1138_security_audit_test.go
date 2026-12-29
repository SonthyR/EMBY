package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestV1138MFATokenTypeConfusionAndLogoutRevoke(t *testing.T) {
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	adminID, err := db.CreateInitialUser("admin", "StrongPass123!")
	if err != nil {
		t.Fatalf("CreateInitialUser: %v", err)
	}
	// C1: mfa_token must NEVER validate as a regular admin session cookie.
	mfaToken, err := generateMFAChallengeToken(adminID, "admin", "203.0.113.9")
	if err != nil {
		t.Fatalf("generateMFAChallengeToken: %v", err)
	}
	if _, _, err := validateToken(mfaToken); err == nil {
		t.Fatalf("mfa_token MUST be rejected by validateToken")
	}
	// Regular token still validates, and handleLogout revokes it server-side immediately.
	sessToken, err := generateToken(adminID, "admin")
	if err != nil {
		t.Fatalf("generateToken: %v", err)
	}
	app := &App{db: db}
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	logoutReq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessToken})
	logoutRec := httptest.NewRecorder()
	app.handleLogout(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout expected 200, got %d", logoutRec.Code)
	}
	if _, _, err := validateToken(sessToken); err == nil {
		t.Fatalf("logged-out session token MUST be rejected server-side")
	}
	items, total, err := db.ListAdminAuditLogs("auth", "", "", 20, 0)
	if err != nil || total == 0 {
		t.Fatalf("expected admin_logout audit log recorded before revoke, total=%d err=%v", total, err)
	}
	if items[0].Action != "admin_logout" {
		t.Fatalf("expected latest audit action admin_logout, got %q", items[0].Action)
	}
	// H5: Ephemeral secret must reject TOTP setup with 409.
	prevEph, prevKey := jwtSecretEphemeral, meridianSecretKeyConfigured
	jwtSecretEphemeral, meridianSecretKeyConfigured = true, false
	defer func() { jwtSecretEphemeral, meridianSecretKeyConfigured = prevEph, prevKey }()
	invalidateAllSessions()
	tok2, _ := generateToken(adminID, "admin")
	totpReq := httptest.NewRequest(http.MethodPost, "/api/account/totp/setup", bytes.NewReader([]byte(`{"current_password":"StrongPass123!"}`)))
	totpReq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok2})
	totpRec := httptest.NewRecorder()
	app.handleAccountTOTPSetup(totpRec, totpReq)
	if totpRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on ephemeral secret TOTP setup, got %d: %s", totpRec.Code, totpRec.Body.String())
	}
}

func TestV1138ShareTokenParserCrossSiteAndGuardHardening(t *testing.T) {
	// C2: Duplicate X-Emby-Token and unquoted Authorization token must be extracted.
	req1 := httptest.NewRequest(http.MethodPost, "https://emby.example/emby/Users/uid/Password", nil)
	req1.Header.Add("X-Emby-Token", "")
	req1.Header.Add("X-Emby-Token", "secret-dup-tok")
	toks := embyRequestTokens(req1)
	foundDup := false
	for _, tok := range toks {
		if tok == "secret-dup-tok" {
			foundDup = true
		}
	}
	if !foundDup {
		t.Fatalf("embyRequestTokens missed second X-Emby-Token header: %v", toks)
	}

	req2 := httptest.NewRequest(http.MethodPost, "https://emby.example/emby/Users/uid/Password", nil)
	req2.Header.Set("Authorization", `MediaBrowser Client="a\"b", Token=unquoted-tok-123,`)
	toks2 := embyRequestTokens(req2)
	foundUnq := false
	for _, tok := range toks2 {
		if tok == "unquoted-tok-123" {
			foundUnq = true
		}
	}
	if !foundUnq {
		t.Fatalf("embyRequestTokens missed unquoted/escaped Token: %v", toks2)
	}

	// H2: Double slash & /Items/{id}/File download bypass blocked.
	if got := normalizeEmbyRelativePath("/emby//Items/123/Download"); got != "/items/123/download" {
		t.Fatalf("normalizeEmbyRelativePath=%q, want /items/123/download", got)
	}
	dlReq := httptest.NewRequest(http.MethodGet, "https://emby.example/emby//Items/123/Download", nil)
	if !isEmbyDownloadRequest(dlReq) {
		t.Fatalf("expected double-slash download request to be blocked")
	}
	fileReq := httptest.NewRequest(http.MethodGet, "https://emby.example/emby/Items/123/File", nil)
	if !isEmbyDownloadRequest(fileReq) {
		t.Fatalf("expected /Items/123/File download request to be blocked")
	}

	// H3: Repeated /emby/emby/, admin read paths, and cross-device DELETE activeencodings blocked.
	for _, p := range []string{"/emby/emby/System/Info", "/Users/Query", "/Sessions", "/Library/VirtualFolders"} {
		r := httptest.NewRequest(http.MethodGet, "https://emby.example"+p, nil)
		if allowed, _ := isShareEmbyRequestAllowed(r); allowed {
			t.Fatalf("expected %s to be blocked", p)
		}
	}
	delOther := httptest.NewRequest(http.MethodDelete, "https://emby.example/Videos/ActiveEncodings?DeviceId=other-dev", nil)
	if allowed, _ := isShareEmbyRequestAllowedForDevice(delOther, "my-dev"); allowed {
		t.Fatalf("expected cross-device DELETE ActiveEncodings to be blocked")
	}
	delOwn := httptest.NewRequest(http.MethodDelete, "https://emby.example/Videos/ActiveEncodings?DeviceId=my-dev", nil)
	if allowed, reason := isShareEmbyRequestAllowedForDevice(delOwn, "my-dev"); !allowed {
		t.Fatalf("expected same-device DELETE ActiveEncodings allowed, got %s", reason)
	}

	// C3 & C4: Diverged upstreamToken & cross-site replay rejected with 401.
	rt := &shareUserRuntime{
		sessions: map[string]shareSessionEntry{
			shareTokenHash("client-a"): {
				userID:        1,
				siteID:        10,
				clientToken:   "client-a",
				upstreamToken: "upstream-secret-a",
			},
		},
		upstreamTokens: map[string]string{
			shareTokenHash("upstream-secret-a"): shareTokenHash("client-a"),
		},
		revoked: map[string]int64{
			shareTokenHash("revoked-on-site-10"): 10,
		},
		users: map[int64]*shareUserState{
			1: {id: 1, enabled: true, sites: map[int64]int64{10: 0}},
		},
		lastSeen:      map[string]time.Time{},
		dirtyClientIP: map[string]string{},
		activity:      map[string]*shareSessionActivity{},
	}
	siteB := Site{ID: 20, Name: "SiteB"}
	for _, tok := range []string{"client-a", "upstream-secret-a", "revoked-on-site-10"} {
		r := httptest.NewRequest(http.MethodGet, "https://emby.example/emby/Items", nil)
		r.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		_, _, _, _, _, handled := rt.intercept(rec, r, siteB, "198.51.100.5")
		if !handled || rec.Code != http.StatusUnauthorized {
			t.Fatalf("token %q on SiteB: expected handled=true status=401, got handled=%v status=%d", tok, handled, rec.Code)
		}
	}
}

func TestV1138AssetCacheMultiHeaderAndQRLongCJK(t *testing.T) {
	// H1: Multi-header Cache-Control: private must NOT be considered public or cacheable.
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
	}
	resp.Header.Add("Content-Type", "image/jpeg")
	resp.Header.Add("Cache-Control", "public, max-age=3600")
	resp.Header.Add("Cache-Control", "private, no-store")
	if assetCacheHasPublicDirective(strings.Join(resp.Header.Values("Cache-Control"), ",")) {
		t.Fatalf("multi-header private Cache-Control must not be treated as public")
	}
	if assetCacheResponseEligible(resp, []byte("jpegbytes")) {
		t.Fatalf("multi-header private Cache-Control must not be cache-eligible")
	}

	// H5/QR: 20-character CJK username (60 UTF-8 bytes -> 180 escaped bytes + 108 boilerplate = 288B) fits in V14.
	cjkName := "超级管理员测试账户名称一二三四五六七八九"
	uri := buildTOTPAuthURI("Yundu", cjkName, "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP")
	dataURI, err := encodeQRSVGDataURI(uri)
	if err != nil {
		t.Fatalf("encodeQRSVGDataURI failed for long CJK username (%d bytes URI): %v", len(uri), err)
	}
	if !strings.HasPrefix(dataURI, "data:image/svg+xml;base64,") {
		t.Fatalf("invalid QR data URI for long CJK username")
	}
}

func TestV1138CLIUsageCompatibilityAndAuditEscape(t *testing.T) {
	var out bytes.Buffer
	err := runAdminCommand([]string{}, bytes.NewReader(nil), &out)
	if err == nil || !strings.Contains(err.Error(), "usage: meridian admin reset-password") {
		t.Fatalf("unexpected CLI usage error: %v", err)
	}

	db, err := openDB(":memory:")
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()
	_ = db.InsertAdminAuditLog(AdminAuditLog{Actor: "admin", Action: "site_created", Category: "site", Target: "Demo_Site", Detail: "ok", Status: "success"})
	_ = db.InsertAdminAuditLog(AdminAuditLog{Actor: "admin", Action: "site_created", Category: "site", Target: "DemoXSite", Detail: "ok", Status: "success"})
	items, total, err := db.ListAdminAuditLogs("site", "all", "Demo_Site", 50, 0)
	if err != nil {
		t.Fatalf("ListAdminAuditLogs: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].Target != "Demo_Site" {
		t.Fatalf("LIKE wildcard '_' was not escaped properly: total=%d items=%+v", total, items)
	}

	// Verify audit endpoint clamps returned limit.
	adminID, _ := db.CreateInitialUser("admin", "StrongPass123!")
	app := &App{db: db}
	tok, _ := generateToken(adminID, "admin")
	req := httptest.NewRequest(http.MethodGet, "/api/security/audit-logs?limit=99999", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	rec := httptest.NewRecorder()
	app.handleSecurityAuditLogs(rec, req)
	var payload struct {
		Limit int `json:"limit"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload.Limit != 200 {
		t.Fatalf("expected clamped limit 200, got %d", payload.Limit)
	}
}

func TestV1138SeriesManualMarkAndCrossServerSeason(t *testing.T) {
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()
	resUser, err := db.db.Exec(`INSERT INTO share_users (username, password_hash, enabled, isolate_watch_history) VALUES ('viewer', 'hash', 1, 1)`)
	if err != nil {
		t.Fatalf("insert share user: %v", err)
	}
	userID, _ := resUser.LastInsertId()
	siteA, err := db.CreateSiteRecord(Site{Name: "SiteA", ListenPort: 19301, TargetURL: "https://a.example", Enabled: true})
	if err != nil {
		t.Fatalf("CreateSiteRecord A: %v", err)
	}
	siteB, err := db.CreateSiteRecord(Site{Name: "SiteB", ListenPort: 19302, TargetURL: "https://b.example", Enabled: true})
	if err != nil {
		t.Fatalf("CreateSiteRecord B: %v", err)
	}

	// Watch S1E1 on Site A and S1E2 on Site B
	now := time.Now().UnixMilli()
	_, err = db.db.Exec(`INSERT INTO share_watch_history (share_user_id, media_key, series_key, site_id, site_name, item_id, item_type, title, series_id, series_name, season_number, episode_number, series_tmdb_id, played, play_count, last_played_at_ms)
		VALUES (?, 'ep:tmdb:1001:s1e1', 'series:tmdb:1001', ?, 'SiteA', 'ep1', 'Episode', 'Ep 1', 'sA', 'MyShow', 1, 1, '1001', 1, 1, ?)`, userID, siteA.ID, now)
	if err != nil {
		t.Fatalf("insert ep1: %v", err)
	}
	_, err = db.db.Exec(`INSERT INTO share_watch_history (share_user_id, media_key, series_key, site_id, site_name, item_id, item_type, title, series_id, series_name, season_number, episode_number, series_tmdb_id, played, play_count, last_played_at_ms)
		VALUES (?, 'ep:tmdb:1001:s1e2', 'series:tmdb:1001', ?, 'SiteB', 'ep2', 'Episode', 'Ep 2', 'sB', 'MyShow', 1, 2, '1001', 1, 1, ?)`, userID, siteB.ID, now+1000)
	if err != nil {
		t.Fatalf("insert ep2: %v", err)
	}
	// Map series:tmdb:1001 -> sA on Site A
	if _, err := db.db.Exec(`INSERT INTO share_watch_site_map (site_id, media_key, item_id) VALUES (?, 'series:tmdb:1001', 'sA')`, siteA.ID); err != nil {
		t.Fatalf("insert site map: %v", err)
	}

	idx, err := db.loadUserWatchIndexForSite(userID, siteA.ID)
	if err != nil {
		t.Fatalf("loadUserWatchIndexForSite: %v", err)
	}
	seasonItem := map[string]any{
		"Id":                 "sea1",
		"Type":               "Season",
		"SeriesId":           "sA",
		"SeriesName":         "MyShow",
		"IndexNumber":        float64(1),
		"RecursiveItemCount": float64(10),
		"UserData":           map[string]any{"UnplayedItemCount": float64(9)},
	}
	applyIsolatedUserDataToItem(seasonItem, idx, nil)
	ud := seasonItem["UserData"].(map[string]any)
	if got := ud["UnplayedItemCount"]; got != 8 {
		t.Fatalf("cross-server season UnplayedItemCount=%v, want 8", got)
	}

	// Manually mark Series sA as played -> must force UnplayedItemCount=0 instead of leaking upstream count.
	_, err = db.setShareWatchHistoryPlayed(userID, siteA.ID, "SiteA", "sA", true, now+2000)
	if err != nil {
		t.Fatalf("setShareWatchHistoryPlayed: %v", err)
	}
	idx2, err := db.loadUserWatchIndexForSite(userID, siteA.ID)
	if err != nil {
		t.Fatalf("loadUserWatchIndexForSite2: %v", err)
	}
	seriesItem := map[string]any{
		"Id":                 "sA",
		"Type":               "Series",
		"Name":               "MyShow",
		"RecursiveItemCount": float64(10),
		"UserData":           map[string]any{"UnplayedItemCount": float64(7), "Played": false},
	}
	applyIsolatedUserDataToItem(seriesItem, idx2, nil)
	sud := seriesItem["UserData"].(map[string]any)
	if sud["Played"] != true || sud["UnplayedItemCount"] != 0 {
		t.Fatalf("manually played Series leaked upstream state: %+v", sud)
	}
}
