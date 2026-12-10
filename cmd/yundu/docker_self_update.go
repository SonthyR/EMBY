package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	dockerSelfUpdateEnvFlag        = "MERIDIAN_DOCKER_SELF_UPDATE"
	dockerSelfUpdateDataDirEnv     = "MERIDIAN_DOCKER_DATA_DIR"
	dockerSelfUpdateImageVerEnv    = "MERIDIAN_DOCKER_IMAGE_VERSION"
	dockerSelfUpdateDirName        = ".updater"
	dockerSelfUpdateChecksumsLimit = 1 << 20   // 1 MiB
	dockerSelfUpdateBinaryLimit    = 128 << 20 // 128 MiB
)

type dockerSelfUpdater struct {
	mu             sync.Mutex
	job            updateJob
	dataDir        string
	imageVersion   string
	goos           string
	goarch         string
	releaseBaseURL string
	httpClient     *http.Client
	currentVersion func() string
	requestRestart func()
	verifyBinary   func(ctx context.Context, path, expectedVersion string) error
}

func newDockerSelfUpdaterFromEnv(requestRestart func()) *dockerSelfUpdater {
	if strings.TrimSpace(os.Getenv(dockerSelfUpdateEnvFlag)) != "1" {
		return nil
	}
	dataDir := strings.TrimSpace(os.Getenv(dockerSelfUpdateDataDirEnv))
	if !filepath.IsAbs(dataDir) {
		return nil
	}
	u := &dockerSelfUpdater{
		dataDir:        filepath.Clean(dataDir),
		imageVersion:   strings.TrimSpace(os.Getenv(dockerSelfUpdateImageVerEnv)),
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		releaseBaseURL: "https://github.com/" + releaseRepo + "/releases/download",
		httpClient: &http.Client{
			Timeout: 10 * time.Minute,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("下载重定向次数过多")
				}
				if !strings.EqualFold(req.URL.Scheme, "https") {
					return errors.New("拒绝非 HTTPS 下载重定向")
				}
				return nil
			},
		},
		currentVersion: func() string { return appVersion },
		requestRestart: requestRestart,
		verifyBinary:   verifyDownloadedMeridianBinary,
		job:            updateJob{State: "idle", Message: "Docker 面板热更新已就绪"},
	}
	u.loadStateFromDisk()
	return u
}

func (u *dockerSelfUpdater) updaterDir() string {
	return filepath.Join(u.dataDir, dockerSelfUpdateDirName)
}

func (u *dockerSelfUpdater) statePath() string {
	return filepath.Join(u.updaterDir(), "state.json")
}

func (u *dockerSelfUpdater) assetName() (string, error) {
	if u.goos != "linux" {
		return "", fmt.Errorf("Docker 面板热更新仅支持 Linux 容器（当前 %s/%s）", u.goos, u.goarch)
	}
	switch u.goarch {
	case "amd64":
		return "meridian-linux-amd64", nil
	case "arm64":
		return "meridian-linux-arm64", nil
	default:
		return "", fmt.Errorf("Docker 面板热更新暂不支持架构 %s", u.goarch)
	}
}

func (u *dockerSelfUpdater) checkSupported() error {
	if u == nil {
		return errors.New("当前安装未启用面板更新")
	}
	if releaseRepo == "" {
		return errors.New("尚未配置更新源，请手动替换新版本程序")
	}
	if _, err := u.assetName(); err != nil {
		return err
	}
	if !filepath.IsAbs(u.dataDir) {
		return errors.New("数据目录无效，无法启用 Docker 热更新")
	}
	if info, err := os.Stat(u.dataDir); err != nil || !info.IsDir() {
		return errors.New("数据目录不可访问，无法启用 Docker 热更新")
	}
	if dataDirMountedNoExec(u.dataDir) {
		return errors.New("数据卷挂载启用了 noexec，无法执行热更新程序；请去掉 noexec 或改用拉取新镜像更新")
	}
	if err := os.MkdirAll(u.updaterDir(), 0700); err != nil {
		return fmt.Errorf("数据目录不可写：%v", err)
	}
	return nil
}

func dataDirMountedNoExec(dir string) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	cleanDir := filepath.Clean(dir)
	bestLen := -1
	bestNoExec := false
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 {
			continue
		}
		mountPoint := strings.ReplaceAll(fields[1], `\040`, " ")
		mountPoint = filepath.Clean(mountPoint)
		if mountPoint != "/" && cleanDir != mountPoint && !strings.HasPrefix(cleanDir, mountPoint+"/") {
			continue
		}
		if len(mountPoint) > bestLen {
			bestLen = len(mountPoint)
			bestNoExec = false
			for _, opt := range strings.Split(fields[3], ",") {
				if strings.TrimSpace(opt) == "noexec" {
					bestNoExec = true
					break
				}
			}
		}
	}
	return bestNoExec
}

func (u *dockerSelfUpdater) loadStateFromDisk() {
	if u == nil {
		return
	}
	data, err := os.ReadFile(u.statePath()) // #nosec G304 -- fixed filename inside trusted dataDir/.updater.
	if err != nil {
		return
	}
	var saved updateJob
	if json.Unmarshal(data, &saved) == nil && strings.TrimSpace(saved.State) != "" {
		u.mu.Lock()
		u.job = saved
		u.mu.Unlock()
	}
}

func (u *dockerSelfUpdater) persistLocked() {
	if u == nil {
		return
	}
	if err := os.MkdirAll(u.updaterDir(), 0700); err != nil {
		return
	}
	data, err := json.Marshal(u.job)
	if err != nil {
		return
	}
	_ = writePrivateFileAtomic(u.statePath(), data)
}

func (u *dockerSelfUpdater) status() updateJob {
	if u == nil {
		return updateJob{State: "unavailable", Message: "当前安装未启用面板更新"}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.job
}

// finalizeStartup marks a pending Docker self-update as healthy once the panel
// has completed database init, site startup, and listener binding.
func (u *dockerSelfUpdater) finalizeStartup(runningVersion string) {
	if u == nil {
		return
	}
	runningVersion = strings.TrimSpace(runningVersion)
	dir := u.updaterDir()
	pendingPath := filepath.Join(dir, "pending")
	attemptsPath := filepath.Join(dir, "boot_attempts")
	currentPath := filepath.Join(dir, "current")
	previousPath := filepath.Join(dir, "previous")

	pendingBytes, err := os.ReadFile(pendingPath) // #nosec G304 -- fixed filename inside trusted dataDir/.updater.
	pendingVer := strings.TrimSpace(string(pendingBytes))

	u.mu.Lock()
	if err == nil && pendingVer != "" && pendingVer == runningVersion {
		_ = os.Remove(pendingPath)
		_ = os.Remove(attemptsPath)
		u.job = updateJob{
			State:      "completed",
			Version:    runningVersion,
			Message:    "更新完成，当前已运行 " + runningVersion,
			StartedAt:  u.job.StartedAt,
			FinishedAt: time.Now().UTC().Format(time.RFC3339),
		}
		u.persistLocked()
		log.Printf("docker self-update finalized cleanly on %s", runningVersion)
	} else if u.job.State == "running" {
		if u.job.Version != "" && u.job.Version == runningVersion {
			_ = os.Remove(pendingPath)
			_ = os.Remove(attemptsPath)
			u.job.State = "completed"
			u.job.Message = "更新完成，当前已运行 " + runningVersion
			u.job.FinishedAt = time.Now().UTC().Format(time.RFC3339)
			u.persistLocked()
		} else {
			// Process restarted without landing on target version (e.g. interrupted before switch).
			u.job.State = "failed"
			u.job.Message = "上次更新未完成，当前仍运行 " + runningVersion
			u.job.FinishedAt = time.Now().UTC().Format(time.RFC3339)
			u.persistLocked()
		}
	}
	u.mu.Unlock()

	// Prune obsolete overlay binaries while retaining current and previous for rollback.
	keep := make(map[string]struct{}, 2)
	if raw, rerr := os.ReadFile(currentPath); rerr == nil { // #nosec G304 -- fixed filename inside trusted dataDir/.updater.
		if ver := strings.TrimSpace(string(raw)); stableVersionPattern.MatchString(ver) {
			keep["meridian-"+ver] = struct{}{}
		}
	}
	if raw, rerr := os.ReadFile(previousPath); rerr == nil { // #nosec G304 -- fixed filename inside trusted dataDir/.updater.
		if ver := strings.TrimSpace(string(raw)); stableVersionPattern.MatchString(ver) {
			keep["meridian-"+ver] = struct{}{}
		}
	}
	entries, derr := os.ReadDir(dir)
	if derr != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "meridian-v") && !strings.HasPrefix(name, "staging-") {
			continue
		}
		if _, ok := keep[name]; ok {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
}

func (u *dockerSelfUpdater) startUpdate(version string) (updateJob, error) {
	if err := u.checkSupported(); err != nil {
		return updateJob{}, err
	}
	version = strings.TrimSpace(version)
	if !stableVersionPattern.MatchString(version) {
		return updateJob{}, errors.New("请选择有效的正式版本")
	}
	cur := strings.TrimSpace(u.currentVersion())
	if !versionNewer(version, cur) {
		return updateJob{}, errors.New("仅允许更新到更高的正式版本")
	}
	u.mu.Lock()
	if u.job.State == "running" {
		u.mu.Unlock()
		return updateJob{}, errors.New("更新正在进行，请等待完成")
	}
	u.job = updateJob{
		State:     "running",
		Version:   version,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
		Message:   "正在从 GitHub 下载并校验 " + version + "…",
	}
	u.persistLocked()
	job := u.job
	u.mu.Unlock()

	go u.performUpdate(version)
	return job, nil
}

func (u *dockerSelfUpdater) setFailed(version, reason string) {
	u.mu.Lock()
	u.job.State = "failed"
	u.job.Version = version
	u.job.Message = reason
	u.job.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	u.persistLocked()
	u.mu.Unlock()
}

func (u *dockerSelfUpdater) performUpdate(version string) {
	asset, err := u.assetName()
	if err != nil {
		u.setFailed(version, err.Error())
		return
	}
	dir := u.updaterDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		u.setFailed(version, "创建更新目录失败："+err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	expectedSum, err := u.fetchExpectedSHA256(ctx, version, asset)
	if err != nil {
		log.Printf("docker self-update %s checksum fetch failed: %v", version, err)
		u.setFailed(version, "获取版本校验文件失败："+err.Error())
		return
	}

	stagingPath := filepath.Join(dir, "staging-"+version+".tmp")
	_ = os.Remove(stagingPath)
	defer os.Remove(stagingPath)

	if err := u.downloadAndVerifyBinary(ctx, version, asset, expectedSum, stagingPath); err != nil {
		log.Printf("docker self-update %s download/verify failed: %v", version, err)
		u.setFailed(version, err.Error())
		return
	}

	if err := os.Chmod(stagingPath, 0700); err != nil { // #nosec G302 -- owner-only executable mode is required after SHA256 verification to execute the overlay binary.
		u.setFailed(version, "设置新版本执行权限失败："+err.Error())
		return
	}

	if u.verifyBinary != nil {
		verifyCtx, verifyCancel := context.WithTimeout(ctx, 10*time.Second)
		verr := u.verifyBinary(verifyCtx, stagingPath, version)
		verifyCancel()
		if verr != nil {
			log.Printf("docker self-update %s binary self-check failed: %v", version, verr)
			u.setFailed(version, "新版本自检失败（可能数据卷禁用了执行权限或架构不匹配）："+verr.Error())
			return
		}
	}

	finalPath := filepath.Join(dir, "meridian-"+version)
	if err := os.Rename(stagingPath, finalPath); err != nil {
		u.setFailed(version, "保存新版本程序失败："+err.Error())
		return
	}

	currentPath := filepath.Join(dir, "current")
	previousVal := "image"
	if raw, rerr := os.ReadFile(currentPath); rerr == nil { // #nosec G304 -- fixed filename inside trusted dataDir/.updater.
		if prev := strings.TrimSpace(string(raw)); stableVersionPattern.MatchString(prev) && prev != version {
			previousVal = prev
		}
	}
	if err := writePrivateFileAtomic(filepath.Join(dir, "previous"), []byte(previousVal+"\n")); err != nil {
		u.setFailed(version, "写入回滚记录失败："+err.Error())
		return
	}
	if err := writePrivateFileAtomic(filepath.Join(dir, "boot_attempts"), []byte("0\n")); err != nil {
		u.setFailed(version, "写入启动计数失败："+err.Error())
		return
	}
	if err := writePrivateFileAtomic(filepath.Join(dir, "pending"), []byte(version+"\n")); err != nil {
		u.setFailed(version, "写入待验证版本标记失败："+err.Error())
		return
	}
	if err := writePrivateFileAtomic(currentPath, []byte(version+"\n")); err != nil {
		_ = os.Remove(filepath.Join(dir, "pending"))
		u.setFailed(version, "切换版本指针失败："+err.Error())
		return
	}

	u.mu.Lock()
	u.job.Message = "校验通过，正在重启容器切换到 " + version + "…"
	u.persistLocked()
	u.mu.Unlock()

	log.Printf("docker self-update staged %s cleanly; requesting graceful restart", version)
	if u.requestRestart != nil {
		u.requestRestart()
	}
}

func (u *dockerSelfUpdater) fetchExpectedSHA256(ctx context.Context, version, asset string) (string, error) {
	urlStr := strings.TrimRight(u.releaseBaseURL, "/") + "/" + version + "/SHA256SUMS"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Yundu/"+appVersion)
	resp, err := u.httpClient.Do(req) // #nosec G704 -- URL is constructed from constant releaseRepo and validated semver tag.
	if err != nil {
		return "", errors.New("无法连接 GitHub 下载校验文件")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("SHA256SUMS 返回 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, dockerSelfUpdateChecksumsLimit+1))
	if err != nil {
		return "", err
	}
	if len(data) > dockerSelfUpdateChecksumsLimit {
		return "", errors.New("SHA256SUMS 文件过大")
	}
	return parseSHA256SumsAsset(data, asset)
}

func parseSHA256SumsAsset(data []byte, asset string) (string, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		name = strings.TrimPrefix(name, "./")
		if name != asset {
			continue
		}
		if len(sum) != 64 {
			return "", errors.New("校验和格式无效")
		}
		if _, err := hex.DecodeString(sum); err != nil {
			return "", errors.New("校验和格式无效")
		}
		return sum, nil
	}
	return "", fmt.Errorf("SHA256SUMS 中未找到 %s", asset)
}

func (u *dockerSelfUpdater) downloadAndVerifyBinary(ctx context.Context, version, asset, expectedSum, destPath string) error {
	urlStr := strings.TrimRight(u.releaseBaseURL, "/") + "/" + version + "/" + asset
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Yundu/"+appVersion)
	resp, err := u.httpClient.Do(req) // #nosec G704 -- URL is constructed from constant releaseRepo, validated semver tag, and fixed asset name.
	if err != nil {
		return errors.New("无法连接 GitHub 下载新版本程序")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载 %s 返回 HTTP %d", asset, resp.StatusCode)
	}

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600) // #nosec G304 -- staging path inside trusted dataDir/.updater.
	if err != nil {
		return fmt.Errorf("创建临时文件失败：%v", err)
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(resp.Body, dockerSelfUpdateBinaryLimit+1))
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("下载新版本中断：%v", copyErr)
	}
	if written == 0 {
		return errors.New("下载到的程序文件为空")
	}
	if written > dockerSelfUpdateBinaryLimit {
		return errors.New("下载到的程序文件超过大小限制")
	}
	if syncErr != nil {
		return fmt.Errorf("写入磁盘失败：%v", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("关闭临时文件失败：%v", closeErr)
	}
	actualSum := hex.EncodeToString(hasher.Sum(nil))
	if actualSum != expectedSum {
		return errors.New("SHA256 校验失败，已中止更新")
	}
	return nil
}

func verifyDownloadedMeridianBinary(ctx context.Context, binaryPath, expectedVersion string) error {
	cmd := exec.CommandContext(ctx, binaryPath, "--version") // #nosec G204 -- SHA256-verified staging binary inside trusted dataDir/.updater.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%v (%s)", err, msg)
		}
		return err
	}
	got := strings.TrimSpace(stdout.String())
	if got != expectedVersion {
		return fmt.Errorf("版本输出不匹配：期望 %s，实际 %q", expectedVersion, got)
	}
	return nil
}
