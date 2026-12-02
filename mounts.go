package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// mountState is the lifecycle state of one account's rclone mount.
type mountState string

const (
	mountStateIdle     mountState = "idle"
	mountStateMounting mountState = "mounting"
	mountStateMounted  mountState = "mounted"
	mountStateError    mountState = "error"
	mountStateStopping mountState = "stopping"
)

// accountLabelRe allows Chinese, Latin letters, digits, spaces, "_" and "-".
// It deliberately rejects path separators, dots and other shell-special
// characters because the label is also used as the directory name.
var accountLabelRe = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} _-]{0,63}$`)

var mountEventRe = regexp.MustCompile(`(?i)(?:INFO|ERROR)\s*:\s+(.+?):\s+(vfs cache: queuing for upload|vfs cache: upload succeeded|vfs cache: upload failed|Copied \()`)

// validateAccountLabel rejects names that cannot safely be used as a single
// directory component. Callers must trim the label before calling.
func validateAccountLabel(label string) error {
	if label == "" {
		return errors.New("账号名称不能为空")
	}
	if utf8.RuneCountInString(label) > 64 {
		return errors.New("账号名称不能超过 64 个字符")
	}
	if strings.TrimSpace(label) != label {
		return errors.New("账号名称不能以空格开头或结尾")
	}
	if !accountLabelRe.MatchString(label) {
		return errors.New("账号名称只能包含中文、字母、数字、空格、下划线和连字符，且不能以空格、下划线或连字符开头")
	}
	return nil
}

func accountMountPath(base, label string) string {
	return filepath.Join(base, label)
}

// accountMount holds all state for one concurrently mounted account.
type accountMount struct {
	mu sync.Mutex

	accountID  string
	label      string
	path       string
	configPath string
	cacheDir   string

	state   mountState
	message string
	cmd     *exec.Cmd
	exited  chan struct{}
	err     error
	created bool
	started time.Time

	rcPort int
	rcUser string
	rcPass string
	events []mountEvent

	syncCancel   context.CancelFunc
	syncSnapshot map[string]remoteFileMeta
	syncEvents   []remoteChange
	syncLast     time.Time
	syncErr      string
}

func (m *accountMount) snapshotState() mountState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// configPathFor materialises an account's rclone config inside the temporary
// runtime directory. Each account gets its own file so mounts and uploads can
// run concurrently without racing over a shared config.
func validAccountID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\`+"\x00")
}

func (a *App) configPathFor(account Account) (string, error) {
	if account.Config == "" {
		// Compatibility for tests and the local-backend integration test.
		if a.activeConfigPath != "" {
			return a.activeConfigPath, nil
		}
		return "", errors.New("账号配置为空")
	}
	if !validAccountID(account.ID) {
		return "", errors.New("账号 ID 不合法")
	}
	dir := a.configDir
	if dir == "" {
		if a.runtimeDir == "" {
			return "", errors.New("运行时目录为空")
		}
		dir = filepath.Join(a.runtimeDir, "configs")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("无法创建账号配置目录: %w", err)
	}
	a.configMu.Lock()
	defer a.configMu.Unlock()
	path := filepath.Join(dir, account.ID+".conf")
	if b, err := os.ReadFile(path); err == nil && string(b) == account.Config {
		return path, nil
	}
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, []byte(account.Config), 0o600); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("无法写入账号配置: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("无法保存账号配置: %w", err)
	}
	return path, nil
}

func (a *App) removeAccountConfig(accountID string) {
	if !validAccountID(accountID) {
		return
	}
	dir := a.configDir
	if dir == "" && a.runtimeDir != "" {
		dir = filepath.Join(a.runtimeDir, "configs")
	}
	if dir == "" {
		return
	}
	a.configMu.Lock()
	defer a.configMu.Unlock()
	_ = os.Remove(filepath.Join(dir, accountID+".conf"))
}

// prepareMountBase creates the shared mount root (for example ~/GoogleDrive).
// Each account lives in its own child directory below it.
func (a *App) prepareMountBase() (bool, error) {
	p := a.mountPath
	if isMountpoint(p) {
		return false, fmt.Errorf("挂载根目录已经是挂载点: %s", p)
	}
	fi, err := os.Lstat(p)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("挂载根目录不能是符号链接: %s", p)
		}
		if !fi.IsDir() {
			return false, fmt.Errorf("挂载根路径不是目录: %s", p)
		}
		return false, nil
	}
	if !os.IsNotExist(err) {
		return false, fmt.Errorf("无法检查挂载根目录: %w", err)
	}
	if err := os.MkdirAll(p, 0o700); err != nil {
		return false, fmt.Errorf("无法创建挂载根目录: %w", err)
	}
	return true, nil
}

func (a *App) prepareAccountMountPath(label string) (string, bool, error) {
	p := accountMountPath(a.mountPath, label)
	if isMountpoint(p) {
		return "", false, fmt.Errorf("目录已经是挂载点: %s", p)
	}
	fi, err := os.Lstat(p)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("账号挂载目录不能是符号链接: %s", p)
		}
		if !fi.IsDir() {
			return "", false, fmt.Errorf("账号挂载路径不是目录: %s", p)
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return "", false, fmt.Errorf("无法读取账号挂载目录: %w", err)
		}
		if len(entries) > 0 {
			return "", false, fmt.Errorf("账号挂载目录必须为空: %s", p)
		}
		return p, false, nil
	}
	if !os.IsNotExist(err) {
		return "", false, fmt.Errorf("无法检查账号挂载目录: %w", err)
	}
	if err := os.MkdirAll(p, 0o700); err != nil {
		return "", false, fmt.Errorf("无法创建账号挂载目录: %w", err)
	}
	return p, true, nil
}

func (a *App) setStatusMessage(msg string) {
	a.mu.Lock()
	if a.state != stateAuth && a.state != stateSavePrompt && a.state != stateStopping {
		a.statusMsg = msg
	}
	a.mu.Unlock()
}

// startMount launches rclone mount for one account. It returns as soon as the
// process has started; awaitMount later confirms the FUSE mountpoint.
func (a *App) startMount(account Account) error {
	a.mountOpsMu.Lock()
	defer a.mountOpsMu.Unlock()

	if err := validateAccountLabel(account.Label); err != nil {
		return fmt.Errorf("账号名称不合法: %w", err)
	}
	if account.Config == "" {
		return errors.New("账号配置为空")
	}
	if a.binPath == "" {
		return errors.New("未配置可用的 rclone；请在设置 → 运行环境中扫描、配置或自动下载")
	}
	if err := a.checkProxy(); err != nil {
		a.setStatusMessage(err.Error())
		return err
	}

	a.mu.Lock()
	switch a.state {
	case stateLocked, stateAuth, stateSavePrompt, stateStopping:
		a.mu.Unlock()
		return errors.New("当前无法挂载，请先完成或取消当前操作")
	}
	current, ok := a.findAccountLocked(account.ID)
	if !ok || current.Label != account.Label || current.Config != account.Config {
		a.mu.Unlock()
		return errors.New("账号不存在或已变更，请刷新后重试")
	}
	if a.mounts == nil {
		a.mounts = make(map[string]*accountMount)
	}
	if existing := a.mounts[account.ID]; existing != nil {
		st := existing.snapshotState()
		if st == mountStateMounting || st == mountStateMounted || st == mountStateStopping {
			a.mu.Unlock()
			return errors.New("该账号已在挂载中或已挂载")
		}
	}
	a.mu.Unlock()

	configPath, err := a.configPathFor(account)
	if err != nil {
		return err
	}

	baseCreated, err := a.prepareMountBase()
	if err != nil {
		return err
	}
	if baseCreated {
		a.mu.Lock()
		a.mountBaseCreated = true
		a.mu.Unlock()
	}
	mountPath, dirCreated, err := a.prepareAccountMountPath(account.Label)
	if err != nil {
		return err
	}

	rcPort, err := reserveLocalPort()
	if err != nil {
		a.cleanupCreatedMountDir(mountPath, dirCreated)
		return fmt.Errorf("无法分配本地 RC 端口: %w", err)
	}
	rcPass, err := randomHex(16)
	if err != nil {
		a.cleanupCreatedMountDir(mountPath, dirCreated)
		return fmt.Errorf("无法生成 RC 密码: %w", err)
	}

	cacheDir := filepath.Join(a.cacheDir, account.ID)
	_ = os.RemoveAll(cacheDir)
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		a.cleanupCreatedMountDir(mountPath, dirCreated)
		return fmt.Errorf("无法创建挂载缓存目录: %w", err)
	}

	exited := make(chan struct{})
	m := &accountMount{
		accountID:  account.ID,
		label:      account.Label,
		path:       mountPath,
		configPath: configPath,
		cacheDir:   cacheDir,
		state:      mountStateMounting,
		message:    "正在挂载…",
		exited:     exited,
		created:    dirCreated,
		started:    time.Now(),
		rcPort:     rcPort,
		rcUser:     "gdrive-panel",
		rcPass:     rcPass,
	}

	a.mu.Lock()
	if a.state == stateStopping {
		a.mu.Unlock()
		a.cleanupCreatedMountDir(mountPath, dirCreated)
		_ = os.RemoveAll(cacheDir)
		return errors.New("面板正在退出")
	}
	current, ok = a.findAccountLocked(account.ID)
	if !ok || current.Label != account.Label || current.Config != account.Config {
		a.mu.Unlock()
		a.removeMountArtifacts(m)
		a.cleanupMountBaseIfEmpty()
		return errors.New("账号不存在或已变更，请刷新后重试")
	}
	a.mounts[account.ID] = m
	a.statusMsg = "正在挂载 " + account.Label + "…"
	a.mu.Unlock()

	args := []string{
		"--config", configPath,
		"--http-proxy", a.proxy,
		"mount", account.ID + ":", mountPath,
		"--vfs-cache-mode", "writes",
		"--cache-dir", cacheDir,
		"--vfs-write-back", "1s",
		"--dir-cache-time", "30s",
		"--poll-interval", "15s",
		"--umask", "077",
		"--file-perms", "0600",
		"--dir-perms", "0700",
		"--log-level", "INFO",
		"--stats", "0",
		"--rc",
		"--rc-addr", fmt.Sprintf("127.0.0.1:%d", rcPort),
		"--rc-user", "gdrive-panel",
		"--rc-pass", rcPass,
	}
	cmd := exec.Command(a.binPath, args...)
	cmd.Env = a.childEnv("", "")
	cmd.Dir = a.runtimeDir
	writer := &lineWriter{fn: func(line string) { a.handleMountLine(m, line) }}
	cmd.Stdout = writer
	cmd.Stderr = writer

	m.mu.Lock()
	m.cmd = cmd
	m.mu.Unlock()

	if err := cmd.Start(); err != nil {
		m.mu.Lock()
		m.cmd = nil
		m.mu.Unlock()
		a.mu.Lock()
		if a.mounts[account.ID] == m {
			delete(a.mounts, account.ID)
		}
		a.mu.Unlock()
		a.removeMountArtifacts(m)
		return fmt.Errorf("无法启动 rclone mount: %w", err)
	}

	go func() {
		err := cmd.Wait()
		writer.Flush()
		m.mu.Lock()
		m.err = err
		m.mu.Unlock()
		close(exited)
	}()
	go a.awaitMount(m)
	return nil
}

func (a *App) awaitMount(m *accountMount) {
	m.mu.Lock()
	exited := m.exited
	path := m.path
	label := m.label
	m.mu.Unlock()

	deadline := time.Now().Add(mountWait)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-exited:
			a.failMountStart(m)
			return
		case <-ticker.C:
			if isMountpoint(path) {
				m.mu.Lock()
				if m.state == mountStateMounting {
					m.state = mountStateMounted
					m.message = "已连接"
					m.started = time.Now()
				}
				mounted := m.state == mountStateMounted
				m.mu.Unlock()
				if mounted {
					a.mu.Lock()
					if a.state == stateError {
						a.state = stateIdle
					}
					if a.state != stateAuth && a.state != stateSavePrompt && a.state != stateStopping {
						a.statusMsg = "已连接 " + label
					}
					a.mu.Unlock()
					a.startRemoteWatcher(m)
					go a.watchMount(m, exited)
				}
				return
			}
			if time.Now().After(deadline) {
				m.mu.Lock()
				if m.state == mountStateMounting {
					m.state = mountStateError
					m.message = "挂载超时，请检查代理和网络"
				}
				m.mu.Unlock()
				a.stopMount(m.accountID)
				return
			}
		}
	}
}

func (a *App) failMountStart(m *accountMount) {
	a.mountOpsMu.Lock()
	defer a.mountOpsMu.Unlock()

	m.mu.Lock()
	if m.state == mountStateStopping {
		m.mu.Unlock()
		return
	}
	err := m.err
	m.state = mountStateError
	msg := "挂载失败"
	if err != nil {
		msg += ": " + err.Error()
	}
	m.message = msg
	path := m.path
	label := m.label
	m.mu.Unlock()

	if isMountpoint(path) {
		forceUnmount(path)
	}
	a.removeMountArtifacts(m)
	a.setStatusMessage("账号 " + label + " " + msg)
}

func (a *App) watchMount(m *accountMount, exited <-chan struct{}) {
	<-exited
	a.mountOpsMu.Lock()
	defer a.mountOpsMu.Unlock()

	m.mu.Lock()
	st := m.state
	m.cmd = nil
	path := m.path
	label := m.label
	m.mu.Unlock()
	if st == mountStateStopping {
		return
	}
	if st == mountStateMounted {
		m.mu.Lock()
		m.state = mountStateError
		m.message = "挂载进程已退出"
		m.mu.Unlock()
		if isMountpoint(path) {
			forceUnmount(path)
		}
		a.stopRemoteWatcher(m)
		a.removeMountArtifacts(m)
		a.setStatusMessage("账号 " + label + " 的挂载进程已退出")
	}
}

// stopMount unmounts one account and removes its temporary config/cache.
func (a *App) stopMount(accountID string) {
	a.mountOpsMu.Lock()
	defer a.mountOpsMu.Unlock()
	a.stopMountLocked(accountID)
}

// stopMountLocked is stopMount for callers that already hold mountOpsMu.
func (a *App) stopMountLocked(accountID string) {
	a.mu.Lock()
	m := a.mounts[accountID]
	a.mu.Unlock()
	if m == nil {
		return
	}

	m.mu.Lock()
	m.state = mountStateStopping
	cmd := m.cmd
	exited := m.exited
	path := m.path
	m.mu.Unlock()
	a.stopRemoteWatcher(m)

	if cmd != nil && cmd.Process != nil {
		_ = exec.Command("fusermount3", "-u", path).Run()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if exited != nil {
			select {
			case <-exited:
			case <-time.After(12 * time.Second):
				_ = cmd.Process.Kill()
				select {
				case <-exited:
				case <-time.After(5 * time.Second):
				}
			}
		}
	} else if isMountpoint(path) {
		forceUnmount(path)
	}
	if isMountpoint(path) {
		forceUnmount(path)
	}
	a.removeMountArtifacts(m)

	a.mu.Lock()
	if a.mounts[accountID] == m {
		delete(a.mounts, accountID)
	}
	a.mu.Unlock()
	a.cleanupMountBaseIfEmpty()
}

func (a *App) stopAllMounts() {
	a.mu.Lock()
	ids := make([]string, 0, len(a.mounts))
	for id := range a.mounts {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		a.stopMount(id)
	}
}

func (a *App) removeMountArtifacts(m *accountMount) {
	if m == nil {
		return
	}
	m.mu.Lock()
	configPath := m.configPath
	cacheDir := m.cacheDir
	path := m.path
	created := m.created
	m.created = false
	m.rcPort = 0
	m.rcUser = ""
	m.rcPass = ""
	m.mu.Unlock()

	if configPath != "" {
		_ = os.Remove(configPath)
	}
	if cacheDir != "" {
		_ = os.RemoveAll(cacheDir)
	}
	if created {
		_ = os.Remove(path)
	}
}

func (a *App) cleanupCreatedMountDir(path string, created bool) {
	if created {
		_ = os.Remove(path)
	}
}

func (a *App) cleanupMountBaseIfEmpty() {
	a.mu.Lock()
	created := a.mountBaseCreated
	base := a.mountPath
	a.mu.Unlock()
	if !created {
		return
	}
	if err := os.Remove(base); err == nil {
		a.mu.Lock()
		if a.mountBaseCreated {
			a.mountBaseCreated = false
		}
		a.mu.Unlock()
	}
}

func reserveLocalPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

type rcCoreStats struct {
	Bytes          int64   `json:"bytes"`
	TotalBytes     int64   `json:"totalBytes"`
	Speed          float64 `json:"speed"`
	ETA            *int64  `json:"eta"`
	TotalTransfers int     `json:"totalTransfers"`
	Transferring   []struct {
		Name       string  `json:"name"`
		Bytes      int64   `json:"bytes"`
		Size       int64   `json:"size"`
		Percentage float64 `json:"percentage"`
		Speed      float64 `json:"speed"`
		ETA        int64   `json:"eta"`
	} `json:"transferring"`
}

func (a *App) mountActivityFor(m *accountMount) *mountActivity {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	st := m.state
	port := m.rcPort
	user := m.rcUser
	pass := m.rcPass
	recent := append([]mountEvent(nil), m.events...)
	m.mu.Unlock()
	if st != mountStateMounted {
		return nil
	}

	act := &mountActivity{Recent: recent}
	if port == 0 {
		return act
	}
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/core/stats", port), strings.NewReader("{}"))
	if err != nil {
		return act
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(user, pass)

	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		return act
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return act
	}
	var stStats rcCoreStats
	if err := json.NewDecoder(resp.Body).Decode(&stStats); err != nil {
		return act
	}
	for _, t := range stStats.Transferring {
		act.Active = append(act.Active, mountTransfer{
			Name:    t.Name,
			Bytes:   t.Bytes,
			Size:    t.Size,
			Percent: t.Percentage,
			Speed:   humanBytes(uint64(t.Speed)) + "/s",
			ETA:     formatETA(float64(t.ETA)),
		})
	}
	act.TotalTransfers = stStats.TotalTransfers
	act.Bytes = stStats.Bytes
	act.TotalBytes = stStats.TotalBytes
	if stStats.Speed > 0 {
		act.Speed = humanBytes(uint64(stStats.Speed)) + "/s"
	} else {
		act.Speed = "—"
	}
	if stStats.ETA != nil {
		act.ETA = formatETA(float64(*stStats.ETA))
	} else {
		act.ETA = "—"
	}
	return act
}

func (a *App) handleMountLine(m *accountMount, line string) {
	a.addLog(line)
	name, status, ok := parseMountEvent(line)
	if !ok {
		return
	}
	a.addMountEvent(m, name, status)
}

func parseMountEvent(line string) (string, string, bool) {
	m := mountEventRe.FindStringSubmatch(line)
	if len(m) != 3 {
		return "", "", false
	}
	name := strings.TrimSpace(m[1])
	msg := strings.ToLower(m[2])
	status := ""
	switch {
	case strings.Contains(msg, "queuing for upload"):
		status = "uploading"
	case strings.Contains(msg, "upload succeeded") || strings.Contains(msg, "copied ("):
		status = "done"
	case strings.Contains(msg, "upload failed"):
		status = "failed"
	default:
		return "", "", false
	}
	if name == "" {
		return "", "", false
	}
	return name, status, true
}

func (a *App) addMountEvent(m *accountMount, name, status string) {
	now := time.Now()
	m.mu.Lock()
	path := m.path
	m.mu.Unlock()
	size := a.mountFileSize(path, name)

	m.mu.Lock()
	defer m.mu.Unlock()

	idx := -1
	for i := range m.events {
		if m.events[i].Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.events = append(m.events, mountEvent{Name: name})
		idx = len(m.events) - 1
	}
	ev := &m.events[idx]
	if ev.Started == "" {
		ev.Started = now.Format("15:04:05")
	}
	if ev.Size == 0 {
		ev.Size = size
	}
	switch status {
	case "uploading":
		ev.Status = "uploading"
	case "done":
		ev.Status = "done"
		ev.Finished = now.Format("15:04:05")
		ev.Message = ""
		if ev.Size > 0 {
			if start, err := time.Parse("15:04:05", ev.Started); err == nil {
				end, _ := time.Parse("15:04:05", ev.Finished)
				d := end.Sub(start)
				if d < 0 {
					d += 24 * time.Hour
				}
				ev.Duration = formatDurationShort(d)
				if d > 0 {
					ev.AvgSpeed = humanBytes(uint64(float64(ev.Size)/d.Seconds())) + "/s"
				}
			}
		}
	case "failed":
		ev.Status = "failed"
		ev.Finished = now.Format("15:04:05")
		ev.Message = "上传失败"
	}
	if len(m.events) > 50 {
		m.events = m.events[len(m.events)-50:]
	}
}

func (a *App) mountFileSize(mountPath, name string) int64 {
	rel := strings.TrimPrefix(filepath.Clean("/"+strings.ReplaceAll(name, "\\", "/")), "/")
	if rel == "" || rel == "." {
		return 0
	}
	fi, err := os.Stat(filepath.Join(mountPath, rel))
	if err != nil {
		return 0
	}
	return fi.Size()
}

func formatDurationShort(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	sec := d.Seconds()
	if sec < 1 {
		return fmt.Sprintf("%.2fs", sec)
	}
	if sec < 60 {
		return fmt.Sprintf("%.1fs", sec)
	}
	m := int(sec) / 60
	s := int(sec) % 60
	if m < 60 {
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	h := m / 60
	m = m % 60
	return fmt.Sprintf("%dh%02dm", h, m)
}

func (a *App) startRemoteWatcher(m *accountMount) {
	a.stopRemoteWatcher(m)
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	if m.state != mountStateMounted {
		m.mu.Unlock()
		cancel()
		return
	}
	m.syncCancel = cancel
	m.syncSnapshot = nil
	m.syncEvents = nil
	m.syncLast = time.Time{}
	m.syncErr = ""
	m.mu.Unlock()
	go a.remoteWatcher(ctx, m)
}

func (a *App) stopRemoteWatcher(m *accountMount) {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel := m.syncCancel
	m.syncCancel = nil
	m.syncSnapshot = nil
	m.syncLast = time.Time{}
	m.syncErr = ""
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *App) remoteWatcher(ctx context.Context, m *accountMount) {
	m.mu.Lock()
	accountID := m.accountID
	configPath := m.configPath
	m.mu.Unlock()

	snapshot, err := a.listRemoteSnapshot(ctx, accountID, configPath)
	if err != nil {
		a.setSyncState(m, nil, err)
	} else {
		a.setSyncState(m, snapshot, nil)
	}
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			next, err := a.listRemoteSnapshot(ctx, accountID, configPath)
			if err != nil {
				a.setSyncState(m, nil, err)
				continue
			}
			m.mu.Lock()
			old := m.syncSnapshot
			m.mu.Unlock()
			changes := compareRemoteSnapshots(old, next)
			m.mu.Lock()
			m.syncSnapshot = next
			m.syncLast = time.Now()
			m.syncErr = ""
			if len(changes) > 0 {
				m.syncEvents = append(m.syncEvents, changes...)
				if len(m.syncEvents) > 100 {
					m.syncEvents = m.syncEvents[len(m.syncEvents)-100:]
				}
			}
			m.mu.Unlock()
		}
	}
}

func (a *App) setSyncState(m *accountMount, snapshot map[string]remoteFileMeta, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.syncErr = err.Error()
		return
	}
	m.syncSnapshot = snapshot
	m.syncLast = time.Now()
	m.syncErr = ""
}

func (a *App) syncStatusFor(m *accountMount) *syncStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := &syncStatus{
		Active:  m.syncCancel != nil,
		Error:   m.syncErr,
		Changes: append([]remoteChange{}, m.syncEvents...),
	}
	if !m.syncLast.IsZero() {
		st.LastCheck = m.syncLast.Format("15:04:05")
	}
	return st
}

func (a *App) listRemoteSnapshot(ctx context.Context, accountID, configPath string) (map[string]remoteFileMeta, error) {
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	out, err := a.runRcloneOutput(listCtx, configPath, "lsjson", "-R", "--files-only", "--fast-list", accountID+":")
	if err != nil {
		return nil, err
	}
	var entries []struct {
		Path    string `json:"Path"`
		Size    int64  `json:"Size"`
		ModTime string `json:"ModTime"`
		IsDir   bool   `json:"IsDir"`
	}
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		return nil, fmt.Errorf("解析云端文件列表失败: %w", err)
	}
	if len(entries) > 200000 {
		return nil, errors.New("云端文件过多，已暂停递归变更监视")
	}
	snapshot := make(map[string]remoteFileMeta, len(entries))
	for _, e := range entries {
		if e.IsDir || e.Path == "" {
			continue
		}
		snapshot[e.Path] = remoteFileMeta{Size: e.Size, ModTime: e.ModTime}
	}
	return snapshot, nil
}

func compareRemoteSnapshots(old, next map[string]remoteFileMeta) []remoteChange {
	if old == nil {
		return nil
	}
	now := time.Now().Format("15:04:05")
	var removed, added []string
	for p := range old {
		if _, ok := next[p]; !ok {
			removed = append(removed, p)
		}
	}
	for p := range next {
		if _, ok := old[p]; !ok {
			added = append(added, p)
		}
	}
	sort.Strings(removed)
	sort.Strings(added)

	// Pair removed/added entries with identical size and modification time as moves.
	addedByMeta := make(map[string][]string)
	for _, p := range added {
		meta := next[p]
		key := fmt.Sprintf("%d|%s", meta.Size, meta.ModTime)
		addedByMeta[key] = append(addedByMeta[key], p)
	}
	usedAdded := make(map[string]bool)
	var changes []remoteChange
	for _, p := range removed {
		meta := old[p]
		key := fmt.Sprintf("%d|%s", meta.Size, meta.ModTime)
		candidates := addedByMeta[key]
		if len(candidates) > 0 {
			dest := candidates[0]
			addedByMeta[key] = candidates[1:]
			usedAdded[dest] = true
			changes = append(changes, remoteChange{Type: "moved", Path: dest, OldPath: p, Size: meta.Size, Time: now})
			continue
		}
		changes = append(changes, remoteChange{Type: "deleted", Path: p, Size: meta.Size, Time: now})
	}
	for _, p := range added {
		if usedAdded[p] {
			continue
		}
		changes = append(changes, remoteChange{Type: "added", Path: p, Size: next[p].Size, Time: now})
	}
	var modified []string
	for p, meta := range next {
		oldMeta, ok := old[p]
		if !ok {
			continue
		}
		if oldMeta.Size != meta.Size || oldMeta.ModTime != meta.ModTime {
			modified = append(modified, p)
		}
	}
	sort.Strings(modified)
	for _, p := range modified {
		changes = append(changes, remoteChange{Type: "modified", Path: p, Size: next[p].Size, Time: now})
	}
	sort.SliceStable(changes, func(i, j int) bool {
		if changes[i].Time != changes[j].Time {
			return changes[i].Time < changes[j].Time
		}
		return changes[i].Path < changes[j].Path
	})
	if len(changes) > 100 {
		changes = changes[:100]
	}
	return changes
}

func forceUnmount(mountPath string) {
	if !isMountpoint(mountPath) {
		return
	}
	_ = exec.Command("fusermount3", "-u", mountPath).Run()
	if isMountpoint(mountPath) {
		_ = exec.Command("fusermount3", "-uz", mountPath).Run()
	}
}
