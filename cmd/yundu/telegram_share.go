package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func telegramShareStatusIcon(status string) string {
	switch status {
	case "active":
		return "🟢"
	case "disabled":
		return "⏸"
	case "expired":
		return "⏰"
	case "quota":
		return "🚫"
	default:
		return "⚪"
	}
}

func (b *telegramBot) shareUsersView(ctx context.Context, chatID int64, page int) error {
	delete(b.sessions, chatID)
	ids, err := b.app.db.listShareUserIDs()
	if err != nil {
		return fmt.Errorf("读取分享账号失败")
	}
	if len(ids) == 0 {
		return b.send(ctx, chatID, "👥 还没有分享账号，点击下方快速创建一个吧。", telegramKeyboard{
			{telegramButtonFor("➕ 新建分享账号", "sh:new")},
			{telegramButtonFor("🏠 主菜单", "home")},
		})
	}

	const pageSize = 7
	totalPages := (len(ids) + pageSize - 1) / pageSize
	page = max(0, min(page, totalPages-1))
	start := page * pageSize
	end := min(start+pageSize, len(ids))

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("👥 分享账号管理 · 共 %d 个（第 %d/%d 页）\n", len(ids), page+1, totalPages))

	keys := telegramKeyboard{}
	for _, uid := range ids[start:end] {
		stored, err := b.app.db.getShareUser(uid)
		if err != nil {
			continue
		}
		view := b.app.shareUserView(stored, false, b.settings.PublicURL)
		icon := telegramShareStatusIcon(view.Status)
		quota := formatTelegramBytes(view.TrafficUsed)
		if view.TrafficQuota > 0 {
			quota += "/" + formatTelegramBytes(view.TrafficQuota)
		}
		exp := "永久"
		if view.ExpiresAt != "" {
			exp = formatSiteAccountExpiryDate(view.ExpiresAt)
		}
		sb.WriteString(fmt.Sprintf("\n%s %s · %d路/%d台 · %s · %s",
			icon, view.Username, view.ActiveStreams, view.SessionCount, quota, exp))
		btnLabel := fmt.Sprintf("%s %s", icon, truncateTelegramText(view.Username, 20))
		if view.ActiveStreams > 0 {
			btnLabel += fmt.Sprintf(" ▶️%d", view.ActiveStreams)
		}
		keys = append(keys, []telegramButton{telegramButtonFor(btnLabel, fmt.Sprintf("sh:v:%d", view.ID))})
	}

	nav := []telegramButton{}
	if page > 0 {
		nav = append(nav, telegramButtonFor("⬅️ 上一页", fmt.Sprintf("sh:%d", page-1)))
	}
	nav = append(nav, telegramButtonFor("➕ 新建账号", "sh:new"))
	if end < len(ids) {
		nav = append(nav, telegramButtonFor("下一页 ➡️", fmt.Sprintf("sh:%d", page+1)))
	}
	keys = append(keys, nav)
	keys = append(keys, []telegramButton{telegramButtonFor("🎬 实时观影", "live:0"), telegramButtonFor("🏠 主菜单", "home")})
	return b.send(ctx, chatID, sb.String(), keys)
}

func (b *telegramBot) shareUserDetailView(ctx context.Context, chatID, userID int64) error {
	delete(b.sessions, chatID)
	stored, err := b.app.db.getShareUser(userID)
	if err != nil {
		return fmt.Errorf("分享账号不存在")
	}
	view := b.app.shareUserView(stored, false, b.settings.PublicURL)
	var sessions []shareStoredSession
	if b.app.pm != nil && b.app.pm.shares != nil {
		sessions, _ = b.app.pm.shares.listSessions(userID)
	}

	exp := "永久有效"
	if view.ExpiresAt != "" {
		exp = formatSiteAccountExpiryDate(view.ExpiresAt)
	}
	quota := "不限"
	if view.TrafficQuota > 0 {
		quota = formatTelegramBytes(view.TrafficQuota)
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("👤 分享账号：%s\n\n", view.Username))
	sb.WriteString(fmt.Sprintf("状态：%s %s\n", telegramShareStatusIcon(view.Status), view.Status))
	sb.WriteString(fmt.Sprintf("到期日：%s\n", exp))
	sb.WriteString(fmt.Sprintf("流量：%s / %s\n", formatTelegramBytes(view.TrafficUsed), quota))
	sb.WriteString(fmt.Sprintf("在线设备：%d 台 · 播放中：%d 路\n", view.SessionCount, view.ActiveStreams))
	if view.RouteURL != "" {
		sb.WriteString("专属入口：" + view.RouteURL + "\n")
	}
	if view.AllSites {
		sb.WriteString("授权站点：全部站点\n")
	} else if len(view.Sites) > 0 {
		names := make([]string, 0, len(view.Sites))
		for _, s := range view.Sites {
			names = append(names, firstNonEmptyString(s.SiteName, fmt.Sprintf("#%d", s.SiteID)))
		}
		sb.WriteString("授权站点：" + truncateTelegramText(strings.Join(names, "、"), 120) + "\n")
	}
	if len(sessions) > 0 {
		sb.WriteString("\n已登录设备：\n")
		limit := min(len(sessions), 5)
		for _, sess := range sessions[:limit] {
			state := "💤"
			if sess.Playing {
				state = "▶️"
			}
			sb.WriteString(fmt.Sprintf("• %s %s（%s）\n", state, firstNonEmptyString(sess.DeviceName, sess.Client, "未知设备"), firstNonEmptyString(sess.SiteName, "—")))
		}
	}

	toggleText := "⏸ 停用"
	if !view.Enabled {
		toggleText = "▶️ 启用"
	}
	keys := telegramKeyboard{
		{
			telegramButtonFor("+7天", fmt.Sprintf("sh:ren:%d:7", userID)),
			telegramButtonFor("+30天", fmt.Sprintf("sh:ren:%d:30", userID)),
			telegramButtonFor("+90天", fmt.Sprintf("sh:ren:%d:90", userID)),
		},
		{
			telegramButtonFor("+50G", fmt.Sprintf("sh:q:%d:50", userID)),
			telegramButtonFor("+100G", fmt.Sprintf("sh:q:%d:100", userID)),
			telegramButtonFor("+500G", fmt.Sprintf("sh:q:%d:500", userID)),
		},
		{
			telegramButtonFor("📋 登录卡片", fmt.Sprintf("sh:card:%d", userID)),
			telegramButtonFor(toggleText, fmt.Sprintf("sh:tog:%d", userID)),
		},
		{
			telegramButtonFor("🔌 踢全部设备", fmt.Sprintf("sh:kick:%d", userID)),
			telegramButtonFor("🔄 清零流量", fmt.Sprintf("sh:rst:%d", userID)),
		},
		{
			telegramButtonFor("⬅️ 分享列表", "sh:0"),
			telegramButtonFor("🏠 主菜单", "home"),
		},
	}
	return b.send(ctx, chatID, sb.String(), keys)
}

func (b *telegramBot) startShareCreate(ctx context.Context, chatID int64) error {
	s := b.newSession(chatID, "share-create", nil)
	return b.prompt(ctx, chatID, s, "share_username", "➕ 新建分享账号\n\n第 1/4 步：发我用户名（不能含空格，1–64 字符）。")
}

func (b *telegramBot) acceptShareCreateInput(ctx context.Context, chatID int64, s *telegramSession, raw string, fromButton bool) error {
	text := strings.TrimSpace(raw)
	switch s.Step {
	case "share_username":
		if !validShareUsername(text) {
			return fmt.Errorf("用户名需要 1–64 个字符，且不能包含空格")
		}
		s.Draft["username"] = text
		return b.prompt(ctx, chatID, s, "share_password",
			"第 2/4 步：发我密码，或者直接点下方自动生成 10 位随机密码。",
			telegramButtonFor("🎲 随机生成密码", "gen_pass"))
	case "share_password":
		pass := raw
		if fromButton && text == "gen_pass" {
			gen, err := generateRandomFromAlphabet(redeemPrefixAlphabet+"ABCDEFGHJKLMNPQRSTUVWXYZ", 10)
			if err != nil {
				return fmt.Errorf("生成随机密码失败")
			}
			pass = gen
		}
		if len([]rune(pass)) < 4 || len(pass) > 72 {
			return fmt.Errorf("密码长度应为 4–72 字节")
		}
		s.Draft["password"] = pass
		return b.prompt(ctx, chatID, s, "share_days",
			"第 3/4 步：选择有效期（或直接回复整数天数，0 表示永久）：",
			telegramButtonFor("30 天", "30"),
			telegramButtonFor("90 天", "90"),
			telegramButtonFor("365 天", "365"),
			telegramButtonFor("永久有效", "0"))
	case "share_days":
		days, err := telegramInteger(text, 0, 3650)
		if err != nil {
			return err
		}
		s.Draft["days"] = int(days)
		return b.prompt(ctx, chatID, s, "share_quota",
			"第 4/4 步：选择流量额度（或直接回复整数 GB，0 表示不限）：",
			telegramButtonFor("100 GB", "100"),
			telegramButtonFor("500 GB", "500"),
			telegramButtonFor("1000 GB", "1000"),
			telegramButtonFor("不限流量", "0"))
	case "share_quota":
		gb, err := telegramInteger(text, 0, 102400)
		if err != nil {
			return err
		}
		s.Draft["quota_gb"] = gb
		username, _ := s.Draft["username"].(string)
		days, _ := s.Draft["days"].(int)
		expLabel := "永久有效"
		if days > 0 {
			expLabel = fmt.Sprintf("%d 天", days)
		}
		quotaLabel := "不限流量"
		if gb > 0 {
			quotaLabel = fmt.Sprintf("%d GB", gb)
		}
		return b.confirm(ctx, chatID, s, fmt.Sprintf("👥 确认新建分享账号\n\n用户名：%s\n有效期：%s\n流量额度：%s\n站点权限：自动授权全部站点",
			username, expLabel, quotaLabel))
	}
	return fmt.Errorf("请点击按钮或按提示输入")
}

func (b *telegramBot) handleShareCallback(ctx context.Context, chatID int64, parts []string) error {
	if len(parts) < 2 {
		return b.shareUsersView(ctx, chatID, 0)
	}
	if parts[1] == "new" {
		return b.startShareCreate(ctx, chatID)
	}
	if page, err := strconv.Atoi(parts[1]); err == nil && len(parts) == 2 {
		return b.shareUsersView(ctx, chatID, page)
	}
	if len(parts) < 3 {
		return b.shareUsersView(ctx, chatID, 0)
	}
	userID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || userID <= 0 {
		return fmt.Errorf("无效的分享账号编号")
	}
	switch parts[1] {
	case "v":
		return b.shareUserDetailView(ctx, chatID, userID)
	case "ren":
		if len(parts) < 4 {
			return fmt.Errorf("续期参数无效")
		}
		days, err := strconv.Atoi(parts[3])
		if err != nil || days < 1 || days > 3650 {
			return fmt.Errorf("续期天数无效")
		}
		item, err := b.app.db.getShareUser(userID)
		if err != nil {
			return fmt.Errorf("分享账号不存在")
		}
		settings := b.app.db.currentSystemSettings()
		loc := timezoneLocationByName(settings.ScheduleTimezoneName, settings.ScheduleTimezone)
		base := time.Now().In(loc)
		if item.ExpiresAt != "" {
			if cur := b.app.db.shareExpiryTime(item.ExpiresAt); cur.After(base) {
				base = cur.Add(-time.Second).In(loc)
			}
		}
		next := base.AddDate(0, 0, days).Format("2006-01-02")
		if _, err := b.app.db.db.Exec(`UPDATE share_users SET expires_at=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, next, userID); err != nil {
			return fmt.Errorf("续期失败")
		}
		b.app.reloadShareUsers()
		return b.send(ctx, chatID, fmt.Sprintf("✅ 已为 %s 续期 %d 天，新到期日：%s。", item.Username, days, next), telegramKeyboard{
			{telegramButtonFor("👤 返回账号详情", fmt.Sprintf("sh:v:%d", userID)), telegramButtonFor("👥 分享列表", "sh:0")},
		})
	case "q":
		if len(parts) < 4 {
			return fmt.Errorf("额度参数无效")
		}
		addGB, err := strconv.ParseInt(parts[3], 10, 64)
		if err != nil || addGB <= 0 || addGB > 102400 {
			return fmt.Errorf("增加额度无效")
		}
		item, err := b.app.db.getShareUser(userID)
		if err != nil {
			return fmt.Errorf("分享账号不存在")
		}
		newQuota := item.TrafficQuota + addGB*1073741824
		if _, err := b.app.db.db.Exec(`UPDATE share_users SET traffic_quota=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, newQuota, userID); err != nil {
			return fmt.Errorf("调整流量额度失败")
		}
		b.app.reloadShareUsers()
		return b.send(ctx, chatID, fmt.Sprintf("✅ 已为 %s 增加 %d GB 额度，当前总额度：%s。", item.Username, addGB, formatTelegramBytes(newQuota)), telegramKeyboard{
			{telegramButtonFor("👤 返回账号详情", fmt.Sprintf("sh:v:%d", userID)), telegramButtonFor("👥 分享列表", "sh:0")},
		})
	case "card":
		item, err := b.app.db.getShareUser(userID)
		if err != nil {
			return fmt.Errorf("分享账号不存在")
		}
		card, err := b.app.shareUserText(item, b.settings.PublicURL)
		if err != nil {
			return fmt.Errorf("生成登录卡片失败")
		}
		return b.send(ctx, chatID, "📋 可直接转发给用户的登录卡片：\n\n"+card, telegramKeyboard{
			{telegramButtonFor("👤 返回账号详情", fmt.Sprintf("sh:v:%d", userID)), telegramButtonFor("🏠 主菜单", "home")},
		})
	case "tog":
		item, err := b.app.db.getShareUser(userID)
		if err != nil {
			return fmt.Errorf("分享账号不存在")
		}
		s := b.newSession(chatID, "share-toggle", nil)
		s.Draft["user_id"] = userID
		s.Draft["username"] = item.Username
		s.Draft["next_enabled"] = !item.Enabled
		verb := "启用"
		if item.Enabled {
			verb = "停用"
		}
		return b.confirm(ctx, chatID, s, fmt.Sprintf("👤 准备%s分享账号：%s", verb, item.Username))
	case "kick":
		item, err := b.app.db.getShareUser(userID)
		if err != nil {
			return fmt.Errorf("分享账号不存在")
		}
		s := b.newSession(chatID, "share-kick", nil)
		s.Draft["user_id"] = userID
		s.Draft["username"] = item.Username
		return b.confirm(ctx, chatID, s, fmt.Sprintf("🔌 准备踢出 %s 的全部在线设备。", item.Username))
	case "rst":
		item, err := b.app.db.getShareUser(userID)
		if err != nil {
			return fmt.Errorf("分享账号不存在")
		}
		s := b.newSession(chatID, "share-reset-traffic", nil)
		s.Draft["user_id"] = userID
		s.Draft["username"] = item.Username
		return b.confirm(ctx, chatID, s, fmt.Sprintf("🔄 准备清零 %s 的已用流量计数。", item.Username))
	}
	return b.shareUsersView(ctx, chatID, 0)
}

func (b *telegramBot) applyShareSession(ctx context.Context, chatID int64, s *telegramSession) error {
	switch s.Action {
	case "share-create":
		username, _ := s.Draft["username"].(string)
		password, _ := s.Draft["password"].(string)
		days, _ := s.Draft["days"].(int)
		quotaGB, _ := s.Draft["quota_gb"].(int64)
		expiresAt := ""
		if days > 0 {
			settings := b.app.db.currentSystemSettings()
			loc := timezoneLocationByName(settings.ScheduleTimezoneName, settings.ScheduleTimezone)
			expiresAt = time.Now().In(loc).AddDate(0, 0, days).Format("2006-01-02")
		}
		allSites := true
		enabled := true
		input, err := b.app.normalizeShareUserInput(ShareUserInput{
			Username:     username,
			Password:     password,
			Enabled:      &enabled,
			AllSites:     &allSites,
			ExpiresAt:    expiresAt,
			TrafficQuota: quotaGB * 1073741824,
		}, 0, true)
		if err != nil {
			return err
		}
		newID, err := b.app.saveShareUser(0, input)
		if err != nil {
			return err
		}
		b.app.reloadShareUsers()
		item, _ := b.app.db.getShareUser(newID)
		card := ""
		if item != nil {
			card, _ = b.app.shareUserText(item, b.settings.PublicURL)
		}
		msg := fmt.Sprintf("✅ 分享账号 %s 已创建！", username)
		if card != "" {
			msg += "\n\n" + card
		}
		return b.send(ctx, chatID, msg, telegramKeyboard{
			{telegramButtonFor("👤 查看账号", fmt.Sprintf("sh:v:%d", newID)), telegramButtonFor("👥 分享列表", "sh:0")},
		})
	case "share-toggle":
		userID, _ := s.Draft["user_id"].(int64)
		username, _ := s.Draft["username"].(string)
		nextEnabled, _ := s.Draft["next_enabled"].(bool)
		if _, err := b.app.db.db.Exec(`UPDATE share_users SET enabled=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, sqliteBool(nextEnabled), userID); err != nil {
			return fmt.Errorf("更新分享账号状态失败")
		}
		if !nextEnabled && b.app.pm != nil && b.app.pm.shares != nil {
			_, _ = b.app.pm.shares.revokeSessions(userID, 0, nil)
		}
		b.app.reloadShareUsers()
		verb := "已停用"
		if nextEnabled {
			verb = "已启用"
		}
		return b.send(ctx, chatID, fmt.Sprintf("✅ 分享账号 %s %s。", username, verb), telegramKeyboard{
			{telegramButtonFor("👤 返回账号详情", fmt.Sprintf("sh:v:%d", userID)), telegramButtonFor("👥 分享列表", "sh:0")},
		})
	case "share-kick":
		userID, _ := s.Draft["user_id"].(int64)
		username, _ := s.Draft["username"].(string)
		count := 0
		if b.app.pm != nil && b.app.pm.shares != nil {
			var err error
			count, err = b.app.pm.shares.revokeSessions(userID, 0, nil)
			if err != nil {
				return fmt.Errorf("踢下线失败")
			}
		}
		return b.send(ctx, chatID, fmt.Sprintf("✅ 已踢出 %s 的 %d 台设备。", username, count), telegramKeyboard{
			{telegramButtonFor("👤 返回账号详情", fmt.Sprintf("sh:v:%d", userID)), telegramButtonFor("👥 分享列表", "sh:0")},
		})
	case "share-reset-traffic":
		userID, _ := s.Draft["user_id"].(int64)
		username, _ := s.Draft["username"].(string)
		if b.app.pm != nil && b.app.pm.shares != nil {
			if err := b.app.pm.shares.resetTraffic(userID); err != nil {
				return fmt.Errorf("清零流量失败")
			}
		} else if _, err := b.app.db.db.Exec(`UPDATE share_users SET traffic_used=0 WHERE id=?`, userID); err != nil {
			return fmt.Errorf("清零流量失败")
		}
		return b.send(ctx, chatID, fmt.Sprintf("✅ 已清零 %s 的已用流量。", username), telegramKeyboard{
			{telegramButtonFor("👤 返回账号详情", fmt.Sprintf("sh:v:%d", userID)), telegramButtonFor("👥 分享列表", "sh:0")},
		})
	}
	return fmt.Errorf("不支持的分享账号操作")
}
