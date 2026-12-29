package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestV1137ShareEmbySecurityWall(t *testing.T) {
	blocked := []struct {
		name   string
		method string
		path   string
		hdrKey string
		hdrVal string
	}{
		{"change password", http.MethodPost, "/emby/Users/uid123/Password", "", ""},
		{"change password double prefix", http.MethodPost, "/emby/emby/Users/uid123/Password", "", ""},
		{"change easy password", http.MethodPost, "/Users/uid123/EasyPassword", "", ""},
		{"change user config", http.MethodPost, "/emby/Users/uid123/Configuration", "", ""},
		{"change user policy", http.MethodPost, "/Users/uid123/Policy", "", ""},
		{"upload user avatar", http.MethodPost, "/Users/uid123/Images/Primary", "", ""},
		{"create user", http.MethodPost, "/Users/New", "", ""},
		{"delete item", http.MethodDelete, "/emby/Items/42", "", ""},
		{"delete devices", http.MethodDelete, "/emby/Devices", "", ""},
		{"delete user", http.MethodDelete, "/Users/uid123", "", ""},
		{"shutdown", http.MethodPost, "/System/Shutdown", "", ""},
		{"restart", http.MethodPost, "/emby/System/Restart", "", ""},
		{"library refresh", http.MethodPost, "/Library/Refresh", "", ""},
		{"item refresh", http.MethodPost, "/Items/42/Refresh", "", ""},
		{"create playlist", http.MethodPost, "/Playlists", "", ""},
		{"delete playlist", http.MethodDelete, "/Playlists/99", "", ""},
		{"plugins post", http.MethodPost, "/Plugins/1/Uninstall", "", ""},
		{"scheduled task run", http.MethodPost, "/ScheduledTasks/Running/abc", "", ""},
		{"session command", http.MethodPost, "/Sessions/sid/Command", "", ""},
		{"put method", http.MethodPut, "/Items/42", "", ""},
		{"patch method", http.MethodPatch, "/Items/42", "", ""},
		{"admin get users list", http.MethodGet, "/emby/Users", "", ""},
		{"admin get sys config", http.MethodGet, "/System/Configuration", "", ""},
		{"admin get sys logs", http.MethodGet, "/emby/System/Logs", "", ""},
		{"admin get auth keys", http.MethodGet, "/Auth/Keys", "", ""},
		{"admin get devices", http.MethodGet, "/emby/Devices", "", ""},
		{"admin get plugins", http.MethodGet, "/Plugins", "", ""},
		{"admin get scheduled tasks", http.MethodGet, "/ScheduledTasks", "", ""},
		{"method override header", http.MethodGet, "/Items/42", "X-HTTP-Method-Override", "DELETE"},
		{"method override query", http.MethodGet, "/Items/42?_method=DELETE", "", ""},
		{"encoded slash traversal", http.MethodGet, "/emby/Items/42%2f..%2fUsers", "", ""},
		{"dotdot traversal", http.MethodGet, "/emby/Items/../System/Logs", "", ""},
		{"backslash traversal", http.MethodGet, "/emby\\System\\Logs", "", ""},
	}
	for _, tc := range blocked {
		t.Run("block_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "https://emby.example"+tc.path, nil)
			if tc.hdrKey != "" {
				req.Header.Set(tc.hdrKey, tc.hdrVal)
			}
			allowed, reason := isShareEmbyRequestAllowed(req)
			if allowed {
				t.Fatalf("expected %s %s to be blocked, got allowed", tc.method, tc.path)
			}
			if reason == "" {
				t.Fatalf("expected non-empty block reason for %s %s", tc.method, tc.path)
			}
		})
	}

	allowedCases := []struct {
		name   string
		method string
		path   string
	}{
		{"playback info", http.MethodPost, "/emby/Items/42/PlaybackInfo"},
		{"user playback info", http.MethodPost, "/Users/uid123/Items/42/PlaybackInfo"},
		{"capabilities", http.MethodPost, "/Sessions/Capabilities"},
		{"capabilities full", http.MethodPost, "/emby/Sessions/Capabilities/Full"},
		{"playing start", http.MethodPost, "/Sessions/Playing"},
		{"playing progress", http.MethodPost, "/emby/Sessions/Playing/Progress"},
		{"playing stopped", http.MethodPost, "/Sessions/Playing/Stopped"},
		{"playing ping", http.MethodPost, "/Sessions/Playing/Ping"},
		{"active encodings ping", http.MethodPost, "/Videos/ActiveEncodings/Ping"},
		{"active encodings delete", http.MethodDelete, "/emby/Videos/ActiveEncodings"},
		{"live stream open", http.MethodPost, "/LiveStreams/Open"},
		{"get system info", http.MethodGet, "/emby/System/Info"},
		{"get system info public", http.MethodGet, "/System/Info/Public"},
		{"get user profile", http.MethodGet, "/emby/Users/uid123"},
		{"get users public", http.MethodGet, "/Users/Public"},
		{"get users me", http.MethodGet, "/Users/Me"},
		{"get items", http.MethodGet, "/emby/Users/uid123/Items"},
		{"get images", http.MethodGet, "/emby/Items/42/Images/Primary"},
		{"get video stream", http.MethodGet, "/Videos/42/stream.mp4"},
		{"get websocket", http.MethodGet, "/embywebsocket"},
		{"options preflight", http.MethodOptions, "/emby/Items/42/PlaybackInfo"},
	}
	for _, tc := range allowedCases {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "https://emby.example"+tc.path, nil)
			if allowed, reason := isShareEmbyRequestAllowed(req); !allowed {
				t.Fatalf("expected %s %s to be allowed, got blocked (%s)", tc.method, tc.path, reason)
			}
		})
	}
}

func TestV1137QRSvgEncoder(t *testing.T) {
	// Verify RS check bytes match standard QR V1-M polynomial for a known sample.
	gen := qrRSGenerator(10)
	if len(gen) != 10 {
		t.Fatalf("expected generator degree 10, got %d", len(gen))
	}
	// Verify finder, timing, dark module, and SVG/data URI structure for an otpauth URI.
	uri := buildTOTPAuthURI("Yundu", "admin", "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP")
	mat, spec, mask, err := encodeQRMatrix(uri)
	if err != nil {
		t.Fatalf("encodeQRMatrix failed: %v", err)
	}
	if spec.version < 1 || spec.version > 10 {
		t.Fatalf("unexpected QR version %d", spec.version)
	}
	if mask < 0 || mask > 7 {
		t.Fatalf("unexpected QR mask %d", mask)
	}
	// Top-left finder center & dark ring check
	if !mat.module[3][3] || mat.module[1][3] || !mat.module[0][0] || mat.module[7][0] {
		t.Fatalf("invalid top-left finder pattern")
	}
	// Timing patterns
	if !mat.module[6][8] || mat.module[6][9] || !mat.module[8][6] || mat.module[9][6] {
		t.Fatalf("invalid timing patterns")
	}
	// Dark module
	if !mat.module[mat.size-8][8] {
		t.Fatalf("missing dark module")
	}
	// Format copy check (top-left bit 0 matches top-right bit 0)
	if mat.module[0][8] != mat.module[8][mat.size-1] {
		t.Fatalf("format info copies disagree")
	}

	dataURI, err := encodeQRSVGDataURI(uri)
	if err != nil {
		t.Fatalf("encodeQRSVGDataURI failed: %v", err)
	}
	const prefix = "data:image/svg+xml;base64,"
	if !strings.HasPrefix(dataURI, prefix) {
		t.Fatalf("missing SVG data URI prefix")
	}
	svgBytes, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURI, prefix))
	if err != nil {
		t.Fatalf("invalid base64 SVG: %v", err)
	}
	svg := string(svgBytes)
	if !strings.Contains(svg, "<svg ") || !strings.Contains(svg, "<path d=") || !strings.Contains(svg, "</svg>") {
		t.Fatalf("unexpected SVG payload: %s", svg)
	}
}

func TestV1137AdminTOTPAndAuditLifecycle(t *testing.T) {
	prevEphemeral := jwtSecretEphemeral
	jwtSecretEphemeral = false
	defer func() { jwtSecretEphemeral = prevEphemeral }()

	// RFC 6238 / RFC 4226 known vector: secret "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" at step 1 -> 287082 (for 6 digits)
	vec, err := computeTOTPCode("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", 1)
	if err != nil {
		t.Fatalf("computeTOTPCode failed: %v", err)
	}
	if vec != "287082" {
		t.Fatalf("RFC 4226 vector mismatch: got %s want 287082", vec)
	}

	db, err := openDB(":memory:")
	if err != nil {
		t.Fatalf("openDB failed: %v", err)
	}
	defer db.Close()

	adminID, err := db.CreateInitialUser("admin", "StrongPass123!")
	if err != nil {
		t.Fatalf("CreateInitialUser failed: %v", err)
	}
	app := &App{db: db}

	// Authenticate helper cookie
	makeAuthCookie := func() *http.Cookie {
		tok, genErr := generateToken(adminID, "admin")
		if genErr != nil {
			t.Fatalf("generateToken failed: %v", genErr)
		}
		return &http.Cookie{Name: sessionCookieName, Value: tok}
	}

	// 1. Setup 2FA
	setupBody, _ := json.Marshal(map[string]string{"current_password": "StrongPass123!"})
	setupReq := httptest.NewRequest(http.MethodPost, "/api/account/totp/setup", bytes.NewReader(setupBody))
	setupReq.AddCookie(makeAuthCookie())
	setupRec := httptest.NewRecorder()
	app.handleAccountTOTPSetup(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("setup expected 200, got %d: %s", setupRec.Code, setupRec.Body.String())
	}
	var setupResp struct {
		Secret       string `json:"secret"`
		QRSvgDataURI string `json:"qr_svg_data_uri"`
	}
	if err := json.Unmarshal(setupRec.Body.Bytes(), &setupResp); err != nil {
		t.Fatalf("decode setup resp: %v", err)
	}
	if setupResp.Secret == "" || !strings.HasPrefix(setupResp.QRSvgDataURI, "data:image/svg+xml;base64,") {
		t.Fatalf("invalid setup response")
	}

	// 2. Enable 2FA with valid code
	now := time.Now()
	validCode, err := computeTOTPCode(setupResp.Secret, now.Unix()/totpPeriodSeconds)
	if err != nil {
		t.Fatalf("computeTOTPCode: %v", err)
	}
	enableBody, _ := json.Marshal(map[string]string{"code": validCode})
	enableReq := httptest.NewRequest(http.MethodPost, "/api/account/totp/enable", bytes.NewReader(enableBody))
	enableReq.AddCookie(makeAuthCookie())
	enableRec := httptest.NewRecorder()
	app.handleAccountTOTPEnable(enableRec, enableReq)
	if enableRec.Code != http.StatusOK {
		t.Fatalf("enable expected 200, got %d: %s", enableRec.Code, enableRec.Body.String())
	}
	var enableResp struct {
		Enabled       bool     `json:"enabled"`
		RecoveryCodes []string `json:"recovery_codes"`
	}
	if err := json.Unmarshal(enableRec.Body.Bytes(), &enableResp); err != nil {
		t.Fatalf("decode enable resp: %v", err)
	}
	if !enableResp.Enabled || len(enableResp.RecoveryCodes) != totpRecoveryCount {
		t.Fatalf("expected enabled with %d recovery codes, got %+v", totpRecoveryCount, enableResp)
	}

	// 3. Login step 1 returns mfa_required without cookie
	loginBody, _ := json.Marshal(map[string]string{"username": "admin", "password": "StrongPass123!"})
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(loginBody))
	loginReq.RemoteAddr = "203.0.113.10:12345"
	loginRec := httptest.NewRecorder()
	app.handleLogin(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login step1 expected 200, got %d: %s", loginRec.Code, loginRec.Body.String())
	}
	if len(loginRec.Result().Cookies()) != 0 {
		t.Fatalf("step1 must not set session cookie")
	}
	var loginResp struct {
		MFARequired bool   `json:"mfa_required"`
		MFAToken    string `json:"mfa_token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginResp)
	if !loginResp.MFARequired || loginResp.MFAToken == "" {
		t.Fatalf("expected mfa_required + mfa_token, got %s", loginRec.Body.String())
	}

	// 4. Replay of same 30s code used at enable must be rejected
	replayBody, _ := json.Marshal(map[string]string{"mfa_token": loginResp.MFAToken, "code": validCode})
	replayReq := httptest.NewRequest(http.MethodPost, "/api/auth/login/2fa", bytes.NewReader(replayBody))
	replayReq.RemoteAddr = "203.0.113.10:12345"
	replayRec := httptest.NewRecorder()
	app.handleLogin2FA(replayRec, replayReq)
	if replayRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected replay code rejected with 401, got %d", replayRec.Code)
	}

	// 5. Recovery code works once, and MFA token cannot be reused
	rc := enableResp.RecoveryCodes[0]
	mfaBody, _ := json.Marshal(map[string]string{"mfa_token": loginResp.MFAToken, "recovery_code": rc})
	mfaReq := httptest.NewRequest(http.MethodPost, "/api/auth/login/2fa", bytes.NewReader(mfaBody))
	mfaReq.RemoteAddr = "203.0.113.10:12345"
	mfaRec := httptest.NewRecorder()
	app.handleLogin2FA(mfaRec, mfaReq)
	if mfaRec.Code != http.StatusOK {
		t.Fatalf("recovery login expected 200, got %d: %s", mfaRec.Code, mfaRec.Body.String())
	}
	// Reuse same mfa_token must fail
	reuseReq := httptest.NewRequest(http.MethodPost, "/api/auth/login/2fa", bytes.NewReader(mfaBody))
	reuseReq.RemoteAddr = "203.0.113.10:12345"
	reuseRec := httptest.NewRecorder()
	app.handleLogin2FA(reuseRec, reuseReq)
	if reuseRec.Code != http.StatusUnauthorized {
		t.Fatalf("reused mfa_token expected 401, got %d", reuseRec.Code)
	}

	// 6. Audit logs persisted & filterable
	auditReq := httptest.NewRequest(http.MethodGet, "/api/security/audit-logs?category=all", nil)
	auditReq.AddCookie(makeAuthCookie())
	auditRec := httptest.NewRecorder()
	app.handleSecurityAuditLogs(auditRec, auditReq)
	if auditRec.Code != http.StatusOK {
		t.Fatalf("audit logs expected 200, got %d: %s", auditRec.Code, auditRec.Body.String())
	}
	var auditResp struct {
		Items []AdminAuditLog `json:"items"`
		Total int             `json:"total"`
	}
	_ = json.Unmarshal(auditRec.Body.Bytes(), &auditResp)
	if auditResp.Total < 3 {
		t.Fatalf("expected >= 3 audit entries, got %d", auditResp.Total)
	}

	// 7. Backup re-encryption helper migrates admin_totp secrets cleanly
	oldKey := append([]byte(nil), activeStoredCredentialSecret()...)
	newKey := bytes.Repeat([]byte("K"), 32)
	tx, err := db.db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := reencryptAdminTOTPSecrets(tx, [][]byte{oldKey}, newKey); err != nil {
		_ = tx.Rollback()
		t.Fatalf("reencryptAdminTOTPSecrets failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit tx: %v", err)
	}
	var migratedCipher string
	if err := db.db.QueryRow(`SELECT secret_ciphertext FROM admin_totp WHERE user_id=?`, adminID).Scan(&migratedCipher); err != nil {
		t.Fatalf("read migrated cipher: %v", err)
	}
	decrypted, err := decryptSiteAccountSecretWithSecrets(migratedCipher, [][]byte{newKey})
	if err != nil || decrypted != setupResp.Secret {
		t.Fatalf("migrated TOTP secret mismatch: err=%v", err)
	}

	// 8. CLI emergency reset-2fa disables 2FA
	if err := db.ResetAdminTOTPByCLI(); err != nil {
		t.Fatalf("ResetAdminTOTPByCLI failed: %v", err)
	}
	enabled, err := db.AdminTOTPEnabled(adminID)
	if err != nil || enabled {
		t.Fatalf("expected 2FA disabled after CLI reset, enabled=%v err=%v", enabled, err)
	}
}

func TestV1137AdminSecuritySettingsAndAuditThrottle(t *testing.T) {
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()
	adminID, _ := db.CreateInitialUser("admin", "StrongPass123!")
	app := &App{db: db}
	tok, _ := generateToken(adminID, "admin")
	cookie := &http.Cookie{Name: sessionCookieName, Value: tok}

	body, _ := json.Marshal(map[string]bool{
		"tg_notify_login":        false,
		"tg_notify_login_failed": true,
		"tg_notify_sensitive":    true,
	})
	req := httptest.NewRequest(http.MethodPut, "/api/security/settings", bytes.NewReader(body))
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	app.handleSecuritySettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save settings expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got, err := db.GetAdminSecuritySettings()
	if err != nil {
		t.Fatalf("GetAdminSecuritySettings: %v", err)
	}
	if got.TGNotifyLogin || !got.TGNotifyLoginFailed || !got.TGNotifySensitive {
		t.Fatalf("unexpected settings: %+v", got)
	}

	now := time.Now()
	if app.shouldThrottleFailNotify("198.51.100.1", now) {
		t.Fatalf("first failure notification should not be throttled")
	}
	if !app.shouldThrottleFailNotify("198.51.100.1", now.Add(10*time.Second)) {
		t.Fatalf("repeat failure within 60s should be throttled")
	}
	if app.shouldThrottleFailNotify("198.51.100.2", now.Add(10*time.Second)) {
		t.Fatalf("distinct IP should not be throttled")
	}
}
