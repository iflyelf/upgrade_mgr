// Package serverupdate 后台检查新版本并静默升级控制台。
//
// 版本清单（version.json）由 CI 发布到 GitHub Release；控制台通过
// proxy.xiaonuo.live 下载清单和二进制，校验 SHA256 后替换并重启。
//
// 单机：直接替换并重启（systemd 会有短暂重启窗口）。
// 多机：数据库 advisory lock + last_restart_at 控制节流，每 RestartInterval
// 只允许一台实例重启；配合负载均衡 /ready 摘流实现滚动升级。
package serverupdate

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iflyelf/upgrade_mgr/internal/config"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/extbin"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/pglock"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/systemdunit"
)

const (
	defaultManifestURL = "https://github.com/iflyelf/upgrade_mgr/releases/latest/download/version.json"
	lastRestartKey     = "server.update.last_restart_at"
	// serverUpdateLockKey 自升级重启槽位的 advisory lock（与其它锁不重叠）。
	serverUpdateLockKey = int64(0x7570677365727675) // "upgsrvu"
	maxManifestBytes    = 1 << 20
	maxBinaryBytes      = 500 << 20
	updateFailedTTL     = 24 * time.Hour
)

var latestBuildRe = regexp.MustCompile(`(?i)latest-([0-9]+)-g[0-9a-f]+`)
var semverRe = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)`)

// Manifest 是 CI 发布的版本清单。
type Manifest struct {
	Version     string            `json:"version"`
	Commit      string            `json:"commit"`
	GeneratedAt string            `json:"generated_at"`
	Binaries    map[string]Binary `json:"binaries"`
	// Signature 为 Ed25519(CanonicalManifestBytes) 的 base64；KeyID 仅用于排查。
	Signature string `json:"signature,omitempty"`
	KeyID     string `json:"key_id,omitempty"`
}

// CanonicalManifestBytes 返回签名/验签使用的规范字节：不包含 signature/key_id，
// 其余字段按 Go struct 顺序与 map 排序序列化，保证 CI 与服务器一致。
func CanonicalManifestBytes(m Manifest) []byte {
	m.Signature = ""
	m.KeyID = ""
	b, _ := json.Marshal(m)
	return b
}

// KeyID 返回公钥短标识（前 8 字节 hex），仅用于日志/排查。
func KeyID(pub ed25519.PublicKey) string {
	if len(pub) < 8 {
		return ""
	}
	return hex.EncodeToString(pub[:8])
}

// Binary 是单个平台/架构的服务端二进制。
type Binary struct {
	File   string `json:"file"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Status 自升级状态（页面/接口展示）。
type Status struct {
	Enabled        bool      `json:"enabled"`
	CurrentVersion string    `json:"current_version"`
	LatestVersion  string    `json:"latest_version"`
	Staged         string    `json:"staged,omitempty"`
	LastCheck      time.Time `json:"last_check,omitempty"`
	LastError      string    `json:"last_error,omitempty"`
	LastRestartAt  time.Time `json:"last_restart_at,omitempty"`
	Message        string    `json:"message,omitempty"`
}

// Updater 服务端自升级器。
type Updater struct {
	db        *sql.DB
	version   string
	exe       string
	cfg       func() config.ServerConfig
	client    *http.Client
	mu        sync.Mutex
	status    Status
	drainHook func()
	wake      chan struct{}
}

// New 创建自升级器；exe 取当前进程的可执行文件，解析符号链接后的真实路径。
func New(db *sql.DB, version string, cfg func() config.ServerConfig) *Updater {
	exe, err := os.Executable()
	if err == nil {
		if resolved, e := filepath.EvalSymlinks(exe); e == nil {
			exe = resolved
		}
	}
	return &Updater{
		db:      db,
		version: version,
		exe:     exe,
		cfg:     cfg,
		client:  &http.Client{Timeout: 15 * time.Minute},
		status:  Status{CurrentVersion: version},
		wake:    make(chan struct{}, 1),
	}
}

// Wake 让后台循环立即重新读取设置（页面保存后无需等下一轮）。
func (u *Updater) Wake() {
	if u == nil || u.wake == nil {
		return
	}
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

// ClearFailure 清除失败标记（superadmin 手动重试时调用）。
func (u *Updater) ClearFailure() {
	if u == nil || u.exe == "" {
		return
	}
	_ = os.Remove(u.exe + ".update-failed")
	_ = os.Remove(u.exe + ".update-pending")
}

// failedRecently 同一版本启动失败回滚后 24 小时内不再自动尝试，避免重启循环。
func (u *Updater) failedRecently(version string) bool {
	path := u.exe + ".update-failed"
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if strings.TrimSpace(string(data)) != version {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && time.Since(info.ModTime()) < updateFailedTTL
}

// SetDrainHook 设置重启前摘流回调（svc.SetDraining）：让 /ready 先返回 503，
// 负载均衡停止转发，再等待一小段时间后重启。
func (u *Updater) SetDrainHook(fn func()) { u.drainHook = fn }

// Status 返回当前自升级状态。
func (u *Updater) Status() Status {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.status
}

// Start 启动后台检查；未启用、容器环境或不可写时只记录日志。
func (u *Updater) Start(ctx context.Context) {
	cfg := u.cfg()
	u.mu.Lock()
	u.status.Enabled = cfg.AutoUpdate
	u.status.CurrentVersion = u.version
	u.mu.Unlock()

	if isContainer() {
		msg := "容器/K8s 环境请通过镜像滚动更新，已禁用进程内替换"
		log.Printf("⚠️ %s", msg)
		u.mu.Lock()
		u.status.Enabled = false
		u.mu.Unlock()
		u.setMessage(msg)
		return
	}
	if !isReleaseVersion(u.version) {
		msg := "当前为开发/默认版本构建，跳过自动升级（发布版 Release 构建才会启用）"
		log.Printf("⚠️ %s: %s", msg, u.version)
		u.mu.Lock()
		u.status.Enabled = false
		u.mu.Unlock()
		u.setMessage(msg)
		return
	}
	if u.db == nil || u.exe == "" {
		msg := "服务端自升级缺少数据库或可执行文件路径，已禁用"
		log.Printf("⚠️ %s", msg)
		u.mu.Lock()
		u.status.Enabled = false
		u.mu.Unlock()
		u.setMessage(msg)
		return
	}
	if cfg.AutoUpdate {
		log.Printf("✅ 服务端自动升级已启用：每 %s 检查 %s", parseDuration(cfg.UpdateCheckInterval, time.Hour), cfg.UpdateManifestURL)
	} else {
		log.Printf("ℹ️ 服务端自动升级未开启；页面开启后约 1 分钟内生效")
	}
	go func() {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			case <-u.wake:
			}
			// 每轮读取页面/配置最新值，页面开关和间隔无需重启即可生效。
			cfg = u.cfg()
			u.mu.Lock()
			u.status.Enabled = cfg.AutoUpdate
			u.mu.Unlock()
			if !cfg.AutoUpdate {
				u.setMessage("未开启（在设置页开启「服务端自升级」后生效）")
				timer.Reset(time.Minute)
				continue
			}
			pending, err := u.CheckOnce(ctx)
			if err != nil {
				log.Printf("⚠️ 服务端升级检查失败: %v", err)
				timer.Reset(5 * time.Minute)
				continue
			}
			interval := parseDuration(cfg.UpdateCheckInterval, time.Hour)
			if interval < 30*time.Second {
				interval = 30 * time.Second
			}
			if pending {
				// 已下载，等待滚动重启槽位（多副本每 RestartInterval 一台）。
				timer.Reset(30 * time.Second)
				continue
			}
			timer.Reset(interval)
		}
	}()
}

// CheckOnce 检查并（如有新版本）下载、替换、重启。
//
// 返回值 pending=true 表示已下载但本轮未拿到重启槽位，调用方稍后重试。
func (u *Updater) CheckOnce(ctx context.Context) (bool, error) {
	if u == nil || u.db == nil || u.exe == "" {
		return false, fmt.Errorf("服务端自升级缺少数据库或可执行文件路径")
	}
	cfg := u.cfg()
	if isContainer() {
		return false, fmt.Errorf("容器环境禁用进程内自升级")
	}
	manifest, err := u.fetchManifest(ctx, cfg)
	if err != nil {
		u.setError(err)
		return false, err
	}
	u.mu.Lock()
	u.status.LatestVersion = manifest.Version
	u.status.LastCheck = time.Now()
	u.status.LastError = ""
	u.mu.Unlock()
	if !isNewer(u.version, manifest.Version) {
		u.setMessage("当前已是最新版本")
		return false, nil
	}
	if u.failedRecently(manifest.Version) {
		u.setMessage("该版本上次启动失败已回滚，24 小时内不再自动尝试（superadmin 可手动检查重试）")
		return false, nil
	}
	asset, ok := manifest.Binaries[runtime.GOOS+"-"+runtime.GOARCH]
	if !ok || strings.TrimSpace(asset.URL) == "" || strings.TrimSpace(asset.SHA256) == "" {
		err := fmt.Errorf("清单缺少当前平台 %s-%s 的二进制或 SHA256", runtime.GOOS, runtime.GOARCH)
		u.setError(err)
		return false, err
	}
	staged, err := u.stage(ctx, cfg, manifest, asset)
	if err != nil {
		u.setError(err)
		return false, err
	}
	u.mu.Lock()
	u.status.Staged = staged
	u.mu.Unlock()

	slot, err := u.takeRestartSlot(ctx, cfg)
	if err != nil {
		u.setError(err)
		return false, err
	}
	if !slot {
		u.setMessage("已下载新版本，等待滚动重启槽位")
		return true, nil
	}
	u.setMessage("正在替换二进制并重启")
	if err := u.replaceAndRestart(cfg, staged, manifest.Version); err != nil {
		u.setError(err)
		return false, err
	}
	return false, nil
}

func (u *Updater) fetchManifest(ctx context.Context, cfg config.ServerConfig) (*Manifest, error) {
	raw := strings.TrimSpace(cfg.UpdateManifestURL)
	if raw == "" {
		raw = defaultManifestURL
	}
	url := proxyURL(raw, cfg.UpdateProxy)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载版本清单失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("版本清单 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifestBytes {
		return nil, fmt.Errorf("版本清单超过 %d 字节", maxManifestBytes)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("解析版本清单失败: %w", err)
	}
	if strings.TrimSpace(m.Version) == "" {
		return nil, fmt.Errorf("版本清单缺少 version")
	}
	if err := verifyManifest(&m, cfg); err != nil {
		return nil, err
	}
	return &m, nil
}

// verifyManifest 在配置了 update_public_key 时强制校验清单签名。
func verifyManifest(m *Manifest, cfg config.ServerConfig) error {
	key := strings.TrimSpace(cfg.UpdatePublicKey)
	if key == "" {
		if strings.TrimSpace(m.Signature) != "" {
			log.Printf("ℹ️ version.json 已签名，但未配置 server.update_public_key，跳过验签")
		}
		return nil
	}
	pubRaw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		return fmt.Errorf("server.update_public_key 无效（需 base64 32 字节 Ed25519 公钥）")
	}
	if strings.TrimSpace(m.Signature) == "" {
		return fmt.Errorf("version.json 未签名，已拒绝升级")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m.Signature))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("version.json 签名格式无效")
	}
	if !ed25519.Verify(ed25519.PublicKey(pubRaw), CanonicalManifestBytes(*m), sig) {
		return fmt.Errorf("version.json 签名校验失败（key_id=%s）", m.KeyID)
	}
	return nil
}

func (u *Updater) stage(ctx context.Context, cfg config.ServerConfig, m *Manifest, asset Binary) (string, error) {
	dest := u.exe + ".new-" + sanitizeVersion(m.Version)
	if sum, err := fileSHA256(dest); err == nil && strings.EqualFold(sum, asset.SHA256) {
		return dest, nil
	}
	tmp := dest + ".tmp"
	_ = os.Remove(tmp)
	if err := u.download(ctx, proxyURL(asset.URL, cfg.UpdateProxy), tmp); err != nil {
		return "", err
	}
	sum, err := fileSHA256(tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if !strings.EqualFold(sum, asset.SHA256) {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("二进制 SHA256 不匹配：期望 %s，实际 %s", asset.SHA256, sum)
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Chmod(dest, 0o755); err != nil {
		return "", err
	}
	return dest, nil
}

func (u *Updater) download(ctx context.Context, url, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return fmt.Errorf("下载服务端二进制失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("二进制 HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxBinaryBytes+1))
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dest)
		return fmt.Errorf("写入二进制失败: %v %v", copyErr, closeErr)
	}
	if n == 0 || n > maxBinaryBytes {
		_ = os.Remove(dest)
		return fmt.Errorf("二进制大小异常: %d", n)
	}
	return nil
}

// takeRestartSlot 获取跨实例重启槽位；多副本每 RestartInterval 仅一台。
func (u *Updater) takeRestartSlot(ctx context.Context, cfg config.ServerConfig) (bool, error) {
	lock, ok, err := pglock.Try(ctx, u.db, serverUpdateLockKey)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	defer lock.Unlock()

	now := time.Now()
	var raw string
	err = u.db.QueryRowContext(ctx,
		`SELECT value FROM app_settings WHERE key=$1`, lastRestartKey).Scan(&raw)
	if err == nil {
		if t, e := time.Parse(time.RFC3339, strings.TrimSpace(raw)); e == nil {
			interval := parseDuration(cfg.UpdateRestartInterval, 2*time.Minute)
			if now.Sub(t) < interval {
				return false, nil
			}
		}
	} else if err != sql.ErrNoRows {
		return false, err
	}
	if _, err := u.db.ExecContext(ctx, `
		INSERT INTO app_settings (key, value, updated_at) VALUES ($1,$2,NOW())
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=NOW()`,
		lastRestartKey, now.Format(time.RFC3339)); err != nil {
		return false, err
	}
	u.mu.Lock()
	u.status.LastRestartAt = now
	u.mu.Unlock()
	return true, nil
}

// WriteVersionMarker 在当前可执行文件旁写入运行版本，供回滚看门狗判断
// 新进程是否真正启动（旧进程只会写旧版本）。
func WriteVersionMarker(version string) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, e := filepath.EvalSymlinks(exe); e == nil {
		exe = resolved
	}
	_ = os.WriteFile(exe+".running-version", []byte(strings.TrimSpace(version)+"\n"), 0o644)
}

// startRollbackWatchdog 重启前拉起独立看门狗：新版本在超时内未写入版本标记
// 或端口未监听时，恢复 .bak 并记录失败版本，避免坏版本反复重启。
func (u *Updater) startRollbackWatchdog(cfg config.ServerConfig, version, bak string) error {
	service := strings.TrimSpace(cfg.UpdateService)
	if service == "" {
		return fmt.Errorf("未配置 update_service")
	}
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return fmt.Errorf("systemctl 不可用: %w", err)
	}
	port := cfg.Port
	if port <= 0 {
		port = 8090
	}
	pending := u.exe + ".update-pending"
	failed := u.exe + ".update-failed"
	running := u.exe + ".running-version"
	_ = os.WriteFile(pending, []byte(version+"\n"), 0o644)
	initial := int(parseDuration(cfg.UpdateDrainDelay, 10*time.Second)/(time.Second)) + 10
	if initial < 15 {
		initial = 15
	}
	if initial > 60 {
		initial = 60
	}
	// 脚本必须放在可执行文件同目录：systemd 单元可能设置 PrivateTmp=true，
	// 私有 /tmp 对 systemd-run 创建的临时单元不可见，会导致看门狗取不到脚本。
	scriptDir := filepath.Dir(u.exe)
	if stale, err := filepath.Glob(filepath.Join(scriptDir, ".upgrade-mgr-watchdog-*.sh")); err == nil {
		for _, p := range stale {
			_ = os.Remove(p)
		}
	}
	scriptPath := filepath.Join(scriptDir, fmt.Sprintf(".upgrade-mgr-watchdog-%d.sh", time.Now().UnixNano()))
	script := `#!/bin/bash
set -u
EXE="$1"; BAK="$2"; SERVICE="$3"; PORT="$4"; PENDING="$5"; FAILED="$6"; VERSION="$7"; SYSTEMCTL="$8"; INITIAL="$9"; RUNNING="${10}"
sleep "$INITIAL"
i=0
stable=0
ok=0
while [ "$i" -lt 24 ]; do
  i=$((i+1))
  running="$(cat "$RUNNING" 2>/dev/null || true)"
  healthy=0
  if [ "$running" = "$VERSION" ]; then
    if command -v timeout >/dev/null 2>&1; then
      if timeout 2 bash -c "exec 3<>/dev/tcp/127.0.0.1/${PORT}" 2>/dev/null; then healthy=1; fi
    else
      if bash -c "exec 3<>/dev/tcp/127.0.0.1/${PORT}" 2>/dev/null; then healthy=1; fi
    fi
  fi
  if [ "$healthy" = "1" ]; then
    stable=$((stable+1))
    if [ "$stable" -ge 2 ]; then ok=1; break; fi
  else
    stable=0
  fi
  sleep 5
done
if [ "$ok" = "1" ]; then rm -f "$PENDING" "$0"; exit 0; fi
echo "watchdog: 新版本 ${VERSION} 未在超时内就绪，开始回滚" >&2
stopped=0
if "$SYSTEMCTL" stop "$SERVICE" >/dev/null 2>&1; then stopped=1; fi
if [ -f "$BAK" ]; then
  rm -f "$EXE.failed"
  mv -f "$EXE" "$EXE.failed" 2>/dev/null || true
  if cp -f "$BAK" "$EXE" && chmod 755 "$EXE"; then
    echo "watchdog: 已恢复 ${BAK}" >&2
  else
    echo "watchdog: 恢复 ${BAK} 失败，请人工处理" >&2
  fi
fi
echo "$VERSION" > "$FAILED"
"$SYSTEMCTL" reset-failed "$SERVICE" >/dev/null 2>&1 || true
if [ "$stopped" = "1" ]; then
  sleep 1
  "$SYSTEMCTL" start "$SERVICE" >/dev/null 2>&1 || true
else
  # 无权限 systemctl stop 时：运行中的可执行文件已移走并换成旧版本，
  # 杀掉主进程让 systemd 的 Restart=always/on-failure 拉起旧版本。
  pid="$("$SYSTEMCTL" show -p MainPID "$SERVICE" 2>/dev/null | sed -n 's/^MainPID=//p')"
  case "$pid" in ''|0|*[!0-9]*) pid="" ;; esac
  if [ -n "$pid" ]; then kill -KILL "$pid" 2>/dev/null || true; fi
  "$SYSTEMCTL" start "$SERVICE" >/dev/null 2>&1 || true
fi
rm -f "$PENDING" "$0"
exit 1
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		return err
	}
	args := []string{scriptPath, u.exe, bak, service, strconv.Itoa(port), pending, failed,
		version, systemctl, strconv.Itoa(initial), running}
	// 看门狗必须活过本次服务重启：优先用 systemd-run 创建独立临时单元。
	// 服务以非 root 运行时，再用 sudo -n 尝试；都不可用才退回独立会话进程。
	if runner, err := exec.LookPath("systemd-run"); err == nil {
		if runWatchdogUnit(runner, args) {
			return nil
		}
	}
	if sudo, err := exec.LookPath("sudo"); err == nil {
		if runWatchdogUnit(sudo, args, "-n", "systemd-run") {
			return nil
		}
	}
	log.Printf("⚠️ 无法通过 systemd-run 启动看门狗，退回独立会话进程；" +
		"若服务单元未设置 KillMode=process，systemd 重启时可能一并终止该进程")
	if err := launchWatchdog(scriptPath, args[1:]); err != nil {
		os.Remove(scriptPath)
		return err
	}
	return nil
}

// runWatchdogUnit 尝试用 systemd-run（可带 sudo 前缀）启动一次性看门狗单元。
func runWatchdogUnit(exe string, args []string, prefix ...string) bool {
	unit := fmt.Sprintf("upgrade-mgr-watchdog-%d", time.Now().UnixNano())
	cmdArgs := append([]string{}, prefix...)
	cmdArgs = append(cmdArgs, "--collect", "--no-block", "--unit="+unit, "/bin/bash")
	cmdArgs = append(cmdArgs, args...)
	if out, err := exec.Command(exe, cmdArgs...).CombinedOutput(); err != nil {
		log.Printf("⚠️ %s 启动看门狗失败: %v %s", exe, err, strings.TrimSpace(string(out)))
		return false
	}
	return true
}

func (u *Updater) replaceAndRestart(cfg config.ServerConfig, staged, version string) error {
	bak := u.exe + ".bak"
	_ = os.Remove(bak)
	if err := os.Rename(u.exe, bak); err != nil {
		return fmt.Errorf("备份当前二进制失败: %w", err)
	}
	if err := os.Rename(staged, u.exe); err != nil {
		_ = os.Rename(bak, u.exe)
		return fmt.Errorf("替换二进制失败: %w", err)
	}
	_ = os.Chmod(u.exe, 0o755)
	log.Printf("⬆️ 已替换服务端二进制（备份 %s），准备重启", bak)
	if err := u.startRollbackWatchdog(cfg, version, bak); err != nil {
		// systemd 环境下 StartLimit 已按建议关闭；若看门狗也无法启动，坏版本会无限重启。
		// 此时放弃本次升级并恢复旧二进制，避免把服务留在无法自愈的状态。
		if strings.TrimSpace(cfg.UpdateService) != "" {
			_ = os.Remove(u.exe + ".update-pending")
			if rerr := restoreBinary(u.exe, bak); rerr != nil {
				return fmt.Errorf("启动回滚看门狗失败: %v；恢复旧二进制失败: %w", err, rerr)
			}
			return fmt.Errorf("启动回滚看门狗失败，已恢复旧版本: %w", err)
		}
		log.Printf("⚠️ 启动失败自动回滚看门狗未启用: %v（未配置 update_service，继续重启）", err)
	}
	// 看门狗已就绪后再同步 unit 的启动/资源限制；失败只记录，不影响本次升级。
	refreshSystemdUnit(cfg)
	// 先摘流：/ready 返回 503，给负载均衡 5 秒停止转发新请求。
	if u.drainHook != nil {
		u.drainHook()
		delay := parseDuration(cfg.UpdateDrainDelay, 10*time.Second)
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
		time.Sleep(delay)
	}

	if service := strings.TrimSpace(cfg.UpdateService); service != "" {
		if p, err := exec.LookPath("systemctl"); err == nil {
			log.Printf("执行 systemctl --no-block restart %s", service)
			out, err := exec.Command(p, "--no-block", "restart", service).CombinedOutput()
			if err != nil {
				log.Printf("⚠️ systemctl restart 失败: %v %s", err, strings.TrimSpace(string(out)))
			} else {
				return nil
			}
		}
	}
	if err := restartSelf(u.exe); err != nil {
		_ = os.Rename(bak, u.exe)
		return fmt.Errorf("重启失败（已恢复旧二进制）: %w", err)
	}
	return nil
}

// refreshSystemdUnit 在自升级重启前补齐 unit 的启动/资源限制。
//
// 管理员放在 /etc/systemd/system 的普通 unit 就地合并；若 unit 由包管理器
// 安装在 /usr/lib/systemd/system（或 /etc 下是符号链接），则写 drop-in：
// /etc/systemd/system/<service>.service.d/99-upgrade-mgr.conf。
// 这样不改包文件，升级发行包也不会丢失限制。只增量处理托管指令，
// 不删除/替换已有 watchdog 或自定义 unit 内容。失败只记录，不阻断升级。
func refreshSystemdUnit(cfg config.ServerConfig) {
	if runtime.GOOS != "linux" {
		return
	}
	service := strings.TrimSpace(cfg.UpdateService)
	if service == "" {
		return
	}
	const systemdDir = "/etc/systemd/system"
	mainPath := filepath.Join(systemdDir, service+".service")
	fragment := ""
	if info, err := os.Lstat(mainPath); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			if changed, err := mergeSystemdFile(mainPath); err != nil {
				log.Printf("⚠️ 同步 systemd 启动/资源限制失败: %v", err)
			} else if changed {
				reloadSystemd()
			}
			return
		}
	}
	fragment = systemdFragmentPath(service)
	if fragment == "" {
		return
	}
	if info, err := os.Lstat(fragment); err == nil &&
		info.Mode()&os.ModeSymlink == 0 && strings.HasPrefix(fragment, systemdDir+"/") {
		if changed, err := mergeSystemdFile(fragment); err != nil {
			log.Printf("⚠️ 同步 systemd 启动/资源限制失败: %v", err)
		} else if changed {
			reloadSystemd()
		}
		return
	}
	// 包管理器 unit：写 drop-in，保留原始文件。
	dropIn := filepath.Join(systemdDir, service+".service.d", "99-upgrade-mgr.conf")
	content := strings.TrimLeft(systemdunit.Ensure("", systemdunit.Defaults()), "\n")
	if old, err := os.ReadFile(dropIn); err == nil && string(old) == content {
		return
	}
	if err := os.MkdirAll(filepath.Dir(dropIn), 0o755); err != nil {
		log.Printf("⚠️ 创建 systemd drop-in 目录失败: %v", err)
		return
	}
	if err := os.WriteFile(dropIn, []byte(content), 0o644); err != nil {
		log.Printf("⚠️ 写入 systemd drop-in 失败: %v", err)
		return
	}
	reloadSystemd()
	log.Printf("✅ 已写入 systemd 资源限制 drop-in: %s", dropIn)
}

// mergeSystemdFile 就地合并 unit；返回是否有变化。
func mergeSystemdFile(path string) (bool, error) {
	old, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	updated := systemdunit.Ensure(string(old), systemdunit.Defaults())
	if updated == string(old) {
		return false, nil
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.WriteFile(path, []byte(updated), mode); err != nil {
		return false, err
	}
	log.Printf("✅ 已同步 systemd 启动限制/资源限制: %s", path)
	return true, nil
}

// systemdFragmentPath 查询 systemd 实际加载的 unit 路径（兼容包管理器安装）。
func systemdFragmentPath(service string) string {
	out, err := exec.Command("systemctl", "show", "-p", "FragmentPath", "--value", service).Output()
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(out))
	// 老版本 systemd 不支持 --value，输出仍带 "FragmentPath=" 前缀。
	if i := strings.Index(s, "FragmentPath="); i >= 0 {
		s = strings.TrimSpace(s[i+len("FragmentPath="):])
	}
	return s
}

func reloadSystemd() {
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		log.Printf("⚠️ systemctl daemon-reload 失败: %v %s", err, strings.TrimSpace(string(out)))
	}
}

// restoreBinary 用备份恢复可执行文件（放弃本次升级时使用）。
func restoreBinary(exe, bak string) error {
	if _, err := os.Stat(bak); err != nil {
		return err
	}
	if err := os.Remove(exe); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Rename(bak, exe)
}

func (u *Updater) setError(err error) {
	u.mu.Lock()
	u.status.LastError = err.Error()
	u.status.LastCheck = time.Now()
	u.mu.Unlock()
}

func (u *Updater) setMessage(msg string) {
	u.mu.Lock()
	u.status.Message = msg
	u.mu.Unlock()
}

func isNewer(current, next string) bool {
	current = strings.TrimSpace(current)
	next = strings.TrimSpace(next)
	if next == "" || current == next {
		return false
	}
	c1, c2 := latestBuildRe.FindStringSubmatch(current), latestBuildRe.FindStringSubmatch(next)
	if c1 != nil && c2 != nil {
		n1, _ := strconv.Atoi(c1[1])
		n2, _ := strconv.Atoi(c2[1])
		return n2 > n1
	}
	s1, s2 := semverRe.FindStringSubmatch(current), semverRe.FindStringSubmatch(next)
	if s1 != nil && s2 != nil {
		for i := 1; i <= 3; i++ {
			a, _ := strconv.Atoi(s1[i])
			b, _ := strconv.Atoi(s2[i])
			if a != b {
				return b > a
			}
		}
		return false
	}
	// 无法比较时以发布清单为准（清单由 CI 生成，管理员可控制 manifest URL）。
	return true
}

func proxyURL(raw, proxyBase string) string {
	raw = strings.TrimSpace(raw)
	proxyBase = strings.TrimSpace(proxyBase)
	if raw == "" || proxyBase == "" {
		return raw
	}
	if target, ok := extbin.ProxyURL(raw, proxyBase, extbin.DefaultProxyHosts()); ok {
		return target
	}
	return raw
}

func parseDuration(raw string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func sanitizeVersion(v string) string {
	v = strings.TrimSpace(v)
	out := make([]rune, 0, len(v))
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			out = append(out, r)
		} else {
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "unknown"
	}
	return string(out)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// isReleaseVersion 避免本地 go build（0.1.0/dev）自动升级到官方 Release。
func isReleaseVersion(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != "dev" && v != "0.1.0"
}

func isContainer() bool {
	if strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")) != "" {
		return true
	}
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}
