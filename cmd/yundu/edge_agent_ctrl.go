package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	edgeCtrlPath         = "/_yundu/ctrl"
	edgeCtrlTicketHeader = "X-Yundu-Ctrl-Ticket"
	edgeCtrlMaxBodyBytes = 64 << 10
)

func edgeCtrlKeyFromToken(token string) []byte {
	sum := sha256.Sum256(append([]byte("yundu-edge-ctrl:v1:"), []byte(token)...))
	return sum[:]
}

type edgeCtrlUpgrade struct {
	Version   string `json:"version"`
	RequestID string `json:"request_id"`
}

type edgeCtrlKeepAliveAccount struct {
	AccountID   int64  `json:"account_id"`
	AccountName string `json:"account_name,omitempty"`
	Username    string `json:"username"`
	Password    string `json:"password"` // #nosec G117 -- encrypted inside AES-GCM control envelope.
	DeviceID    string `json:"device_id"`
}

type edgeCtrlKeepAlive struct {
	SiteID        int64                      `json:"site_id"`
	SiteName      string                     `json:"site_name"`
	TargetURL     string                     `json:"target_url"`
	Mode          string                     `json:"mode"` // stream | login
	PlayMinutes   int                        `json:"play_minutes"`
	MaxRateKBps   int                        `json:"max_rate_kbps"`
	UAMode        string                     `json:"ua_mode,omitempty"`
	CustomUA      string                     `json:"custom_ua,omitempty"`
	ClientProfile string                     `json:"client_profile,omitempty"`
	ClientUA      string                     `json:"client_ua,omitempty"`
	ClientName    string                     `json:"client_name,omitempty"`
	ClientDevice  string                     `json:"client_device,omitempty"`
	ClientVersion string                     `json:"client_version,omitempty"`
	Accounts      []edgeCtrlKeepAliveAccount `json:"accounts,omitempty"`
	CallbackURL   string                     `json:"callback_url,omitempty"`
}

type edgeCtrlEnvelope struct {
	Version   int                `json:"v"`
	NodeID    int64              `json:"n"`
	Action    string             `json:"a"` // ping | probe_isp | upgrade | keepalive_run | keepalive_stop | set_enabled | revoke_session
	ExpiresAt int64              `json:"exp"`
	Upgrade   *edgeCtrlUpgrade   `json:"up,omitempty"`
	KeepAlive *edgeCtrlKeepAlive `json:"ka,omitempty"`
	Enabled   *bool              `json:"en,omitempty"`
	Revoke    string             `json:"rv,omitempty"`
}

func sealEdgeCtrlEnvelope(token string, env edgeCtrlEnvelope) (string, error) {
	if token == "" {
		return "", errors.New("edge node token unavailable")
	}
	env.Version = 1
	plain, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	if len(plain) > edgeCtrlMaxBodyBytes {
		return "", errors.New("control envelope too large")
	}
	block, err := aes.NewCipher(edgeCtrlKeyFromToken(token))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, plain, nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func openEdgeCtrlEnvelope(token, encoded string) (edgeCtrlEnvelope, error) {
	var env edgeCtrlEnvelope
	if token == "" || encoded == "" || len(encoded) > edgeCtrlMaxBodyBytes*2 {
		return env, errors.New("invalid control envelope")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return env, errors.New("malformed control envelope")
	}
	block, err := aes.NewCipher(edgeCtrlKeyFromToken(token))
	if err != nil {
		return env, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return env, err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return env, errors.New("truncated control envelope")
	}
	nonce, ciphertext := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return env, errors.New("invalid control envelope signature")
	}
	if err := json.Unmarshal(plain, &env); err != nil {
		return env, errors.New("corrupt control envelope")
	}
	if env.Version != 1 || env.Action == "" {
		return env, errors.New("unsupported control envelope")
	}
	if env.ExpiresAt > 0 && time.Now().Unix() > env.ExpiresAt {
		return env, errors.New("control envelope expired")
	}
	return env, nil
}

// ---------------------------------------------------------------------------
// Edge-local real-stream keep-alive runner (for CF Master & push-control mode)

type edgeLocalKeepAliveRun struct {
	siteID        int64
	targetHost    string
	cancel        context.CancelFunc
	preempted     atomic.Bool
	stoppedManual atomic.Bool
	done          chan struct{}
}

type edgeKeepAliveAccountReport struct {
	AccountID   int64  `json:"account_id"`
	DeviceID    string `json:"device_id,omitempty"`
	Status      string `json:"status"`
	Message     string `json:"message"`
	ItemName    string `json:"item_name,omitempty"`
	DurationSec int64  `json:"duration_sec"`
	BytesRead   int64  `json:"bytes_read"`
}

type edgeKeepAliveSiteReport struct {
	NodeID      int64                        `json:"node_id"`
	SiteID      int64                        `json:"site_id"`
	Status      string                       `json:"status"` // ok | failed | preempted | stopped
	Message     string                       `json:"message"`
	FinishedAt  string                       `json:"finished_at"`
	Accounts    []edgeKeepAliveAccountReport `json:"accounts"`
}

func (a *edgeAgent) preemptLocalKeepAlive(siteID int64, targetURL string) bool {
	if a == nil {
		return false
	}
	var host string
	if targetURL != "" {
		if u, err := url.Parse(targetURL); err == nil {
			host = strings.ToLower(u.Host)
		}
	}
	a.localKAMu.Lock()
	var run *edgeLocalKeepAliveRun
	if siteID > 0 {
		run = a.localKARuns[siteID]
	}
	if run == nil && host != "" {
		for _, r := range a.localKARuns {
			if r.targetHost == host {
				run = r
				break
			}
		}
	}
	a.localKAMu.Unlock()
	if run == nil {
		return false
	}
	if run.preempted.CompareAndSwap(false, true) {
		run.cancel()
		return true
	}
	return false
}

func (a *edgeAgent) stopLocalKeepAlive(siteID int64) bool {
	if a == nil || siteID <= 0 {
		return false
	}
	a.localKAMu.Lock()
	run := a.localKARuns[siteID]
	a.localKAMu.Unlock()
	if run == nil {
		return false
	}
	run.stoppedManual.Store(true)
	run.cancel()
	return true
}

func (a *edgeAgent) waitLocalKeepAlive(siteID int64, timeout time.Duration) bool {
	if a == nil {
		return true
	}
	a.localKAMu.Lock()
	run := a.localKARuns[siteID]
	a.localKAMu.Unlock()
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

func (a *edgeAgent) runningLocalKeepAliveSiteIDs() []int64 {
	if a == nil {
		return nil
	}
	a.localKAMu.Lock()
	defer a.localKAMu.Unlock()
	if len(a.localKARuns) == 0 {
		return nil
	}
	out := make([]int64, 0, len(a.localKARuns))
	for sid := range a.localKARuns {
		out = append(out, sid)
	}
	return out
}

func (a *edgeAgent) stopAllLocalKeepAlives(waitTimeout time.Duration) {
	a.localKAMu.Lock()
	runs := make([]*edgeLocalKeepAliveRun, 0, len(a.localKARuns))
	for _, r := range a.localKARuns {
		runs = append(runs, r)
	}
	a.localKAMu.Unlock()
	for _, r := range runs {
		r.cancel()
	}
	if len(runs) == 0 || waitTimeout <= 0 {
		return
	}
	deadline := time.NewTimer(waitTimeout)
	defer deadline.Stop()
	for _, r := range runs {
		select {
		case <-r.done:
		case <-deadline.C:
			return
		}
	}
}

func (a *edgeAgent) startLocalKeepAlive(task edgeCtrlKeepAlive) error {
	if task.SiteID <= 0 || strings.TrimSpace(task.TargetURL) == "" {
		return errors.New("invalid keep-alive task")
	}
	target, err := normalizeTargetURL(task.TargetURL)
	if err != nil {
		return fmt.Errorf("invalid target URL: %w", err)
	}
	if len(task.Accounts) == 0 {
		return errors.New("no accounts to keep alive")
	}
	a.localKAMu.Lock()
	if a.localKARuns == nil {
		a.localKARuns = make(map[int64]*edgeLocalKeepAliveRun)
	}
	if _, exists := a.localKARuns[task.SiteID]; exists {
		a.localKAMu.Unlock()
		return errors.New("keep-alive already running for site")
	}
	parentCtx := a.lifecycleCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	runCtx, cancel := context.WithCancel(parentCtx)
	run := &edgeLocalKeepAliveRun{
		siteID:     task.SiteID,
		targetHost: strings.ToLower(target.Host),
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	a.localKARuns[task.SiteID] = run
	a.localKAMu.Unlock()

	go func() {
		defer func() {
			cancel()
			a.localKAMu.Lock()
			if a.localKARuns[task.SiteID] == run {
				delete(a.localKARuns, task.SiteID)
			}
			a.localKAMu.Unlock()
			close(run.done)
		}()
		report := a.executeLocalKeepAlive(runCtx, run, task, target)
		a.sendLocalKeepAliveReport(task.CallbackURL, report)
	}()
	return nil
}

func (a *edgeAgent) executeLocalKeepAlive(ctx context.Context, run *edgeLocalKeepAliveRun, task edgeCtrlKeepAlive, target *url.URL) edgeKeepAliveSiteReport {
	mode := task.Mode
	if mode != keepAliveModeLogin {
		mode = keepAliveModeStream
	}
	playDur := time.Duration(max(1, task.PlayMinutes)) * time.Minute
	if a.localKAPlayDur > 0 {
		playDur = a.localKAPlayDur
	}
	progressStep := keepAliveProgressInterval
	if a.localKAProgInt > 0 {
		progressStep = a.localKAProgInt
	}
	rateBytesPerSec := int64(task.MaxRateKBps) * 1024
	if rateBytesPerSec < keepAliveMinMaxRateKBps*1024 {
		rateBytesPerSec = keepAliveDefaultMaxRateKBps * 1024
	}
	policy, err := resolveUAHeaderPolicy(Site{UAMode: task.UAMode, CustomUserAgent: task.CustomUA})
	if err != nil {
		policy = UAHeaderPolicy{}
	}
	identity := presetKeepAliveClientIdentity(keepAliveClientProfileInfuse)
	identity.RespectSiteUAPolicy = true
	if strings.TrimSpace(task.ClientUA) != "" || strings.TrimSpace(task.ClientName) != "" {
		identity = keepAliveClientIdentity{
			UserAgent:           sanitizeKeepAliveHeaderValue(task.ClientUA, identity.UserAgent, maxCustomUserAgentLen, true),
			Client:              sanitizeKeepAliveHeaderValue(task.ClientName, identity.Client, maxCustomClientLen, false),
			Device:              sanitizeKeepAliveHeaderValue(task.ClientDevice, identity.Device, maxCustomClientLen, false),
			Version:             sanitizeKeepAliveHeaderValue(task.ClientVersion, identity.Version, maxCustomVersionLen, false),
			RespectSiteUAPolicy: strings.TrimSpace(task.ClientProfile) == "" || strings.EqualFold(strings.TrimSpace(task.ClientProfile), keepAliveClientProfileAuto),
		}
	} else if p := strings.TrimSpace(task.ClientProfile); p != "" && !strings.EqualFold(p, keepAliveClientProfileAuto) {
		identity = presetKeepAliveClientIdentity(p)
	}

	report := edgeKeepAliveSiteReport{
		NodeID:   a.cfg.NodeID,
		SiteID:   task.SiteID,
		Accounts: make([]edgeKeepAliveAccountReport, 0, len(task.Accounts)),
	}
	okCount, failCount := 0, 0
	var failDetails []string
	preempted, stopped := false, false

	for _, acc := range task.Accounts {
		if run.preempted.Load() {
			preempted = true
			break
		}
		if run.stoppedManual.Load() {
			stopped = true
			break
		}
		devID := strings.TrimSpace(acc.DeviceID)
		if devID == "" {
			devID = newNeutralEmbyDeviceID()
		}
		res := a.runEdgeAccountKeepAlive(ctx, run, target, policy, identity, mode, playDur, progressStep, rateBytesPerSec, acc.Username, acc.Password, devID)
		accRep := edgeKeepAliveAccountReport{
			AccountID:   acc.AccountID,
			DeviceID:    devID,
			Status:      res.status,
			Message:     res.message,
			ItemName:    res.itemName,
			DurationSec: res.durationSec,
			BytesRead:   res.bytesRead,
		}
		report.Accounts = append(report.Accounts, accRep)
		switch res.status {
		case "ok":
			okCount++
		case "preempted":
			preempted = true
		case "stopped":
			stopped = true
		default:
			failCount++
			failDetails = append(failDetails, firstNonEmptyString(acc.AccountName, acc.Username)+"："+res.message)
		}
		if preempted || stopped {
			break
		}
	}

	report.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	switch {
	case preempted:
		report.Status = "preempted"
		report.Message = "从机检测到真人开始播放，已 0ms 本地中断保活并释放连接，1 小时后自动重试"
	case stopped:
		report.Status = "stopped"
		report.Message = "已手动停止本次从机保活"
	case failCount > 0:
		report.Status = "failed"
		report.Message = fmt.Sprintf("成功 %d / 失败 %d：%s", okCount, failCount, strings.Join(failDetails, "；"))
	case okCount > 0:
		modeLabel := fmt.Sprintf("从机本地拉流 %d 分钟", max(1, task.PlayMinutes))
		if mode == keepAliveModeLogin {
			modeLabel = "从机轻量登录"
		}
		report.Status = "ok"
		report.Message = fmt.Sprintf("%s完成，共保活 %d 个账号", modeLabel, okCount)
	default:
		report.Status = "failed"
		report.Message = "没有可保活的账号"
	}
	return report
}

func (a *edgeAgent) runEdgeAccountKeepAlive(
	ctx context.Context,
	run *edgeLocalKeepAliveRun,
	target *url.URL,
	policy UAHeaderPolicy,
	identity keepAliveClientIdentity,
	mode string,
	targetDur, progressStep time.Duration,
	rateBytesPerSec int64,
	username, password, deviceID string,
) keepAliveAccountResult {
	apiClient := &http.Client{
		Transport: a.egressClient.Transport,
		Timeout:   keepAliveRequestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	streamClient := &http.Client{
		Transport: a.upstreamClient.Transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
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

	var lastOriginReason string
	doOriginJSON := func(reqCtx context.Context, method, relPath, rawQuery, token string, payload any, out any) (int, error) {
		u := *target
		u.Path = singleJoiningSlash(target.Path, relPath)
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
		req.Header.Set("User-Agent", identity.UserAgent)
		req.Header.Set("X-Emby-Authorization", authHeader)
		if token != "" {
			req.Header.Set("X-Emby-Token", token)
		}
		if identity.RespectSiteUAPolicy {
			applyUAHeaderPolicy(req.Header, policy)
		}
		// #nosec G704 -- target authority comes from administrator-configured site target encrypted inside the control envelope.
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
		if run.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占"}
		}
		if run.stoppedManual.Load() {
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

	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), keepAliveCleanupTimeout)
		defer cancel()
		_, _ = doOriginJSON(cleanCtx, http.MethodPost, "/Sessions/Logout", "", token, nil, nil)
	}()

	_, _ = doOriginJSON(ctx, http.MethodGet, "/Users/"+url.PathEscape(uid)+"/Views", "", token, nil, nil)
	if mode == keepAliveModeLogin {
		_, _ = doOriginJSON(ctx, http.MethodGet, "/Users/"+url.PathEscape(uid), "", token, nil, nil)
		_, _ = doOriginJSON(ctx, http.MethodGet, "/Users/"+url.PathEscape(uid)+"/Items/Latest", "Limit=5", token, nil, nil)
		if run.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占"}
		}
		if run.stoppedManual.Load() {
			return keepAliveAccountResult{status: "stopped", message: "已手动停止"}
		}
		return keepAliveAccountResult{status: "ok", message: "从机轻量登录保活成功"}
	}

	// 2. Pick low-bitrate video item
	dummyMgr := &siteKeepAliveManager{}
	item, pickErr := dummyMgr.pickKeepAliveMediaItem(ctx, doOriginJSON, uid, token, targetDur)
	if pickErr != nil {
		if run.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占"}
		}
		return keepAliveAccountResult{status: "failed", message: "未找到可播放视频：" + pickErr.Error()}
	}

	// 3. PlaybackInfo
	playSessionID, mediaSourceID, streamURL, pbErr := dummyMgr.fetchKeepAlivePlaybackInfo(ctx, doOriginJSON, target, uid, token, deviceID, item)
	if pbErr != nil {
		if run.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占", itemName: item.Name}
		}
		return keepAliveAccountResult{status: "failed", message: "获取播放信息失败：" + pbErr.Error(), itemName: item.Name}
	}

	// 4. Playing + guaranteed Stopped
	startedAt := time.Now()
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
		cleanCtx, cancel := context.WithTimeout(context.Background(), keepAliveCleanupTimeout)
		defer cancel()
		posTicks := elapsedAtomic.Load() / 100
		if posTicks <= 0 {
			posTicks = max(int64(0), time.Since(startedAt).Nanoseconds()/100)
		}
		_, _ = doOriginJSON(cleanCtx, http.MethodPost, "/Sessions/Playing/Stopped", "", token, map[string]any{
			"ItemId":        item.ID,
			"MediaSourceId": mediaSourceID,
			"PlaySessionId": playSessionID,
			"PositionTicks": posTicks,
		}, nil)
	}()

	// 5. Open stream following external 302s while stripping Emby auth headers across hosts
	streamCtx, streamCancel := context.WithTimeout(ctx, targetDur+3*time.Minute)
	defer streamCancel()
	bundle := &keepAliveTransportBundle{target: target, policy: policy}
	resp, streamErr := dummyMgr.openKeepAliveStream(streamCtx, streamClient, bundle, streamURL, token, authHeader, identity, 0)
	if streamErr != nil {
		if run.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占", itemName: item.Name}
		}
		if run.stoppedManual.Load() {
			return keepAliveAccountResult{status: "stopped", message: "已手动停止", itemName: item.Name}
		}
		return keepAliveAccountResult{status: "failed", message: "视频拉流失败：" + streamErr.Error(), itemName: item.Name}
	}
	defer resp.Body.Close()

	buf := make([]byte, keepAliveStreamChunkBytes)
	var totalBytes int64
	streamEOF := false
	nextProgressAt := startedAt.Add(progressStep)

	for {
		elapsed := time.Since(startedAt)
		elapsedAtomic.Store(elapsed.Nanoseconds())
		if elapsed >= targetDur {
			break
		}
		if run.preempted.Load() {
			return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占", itemName: item.Name, durationSec: int64(elapsed.Seconds()), bytesRead: totalBytes}
		}
		if run.stoppedManual.Load() {
			return keepAliveAccountResult{status: "stopped", message: "已手动停止", itemName: item.Name, durationSec: int64(elapsed.Seconds()), bytesRead: totalBytes}
		}
		if streamCtx.Err() != nil {
			if ctx.Err() != nil {
				return keepAliveAccountResult{status: "stopped", message: "任务已取消", itemName: item.Name, durationSec: int64(elapsed.Seconds()), bytesRead: totalBytes}
			}
			return keepAliveAccountResult{status: "failed", message: "拉流超时", itemName: item.Name, durationSec: int64(elapsed.Seconds()), bytesRead: totalBytes}
		}
		if !time.Now().Before(nextProgressAt) {
			_, _ = doOriginJSON(streamCtx, http.MethodPost, "/Sessions/Playing/Progress", "", token, map[string]any{
				"ItemId":        item.ID,
				"MediaSourceId": mediaSourceID,
				"PlaySessionId": playSessionID,
				"PlayMethod":    "DirectStream",
				"CanSeek":       true,
				"IsPaused":      false,
				"PositionTicks": elapsed.Nanoseconds() / 100,
				"EventName":     "TimeUpdate",
			}, nil)
			nextProgressAt = time.Now().Add(progressStep)
		}
		if !streamEOF {
			idleTimedOut := atomic.Bool{}
			idleTimer := time.AfterFunc(keepAliveStreamReadIdleTimeout, func() {
				idleTimedOut.Store(true)
				_ = resp.Body.Close()
			})
			n, rerr := resp.Body.Read(buf)
			idleTimer.Stop()
			if n > 0 {
				totalBytes += int64(n)
			}
			if rerr != nil {
				if idleTimedOut.Load() {
					return keepAliveAccountResult{status: "failed", message: "拉流空闲超时", itemName: item.Name, durationSec: int64(time.Since(startedAt).Seconds()), bytesRead: totalBytes}
				}
				if errors.Is(rerr, io.EOF) || totalBytes > 0 {
					streamEOF = true
				} else if run.preempted.Load() {
					return keepAliveAccountResult{status: "preempted", message: "被真人播放抢占", itemName: item.Name, durationSec: int64(time.Since(startedAt).Seconds()), bytesRead: totalBytes}
				} else {
					return keepAliveAccountResult{status: "failed", message: "拉流中断：" + rerr.Error(), itemName: item.Name, durationSec: int64(time.Since(startedAt).Seconds()), bytesRead: totalBytes}
				}
			}
			elapsedNow := time.Since(startedAt)
			expectedDur := time.Duration(float64(totalBytes) / float64(rateBytesPerSec) * float64(time.Second))
			if sleepFor := expectedDur - elapsedNow; sleepFor > 5*time.Millisecond {
				if rem := targetDur - elapsedNow; sleepFor > rem {
					sleepFor = rem
				}
				if sleepFor > progressStep {
					sleepFor = progressStep
				}
				_ = keepAliveSleep(streamCtx, sleepFor)
			}
		} else {
			rem := targetDur - time.Since(startedAt)
			step := min(rem, progressStep)
			if step > 0 {
				_ = keepAliveSleep(streamCtx, step)
			}
		}
	}

	finalElapsed := time.Since(startedAt)
	elapsedAtomic.Store(finalElapsed.Nanoseconds())
	return keepAliveAccountResult{
		status:      "ok",
		message:     fmt.Sprintf("从机已真实拉流播放 %s（%s）", item.Name, formatBytesForAlert(totalBytes)),
		itemName:    item.Name,
		durationSec: max(int64(1), int64(finalElapsed.Seconds())),
		bytesRead:   totalBytes,
	}
}

func (a *edgeAgent) sendLocalKeepAliveReport(callbackURL string, report edgeKeepAliveSiteReport) {
	endpoint := strings.TrimSpace(callbackURL)
	if endpoint == "" && a.cfg.MasterURL != "" {
		endpoint = strings.TrimRight(a.cfg.MasterURL, "/") + "/api/agent/keepalive-report"
	}
	if endpoint == "" {
		return
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return
	}
	body, err := json.Marshal(report)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	// #nosec G704 -- callback URL comes from the configured master URL or authenticated AES-GCM control envelope.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set("X-Yundu-Node-ID", strconv.FormatInt(a.cfg.NodeID, 10))
	resp, err := a.masterClient.Do(req)
	if err != nil {
		log.Printf("edge agent: keepalive report callback failed: %v", err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

// ---------------------------------------------------------------------------
// Signed push-control endpoint: POST /_yundu/ctrl

func (a *edgeAgent) handleCtrlRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	sealed := strings.TrimSpace(r.Header.Get(edgeCtrlTicketHeader))
	if sealed == "" {
		raw, err := io.ReadAll(io.LimitReader(r.Body, edgeCtrlMaxBodyBytes*2))
		if err == nil {
			sealed = strings.TrimSpace(string(raw))
		}
	}
	env, err := openEdgeCtrlEnvelope(a.cfg.Token, sealed)
	if err != nil || env.NodeID != a.cfg.NodeID {
		writeShareJSONError(w, http.StatusUnauthorized, "control ticket invalid")
		return
	}

	writeJSON := func(status int, payload any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
	}

	switch env.Action {
	case "ping":
		_, ispRes, _ := a.snapshotISPProbe()
		writeJSON(http.StatusOK, map[string]any{
			"ok":                true,
			"node_id":           a.cfg.NodeID,
			"version":           appVersion,
			"enabled":           a.nodeEnabled.Load(),
			"tls_active":        a.hasTLS(),
			"active_streams":    a.activeStreams.Load(),
			"memory_bytes":      currentProcessMemoryBytes(),
			"uptime_sec":        int64(time.Since(a.startedAt).Seconds()),
			"isp_probe_results": ispRes,
			"keepalive_running": a.runningLocalKeepAliveSiteIDs(),
		})
	case "probe_isp":
		select {
		case a.ispProbeTriggerCh <- true:
		default:
		}
		writeJSON(http.StatusOK, map[string]any{"ok": true, "triggered": true})
	case "upgrade":
		if env.Upgrade == nil || !validEdgeReleaseVersion(env.Upgrade.Version) || strings.TrimSpace(env.Upgrade.RequestID) == "" {
			writeShareJSONError(w, http.StatusBadRequest, "invalid upgrade payload")
			return
		}
		a.maybeTriggerUpgrade(context.WithoutCancel(r.Context()), env.Upgrade.Version, env.Upgrade.RequestID)
		writeJSON(http.StatusOK, map[string]any{"ok": true, "version": env.Upgrade.Version})
	case "set_enabled":
		if env.Enabled != nil {
			a.policyMu.Lock()
			a.nodeEnabled.Store(*env.Enabled)
			a.pushedEnabledAt = time.Now()
			a.policyMu.Unlock()
		}
		writeJSON(http.StatusOK, map[string]any{"ok": true, "enabled": a.nodeEnabled.Load()})
	case "revoke_session":
		if hash := strings.TrimSpace(env.Revoke); hash != "" {
			a.policyMu.Lock()
			a.revoked[hash] = true
			if a.pushedRevoked == nil {
				a.pushedRevoked = make(map[string]time.Time)
			}
			a.pushedRevoked[hash] = time.Now().Add(10 * time.Minute)
			a.policyMu.Unlock()
		}
		writeJSON(http.StatusOK, map[string]any{"ok": true})
	case "keepalive_run":
		if env.KeepAlive == nil {
			writeShareJSONError(w, http.StatusBadRequest, "missing keepalive payload")
			return
		}
		if err := a.startLocalKeepAlive(*env.KeepAlive); err != nil {
			writeShareJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(http.StatusOK, map[string]any{"ok": true, "started": true, "site_id": env.KeepAlive.SiteID})
	case "keepalive_stop":
		if env.KeepAlive == nil || env.KeepAlive.SiteID <= 0 {
			writeShareJSONError(w, http.StatusBadRequest, "missing site_id")
			return
		}
		stopped := a.stopLocalKeepAlive(env.KeepAlive.SiteID)
		writeJSON(http.StatusOK, map[string]any{"ok": true, "stopped": stopped})
	default:
		writeShareJSONError(w, http.StatusBadRequest, "unknown control action")
	}
}
