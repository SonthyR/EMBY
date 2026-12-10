package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func (b *telegramBot) checkSystemUpdateInfo(ctx context.Context) (updateRelease, error) {
	if b.updateChecker != nil {
		return b.updateChecker(ctx)
	}
	if releaseRepo == "" {
		return updateRelease{Current: appVersion}, fmt.Errorf("尚未配置更新源")
	}
	checkCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	release, err := fetchUpdateRelease(checkCtx, &http.Client{Timeout: 10 * time.Second}, "https://api.github.com/repos/"+releaseRepo+"/releases/latest", appVersion)
	if err != nil {
		return updateRelease{Current: appVersion}, err
	}
	if updaterSocketPath() == "" && b.app.dockerUpdater != nil {
		checkErr := b.app.dockerUpdater.checkSupported()
		release.Supported = checkErr == nil
		if checkErr != nil {
			release.Reason = checkErr.Error()
		}
		return release, nil
	}
	_, agentErr := callUpdateAgent(checkCtx, http.MethodGet, nil)
	release.Supported = agentErr == nil
	if agentErr != nil {
		release.Reason = agentErr.Error()
	}
	return release, nil
}

func (b *telegramBot) updateView(ctx context.Context, chatID int64) error {
	delete(b.sessions, chatID)
	release, err := b.checkSystemUpdateInfo(ctx)
	if err != nil {
		return b.send(ctx, chatID, fmt.Sprintf("🔄 系统更新检查\n\n当前版本：%s\n检查失败：%s", appVersion, err.Error()), telegramKeyboard{
			{telegramButtonFor("🔄 重新检查", "sys:check"), telegramButtonFor("🏠 主菜单", "home")},
		})
	}

	var sb strings.Builder
	sb.WriteString("🔄 云渡系统更新\n\n")
	sb.WriteString("当前版本：" + release.Current + "\n")
	sb.WriteString("最新版本：" + firstNonEmptyString(release.Latest, "未知") + "\n")
	if release.Available {
		sb.WriteString("状态：🆕 发现新版本可更新\n")
	} else {
		sb.WriteString("状态：✅ 当前已是最新版本\n")
	}
	if !release.Supported && release.Reason != "" {
		sb.WriteString("\n⚠️ 在线更新提示：" + release.Reason + "\n")
	}
	if notes := strings.TrimSpace(release.Notes); notes != "" {
		sb.WriteString("\n更新说明：\n" + truncateTelegramText(notes, 450))
	}

	keys := telegramKeyboard{}
	if release.Available && release.Supported && stableVersionPattern.MatchString(release.Latest) {
		keys = append(keys, []telegramButton{
			telegramButtonFor("⬆️ 立即更新到 "+release.Latest, "sys:up:"+release.Latest),
		})
	}
	keys = append(keys, []telegramButton{
		telegramButtonFor("🔄 重新检查", "sys:check"),
		telegramButtonFor("🏠 主菜单", "home"),
	})
	return b.send(ctx, chatID, sb.String(), keys)
}

func (b *telegramBot) handleSystemCallback(ctx context.Context, chatID int64, parts []string) error {
	if len(parts) < 2 || parts[1] == "check" {
		return b.updateView(ctx, chatID)
	}
	if parts[1] == "up" && len(parts) >= 3 {
		ver := strings.TrimSpace(parts[2])
		if !stableVersionPattern.MatchString(ver) || !versionNewer(ver, appVersion) {
			return fmt.Errorf("仅允许更新到更高的正式版本")
		}
		s := b.newSession(chatID, "system-update", nil)
		s.Draft["version"] = ver
		return b.confirm(ctx, chatID, s, fmt.Sprintf("⬆️ 准备更新云渡面板\n\n当前版本：%s\n目标版本：%s\n\n更新过程中主控会自动下载校验并短暂重启。", appVersion, ver))
	}
	return b.updateView(ctx, chatID)
}

func (b *telegramBot) applySystemUpdateSession(ctx context.Context, chatID int64, s *telegramSession) error {
	ver, _ := s.Draft["version"].(string)
	if !stableVersionPattern.MatchString(ver) || !versionNewer(ver, appVersion) {
		return fmt.Errorf("仅允许更新到更高的正式版本")
	}
	var job updateJob
	var err error
	if b.updateStarter != nil {
		job, err = b.updateStarter(ctx, ver)
	} else if updaterSocketPath() == "" && b.app.dockerUpdater != nil {
		job, err = b.app.dockerUpdater.startUpdate(ver)
	} else {
		body, _ := json.Marshal(map[string]string{"version": ver})
		job, err = callUpdateAgent(ctx, http.MethodPost, strings.NewReader(string(body)))
	}
	if err != nil {
		return fmt.Errorf("启动更新失败：%s", err.Error())
	}
	return b.send(ctx, chatID, fmt.Sprintf("🚀 已启动更新到 %s！\n\n状态：%s\n%s\n\n完成后主控将自动重启并恢复连接。",
		ver, firstNonEmptyString(job.State, "running"), firstNonEmptyString(job.Message, "正在下载并校验更新包...")), telegramBackKeyboard())
}
