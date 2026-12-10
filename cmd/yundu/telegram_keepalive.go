package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func telegramKeepAliveIcon(status string, running, enabled bool) string {
	if running {
		return "⏳"
	}
	if !enabled {
		return "⏸"
	}
	switch status {
	case "ok":
		return "✅"
	case "failed":
		return "❌"
	case "preempted":
		return "⚡"
	default:
		return "🟢"
	}
}

func formatTelegramShortTime(iso string, loc *time.Location) string {
	iso = strings.TrimSpace(iso)
	if iso == "" {
		return "—"
	}
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return iso
	}
	if loc != nil {
		t = t.In(loc)
	}
	return t.Format("01-02 15:04")
}

func (b *telegramBot) keepAliveView(ctx context.Context, chatID int64, page int) error {
	delete(b.sessions, chatID)
	mgr := b.app.keepAliveManager()
	items, err := mgr.listSiteStatuses()
	if err != nil {
		return fmt.Errorf("读取保活列表失败")
	}
	if len(items) == 0 {
		return b.send(ctx, chatID, "💓 源站账号保活\n\n还没有配置站点，先添加一个站点吧。", telegramKeyboard{
			{telegramButtonFor("➕ 添加站点", "add"), telegramButtonFor("🏠 主菜单", "home")},
		})
	}

	settings := b.app.db.currentSystemSettings()
	loc := timezoneLocationByName(settings.ScheduleTimezoneName, settings.ScheduleTimezone)
	enabledCount, runningCount, failCount := 0, 0, 0
	for _, item := range items {
		if item.Enabled {
			enabledCount++
		}
		if item.Running {
			runningCount++
		}
		if item.LastStatus == "failed" {
			failCount++
		}
	}

	var sb strings.Builder
	sb.WriteString("💓 源站账号固定保活\n\n")
	sb.WriteString(fmt.Sprintf("已开启：%d/%d 站点 · 运行中：%d · 最近异常：%d\n", enabledCount, len(items), runningCount, failCount))
	sb.WriteString("默认采用真实拉流播放（真人播放时自动中断让路）。\n")

	const pageSize = 7
	totalPages := (len(items) + pageSize - 1) / pageSize
	page = max(0, min(page, totalPages-1))
	start := page * pageSize
	end := min(start+pageSize, len(items))

	keys := telegramKeyboard{}
	for _, item := range items[start:end] {
		icon := telegramKeepAliveIcon(item.LastStatus, item.Running, item.Enabled)
		modeStr := fmt.Sprintf("拉流%d分", item.PlayMinutes)
		if item.Mode == keepAliveModeLogin {
			modeStr = "轻量登录"
		}
		nextStr := formatTelegramShortTime(item.NextRunAt, loc)
		sb.WriteString(fmt.Sprintf("\n%s %s（每%d天 · %s · 账号%d）",
			icon, item.SiteName, item.IntervalDay, modeStr, item.EligibleCount))
		if item.Running {
			sb.WriteString("\n   正在保活：" + firstNonEmptyString(item.RunningAccount, "执行中"))
		} else if item.Enabled {
			sb.WriteString("\n   下次执行：" + nextStr)
		}
		keys = append(keys, []telegramButton{
			telegramButtonFor(fmt.Sprintf("%s %s", icon, truncateTelegramText(item.SiteName, 24)), fmt.Sprintf("ka:site:%d", item.SiteID)),
		})
	}

	if enabledCount > 0 {
		keys = append(keys, []telegramButton{telegramButtonFor("▶️ 全部已开启站点立即保活", "ka:runall")})
	}
	nav := []telegramButton{}
	if page > 0 {
		nav = append(nav, telegramButtonFor("⬅️ 上一页", fmt.Sprintf("ka:p:%d", page-1)))
	}
	nav = append(nav, telegramButtonFor("🔄 刷新", fmt.Sprintf("ka:p:%d", page)))
	if end < len(items) {
		nav = append(nav, telegramButtonFor("下一页 ➡️", fmt.Sprintf("ka:p:%d", page+1)))
	}
	keys = append(keys, nav)
	keys = append(keys, []telegramButton{telegramButtonFor("🏠 主菜单", "home")})
	return b.send(ctx, chatID, sb.String(), keys)
}

func (b *telegramBot) keepAliveSiteView(ctx context.Context, chatID, siteID int64) error {
	delete(b.sessions, chatID)
	mgr := b.app.keepAliveManager()
	status, err := mgr.getSiteStatus(siteID)
	if err != nil {
		return fmt.Errorf("站点不存在")
	}
	settings := b.app.db.currentSystemSettings()
	loc := timezoneLocationByName(settings.ScheduleTimezoneName, settings.ScheduleTimezone)

	modeLabel := fmt.Sprintf("真实拉流播放（%d 分钟 · 限速 %d KB/s）", status.PlayMinutes, status.MaxRateKBps)
	if status.Mode == keepAliveModeLogin {
		modeLabel = "轻量登录（仅登录 + 浏览媒体库）"
	}
	enableLabel := "未开启"
	if status.Enabled {
		enableLabel = fmt.Sprintf("已开启（每 %d 天固定执行）", status.IntervalDay)
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("💓 %s · 源站保活\n\n", status.SiteName))
	sb.WriteString("计划：" + enableLabel + "\n")
	sb.WriteString("方式：" + modeLabel + "\n")
	sb.WriteString(fmt.Sprintf("可用账号：%d 个\n", status.EligibleCount))
	if status.Running {
		sb.WriteString("状态：⏳ 保活运行中（" + firstNonEmptyString(status.RunningAccount, "准备中") + "）\n")
	} else if status.LastRunAt != "" {
		sb.WriteString(fmt.Sprintf("上次执行：%s · %s\n", formatTelegramShortTime(status.LastRunAt, loc), status.LastStatus))
	}
	if status.NextRunAt != "" {
		sb.WriteString("下次执行：" + formatTelegramShortTime(status.NextRunAt, loc) + "\n")
	}
	if status.LastMessage != "" {
		sb.WriteString("详情：" + truncateTelegramText(status.LastMessage, 180) + "\n")
	}
	if len(status.Accounts) > 0 {
		sb.WriteString("\n账号状态：\n")
		for _, acc := range status.Accounts {
			name := firstNonEmptyString(acc.AccountName, acc.Username)
			if !acc.PasswordSet {
				sb.WriteString(fmt.Sprintf("• %s：未填密码\n", name))
				continue
			}
			line := fmt.Sprintf("• %s：%s", name, firstNonEmptyString(acc.LastStatus, "未执行"))
			if acc.LastItemName != "" {
				line += " · " + truncateTelegramText(acc.LastItemName, 24)
			}
			if acc.LastBytes > 0 {
				line += "（" + formatTelegramBytes(acc.LastBytes) + "）"
			}
			sb.WriteString(line + "\n")
		}
	}

	toggleText := "🟢 开启固定保活"
	if status.Enabled {
		toggleText = "⏸ 关闭固定保活"
	}
	modeToggleText := "⚡ 切换轻量登录"
	if status.Mode == keepAliveModeLogin {
		modeToggleText = "🎬 切换真实拉流"
	}
	runBtn := telegramButtonFor("▶️ 立即保活", fmt.Sprintf("ka:run:%d", siteID))
	if status.Running {
		runBtn = telegramButtonFor("⏹ 停止保活", fmt.Sprintf("ka:stop:%d", siteID))
	}

	keys := telegramKeyboard{
		{telegramButtonFor(toggleText, fmt.Sprintf("ka:tog:%d", siteID)), runBtn},
		{telegramButtonFor(modeToggleText, fmt.Sprintf("ka:mode:%d", siteID))},
		{
			telegramButtonFor("⏱ 5分钟", fmt.Sprintf("ka:min:%d:5", siteID)),
			telegramButtonFor("⏱ 10分钟", fmt.Sprintf("ka:min:%d:10", siteID)),
			telegramButtonFor("⏱ 15分钟", fmt.Sprintf("ka:min:%d:15", siteID)),
		},
		{
			telegramButtonFor("📅 每3天", fmt.Sprintf("ka:day:%d:3", siteID)),
			telegramButtonFor("📅 每7天", fmt.Sprintf("ka:day:%d:7", siteID)),
			telegramButtonFor("📅 每14天", fmt.Sprintf("ka:day:%d:14", siteID)),
		},
		{
			telegramButtonFor("🔄 刷新", fmt.Sprintf("ka:site:%d", siteID)),
			telegramButtonFor("⬅️ 保活总览", "ka:p:0"),
		},
		{telegramButtonFor("🌐 站点详情", fmt.Sprintf("site:%d:menu", siteID)), telegramButtonFor("🏠 主菜单", "home")},
	}
	return b.send(ctx, chatID, sb.String(), keys)
}

func (b *telegramBot) handleKeepAliveCallback(ctx context.Context, chatID int64, parts []string) error {
	if len(parts) < 2 {
		return b.keepAliveView(ctx, chatID, 0)
	}
	mgr := b.app.keepAliveManager()
	switch parts[1] {
	case "p":
		page := 0
		if len(parts) >= 3 {
			page, _ = strconv.Atoi(parts[2])
		}
		return b.keepAliveView(ctx, chatID, page)
	case "runall":
		started, skipped := mgr.triggerAllEnabled()
		return b.send(ctx, chatID, fmt.Sprintf("▶️ 已启动 %d 个站点的保活任务（跳过 %d 个）。", started, skipped), telegramKeyboard{
			{telegramButtonFor("💓 查看保活状态", "ka:p:0"), telegramButtonFor("🏠 主菜单", "home")},
		})
	case "site":
		if len(parts) < 3 {
			return b.keepAliveView(ctx, chatID, 0)
		}
		siteID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return fmt.Errorf("站点编号无效")
		}
		return b.keepAliveSiteView(ctx, chatID, siteID)
	case "tog":
		if len(parts) < 3 {
			return fmt.Errorf("站点编号无效")
		}
		siteID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return fmt.Errorf("站点编号无效")
		}
		cur, err := mgr.getSiteStatus(siteID)
		if err != nil {
			return fmt.Errorf("站点不存在")
		}
		next := !cur.Enabled
		if _, err := mgr.saveSiteConfig(siteID, SiteKeepAliveInput{Enabled: &next}); err != nil {
			return err
		}
		return b.keepAliveSiteView(ctx, chatID, siteID)
	case "mode":
		if len(parts) < 3 {
			return fmt.Errorf("站点编号无效")
		}
		siteID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return fmt.Errorf("站点编号无效")
		}
		cur, err := mgr.getSiteStatus(siteID)
		if err != nil {
			return fmt.Errorf("站点不存在")
		}
		nextMode := keepAliveModeLogin
		if cur.Mode == keepAliveModeLogin {
			nextMode = keepAliveModeStream
		}
		if _, err := mgr.saveSiteConfig(siteID, SiteKeepAliveInput{Mode: nextMode}); err != nil {
			return err
		}
		return b.keepAliveSiteView(ctx, chatID, siteID)
	case "min":
		if len(parts) < 4 {
			return fmt.Errorf("参数无效")
		}
		siteID, err1 := strconv.ParseInt(parts[2], 10, 64)
		mins, err2 := strconv.Atoi(parts[3])
		if err1 != nil || err2 != nil {
			return fmt.Errorf("参数无效")
		}
		if _, err := mgr.saveSiteConfig(siteID, SiteKeepAliveInput{Mode: keepAliveModeStream, PlayMinutes: &mins}); err != nil {
			return err
		}
		return b.keepAliveSiteView(ctx, chatID, siteID)
	case "day":
		if len(parts) < 4 {
			return fmt.Errorf("参数无效")
		}
		siteID, err1 := strconv.ParseInt(parts[2], 10, 64)
		days, err2 := strconv.Atoi(parts[3])
		if err1 != nil || err2 != nil {
			return fmt.Errorf("参数无效")
		}
		if _, err := mgr.saveSiteConfig(siteID, SiteKeepAliveInput{IntervalDay: &days}); err != nil {
			return err
		}
		return b.keepAliveSiteView(ctx, chatID, siteID)
	case "run":
		if len(parts) < 3 {
			return fmt.Errorf("站点编号无效")
		}
		siteID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return fmt.Errorf("站点编号无效")
		}
		if err := mgr.triggerSite(siteID, true); err != nil {
			return err
		}
		return b.keepAliveSiteView(ctx, chatID, siteID)
	case "stop":
		if len(parts) < 3 {
			return fmt.Errorf("站点编号无效")
		}
		siteID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return fmt.Errorf("站点编号无效")
		}
		mgr.stopSite(siteID)
		return b.keepAliveSiteView(ctx, chatID, siteID)
	}
	return b.keepAliveView(ctx, chatID, 0)
}
