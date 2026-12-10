package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTelegramV1100DashboardAndModules(t *testing.T) {
	b, f := newTestTelegramBot(t)

	// Create a site + source account for testing keep-alive, share user, and redeem codes.
	site, err := b.app.db.CreateSiteRecord(Site{
		Name:            "DemoEmby",
		TargetURL:       "https://origin.example",
		ListenPort:      freePort(t),
		IngressMode:     ingressModePath,
		PathPrefix:      "/demo",
		StreamHosts:     "[]",
		FailoverTargets: "[]",
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.app.db.saveSiteAccount(site.ID, 0, SiteAccountInput{
		AccountName: "OriginMain",
		Username:    "origin_u",
		Password:    "origin_p",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. /start live dashboard & /help
	tgText(t, b, "/start")
	if !strings.Contains(f.lastText(), "云渡管理面板") || !strings.Contains(f.lastText(), "实时观影") || !strings.Contains(f.lastText(), "源站保活") {
		t.Fatalf("unexpected /start dashboard: %s", f.lastText())
	}
	tgText(t, b, "/help")
	if !strings.Contains(f.lastText(), "/keepalive") || !strings.Contains(f.lastText(), "/nodes") || !strings.Contains(f.lastText(), "/update") {
		t.Fatalf("unexpected /help text: %s", f.lastText())
	}

	// 2. /live empty + populated + confirm-then-kick
	tgText(t, b, "/live")
	if !strings.Contains(f.lastText(), "暂无在线分享会话") {
		t.Fatalf("expected empty /live, got: %s", f.lastText())
	}

	// Create a share user via /share wizard
	tgText(t, b, "/share")
	tgHandle(t, b, testTelegramCallback(101, "sh:new"))
	tgText(t, b, "alice_tg")
	tgChoose(t, b, "gen_pass")
	tgChoose(t, b, "30")
	tgChoose(t, b, "100")
	tgChoose(t, b, "yes")
	if !strings.Contains(f.lastText(), "分享账号 alice_tg 已创建") {
		t.Fatalf("share create failed: %s", f.lastText())
	}

	userIDs, err := b.app.db.listShareUserIDs()
	if err != nil || len(userIDs) != 1 {
		t.Fatalf("expected 1 share user, got %v err=%v", userIDs, err)
	}
	uid := userIDs[0]

	// Share user detail, quick renew +30d, quick quota +100G, login card, toggle confirm
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("sh:v:%d", uid)))
	if !strings.Contains(f.lastText(), "分享账号：alice_tg") {
		t.Fatalf("unexpected share detail: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("sh:ren:%d:30", uid)))
	if !strings.Contains(f.lastText(), "续期 30 天") {
		t.Fatalf("quick renew failed: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("sh:q:%d:100", uid)))
	if !strings.Contains(f.lastText(), "增加 100 GB") {
		t.Fatalf("quick quota failed: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("sh:card:%d", uid)))
	if !strings.Contains(f.lastText(), "alice_tg") {
		t.Fatalf("login card failed: %s", f.lastText())
	}

	// Inject a live session and test /live kick flow
	tokenHash := "deadbeef00112233445566778899aabb"
	if _, err := b.app.db.db.Exec(
		`INSERT INTO share_user_sessions(token_hash, share_user_id, site_id, token_ciphertext, device_id, device_name, client, client_ip, last_seen_at) VALUES(?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP)`,
		tokenHash, uid, site.ID, "", "dev-1", "iPhone 16", "Infuse", "1.2.3.4",
	); err != nil {
		t.Fatal(err)
	}
	b.app.pm.shares.mu.Lock()
	b.app.pm.shares.sessions[tokenHash] = shareSessionEntry{userID: uid, siteID: site.ID, deviceName: "iPhone 16", clientName: "Infuse", clientIP: "1.2.3.4"}
	act := &shareSessionActivity{playing: true, lastPlaybackAt: time.Now(), lastNodeName: defaultMasterNodeName}
	act.rate.addMasterBytes(2*1024*1024, time.Now())
	pos := int64(125)
	act.mediaTitle.current = &sharePlaybackTitle{
		identity:        playbackTitleIdentity{itemID: "item1"},
		metadata:        playbackItemMetadata{title: "Interstellar", durationSeconds: 6000},
		positionSeconds: &pos,
	}
	act.mediaTitle.updatedAt = time.Now()
	b.app.pm.shares.activity[tokenHash] = act
	b.app.pm.shares.mu.Unlock()

	tgText(t, b, "/live")
	if !strings.Contains(f.lastText(), "alice_tg") || !strings.Contains(f.lastText(), "Interstellar") {
		t.Fatalf("expected active stream in /live, got: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("lv:k:%d:%s", uid, tokenHash[:16])))
	if !strings.Contains(f.lastText(), "准备强制断开设备") {
		t.Fatalf("expected kick confirmation, got: %s", f.lastText())
	}
	tgChoose(t, b, "yes")
	if !strings.Contains(f.lastText(), "已强制断开 alice_tg") {
		t.Fatalf("expected kick success, got: %s", f.lastText())
	}

	// 3. /nodes overview, master detail, edge node detail, probe, reset circuit, toggle, upgrade
	if b.app.pm.edges == nil {
		b.app.pm.edges = newEdgeNodeRuntime(b.app.db, b.app.pm, nil)
	}
	res, err := b.app.db.db.Exec(
		`INSERT INTO edge_nodes(name, public_port, public_ip, tls_mode, token_hash, enabled, agent_version) VALUES('Tokyo-Edge', 19090, '198.51.100.10', 'http', 'h1', 1, 'v1.9.0')`,
	)
	if err != nil {
		t.Fatal(err)
	}
	edgeID, _ := res.LastInsertId()
	if err := b.app.pm.edges.reload(); err != nil {
		t.Fatal(err)
	}
	b.app.pm.edges.mu.Lock()
	if st := b.app.pm.edges.nodes[edgeID]; st != nil {
		st.lastSeen = time.Now()
		st.agentVersion = "v1.9.0"
		st.activeStreams = 1
		st.currentBps = 3 * 1024 * 1024
	}
	b.app.pm.edges.mu.Unlock()

	tgText(t, b, "/nodes")
	if !strings.Contains(f.lastText(), "Tokyo-Edge") || !strings.Contains(f.lastText(), "节点中心") {
		t.Fatalf("unexpected /nodes view: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("nd:v:%d", edgeID)))
	if !strings.Contains(f.lastText(), "Tokyo-Edge") || !strings.Contains(f.lastText(), "v1.9.0") {
		t.Fatalf("unexpected node detail: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("nd:up:%d", edgeID)))
	tgChoose(t, b, "yes")
	if !strings.Contains(f.lastText(), "已向从机 Tokyo-Edge 下发升级指令") {
		t.Fatalf("single edge upgrade failed: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, "nd:upall"))
	tgChoose(t, b, "yes")
	if !strings.Contains(f.lastText(), "已向 1 台从机下发升级指令") {
		t.Fatalf("batch edge upgrade failed: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("nd:tg:%d", edgeID)))
	tgChoose(t, b, "yes")
	if !strings.Contains(f.lastText(), "已停用") {
		t.Fatalf("edge toggle failed: %s", f.lastText())
	}

	// 4. /redeem quick create & revoke
	tgText(t, b, "/redeem")
	if !strings.Contains(f.lastText(), "兑换码中心") {
		t.Fatalf("unexpected /redeem view: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, "rd:mk:register:30:100"))
	if !strings.Contains(f.lastText(), "YD-") || !strings.Contains(f.lastText(), "开号兑换码") {
		t.Fatalf("redeem quick create failed: %s", f.lastText())
	}
	codes, _ := b.app.db.listRedeemCodes()
	if len(codes) != 1 {
		t.Fatalf("expected 1 redeem code, got %d", len(codes))
	}
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("rd:rev:%d", codes[0].ID)))
	tgChoose(t, b, "yes")
	if !strings.Contains(f.lastText(), "已作废") {
		t.Fatalf("redeem revoke failed: %s", f.lastText())
	}

	// 5. /keepalive toggle, mode, duration, interval
	tgText(t, b, "/keepalive")
	if !strings.Contains(f.lastText(), "DemoEmby") {
		t.Fatalf("unexpected /keepalive view: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("ka:tog:%d", site.ID)))
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("ka:min:%d:15", site.ID)))
	tgHandle(t, b, testTelegramCallback(101, fmt.Sprintf("ka:day:%d:14", site.ID)))
	kaStatus, _ := b.app.keepAliveManager().getSiteStatus(site.ID)
	if !kaStatus.Enabled || kaStatus.PlayMinutes != 15 || kaStatus.IntervalDay != 14 {
		t.Fatalf("keepalive telegram config mismatch: %+v", kaStatus)
	}

	// 6. /update check & confirm-then-trigger
	var startedVersion string
	b.updateChecker = func(_ context.Context) (updateRelease, error) {
		return updateRelease{
			Current:   appVersion,
			Latest:    "v9.9.9",
			Available: true,
			Supported: true,
			Notes:     "New features!",
		}, nil
	}
	b.updateStarter = func(_ context.Context, version string) (updateJob, error) {
		startedVersion = version
		return updateJob{State: "running", Version: version, Message: "Downloading v9.9.9"}, nil
	}
	tgText(t, b, "/update")
	if !strings.Contains(f.lastText(), "v9.9.9") || !strings.Contains(f.lastText(), "发现新版本") {
		t.Fatalf("unexpected /update view: %s", f.lastText())
	}
	tgHandle(t, b, testTelegramCallback(101, "sys:up:v9.9.9"))
	tgChoose(t, b, "yes")
	if startedVersion != "v9.9.9" || !strings.Contains(f.lastText(), "已启动更新到 v9.9.9") {
		t.Fatalf("system update trigger failed: ver=%q text=%s", startedVersion, f.lastText())
	}
}
