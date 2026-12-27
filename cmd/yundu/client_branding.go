package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	clientBrandingScopeShare    = "share"
	clientBrandingScopeAll      = "all"
	clientBrandingMaxNameRunes  = 64
	clientBrandingResponseLimit = 4 << 20 // 4 MiB
)

const clientBrandingSchemaSQL = `
CREATE TABLE IF NOT EXISTS client_branding_settings (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	server_name TEXT NOT NULL DEFAULT '',
	scope TEXT NOT NULL DEFAULT 'share',
	override_user_avatar INTEGER NOT NULL DEFAULT 0,
	icon_data BLOB NOT NULL DEFAULT X'',
	icon_content_type TEXT NOT NULL DEFAULT '',
	icon_hash TEXT NOT NULL DEFAULT '',
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
INSERT OR IGNORE INTO client_branding_settings (id, server_name, scope, override_user_avatar)
VALUES (1, '', 'share', 0);
`

func ensureClientBrandingSchema(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, clientBrandingSchemaSQL)
	return err
}

// ClientBrandingConfig is the public API shape shared by both Go Master and CF Master.
type ClientBrandingConfig struct {
	ServerName         string `json:"server_name"`
	Scope              string `json:"scope"`
	OverrideUserAvatar bool   `json:"override_user_avatar"`
	HasIcon            bool   `json:"has_icon"`
	IconHash           string `json:"icon_hash"`
	IconContentType    string `json:"icon_content_type"`
}

type clientBrandingSnapshot struct {
	ServerName         string
	Scope              string
	OverrideUserAvatar bool
	IconData           []byte
	IconContentType    string
	IconHash           string
}

func (s clientBrandingSnapshot) config() ClientBrandingConfig {
	hasIcon := len(s.IconData) > 0 && s.IconContentType != ""
	hash := ""
	ct := ""
	if hasIcon {
		hash = s.IconHash
		ct = s.IconContentType
	}
	scope := s.Scope
	if scope != clientBrandingScopeAll {
		scope = clientBrandingScopeShare
	}
	return ClientBrandingConfig{
		ServerName:         s.ServerName,
		Scope:              scope,
		OverrideUserAvatar: s.OverrideUserAvatar,
		HasIcon:            hasIcon,
		IconHash:           hash,
		IconContentType:    ct,
	}
}

func (s clientBrandingSnapshot) appliesTo(isShareScoped bool) bool {
	if s.Scope == clientBrandingScopeAll {
		return true
	}
	return isShareScoped
}

func (s clientBrandingSnapshot) hasIcon() bool {
	return len(s.IconData) > 0 && s.IconContentType != ""
}

func (s clientBrandingSnapshot) wantsMetadataRewrite(isShareScoped bool) bool {
	if !s.appliesTo(isShareScoped) {
		return false
	}
	return s.ServerName != "" || (s.OverrideUserAvatar && s.hasIcon())
}

type clientBrandingRuntime struct {
	db   *DB
	mu   sync.RWMutex
	snap clientBrandingSnapshot
}

func newClientBrandingRuntime(db *DB) *clientBrandingRuntime {
	rt := &clientBrandingRuntime{
		db: db,
		snap: clientBrandingSnapshot{
			Scope: clientBrandingScopeShare,
		},
	}
	if db != nil {
		_ = rt.reload()
	}
	return rt
}

func normalizeClientBrandingScope(scope string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", clientBrandingScopeShare:
		return clientBrandingScopeShare, nil
	case clientBrandingScopeAll:
		return clientBrandingScopeAll, nil
	default:
		return "", errors.New("生效范围仅支持 share 或 all")
	}
}

func normalizeClientBrandingServerName(name string) (string, error) {
	clean := strings.TrimSpace(name)
	if utf8.RuneCountInString(clean) > clientBrandingMaxNameRunes {
		return "", fmt.Errorf("服务器名称不能超过 %d 个字符", clientBrandingMaxNameRunes)
	}
	return clean, nil
}

func (rt *clientBrandingRuntime) snapshot() clientBrandingSnapshot {
	if rt == nil {
		return clientBrandingSnapshot{Scope: clientBrandingScopeShare}
	}
	rt.mu.RLock()
	snap := rt.snap
	rt.mu.RUnlock()
	return snap
}

func (rt *clientBrandingRuntime) reload() error {
	if rt == nil || rt.db == nil {
		return nil
	}
	var serverName, scope, iconCT, iconHash string
	var overrideAvatar int
	var iconData []byte
	err := rt.db.db.QueryRow(`
		SELECT server_name, scope, override_user_avatar, icon_data, icon_content_type, icon_hash
		FROM client_branding_settings WHERE id = 1`,
	).Scan(&serverName, &scope, &overrideAvatar, &iconData, &iconCT, &iconHash)
	if errors.Is(err, sql.ErrNoRows) {
		rt.mu.Lock()
		rt.snap = clientBrandingSnapshot{Scope: clientBrandingScopeShare}
		rt.mu.Unlock()
		return nil
	}
	if err != nil {
		return err
	}
	normScope, err := normalizeClientBrandingScope(scope)
	if err != nil {
		normScope = clientBrandingScopeShare
	}
	if len(iconData) > 0 && iconHash == "" {
		iconHash = siteIconDataHash(iconData)
	}
	rt.mu.Lock()
	rt.snap = clientBrandingSnapshot{
		ServerName:         strings.TrimSpace(serverName),
		Scope:              normScope,
		OverrideUserAvatar: overrideAvatar != 0,
		IconData:           append([]byte(nil), iconData...),
		IconContentType:    strings.TrimSpace(iconCT),
		IconHash:           strings.TrimSpace(iconHash),
	}
	rt.mu.Unlock()
	return nil
}

func (rt *clientBrandingRuntime) saveSettings(serverName, scope string, overrideUserAvatar bool) (ClientBrandingConfig, error) {
	normName, err := normalizeClientBrandingServerName(serverName)
	if err != nil {
		return ClientBrandingConfig{}, err
	}
	normScope, err := normalizeClientBrandingScope(scope)
	if err != nil {
		return ClientBrandingConfig{}, err
	}
	overrideInt := 0
	if overrideUserAvatar {
		overrideInt = 1
	}
	if rt != nil && rt.db != nil {
		if _, err := rt.db.db.Exec(`
			INSERT INTO client_branding_settings (id, server_name, scope, override_user_avatar, updated_at)
			VALUES (1, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(id) DO UPDATE SET
				server_name = excluded.server_name,
				scope = excluded.scope,
				override_user_avatar = excluded.override_user_avatar,
				updated_at = CURRENT_TIMESTAMP`,
			normName, normScope, overrideInt,
		); err != nil {
			return ClientBrandingConfig{}, err
		}
	}
	rt.mu.Lock()
	rt.snap.ServerName = normName
	rt.snap.Scope = normScope
	rt.snap.OverrideUserAvatar = overrideUserAvatar
	cfg := rt.snap.config()
	rt.mu.Unlock()
	return cfg, nil
}

func (rt *clientBrandingRuntime) saveIcon(raw []byte) (ClientBrandingConfig, error) {
	if len(raw) == 0 || len(raw) > siteIconMaxBytes {
		return ClientBrandingConfig{}, errors.New("图片大小需在 512 KB 以内")
	}
	normData, ct, ok := normalizeSiteIconBytes(raw)
	if !ok {
		return ClientBrandingConfig{}, errors.New("仅支持 PNG / JPG / GIF / WebP / ICO 格式图片")
	}
	hash := siteIconDataHash(normData)
	if rt != nil && rt.db != nil {
		if _, err := rt.db.db.Exec(`
			INSERT INTO client_branding_settings (id, icon_data, icon_content_type, icon_hash, updated_at)
			VALUES (1, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(id) DO UPDATE SET
				icon_data = excluded.icon_data,
				icon_content_type = excluded.icon_content_type,
				icon_hash = excluded.icon_hash,
				updated_at = CURRENT_TIMESTAMP`,
			normData, ct, hash,
		); err != nil {
			return ClientBrandingConfig{}, err
		}
	}
	rt.mu.Lock()
	rt.snap.IconData = append([]byte(nil), normData...)
	rt.snap.IconContentType = ct
	rt.snap.IconHash = hash
	cfg := rt.snap.config()
	rt.mu.Unlock()
	return cfg, nil
}

func (rt *clientBrandingRuntime) deleteIcon() (ClientBrandingConfig, error) {
	if rt != nil && rt.db != nil {
		if _, err := rt.db.db.Exec(`
			UPDATE client_branding_settings
			SET icon_data = X'', icon_content_type = '', icon_hash = '', updated_at = CURRENT_TIMESTAMP
			WHERE id = 1`,
		); err != nil {
			return ClientBrandingConfig{}, err
		}
	}
	rt.mu.Lock()
	rt.snap.IconData = nil
	rt.snap.IconContentType = ""
	rt.snap.IconHash = ""
	cfg := rt.snap.config()
	rt.mu.Unlock()
	return cfg, nil
}

// ---------------------------------------------------------------------------
// Path matchers & proxy interception

func normalizeBrandingPath(pathValue string) string {
	p := strings.ToLower(strings.TrimSpace(pathValue))
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	for len(p) > 1 && strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	if p == "/emby" || strings.HasPrefix(p, "/emby/") {
		p = strings.TrimPrefix(p, "/emby")
	} else if p == "/jellyfin" || strings.HasPrefix(p, "/jellyfin/") {
		p = strings.TrimPrefix(p, "/jellyfin")
	}
	if p == "" {
		return "/"
	}
	return p
}

func isBrandingSiteIconPath(pathValue string) bool {
	switch normalizeBrandingPath(pathValue) {
	case "/favicon.ico",
		"/apple-touch-icon.png",
		"/apple-touch-icon-precomposed.png",
		"/web/favicon.ico",
		"/web/touchicon.png",
		"/web/touchicon72.png",
		"/web/touchicon114.png",
		"/web/touchicon144.png",
		"/web/touchicon512.png",
		"/web/assets/img/icon-transparent.png",
		"/web/assets/img/banner-light.png",
		"/web/assets/img/banner-dark.png",
		"/web/assets/img/logo.png",
		"/img/u/default":
		return true
	default:
		return false
	}
}

func isBrandingUserAvatarPath(pathValue string) bool {
	p := normalizeBrandingPath(pathValue)
	if !strings.HasPrefix(p, "/users/") {
		return false
	}
	rest := strings.TrimPrefix(p, "/users/")
	idx := strings.IndexByte(rest, '/')
	if idx <= 0 {
		return false
	}
	tail := rest[idx:]
	return tail == "/images/primary" || strings.HasPrefix(tail, "/images/primary/")
}

func isBrandingLoginPath(pathValue string) bool {
	return normalizeBrandingPath(pathValue) == "/users/authenticatebyname"
}

func isBrandingUserDetailPath(pathValue string) bool {
	p := normalizeBrandingPath(pathValue)
	if p == "/users/me" || p == "/users/public" {
		return true
	}
	if !strings.HasPrefix(p, "/users/") {
		return false
	}
	rest := strings.TrimPrefix(p, "/users/")
	if rest == "" || strings.Contains(rest, "/") {
		return false
	}
	switch rest {
	case "authenticatebyname", "forgotpassword", "new", "query":
		return false
	default:
		return true
	}
}

func isBrandingMetadataPath(pathValue string) bool {
	return isEmbySystemInfoPath(pathValue) || isBrandingLoginPath(pathValue) || isBrandingUserDetailPath(pathValue)
}

func (rt *clientBrandingRuntime) shouldForceIdentityEncoding(pathValue string, isShareScoped bool) bool {
	if rt == nil {
		return false
	}
	snap := rt.snapshot()
	if !snap.wantsMetadataRewrite(isShareScoped) {
		return false
	}
	return isBrandingMetadataPath(pathValue)
}

func (rt *clientBrandingRuntime) tryServeIcon(w http.ResponseWriter, r *http.Request, isShareScoped bool) bool {
	if rt == nil || r == nil || r.URL == nil {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	snap := rt.snapshot()
	if !snap.hasIcon() {
		return false
	}

	matched := false
	if isBrandingSiteIconPath(r.URL.Path) {
		matched = snap.appliesTo(isShareScoped)
	} else if snap.OverrideUserAvatar && isBrandingUserAvatarPath(r.URL.Path) {
		// Clients frequently fetch user avatars without an auth header, passing
		// the PrimaryImageTag we injected at login/user-info time as ?tag=.
		if snap.appliesTo(isShareScoped) || (snap.IconHash != "" && strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("tag")), snap.IconHash)) {
			matched = true
		}
	}
	if !matched {
		return false
	}

	etag := `"` + snap.IconHash + `"`
	w.Header().Set("Content-Type", snap.IconContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if snap.IconHash != "" {
		w.Header().Set("ETag", etag)
		if strings.TrimSpace(r.Header.Get("If-None-Match")) == etag {
			w.WriteHeader(http.StatusNotModified)
			return true
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(snap.IconData)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(snap.IconData) // #nosec G705 -- validated image magic bytes served with exact image Content-Type and nosniff.
	}
	return true
}

func (rt *clientBrandingRuntime) rewriteLoginJSON(decoded []byte, isShareScoped bool) ([]byte, bool) {
	if rt == nil || len(decoded) == 0 {
		return decoded, false
	}
	snap := rt.snapshot()
	if !snap.wantsMetadataRewrite(isShareScoped) {
		return decoded, false
	}
	var payload map[string]any
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return decoded, false
	}
	changed := applyBrandingToLoginPayload(payload, snap)
	if !changed {
		return decoded, false
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return decoded, false
	}
	return encoded, true
}

func applyBrandingToLoginPayload(payload map[string]any, snap clientBrandingSnapshot) bool {
	changed := false
	if snap.ServerName != "" {
		if _, has := payload["ServerName"]; has {
			payload["ServerName"] = snap.ServerName
			changed = true
		}
	}
	if snap.OverrideUserAvatar && snap.hasIcon() && snap.IconHash != "" {
		if userObj, ok := payload["User"].(map[string]any); ok {
			if cur, _ := userObj["PrimaryImageTag"].(string); cur != snap.IconHash {
				userObj["PrimaryImageTag"] = snap.IconHash
				changed = true
			}
		}
	}
	return changed
}

func (rt *clientBrandingRuntime) rewriteResponse(resp *http.Response, upstreamBasePath string, isShareScoped bool) error {
	if rt == nil || resp == nil || resp.Request == nil || resp.Request.URL == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
		return nil
	}
	snap := rt.snapshot()
	if !snap.wantsMetadataRewrite(isShareScoped) {
		return nil
	}
	relPath := stripUpstreamBasePath(resp.Request.URL.Path, upstreamBasePath)
	isSysInfo := isEmbySystemInfoPath(relPath)
	isLogin := isBrandingLoginPath(relPath)
	isUserDetail := !isLogin && isBrandingUserDetailPath(relPath)
	if !isSysInfo && !isLogin && !isUserDetail {
		return nil
	}
	// Only inspect System/Info when ServerName is set; only inspect UserDetail when avatar override is active.
	if isSysInfo && snap.ServerName == "" {
		return nil
	}
	if isUserDetail && !(snap.OverrideUserAvatar && snap.hasIcon() && snap.IconHash != "") {
		return nil
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "json") {
		return nil
	}

	origBody := resp.Body
	raw, err := io.ReadAll(io.LimitReader(origBody, clientBrandingResponseLimit+1))
	if err != nil {
		_ = origBody.Close()
		return err
	}
	if int64(len(raw)) > clientBrandingResponseLimit {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{Reader: io.MultiReader(bytes.NewReader(raw), origBody), Closer: origBody}
		return nil
	}
	_ = origBody.Close()
	decoded := raw
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gr, gerr := gzip.NewReader(bytes.NewReader(raw))
		if gerr != nil {
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			return nil
		}
		unpacked, rerr := io.ReadAll(io.LimitReader(gr, clientBrandingResponseLimit+1))
		_ = gr.Close()
		if rerr != nil || int64(len(unpacked)) > clientBrandingResponseLimit {
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			return nil
		}
		decoded = unpacked
	}

	var parsed any
	if err := json.Unmarshal(decoded, &parsed); err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}

	changed := false
	switch v := parsed.(type) {
	case map[string]any:
		if isSysInfo && snap.ServerName != "" {
			if cur, _ := v["ServerName"].(string); cur != snap.ServerName {
				v["ServerName"] = snap.ServerName
				changed = true
			}
		}
		if isLogin {
			if applyBrandingToLoginPayload(v, snap) {
				changed = true
			}
		}
		if isUserDetail && snap.OverrideUserAvatar && snap.hasIcon() && snap.IconHash != "" {
			if cur, _ := v["PrimaryImageTag"].(string); cur != snap.IconHash {
				v["PrimaryImageTag"] = snap.IconHash
				changed = true
			}
		}
	case []any:
		if isUserDetail && snap.OverrideUserAvatar && snap.hasIcon() && snap.IconHash != "" {
			for _, elem := range v {
				if userObj, ok := elem.(map[string]any); ok {
					if cur, _ := userObj["PrimaryImageTag"].(string); cur != snap.IconHash {
						userObj["PrimaryImageTag"] = snap.IconHash
						changed = true
					}
				}
			}
		}
	}

	if !changed {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}
	resp.Body = io.NopCloser(bytes.NewReader(encoded))
	resp.Header.Del("Content-Encoding")
	resp.Header.Set("Content-Length", strconv.Itoa(len(encoded)))
	resp.ContentLength = int64(len(encoded))
	return nil
}

// ---------------------------------------------------------------------------
// Management API handlers

func (a *App) handleClientBranding(w http.ResponseWriter, r *http.Request) {
	if a.pm == nil || a.pm.clientBranding == nil {
		a.jsonErr(w, http.StatusServiceUnavailable, "客户端外观配置未就绪")
		return
	}
	rt := a.pm.clientBranding
	sub := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/client-branding"), "/")

	switch sub {
	case "":
		switch r.Method {
		case http.MethodGet:
			a.jsonOK(w, rt.snapshot().config())
		case http.MethodPut:
			var req struct {
				ServerName         string `json:"server_name"`
				Scope              string `json:"scope"`
				OverrideUserAvatar bool   `json:"override_user_avatar"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
				a.jsonErr(w, http.StatusBadRequest, "请求参数格式错误")
				return
			}
			cfg, err := rt.saveSettings(req.ServerName, req.Scope, req.OverrideUserAvatar)
			if err != nil {
				a.jsonErr(w, http.StatusBadRequest, err.Error())
				return
			}
			a.jsonOK(w, cfg)
		default:
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}

	case "icon":
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			snap := rt.snapshot()
			if !snap.hasIcon() {
				a.jsonErr(w, http.StatusNotFound, "尚未上传客户端图标")
				return
			}
			w.Header().Set("Content-Type", snap.IconContentType)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Length", strconv.Itoa(len(snap.IconData)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(snap.IconData) // #nosec G705 -- validated image magic bytes served with exact image Content-Type and nosniff.
			}
		case http.MethodPut:
			raw, err := io.ReadAll(io.LimitReader(r.Body, siteIconMaxBytes+1))
			if err != nil {
				a.jsonErr(w, http.StatusBadRequest, "读取图片失败")
				return
			}
			cfg, err := rt.saveIcon(raw)
			if err != nil {
				a.jsonErr(w, http.StatusBadRequest, err.Error())
				return
			}
			a.jsonOK(w, cfg)
		case http.MethodDelete:
			cfg, err := rt.deleteIcon()
			if err != nil {
				a.jsonErr(w, http.StatusInternalServerError, "删除图标失败")
				return
			}
			a.jsonOK(w, cfg)
		default:
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}

	default:
		a.jsonErr(w, http.StatusNotFound, "not found")
	}
}
