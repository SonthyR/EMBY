package main

import (
	"log"
	"net/http"
	"path"
	"strings"
)

// normalizeShareEmbyGuardPath cleans and normalizes an incoming Emby/Jellyfin
// request path for security checks. It reports suspicious=true when traversal
// sequences, backslashes, or percent-encoded path separators appear.
func normalizeShareEmbyGuardPath(r *http.Request) (string, bool) {
	if r == nil || r.URL == nil {
		return "", true
	}
	rawPath := r.URL.EscapedPath()
	lowerRaw := strings.ToLower(rawPath)
	if strings.Contains(lowerRaw, "%2f") || strings.Contains(lowerRaw, "%5c") || strings.Contains(lowerRaw, "%2e") {
		return "", true
	}
	p := r.URL.Path
	if strings.Contains(p, "\\") || strings.Contains(p, "\x00") || strings.Contains(p, "..") {
		return "", true
	}
	cleaned := path.Clean("/" + p)
	cleaned = strings.ToLower(cleaned)
	if cleaned != "/" {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	prefixCount := 0
	for {
		switch {
		case cleaned == "/emby" || cleaned == "/jellyfin":
			prefixCount++
			if prefixCount > 1 {
				return "", true
			}
			return "/", false
		case strings.HasPrefix(cleaned, "/emby/"):
			prefixCount++
			if prefixCount > 1 {
				return "", true
			}
			cleaned = strings.TrimPrefix(cleaned, "/emby")
		case strings.HasPrefix(cleaned, "/jellyfin/"):
			prefixCount++
			if prefixCount > 1 {
				return "", true
			}
			cleaned = strings.TrimPrefix(cleaned, "/jellyfin")
		default:
			return cleaned, false
		}
		if cleaned != "/" {
			cleaned = strings.TrimRight(cleaned, "/")
		}
	}
}

// hasMethodOverrideAttempt detects headers or query parameters that could ask
// an upstream framework or reverse proxy to reinterpret a safe verb as a write.
func hasMethodOverrideAttempt(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, hdr := range []string{"X-HTTP-Method-Override", "X-Method-Override", "X-HTTP-Method"} {
		if strings.TrimSpace(r.Header.Get(hdr)) != "" {
			return true
		}
	}
	if r.URL != nil {
		for k, vals := range r.URL.Query() {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "_method" || lk == "x-http-method-override" {
				for _, v := range vals {
					if strings.TrimSpace(v) != "" {
						return true
					}
				}
			}
		}
	}
	return false
}

func isAdminOnlyEmbyReadPath(norm string) bool {
	if norm == "/users" || norm == "/users/query" || norm == "/sessions" {
		return true
	}
	adminPrefixes := []string{
		"/system/configuration",
		"/system/logs",
		"/system/activitylog",
		"/system/endpoint",
		"/system/storage",
		"/library/virtualfolders",
		"/library/physicalpaths",
		"/library/mediafolders",
		"/auth/keys",
		"/auth/providers",
		"/apikeys",
		"/environment",
		"/scheduledtasks",
		"/plugins",
		"/devices",
		"/backup",
		"/packages",
		"/connect",
		"/dlna",
		"/encoding",
		"/transcoding",
	}
	for _, prefix := range adminPrefixes {
		if norm == prefix || strings.HasPrefix(norm, prefix+"/") {
			return true
		}
	}
	return false
}

func isSafeSingleSegment(seg string) bool {
	return seg != "" && !strings.Contains(seg, "/") && seg != "." && seg != ".."
}

func isAllowedShareEmbyPostPath(norm string) bool {
	switch norm {
	case "/sessions/capabilities",
		"/sessions/capabilities/full",
		"/sessions/playing",
		"/sessions/playing/progress",
		"/sessions/playing/stopped",
		"/sessions/playing/ping",
		"/videos/activeencodings/ping",
		"/hls/ping",
		"/livestreams/open",
		"/livestreams/close":
		return true
	}
	parts := strings.Split(strings.TrimPrefix(norm, "/"), "/")
	// /items/{id}/playbackinfo
	if len(parts) == 3 && parts[0] == "items" && parts[2] == "playbackinfo" && isSafeSingleSegment(parts[1]) {
		return true
	}
	// /users/{uid}/items/{id}/playbackinfo
	if len(parts) == 5 && parts[0] == "users" && parts[2] == "items" && parts[4] == "playbackinfo" &&
		isSafeSingleSegment(parts[1]) && isSafeSingleSegment(parts[3]) {
		return true
	}
	return false
}

// isShareEmbyRequestAllowed enforces least-privilege access on authenticated
// share-user proxy requests so a shared account cannot mutate or destroy the
// upstream Emby account or server.
func isShareEmbyRequestAllowed(r *http.Request) (bool, string) {
	return isShareEmbyRequestAllowedForDevice(r, "")
}

func requestEmbyDeviceID(r *http.Request) string {
	if r == nil {
		return ""
	}
	if r.URL != nil {
		for k, vals := range r.URL.Query() {
			if strings.EqualFold(strings.TrimSpace(k), "deviceid") {
				for _, v := range vals {
					if s := strings.TrimSpace(v); s != "" {
						return s
					}
				}
			}
		}
	}
	return strings.TrimSpace(embyRequestAuthorizationAttribute(r, "DeviceId"))
}

func isShareEmbyRequestAllowedForDevice(r *http.Request, sessionDeviceID string) (bool, string) {
	if r == nil {
		return false, "suspicious_path"
	}
	if hasMethodOverrideAttempt(r) {
		return false, "method_override"
	}
	norm, suspicious := normalizeShareEmbyGuardPath(r)
	if suspicious {
		return false, "suspicious_path"
	}
	switch strings.ToUpper(r.Method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		if isAdminOnlyEmbyReadPath(norm) {
			return false, "blocked_admin_read"
		}
		return true, ""
	case http.MethodPost:
		if isAllowedShareEmbyPostPath(norm) {
			return true, ""
		}
		return false, "blocked_write"
	case http.MethodDelete:
		if norm == "/videos/activeencodings" {
			if sessionDeviceID != "" {
				reqDev := requestEmbyDeviceID(r)
				if reqDev == "" || !strings.EqualFold(reqDev, sessionDeviceID) {
					return false, "cross_device_delete"
				}
			}
			return true, ""
		}
		return false, "blocked_delete"
	default:
		return false, "blocked_method"
	}
}

func (rt *shareUserRuntime) enforceEmbySecurityGuard(w http.ResponseWriter, r *http.Request, site Site, shareUser *shareUserState, sessionHash, clientIP string) bool {
	sessionDeviceID := ""
	if rt != nil && sessionHash != "" {
		rt.mu.RLock()
		sessionDeviceID = rt.sessions[sessionHash].deviceID
		rt.mu.RUnlock()
	}
	if allowed, reason := isShareEmbyRequestAllowedForDevice(r, sessionDeviceID); allowed {
		return false
	} else {
		username := ""
		if shareUser != nil {
			username = shareUser.username
		}
		reqPath := ""
		if r != nil && r.URL != nil {
			reqPath = r.URL.Path
		}
		log.Printf("[%s] blocked dangerous Emby API from share user %q (%s): %s %s (%s)", site.Name, username, clientIP, r.Method, reqPath, reason)
		writeShareJSONError(w, http.StatusForbidden, "分享账号禁止执行该修改或管理操作")
		return true
	}
}
