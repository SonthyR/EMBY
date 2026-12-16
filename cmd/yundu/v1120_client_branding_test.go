package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func makeTestPNGBytes(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestClientBrandingAPIAndPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "branding.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	pm := NewProxyManager(db, bytes.Repeat([]byte{0x42}, 32))
	app := &App{db: db, dbPath: dbPath, pm: pm}

	// Default config
	getRec := httptest.NewRecorder()
	app.handleClientBranding(getRec, httptest.NewRequest(http.MethodGet, "/api/client-branding", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET default status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var defCfg ClientBrandingConfig
	if err := json.Unmarshal(getRec.Body.Bytes(), &defCfg); err != nil {
		t.Fatalf("unmarshal default: %v", err)
	}
	if defCfg.Scope != clientBrandingScopeShare || defCfg.ServerName != "" || defCfg.HasIcon || defCfg.OverrideUserAvatar {
		t.Fatalf("unexpected default config: %+v", defCfg)
	}

	// Reject invalid scope & overly long server name
	badScope := httptest.NewRecorder()
	app.handleClientBranding(badScope, httptest.NewRequest(http.MethodPut, "/api/client-branding", strings.NewReader(`{"server_name":"云渡","scope":"invalid"}`)))
	if badScope.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid scope, got %d", badScope.Code)
	}
	tooLong := strings.Repeat("云", clientBrandingMaxNameRunes+1)
	badName := httptest.NewRecorder()
	app.handleClientBranding(badName, httptest.NewRequest(http.MethodPut, "/api/client-branding", strings.NewReader(fmt.Sprintf(`{"server_name":%q,"scope":"share"}`, tooLong))))
	if badName.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on oversized server name, got %d", badName.Code)
	}

	// Update settings
	putRec := httptest.NewRecorder()
	app.handleClientBranding(putRec, httptest.NewRequest(http.MethodPut, "/api/client-branding", strings.NewReader(`{"server_name":"云渡影院","scope":"all","override_user_avatar":true}`)))
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT settings status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	var updated ClientBrandingConfig
	_ = json.Unmarshal(putRec.Body.Bytes(), &updated)
	if updated.ServerName != "云渡影院" || updated.Scope != "all" || !updated.OverrideUserAvatar || updated.HasIcon {
		t.Fatalf("unexpected updated config: %+v", updated)
	}

	// Reject non-image icon upload
	badIcon := httptest.NewRecorder()
	app.handleClientBranding(badIcon, httptest.NewRequest(http.MethodPut, "/api/client-branding/icon", strings.NewReader("not-an-image")))
	if badIcon.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid image, got %d", badIcon.Code)
	}

	// Upload valid PNG icon
	pngBytes := makeTestPNGBytes(t, 16, 16, color.RGBA{R: 25, G: 130, B: 240, A: 255})
	upRec := httptest.NewRecorder()
	app.handleClientBranding(upRec, httptest.NewRequest(http.MethodPut, "/api/client-branding/icon", bytes.NewReader(pngBytes)))
	if upRec.Code != http.StatusOK {
		t.Fatalf("PUT icon status=%d body=%s", upRec.Code, upRec.Body.String())
	}
	var withIcon ClientBrandingConfig
	_ = json.Unmarshal(upRec.Body.Bytes(), &withIcon)
	if !withIcon.HasIcon || withIcon.IconHash == "" || withIcon.IconContentType != "image/png" {
		t.Fatalf("unexpected icon config: %+v", withIcon)
	}

	// Reload runtime from DB and confirm persistence
	reloaded := newClientBrandingRuntime(db)
	snap := reloaded.snapshot().config()
	if snap.ServerName != "云渡影院" || snap.Scope != "all" || !snap.OverrideUserAvatar || !snap.HasIcon || snap.IconHash != withIcon.IconHash {
		t.Fatalf("reloaded config mismatch: %+v vs %+v", snap, withIcon)
	}

	// Fetch icon binary
	iconRec := httptest.NewRecorder()
	app.handleClientBranding(iconRec, httptest.NewRequest(http.MethodGet, "/api/client-branding/icon", nil))
	if iconRec.Code != http.StatusOK || iconRec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(iconRec.Body.Bytes(), pngBytes) {
		t.Fatalf("GET icon mismatch: status=%d ct=%s len=%d", iconRec.Code, iconRec.Header().Get("Content-Type"), iconRec.Body.Len())
	}

	// Delete icon
	delRec := httptest.NewRecorder()
	app.handleClientBranding(delRec, httptest.NewRequest(http.MethodDelete, "/api/client-branding/icon", nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE icon status=%d", delRec.Code)
	}
	var afterDel ClientBrandingConfig
	_ = json.Unmarshal(delRec.Body.Bytes(), &afterDel)
	if afterDel.HasIcon || afterDel.IconHash != "" {
		t.Fatalf("expected icon cleared, got %+v", afterDel)
	}
	missingRec := httptest.NewRecorder()
	app.handleClientBranding(missingRec, httptest.NewRequest(http.MethodGet, "/api/client-branding/icon", nil))
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", missingRec.Code)
	}
}

func TestClientBrandingProxyRewriteAndDirect302Compatibility(t *testing.T) {
	upstreamIcon := makeTestPNGBytes(t, 8, 8, color.RGBA{R: 200, G: 30, B: 30, A: 255})
	customIcon := makeTestPNGBytes(t, 16, 16, color.RGBA{R: 10, G: 200, B: 120, A: 255})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.ToLower(r.URL.Path)
		switch {
		case strings.HasSuffix(p, "/system/info/public") || strings.HasSuffix(p, "/system/info"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ServerName":"Origin115Server","Id":"orig-srv-1","Version":"4.8.10"}`))
		case strings.HasSuffix(p, "/users/authenticatebyname"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"upstream-tok-1","ServerId":"orig-srv-1","ServerName":"Origin115Server","User":{"Id":"u-upstream","Name":"originuser","ServerId":"orig-srv-1"}}`))
		case strings.HasSuffix(p, "/users/me") || strings.HasSuffix(p, "/users/u-upstream"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"u-upstream","Name":"originuser"}`))
		case strings.HasSuffix(p, "/users/public"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"u-upstream","Name":"originuser"}]`))
		case strings.HasSuffix(p, "/favicon.ico") || strings.Contains(p, "/images/primary"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(upstreamIcon)
		case strings.Contains(p, "/videos/"):
			w.Header().Set("Location", "https://cdn.115.example/direct/movie.mkv")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()

	dbPath := filepath.Join(t.TempDir(), "branding-proxy.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	pm := NewProxyManager(db, bytes.Repeat([]byte{0x55}, 32))
	_, loopbackCIDR, _ := net.ParseCIDR("127.0.0.1/32")
	pm.SetTrustedProxies([]*net.IPNet{loopbackCIDR})
	app := &App{db: db, dbPath: dbPath, pm: pm, trustedProxies: []*net.IPNet{loopbackCIDR}}

	// Create a 115 direct 302 site to verify branding works on direct 302 sites too.
	site, err := db.CreateSiteRecord(Site{
		Name:                "Roseveil115",
		TargetURL:           upstream.URL,
		ListenPort:          18321,
		IngressMode:         ingressModePath,
		PathPrefix:          "/rose",
		MainVideoStreamMode: mainVideoStreamModeDirect,
		Enabled:             true,
		UAMode:              "passthrough",
	})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	if _, err := db.saveSiteAccount(site.ID, 0, SiteAccountInput{AccountName: "OriginAcc", Username: "originuser", Password: "secret"}); err != nil {
		t.Fatalf("saveSiteAccount: %v", err)
	}
	if err := pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	defer pm.GracefulShutdown(context.Background())

	// Create a share user bound to the site
	createRec := httptest.NewRecorder()
	createBody := fmt.Sprintf(`{"username":"alice","password":"pass1234","enabled":true,"sites":[{"site_id":%d,"site_account_id":0}]}`, site.ID)
	app.handleShareUsers(createRec, httptest.NewRequest(http.MethodPost, "/api/share-users", strings.NewReader(createBody)))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create share user status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	var createdShare struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &createdShare)

	// Configure branding with scope="share" + custom icon + override_user_avatar=true
	cfg, err := pm.clientBranding.saveSettings("云渡统一影院", clientBrandingScopeShare, true)
	if err != nil {
		t.Fatalf("saveSettings: %v", err)
	}
	cfg, err = pm.clientBranding.saveIcon(customIcon)
	if err != nil {
		t.Fatalf("saveIcon: %v", err)
	}

	h, _ := pm.SiteHandler(site.ID)

	// 1. In "share" scope, direct (non-share) requests keep upstream name & icon
	directInfoReq := httptest.NewRequest(http.MethodGet, "/emby/System/Info/Public", nil)
	directInfoReq.RemoteAddr = "127.0.0.1:44001"
	directInfoRec := httptest.NewRecorder()
	h.ServeHTTP(directInfoRec, directInfoReq)
	if !strings.Contains(directInfoRec.Body.String(), `"Origin115Server"`) {
		t.Fatalf("expected direct request in share scope to keep Origin115Server, got %s", directInfoRec.Body.String())
	}

	directIconReq := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	directIconReq.RemoteAddr = "127.0.0.1:44002"
	directIconRec := httptest.NewRecorder()
	h.ServeHTTP(directIconRec, directIconReq)
	if !bytes.Equal(directIconRec.Body.Bytes(), upstreamIcon) {
		t.Fatalf("expected direct favicon in share scope to return upstream icon")
	}

	// 2. Share user login gets ServerName + User.PrimaryImageTag injected
	shareLoginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"alice","Pw":"pass1234"}`))
	shareLoginReq.RemoteAddr = "127.0.0.1:44003"
	shareLoginReq.Header.Set("Content-Type", "application/json")
	shareLoginReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="iPhone", DeviceId="dev-1", Version="1.0"`)
	shareLoginRec := httptest.NewRecorder()
	h.ServeHTTP(shareLoginRec, shareLoginReq)
	if shareLoginRec.Code != http.StatusOK {
		t.Fatalf("share login failed: %d %s", shareLoginRec.Code, shareLoginRec.Body.String())
	}
	var loginJSON struct {
		AccessToken string `json:"AccessToken"`
		ServerName  string `json:"ServerName"`
		User        struct {
			ID              string `json:"Id"`
			PrimaryImageTag string `json:"PrimaryImageTag"`
		} `json:"User"`
	}
	if err := json.Unmarshal(shareLoginRec.Body.Bytes(), &loginJSON); err != nil {
		t.Fatalf("unmarshal login response: %v", err)
	}
	if loginJSON.ServerName != "云渡统一影院" {
		t.Fatalf("expected login ServerName=云渡统一影院, got %q", loginJSON.ServerName)
	}
	if loginJSON.User.PrimaryImageTag != cfg.IconHash {
		t.Fatalf("expected login User.PrimaryImageTag=%q, got %q", cfg.IconHash, loginJSON.User.PrimaryImageTag)
	}

	// 3. Unauthenticated avatar fetch with injected ?tag=<icon_hash> serves custom icon even on non-personal URL
	avatarTagReq := httptest.NewRequest(http.MethodGet, "/emby/Users/u-upstream/Images/Primary?tag="+cfg.IconHash, nil)
	avatarTagReq.RemoteAddr = "127.0.0.1:44004"
	avatarTagRec := httptest.NewRecorder()
	h.ServeHTTP(avatarTagRec, avatarTagReq)
	if avatarTagRec.Code != http.StatusOK || !bytes.Equal(avatarTagRec.Body.Bytes(), customIcon) {
		t.Fatalf("expected custom avatar via ?tag=, got status=%d len=%d", avatarTagRec.Code, avatarTagRec.Body.Len())
	}

	// 4. Personal share route gets unified ServerName on /System/Info/Public and custom icon on /web/touchicon.png
	personalInfoReq := httptest.NewRequest(http.MethodGet, "/emby/System/Info/Public", nil)
	personalInfoReq.RemoteAddr = "127.0.0.1:44005"
	personalInfoReq = personalInfoReq.WithContext(context.WithValue(personalInfoReq.Context(), shareRouteUserContextKey{}, createdShare.ID))
	personalInfoRec := httptest.NewRecorder()
	h.ServeHTTP(personalInfoRec, personalInfoReq)
	if !strings.Contains(personalInfoRec.Body.String(), `"云渡统一影院"`) {
		t.Fatalf("expected personal route System/Info/Public to contain 云渡统一影院, got %s", personalInfoRec.Body.String())
	}

	personalIconReq := httptest.NewRequest(http.MethodGet, "/web/touchicon.png", nil)
	personalIconReq.RemoteAddr = "127.0.0.1:44006"
	personalIconReq = personalIconReq.WithContext(context.WithValue(personalIconReq.Context(), shareRouteUserContextKey{}, createdShare.ID))
	personalIconRec := httptest.NewRecorder()
	h.ServeHTTP(personalIconRec, personalIconReq)
	if personalIconRec.Code != http.StatusOK || !bytes.Equal(personalIconRec.Body.Bytes(), customIcon) {
		t.Fatalf("expected custom touchicon on personal route, got status=%d", personalIconRec.Code)
	}

	// 5. Switch scope to "all": now direct non-share requests ALSO receive unified name, avatar tag & custom icon
	if _, err := pm.clientBranding.saveSettings("云渡全站统一", clientBrandingScopeAll, true); err != nil {
		t.Fatalf("saveSettings all: %v", err)
	}
	allInfoReq := httptest.NewRequest(http.MethodGet, "/System/Info/Public", nil)
	allInfoReq.RemoteAddr = "127.0.0.1:44007"
	allInfoRec := httptest.NewRecorder()
	h.ServeHTTP(allInfoRec, allInfoReq)
	if !strings.Contains(allInfoRec.Body.String(), `"云渡全站统一"`) {
		t.Fatalf("expected all-scope System/Info/Public to contain 云渡全站统一, got %s", allInfoRec.Body.String())
	}

	allFavReq := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	allFavReq.RemoteAddr = "127.0.0.1:44008"
	allFavRec := httptest.NewRecorder()
	h.ServeHTTP(allFavRec, allFavReq)
	if allFavRec.Code != http.StatusOK || !bytes.Equal(allFavRec.Body.Bytes(), customIcon) {
		t.Fatalf("expected custom favicon in all scope, got status=%d", allFavRec.Code)
	}

	allPubUsersReq := httptest.NewRequest(http.MethodGet, "/emby/Users/Public", nil)
	allPubUsersReq.RemoteAddr = "127.0.0.1:44009"
	allPubUsersRec := httptest.NewRecorder()
	h.ServeHTTP(allPubUsersRec, allPubUsersReq)
	if !strings.Contains(allPubUsersRec.Body.String(), cfg.IconHash) {
		t.Fatalf("expected Users/Public PrimaryImageTag=%s, got %s", cfg.IconHash, allPubUsersRec.Body.String())
	}

	// 6. 115 direct 302 video stream MUST remain an unmodified 302 redirect!
	videoReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/123/stream.mkv?Static=true&api_key="+loginJSON.AccessToken, nil)
	videoReq.RemoteAddr = "127.0.0.1:44010"
	videoRec := httptest.NewRecorder()
	h.ServeHTTP(videoRec, videoReq)
	if (videoRec.Code != http.StatusFound && videoRec.Code != http.StatusTemporaryRedirect) || videoRec.Header().Get("Location") != "https://cdn.115.example/direct/movie.mkv" {
		t.Fatalf("expected 115 direct 302/307 redirect preserved, got status=%d location=%q", videoRec.Code, videoRec.Header().Get("Location"))
	}
}
