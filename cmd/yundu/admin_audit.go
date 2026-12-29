package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type adminSecurityTGMsg struct {
	botToken string
	chatID   string
	message  string
}

var (
	adminSecurityTGOnce sync.Once
	adminSecurityTGCh   chan adminSecurityTGMsg
)

func enqueueAdminSecurityTG(msg adminSecurityTGMsg) {
	adminSecurityTGOnce.Do(func() {
		adminSecurityTGCh = make(chan adminSecurityTGMsg, 64)
		go func() {
			for item := range adminSecurityTGCh {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				if err := sendTelegramReport(ctx, item.botToken, item.chatID, item.message); err != nil {
					log.Printf("admin security TG alert failed: %v", err)
				}
				cancel()
			}
		}()
	})
	select {
	case adminSecurityTGCh <- msg:
	default:
		log.Printf("admin security TG alert queue full, dropping alert")
	}
}

func escapeSQLiteLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

const (
	adminAuditMaxRows          = 2000
	adminLoginFailNotifyWindow = 60 * time.Second
	adminAuditFailMapCap       = 1024
)

const adminSecuritySchemaSQL = `
CREATE TABLE IF NOT EXISTS admin_totp (
	user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	enabled INTEGER NOT NULL DEFAULT 0,
	secret_ciphertext TEXT NOT NULL DEFAULT '',
	pending_secret_ciphertext TEXT NOT NULL DEFAULT '',
	recovery_hashes_json TEXT NOT NULL DEFAULT '[]',
	last_used_step INTEGER NOT NULL DEFAULT 0,
	enabled_at TEXT NOT NULL DEFAULT '',
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS admin_audit_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	actor TEXT NOT NULL DEFAULT '',
	action TEXT NOT NULL,
	category TEXT NOT NULL DEFAULT 'auth',
	target TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'success',
	client_ip TEXT NOT NULL DEFAULT '',
	client_region TEXT NOT NULL DEFAULT '',
	user_agent TEXT NOT NULL DEFAULT '',
	created_at_ms BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_admin_audit_logs_time ON admin_audit_logs(created_at_ms DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_admin_audit_logs_cat_time ON admin_audit_logs(category, created_at_ms DESC, id DESC);
CREATE TABLE IF NOT EXISTS admin_security_settings (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	tg_notify_login INTEGER NOT NULL DEFAULT 1,
	tg_notify_login_failed INTEGER NOT NULL DEFAULT 1,
	tg_notify_sensitive INTEGER NOT NULL DEFAULT 1,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
INSERT OR IGNORE INTO admin_security_settings (id, tg_notify_login, tg_notify_login_failed, tg_notify_sensitive) VALUES (1, 1, 1, 1);
`

func ensureAdminSecuritySchema(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, adminSecuritySchemaSQL)
	return err
}

type AdminAuditLog struct {
	ID           int64  `json:"id"`
	Actor        string `json:"actor"`
	Action       string `json:"action"`
	Category     string `json:"category"`
	Target       string `json:"target"`
	Detail       string `json:"detail"`
	Status       string `json:"status"`
	ClientIP     string `json:"client_ip"`
	ClientRegion string `json:"client_region"`
	UserAgent    string `json:"user_agent"`
	CreatedAtMS  int64  `json:"created_at_ms"`
}

type AdminSecuritySettings struct {
	TGNotifyLogin       bool `json:"tg_notify_login"`
	TGNotifyLoginFailed bool `json:"tg_notify_login_failed"`
	TGNotifySensitive   bool `json:"tg_notify_sensitive"`
	TelegramConfigured  bool `json:"telegram_configured"`
}

func truncateAuditText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

func (d *DB) InsertAdminAuditLog(entry AdminAuditLog) error {
	if d == nil || d.db == nil {
		return nil
	}
	if entry.CreatedAtMS <= 0 {
		entry.CreatedAtMS = time.Now().UnixMilli()
	}
	if entry.Category == "" {
		entry.Category = "auth"
	}
	if entry.Status == "" {
		entry.Status = "success"
	}
	res, err := d.db.Exec(`
		INSERT INTO admin_audit_logs (actor, action, category, target, detail, status, client_ip, client_region, user_agent, created_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		truncateAuditText(entry.Actor, 64),
		truncateAuditText(entry.Action, 64),
		truncateAuditText(entry.Category, 32),
		truncateAuditText(entry.Target, 160),
		truncateAuditText(entry.Detail, 500),
		truncateAuditText(entry.Status, 24),
		truncateAuditText(entry.ClientIP, 64),
		truncateAuditText(entry.ClientRegion, 128),
		truncateAuditText(entry.UserAgent, 256),
		entry.CreatedAtMS,
	)
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil && id%50 == 0 {
		_, _ = d.db.Exec(`
			DELETE FROM admin_audit_logs
			WHERE id <= (SELECT id FROM admin_audit_logs ORDER BY id DESC LIMIT 1 OFFSET ?)`, adminAuditMaxRows)
	}
	return nil
}

func (d *DB) ListAdminAuditLogs(category, status, query string, limit, offset int) ([]AdminAuditLog, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	var where []string
	var args []any
	category = strings.TrimSpace(category)
	if category != "" && category != "all" {
		where = append(where, "category=?")
		args = append(args, category)
	}
	status = strings.TrimSpace(status)
	if status != "" && status != "all" {
		where = append(where, "status=?")
		args = append(args, status)
	}
	query = strings.TrimSpace(query)
	if query != "" {
		query = truncateAuditText(query, 128)
		like := "%" + escapeSQLiteLike(query) + "%"
		where = append(where, "(actor LIKE ? ESCAPE '\\' OR action LIKE ? ESCAPE '\\' OR target LIKE ? ESCAPE '\\' OR detail LIKE ? ESCAPE '\\' OR client_ip LIKE ? ESCAPE '\\' OR client_region LIKE ? ESCAPE '\\')")
		args = append(args, like, like, like, like, like, like)
	}
	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := d.db.QueryRow("SELECT COUNT(*) FROM admin_audit_logs"+clause, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := d.db.Query(`
		SELECT id, actor, action, category, target, detail, status, client_ip, client_region, user_agent, created_at_ms
		FROM admin_audit_logs`+clause+`
		ORDER BY created_at_ms DESC, id DESC
		LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := make([]AdminAuditLog, 0, limit)
	for rows.Next() {
		var it AdminAuditLog
		if err := rows.Scan(&it.ID, &it.Actor, &it.Action, &it.Category, &it.Target, &it.Detail, &it.Status, &it.ClientIP, &it.ClientRegion, &it.UserAgent, &it.CreatedAtMS); err != nil {
			return nil, 0, err
		}
		items = append(items, it)
	}
	return items, total, rows.Err()
}

func (d *DB) getAdminSecuritySettingsWithTG() (AdminSecuritySettings, telegramReportStoredSettings, error) {
	out := AdminSecuritySettings{
		TGNotifyLogin:       true,
		TGNotifyLoginFailed: true,
		TGNotifySensitive:   true,
	}
	var stored telegramReportStoredSettings
	if d == nil || d.db == nil {
		return out, stored, nil
	}
	var login, failed, sensitive int
	err := d.db.QueryRow(`
		SELECT tg_notify_login, tg_notify_login_failed, tg_notify_sensitive
		FROM admin_security_settings
		WHERE id=1`).Scan(&login, &failed, &sensitive)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, stored, err
	}
	if err == nil {
		out.TGNotifyLogin = login != 0
		out.TGNotifyLoginFailed = failed != 0
		out.TGNotifySensitive = sensitive != 0
	}
	if s, tgErr := d.telegramReportSettings(); tgErr == nil {
		stored = s
		if s.Configured && (s.Enabled || (s.Bot != nil && s.Bot.Enabled)) && strings.TrimSpace(s.ChatID) != "" && s.BotTokenCiphertext != "" {
			out.TelegramConfigured = true
		}
	}
	return out, stored, nil
}

func (d *DB) GetAdminSecuritySettings() (AdminSecuritySettings, error) {
	out, _, err := d.getAdminSecuritySettingsWithTG()
	return out, err
}

func (d *DB) SaveAdminSecuritySettings(in AdminSecuritySettings) (AdminSecuritySettings, error) {
	b2i := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	_, err := d.db.Exec(`
		INSERT INTO admin_security_settings (id, tg_notify_login, tg_notify_login_failed, tg_notify_sensitive, updated_at)
		VALUES (1, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET
			tg_notify_login=excluded.tg_notify_login,
			tg_notify_login_failed=excluded.tg_notify_login_failed,
			tg_notify_sensitive=excluded.tg_notify_sensitive,
			updated_at=CURRENT_TIMESTAMP`,
		b2i(in.TGNotifyLogin),
		b2i(in.TGNotifyLoginFailed),
		b2i(in.TGNotifySensitive),
	)
	if err != nil {
		return AdminSecuritySettings{}, err
	}
	return d.GetAdminSecuritySettings()
}

func (a *App) resolveAuditIPRegion(ip string) string {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return ""
	}
	if a.ip2region != nil {
		if region, ok := a.ip2region.LookupDisplay(ip); ok && region != "" {
			return region
		}
	}
	region, _ := clientIPRegionStatic(ip)
	return region
}

func (a *App) shouldThrottleFailNotify(clientIP string, now time.Time) bool {
	if a == nil {
		return true
	}
	a.auditNotifyMu.Lock()
	defer a.auditNotifyMu.Unlock()
	if a.auditFailNotifyAt == nil {
		a.auditFailNotifyAt = make(map[string]time.Time)
	}
	for k, ts := range a.auditFailNotifyAt {
		if now.Sub(ts) > adminLoginFailNotifyWindow*2 {
			delete(a.auditFailNotifyAt, k)
		}
	}
	if last, exists := a.auditFailNotifyAt[clientIP]; exists && now.Sub(last) < adminLoginFailNotifyWindow {
		return true
	}
	if len(a.auditFailNotifyAt) >= adminAuditFailMapCap {
		var oldestKey string
		var oldestTime time.Time
		for k, ts := range a.auditFailNotifyAt {
			if oldestKey == "" || ts.Before(oldestTime) {
				oldestKey = k
				oldestTime = ts
			}
		}
		if oldestKey != "" {
			delete(a.auditFailNotifyAt, oldestKey)
		}
	}
	a.auditFailNotifyAt[clientIP] = now
	return false
}

func formatAuditTelegramMessage(entry AdminAuditLog, notifyLevel string) string {
	var title string
	switch notifyLevel {
	case "login":
		title = "🔐 云渡后台登录提醒"
	case "login_failed":
		title = "⚠️ 云渡后台登录失败告警"
	case "recovery":
		title = "🚨 云渡后台高危安全告警"
	default:
		title = "🛡️ 云渡后台敏感操作提醒"
	}
	var sb strings.Builder
	sb.WriteString(title)
	sb.WriteString("\n• 操作：")
	sb.WriteString(entry.Action)
	if entry.Actor != "" {
		sb.WriteString("\n• 账户：")
		sb.WriteString(entry.Actor)
	}
	if entry.Target != "" {
		sb.WriteString("\n• 对象：")
		sb.WriteString(entry.Target)
	}
	if entry.Detail != "" {
		sb.WriteString("\n• 详情：")
		sb.WriteString(entry.Detail)
	}
	if entry.ClientIP != "" {
		sb.WriteString("\n• 来源：")
		sb.WriteString(entry.ClientIP)
		if entry.ClientRegion != "" {
			sb.WriteString("（")
			sb.WriteString(entry.ClientRegion)
			sb.WriteString("）")
		}
	}
	sb.WriteString("\n• 时间：")
	sb.WriteString(time.UnixMilli(entry.CreatedAtMS).Format("2006-01-02 15:04:05"))
	return sb.String()
}

func (a *App) sendAdminSecurityTelegramAlert(entry AdminAuditLog, notifyLevel string) {
	if a == nil || a.db == nil || notifyLevel == "" {
		return
	}
	cfg, stored, err := a.db.getAdminSecuritySettingsWithTG()
	if err != nil {
		return
	}
	switch notifyLevel {
	case "login":
		if !cfg.TGNotifyLogin {
			return
		}
	case "login_failed":
		if !cfg.TGNotifyLoginFailed {
			return
		}
		if a.shouldThrottleFailNotify(entry.ClientIP, time.Now()) {
			return
		}
	case "sensitive":
		if !cfg.TGNotifySensitive {
			return
		}
	case "recovery":
		// Always alert when Telegram is configured.
	default:
		return
	}
	if !cfg.TelegramConfigured {
		return
	}
	botToken, err := decryptTelegramBotToken(stored.BotTokenCiphertext)
	if err != nil || strings.TrimSpace(botToken) == "" || strings.TrimSpace(stored.ChatID) == "" {
		return
	}
	enqueueAdminSecurityTG(adminSecurityTGMsg{
		botToken: botToken,
		chatID:   stored.ChatID,
		message:  formatAuditTelegramMessage(entry, notifyLevel),
	})
}

// recordAdminAudit persists an audit entry and dispatches a Telegram alert when
// warranted by notifyLevel ("", "login", "login_failed", "sensitive", "recovery").
func (a *App) recordAdminAudit(r *http.Request, actor, category, action, target, detail, status, notifyLevel string) {
	if a == nil || a.db == nil {
		return
	}
	clientIP := ""
	userAgent := ""
	if r != nil {
		clientIP = requestClientKey(r, a.trustedProxies)
		userAgent = r.UserAgent()
	}
	entry := AdminAuditLog{
		Actor:        actor,
		Action:       action,
		Category:     category,
		Target:       target,
		Detail:       detail,
		Status:       status,
		ClientIP:     clientIP,
		ClientRegion: a.resolveAuditIPRegion(clientIP),
		UserAgent:    userAgent,
		CreatedAtMS:  time.Now().UnixMilli(),
	}
	if err := a.db.InsertAdminAuditLog(entry); err != nil {
		log.Printf("insert admin audit log failed: %v", err)
	}
	if notifyLevel != "" {
		a.sendAdminSecurityTelegramAlert(entry, notifyLevel)
	}
}

// GET /api/security/audit-logs
func (a *App) handleSecurityAuditLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			offset = n
		}
	}
	items, total, err := a.db.ListAdminAuditLogs(q.Get("category"), q.Get("status"), q.Get("q"), limit, offset)
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "无法读取安全审计日志")
		return
	}
	a.jsonOK(w, map[string]interface{}{
		"items":  items,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// GET/PUT /api/security/settings
func (a *App) handleSecuritySettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		cfg, err := a.db.GetAdminSecuritySettings()
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "无法读取安全通知设置")
			return
		}
		a.jsonOK(w, cfg)
	case http.MethodPut:
		var req struct {
			TGNotifyLogin       bool `json:"tg_notify_login"`
			TGNotifyLoginFailed bool `json:"tg_notify_login_failed"`
			TGNotifySensitive   bool `json:"tg_notify_sensitive"`
		}
		if err := decodeJSONBody(w, r, &req); err != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid request")
			return
		}
		prev, _ := a.db.GetAdminSecuritySettings()
		saved, err := a.db.SaveAdminSecuritySettings(AdminSecuritySettings{
			TGNotifyLogin:       req.TGNotifyLogin,
			TGNotifyLoginFailed: req.TGNotifyLoginFailed,
			TGNotifySensitive:   req.TGNotifySensitive,
		})
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "保存安全通知设置失败")
			return
		}
		_, actor, _ := a.authenticatedSession(r)
		detail := fmt.Sprintf("登录提醒:%v 失败告警:%v 敏感操作:%v", saved.TGNotifyLogin, saved.TGNotifyLoginFailed, saved.TGNotifySensitive)
		notifyLevel := ""
		status := "success"
		if (prev.TGNotifyLogin && !saved.TGNotifyLogin) ||
			(prev.TGNotifyLoginFailed && !saved.TGNotifyLoginFailed) ||
			(prev.TGNotifySensitive && !saved.TGNotifySensitive) {
			notifyLevel = "recovery"
			status = "warning"
		}
		a.recordAdminAudit(r, actor, "security", "security_settings_updated", "telegram", detail, status, notifyLevel)
		a.jsonOK(w, saved)
	default:
		w.Header().Set("Allow", "GET, PUT")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
