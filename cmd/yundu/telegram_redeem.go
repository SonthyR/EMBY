package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

func (b *telegramBot) redeemView(ctx context.Context, chatID int64, page int) error {
	delete(b.sessions, chatID)
	codes, err := b.app.db.listRedeemCodes()
	if err != nil {
		return fmt.Errorf("读取兑换码失败")
	}

	var unused []ShareRedeemCode
	usedCount, revokedCount := 0, 0
	for _, c := range codes {
		switch c.Status {
		case redeemCodeStatusUnused:
			unused = append(unused, c)
		case redeemCodeStatusUsed:
			usedCount++
		default:
			revokedCount++
		}
	}

	var sb strings.Builder
	sb.WriteString("🎟 兑换码中心\n\n")
	sb.WriteString(fmt.Sprintf("可用：%d 个 · 已用：%d 个 · 失效/作废：%d 个\n", len(unused), usedCount, revokedCount))

	keys := telegramKeyboard{
		{
			telegramButtonFor("⚡ 续期 30天/100G", "rd:mk:renew:30:100"),
			telegramButtonFor("⚡ 续期 90天/500G", "rd:mk:renew:90:500"),
		},
		{
			telegramButtonFor("🆕 开号 30天/100G", "rd:mk:register:30:100"),
			telegramButtonFor("🆕 开号 永久/不限", "rd:mk:register:0:0"),
		},
	}

	const pageSize = 5
	if len(unused) > 0 {
		totalPages := (len(unused) + pageSize - 1) / pageSize
		page = max(0, min(page, totalPages-1))
		start := page * pageSize
		end := min(start+pageSize, len(unused))
		sb.WriteString(fmt.Sprintf("\n当前可用卡密（第 %d/%d 页）：\n", page+1, totalPages))
		for _, c := range unused[start:end] {
			kindLabel := "续期"
			if c.Kind == redeemCodeKindRegister {
				kindLabel = "开号"
			}
			daysLabel := "永久"
			if c.Days > 0 {
				daysLabel = fmt.Sprintf("%d天", c.Days)
			}
			quotaLabel := "不限"
			if c.TrafficQuota > 0 {
				quotaLabel = formatTelegramBytes(c.TrafficQuota)
			}
			sb.WriteString(fmt.Sprintf("• %s（%s · %s · %s）\n", c.Code, kindLabel, daysLabel, quotaLabel))
			keys = append(keys, []telegramButton{
				telegramButtonFor(fmt.Sprintf("🚫 作废 %s", c.Code), fmt.Sprintf("rd:rev:%d", c.ID)),
			})
		}
		nav := []telegramButton{}
		if page > 0 {
			nav = append(nav, telegramButtonFor("⬅️ 上一页", fmt.Sprintf("rd:p:%d", page-1)))
		}
		if end < len(unused) {
			nav = append(nav, telegramButtonFor("下一页 ➡️", fmt.Sprintf("rd:p:%d", page+1)))
		}
		if len(nav) > 0 {
			keys = append(keys, nav)
		}
	} else {
		sb.WriteString("\n当前没有未使用的兑换码，点上方按钮即可秒生成。")
	}

	keys = append(keys, []telegramButton{telegramButtonFor("🔄 刷新", "rd:p:0"), telegramButtonFor("🏠 主菜单", "home")})
	return b.send(ctx, chatID, sb.String(), keys)
}

func (b *telegramBot) createQuickRedeemCode(ctx context.Context, chatID int64, kind string, days int, quotaGB int64) error {
	if kind != redeemCodeKindRenew && kind != redeemCodeKindRegister {
		return fmt.Errorf("兑换码类型无效")
	}
	var siteIDs []int64
	if kind == redeemCodeKindRegister {
		sites, err := b.app.db.ListSites()
		if err != nil {
			return fmt.Errorf("读取站点列表失败")
		}
		for _, s := range sites {
			if s.Enabled {
				siteIDs = append(siteIDs, s.ID)
			}
		}
		if len(siteIDs) == 0 {
			for _, s := range sites {
				siteIDs = append(siteIDs, s.ID)
			}
		}
		if len(siteIDs) == 0 {
			return fmt.Errorf("请先至少添加一个站点后再生成开号兑换码")
		}
	}
	sitesJSON, _ := json.Marshal(siteIDs)
	quotaBytes := quotaGB * 1073741824

	code, err := generateRedeemCode()
	if err != nil {
		return fmt.Errorf("生成卡密失败")
	}
	res, err := b.app.db.db.Exec(
		`INSERT INTO share_redeem_codes(code, kind, days, traffic_quota, traffic_reset_day, max_devices, speed_limit, sites_json, expires_at, note, status)
		 VALUES(?,?,?,?,0,0,0,?,'','Telegram 快捷生成',?)`,
		code, kind, days, quotaBytes, string(sitesJSON), redeemCodeStatusUnused,
	)
	if err != nil {
		return fmt.Errorf("保存兑换码失败")
	}
	codeID, _ := res.LastInsertId()

	kindLabel := "续期码"
	if kind == redeemCodeKindRegister {
		kindLabel = "开号兑换码"
	}
	daysLabel := "永久有效"
	if days > 0 {
		daysLabel = fmt.Sprintf("%d 天", days)
	}
	quotaLabel := "不限流量"
	if quotaGB > 0 {
		quotaLabel = fmt.Sprintf("%d GB", quotaGB)
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("🎟 已生成云渡%s（可直接转发）\n\n", kindLabel))
	sb.WriteString("卡密：" + code + "\n")
	sb.WriteString(fmt.Sprintf("权益：%s · %s\n", daysLabel, quotaLabel))
	if b.settings.PublicURL != "" {
		if kind == redeemCodeKindRegister {
			sb.WriteString("注册入口：" + strings.TrimRight(b.settings.PublicURL, "/") + "/#/register\n")
		} else {
			sb.WriteString("兑换入口：" + strings.TrimRight(b.settings.PublicURL, "/") + "/#/me\n")
		}
	}
	return b.send(ctx, chatID, sb.String(), telegramKeyboard{
		{telegramButtonFor("🚫 作废此码", fmt.Sprintf("rd:rev:%d", codeID)), telegramButtonFor("🎟 返回兑换码", "rd:p:0")},
		{telegramButtonFor("🏠 主菜单", "home")},
	})
}

func (b *telegramBot) handleRedeemCallback(ctx context.Context, chatID int64, parts []string) error {
	if len(parts) < 2 {
		return b.redeemView(ctx, chatID, 0)
	}
	switch parts[1] {
	case "p":
		page := 0
		if len(parts) >= 3 {
			page, _ = strconv.Atoi(parts[2])
		}
		return b.redeemView(ctx, chatID, page)
	case "mk":
		if len(parts) < 5 {
			return fmt.Errorf("快捷生成参数无效")
		}
		days, err1 := strconv.Atoi(parts[3])
		gb, err2 := strconv.ParseInt(parts[4], 10, 64)
		if err1 != nil || err2 != nil || days < 0 || days > 3650 || gb < 0 || gb > 102400 {
			return fmt.Errorf("快捷生成参数无效")
		}
		return b.createQuickRedeemCode(ctx, chatID, parts[2], days, gb)
	case "rev":
		if len(parts) < 3 {
			return fmt.Errorf("兑换码编号无效")
		}
		codeID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || codeID <= 0 {
			return fmt.Errorf("兑换码编号无效")
		}
		var codeText string
		if err := b.app.db.db.QueryRow(`SELECT code FROM share_redeem_codes WHERE id=?`, codeID).Scan(&codeText); err != nil {
			return fmt.Errorf("兑换码不存在")
		}
		s := b.newSession(chatID, "redeem-revoke", nil)
		s.Draft["code_id"] = codeID
		s.Draft["code"] = codeText
		return b.confirm(ctx, chatID, s, fmt.Sprintf("🚫 准备作废兑换码：%s\n作废后无法再兑换。", codeText))
	}
	return b.redeemView(ctx, chatID, 0)
}

func (b *telegramBot) applyRedeemSession(ctx context.Context, chatID int64, s *telegramSession) error {
	codeID, _ := s.Draft["code_id"].(int64)
	codeText, _ := s.Draft["code"].(string)
	res, err := b.app.db.db.Exec(`UPDATE share_redeem_codes SET status=? WHERE id=? AND status=?`, redeemCodeStatusRevoked, codeID, redeemCodeStatusUnused)
	if err != nil {
		return fmt.Errorf("作废兑换码失败")
	}
	n, _ := res.RowsAffected()
	msg := fmt.Sprintf("✅ 兑换码 %s 已作废。", codeText)
	if n == 0 {
		msg = fmt.Sprintf("ℹ️ 兑换码 %s 已使用或已作废。", codeText)
	}
	return b.send(ctx, chatID, msg, telegramKeyboard{
		{telegramButtonFor("🎟 返回兑换码", "rd:p:0"), telegramButtonFor("🏠 主菜单", "home")},
	})
}
