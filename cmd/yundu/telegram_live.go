package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

func formatTelegramRate(bytesPerSec int64) string {
	if bytesPerSec <= 0 {
		return ""
	}
	mbps := float64(bytesPerSec) / (1024 * 1024)
	if mbps >= 0.1 {
		return fmt.Sprintf("%.1f MB/s", mbps)
	}
	kbps := float64(bytesPerSec) / 1024
	if kbps >= 1 {
		return fmt.Sprintf("%.0f KB/s", kbps)
	}
	return fmt.Sprintf("%d B/s", bytesPerSec)
}

func formatTelegramDurationClock(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

func formatTelegramPlaybackProgress(pos *int64, dur int64, paused *bool) string {
	var parts []string
	if pos != nil && *pos >= 0 {
		if dur > 0 {
			parts = append(parts, formatTelegramDurationClock(*pos)+"/"+formatTelegramDurationClock(dur))
		} else {
			parts = append(parts, formatTelegramDurationClock(*pos))
		}
	}
	if paused != nil && *paused {
		parts = append(parts, "已暂停")
	}
	return strings.Join(parts, " · ")
}

func (b *telegramBot) liveView(ctx context.Context, chatID int64, page int) error {
	delete(b.sessions, chatID)
	var sessions []liveShareSessionView
	if b.app.pm != nil && b.app.pm.shares != nil {
		var err error
		sessions, err = b.app.pm.shares.listAllLiveSessions()
		if err != nil {
			return fmt.Errorf("获取实时会话失败")
		}
	}

	var playingCount int
	var totalBps int64
	for _, s := range sessions {
		if s.Playing {
			playingCount++
			totalBps += s.CurrentBytesPerSec
		}
	}

	var sb strings.Builder
	sb.WriteString("🎬 实时观影监控\n\n")
	if len(sessions) == 0 {
		sb.WriteString("当前暂无在线分享会话。")
		keys := telegramKeyboard{
			{telegramButtonFor("🔄 刷新", "live:0"), telegramButtonFor("🏠 主菜单", "home")},
		}
		return b.send(ctx, chatID, sb.String(), keys)
	}

	rateSummary := ""
	if totalBps > 0 {
		rateSummary = " · 总速率 " + formatTelegramRate(totalBps)
	}
	sb.WriteString(fmt.Sprintf("正在播放：%d 路%s · 在线设备：%d 台\n", playingCount, rateSummary, len(sessions)))

	const pageSize = 6
	totalPages := (len(sessions) + pageSize - 1) / pageSize
	page = max(0, min(page, totalPages-1))
	start := page * pageSize
	end := min(start+pageSize, len(sessions))

	keys := telegramKeyboard{}
	for idx, s := range sessions[start:end] {
		icon := "💤"
		if s.Playing {
			icon = "▶️"
			if s.NowPlayingPaused != nil && *s.NowPlayingPaused {
				icon = "⏸"
			}
		}
		device := firstNonEmptyString(s.DeviceName, s.Client, "未知设备")
		sb.WriteString(fmt.Sprintf("\n%d. %s %s · %s", start+idx+1, icon, s.Username, truncateTelegramText(device, 24)))
		var meta []string
		if s.SiteName != "" {
			meta = append(meta, s.SiteName)
		}
		if s.NodeName != "" {
			meta = append(meta, s.NodeName)
		}
		if rate := formatTelegramRate(s.CurrentBytesPerSec); rate != "" {
			meta = append(meta, rate)
		}
		if s.ClientRegion != "" {
			meta = append(meta, s.ClientRegion)
		}
		if len(meta) > 0 {
			sb.WriteString("\n   " + strings.Join(meta, " · "))
		}
		if s.Playing && (s.NowPlayingTitle != "" || s.NowPlayingPositionSeconds != nil) {
			title := firstNonEmptyString(s.NowPlayingTitle, "播放中")
			prog := formatTelegramPlaybackProgress(s.NowPlayingPositionSeconds, s.NowPlayingDurationSeconds, s.NowPlayingPaused)
			if prog != "" {
				sb.WriteString(fmt.Sprintf("\n   🎞 %s（%s）", truncateTelegramText(title, 36), prog))
			} else {
				sb.WriteString("\n   🎞 " + truncateTelegramText(title, 40))
			}
		}

		prefix := s.SessionID
		if len(prefix) > 16 {
			prefix = prefix[:16]
		}
		label := fmt.Sprintf("🔌 踢出 #%d %s", start+idx+1, truncateTelegramText(s.Username, 14))
		keys = append(keys, []telegramButton{
			telegramButtonFor(label, fmt.Sprintf("lv:k:%d:%s", s.ShareUserID, prefix)),
		})
	}

	nav := []telegramButton{}
	if page > 0 {
		nav = append(nav, telegramButtonFor("⬅️ 上一页", fmt.Sprintf("live:%d", page-1)))
	}
	nav = append(nav, telegramButtonFor("🔄 刷新", fmt.Sprintf("live:%d", page)))
	if end < len(sessions) {
		nav = append(nav, telegramButtonFor("下一页 ➡️", fmt.Sprintf("live:%d", page+1)))
	}
	keys = append(keys, nav)
	keys = append(keys, []telegramButton{telegramButtonFor("👥 分享账号", "sh:0"), telegramButtonFor("🏠 主菜单", "home")})
	return b.send(ctx, chatID, sb.String(), keys)
}

func (b *telegramBot) handleLiveCallback(ctx context.Context, chatID int64, parts []string) error {
	if len(parts) == 4 && parts[1] == "k" {
		userID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || userID <= 0 {
			return fmt.Errorf("无效的用户编号")
		}
		prefix := parts[3]
		if b.app.pm == nil || b.app.pm.shares == nil {
			return fmt.Errorf("分享模块未初始化")
		}
		sessions, err := b.app.pm.shares.listAllLiveSessions()
		if err != nil {
			return fmt.Errorf("获取在线会话失败")
		}
		var target *liveShareSessionView
		for i := range sessions {
			if sessions[i].ShareUserID == userID && strings.HasPrefix(sessions[i].SessionID, prefix) {
				target = &sessions[i]
				break
			}
		}
		if target == nil {
			return b.send(ctx, chatID, "ℹ️ 该设备会话已离线。", telegramKeyboard{
				{telegramButtonFor("⬅️ 返回实时观影", "live:0"), telegramButtonFor("🏠 主菜单", "home")},
			})
		}
		s := b.newSession(chatID, "live-kick", nil)
		s.Draft["user_id"] = target.ShareUserID
		s.Draft["session_id"] = target.SessionID
		s.Draft["username"] = target.Username
		s.Draft["device"] = firstNonEmptyString(target.DeviceName, target.Client, "未知设备")
		return b.confirm(ctx, chatID, s, fmt.Sprintf("🔌 准备强制断开设备\n\n用户：%s\n设备：%s\n站点：%s\n节点：%s",
			target.Username, s.Draft["device"], firstNonEmptyString(target.SiteName, "—"), firstNonEmptyString(target.NodeName, "—")))
	}
	return b.liveView(ctx, chatID, 0)
}

func (b *telegramBot) applyLiveKickSession(ctx context.Context, chatID int64, s *telegramSession) error {
	userID, _ := s.Draft["user_id"].(int64)
	sessionID, _ := s.Draft["session_id"].(string)
	username, _ := s.Draft["username"].(string)
	device, _ := s.Draft["device"].(string)
	if b.app.pm == nil || b.app.pm.shares == nil {
		return fmt.Errorf("分享模块未初始化")
	}
	revoked, err := b.app.pm.shares.revokeUserSession(userID, sessionID)
	if err != nil {
		return fmt.Errorf("断开设备失败")
	}
	msg := fmt.Sprintf("✅ 已强制断开 %s 的设备（%s）。", username, device)
	if !revoked {
		msg = fmt.Sprintf("ℹ️ %s 的设备（%s）已离线。", username, device)
	}
	return b.send(ctx, chatID, msg, telegramKeyboard{
		{telegramButtonFor("🎬 返回实时观影", "live:0"), telegramButtonFor("🏠 主菜单", "home")},
	})
}
