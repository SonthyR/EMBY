package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	danmakuSchemaSQL = `
CREATE TABLE IF NOT EXISTS danmaku_sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	upstream_url TEXT NOT NULL,
	egress_node_id INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	sort_order INTEGER NOT NULL DEFAULT 0,
	note TEXT NOT NULL DEFAULT '',
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS share_user_danmaku_sources (
	share_user_id INTEGER NOT NULL REFERENCES share_users(id) ON DELETE CASCADE,
	danmaku_source_id INTEGER NOT NULL REFERENCES danmaku_sources(id) ON DELETE CASCADE,
	PRIMARY KEY(share_user_id, danmaku_source_id)
);
CREATE INDEX IF NOT EXISTS idx_share_user_danmaku_source ON share_user_danmaku_sources(danmaku_source_id);
`
	danmakuProxyTimeout    = 20 * time.Second
	danmakuTestTimeout     = 10 * time.Second
	danmakuMaxReqBodyBytes = 2 << 20
)

var (
	danmakuMaxRespBodyBytes int64 = 16 << 20
	danmakuProxySlots             = make(chan struct{}, 32)
)

type DanmakuSource struct {
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	UpstreamURL       string `json:"upstream_url"`
	EgressNodeID      int64  `json:"egress_node_id"`
	EgressName        string `json:"egress_name,omitempty"`
	EgressOnline      bool   `json:"egress_online"`
	Enabled           bool   `json:"enabled"`
	SortOrder         int    `json:"sort_order"`
	Note              string `json:"note"`
	AssignedUserCount int    `json:"assigned_user_count"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

type DanmakuSourceInput struct {
	Name         string `json:"name"`
	UpstreamURL  string `json:"upstream_url"`
	EgressNodeID int64  `json:"egress_node_id"`
	Enabled      *bool  `json:"enabled"`
	Note         string `json:"note"`
}

type DanmakuTestResult struct {
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code"`
	LatencyMs  int64  `json:"latency_ms"`
	EgressName string `json:"egress_name"`
	Error      string `json:"error,omitempty"`
}

type shareSelfDanmakuSource struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
	Note string `json:"note,omitempty"`
}

func ensureDanmakuSchema(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, danmakuSchemaSQL)
	return err
}

func newShareDanmakuToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func normalizeDanmakuUpstreamURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("上游弹幕 API 地址不能为空")
	}
	if len(raw) > 1024 {
		return "", errors.New("上游弹幕 API 地址过长")
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || strings.TrimSpace(parsed.Host) == "" {
		return "", errors.New("上游弹幕 API 地址必须以 http:// 或 https:// 开头且包含有效主机名")
	}
	if parsed.User != nil {
		return "", errors.New("上游弹幕 API 地址不支持内嵌用户名密码")
	}
	parsed.Fragment = ""
	return strings.TrimRight(parsed.String(), "/"), nil
}

func (d *DB) ListDanmakuSources() ([]DanmakuSource, error) {
	rows, err := d.db.Query(`SELECT id, name, upstream_url, egress_node_id, enabled, sort_order, note, COALESCE(created_at, ''), COALESCE(updated_at, '') FROM danmaku_sources ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DanmakuSource, 0)
	for rows.Next() {
		var item DanmakuSource
		var enabled int
		if err := rows.Scan(&item.ID, &item.Name, &item.UpstreamURL, &item.EgressNodeID, &enabled, &item.SortOrder, &item.Note, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		item.Enabled = enabled != 0
		out = append(out, item)
	}
	return out, rows.Err()
}

func (d *DB) ListEnabledDanmakuSources() ([]DanmakuSource, error) {
	rows, err := d.db.Query(`SELECT id, name, upstream_url, egress_node_id, enabled, sort_order, note, COALESCE(created_at, ''), COALESCE(updated_at, '') FROM danmaku_sources WHERE enabled=1 ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DanmakuSource, 0)
	for rows.Next() {
		var item DanmakuSource
		var enabled int
		if err := rows.Scan(&item.ID, &item.Name, &item.UpstreamURL, &item.EgressNodeID, &enabled, &item.SortOrder, &item.Note, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		item.Enabled = enabled != 0
		out = append(out, item)
	}
	return out, rows.Err()
}

func (d *DB) GetDanmakuSource(id int64) (*DanmakuSource, error) {
	var item DanmakuSource
	var enabled int
	err := d.db.QueryRow(`SELECT id, name, upstream_url, egress_node_id, enabled, sort_order, note, COALESCE(created_at, ''), COALESCE(updated_at, '') FROM danmaku_sources WHERE id=?`, id).
		Scan(&item.ID, &item.Name, &item.UpstreamURL, &item.EgressNodeID, &enabled, &item.SortOrder, &item.Note, &item.CreatedAt, &item.UpdatedAt)
	if err != nil {
		return nil, err
	}
	item.Enabled = enabled != 0
	return &item, nil
}

func (d *DB) CreateDanmakuSource(input DanmakuSourceInput) (*DanmakuSource, error) {
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	var maxOrder int
	_ = d.db.QueryRow(`SELECT COALESCE(MAX(sort_order), 0) FROM danmaku_sources`).Scan(&maxOrder)
	res, err := d.db.Exec(
		`INSERT INTO danmaku_sources(name, upstream_url, egress_node_id, enabled, sort_order, note) VALUES(?,?,?,?,?,?)`,
		input.Name, input.UpstreamURL, input.EgressNodeID, sqliteBool(enabled), maxOrder+1, input.Note,
	)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return d.GetDanmakuSource(id)
}

func (d *DB) UpdateDanmakuSource(id int64, input DanmakuSourceInput) (*DanmakuSource, error) {
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	} else {
		var current int
		if err := d.db.QueryRow(`SELECT enabled FROM danmaku_sources WHERE id=?`, id).Scan(&current); err != nil {
			return nil, err
		}
		enabled = current != 0
	}
	res, err := d.db.Exec(
		`UPDATE danmaku_sources SET name=?, upstream_url=?, egress_node_id=?, enabled=?, note=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		input.Name, input.UpstreamURL, input.EgressNodeID, sqliteBool(enabled), input.Note, id,
	)
	if err != nil {
		return nil, err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return nil, sql.ErrNoRows
	}
	return d.GetDanmakuSource(id)
}

func (d *DB) DeleteDanmakuSource(id int64) error {
	res, err := d.db.Exec(`DELETE FROM danmaku_sources WHERE id=?`, id)
	if err != nil {
		return err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (d *DB) ReorderDanmakuSources(ids []int64) ([]int64, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT id FROM danmaku_sources ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	existingOrder := make([]int64, 0)
	exists := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		existingOrder = append(existingOrder, id)
		exists[id] = true
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	seen := make(map[int64]bool, len(ids))
	ordered := make([]int64, 0, len(existingOrder))
	for _, id := range ids {
		if id > 0 && exists[id] && !seen[id] {
			seen[id] = true
			ordered = append(ordered, id)
		}
	}
	for _, id := range existingOrder {
		if !seen[id] {
			seen[id] = true
			ordered = append(ordered, id)
		}
	}
	for idx, id := range ordered {
		if _, err := tx.Exec(`UPDATE danmaku_sources SET sort_order=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, idx+1, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ordered, nil
}

func (d *DB) resetShareUserDanmakuToken(userID int64) (string, error) {
	token, err := newShareDanmakuToken()
	if err != nil {
		return "", err
	}
	res, err := d.db.Exec(`UPDATE share_users SET danmaku_token=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, token, userID)
	if err != nil {
		return "", err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return "", sql.ErrNoRows
	}
	return token, nil
}

func (d *DB) shareUserDanmakuSourceIDs(userID int64) ([]int64, error) {
	rows, err := d.db.Query(`SELECT a.danmaku_source_id FROM share_user_danmaku_sources a JOIN danmaku_sources s ON s.id=a.danmaku_source_id WHERE a.share_user_id=? ORDER BY s.sort_order ASC, s.id ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (d *DB) shareUserHasDanmakuSource(userID, sourceID int64) (bool, error) {
	var count int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM share_user_danmaku_sources WHERE share_user_id=? AND danmaku_source_id=?`, userID, sourceID).Scan(&count)
	return count > 0, err
}

func (d *DB) ListAssignedEnabledDanmakuSources(userID int64) ([]DanmakuSource, error) {
	rows, err := d.db.Query(`SELECT s.id, s.name, s.upstream_url, s.egress_node_id, s.enabled, s.sort_order, s.note, COALESCE(s.created_at, ''), COALESCE(s.updated_at, '') FROM danmaku_sources s JOIN share_user_danmaku_sources a ON a.danmaku_source_id=s.id WHERE a.share_user_id=? AND s.enabled=1 ORDER BY s.sort_order ASC, s.id ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DanmakuSource, 0)
	for rows.Next() {
		var item DanmakuSource
		var enabled int
		if err := rows.Scan(&item.ID, &item.Name, &item.UpstreamURL, &item.EgressNodeID, &enabled, &item.SortOrder, &item.Note, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		item.Enabled = enabled != 0
		out = append(out, item)
	}
	return out, rows.Err()
}

func (a *App) enrichDanmakuSource(item DanmakuSource) DanmakuSource {
	_ = a.db.db.QueryRow(`SELECT COUNT(*) FROM share_user_danmaku_sources WHERE danmaku_source_id=?`, item.ID).Scan(&item.AssignedUserCount)
	if item.EgressNodeID <= 0 {
		masterName := "主机直出"
		if a.pm != nil && a.pm.edges != nil {
			if name := strings.TrimSpace(a.pm.edges.masterDisplayName()); name != "" && name != defaultMasterNodeName {
				masterName = name + "（主机直出）"
			}
		}
		item.EgressName = masterName
		item.EgressOnline = true
		return item
	}
	if a.pm != nil && a.pm.edges != nil {
		if decision, ok := a.pm.edges.nodeDecisionByID(item.EgressNodeID); ok {
			item.EgressName = decision.NodeName
			item.EgressOnline = true
			return item
		}
		if name := a.pm.edges.nodeNameByID(item.EgressNodeID); name != "" {
			item.EgressName = name
			item.EgressOnline = false
			return item
		}
	}
	var dbName string
	if err := a.db.db.QueryRow(`SELECT name FROM edge_nodes WHERE id=?`, item.EgressNodeID).Scan(&dbName); err == nil && dbName != "" {
		item.EgressName = dbName
	} else {
		item.EgressName = "节点 #" + strconv.FormatInt(item.EgressNodeID, 10)
	}
	item.EgressOnline = false
	return item
}

func (a *App) normalizeDanmakuInput(input DanmakuSourceInput) (DanmakuSourceInput, error) {
	input.Name = strings.TrimSpace(input.Name)
	input.Note = strings.TrimSpace(input.Note)
	if input.Name == "" || len([]rune(input.Name)) > 64 {
		return input, errors.New("弹幕源名称需要 1–64 个字符")
	}
	if len([]rune(input.Note)) > 200 {
		return input, errors.New("备注不能超过 200 个字符")
	}
	normalizedURL, err := normalizeDanmakuUpstreamURL(input.UpstreamURL)
	if err != nil {
		return input, err
	}
	input.UpstreamURL = normalizedURL
	if input.EgressNodeID < 0 {
		return input, errors.New("出口节点选择无效")
	}
	if input.EgressNodeID > 0 {
		var count int
		if err := a.db.db.QueryRow(`SELECT COUNT(*) FROM edge_nodes WHERE id=?`, input.EgressNodeID).Scan(&count); err != nil || count == 0 {
			return input, errors.New("所选出口节点不存在")
		}
	}
	return input, nil
}

func (a *App) buildShareUserDanmakuView(user *storedShareUser, origin string) (string, []shareSelfDanmakuSource) {
	if user == nil || strings.TrimSpace(user.danmakuToken) == "" || strings.TrimSpace(origin) == "" {
		return "", nil
	}
	sources, err := a.db.ListAssignedEnabledDanmakuSources(user.ID)
	if err != nil || len(sources) == 0 {
		return "", nil
	}
	base := strings.TrimRight(strings.TrimSpace(origin), "/")
	slug := shareUserDanmakuSlug(user.Username, user.RoutePrefix)
	unifiedURL := base + "/dm/" + slug + "/" + user.danmakuToken
	out := make([]shareSelfDanmakuSource, 0, len(sources))
	for _, src := range sources {
		out = append(out, shareSelfDanmakuSource{
			ID:   src.ID,
			Name: src.Name,
			URL:  unifiedURL,
			Note: src.Note,
		})
	}
	return unifiedURL, out
}

func (a *App) buildShareUserDanmakuSources(user *storedShareUser, origin string) []shareSelfDanmakuSource {
	_, out := a.buildShareUserDanmakuView(user, origin)
	return out
}

func newDanmakuHTTPTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   8 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
}

var danmakuSharedTransport = newDanmakuHTTPTransport()

func (a *App) newDanmakuClient(timeout time.Duration, useEdge bool) *http.Client {
	var rt http.RoundTripper = danmakuSharedTransport
	if useEdge {
		rt = &edgeEgressTransport{base: danmakuSharedTransport}
	}
	return &http.Client{
		Transport: rt,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (a *App) resolveDanmakuEgress(egressNodeID int64) (edgeEgressTarget, string, bool, error) {
	if egressNodeID <= 0 {
		masterName := "主机直出"
		if a.pm != nil && a.pm.edges != nil {
			if name := strings.TrimSpace(a.pm.edges.masterDisplayName()); name != "" && name != defaultMasterNodeName {
				masterName = name + "（主机直出）"
			}
		}
		return edgeEgressTarget{}, masterName, false, nil
	}
	if a.pm == nil || a.pm.edges == nil {
		return edgeEgressTarget{}, "", true, errEdgeFullNodeUnavailable
	}
	decision, ok := a.pm.edges.nodeDecisionByID(egressNodeID)
	if !ok {
		return edgeEgressTarget{}, a.pm.edges.nodeNameByID(egressNodeID), true, errEdgeFullNodeUnavailable
	}
	return edgeEgressTarget{
		NodeID:    decision.NodeID,
		NodeName:  decision.NodeName,
		PublicURL: decision.PublicURL,
		Token:     decision.Token,
	}, decision.NodeName, true, nil
}

func (a *App) probeDanmakuEndpoint(ctx context.Context, probeURL string, egressNodeID int64, expectMediaType bool) DanmakuTestResult {
	target, egressName, useEdge, err := a.resolveDanmakuEgress(egressNodeID)
	if err != nil {
		if egressName == "" && egressNodeID > 0 {
			egressName = "节点 #" + strconv.FormatInt(egressNodeID, 10)
		}
		return DanmakuTestResult{
			OK:         false,
			EgressName: egressName,
			Error:      "绑定的出口节点离线或不可用（已拒绝主机直连以防 IP 泄露）",
		}
	}
	reqCtx, cancel := context.WithTimeout(ctx, danmakuTestTimeout)
	defer cancel()
	if useEdge {
		reqCtx = withEdgeEgressTarget(reqCtx, target)
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, probeURL, nil)
	if err != nil {
		return DanmakuTestResult{OK: false, EgressName: egressName, Error: err.Error()}
	}
	req.Header.Set("User-Agent", "Yundu-Danmaku/"+appVersion)
	req.Header.Set("Accept", "application/json, text/plain, */*")

	start := time.Now()
	resp, err := a.newDanmakuClient(danmakuTestTimeout, useEdge).Do(req) // #nosec G704 -- upstream URL is admin-configured and validated to http/https; edge-pinned sources route exclusively through authenticated edge egress.
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return DanmakuTestResult{
			OK:         false,
			LatencyMs:  latency,
			EgressName: egressName,
			Error:      err.Error(),
		}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	ok := resp.StatusCode > 0 && resp.StatusCode < 500
	res := DanmakuTestResult{
		OK:         ok,
		StatusCode: resp.StatusCode,
		LatencyMs:  latency,
		EgressName: egressName,
	}
	if !ok {
		res.Error = "上游返回服务端错误 HTTP " + strconv.Itoa(resp.StatusCode)
	} else if expectMediaType && resp.StatusCode == http.StatusOK {
		if _, ctOK := isAllowedDanmakuMediaType(resp.Header.Get("Content-Type")); !ctOK {
			res.OK = false
			res.Error = "响应类型非有效弹幕 API"
		}
	}
	return res
}

func (a *App) testDanmakuTarget(ctx context.Context, upstreamURL string, egressNodeID int64) DanmakuTestResult {
	if searchURL, err := buildDanmakuUpstreamURL(upstreamURL, "/api/v2/search/anime", "keyword=test"); err == nil {
		res := a.probeDanmakuEndpoint(ctx, searchURL, egressNodeID, true)
		if res.OK && res.StatusCode == http.StatusOK {
			return res
		}
		if res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusMethodNotAllowed && res.Error != "响应类型非有效弹幕 API" {
			return res
		}
	}
	// Fallback to root reachability probe for non-dandanplay upstream roots.
	return a.probeDanmakuEndpoint(ctx, upstreamURL, egressNodeID, false)
}

// GET/POST /api/danmaku-sources
func (a *App) handleDanmakuSources(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		list, err := a.db.ListDanmakuSources()
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "弹幕源读取失败")
			return
		}
		for i := range list {
			list[i] = a.enrichDanmakuSource(list[i])
		}
		a.jsonOK(w, list)
	case http.MethodPost:
		var input DanmakuSourceInput
		if err := decodeJSONBody(w, r, &input); err != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid request")
			return
		}
		input, err := a.normalizeDanmakuInput(input)
		if err != nil {
			a.jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		created, err := a.db.CreateDanmakuSource(input)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "创建弹幕源失败")
			return
		}
		a.jsonResponse(w, http.StatusCreated, a.enrichDanmakuSource(*created))
	default:
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// /api/danmaku-sources/test and /api/danmaku-sources/{id}[/test]
func (a *App) handleDanmakuSourceByID(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/danmaku-sources/"), "/")
	if rest == "reorder" {
		if r.Method != http.MethodPut {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			SourceIDs []int64 `json:"source_ids"`
		}
		if err := decodeJSONBody(w, r, &req); err != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid request")
			return
		}
		ordered, err := a.db.ReorderDanmakuSources(req.SourceIDs)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "弹幕源排序保存失败")
			return
		}
		a.jsonOK(w, map[string][]int64{"source_ids": ordered})
		return
	}
	if rest == "test" {
		if r.Method != http.MethodPost {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			UpstreamURL  string `json:"upstream_url"`
			EgressNodeID int64  `json:"egress_node_id"`
		}
		if err := decodeJSONBody(w, r, &req); err != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid request")
			return
		}
		normalizedURL, err := normalizeDanmakuUpstreamURL(req.UpstreamURL)
		if err != nil {
			a.jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		a.jsonOK(w, a.testDanmakuTarget(r.Context(), normalizedURL, req.EgressNodeID))
		return
	}
	parts := strings.Split(rest, "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		a.jsonErr(w, http.StatusBadRequest, "invalid danmaku source id")
		return
	}
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}
	if len(parts) > 2 {
		a.jsonErr(w, http.StatusNotFound, "not found")
		return
	}
	switch action {
	case "":
		switch r.Method {
		case http.MethodPut:
			var input DanmakuSourceInput
			if err := decodeJSONBody(w, r, &input); err != nil {
				a.jsonErr(w, http.StatusBadRequest, "invalid request")
				return
			}
			input, err := a.normalizeDanmakuInput(input)
			if err != nil {
				a.jsonErr(w, http.StatusBadRequest, err.Error())
				return
			}
			updated, err := a.db.UpdateDanmakuSource(id, input)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					a.jsonErr(w, http.StatusNotFound, "弹幕源不存在")
				} else {
					a.jsonErr(w, http.StatusInternalServerError, "保存弹幕源失败")
				}
				return
			}
			a.invalidateDanmakuSource(id, false)
			a.jsonOK(w, a.enrichDanmakuSource(*updated))
		case http.MethodDelete:
			if err := a.db.DeleteDanmakuSource(id); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					a.jsonErr(w, http.StatusNotFound, "弹幕源不存在")
				} else {
					a.jsonErr(w, http.StatusInternalServerError, "删除弹幕源失败")
				}
				return
			}
			a.invalidateDanmakuSource(id, true)
			a.jsonOK(w, map[string]bool{"deleted": true})
		default:
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case "test":
		if r.Method != http.MethodPost {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		src, err := a.db.GetDanmakuSource(id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				a.jsonErr(w, http.StatusNotFound, "弹幕源不存在")
			} else {
				a.jsonErr(w, http.StatusInternalServerError, "弹幕源读取失败")
			}
			return
		}
		a.jsonOK(w, a.testDanmakuTarget(r.Context(), src.UpstreamURL, src.EgressNodeID))
	default:
		a.jsonErr(w, http.StatusNotFound, "not found")
	}
}

func setDanmakuCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, HEAD, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Accept, X-Requested-With")
}

func isDanmakuHopByHopHeader(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade", "proxy-connection":
		return true
	default:
		return false
	}
}

func buildDanmakuUpstreamURL(baseRaw, restPath, rawQuery string) (string, error) {
	base, err := url.Parse(baseRaw)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return "", errors.New("invalid upstream url")
	}
	u := *base
	if restPath != "" {
		u.Path = singleJoiningSlash(base.Path, restPath)
		u.RawPath = ""
	}
	switch {
	case base.RawQuery != "" && rawQuery != "":
		u.RawQuery = base.RawQuery + "&" + rawQuery
	case rawQuery != "":
		u.RawQuery = rawQuery
	}
	return u.String(), nil
}

func setDanmakuSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
}

func isAllowedDanmakuMediaType(rawContentType string) (string, bool) {
	rawContentType = strings.TrimSpace(rawContentType)
	if rawContentType == "" {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(rawContentType)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.Split(rawContentType, ";")[0]))
	} else {
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	}
	switch mediaType {
	case "application/json", "application/xml", "text/xml", "text/plain":
		return rawContentType, true
	}
	if strings.HasPrefix(mediaType, "application/") && (strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")) {
		return rawContentType, true
	}
	return "", false
}

// Public unified danmaku proxy: /dm/{slug}/{danmaku_token}/{allowlisted_path}
func (a *App) handleDanmakuProxy(w http.ResponseWriter, r *http.Request) {
	setDanmakuSecurityHeaders(w)
	setDanmakuCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/dm/")
	if trimmed == "" {
		a.jsonErr(w, http.StatusNotFound, "弹幕路径无效")
		return
	}
	slug, afterSlug, hasToken := strings.Cut(trimmed, "/")
	if !hasToken || slug == "" {
		a.jsonErr(w, http.StatusForbidden, "弹幕凭证无效")
		return
	}
	if !isValidDanmakuSlugFormat(slug) {
		a.jsonErr(w, http.StatusNotFound, "弹幕路径无效")
		return
	}
	token, tail, hasTail := strings.Cut(afterSlug, "/")
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 128 {
		a.jsonErr(w, http.StatusForbidden, "弹幕凭证无效")
		return
	}
	restPath := ""
	if hasTail {
		restPath = "/" + tail
	}

	var userID int64
	var username, routePrefix string
	var enabledInt int
	var expiresAt string
	var trafficQuota, trafficUsed int64
	if err := a.db.db.QueryRow(
		`SELECT id, username, route_prefix, enabled, expires_at, traffic_quota, traffic_used FROM share_users WHERE danmaku_token=?`,
		token,
	).Scan(&userID, &username, &routePrefix, &enabledInt, &expiresAt, &trafficQuota, &trafficUsed); err != nil {
		a.jsonErr(w, http.StatusForbidden, "弹幕凭证无效或已重置")
		return
	}
	expectedSlug := shareUserDanmakuSlug(username, routePrefix)
	if isAllASCIIDigits(slug) && slug != expectedSlug {
		a.jsonErr(w, http.StatusNotFound, "旧版单源弹幕地址已下线，请前往个人自助页复制新的专属聚合弹幕地址")
		return
	}
	if enabledInt == 0 {
		a.jsonErr(w, http.StatusForbidden, "账号已停用，弹幕服务已暂停")
		return
	}
	if strings.TrimSpace(expiresAt) != "" {
		if exp := a.db.shareExpiryTime(expiresAt); !exp.IsZero() && !time.Now().Before(exp) {
			a.jsonErr(w, http.StatusForbidden, "账号已过期，弹幕服务已暂停")
			return
		}
	}
	if trafficQuota > 0 {
		used := trafficUsed
		if a.pm != nil && a.pm.shares != nil {
			if liveUsed, _ := a.pm.shares.usage(userID); liveUsed > used {
				used = liveUsed
			}
		}
		if used >= trafficQuota {
			a.jsonErr(w, http.StatusForbidden, "本期流量已用完，弹幕服务已暂停")
			return
		}
	}

	sources, err := a.db.ListAssignedEnabledDanmakuSources(userID)
	if err != nil || len(sources) == 0 {
		a.jsonErr(w, http.StatusForbidden, "该账号未分配可用弹幕服务")
		return
	}

	kind, arg, allowed := classifyDanmakuRequest(r.Method, restPath)
	if !allowed {
		a.jsonErr(w, http.StatusForbidden, "不支持或已拦截的弹幕接口路径")
		return
	}

	select {
	case danmakuProxySlots <- struct{}{}:
		defer func() { <-danmakuProxySlots }()
	case <-r.Context().Done():
		return
	default:
		a.jsonErr(w, http.StatusServiceUnavailable, "弹幕代理繁忙，请稍后重试")
		return
	}

	if kind != dmRouteBangumi && kind != dmRouteCommentByID && len(restPath) > 1 && strings.HasSuffix(restPath, "/") {
		restPath = strings.TrimSuffix(restPath, "/")
	}
	switch kind {
	case dmRouteMatch:
		a.handleDanmakuMatch(w, r, userID, sources, restPath)
	case dmRouteSearchAnime, dmRouteSearchEpisodes:
		a.handleDanmakuSearch(w, r, userID, sources, kind, restPath)
	case dmRouteBangumi:
		a.handleDanmakuBangumi(w, r, userID, sources, arg)
	case dmRouteCommentByID:
		a.handleDanmakuCommentByID(w, r, userID, sources, arg)
	case dmRouteCommentByURL, dmRouteSegmentComment, dmRouteFongmi:
		a.handleDanmakuFailover(w, r, userID, sources, kind, restPath)
	default:
		a.jsonErr(w, http.StatusForbidden, "不支持或已拦截的弹幕接口路径")
	}
}
