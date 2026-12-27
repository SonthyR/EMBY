package main

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

func (b *telegramBot) listAllEdgeNodeViews() (EdgeNode, []EdgeNode) {
	origin := b.settings.PublicURL
	master := b.app.buildMasterNodeView(origin)
	edges := make([]EdgeNode, 0)
	if b.app.pm == nil || b.app.pm.edges == nil || b.app.db == nil {
		return master, edges
	}
	rows, err := b.app.db.db.Query(`SELECT id FROM edge_nodes ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return master, edges
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	for _, id := range ids {
		if view, ok := b.app.buildEdgeNodeView(id, origin, false); ok {
			edges = append(edges, view)
		}
	}
	return master, edges
}

func telegramNodeStatusIcon(n EdgeNode) string {
	if !n.Enabled {
		return "⏸"
	}
	if !n.Online {
		return "🔴"
	}
	if n.AnyCircuitTripped {
		return "🟠"
	}
	return "🟢"
}

func (b *telegramBot) nodesView(ctx context.Context, chatID int64, page int) error {
	delete(b.sessions, chatID)
	master, edges := b.listAllEdgeNodeViews()

	onlineEdges := 0
	outdatedOnline := 0
	totalStreams := master.ActiveStreams
	totalBps := master.CurrentBps
	for _, n := range edges {
		if n.Online {
			onlineEdges++
			if n.UpgradeAvailable {
				outdatedOnline++
			}
		}
		totalStreams += n.ActiveStreams
		totalBps += n.CurrentBps
	}

	var sb strings.Builder
	sb.WriteString("🛰 节点中心\n\n")
	rateStr := ""
	if totalBps > 0 {
		rateStr = " · 总速率 " + formatTelegramRate(totalBps)
	}
	sb.WriteString(fmt.Sprintf("主机：🟢 %s（%s）\n从机：%d/%d 在线 · 总播放 %d 路%s\n",
		master.Name, appVersion, onlineEdges, len(edges), totalStreams, rateStr))

	allNodes := append([]EdgeNode{master}, edges...)
	const pageSize = 7
	totalPages := (len(allNodes) + pageSize - 1) / pageSize
	page = max(0, min(page, totalPages-1))
	start := page * pageSize
	end := min(start+pageSize, len(allNodes))

	keys := telegramKeyboard{}
	for _, n := range allNodes[start:end] {
		tag := "🛰"
		if n.ID == 0 {
			tag = "🏠"
		}
		icon := telegramNodeStatusIcon(n)
		rate := formatTelegramRate(n.CurrentBps)
		if rate != "" {
			rate = " · " + rate
		}
		quota := formatTelegramBytes(n.TrafficUsed)
		if n.TrafficQuota > 0 {
			quota += "/" + formatTelegramBytes(n.TrafficQuota)
		}
		upMark := ""
		if n.UpgradeAvailable {
			upMark = " ⬆️"
		}
		sb.WriteString(fmt.Sprintf("\n%s %s %s%s\n   %d路%s · 流量 %s",
			icon, tag, n.Name, upMark, n.ActiveStreams, rate, quota))
		if n.AgentVersion != "" {
			sb.WriteString(" · " + n.AgentVersion)
		}
		btnText := fmt.Sprintf("%s %s (%d路)%s", icon, truncateTelegramText(n.Name, 22), n.ActiveStreams, upMark)
		keys = append(keys, []telegramButton{telegramButtonFor(btnText, fmt.Sprintf("nd:v:%d", n.ID))})
	}

	if outdatedOnline > 0 {
		keys = append(keys, []telegramButton{
			telegramButtonFor(fmt.Sprintf("⬆️ 一键升级全部从机 (%d)", outdatedOnline), "nd:upall"),
		})
	}
	nav := []telegramButton{}
	if page > 0 {
		nav = append(nav, telegramButtonFor("⬅️ 上一页", fmt.Sprintf("nd:p:%d", page-1)))
	}
	nav = append(nav, telegramButtonFor("🔄 刷新", fmt.Sprintf("nd:p:%d", page)))
	if end < len(allNodes) {
		nav = append(nav, telegramButtonFor("下一页 ➡️", fmt.Sprintf("nd:p:%d", page+1)))
	}
	keys = append(keys, nav)
	keys = append(keys, []telegramButton{telegramButtonFor("🏠 主菜单", "home")})
	return b.send(ctx, chatID, sb.String(), keys)
}

func (b *telegramBot) nodeDetailView(ctx context.Context, chatID, nodeID int64) error {
	delete(b.sessions, chatID)
	var node EdgeNode
	if nodeID == 0 {
		node = b.app.buildMasterNodeView(b.settings.PublicURL)
	} else {
		view, ok := b.app.buildEdgeNodeView(nodeID, b.settings.PublicURL, false)
		if !ok {
			return fmt.Errorf("从机不存在")
		}
		node = view
	}

	statusLabel := "在线"
	if !node.Enabled {
		statusLabel = "已停用"
	} else if !node.Online {
		statusLabel = "离线"
	} else if node.AnyCircuitTripped {
		statusLabel = "部分运营商熔断"
	}

	quota := "不限"
	if node.TrafficQuota > 0 {
		quota = formatTelegramBytes(node.TrafficQuota)
	}
	rate := formatTelegramRate(node.CurrentBps)
	if rate == "" {
		rate = "0 B/s"
	}

	var sb strings.Builder
	if nodeID == 0 {
		sb.WriteString(fmt.Sprintf("🏠 %s（主机）\n\n", node.Name))
	} else {
		sb.WriteString(fmt.Sprintf("🛰 %s（从机 #%d）\n\n", node.Name, node.ID))
	}
	sb.WriteString(fmt.Sprintf("状态：%s %s\n", telegramNodeStatusIcon(node), statusLabel))
	sb.WriteString(fmt.Sprintf("版本：%s\n", firstNonEmptyString(node.AgentVersion, appVersion)))
	sb.WriteString(fmt.Sprintf("实时播放：%d 路 · 速率 %s\n", node.ActiveStreams, rate))
	sb.WriteString(fmt.Sprintf("本周期流量：%s / %s\n", formatTelegramBytes(node.TrafficUsed), quota))
	if node.MemoryBytes > 0 && node.MemoryBytes <= math.MaxInt64 {
		sb.WriteString(fmt.Sprintf("内存占用：%s", formatTelegramBytes(int64(node.MemoryBytes))))
		if node.UptimeSec > 0 {
			sb.WriteString(" · 运行 " + (time.Duration(node.UptimeSec) * time.Second).Round(time.Minute).String())
		}
		sb.WriteByte('\n')
	}
	if node.UpgradeStatus != "" {
		sb.WriteString(fmt.Sprintf("升级状态：%s（目标 %s）\n", node.UpgradeStatus, node.UpgradeTarget))
	}
	if len(node.UpstreamLatencies) > 0 {
		sb.WriteString("\n源站探测延迟：\n")
		limit := min(len(node.UpstreamLatencies), 5)
		for _, lat := range node.UpstreamLatencies[:limit] {
			if lat.LatencyMs < 0 {
				sb.WriteString(fmt.Sprintf("• %s：不可达\n", lat.SiteName))
			} else {
				sb.WriteString(fmt.Sprintf("• %s：%d ms\n", lat.SiteName, lat.LatencyMs))
			}
		}
	}

	keys := telegramKeyboard{
		{
			telegramButtonFor("⚡ 触发三网探测", fmt.Sprintf("nd:pr:%d", nodeID)),
			telegramButtonFor("🔄 重置熔断", fmt.Sprintf("nd:rc:%d", nodeID)),
		},
	}
	if nodeID > 0 {
		toggleText := "⏸ 停用节点"
		if !node.Enabled {
			toggleText = "▶️ 启用节点"
		}
		row := []telegramButton{telegramButtonFor(toggleText, fmt.Sprintf("nd:tg:%d", nodeID))}
		if node.Online {
			upText := "⬆️ 远程升级"
			if node.UpgradeAvailable {
				upText = "⬆️ 升级到 " + appVersion
			}
			row = append(row, telegramButtonFor(upText, fmt.Sprintf("nd:up:%d", nodeID)))
		}
		keys = append(keys, row)
	}
	keys = append(keys, []telegramButton{
		telegramButtonFor("🔄 刷新", fmt.Sprintf("nd:v:%d", nodeID)),
		telegramButtonFor("⬅️ 节点列表", "nd:p:0"),
	})
	keys = append(keys, []telegramButton{telegramButtonFor("🏠 主菜单", "home")})
	return b.send(ctx, chatID, sb.String(), keys)
}

func (b *telegramBot) handleNodesCallback(ctx context.Context, chatID int64, parts []string) error {
	if len(parts) < 2 {
		return b.nodesView(ctx, chatID, 0)
	}
	switch parts[1] {
	case "p":
		page := 0
		if len(parts) >= 3 {
			page, _ = strconv.Atoi(parts[2])
		}
		return b.nodesView(ctx, chatID, page)
	case "v":
		if len(parts) < 3 {
			return b.nodesView(ctx, chatID, 0)
		}
		nodeID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return fmt.Errorf("无效的节点编号")
		}
		return b.nodeDetailView(ctx, chatID, nodeID)
	case "pr":
		if len(parts) < 3 {
			return b.nodesView(ctx, chatID, 0)
		}
		nodeID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return fmt.Errorf("无效的节点编号")
		}
		if b.app.pm == nil || b.app.pm.edges == nil {
			return fmt.Errorf("节点模块未初始化")
		}
		if nodeID == 0 {
			probeParent := context.WithoutCancel(ctx)
			go func() {
				probeCtx, cancel := context.WithTimeout(probeParent, 10*time.Second)
				defer cancel()
				b.app.pm.edges.probeMasterISPOnce(probeCtx)
			}()
		} else {
			b.app.pm.edges.mu.Lock()
			if st := b.app.pm.edges.nodes[nodeID]; st != nil {
				st.ispForceProbeID = newEdgeUpgradeRequestID()
			}
			b.app.pm.edges.mu.Unlock()
		}
		return b.send(ctx, chatID, "⚡ 已下发三网延迟探测指令，几秒后点击刷新查看最新数据。", telegramKeyboard{
			{telegramButtonFor("🔄 查看节点", fmt.Sprintf("nd:v:%d", nodeID)), telegramButtonFor("⬅️ 节点列表", "nd:p:0")},
		})
	case "rc":
		if len(parts) < 3 {
			return b.nodesView(ctx, chatID, 0)
		}
		nodeID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return fmt.Errorf("无效的节点编号")
		}
		if b.app.pm == nil || b.app.pm.edges == nil {
			return fmt.Errorf("节点模块未初始化")
		}
		b.app.pm.edges.mu.Lock()
		if nodeID == 0 {
			resetISPCircuits(b.app.pm.edges.master.ispHealth)
		} else if st := b.app.pm.edges.nodes[nodeID]; st != nil {
			resetISPCircuits(st.ispHealth)
		}
		b.app.pm.edges.mu.Unlock()
		return b.nodeDetailView(ctx, chatID, nodeID)
	case "tg":
		if len(parts) < 3 {
			return b.nodesView(ctx, chatID, 0)
		}
		nodeID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || nodeID <= 0 {
			return fmt.Errorf("无效的从机编号")
		}
		view, ok := b.app.buildEdgeNodeView(nodeID, b.settings.PublicURL, false)
		if !ok {
			return fmt.Errorf("从机不存在")
		}
		s := b.newSession(chatID, "node-toggle", nil)
		s.Draft["node_id"] = nodeID
		s.Draft["node_name"] = view.Name
		s.Draft["next_enabled"] = !view.Enabled
		action := "启用"
		if view.Enabled {
			action = "停用"
		}
		return b.confirm(ctx, chatID, s, fmt.Sprintf("🛰 准备%s从机：%s", action, view.Name))
	case "up":
		if len(parts) < 3 {
			return b.nodesView(ctx, chatID, 0)
		}
		nodeID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || nodeID <= 0 {
			return fmt.Errorf("无效的从机编号")
		}
		view, ok := b.app.buildEdgeNodeView(nodeID, b.settings.PublicURL, false)
		if !ok {
			return fmt.Errorf("从机不存在")
		}
		s := b.newSession(chatID, "node-upgrade", nil)
		s.Draft["node_id"] = nodeID
		s.Draft["node_name"] = view.Name
		s.Draft["target_version"] = appVersion
		return b.confirm(ctx, chatID, s, fmt.Sprintf("⬆️ 准备远程升级从机\n\n节点：%s\n当前版本：%s\n目标版本：%s\n\n从机将在下次心跳拉取新二进制并自动重启。",
			view.Name, firstNonEmptyString(view.AgentVersion, "未知"), appVersion))
	case "upall":
		_, edges := b.listAllEdgeNodeViews()
		var ids []int64
		var names []string
		for _, n := range edges {
			if n.Online && n.UpgradeAvailable {
				ids = append(ids, n.ID)
				names = append(names, fmt.Sprintf("%s (%s)", n.Name, n.AgentVersion))
			}
		}
		if len(ids) == 0 {
			return b.send(ctx, chatID, "✅ 所有在线从机均已是最新版本（"+appVersion+"）。", telegramKeyboard{
				{telegramButtonFor("⬅️ 节点列表", "nd:p:0"), telegramButtonFor("🏠 主菜单", "home")},
			})
		}
		s := b.newSession(chatID, "node-upgrade-all", nil)
		s.Draft["node_ids"] = ids
		return b.confirm(ctx, chatID, s, fmt.Sprintf("⬆️ 准备批量升级 %d 台在线从机到 %s：\n\n• %s",
			len(ids), appVersion, strings.Join(names, "\n• ")))
	}
	return b.nodesView(ctx, chatID, 0)
}

func (b *telegramBot) applyNodeSession(ctx context.Context, chatID int64, s *telegramSession) error {
	switch s.Action {
	case "node-toggle":
		nodeID, _ := s.Draft["node_id"].(int64)
		nodeName, _ := s.Draft["node_name"].(string)
		nextEnabled, _ := s.Draft["next_enabled"].(bool)
		if _, err := b.app.db.db.Exec(`UPDATE edge_nodes SET enabled=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, sqliteBool(nextEnabled), nodeID); err != nil {
			return fmt.Errorf("更新从机状态失败")
		}
		if b.app.pm != nil && b.app.pm.edges != nil {
			_ = b.app.pm.edges.reload()
		}
		label := "已停用"
		if nextEnabled {
			label = "已启用"
		}
		return b.send(ctx, chatID, fmt.Sprintf("✅ 从机 %s %s。", nodeName, label), telegramKeyboard{
			{telegramButtonFor("🛰 查看节点", fmt.Sprintf("nd:v:%d", nodeID)), telegramButtonFor("⬅️ 节点列表", "nd:p:0")},
		})
	case "node-upgrade":
		nodeID, _ := s.Draft["node_id"].(int64)
		nodeName, _ := s.Draft["node_name"].(string)
		target, _ := s.Draft["target_version"].(string)
		if target == "" {
			target = appVersion
		}
		if b.app.pm != nil && b.app.pm.edges != nil {
			b.app.pm.edges.mu.Lock()
			if st := b.app.pm.edges.nodes[nodeID]; st != nil {
				st.upgradeTarget = target
				st.upgradeRequestID = newEdgeUpgradeRequestID()
				st.upgradeStatus = "pending"
			}
			b.app.pm.edges.mu.Unlock()
		}
		return b.send(ctx, chatID, fmt.Sprintf("🚀 已向从机 %s 下发升级指令（目标 %s），请稍后刷新查看状态。", nodeName, target), telegramKeyboard{
			{telegramButtonFor("🔄 查看节点", fmt.Sprintf("nd:v:%d", nodeID)), telegramButtonFor("⬅️ 节点列表", "nd:p:0")},
		})
	case "node-upgrade-all":
		ids, _ := s.Draft["node_ids"].([]int64)
		count := 0
		if b.app.pm != nil && b.app.pm.edges != nil {
			b.app.pm.edges.mu.Lock()
			for _, id := range ids {
				if st := b.app.pm.edges.nodes[id]; st != nil {
					st.upgradeTarget = appVersion
					st.upgradeRequestID = newEdgeUpgradeRequestID()
					st.upgradeStatus = "pending"
					count++
				}
			}
			b.app.pm.edges.mu.Unlock()
		}
		return b.send(ctx, chatID, fmt.Sprintf("🚀 已向 %d 台从机下发升级指令（目标 %s）。", count, appVersion), telegramKeyboard{
			{telegramButtonFor("🛰 节点列表", "nd:p:0"), telegramButtonFor("🏠 主菜单", "home")},
		})
	}
	return fmt.Errorf("不支持的节点操作")
}
