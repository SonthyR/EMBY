package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	keepAliveModeStream = "stream"
	keepAliveModeLogin  = "login"

	keepAliveClientProfileAuto      = "auto"
	keepAliveClientProfileInfuse    = "infuse"
	keepAliveClientProfileHills     = "hills"
	keepAliveClientProfileSenPlayer = "senplayer"
	keepAliveClientProfileYamby     = "yamby"
	keepAliveClientProfileClient    = "client"
	keepAliveClientProfileWeb       = "web"
	keepAliveClientProfileCustom    = "custom"

	keepAliveDefaultIntervalDays = 7
	keepAliveMinIntervalDays     = 1
	keepAliveMaxIntervalDays     = 60

	keepAliveDefaultPlayMinutes = 10
	keepAliveMinPlayMinutes     = 1
	keepAliveMaxPlayMinutes     = 30

	keepAliveDefaultMaxRateKBps = 512
	keepAliveMinMaxRateKBps     = 64
	keepAliveMaxMaxRateKBps     = 4096

	keepAliveScheduleTick       = 2 * time.Minute
	keepAliveProgressInterval   = 15 * time.Second
	keepAlivePreemptRetryDelay  = time.Hour
	keepAliveBusyDeferDelay     = 30 * time.Minute
	keepAliveMaxRedirects       = 6
	keepAliveJSONBodyLimit      = 4 << 20
	keepAliveStreamChunkBytes   = 32 << 10
	keepAliveCleanupTimeout     = 10 * time.Second
	keepAliveRequestTimeout     = 25 * time.Second
)

const siteKeepAliveSchemaSQL = `
CREATE TABLE IF NOT EXISTS site_keepalive_settings (
	site_id INTEGER PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
	enabled INTEGER NOT NULL DEFAULT 0,
	mode TEXT NOT NULL DEFAULT 'stream',
	interval_days INTEGER NOT NULL DEFAULT 7,
	play_minutes INTEGER NOT NULL DEFAULT 10,
	max_rate_kbps INTEGER NOT NULL DEFAULT 512,
	client_profile TEXT NOT NULL DEFAULT 'auto',
	custom_user_agent TEXT NOT NULL DEFAULT '',
	custom_client TEXT NOT NULL DEFAULT '',
	custom_device TEXT NOT NULL DEFAULT '',
	custom_version TEXT NOT NULL DEFAULT '',
	next_run_at TEXT NOT NULL DEFAULT '',
	last_run_at TEXT NOT NULL DEFAULT '',
	last_status TEXT NOT NULL DEFAULT '',
	last_message TEXT NOT NULL DEFAULT '',
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS site_keepalive_accounts (
	account_id INTEGER PRIMARY KEY REFERENCES site_accounts(id) ON DELETE CASCADE,
	site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	device_id TEXT NOT NULL DEFAULT '',
	last_run_at TEXT NOT NULL DEFAULT '',
	last_status TEXT NOT NULL DEFAULT '',
	last_message TEXT NOT NULL DEFAULT '',
	last_item_name TEXT NOT NULL DEFAULT '',
	last_duration_sec INTEGER NOT NULL DEFAULT 0,
	last_bytes INTEGER NOT NULL DEFAULT 0,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_site_keepalive_accounts_site ON site_keepalive_accounts(site_id, account_id);
`

func ensureSiteKeepAliveSchema(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, siteKeepAliveSchemaSQL); err != nil {
		return err
	}
	for _, m := range []struct{ col, ddl string }{
		{"client_profile", "ALTER TABLE site_keepalive_settings ADD COLUMN client_profile TEXT NOT NULL DEFAULT 'auto'"},
		{"custom_user_agent", "ALTER TABLE site_keepalive_settings ADD COLUMN custom_user_agent TEXT NOT NULL DEFAULT ''"},
		{"custom_client", "ALTER TABLE site_keepalive_settings ADD COLUMN custom_client TEXT NOT NULL DEFAULT ''"},
		{"custom_device", "ALTER TABLE site_keepalive_settings ADD COLUMN custom_device TEXT NOT NULL DEFAULT ''"},
		{"custom_version", "ALTER TABLE site_keepalive_settings ADD COLUMN custom_version TEXT NOT NULL DEFAULT ''"},
	} {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('site_keepalive_settings') WHERE name=?", m.col).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := conn.ExecContext(ctx, m.ddl); err != nil {
				return err
			}
		}
	}
	return nil
}

type SiteKeepAliveConfig struct {
	SiteID          int64  `json:"site_id"`
	Enabled         bool   `json:"enabled"`
	Mode            string `json:"mode"`
	IntervalDay     int    `json:"interval_days"`
	PlayMinutes     int    `json:"play_minutes"`
	MaxRateKBps     int    `json:"max_rate_kbps"`
	ClientProfile   string `json:"client_profile"`
	CustomUserAgent string `json:"custom_user_agent"`
	CustomClient    string `json:"custom_client"`
	CustomDevice    string `json:"custom_device"`
	CustomVersion   string `json:"custom_version"`
	NextRunAt       string `json:"next_run_at"`
	LastRunAt       string `json:"last_run_at"`
	LastStatus      string `json:"last_status"`
	LastMessage     string `json:"last_message"`
}

type SiteKeepAliveInput struct {
	Enabled         *bool   `json:"enabled"`
	Mode            string  `json:"mode"`
	IntervalDay     *int    `json:"interval_days"`
	PlayMinutes     *int    `json:"play_minutes"`
	MaxRateKBps     *int    `json:"max_rate_kbps"`
	ClientProfile   *string `json:"client_profile"`
	CustomUserAgent *string `json:"custom_user_agent"`
	CustomClient    *string `json:"custom_client"`
	CustomDevice    *string `json:"custom_device"`
	CustomVersion   *string `json:"custom_version"`
}

type SiteKeepAliveAccountStatus struct {
	AccountID       int64  `json:"account_id"`
	AccountName     string `json:"account_name"`
	Username        string `json:"username"`
	PasswordSet     bool   `json:"password_configured"`
	DeviceID        string `json:"device_id,omitempty"`
	LastRunAt       string `json:"last_run_at"`
	LastStatus      string `json:"last_status"`
	LastMessage     string `json:"last_message"`
	LastItemName    string `json:"last_item_name"`
	LastDurationSec int64  `json:"last_duration_sec"`
	LastBytes       int64  `json:"last_bytes"`
}

type SiteKeepAliveStatus struct {
	SiteKeepAliveConfig
	SiteName       string                       `json:"site_name"`
	SiteEnabled    bool                         `json:"site_enabled"`
	ResolvedClient string                       `json:"resolved_client,omitempty"`
	Running        bool                         `json:"running"`
	RunningAccount string                       `json:"running_account,omitempty"`
	RunningSince   string                       `json:"running_since,omitempty"`
	EligibleCount  int                          `json:"eligible_accounts"`
	Accounts       []SiteKeepAliveAccountStatus `json:"accounts"`
}

func defaultSiteKeepAliveConfig(siteID int64) SiteKeepAliveConfig {
	return SiteKeepAliveConfig{
		SiteID:        siteID,
		Enabled:       false,
		Mode:          keepAliveModeStream,
		IntervalDay:   keepAliveDefaultIntervalDays,
		PlayMinutes:   keepAliveDefaultPlayMinutes,
		MaxRateKBps:   keepAliveDefaultMaxRateKBps,
		ClientProfile: keepAliveClientProfileAuto,
	}
}

func normalizeKeepAliveClientProfile(profile string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "", keepAliveClientProfileAuto:
		return keepAliveClientProfileAuto, nil
	case keepAliveClientProfileInfuse:
		return keepAliveClientProfileInfuse, nil
	case keepAliveClientProfileHills:
		return keepAliveClientProfileHills, nil
	case keepAliveClientProfileSenPlayer:
		return keepAliveClientProfileSenPlayer, nil
	case keepAliveClientProfileYamby:
		return keepAliveClientProfileYamby, nil
	case keepAliveClientProfileClient:
		return keepAliveClientProfileClient, nil
	case keepAliveClientProfileWeb:
		return keepAliveClientProfileWeb, nil
	case keepAliveClientProfileCustom:
		return keepAliveClientProfileCustom, nil
	default:
		return "", errors.New("保活模拟客户端不支持所选类型")
	}
}

type keepAliveClientIdentity struct {
	UserAgent           string
	Client              string
	Device              string
	Version             string
	SourceLabel         string
	RespectSiteUAPolicy bool
}

func presetKeepAliveClientIdentity(profile string) keepAliveClientIdentity {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case keepAliveClientProfileHills:
		return keepAliveClientIdentity{
			UserAgent:   "Hills/1.7.3",
			Client:      "Hills",
			Device:      "Windows",
			Version:     "1.7.3",
			SourceLabel: "Hills / Windows",
		}
	case keepAliveClientProfileSenPlayer:
		return keepAliveClientIdentity{
			UserAgent:   "SenPlayer/5.0",
			Client:      "SenPlayer",
			Device:      "iOS",
			Version:     "5.0",
			SourceLabel: "SenPlayer / iOS",
		}
	case keepAliveClientProfileYamby:
		return keepAliveClientIdentity{
			UserAgent:   "Yamby/1.9.0",
			Client:      "Yamby",
			Device:      "Android",
			Version:     "1.9.0",
			SourceLabel: "Yamby / Android",
		}
	case keepAliveClientProfileClient:
		return keepAliveClientIdentity{
			UserAgent:   "Emby/4.8.10",
			Client:      "Emby",
			Device:      "Linux",
			Version:     "4.8.10",
			SourceLabel: "Emby / Linux",
		}
	case keepAliveClientProfileWeb:
		return keepAliveClientIdentity{
			UserAgent:   defaultShareHandoffUserAgent,
			Client:      defaultUpstreamEmbyClient,
			Device:      defaultUpstreamEmbyDevice,
			Version:     defaultUpstreamEmbyClientVersion,
			SourceLabel: "Emby Web / Chrome",
		}
	default:
		return keepAliveClientIdentity{
			UserAgent:   "Infuse-Direct/7.7",
			Client:      "Infuse",
			Device:      "Apple TV",
			Version:     "7.7",
			SourceLabel: "Infuse / Apple TV",
		}
	}
}

func isBrowserLikeEmbyClient(client string) bool {
	lower := strings.ToLower(strings.TrimSpace(client))
	if lower == "" {
		return true
	}
	for _, token := range []string{"emby web", "jellyfin web", "chrome", "firefox", "safari", "edge", "browser", "mozilla"} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return lower == "web"
}

func extractVersionFromUserAgent(ua string) string {
	for _, part := range strings.Fields(strings.TrimSpace(ua)) {
		idx := strings.IndexByte(part, '/')
		if idx <= 0 || idx >= len(part)-1 {
			continue
		}
		ver := strings.Trim(part[idx+1:], ";,()")
		if len(ver) > 0 && len(ver) <= maxCustomVersionLen && ver[0] >= '0' && ver[0] <= '9' {
			if validateCustomUAValue("version", ver, maxCustomVersionLen, false) == nil {
				return ver
			}
		}
	}
	return ""
}

func sanitizeKeepAliveHeaderValue(v, fallback string, maxLen int, allowQuotes bool) string {
	v = strings.TrimSpace(v)
	if v != "" && validateCustomUAValue("header", v, maxLen, allowQuotes) == nil {
		return v
	}
	return fallback
}

func lookupRecentRealClientForSite(db *DB, siteID int64) (keepAliveClientIdentity, bool) {
	if db == nil || db.db == nil || siteID <= 0 {
		return keepAliveClientIdentity{}, false
	}
	rows, err := db.db.Query(
		`SELECT client, device_name FROM share_user_sessions
		 WHERE site_id=? AND trim(client)<>''
		 ORDER BY last_seen_at DESC LIMIT 10`,
		siteID,
	)
	if err != nil {
		return keepAliveClientIdentity{}, false
	}
	defer rows.Close()

	var pickedClient, pickedDevice string
	for rows.Next() {
		var cli, dev string
		if rows.Scan(&cli, &dev) != nil {
			continue
		}
		cli = strings.TrimSpace(cli)
		dev = strings.TrimSpace(dev)
		if cli == "" || isBrowserLikeEmbyClient(cli) {
			continue
		}
		if validateCustomUAValue("client", cli, maxCustomClientLen, false) != nil {
			continue
		}
		pickedClient = cli
		pickedDevice = sanitizeKeepAliveHeaderValue(dev, "Desktop", maxCustomClientLen, false)
		break
	}
	_ = rows.Close()
	if pickedClient == "" {
		return keepAliveClientIdentity{}, false
	}

	// Best-effort lookup of the exact User-Agent from recent successful requests on this site.
	var matchedUA string
	clientLower := strings.ToLower(pickedClient)
	firstToken := clientLower
	if fields := strings.Fields(clientLower); len(fields) > 0 {
		firstToken = fields[0]
	}
	if logRows, lerr := db.db.Query(
		`SELECT user_agent FROM request_logs
		 WHERE site_id=? AND status_code>=200 AND status_code<300 AND trim(user_agent)<>''
		 ORDER BY recorded_at_ms DESC LIMIT 40`,
		siteID,
	); lerr == nil {
		for logRows.Next() {
			var ua string
			if logRows.Scan(&ua) != nil {
				continue
			}
			ua = strings.TrimSpace(ua)
			if ua == "" || validateCustomUAValue("user_agent", ua, maxCustomUserAgentLen, true) != nil {
				continue
			}
			uaLower := strings.ToLower(ua)
			if strings.Contains(uaLower, clientLower) || (len(firstToken) >= 3 && strings.Contains(uaLower, firstToken)) {
				matchedUA = ua
				break
			}
		}
		_ = logRows.Close()
	}

	version := extractVersionFromUserAgent(matchedUA)
	if version == "" {
		switch {
		case strings.Contains(clientLower, "infuse"):
			version = "7.7"
		case strings.Contains(clientLower, "hills"):
			version = "1.7.3"
		case strings.Contains(clientLower, "senplayer"):
			version = "5.0"
		case strings.Contains(clientLower, "yamby"):
			version = "1.9.0"
		default:
			version = "1.0.0"
		}
	}
	if matchedUA == "" {
		matchedUA = fmt.Sprintf("%s/%s", pickedClient, version)
	}
	return keepAliveClientIdentity{
		UserAgent:           matchedUA,
		Client:              pickedClient,
		Device:              pickedDevice,
		Version:             version,
		SourceLabel:         fmt.Sprintf("%s / %s（自动复用最近登录）", pickedClient, pickedDevice),
		RespectSiteUAPolicy: true,
	}, true
}

func resolveKeepAliveClientIdentity(db *DB, site Site, cfg SiteKeepAliveConfig) keepAliveClientIdentity {
	profile, err := normalizeKeepAliveClientProfile(cfg.ClientProfile)
	if err != nil {
		profile = keepAliveClientProfileAuto
	}
	if profile == keepAliveClientProfileCustom {
		ua := sanitizeKeepAliveHeaderValue(cfg.CustomUserAgent, "Infuse-Direct/7.7", maxCustomUserAgentLen, true)
		cli := sanitizeKeepAliveHeaderValue(cfg.CustomClient, "Infuse", maxCustomClientLen, false)
		dev := sanitizeKeepAliveHeaderValue(cfg.CustomDevice, "Desktop", maxCustomClientLen, false)
		ver := sanitizeKeepAliveHeaderValue(cfg.CustomVersion, "1.0.0", maxCustomVersionLen, false)
		return keepAliveClientIdentity{
			UserAgent:   ua,
			Client:      cli,
			Device:      dev,
			Version:     ver,
			SourceLabel: fmt.Sprintf("%s / %s（自定义）", cli, dev),
		}
	}
	if profile != keepAliveClientProfileAuto {
		return presetKeepAliveClientIdentity(profile)
	}
	if sitePolicy, perr := resolveUAHeaderPolicy(site); perr == nil && sitePolicy.Rewrite && sitePolicy.Profile.UserAgent != "" {
		cli := sanitizeKeepAliveHeaderValue(sitePolicy.Profile.Client, "Infuse", maxCustomClientLen, false)
		ver := sanitizeKeepAliveHeaderValue(sitePolicy.Profile.Version, "1.0.0", maxCustomVersionLen, false)
		dev := "Desktop"
		if strings.EqualFold(cli, "Infuse") {
			dev = "Apple TV"
		}
		return keepAliveClientIdentity{
			UserAgent:           sitePolicy.Profile.UserAgent,
			Client:              cli,
			Device:              dev,
			Version:             ver,
			SourceLabel:         fmt.Sprintf("%s（跟随站点 UA）", cli),
			RespectSiteUAPolicy: true,
		}
	}
	if recent, ok := lookupRecentRealClientForSite(db, site.ID); ok {
		return recent
	}
	fallback := presetKeepAliveClientIdentity(keepAliveClientProfileInfuse)
	fallback.SourceLabel = "Infuse / Apple TV（自动默认）"
	fallback.RespectSiteUAPolicy = true
	return fallback
}

func extractKeepAliveHTTPErrorReason(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return ""
	}
	var payload map[string]any
	if strings.HasPrefix(trimmed, "{") && json.Unmarshal([]byte(trimmed), &payload) == nil {
		for _, key := range []string{"message", "Message", "error", "Error", "detail", "Detail"} {
			if s, ok := payload[key].(string); ok && strings.TrimSpace(s) != "" {
				trimmed = strings.TrimSpace(s)
				break
			}
		}
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "<!doctype") || strings.Contains(lower, "<html") {
		if start := strings.Index(lower, "<title>"); start >= 0 {
			rest := trimmed[start+len("<title>"):]
			if end := strings.Index(strings.ToLower(rest), "</title>"); end >= 0 {
				trimmed = strings.TrimSpace(rest[:end])
			} else {
				return ""
			}
		} else {
			return ""
		}
	}
	var b strings.Builder
	lastSpace := false
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if r == ' ' {
			if !lastSpace {
				b.WriteRune(r)
				lastSpace = true
			}
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	runes := []rune(clean)
	if len(runes) > 100 {
		clean = string(runes[:100]) + "…"
	}
	return clean
}

func formatKeepAliveAuthRejectedMessage(statusCode int, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason != "" {
		if statusCode == http.StatusForbidden {
			return fmt.Sprintf("源站登录被拒（HTTP 403：%s），请尝试切换保活模拟客户端或检查账号状态", reason)
		}
		return fmt.Sprintf("源站登录被拒（HTTP %d：%s），请检查账号密码或是否已封禁", statusCode, reason)
	}
	return fmt.Sprintf("源站登录被拒（HTTP %d），请检查账号密码或是否已封禁", statusCode)
}

func normalizeKeepAliveMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", keepAliveModeStream:
		return keepAliveModeStream, nil
	case keepAliveModeLogin:
		return keepAliveModeLogin, nil
	default:
		return "", errors.New("保活方式仅支持 stream（真实拉流播放）或 login（轻量登录）")
	}
}

func keepAliveJitter(maxOffset time.Duration) time.Duration {
	if maxOffset <= 0 {
		return 0
	}
	span := maxOffset.Nanoseconds() * 2
	if span <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(span))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64()) - maxOffset
}

func (d *DB) getSiteKeepAliveConfig(siteID int64) SiteKeepAliveConfig {
	cfg := defaultSiteKeepAliveConfig(siteID)
	if d == nil || d.db == nil || siteID <= 0 {
		return cfg
	}
	var enabled int
	err := d.db.QueryRow(
		`SELECT enabled, mode, interval_days, play_minutes, max_rate_kbps,
		        client_profile, custom_user_agent, custom_client, custom_device, custom_version,
		        next_run_at, last_run_at, last_status, last_message
		 FROM site_keepalive_settings WHERE site_id=?`,
		siteID,
	).Scan(
		&enabled, &cfg.Mode, &cfg.IntervalDay, &cfg.PlayMinutes, &cfg.MaxRateKBps,
		&cfg.ClientProfile, &cfg.CustomUserAgent, &cfg.CustomClient, &cfg.CustomDevice, &cfg.CustomVersion,
		&cfg.NextRunAt, &cfg.LastRunAt, &cfg.LastStatus, &cfg.LastMessage,
	)
	if err != nil {
		return cfg
	}
	cfg.Enabled = enabled != 0
	if cfg.Mode != keepAliveModeLogin {
		cfg.Mode = keepAliveModeStream
	}
	if p, perr := normalizeKeepAliveClientProfile(cfg.ClientProfile); perr == nil {
		cfg.ClientProfile = p
	} else {
		cfg.ClientProfile = keepAliveClientProfileAuto
	}
	if cfg.IntervalDay < keepAliveMinIntervalDays || cfg.IntervalDay > keepAliveMaxIntervalDays {
		cfg.IntervalDay = keepAliveDefaultIntervalDays
	}
	if cfg.PlayMinutes < keepAliveMinPlayMinutes || cfg.PlayMinutes > keepAliveMaxPlayMinutes {
		cfg.PlayMinutes = keepAliveDefaultPlayMinutes
	}
	if cfg.MaxRateKBps < keepAliveMinMaxRateKBps || cfg.MaxRateKBps > keepAliveMaxMaxRateKBps {
		cfg.MaxRateKBps = keepAliveDefaultMaxRateKBps
	}
	return cfg
}

func (d *DB) saveSiteKeepAliveConfig(siteID int64, in SiteKeepAliveInput, now time.Time) (SiteKeepAliveConfig, error) {
	if d == nil || d.db == nil || siteID <= 0 {
		return SiteKeepAliveConfig{}, errors.New("无效的站点 ID")
	}
	if _, err := d.GetSite(siteID); err != nil {
		return SiteKeepAliveConfig{}, err
	}
	cur := d.getSiteKeepAliveConfig(siteID)
	wasEnabled := cur.Enabled
	prevInterval := cur.IntervalDay

	if in.Enabled != nil {
		cur.Enabled = *in.Enabled
	}
	if strings.TrimSpace(in.Mode) != "" {
		mode, err := normalizeKeepAliveMode(in.Mode)
		if err != nil {
			return SiteKeepAliveConfig{}, err
		}
		cur.Mode = mode
	}
	if in.IntervalDay != nil {
		if *in.IntervalDay < keepAliveMinIntervalDays || *in.IntervalDay > keepAliveMaxIntervalDays {
			return SiteKeepAliveConfig{}, fmt.Errorf("固定保活周期应为 %d–%d 天", keepAliveMinIntervalDays, keepAliveMaxIntervalDays)
		}
		cur.IntervalDay = *in.IntervalDay
	}
	if in.PlayMinutes != nil {
		if *in.PlayMinutes < keepAliveMinPlayMinutes || *in.PlayMinutes > keepAliveMaxPlayMinutes {
			return SiteKeepAliveConfig{}, fmt.Errorf("拉流播放时长应为 %d–%d 分钟", keepAliveMinPlayMinutes, keepAliveMaxPlayMinutes)
		}
		cur.PlayMinutes = *in.PlayMinutes
	}
	if in.MaxRateKBps != nil {
		if *in.MaxRateKBps < keepAliveMinMaxRateKBps || *in.MaxRateKBps > keepAliveMaxMaxRateKBps {
			return SiteKeepAliveConfig{}, fmt.Errorf("限速上限应为 %d–%d KB/s", keepAliveMinMaxRateKBps, keepAliveMaxMaxRateKBps)
		}
		cur.MaxRateKBps = *in.MaxRateKBps
	}
	if in.ClientProfile != nil {
		profile, err := normalizeKeepAliveClientProfile(*in.ClientProfile)
		if err != nil {
			return SiteKeepAliveConfig{}, err
		}
		cur.ClientProfile = profile
	}
	if in.CustomUserAgent != nil {
		cur.CustomUserAgent = strings.TrimSpace(*in.CustomUserAgent)
	}
	if in.CustomClient != nil {
		cur.CustomClient = strings.TrimSpace(*in.CustomClient)
	}
	if in.CustomDevice != nil {
		cur.CustomDevice = strings.TrimSpace(*in.CustomDevice)
	}
	if in.CustomVersion != nil {
		cur.CustomVersion = strings.TrimSpace(*in.CustomVersion)
	}
	if cur.ClientProfile == keepAliveClientProfileCustom {
		if err := validateCustomUAValue("user_agent", cur.CustomUserAgent, maxCustomUserAgentLen, true); err != nil {
			return SiteKeepAliveConfig{}, fmt.Errorf("自定义保活 User-Agent 无效：%w", err)
		}
		if err := validateCustomUAValue("client", cur.CustomClient, maxCustomClientLen, false); err != nil {
			return SiteKeepAliveConfig{}, fmt.Errorf("自定义保活客户端名称无效：%w", err)
		}
		if cur.CustomDevice != "" {
			if err := validateCustomUAValue("device", cur.CustomDevice, maxCustomClientLen, false); err != nil {
				return SiteKeepAliveConfig{}, fmt.Errorf("自定义保活设备名无效：%w", err)
			}
		}
		if cur.CustomVersion != "" {
			if err := validateCustomUAValue("version", cur.CustomVersion, maxCustomVersionLen, false); err != nil {
				return SiteKeepAliveConfig{}, fmt.Errorf("自定义保活版本号无效：%w", err)
			}
		}
	} else {
		cur.CustomUserAgent = ""
		cur.CustomClient = ""
		cur.CustomDevice = ""
		cur.CustomVersion = ""
	}

	if cur.Enabled {
		if !wasEnabled || cur.NextRunAt == "" || prevInterval != cur.IntervalDay {
			nextAt := now.UTC().Add(time.Duration(cur.IntervalDay)*24*time.Hour + keepAliveJitter(15*time.Minute))
			cur.NextRunAt = nextAt.Format(time.RFC3339)
		}
	} else {
		cur.NextRunAt = ""
	}

	if _, err := d.db.Exec(
		`INSERT INTO site_keepalive_settings(site_id, enabled, mode, interval_days, play_minutes, max_rate_kbps, client_profile, custom_user_agent, custom_client, custom_device, custom_version, next_run_at, last_run_at, last_status, last_message, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(site_id) DO UPDATE SET
			enabled=excluded.enabled,
			mode=excluded.mode,
			interval_days=excluded.interval_days,
			play_minutes=excluded.play_minutes,
			max_rate_kbps=excluded.max_rate_kbps,
			client_profile=excluded.client_profile,
			custom_user_agent=excluded.custom_user_agent,
			custom_client=excluded.custom_client,
			custom_device=excluded.custom_device,
			custom_version=excluded.custom_version,
			next_run_at=excluded.next_run_at,
			updated_at=CURRENT_TIMESTAMP`,
		siteID, sqliteBool(cur.Enabled), cur.Mode, cur.IntervalDay, cur.PlayMinutes, cur.MaxRateKBps,
		cur.ClientProfile, cur.CustomUserAgent, cur.CustomClient, cur.CustomDevice, cur.CustomVersion,
		cur.NextRunAt, cur.LastRunAt, cur.LastStatus, cur.LastMessage,
	); err != nil {
		return SiteKeepAliveConfig{}, err
	}
	return d.getSiteKeepAliveConfig(siteID), nil
}

func (d *DB) updateSiteKeepAliveRunResult(siteID int64, runAt, status, message, nextRunAt string) {
	if d == nil || d.db == nil || siteID <= 0 {
		return
	}
	cfg := d.getSiteKeepAliveConfig(siteID)
	if len(message) > 512 {
		message = message[:512]
	}
	_, _ = d.db.Exec(
		`INSERT INTO site_keepalive_settings(site_id, enabled, mode, interval_days, play_minutes, max_rate_kbps, client_profile, custom_user_agent, custom_client, custom_device, custom_version, next_run_at, last_run_at, last_status, last_message, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(site_id) DO UPDATE SET
			next_run_at=excluded.next_run_at,
			last_run_at=excluded.last_run_at,
			last_status=excluded.last_status,
			last_message=excluded.last_message,
			updated_at=CURRENT_TIMESTAMP`,
		siteID, sqliteBool(cfg.Enabled), cfg.Mode, cfg.IntervalDay, cfg.PlayMinutes, cfg.MaxRateKBps,
		cfg.ClientProfile, cfg.CustomUserAgent, cfg.CustomClient, cfg.CustomDevice, cfg.CustomVersion,
		nextRunAt, runAt, status, message,
	)
}

func (d *DB) setSiteKeepAliveNextRun(siteID int64, nextRunAt string) {
	if d == nil || d.db == nil || siteID <= 0 {
		return
	}
	_, _ = d.db.Exec(
		`UPDATE site_keepalive_settings SET next_run_at=?, updated_at=CURRENT_TIMESTAMP WHERE site_id=?`,
		nextRunAt, siteID,
	)
}

func (d *DB) ensureKeepAliveAccountDeviceID(siteID, accountID int64) string {
	if d == nil || d.db == nil || accountID <= 0 {
		return newNeutralEmbyDeviceID()
	}
	var existing string
	if err := d.db.QueryRow(`SELECT device_id FROM site_keepalive_accounts WHERE account_id=?`, accountID).Scan(&existing); err == nil && strings.TrimSpace(existing) != "" {
		return strings.TrimSpace(existing)
	}
	deviceID := newNeutralEmbyDeviceID()
	_, _ = d.db.Exec(
		`INSERT INTO site_keepalive_accounts(account_id, site_id, device_id, updated_at) VALUES(?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(account_id) DO UPDATE SET
			site_id=excluded.site_id,
			device_id=CASE WHEN site_keepalive_accounts.device_id='' THEN excluded.device_id ELSE site_keepalive_accounts.device_id END,
			updated_at=CURRENT_TIMESTAMP`,
		accountID, siteID, deviceID,
	)
	var saved string
	if err := d.db.QueryRow(`SELECT device_id FROM site_keepalive_accounts WHERE account_id=?`, accountID).Scan(&saved); err == nil && strings.TrimSpace(saved) != "" {
		return strings.TrimSpace(saved)
	}
	return deviceID
}

func (d *DB) recordKeepAliveAccountResult(siteID, accountID int64, deviceID, runAt, status, message, itemName string, durationSec, bytesRead int64) {
	if d == nil || d.db == nil || accountID <= 0 {
		return
	}
	if len(message) > 512 {
		message = message[:512]
	}
	if len(itemName) > 256 {
		itemName = itemName[:256]
	}
	_, _ = d.db.Exec(
		`INSERT INTO site_keepalive_accounts(account_id, site_id, device_id, last_run_at, last_status, last_message, last_item_name, last_duration_sec, last_bytes, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(account_id) DO UPDATE SET
			site_id=excluded.site_id,
			device_id=CASE WHEN site_keepalive_accounts.device_id='' THEN excluded.device_id ELSE site_keepalive_accounts.device_id END,
			last_run_at=excluded.last_run_at,
			last_status=excluded.last_status,
			last_message=excluded.last_message,
			last_item_name=excluded.last_item_name,
			last_duration_sec=excluded.last_duration_sec,
			last_bytes=excluded.last_bytes,
			updated_at=CURRENT_TIMESTAMP`,
		accountID, siteID, deviceID, runAt, status, message, itemName, durationSec, bytesRead,
	)
}

func (d *DB) listSiteKeepAliveAccountStates(siteID int64) map[int64]SiteKeepAliveAccountStatus {
	out := make(map[int64]SiteKeepAliveAccountStatus)
	if d == nil || d.db == nil || siteID <= 0 {
		return out
	}
	rows, err := d.db.Query(
		`SELECT account_id, device_id, last_run_at, last_status, last_message, last_item_name, last_duration_sec, last_bytes
		 FROM site_keepalive_accounts WHERE site_id=?`,
		siteID,
	)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var s SiteKeepAliveAccountStatus
		if rows.Scan(&s.AccountID, &s.DeviceID, &s.LastRunAt, &s.LastStatus, &s.LastMessage, &s.LastItemName, &s.LastDurationSec, &s.LastBytes) == nil {
			out[s.AccountID] = s
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Keep-alive manager & scheduler

type keepAliveRunState struct {
	siteID         int64
	mode           string
	startedAt      time.Time
	cancel         context.CancelFunc
	preempted      atomic.Bool
	stoppedManual  atomic.Bool
	currentAccount atomic.Value // string
	done           chan struct{}
}

type siteKeepAliveManager struct {
	db *DB
	pm *ProxyManager

	mu     sync.Mutex
	active map[int64]*keepAliveRunState
	base   context.Context

	// Testable overrides (zero uses production defaults).
	nowFunc              func() time.Time
	playDurationOverride time.Duration
	progressInterval     time.Duration
	alertSender          func(ctx context.Context, site Site, summary string)
	transportOverride    http.RoundTripper
}

func newSiteKeepAliveManager(db *DB, pm *ProxyManager) *siteKeepAliveManager {
	return &siteKeepAliveManager{
		db:     db,
		pm:     pm,
		active: make(map[int64]*keepAliveRunState),
		base:   context.Background(),
	}
}

func (m *siteKeepAliveManager) now() time.Time {
	if m != nil && m.nowFunc != nil {
		return m.nowFunc()
	}
	return time.Now()
}

func (m *siteKeepAliveManager) effectivePlayDuration(cfg SiteKeepAliveConfig) time.Duration {
	if m != nil && m.playDurationOverride > 0 {
		return m.playDurationOverride
	}
	mins := cfg.PlayMinutes
	if mins < keepAliveMinPlayMinutes {
		mins = keepAliveDefaultPlayMinutes
	}
	return time.Duration(mins) * time.Minute
}

func (m *siteKeepAliveManager) effectiveProgressInterval() time.Duration {
	if m != nil && m.progressInterval > 0 {
		return m.progressInterval
	}
	return keepAliveProgressInterval
}

func (m *siteKeepAliveManager) runScheduler(ctx context.Context) {
	if m == nil || m.db == nil {
		return
	}
	m.mu.Lock()
	m.base = ctx
	m.mu.Unlock()

	initTimer := time.NewTimer(45 * time.Second)
	defer initTimer.Stop()
	ticker := time.NewTicker(keepAliveScheduleTick)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			m.stopAll()
			return
		case <-initTimer.C:
			m.checkDueSites()
		case <-ticker.C:
			m.checkDueSites()
		}
	}
}

func (m *siteKeepAliveManager) stopAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	runs := make([]*keepAliveRunState, 0, len(m.active))
	for _, r := range m.active {
		runs = append(runs, r)
	}
	m.mu.Unlock()
	for _, r := range runs {
		r.cancel()
	}
}

func (m *siteKeepAliveManager) isRunning(siteID int64) (bool, string, time.Time) {
	if m == nil {
		return false, "", time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.active[siteID]
	if run == nil {
		return false, "", time.Time{}
	}
	acc, _ := run.currentAccount.Load().(string)
	return true, acc, run.startedAt
}

// preemptSite immediately yields any active keep-alive on siteID when a real
// user starts playback, releasing the upstream concurrency slot cleanly.
func (m *siteKeepAliveManager) preemptSite(siteID int64) bool {
	if m == nil || siteID <= 0 {
		return false
	}
	m.mu.Lock()
	run := m.active[siteID]
	m.mu.Unlock()
	if run == nil {
		return false
	}
	if run.preempted.CompareAndSwap(false, true) {
		run.cancel()
		return true
	}
	return false
}

func (m *siteKeepAliveManager) stopSite(siteID int64) bool {
	if m == nil || siteID <= 0 {
		return false
	}
	m.mu.Lock()
	run := m.active[siteID]
	m.mu.Unlock()
	if run == nil {
		return false
	}
	run.stoppedManual.Store(true)
	run.cancel()
	return true
}

func (m *siteKeepAliveManager) waitSite(siteID int64, timeout time.Duration) bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	run := m.active[siteID]
	m.mu.Unlock()
	if run == nil {
		return true
	}
	select {
	case <-run.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (m *siteKeepAliveManager) checkDueSites() {
	if m == nil || m.db == nil {
		return
	}
	sites, err := m.db.ListSites()
	if err != nil {
		return
	}
	now := m.now().UTC()
	for _, site := range sites {
		if !site.Enabled {
			continue
		}
		cfg := m.db.getSiteKeepAliveConfig(site.ID)
		if !cfg.Enabled {
			continue
		}
		if cfg.NextRunAt == "" {
			next := now.Add(time.Duration(cfg.IntervalDay)*24*time.Hour + keepAliveJitter(15*time.Minute))
			m.db.setSiteKeepAliveNextRun(site.ID, next.Format(time.RFC3339))
			continue
		}
		nextAt, err := time.Parse(time.RFC3339, cfg.NextRunAt)
		if err != nil {
			next := now.Add(time.Duration(cfg.IntervalDay) * 24 * time.Hour)
			m.db.setSiteKeepAliveNextRun(site.ID, next.Format(time.RFC3339))
			continue
		}
		if now.Before(nextAt) {
			continue
		}
		// Never skip a fixed scheduled keep-alive just because a user watched recently;
		// only defer briefly if a real user is actively watching RIGHT NOW so we don't
		// collide with their active playback slot.
		if m.pm != nil && m.pm.shares != nil && m.pm.shares.hasActiveViewerOnSite(site.ID, now) {
			m.db.setSiteKeepAliveNextRun(site.ID, now.Add(keepAliveBusyDeferDelay).Format(time.RFC3339))
			continue
		}
		_ = m.triggerSite(site.ID, false)
	}
}

func (m *siteKeepAliveManager) triggerAllEnabled() (started int, skipped int) {
	if m == nil || m.db == nil {
		return 0, 0
	}
	sites, err := m.db.ListSites()
	if err != nil {
		return 0, 0
	}
	for _, site := range sites {
		cfg := m.db.getSiteKeepAliveConfig(site.ID)
		if !cfg.Enabled {
			continue
		}
		if err := m.triggerSite(site.ID, true); err != nil {
			skipped++
		} else {
			started++
		}
	}
	return started, skipped
}

func (m *siteKeepAliveManager) triggerSite(siteID int64, manual bool) error {
	if m == nil || m.db == nil {
		return errors.New("保活模块未初始化")
	}
	site, err := m.db.GetSite(siteID)
	if err != nil {
		return errors.New("站点不存在")
	}
	accounts, err := m.db.listSiteAccounts(siteID)
	if err != nil {
		return fmt.Errorf("读取站点账号失败: %w", err)
	}
	eligible := 0
	for _, acc := range accounts {
		if strings.TrimSpace(acc.Username) != "" && acc.PasswordSet {
			eligible++
		}
	}
	if eligible == 0 {
		return errors.New("该站点尚未保存带密码的源站账号，无法执行保活")
	}

	cfg := m.db.getSiteKeepAliveConfig(siteID)
	m.mu.Lock()
	if _, exists := m.active[siteID]; exists {
		m.mu.Unlock()
		return errors.New("该站点正在执行保活任务中")
	}
	parent := m.base
	if parent == nil {
		parent = context.Background()
	}
	runCtx, cancel := context.WithCancel(parent)
	state := &keepAliveRunState{
		siteID:    siteID,
		mode:      cfg.Mode,
		startedAt: m.now().UTC(),
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	m.active[siteID] = state
	m.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			m.mu.Lock()
			if m.active[siteID] == state {
				delete(m.active, siteID)
			}
			m.mu.Unlock()
			close(state.done)
		}()
		m.executeSiteKeepAlive(runCtx, state, *site, cfg, accounts, manual)
	}()
	return nil
}

func (m *siteKeepAliveManager) getSiteStatus(siteID int64) (*SiteKeepAliveStatus, error) {
	if m == nil || m.db == nil {
		return nil, errors.New("保活模块未初始化")
	}
	site, err := m.db.GetSite(siteID)
	if err != nil {
		return nil, err
	}
	return m.buildSiteStatus(*site), nil
}

func (m *siteKeepAliveManager) listSiteStatuses() ([]SiteKeepAliveStatus, error) {
	if m == nil || m.db == nil {
		return []SiteKeepAliveStatus{}, nil
	}
	sites, err := m.db.ListSites()
	if err != nil {
		return nil, err
	}
	out := make([]SiteKeepAliveStatus, 0, len(sites))
	for _, site := range sites {
		out = append(out, *m.buildSiteStatus(site))
	}
	return out, nil
}

func (m *siteKeepAliveManager) buildSiteStatus(site Site) *SiteKeepAliveStatus {
	cfg := m.db.getSiteKeepAliveConfig(site.ID)
	accounts, _ := m.db.listSiteAccounts(site.ID)
	states := m.db.listSiteKeepAliveAccountStates(site.ID)
	running, runningAcc, runningSince := m.isRunning(site.ID)

	resolvedIdentity := resolveKeepAliveClientIdentity(m.db, site, cfg)

	status := &SiteKeepAliveStatus{
		SiteKeepAliveConfig: cfg,
		SiteName:            site.Name,
		SiteEnabled:         site.Enabled,
		ResolvedClient:      resolvedIdentity.SourceLabel,
		Running:             running,
		RunningAccount:      runningAcc,
		Accounts:            make([]SiteKeepAliveAccountStatus, 0, len(accounts)),
	}
	if running && !runningSince.IsZero() {
		status.RunningSince = runningSince.UTC().Format(time.RFC3339)
	}
	for _, acc := range accounts {
		row := states[acc.ID]
		row.AccountID = acc.ID
		row.AccountName = acc.AccountName
		row.Username = acc.Username
		row.PasswordSet = acc.PasswordSet
		if strings.TrimSpace(acc.Username) != "" && acc.PasswordSet {
			status.EligibleCount++
		}
		status.Accounts = append(status.Accounts, row)
	}
	return status
}

func (m *siteKeepAliveManager) saveSiteConfig(siteID int64, in SiteKeepAliveInput) (*SiteKeepAliveStatus, error) {
	if m == nil || m.db == nil {
		return nil, errors.New("保活模块未初始化")
	}
	if _, err := m.db.saveSiteKeepAliveConfig(siteID, in, m.now()); err != nil {
		return nil, err
	}
	return m.getSiteStatus(siteID)
}

// ---------------------------------------------------------------------------
// Execution engine

type keepAliveTransportBundle struct {
	transport http.RoundTripper
	target    *url.URL
	policy    UAHeaderPolicy
	headers   upstreamHeaderPolicy
	cleanup   func()
}

func (m *siteKeepAliveManager) resolveSiteTransport(site Site) (*keepAliveTransportBundle, error) {
	if m.pm != nil {
		m.pm.mu.RLock()
		inst := m.pm.proxies[site.ID]
		m.pm.mu.RUnlock()
		if inst != nil && inst.egressTransport != nil && inst.upstreamTarget != nil {
			tr := inst.egressTransport
			if m.transportOverride != nil {
				tr = m.transportOverride
			}
			return &keepAliveTransportBundle{
				transport: tr,
				target:    inst.upstreamTarget,
				policy:    inst.uaPolicy,
				headers:   inst.configuredHeaders,
				cleanup:   func() {},
			}, nil
		}
	}
	target, err := normalizeTargetURL(site.TargetURL)
	if err != nil {
		return nil, fmt.Errorf("站点目标地址无效: %w", err)
	}
	policy, err := resolveUAHeaderPolicy(site)
	if err != nil {
		policy = UAHeaderPolicy{}
	}
	var key []byte
	if m.pm != nil {
		key = m.pm.upstreamHeaderKey
	}
	configuredHeaders, err := resolveUpstreamHeaderPolicy(site.StoredUpstreamHeaders, key, target)
	if err != nil {
		configuredHeaders = upstreamHeaderPolicy{}
	}
	if m.transportOverride != nil {
		return &keepAliveTransportBundle{
			transport: m.transportOverride,
			target:    target,
			policy:    policy,
			headers:   configuredHeaders,
			cleanup:   func() {},
		}, nil
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSClientConfig = secureTLSConfig("")
	base.ForceAttemptHTTP2 = false
	base.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	base.ResponseHeaderTimeout = 30 * time.Second
	return &keepAliveTransportBundle{
		transport: &edgeEgressTransport{base: base},
		target:    target,
		policy:    policy,
		headers:   configuredHeaders,
		cleanup:   base.CloseIdleConnections,
	}, nil
}

func (m *siteKeepAliveManager) executeSiteKeepAlive(ctx context.Context, state *keepAliveRunState, site Site, cfg SiteKeepAliveConfig, accounts []storedSiteAccount, manual bool) {
	now := m.now().UTC()
	runAt := now.Format(time.RFC3339)

	nextSchedule := func(base time.Time) string {
		if !cfg.Enabled {
			return ""
		}
		return base.UTC().Add(time.Duration(cfg.IntervalDay)*24*time.Hour + keepAliveJitter(15*time.Minute)).Format(time.RFC3339)
	}

	bundle, err := m.resolveSiteTransport(site)
	if err != nil {
		msg := "初始化回源通道失败：" + err.Error()
		m.db.updateSiteKeepAliveRunResult(site.ID, runAt, "failed", msg, nextSchedule(m.now()))
		m.notifyFailure(site, msg)
		return
	}
	defer bundle.cleanup()

	// Strict edge_full Fail-Closed: NEVER fall back to master IP.
	egressCtx := ctx
	var egressTarget edgeEgressTarget
	hasEgressTarget := false
	if site.EdgeRoutingMode == edgeRoutingModeEdgeFull {
		decision, _, edgeErr := resolveEdgeFullDecision(m.pm, site, "", 0, true)
		if edgeErr != nil {
			msg := "绑定的从机离线或不可用，为保护源站账号安全已中止保活（未回落主控 IP）"
			m.db.updateSiteKeepAliveRunResult(site.ID, runAt, "failed", msg, nextSchedule(m.now()))
			m.notifyFailure(site, msg)
			return
		}
		if decision.NodeID > 0 {
			egressTarget = edgeEgressTarget{
				NodeID:    decision.NodeID,
				NodeName:  decision.NodeName,
				PublicURL: decision.PublicURL,
				Token:     decision.Token,
			}
			hasEgressTarget = true
			egressCtx = withEdgeEgressTarget(egressCtx, egressTarget)
		}
	}

	var okCount, failCount int
	var failDetails []string
	preempted := false
	stoppedManual := false

	for _, acc := range accounts {
		if strings.TrimSpace(acc.Username) == "" || !acc.PasswordSet {
			continue
		}
		if state.preempted.Load() {
			preempted = true
			break
		}
		if state.stoppedManual.Load() {
			stoppedManual = true
			break
		}
		if ctx.Err() != nil {
			break
		}
		label := firstNonEmptyString(acc.AccountName, acc.Username)
		state.currentAccount.Store(label)

		password, decErr := decryptSiteAccountSecret(acc.PasswordCiphertext)
		if decErr != nil || password == "" {
			failCount++
			msg := "密码解密失败或为空"
			m.db.recordKeepAliveAccountResult(site.ID, acc.ID, "", m.now().UTC().Format(time.RFC3339), "failed", msg, "", 0, 0)
			failDetails = append(failDetails, fmt.Sprintf("%s：%s", label, msg))
			continue
		}

		deviceID := m.db.ensureKeepAliveAccountDeviceID(site.ID, acc.ID)
		identity := resolveKeepAliveClientIdentity(m.db, site, cfg)
		res := m.runAccountKeepAlive(egressCtx, state, bundle, hasEgressTarget, egressTarget, cfg, identity, acc.Username, password, deviceID)
		finishedAt := m.now().UTC().Format(time.RFC3339)

		switch res.status {
		case "ok":
			okCount++
			m.db.recordKeepAliveAccountResult(site.ID, acc.ID, deviceID, finishedAt, "ok", res.message, res.itemName, res.durationSec, res.bytesRead)
		case "preempted":
			preempted = true
			m.db.recordKeepAliveAccountResult(site.ID, acc.ID, deviceID, finishedAt, "preempted", res.message, res.itemName, res.durationSec, res.bytesRead)
		case "stopped":
			stoppedManual = true
			m.db.recordKeepAliveAccountResult(site.ID, acc.ID, deviceID, finishedAt, "stopped", res.message, res.itemName, res.durationSec, res.bytesRead)
		default:
			failCount++
			m.db.recordKeepAliveAccountResult(site.ID, acc.ID, deviceID, finishedAt, "failed", res.message, res.itemName, res.durationSec, res.bytesRead)
			failDetails = append(failDetails, fmt.Sprintf("%s：%s", label, res.message))
		}
		if preempted || stoppedManual {
			break
		}
	}

	finishedNow := m.now().UTC()
	switch {
	case preempted:
		nextAt := ""
		if cfg.Enabled {
			nextAt = finishedNow.Add(keepAlivePreemptRetryDelay).Format(time.RFC3339)
		}
		msg := "检测到真人开始播放，已主动停止保活并释放连接，1 小时后自动重试"
		m.db.updateSiteKeepAliveRunResult(site.ID, finishedNow.Format(time.RFC3339), "preempted", msg, nextAt)
	case stoppedManual:
		msg := "已手动停止本次保活"
		m.db.updateSiteKeepAliveRunResult(site.ID, finishedNow.Format(time.RFC3339), "stopped", msg, nextSchedule(finishedNow))
	case failCount > 0:
		msg := fmt.Sprintf("成功 %d / 失败 %d：%s", okCount, failCount, strings.Join(failDetails, "；"))
		m.db.updateSiteKeepAliveRunResult(site.ID, finishedNow.Format(time.RFC3339), "failed", msg, nextSchedule(finishedNow))
		m.notifyFailure(site, msg)
	case okCount > 0:
		modeLabel := fmt.Sprintf("拉流播放 %d 分钟", cfg.PlayMinutes)
		if cfg.Mode == keepAliveModeLogin {
			modeLabel = "轻量登录"
		}
		prefix := "定时保活"
		if manual {
			prefix = "手动保活"
		}
		msg := fmt.Sprintf("%s完成（%s），共保活 %d 个账号", prefix, modeLabel, okCount)
		m.db.updateSiteKeepAliveRunResult(site.ID, finishedNow.Format(time.RFC3339), "ok", msg, nextSchedule(finishedNow))
	default:
		msg := "没有可保活的账号"
		m.db.updateSiteKeepAliveRunResult(site.ID, finishedNow.Format(time.RFC3339), "failed", msg, nextSchedule(finishedNow))
	}
}

type keepAliveAccountResult struct {
	status      string
	message     string
	itemName    string
	durationSec int64
	bytesRead   int64
}

type keepAliveMediaItem struct {
	ID           string
	Name         string
	RunTimeTicks int64
	Bitrate      int64
	MediaSource  string
	Container    string
}

func (m *siteKeepAliveManager) runAccountKeepAlive(
	ctx context.Context,
	state *keepAliveRunState,
	bundle *keepAliveTransportBundle,
	hasEgress bool,
	egress edgeEgressTarget,
	cfg SiteKeepAliveConfig,
	identity keepAliveClientIdentity,
	username, password, deviceID string,
) keepAliveAccountResult {
	apiClient := &http.Client{
		Transport: bundle.transport,
		Timeout:   keepAliveRequestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	cleanupContext := func() (context.Context, context.CancelFunc) {
		c, cancel := context.WithTimeout(context.Background(), keepAliveCleanupTimeout)
		if hasEgress {
			c = withEdgeEgressTarget(c, egress)
		}
		return c, cancel
	}

	if identity.UserAgent == "" {
		identity = presetKeepAliveClientIdentity(keepAliveClientProfileInfuse)
	}
	authHeader := fmt.Sprintf(
		`MediaBrowser Client="%s", Device="%s", DeviceId="%s", Version="%s"`,
		quoteEmbyAuthValue(identity.Client, "Infuse"),
		quoteEmbyAuthValue(identity.Device, "Apple TV"),
		quoteEmbyAuthValue(deviceID, "Apple TV"),
		quoteEmbyAuthValue(identity.Version, "7.7"),
	)

	applyOriginHeaders := func(req *http.Request, token string) {
		req.Header.Set("User-Agent", identity.UserAgent)
		req.Header.Set("X-Emby-Authorization", authHeader)
		if token != "" {
			req.Header.Set("X-Emby-Token", token)
		}
		if identity.RespectSiteUAPolicy {
			applyUAHeaderPolicy(req.Header, bundle.policy)
		}
		bundle.headers.apply(req.Header, req.URL)
	}

	var lastOriginReason string
	doOriginJSON := func(reqCtx context.Context, method, relPath, rawQuery, token string, payload any, out any) (int, error) {
		u := *bundle.target
		u.Path = singleJoiningSlash(bundle.target.Path, relPath)
		u.RawPath = ""
		u.RawQuery = rawQuery
		var bodyReader io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			if err != nil {
				return 0, err
			}
			bodyReader = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(reqCtx, method, u.String(), bodyReader)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Accept-Encoding", "gzip")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		applyOriginHeaders(req, token)

		// #nosec G704 -- target authority comes strictly from configured site target URL and redirects are disabled.
		resp, err := apiClient.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()

		var reader io.Reader = resp.Body
		if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
			if gr, gerr := gzip.NewReader(resp.Body); gerr == nil {
				defer gr.Close()
				reader = gr
			}
		}
		raw, readErr := io.ReadAll(io.LimitReader(reader, keepAliveJSONBodyLimit+1))
		if readErr != nil {
			return resp.StatusCode, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			reason := extractKeepAliveHTTPErrorReason(raw)
			lastOriginReason = reason
			if reason != "" {
				return resp.StatusCode, fmt.Errorf("HTTP %d（%s）", resp.StatusCode, reason)
			}
			return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		lastOriginReason = ""
		if out != nil && len(raw) > 0 && len(raw) <= keepAliveJSONBodyLimit {
			if err := json.Unmarshal(raw, out); err != nil {
				return resp.StatusCode, err
			}
		}
		return resp.StatusCode, nil
	}

	// 1. Authenticate
	var loginResp struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID string `json:"Id"`
		} `json:"User"`
	}
	statusCode, err := doOriginJSON(ctx, http.MethodPost, "/Users/AuthenticateByName", "", "", map[string]string{
		"Username": username,
		"Pw":       password,
	}, &loginResp)
	if err != nil || strings.TrimSpace(loginResp.AccessToken) == "" || strings.TrimSpace(loginResp.User.ID) == "" {
		if state.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占"}
		}
		if state.stoppedManual.Load() {
			return keepAliveAccountResult{status: "stopped", message: "已手动停止"}
		}
		if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
			return keepAliveAccountResult{status: "failed", message: formatKeepAliveAuthRejectedMessage(statusCode, lastOriginReason)}
		}
		if err == nil {
			err = errors.New("未返回有效令牌")
		}
		return keepAliveAccountResult{status: "failed", message: "源站登录失败：" + err.Error()}
	}
	token := strings.TrimSpace(loginResp.AccessToken)
	uid := strings.TrimSpace(loginResp.User.ID)

	// Always logout cleanly using a fresh cleanup context so the upstream session slot is freed.
	defer func() {
		cleanCtx, cancel := cleanupContext()
		defer cancel()
		_, _ = doOriginJSON(cleanCtx, http.MethodPost, "/Sessions/Logout", "", token, nil, nil)
	}()

	// 2. Touch Views (both modes)
	_, _ = doOriginJSON(ctx, http.MethodGet, "/Users/"+url.PathEscape(uid)+"/Views", "", token, nil, nil)

	// Lightweight login mode
	if cfg.Mode == keepAliveModeLogin {
		_, _ = doOriginJSON(ctx, http.MethodGet, "/Users/"+url.PathEscape(uid), "", token, nil, nil)
		_, _ = doOriginJSON(ctx, http.MethodGet, "/Users/"+url.PathEscape(uid)+"/Items/Latest", "Limit=5", token, nil, nil)
		if state.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占"}
		}
		if state.stoppedManual.Load() {
			return keepAliveAccountResult{status: "stopped", message: "已手动停止"}
		}
		return keepAliveAccountResult{status: "ok", message: "轻量登录保活成功"}
	}

	// 3. Real streaming mode: pick a low-bitrate video item
	targetDur := m.effectivePlayDuration(cfg)
	item, pickErr := m.pickKeepAliveMediaItem(ctx, doOriginJSON, uid, token, targetDur)
	if pickErr != nil {
		if state.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占"}
		}
		if state.stoppedManual.Load() {
			return keepAliveAccountResult{status: "stopped", message: "已手动停止"}
		}
		return keepAliveAccountResult{status: "failed", message: "未找到可播放视频：" + pickErr.Error()}
	}

	// 4. Request PlaybackInfo
	playSessionID, mediaSourceID, streamURL, pbErr := m.fetchKeepAlivePlaybackInfo(ctx, doOriginJSON, bundle.target, uid, token, deviceID, item)
	if pbErr != nil {
		if state.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占"}
		}
		if state.stoppedManual.Load() {
			return keepAliveAccountResult{status: "stopped", message: "已手动停止"}
		}
		return keepAliveAccountResult{status: "failed", message: "获取播放信息失败：" + pbErr.Error(), itemName: item.Name}
	}

	// 5. Report Sessions/Playing and guarantee Sessions/Playing/Stopped on exit
	startedAt := m.now()
	var elapsedAtomic atomic.Int64
	_, _ = doOriginJSON(ctx, http.MethodPost, "/Sessions/Playing", "", token, map[string]any{
		"ItemId":        item.ID,
		"MediaSourceId": mediaSourceID,
		"PlaySessionId": playSessionID,
		"PlayMethod":    "DirectStream",
		"CanSeek":       true,
		"IsPaused":      false,
		"PositionTicks": int64(0),
	}, nil)
	defer func() {
		cleanCtx, cancel := cleanupContext()
		defer cancel()
		posTicks := elapsedAtomic.Load() / 100 // nanoseconds -> 100ns Emby ticks
		if posTicks <= 0 {
			posTicks = max(int64(0), m.now().Sub(startedAt).Nanoseconds()/100)
		}
		_, _ = doOriginJSON(cleanCtx, http.MethodPost, "/Sessions/Playing/Stopped", "", token, map[string]any{
			"ItemId":        item.ID,
			"MediaSourceId": mediaSourceID,
			"PlaySessionId": playSessionID,
			"PositionTicks": posTicks,
		}, nil)
	}()

	// 6. Stream real video bytes continuously with rate cap and periodic Progress reports
	streamCtx, streamCancel := context.WithTimeout(ctx, targetDur+2*time.Minute)
	defer streamCancel()
	streamClient := &http.Client{
		Transport: bundle.transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, streamErr := m.openKeepAliveStream(streamCtx, streamClient, bundle, streamURL, token, authHeader, identity, 0)
	if streamErr != nil {
		if state.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占", itemName: item.Name}
		}
		if state.stoppedManual.Load() {
			return keepAliveAccountResult{status: "stopped", message: "已手动停止", itemName: item.Name}
		}
		return keepAliveAccountResult{status: "failed", message: "视频拉流失败：" + streamErr.Error(), itemName: item.Name}
	}
	defer resp.Body.Close()

	rateBytesPerSec := int64(cfg.MaxRateKBps) * 1024
	if rateBytesPerSec <= 0 {
		rateBytesPerSec = keepAliveDefaultMaxRateKBps * 1024
	}
	progressStep := m.effectiveProgressInterval()
	nextProgressAt := startedAt.Add(progressStep)

	buf := make([]byte, keepAliveStreamChunkBytes)
	var totalBytes int64
	streamEOF := false

	for {
		elapsed := m.now().Sub(startedAt)
		elapsedAtomic.Store(elapsed.Nanoseconds())
		if elapsed >= targetDur {
			break
		}
		if state.preempted.Load() {
			return keepAliveAccountResult{
				status:      "preempted",
				message:     "被真人播放抢占，已释放连接",
				itemName:    item.Name,
				durationSec: int64(elapsed.Seconds()),
				bytesRead:   totalBytes,
			}
		}
		if state.stoppedManual.Load() {
			return keepAliveAccountResult{
				status:      "stopped",
				message:     "已手动停止保活",
				itemName:    item.Name,
				durationSec: int64(elapsed.Seconds()),
				bytesRead:   totalBytes,
			}
		}
		if ctx.Err() != nil {
			return keepAliveAccountResult{
				status:      "stopped",
				message:     "保活任务已取消",
				itemName:    item.Name,
				durationSec: int64(elapsed.Seconds()),
				bytesRead:   totalBytes,
			}
		}

		// Send periodic progress heartbeats
		if !m.now().Before(nextProgressAt) {
			posTicks := elapsed.Nanoseconds() / 100
			_, _ = doOriginJSON(ctx, http.MethodPost, "/Sessions/Playing/Progress", "", token, map[string]any{
				"ItemId":        item.ID,
				"MediaSourceId": mediaSourceID,
				"PlaySessionId": playSessionID,
				"PlayMethod":    "DirectStream",
				"CanSeek":       true,
				"IsPaused":      false,
				"PositionTicks": posTicks,
				"EventName":     "TimeUpdate",
			}, nil)
			nextProgressAt = m.now().Add(progressStep)
		}

		if !streamEOF {
			idleTimeout := keepAliveStreamReadIdleTimeout
			if idleTimeout <= 0 {
				idleTimeout = 45 * time.Second
			}
			idleTimer := time.AfterFunc(idleTimeout, func() {
				_ = resp.Body.Close()
			})
			n, rerr := resp.Body.Read(buf)
			idleTimer.Stop()
			if n > 0 {
				totalBytes += int64(n)
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					streamEOF = true
				} else if state.preempted.Load() {
					return keepAliveAccountResult{
						status:      "preempted",
						message:     "被真人播放抢占，已释放连接",
						itemName:    item.Name,
						durationSec: int64(m.now().Sub(startedAt).Seconds()),
						bytesRead:   totalBytes,
					}
				} else if state.stoppedManual.Load() {
					return keepAliveAccountResult{
						status:      "stopped",
						message:     "已手动停止保活",
						itemName:    item.Name,
						durationSec: int64(m.now().Sub(startedAt).Seconds()),
						bytesRead:   totalBytes,
					}
				} else if totalBytes == 0 {
					return keepAliveAccountResult{
						status:      "failed",
						message:     "读取视频流中断：" + rerr.Error(),
						itemName:    item.Name,
						durationSec: int64(m.now().Sub(startedAt).Seconds()),
						bytesRead:   totalBytes,
					}
				} else {
					// Already pulled real stream data; treat late connection reset as EOF and keep reporting progress.
					streamEOF = true
				}
			}

			// Pace reads smoothly to respect max_rate_kbps and spread reading across full duration.
			elapsedNow := m.now().Sub(startedAt)
			expectedDur := time.Duration(float64(totalBytes) / float64(rateBytesPerSec) * float64(time.Second))
			if sleepFor := expectedDur - elapsedNow; sleepFor > 5*time.Millisecond {
				remaining := targetDur - elapsedNow
				if sleepFor > remaining {
					sleepFor = remaining
				}
				if sleepFor > progressStep {
					sleepFor = progressStep
				}
				if !keepAliveSleep(ctx, sleepFor) {
					continue
				}
			}
		} else {
			// Stream reached EOF early (short video); wait in small steps until targetDur finishes.
			remaining := targetDur - m.now().Sub(startedAt)
			waitStep := progressStep
			if remaining < waitStep {
				waitStep = remaining
			}
			if waitStep > 500*time.Millisecond && progressStep > 500*time.Millisecond {
				waitStep = min(waitStep, time.Second)
			}
			if waitStep > 0 {
				_ = keepAliveSleep(ctx, waitStep)
			}
		}
	}

	finalElapsed := m.now().Sub(startedAt)
	elapsedAtomic.Store(finalElapsed.Nanoseconds())
	return keepAliveAccountResult{
		status:      "ok",
		message:     fmt.Sprintf("已真实拉流播放 %s（%s）", item.Name, formatBytesForAlert(totalBytes)),
		itemName:    item.Name,
		durationSec: max(int64(1), int64(finalElapsed.Seconds())),
		bytesRead:   totalBytes,
	}
}

func keepAliveSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type rawKeepAliveItem struct {
	ID           string `json:"Id"`
	Name         string `json:"Name"`
	Type         string `json:"Type"`
	MediaType    string `json:"MediaType"`
	RunTimeTicks int64  `json:"RunTimeTicks"`
	MediaSources []struct {
		ID        string `json:"Id"`
		Bitrate   int64  `json:"Bitrate"`
		Container string `json:"Container"`
	} `json:"MediaSources"`
}

func selectBestKeepAliveItem(items []rawKeepAliveItem, targetDur time.Duration) (keepAliveMediaItem, bool) {
	minTicks := (targetDur + 2*time.Minute).Nanoseconds() / 100
	var bestLong keepAliveMediaItem
	hasLong := false
	var bestAny keepAliveMediaItem
	hasAny := false

	for _, raw := range items {
		id := strings.TrimSpace(raw.ID)
		if id == "" {
			continue
		}
		if raw.MediaType != "" && !strings.EqualFold(raw.MediaType, "Video") {
			continue
		}
		cand := keepAliveMediaItem{
			ID:           id,
			Name:         firstNonEmptyString(raw.Name, id),
			RunTimeTicks: raw.RunTimeTicks,
		}
		if len(raw.MediaSources) > 0 {
			cand.MediaSource = raw.MediaSources[0].ID
			cand.Bitrate = raw.MediaSources[0].Bitrate
			cand.Container = raw.MediaSources[0].Container
			for _, ms := range raw.MediaSources[1:] {
				if ms.Bitrate > 0 && (cand.Bitrate <= 0 || ms.Bitrate < cand.Bitrate) {
					cand.MediaSource = ms.ID
					cand.Bitrate = ms.Bitrate
					cand.Container = ms.Container
				}
			}
		}
		if cand.RunTimeTicks >= minTicks {
			if !hasLong || isLowerBitrateKeepAliveCandidate(cand, bestLong) {
				bestLong = cand
				hasLong = true
			}
		}
		if !hasAny || cand.RunTimeTicks > bestAny.RunTimeTicks ||
			(cand.RunTimeTicks == bestAny.RunTimeTicks && isLowerBitrateKeepAliveCandidate(cand, bestAny)) {
			bestAny = cand
			hasAny = true
		}
	}
	if hasLong {
		return bestLong, true
	}
	return bestAny, hasAny
}

func isLowerBitrateKeepAliveCandidate(a, b keepAliveMediaItem) bool {
	if a.Bitrate > 0 && b.Bitrate > 0 {
		return a.Bitrate < b.Bitrate
	}
	if a.Bitrate > 0 && b.Bitrate <= 0 {
		return true
	}
	return false
}

func (m *siteKeepAliveManager) pickKeepAliveMediaItem(
	ctx context.Context,
	doOriginJSON func(context.Context, string, string, string, string, any, any) (int, error),
	uid, token string,
	targetDur time.Duration,
) (keepAliveMediaItem, error) {
	var listResp struct {
		Items []rawKeepAliveItem `json:"Items"`
	}
	_, err := doOriginJSON(
		ctx,
		http.MethodGet,
		"/Users/"+url.PathEscape(uid)+"/Items",
		"Recursive=true&IncludeItemTypes=Movie,Episode&MediaTypes=Video&Fields=MediaSources&Limit=40&SortBy=DateCreated&SortOrder=Descending",
		token,
		nil,
		&listResp,
	)
	if err == nil {
		if item, ok := selectBestKeepAliveItem(listResp.Items, targetDur); ok {
			return item, nil
		}
	}
	var latest []rawKeepAliveItem
	_, err2 := doOriginJSON(
		ctx,
		http.MethodGet,
		"/Users/"+url.PathEscape(uid)+"/Items/Latest",
		"Limit=20&Fields=MediaSources",
		token,
		nil,
		&latest,
	)
	if err2 == nil {
		if item, ok := selectBestKeepAliveItem(latest, targetDur); ok {
			return item, nil
		}
	}
	if err != nil {
		return keepAliveMediaItem{}, err
	}
	return keepAliveMediaItem{}, errors.New("媒体库中未找到可用视频")
}

func (m *siteKeepAliveManager) fetchKeepAlivePlaybackInfo(
	ctx context.Context,
	doOriginJSON func(context.Context, string, string, string, string, any, any) (int, error),
	target *url.URL,
	uid, token, deviceID string,
	item keepAliveMediaItem,
) (playSessionID, mediaSourceID string, streamURL *url.URL, err error) {
	var pbResp struct {
		PlaySessionID string `json:"PlaySessionId"`
		MediaSources  []struct {
			ID              string `json:"Id"`
			DirectStreamURL string `json:"DirectStreamUrl"`
			Container       string `json:"Container"`
			Bitrate         int64  `json:"Bitrate"`
		} `json:"MediaSources"`
	}
	profile := map[string]any{
		"DeviceProfile": map[string]any{
			"MaxStreamingBitrate": 120000000,
			"DirectPlayProfiles": []map[string]any{
				{"Type": "Video"},
				{"Type": "Audio"},
			},
		},
	}
	q := url.Values{}
	q.Set("UserId", uid)
	q.Set("IsPlayback", "true")
	q.Set("AutoOpenLiveStream", "false")
	_, err = doOriginJSON(ctx, http.MethodPost, "/Items/"+url.PathEscape(item.ID)+"/PlaybackInfo", q.Encode(), token, profile, &pbResp)
	if err != nil {
		return "", "", nil, err
	}
	playSessionID = strings.TrimSpace(pbResp.PlaySessionID)
	if playSessionID == "" {
		playSessionID = newNeutralEmbyDeviceID()
	}
	mediaSourceID = item.MediaSource
	container := item.Container
	var directRel string
	if len(pbResp.MediaSources) > 0 {
		chosen := pbResp.MediaSources[0]
		for _, ms := range pbResp.MediaSources[1:] {
			if ms.Bitrate > 0 && (chosen.Bitrate <= 0 || ms.Bitrate < chosen.Bitrate) {
				chosen = ms
			}
		}
		if strings.TrimSpace(chosen.ID) != "" {
			mediaSourceID = strings.TrimSpace(chosen.ID)
		}
		if strings.TrimSpace(chosen.Container) != "" {
			container = strings.TrimSpace(chosen.Container)
		}
		directRel = strings.TrimSpace(chosen.DirectStreamURL)
	}
	if mediaSourceID == "" {
		mediaSourceID = item.ID
	}

	if directRel != "" {
		parsed, perr := url.Parse(directRel)
		if perr == nil {
			resolved := target.ResolveReference(parsed)
			if keepAliveURLAllowed(ctx, target, resolved) == nil {
				return playSessionID, mediaSourceID, resolved, nil
			}
		}
	}

	u := *target
	streamPath := "/Videos/" + url.PathEscape(item.ID) + "/stream"
	if c := strings.Trim(container, ". /"); c != "" {
		streamPath += "." + url.PathEscape(c)
	}
	u.Path = singleJoiningSlash(target.Path, streamPath)
	u.RawPath = ""
	sq := url.Values{}
	sq.Set("Static", "true")
	sq.Set("MediaSourceId", mediaSourceID)
	sq.Set("PlaySessionId", playSessionID)
	sq.Set("DeviceId", deviceID)
	u.RawQuery = sq.Encode()
	return playSessionID, mediaSourceID, &u, nil
}

var keepAliveStreamReadIdleTimeout = 45 * time.Second

func keepAliveHostIsPrivate(ctx context.Context, host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return !dynamicIPIsPublic(addr.Unmap())
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(lookupCtx, "ip", host)
	if err != nil || len(addrs) == 0 {
		// Fail closed on DNS lookup failures so unreachable/spoofed hosts cannot bypass SSRF checks.
		return true
	}
	for _, addr := range addrs {
		if !dynamicIPIsPublic(addr.Unmap()) {
			return true
		}
	}
	return false
}

func keepAliveResolveCandidateIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, errors.New("空的视频流主机名")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr.Unmap()}, nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(lookupCtx, "ip", host)
	if err != nil || len(addrs) == 0 {
		return nil, errors.New("无法解析视频流重定向目标地址")
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.Unmap())
	}
	return out, nil
}

func keepAliveURLAllowed(ctx context.Context, origin, candidate *url.URL) error {
	if candidate == nil || (candidate.Scheme != "http" && candidate.Scheme != "https") || candidate.Host == "" {
		return errors.New("无效的视频流地址")
	}
	if origin == nil || sameRedirectAuthority(origin, candidate) {
		return nil
	}
	if origin.Scheme == "https" && candidate.Scheme != "https" {
		return errors.New("拒绝跨站 HTTPS 降级为 HTTP")
	}
	originIsLoopback := edgeHostIsLoopback(origin.Hostname())
	originIsPublic := !keepAliveHostIsPrivate(ctx, origin.Hostname())
	addrs, err := keepAliveResolveCandidateIPs(ctx, candidate.Hostname())
	if err != nil {
		if originIsPublic {
			return errors.New("拒绝跳转到无法解析的地址")
		}
		return nil
	}
	for _, addr := range addrs {
		// Unconditionally block link-local / cloud metadata / unspecified addresses on cross-host redirects.
		if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() {
			return errors.New("拒绝跳转到元数据或链路本地地址")
		}
		// Prevent RFC1918/LAN origins from pivoting to localhost/panel loopback.
		if addr.IsLoopback() && !originIsLoopback {
			return errors.New("拒绝跳转到本地回环地址")
		}
		// Public Emby origins must never pivot to private/non-public addresses.
		if originIsPublic && !dynamicIPIsPublic(addr) {
			return errors.New("拒绝跳转到内网或本地地址")
		}
	}
	return nil
}

func (m *siteKeepAliveManager) openKeepAliveStream(
	ctx context.Context,
	client *http.Client,
	bundle *keepAliveTransportBundle,
	initialURL *url.URL,
	token, authHeader string,
	identity keepAliveClientIdentity,
	offset int64,
) (*http.Response, error) {
	ua := strings.TrimSpace(identity.UserAgent)
	if ua == "" {
		ua = presetKeepAliveClientIdentity(keepAliveClientProfileInfuse).UserAgent
	}
	originIsPublic := bundle != nil && bundle.target != nil && !keepAliveHostIsPrivate(ctx, bundle.target.Hostname())
	cur := initialURL
	for hop := 0; hop <= keepAliveMaxRedirects; hop++ {
		if err := keepAliveURLAllowed(ctx, bundle.target, cur); err != nil {
			return nil, err
		}
		sameOrigin := sameRedirectAuthority(bundle.target, cur)
		// #nosec G704 -- stream URL originates from the configured Emby site and redirect hops validate cross-host targets and strip Emby auth headers.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cur.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Accept-Encoding", "identity")
		if offset >= 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		// Only send Emby credentials and custom site headers to the configured origin authority.
		// Cross-host 302 targets (e.g. 115 / Aliyun / CDN) must never receive Emby auth tokens.
		if sameOrigin {
			req.Header.Set("X-Emby-Authorization", authHeader)
			if token != "" {
				req.Header.Set("X-Emby-Token", token)
			}
			if identity.RespectSiteUAPolicy {
				applyUAHeaderPolicy(req.Header, bundle.policy)
			}
			bundle.headers.apply(req.Header, cur)
		}

		// Pin DNS for direct cross-host redirects from public origins (avoids DNS rebinding TOCTOU)
		// while preserving edge-egress or custom mock transports when present.
		var pinnedTr *http.Transport
		var resp *http.Response
		_, isStdTransport := client.Transport.(*http.Transport)
		if !isStdTransport {
			if et, ok := client.Transport.(*edgeEgressTransport); ok && et != nil {
				if _, hasEdgeTarget := ctx.Value(edgeEgressTargetContextKey{}).(edgeEgressTarget); !hasEdgeTarget {
					isStdTransport = true
				}
			}
		}
		if !sameOrigin && originIsPublic && (client.Transport == nil || isStdTransport) {
			if normalized, normErr := normalizeDynamicURL(cur.String()); normErr == nil {
				if localIPs, ipErr := snapshotDynamicInterfaceIPs(net.InterfaceAddrs); ipErr == nil {
					selfPolicy := &dynamicSelfTargetPolicy{
						deniedHosts:    map[string]struct{}{},
						localIPs:       localIPs,
						interfaceAddrs: net.InterfaceAddrs,
					}
					if pinnedIPs, resErr := resolveDynamicURLIPs(ctx, nil, normalized, maxDynamicResolvedIPCount, selfPolicy); resErr == nil {
						dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: -1}
						if tr, trErr := newDynamicTransportWithDialer(normalized, pinnedIPs, dialer.DialContext, selfPolicy); trErr == nil {
							pinnedTr = tr
						}
					}
				}
			}
		}
		if pinnedTr != nil {
			req.Host = cur.Host
			req.Close = true
			resp, err = pinnedTr.RoundTrip(req)
		} else {
			// #nosec G704 -- initialURL is from the configured site upstream and redirect hops validate cross-host targets and strip Emby auth headers.
			resp, err = client.Do(req)
		}
		if err != nil {
			if pinnedTr != nil {
				pinnedTr.CloseIdleConnections()
			}
			return nil, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if pinnedTr != nil {
				pinnedTr.CloseIdleConnections()
			}
			if loc == "" {
				return nil, fmt.Errorf("视频流重定向缺少 Location（HTTP %d）", resp.StatusCode)
			}
			parsedLoc, perr := url.Parse(loc)
			if perr != nil {
				return nil, fmt.Errorf("视频流重定向地址无效: %w", perr)
			}
			next := cur.ResolveReference(parsedLoc)
			if cur.Scheme == "https" && next.Scheme != "https" && !sameRedirectAuthority(bundle.target, next) {
				return nil, errors.New("拒绝视频流重定向 HTTPS 降级为 HTTP")
			}
			cur = next
			continue
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if pinnedTr != nil {
				pinnedTr.CloseIdleConnections()
			}
			return nil, fmt.Errorf("视频流返回 HTTP %d", resp.StatusCode)
		}
		if pinnedTr != nil {
			resp.Body = &transportCloserBody{ReadCloser: resp.Body, transport: pinnedTr}
		}
		return resp, nil
	}
	return nil, errors.New("视频流重定向次数过多")
}

func (m *siteKeepAliveManager) notifyFailure(site Site, summary string) {
	if m == nil {
		return
	}
	if m.alertSender != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		m.alertSender(ctx, site, summary)
		return
	}
	if m.db == nil {
		return
	}
	stored, err := m.db.telegramReportSettings()
	if err != nil || !stored.Configured || strings.TrimSpace(stored.BotTokenCiphertext) == "" {
		return
	}
	botEnabled := stored.Bot != nil && stored.Bot.Enabled
	if !stored.Enabled && !botEnabled {
		return
	}
	botToken, err := decryptTelegramBotToken(stored.BotTokenCiphertext)
	if err != nil || strings.TrimSpace(botToken) == "" {
		return
	}
	text := fmt.Sprintf("⚠️ 云渡源站保活失败\n\n站点：%s\n详情：%s", site.Name, summary)
	keyboard := telegramKeyboard{
		{
			telegramButtonFor("🔄 立即重试", fmt.Sprintf("ka:run:%d", site.ID)),
			telegramButtonFor("💓 查看保活", fmt.Sprintf("ka:site:%d", site.ID)),
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	sentTo := make(map[string]bool)
	if botEnabled {
		for _, adminID := range stored.Bot.AdminIDs {
			key := fmt.Sprintf("%d", adminID)
			if sentTo[key] {
				continue
			}
			sentTo[key] = true
			payload := map[string]any{
				"chat_id":                  adminID,
				"text":                     truncateTelegramText(text, telegramReportMaxMessageBytes),
				"disable_web_page_preview": true,
				"reply_markup":             map[string]any{"inline_keyboard": keyboard},
			}
			if err := telegramAPICall(ctx, telegramBotHTTPClient, botToken, "sendMessage", payload, nil); err != nil {
				log.Printf("keep-alive TG alert to admin %d failed: %v", adminID, err)
			}
		}
	}
	if chatID := strings.TrimSpace(stored.ChatID); chatID != "" && !sentTo[chatID] {
		if err := sendTelegramReport(ctx, botToken, chatID, text); err != nil {
			log.Printf("keep-alive TG report alert failed: %v", err)
		}
	}
}
