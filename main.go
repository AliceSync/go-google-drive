// gdrive-panel is a local-only web panel for mounting Google Drive through
// rclone. It supports multiple accounts, an optional password-encrypted
// account vault, and integrity-checked large-file uploads.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	authTimeout        = 15 * time.Minute
	mountWait          = 30 * time.Second
	sessionCookieName  = "gdrive_panel_session"
	sessionTokenBytes  = 32
	maxJSONBody        = 1 << 20
	maxLogLine         = 600
	maxLogLines        = 80
	maxRcloneErrBytes  = 4096
	contentSecurityPol = "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
)

var (
	//go:embed index.html
	indexHTML []byte

	authURLRe = regexp.MustCompile(`https?://(?:127\.0\.0\.1|localhost):\d+/auth\?state=[A-Za-z0-9._~=-]+`)

	tokenJSONRe = regexp.MustCompile(`"(access_token|refresh_token|id_token|client_secret|token)"\s*:\s*"[^"]*"`)
	bearerRe    = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/-]+=*`)
	secretEqRe  = regexp.MustCompile(`(?i)(access_token|refresh_token|client_secret|token)=([^\s&]+)`)
)

type appState string

const (
	stateLocked     appState = "locked"
	stateIdle       appState = "idle"
	stateAuth       appState = "auth"
	stateSavePrompt appState = "save_prompt"
	stateMounting   appState = "mounting"
	stateMounted    appState = "mounted"
	stateError      appState = "error"
	stateStopping   appState = "stopping"
)

type pendingAccount struct {
	Account  Account
	Existing bool
}

type ownerInfo struct {
	PID     int    `json:"pid"`
	Started string `json:"started"`
}

type App struct {
	mu sync.Mutex

	state     appState
	statusMsg string

	vault    *Vault
	accounts []Account
	pending  *pendingAccount
	stateKey []byte

	authStartMu      sync.Mutex
	authCmd          *exec.Cmd
	authCancel       context.CancelFunc
	authExited       chan struct{}
	authURL          string
	authToken        map[string]any
	authKind         string
	authAccountID    string
	authLabel        string
	authClientID     string
	authClientSecret string
	authRemount      bool

	mountOpsMu       sync.Mutex
	mounts           map[string]*accountMount
	mountPath        string // shared root, one child directory per account
	mountBaseCreated bool

	proxy         string
	proxyOK       bool
	maxUploads    int
	maxDownloads  int
	rcloneVersion string
	logs          []string

	uploadMu       sync.Mutex
	uploads        map[string]*UploadJob
	resumables     map[string]*uploadState
	uploadStateMu  sync.Mutex
	tokenRefreshMu sync.Mutex

	systemMu          sync.Mutex
	downloadMu        sync.Mutex
	downloads         map[string]*DownloadJob
	downloadResumable map[string]*downloadState
	downloadStateMu   sync.Mutex

	server       *http.Server
	port         int
	url          string
	sessionToken string

	programDir       string
	userDir          string
	configPath       string
	systemConfig     systemConfig
	runtimeDir       string
	authConfigPath   string
	activeConfigPath string
	configDir        string
	configMu         sync.Mutex
	cacheDir         string
	tmpDir           string
	binPath          string
	lockPath         string
	lockFile         *os.File
	stateDir         string
	driveAPIBase     string
	driveUploadBase  string

	shutdownCh     chan struct{}
	shutdownOnce   sync.Once
	cleanupOnce    sync.Once
	shutdownReason string
}

type accountView struct {
	ID           string          `json:"id"`
	Label        string          `json:"label"`
	Persistent   bool            `json:"persistent"`
	ClientID     string          `json:"client_id,omitempty"`
	HasSecret    bool            `json:"has_secret"`
	UsesBuiltin  bool            `json:"uses_builtin"`
	MountState   string          `json:"mount_state"`
	MountMessage string          `json:"mount_message,omitempty"`
	MountPath    string          `json:"mount_path"`
	Upload       *uploadStatus   `json:"upload,omitempty"`
	Resumable    *uploadStatus   `json:"resumable,omitempty"`
	Uploads      []*uploadStatus `json:"uploads,omitempty"`
	Resumables   []*uploadStatus `json:"resumables,omitempty"`
	Sync         *syncStatus     `json:"sync,omitempty"`
	Activity     *mountActivity  `json:"activity,omitempty"`
}

type mountTransfer struct {
	Name    string  `json:"name"`
	Bytes   int64   `json:"bytes"`
	Size    int64   `json:"size"`
	Percent float64 `json:"percent"`
	Speed   string  `json:"speed"`
	ETA     string  `json:"eta"`
}

type mountEvent struct {
	Name     string `json:"name"`
	Status   string `json:"status"`
	Started  string `json:"started"`
	Finished string `json:"finished"`
	Size     int64  `json:"size"`
	Duration string `json:"duration"`
	AvgSpeed string `json:"avg_speed"`
	Message  string `json:"message,omitempty"`
}

type remoteFileMeta struct {
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time"`
}

type remoteChange struct {
	Type    string `json:"type"`
	Path    string `json:"path"`
	OldPath string `json:"old_path,omitempty"`
	Size    int64  `json:"size"`
	Time    string `json:"time"`
}

type syncStatus struct {
	Active    bool           `json:"active"`
	LastCheck string         `json:"last_check"`
	Error     string         `json:"error,omitempty"`
	Changes   []remoteChange `json:"changes"`
}

type mountActivity struct {
	Active         []mountTransfer `json:"active"`
	Recent         []mountEvent    `json:"recent"`
	TotalTransfers int             `json:"total_transfers"`
	Bytes          int64           `json:"bytes"`
	TotalBytes     int64           `json:"total_bytes"`
	Speed          string          `json:"speed"`
	ETA            string          `json:"eta"`
}

type statusResponse struct {
	State                     appState         `json:"state"`
	Message                   string           `json:"message"`
	Accounts                  []accountView    `json:"accounts"`
	VaultExists               bool             `json:"vault_exists"`
	VaultUnlocked             bool             `json:"vault_unlocked"`
	PendingSave               bool             `json:"pending_save"`
	PendingLabel              string           `json:"pending_label,omitempty"`
	AuthURL                   string           `json:"auth_url,omitempty"`
	MountBase                 string           `json:"mount_base"`
	Proxy                     string           `json:"proxy"`
	ProxyOK                   bool             `json:"proxy_ok"`
	CacheFree                 string           `json:"cache_free"`
	HomeFree                  string           `json:"home_free"`
	GlobalClientID            string           `json:"global_client_id,omitempty"`
	GlobalClientSecretSet     bool             `json:"global_client_secret_set"`
	SystemProxy               string           `json:"system_proxy"`
	SystemListenAddr          string           `json:"system_listen_addr"`
	SystemRclonePath          string           `json:"system_rclone_path"`
	SystemMountPath           string           `json:"system_mount_path"`
	SystemUploadConcurrency   int              `json:"system_upload_concurrency"`
	SystemDownloadConcurrency int              `json:"system_download_concurrency"`
	ShowThumbnails            bool             `json:"show_thumbnails"`
	ConfigPath                string           `json:"config_path"`
	UserDir                   string           `json:"user_dir"`
	RcloneVersion             string           `json:"rclone_version"`
	Downloads                 []downloadStatus `json:"downloads,omitempty"`
	DownloadResumables        []downloadStatus `json:"download_resumables,omitempty"`
	Logs                      []string         `json:"logs"`
}

type passwordRequest struct {
	Password string `json:"password"`
	Confirm  string `json:"confirm"`
}

type addAccountRequest struct {
	Label        string `json:"label"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

type accountIDRequest struct {
	AccountID string `json:"account_id"`
	JobID     string `json:"job_id"`
}

type reauthRequest struct {
	AccountID    string `json:"account_id"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	UseGlobal    bool   `json:"use_global"`
}

type renameRequest struct {
	AccountID string `json:"account_id"`
	Label     string `json:"label"`
}

type globalClientRequest struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Password     string `json:"password"`
	Confirm      string `json:"confirm"`
	Clear        bool   `json:"clear"`
}

type saveDecisionRequest struct {
	Save     bool   `json:"save"`
	Password string `json:"password"`
	Confirm  string `json:"confirm"`
}

type uploadStartRequest struct {
	AccountID string `json:"account_id"`
	LocalPath string `json:"local_path"`
	RemoteDir string `json:"remote_dir"`
	Overwrite bool   `json:"overwrite"`
}

func main() {
	rclonePath := flag.String("rclone", "", "覆盖配置中的 rclone 路径")
	proxy := flag.String("proxy", "", "覆盖配置中的 SOCKS5 代理（留空直连）")
	mountPath := flag.String("mount", "", "覆盖配置中的挂载根目录")
	addr := flag.String("addr", "", "覆盖配置中的监听地址（只允许 127.0.0.1）")
	noOpen := flag.Bool("no-open", false, "不自动打开浏览器")
	flag.Parse()

	log.SetFlags(log.LstdFlags)

	programDir, err := resolveProgramDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
	configPath := filepath.Join(programDir, configFileName)
	if _, statErr := os.Stat(configPath); os.IsNotExist(statErr) {
		if saveErr := saveSystemConfig(configPath, defaultSystemConfig()); saveErr != nil {
			log.Printf("无法创建默认配置文件 %s: %v", configPath, saveErr)
		}
	}
	cfg, err := loadSystemConfig(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
	if *rclonePath != "" {
		cfg.RclonePath = *rclonePath
	}
	if *proxy != "" {
		cfg.Proxy = *proxy
	}
	if *mountPath != "" {
		cfg.MountPath = *mountPath
	}
	if *addr != "" {
		cfg.ListenAddr = *addr
	}
	app, err := newApp(programDir, configPath, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
	defer app.cleanup()

	if err := app.startServer(app.systemConfig.ListenAddr); err != nil {
		app.cleanup()
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("配置文件: %s\n", app.configPath)
	fmt.Printf("用户数据: %s\n", app.userDir)
	if !*noOpen {
		go openBrowser(app.url)
	}
	sigCh := make(chan os.Signal, 1)
	signal.Ignore(syscall.SIGHUP)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("收到退出信号 %v", sig)
		app.requestShutdown("收到退出信号")
	case <-app.shutdownCh:
	}

	app.cleanup()
	app.shutdownServer()
	fmt.Println("已断开并清理临时数据（加密账号库保留）。")
}

func newApp(programDir, configPath string, cfg systemConfig) (*App, error) {
	programDir = filepath.Clean(programDir)
	userDir := resolveUserDir(programDir)
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		return nil, fmt.Errorf("无法创建用户数据目录: %w", err)
	}
	_ = os.Chmod(userDir, 0o700)
	migrateLegacyData(programDir, userDir)

	var notes []string
	if err := validateListenAddr(cfg.ListenAddr); err != nil {
		notes = append(notes, "监听地址无效，已回退到 127.0.0.1:8099")
		cfg.ListenAddr = defaultSystemConfig().ListenAddr
	}
	if cfg.Proxy != "" {
		if err := validateProxy(cfg.Proxy); err != nil {
			notes = append(notes, "代理配置无效，已按直连启动")
			cfg.Proxy = ""
		}
	}
	mountPath := strings.TrimSpace(cfg.MountPath)
	if mountPath == "" {
		mountPath = defaultMountPath(userDir)
	}
	mountPath, err := resolveMountPath(mountPath)
	if err != nil {
		mountPath = defaultMountPath(userDir)
		if p, e := resolveMountPath(mountPath); e == nil {
			mountPath = p
		}
		notes = append(notes, "挂载目录无效，已回退到用户数据目录下的 mount")
	}

	rcloneSrc := ""
	configuredUsable := false
	if cfg.RclonePath != "" {
		if abs, err := filepath.Abs(cfg.RclonePath); err == nil {
			if info, err := os.Stat(abs); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
				rcloneSrc = abs
				configuredUsable = true
			}
		}
	}
	if rcloneSrc == "" {
		candidates := scanRcloneCandidates(programDir, userDir, "")
		if len(candidates) > 0 {
			rcloneSrc = candidates[0].Path
			if cfg.RclonePath != "" {
				notes = append(notes, "配置的 rclone 路径不可用，已临时使用 "+rcloneSrc+"；请在设置中确认")
			}
		}
	}
	if rcloneSrc == "" {
		notes = append(notes, "未找到 rclone；请在“设置 → 运行环境”里扫描、配置或自动下载")
	} else if configuredUsable {
		// Keep the resolved path in memory so the UI, token refresh and mounts
		// all use exactly the same absolute path.
		cfg.RclonePath = rcloneSrc
	}

	cleanupStale("/dev/shm")
	cleanupStale(os.TempDir())

	lockPath := filepath.Join(userDir, "go-drive.lock")
	lockFile, err := acquireLock(lockPath)
	if err != nil {
		return nil, err
	}

	// Runtime is one fixed directory. The lock guarantees only one panel uses
	// it; leftovers from a previous run are removed here.
	runtimeDir := filepath.Join(userDir, "runtime")
	_ = os.RemoveAll(runtimeDir)
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		releaseLock(lockFile)
		return nil, fmt.Errorf("无法创建运行时目录: %w", err)
	}
	_ = os.Chmod(runtimeDir, 0o700)

	success := false
	defer func() {
		if !success {
			os.RemoveAll(runtimeDir)
			releaseLock(lockFile)
		}
	}()

	authConfigPath := filepath.Join(runtimeDir, "auth.conf")
	activeConfigPath := filepath.Join(runtimeDir, "active.conf")
	configDir := filepath.Join(runtimeDir, "configs")
	cacheDir := filepath.Join(runtimeDir, "cache")
	tmpDir := filepath.Join(runtimeDir, "tmp")
	for _, d := range []string{
		configDir,
		cacheDir,
		tmpDir,
		filepath.Join(runtimeDir, ".config"),
		filepath.Join(runtimeDir, ".cache"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("无法创建运行时子目录: %w", err)
		}
	}

	// Use the configured/downloaded rclone directly. Copying it into a random
	// runtime directory caused stale-path failures and duplicated binaries.
	binPath := ""
	rcloneVersion := "未配置"
	if rcloneSrc != "" {
		abs, err := filepath.Abs(rcloneSrc)
		if err != nil {
			notes = append(notes, "rclone 路径无效: "+err.Error())
		} else if info, err := os.Stat(abs); err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			notes = append(notes, "rclone 路径不可用，请在设置中重新扫描/配置")
		} else {
			binPath = abs
			rcloneVersion = detectVersion(binPath)
		}
	}

	stateDir := filepath.Join(userDir, "uploads")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("无法创建上传状态目录: %w", err)
	}
	_ = os.Chmod(stateDir, 0o700)
	if err := os.MkdirAll(filepath.Join(userDir, "downloads"), 0o700); err != nil {
		return nil, fmt.Errorf("无法创建下载目录: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(userDir, "bin"), 0o700); err != nil {
		return nil, fmt.Errorf("无法创建工具目录: %w", err)
	}
	// Older versions stored plaintext states directly under stateDir.
	if entries, err := os.ReadDir(stateDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
				_ = os.Remove(filepath.Join(stateDir, entry.Name()))
			}
		}
	}

	vault := NewVault(filepath.Join(userDir, "accounts.enc"))
	state := stateIdle
	statusMsg := "尚未设置加密账号库，可以添加 Google 账号。"
	if vault.Exists {
		state = stateLocked
		statusMsg = "输入加密密码解锁账号库。"
	}
	if len(notes) > 0 {
		statusMsg = strings.Join(notes, "；") + "。" + statusMsg
	}

	app := &App{
		state:             state,
		statusMsg:         statusMsg,
		vault:             vault,
		mounts:            make(map[string]*accountMount),
		uploads:           make(map[string]*UploadJob),
		resumables:        make(map[string]*uploadState),
		downloads:         make(map[string]*DownloadJob),
		downloadResumable: make(map[string]*downloadState),
		mountPath:         mountPath,
		proxy:             cfg.Proxy,
		proxyOK:           false,
		maxUploads:        cfg.UploadConcurrency,
		maxDownloads:      cfg.DownloadConcurrency,
		rcloneVersion:     rcloneVersion,
		programDir:        programDir,
		userDir:           userDir,
		configPath:        configPath,
		systemConfig:      cfg,
		runtimeDir:        runtimeDir,
		authConfigPath:    authConfigPath,
		activeConfigPath:  activeConfigPath,
		configDir:         configDir,
		cacheDir:          cacheDir,
		tmpDir:            tmpDir,
		binPath:           binPath,
		lockPath:          lockPath,
		lockFile:          lockFile,
		stateDir:          stateDir,
		driveAPIBase:      "https://www.googleapis.com/drive/v3",
		driveUploadBase:   "https://www.googleapis.com/upload/drive/v3",
		shutdownCh:        make(chan struct{}),
	}
	app.sessionToken, err = randomHex(sessionTokenBytes)
	if err != nil {
		return nil, fmt.Errorf("无法生成会话令牌: %w", err)
	}
	if err := app.checkProxy(); err != nil {
		app.statusMsg = err.Error() + "（请在设置中配置 SOCKS5 代理，或留空直连）"
	}
	success = true
	return app, nil
}

type rcloneCandidate struct {
	Path    string `json:"path"`
	Version string `json:"version"`
}

func scanRcloneCandidates(programDir, userDir, configured string) []rcloneCandidate {
	var paths []string
	if configured != "" {
		paths = append(paths, configured)
	}
	paths = append(paths, filepath.Join(programDir, "rclone"), filepath.Join(userDir, "bin", "rclone"))
	if p, err := exec.LookPath("rclone"); err == nil {
		paths = append(paths, p)
	}
	paths = append(paths, "/usr/local/bin/rclone", "/usr/bin/rclone")
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".local", "bin", "rclone"))
	}
	seen := make(map[string]bool)
	var out []rcloneCandidate
	for _, raw := range paths {
		if raw == "" {
			continue
		}
		abs, err := filepath.Abs(raw)
		if err != nil || seen[abs] {
			continue
		}
		seen[abs] = true
		info, err := os.Stat(abs)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			continue
		}
		out = append(out, rcloneCandidate{Path: abs, Version: detectVersion(abs)})
	}
	return out
}

func migrateLegacyData(programDir, userDir string) {
	if os.Getenv("GO_DRIVE_NO_MIGRATE") == "1" {
		return
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return
	}
	oldBase := filepath.Join(configDir, "gdrive-panel")
	newVault := filepath.Join(userDir, "accounts.enc")
	if _, err := os.Stat(newVault); err == nil {
		if !legacyPanelRunning() {
			_ = os.RemoveAll(oldBase)
		}
		return
	}
	oldVault := filepath.Join(oldBase, "accounts.enc")
	if _, err := os.Stat(oldVault); err != nil {
		return
	}
	ok := true
	if err := copyFile(oldVault, newVault, 0o600); err != nil {
		log.Printf("迁移旧账号库失败: %v", err)
		ok = false
	}
	if ok {
		if err := copyDir(filepath.Join(oldBase, "uploads"), filepath.Join(userDir, "uploads")); err != nil {
			log.Printf("迁移旧上传状态失败: %v", err)
			ok = false
		}
	}
	if ok {
		if err := copyDir(filepath.Join(oldBase, "downloads"), filepath.Join(userDir, "downloads")); err != nil {
			log.Printf("迁移旧下载状态失败: %v", err)
			ok = false
		}
	}
	if ok {
		log.Printf("已复制旧数据到 %s", userDir)
		if !legacyPanelRunning() {
			if err := os.RemoveAll(oldBase); err != nil {
				log.Printf("删除旧数据目录失败: %v", err)
			}
		} else {
			log.Printf("旧面板仍在运行，暂不删除旧数据目录 %s", oldBase)
		}
	}
}

func legacyPanelRunning() bool {
	for _, base := range []string{"/dev/shm", os.TempDir()} {
		lockPath := filepath.Join(base, "rclone-web.lock")
		f, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
		if err != nil {
			continue
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			_ = f.Close()
			return true
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		_ = os.Remove(lockPath)
		return false
	}
	return false
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	_ = os.Remove(tmp)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	return os.Rename(tmp, dst)
}

func copyDir(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s 不是目录", src)
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		if entry.IsDir() {
			if err := copyDir(srcPath, dstPath); err != nil {
				return err
			}
			continue
		}
		if err := copyFile(srcPath, dstPath, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) startServer(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("监听地址格式不正确: %w", err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("为安全起见，面板只允许监听 127.0.0.1（当前为 %q）", host)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("无法监听 %s: %w", addr, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		ln.Close()
		return fmt.Errorf("监听地址类型异常")
	}
	a.port = tcpAddr.Port
	a.url = fmt.Sprintf("http://127.0.0.1:%d/?k=%s", a.port, a.sessionToken)
	a.server = &http.Server{
		Handler:           a,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		if err := a.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("HTTP 服务异常退出: %v", err)
			a.requestShutdown("HTTP 服务异常")
		}
	}()

	fmt.Printf("面板地址: %s\n", a.url)
	fmt.Println("提示：该地址含本次会话令牌，请勿分享。")
	fmt.Println("关闭浏览器或终端不会退出面板；挂载、上传和下载会继续运行。需要退出请点“退出面板”或按 Ctrl-C。加密账号库保留在本地。")
	return nil
}

func (a *App) shutdownServer() {
	if a.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = a.server.Shutdown(ctx)
}

func openBrowser(u string) {
	cmd := exec.Command("xdg-open", u)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		log.Printf("无法自动打开浏览器: %v", err)
		return
	}
	go func() { _ = cmd.Wait() }()
}

func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")

	switch {
	case r.URL.Path == "/":
		a.handleIndex(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		a.handleAPI(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	k := r.URL.Query().Get("k")
	if k != "" && tokenEqual(k, a.sessionToken) {
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    a.sessionToken,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
			MaxAge:   12 * 60 * 60,
		})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !a.validSession(r) {
		http.Error(w, "403 Forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", contentSecurityPol)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(indexHTML)
}

func (a *App) validSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return false
	}
	return tokenEqual(c.Value, a.sessionToken)
}

func (a *App) handleAPI(w http.ResponseWriter, r *http.Request) {
	if !a.validSession(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "会话已失效，请重新启动面板"})
		return
	}
	if r.Method == http.MethodPost && !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "跨站请求被拒绝"})
		return
	}

	switch r.URL.Path {
	case "/api/status":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		writeJSON(w, http.StatusOK, a.status())
	case "/api/vault/unlock":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleVaultUnlock(w, r)
	case "/api/vault/reset":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleVaultReset(w, r)
	case "/api/global-client":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleGlobalClient(w, r)
	case "/api/accounts/add":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleAddAccount(w, r)
	case "/api/accounts/reauth":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleReauthorize(w, r)
	case "/api/accounts/rename":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleRenameAccount(w, r)
	case "/api/accounts/delete":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDeleteAccount(w, r)
	case "/api/accounts/save":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleSaveDecision(w, r)
	case "/api/accounts/discard":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDiscardPending(w, r)
	case "/api/accounts/mount":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleMountAccount(w, r)
	case "/api/accounts/mount-all":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleMountAll(w, r)
	case "/api/accounts/unmount":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleUnmountAccount(w, r)
	case "/api/disconnect":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDisconnect(w, r)
	case "/api/shutdown":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.requestShutdown("用户退出")
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case "/api/auth/cancel":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleCancelAuth(w, r)
	case "/api/upload/start":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleUploadStart(w, r)
	case "/api/upload/status":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"uploads": a.uploadSnapshots(), "resumable": a.resumableSnapshots()})
	case "/api/upload/pause":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleUploadPause(w, r)
	case "/api/upload/resume":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleUploadResume(w, r)
	case "/api/upload/cancel":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleUploadCancel(w, r)
	case "/api/pick-file":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handlePickFile(w, r)
	case "/api/open":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleOpen(w, r)
	case "/api/drive/list":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDriveList(w, r)
	case "/api/drive/thumbnail":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		a.handleDriveThumbnail(w, r)
	case "/api/drive/mkdir":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDriveMkdir(w, r)
	case "/api/drive/rename":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDriveRename(w, r)
	case "/api/drive/delete":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDriveDelete(w, r)
	case "/api/drive/download":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDriveDownload(w, r)
	case "/api/drive/download/status":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"downloads": a.downloadSnapshots(), "resumable": a.downloadResumableSnapshots()})
	case "/api/drive/download/pause":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDownloadPause(w, r)
	case "/api/drive/download/resume":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDownloadResume(w, r)
	case "/api/drive/download/cancel":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDownloadCancel(w, r)
	case "/api/drive/download/remove":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDownloadRemove(w, r)
	case "/api/drive/download/open":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleOpenDownloadDir(w, r)
	case "/api/accounts/credentials":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleAccountCredentials(w, r)
	case "/api/system/config":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleSystemConfig(w, r)
	case "/api/system/scan-rclone":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleScanRclone(w, r)
	case "/api/system/download-rclone":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleDownloadRclone(w, r)
	case "/api/settings/global-credentials":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		a.handleGlobalCredentials(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func (a *App) handleVaultUnlock(w http.ResponseWriter, r *http.Request) {
	var req passwordRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Password) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请输入密码"})
		return
	}
	a.mu.Lock()
	if a.state != stateLocked {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前不需要解锁"})
		return
	}
	if a.vault == nil || !a.vault.Exists {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号库不存在"})
		return
	}
	password := []byte(req.Password)
	err := a.vault.Unlock(password)
	zeroBytes(password)
	if err != nil {
		a.statusMsg = "解锁失败：" + err.Error()
		a.mu.Unlock()
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": a.statusMsg})
		return
	}
	zeroBytes(a.stateKey)
	a.stateKey = append([]byte(nil), a.vault.Key...)
	a.accounts = append([]Account(nil), a.vault.Accounts...)
	a.state = stateIdle
	if issue := accountLabelIssue(a.accounts); issue != "" {
		a.statusMsg = issue
	} else {
		a.statusMsg = "账号库已解锁。"
	}
	a.mu.Unlock()
	a.loadResumableUploads()
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleVaultReset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm bool `json:"confirm"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	if a.anyUploadActive() || a.anyDownloadActive() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先取消正在进行的上传或下载"})
		return
	}
	if !req.Confirm {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "需要确认删除账号库"})
		return
	}
	a.mu.Lock()
	if a.state == stateAuth || a.state == stateSavePrompt || a.state == stateStopping {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先完成或取消当前操作"})
		return
	}
	if len(a.mounts) > 0 {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先断开所有挂载"})
		return
	}
	err := a.vault.Reset()
	if err != nil {
		a.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	zeroBytes(a.stateKey)
	a.stateKey = nil
	a.accounts = nil
	a.pending = nil
	a.state = stateIdle
	a.statusMsg = "加密账号库已删除，所有已保存账号都需要重新授权。"
	a.mu.Unlock()
	a.uploadMu.Lock()
	a.uploads = make(map[string]*UploadJob)
	a.uploadMu.Unlock()
	a.removeAllUploadStates()
	a.cleanupMountBaseIfEmpty()
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleAddAccount(w http.ResponseWriter, r *http.Request) {
	var req addAccountRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	label := strings.TrimSpace(req.Label)
	if err := validateAccountLabel(label); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	clientID := strings.TrimSpace(req.ClientID)
	clientSecret := strings.TrimSpace(req.ClientSecret)
	if (clientID == "") != (clientSecret == "") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Client ID 和 Client Secret 需要同时填写或同时留空"})
		return
	}
	if strings.ContainsAny(clientID+clientSecret, "\r\n\x00") || len(clientID) > 300 || len(clientSecret) > 300 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Client ID/Secret 不合法"})
		return
	}

	a.mu.Lock()
	if clientID == "" && clientSecret == "" && a.vault != nil && a.vault.Unlocked && a.vault.DefaultClientID != "" {
		clientID = a.vault.DefaultClientID
		clientSecret = a.vault.DefaultClientSecret
	}
	if a.state != stateIdle && a.state != stateError {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先断开当前连接或完成当前操作"})
		return
	}
	if a.vault.Exists && !a.vault.Unlocked {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先解锁账号库"})
		return
	}
	if a.labelExistsLocked(label, "") {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号名称已存在，请换一个名称"})
		return
	}
	accountID, err := a.newAccountIDLocked()
	if err != nil {
		a.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.authRemount = false
	a.mu.Unlock()

	if err := a.startAuth("new", accountID, label, clientID, clientSecret); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleReauthorize(w http.ResponseWriter, r *http.Request) {
	var req reauthRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	if a.uploadActiveFor(req.AccountID) || a.downloadActiveFor(req.AccountID) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先取消该账号正在进行的上传或下载"})
		return
	}
	a.mu.Lock()
	if a.state != stateIdle && a.state != stateError {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先完成或取消当前操作"})
		return
	}
	account, ok := a.findAccountLocked(req.AccountID)
	a.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}

	clientID := strings.TrimSpace(req.ClientID)
	clientSecret := strings.TrimSpace(req.ClientSecret)
	if req.UseGlobal {
		a.mu.Lock()
		if a.vault == nil || !a.vault.Unlocked || a.vault.DefaultClientID == "" {
			a.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "尚未设置全局 Client ID/Secret"})
			return
		}
		clientID = a.vault.DefaultClientID
		clientSecret = a.vault.DefaultClientSecret
		a.mu.Unlock()
	} else if clientID == "" && clientSecret == "" {
		clientID = account.ClientID
		clientSecret = account.ClientSecret
	} else if (clientID == "") != (clientSecret == "") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Client ID 和 Client Secret 需要同时填写，或同时留空保持当前设置"})
		return
	}
	if strings.ContainsAny(clientID+clientSecret, "\r\n\x00") || len(clientID) > 300 || len(clientSecret) > 300 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Client ID/Secret 不合法"})
		return
	}

	a.mountOpsMu.Lock()
	if a.uploadActiveFor(req.AccountID) || a.downloadActiveFor(req.AccountID) {
		a.mountOpsMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先取消该账号正在进行的上传或下载"})
		return
	}
	wasMounted := false
	if st := a.mountState(req.AccountID); st == mountStateMounted || st == mountStateMounting {
		wasMounted = true
		a.stopMountLocked(req.AccountID)
	}
	a.mountOpsMu.Unlock()

	a.mu.Lock()
	a.authRemount = wasMounted
	a.mu.Unlock()

	if err := a.startAuth("reauth", account.ID, account.Label, clientID, clientSecret); err != nil {
		a.mu.Lock()
		a.authRemount = false
		a.mu.Unlock()
		if wasMounted {
			if mountErr := a.startMount(account); mountErr != nil {
				a.setStatusMessage("重新授权未能启动，恢复挂载也失败: " + mountErr.Error())
			}
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleRenameAccount(w http.ResponseWriter, r *http.Request) {
	var req renameRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	label := strings.TrimSpace(req.Label)
	if err := validateAccountLabel(label); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.mu.Lock()
	if a.state != stateIdle && a.state != stateError {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先完成或取消当前操作"})
		return
	}
	if _, ok := a.mounts[req.AccountID]; ok {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先断开该账号再修改名称"})
		return
	}
	idx := -1
	for i := range a.accounts {
		if a.accounts[i].ID == req.AccountID {
			idx = i
			break
		}
	}
	if idx < 0 {
		a.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if a.labelExistsLocked(label, req.AccountID) {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号名称已存在，请换一个名称"})
		return
	}
	old := a.accounts[idx]
	updated := old
	updated.Label = label
	a.accounts[idx] = updated
	if updated.Persistent {
		vIdx := -1
		for i := range a.vault.Accounts {
			if a.vault.Accounts[i].ID == updated.ID {
				vIdx = i
				break
			}
		}
		if vIdx < 0 {
			a.accounts[idx] = old
			a.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "账号库状态不一致"})
			return
		}
		oldVault := a.vault.Accounts[vIdx]
		a.vault.Accounts[vIdx] = updated
		if err := a.vault.Save(); err != nil {
			a.vault.Accounts[vIdx] = oldVault
			a.accounts[idx] = old
			a.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存账号名称失败: " + err.Error()})
			return
		}
	}
	a.statusMsg = "账号名称已修改。"
	a.mu.Unlock()
	a.uploadMu.Lock()
	var copies []uploadState
	for _, state := range a.resumables {
		if state.AccountID != req.AccountID {
			continue
		}
		state.AccountLabel = label
		state.Updated = time.Now().Format(time.RFC3339)
		copies = append(copies, *state)
	}
	a.uploadMu.Unlock()
	for i := range copies {
		_ = a.saveUploadState(&copies[i])
		a.setResumable(&copies[i])
	}
	a.downloadMu.Lock()
	var downloadCopies []downloadState
	for _, state := range a.downloadResumable {
		if state.AccountID != req.AccountID {
			continue
		}
		state.AccountLabel = label
		state.Updated = time.Now().Format(time.RFC3339)
		downloadCopies = append(downloadCopies, *state)
	}
	a.downloadMu.Unlock()
	for i := range downloadCopies {
		_ = a.saveDownloadState(&downloadCopies[i])
		a.setDownloadResumable(&downloadCopies[i])
	}
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleGlobalClient(w http.ResponseWriter, r *http.Request) {
	var req globalClientRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	clientID := strings.TrimSpace(req.ClientID)
	clientSecret := strings.TrimSpace(req.ClientSecret)

	a.mu.Lock()
	if a.state == stateLocked || a.state == stateStopping {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先解锁账号库"})
		return
	}
	v := a.vault
	if req.Clear {
		if v.Exists {
			if !v.Unlocked {
				a.mu.Unlock()
				writeJSON(w, http.StatusConflict, map[string]string{"error": "账号库尚未解锁"})
				return
			}
			oldID, oldSecret := v.DefaultClientID, v.DefaultClientSecret
			v.DefaultClientID = ""
			v.DefaultClientSecret = ""
			if err := v.Save(); err != nil {
				v.DefaultClientID, v.DefaultClientSecret = oldID, oldSecret
				a.mu.Unlock()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "清除全局 Client 失败: " + err.Error()})
				return
			}
		}
		a.statusMsg = "全局 Client ID/Secret 已清除。"
		a.mu.Unlock()
		writeJSON(w, http.StatusOK, a.status())
		return
	}

	if v.Exists && v.Unlocked {
		if clientID == "" {
			clientID = v.DefaultClientID
		}
		if clientSecret == "" {
			clientSecret = v.DefaultClientSecret
		}
	}
	if clientID == "" || clientSecret == "" {
		a.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "全局 Client ID 和 Client Secret 都需要填写；已有全局设置时可以只填其中一项，另一项会保留"})
		return
	}
	if strings.ContainsAny(clientID+clientSecret, "\r\n\x00") || len(clientID) > 300 || len(clientSecret) > 300 {
		a.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Client ID/Secret 不合法"})
		return
	}

	if v.Exists {
		if !v.Unlocked {
			a.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]string{"error": "账号库尚未解锁"})
			return
		}
		oldID, oldSecret := v.DefaultClientID, v.DefaultClientSecret
		v.DefaultClientID = clientID
		v.DefaultClientSecret = clientSecret
		if err := v.Save(); err != nil {
			v.DefaultClientID, v.DefaultClientSecret = oldID, oldSecret
			a.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存全局 Client 失败: " + err.Error()})
			return
		}
	} else {
		if err := validateNewPassword(req.Password, req.Confirm); err != nil {
			a.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		password := []byte(req.Password)
		err := v.CreateWithClient(password, nil, clientID, clientSecret)
		zeroBytes(password)
		if err != nil {
			a.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "创建加密账号库失败: " + err.Error()})
			return
		}
	}
	a.statusMsg = "全局 Client ID/Secret 已加密保存。新账号默认使用它。"
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.mountOpsMu.Lock()
	if a.uploadActiveFor(req.AccountID) || a.downloadActiveFor(req.AccountID) {
		a.mountOpsMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先取消该账号正在进行的上传或下载"})
		return
	}
	a.mu.Lock()
	if a.state == stateAuth || a.state == stateSavePrompt || a.state == stateStopping {
		a.mu.Unlock()
		a.mountOpsMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先完成或取消当前操作"})
		return
	}
	account, ok := a.findAccountLocked(req.AccountID)
	if !ok {
		a.mu.Unlock()
		a.mountOpsMu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	_, mounted := a.mounts[account.ID]
	a.mu.Unlock()
	if mounted {
		a.mountOpsMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "该账号仍在挂载中，请先断开挂载再删除"})
		return
	}
	a.mountOpsMu.Unlock()

	a.mu.Lock()
	idx := -1
	for i := range a.accounts {
		if a.accounts[i].ID == account.ID {
			idx = i
			break
		}
	}
	if idx < 0 {
		a.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	account = a.accounts[idx]
	if account.Persistent {
		vIdx := -1
		for i := range a.vault.Accounts {
			if a.vault.Accounts[i].ID == account.ID {
				vIdx = i
				break
			}
		}
		if vIdx < 0 {
			a.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "账号库状态不一致"})
			return
		}
		oldVaultAccounts := append([]Account(nil), a.vault.Accounts...)
		a.vault.Accounts = append(a.vault.Accounts[:vIdx], a.vault.Accounts[vIdx+1:]...)
		if len(a.vault.Accounts) == 0 && a.vault.DefaultClientID == "" {
			if err := a.vault.Reset(); err != nil {
				a.vault.Accounts = oldVaultAccounts
				a.mu.Unlock()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
		} else if err := a.vault.Save(); err != nil {
			a.vault.Accounts = oldVaultAccounts
			a.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	a.accounts = append(a.accounts[:idx], a.accounts[idx+1:]...)
	a.statusMsg = "账号已删除。"
	a.mu.Unlock()
	a.uploadMu.Lock()
	for id, job := range a.uploads {
		if job.account.ID == account.ID {
			delete(a.uploads, id)
		}
	}
	for id, state := range a.resumables {
		if state.AccountID == account.ID {
			delete(a.resumables, id)
		}
	}
	a.uploadMu.Unlock()
	a.removeAccountUploads(account.ID)
	a.removeAccountDownloads(account.ID)
	a.downloadMu.Lock()
	for id, job := range a.downloads {
		if job.account.ID == account.ID {
			delete(a.downloads, id)
		}
	}
	for id, state := range a.downloadResumable {
		if state.AccountID == account.ID {
			delete(a.downloadResumable, id)
		}
	}
	a.downloadMu.Unlock()
	a.removeAccountConfig(account.ID)
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleSaveDecision(w http.ResponseWriter, r *http.Request) {
	var req saveDecisionRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.mu.Lock()
	if a.state != stateSavePrompt || a.pending == nil {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前没有待保存的账号"})
		return
	}
	pending := *a.pending
	account := pending.Account
	if err := validateAccountLabel(account.Label); err != nil {
		a.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if a.labelExistsLocked(account.Label, "") {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号名称已存在，请换一个名称后重新授权"})
		return
	}
	if req.Save {
		if a.vault.Exists {
			if !a.vault.Unlocked {
				a.mu.Unlock()
				writeJSON(w, http.StatusConflict, map[string]string{"error": "账号库尚未解锁"})
				return
			}
			oldLen := len(a.vault.Accounts)
			a.vault.Accounts = append(a.vault.Accounts, account)
			if err := a.vault.Save(); err != nil {
				a.vault.Accounts = a.vault.Accounts[:oldLen]
				a.statusMsg = "保存账号失败：" + err.Error()
				a.mu.Unlock()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": a.statusMsg})
				return
			}
			account.Persistent = true
		} else {
			if err := validateNewPassword(req.Password, req.Confirm); err != nil {
				a.mu.Unlock()
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			password := []byte(req.Password)
			err := a.vault.Create(password, []Account{account})
			zeroBytes(password)
			if err != nil {
				a.statusMsg = "创建加密账号库失败：" + err.Error()
				a.mu.Unlock()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": a.statusMsg})
				return
			}
			account.Persistent = true
		}
	}
	a.accounts = append(a.accounts, account)
	a.pending = nil
	a.authToken = nil
	a.state = stateIdle
	a.statusMsg = "账号已添加。"
	a.mu.Unlock()

	if err := a.startMount(account); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleDiscardPending(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if a.state != stateSavePrompt {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前没有待处理账号"})
		return
	}
	a.pending = nil
	a.authToken = nil
	a.state = stateIdle
	a.statusMsg = "已放弃本次授权。"
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleMountAccount(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.mu.Lock()
	if a.state != stateIdle && a.state != stateError {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前无法挂载，请先完成或取消当前操作"})
		return
	}
	account, ok := a.findAccountLocked(req.AccountID)
	a.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if err := a.startMount(account); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleMountAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	a.mu.Lock()
	if a.state != stateIdle && a.state != stateError {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前无法挂载，请先完成或取消当前操作"})
		return
	}
	accounts := append([]Account(nil), a.accounts...)
	a.mu.Unlock()

	started := 0
	var failures []string
	for _, account := range accounts {
		switch a.mountState(account.ID) {
		case mountStateMounting, mountStateMounted, mountStateStopping:
			continue
		}
		if err := a.startMount(account); err != nil {
			failures = append(failures, account.Label+": "+err.Error())
			continue
		}
		started++
	}
	a.mu.Lock()
	if len(accounts) == 0 {
		a.statusMsg = "没有账号可挂载。"
	} else if started == 0 && len(failures) == 0 {
		a.statusMsg = "所有账号都已挂载。"
	} else {
		a.statusMsg = fmt.Sprintf("已开始挂载 %d 个账号。", started)
		if len(failures) > 0 {
			a.statusMsg += " 失败: " + strings.Join(failures, "；")
		}
	}
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleUnmountAccount(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.mountOpsMu.Lock()
	a.mu.Lock()
	if a.state == stateLocked || a.state == stateStopping {
		a.mu.Unlock()
		a.mountOpsMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前无法断开"})
		return
	}
	_, mounted := a.mounts[req.AccountID]
	a.mu.Unlock()
	if !mounted {
		a.mountOpsMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "该账号未挂载"})
		return
	}
	a.stopMountLocked(req.AccountID)
	a.mountOpsMu.Unlock()
	a.setStatusMessage("已断开账号。")
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	st := a.state
	authCancel := a.authCancel
	a.authRemount = false
	if a.state == stateSavePrompt {
		a.pending = nil
		a.authToken = nil
	}
	a.mu.Unlock()
	if st == stateLocked {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先解锁账号库"})
		return
	}
	if authCancel != nil {
		authCancel()
	}
	a.stopAllMounts()
	a.mu.Lock()
	a.state = stateIdle
	a.statusMsg = "已断开所有挂载；上传任务继续运行。"
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleCancelAuth(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if a.state != stateAuth {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前没有待取消的授权"})
		return
	}
	cancel := a.authCancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleOpen(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeOptionalBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	account, err := a.resolveMountedAccount(req.AccountID)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	m := a.mountedMount(account.ID)
	if m == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号尚未挂载"})
		return
	}
	m.mu.Lock()
	mountPath := m.path
	m.mu.Unlock()
	cmd := exec.Command("xdg-open", mountPath)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "无法打开文件管理器: " + err.Error()})
		return
	}
	go func() { _ = cmd.Wait() }()
	writeJSON(w, http.StatusOK, map[string]string{"path": mountPath})
}

func (a *App) status() statusResponse {
	a.mu.Lock()
	accounts := append([]Account(nil), a.accounts...)
	mounts := make(map[string]*accountMount, len(a.mounts))
	for id, m := range a.mounts {
		mounts[id] = m
	}
	st := a.state
	msg := a.statusMsg
	logs := append([]string(nil), a.logs...)
	vaultExists := a.vault != nil && a.vault.Exists
	vaultUnlocked := a.vault != nil && a.vault.Unlocked
	pendingSave := a.state == stateSavePrompt && a.pending != nil
	pendingLabel := ""
	if a.pending != nil {
		pendingLabel = a.pending.Account.Label
	}
	authURL := ""
	if a.state == stateAuth {
		authURL = a.authURL
	}
	globalClientID := ""
	globalSecretSet := false
	if a.vault != nil && a.vault.Unlocked {
		globalClientID = a.vault.DefaultClientID
		globalSecretSet = a.vault.DefaultClientSecret != ""
	}
	base := a.mountPath
	proxy := a.proxy
	proxyOK := a.proxyOK
	rcloneVersion := a.rcloneVersion
	systemCfg := a.systemConfig
	configPath := a.configPath
	userDir := a.userDir
	a.mu.Unlock()

	a.uploadMu.Lock()
	jobs := make([]*UploadJob, 0, len(a.uploads))
	for _, job := range a.uploads {
		jobs = append(jobs, job)
	}
	states := make([]uploadState, 0, len(a.resumables))
	for _, state := range a.resumables {
		states = append(states, *state)
	}
	a.uploadMu.Unlock()

	views := make([]accountView, 0, len(accounts))
	for _, acc := range accounts {
		mountPath := ""
		if validateAccountLabel(acc.Label) == nil {
			mountPath = accountMountPath(base, acc.Label)
		}
		v := accountView{
			ID:          acc.ID,
			Label:       acc.Label,
			Persistent:  acc.Persistent,
			ClientID:    acc.ClientID,
			HasSecret:   acc.ClientSecret != "",
			UsesBuiltin: acc.ClientID == "",
			MountState:  string(mountStateIdle),
			MountPath:   mountPath,
		}
		if m := mounts[acc.ID]; m != nil {
			m.mu.Lock()
			v.MountState = string(m.state)
			v.MountMessage = m.message
			v.MountPath = m.path
			m.mu.Unlock()
			v.Sync = a.syncStatusFor(m)
		}
		for _, job := range jobs {
			if job.account.ID != acc.ID {
				continue
			}
			snapshot := job.Snapshot()
			v.Uploads = append(v.Uploads, &snapshot)
		}
		jobIDs := make(map[string]bool, len(v.Uploads))
		for _, snapshot := range v.Uploads {
			jobIDs[snapshot.JobID] = true
		}
		for i := range states {
			state := &states[i]
			if state.AccountID != acc.ID || jobIDs[state.JobID] {
				continue
			}
			snapshot := uploadStatusFromState(state)
			v.Resumables = append(v.Resumables, &snapshot)
		}
		sort.SliceStable(v.Uploads, func(i, j int) bool {
			return v.Uploads[i].Started < v.Uploads[j].Started
		})
		sort.SliceStable(v.Resumables, func(i, j int) bool {
			return v.Resumables[i].Updated < v.Resumables[j].Updated
		})
		if len(v.Uploads) > 0 {
			v.Upload = v.Uploads[0]
		}
		if len(v.Resumables) > 0 {
			v.Resumable = v.Resumables[0]
		}
		views = append(views, v)
	}

	var wg sync.WaitGroup
	for i := range views {
		m := mounts[views[i].ID]
		if m == nil {
			continue
		}
		wg.Add(1)
		go func(i int, m *accountMount) {
			defer wg.Done()
			views[i].Activity = a.mountActivityFor(m)
		}(i, m)
	}
	wg.Wait()

	downloads := a.downloadSnapshots()
	downloadIDs := make(map[string]bool, len(downloads))
	for i := range downloads {
		downloadIDs[downloads[i].JobID] = true
	}
	downloadResumables := make([]downloadStatus, 0)
	for _, snapshot := range a.downloadResumableSnapshots() {
		if !downloadIDs[snapshot.JobID] {
			downloadResumables = append(downloadResumables, snapshot)
		}
	}

	return statusResponse{
		State:                     computedState(st, mounts),
		Downloads:                 downloads,
		DownloadResumables:        downloadResumables,
		Message:                   msg,
		Accounts:                  views,
		VaultExists:               vaultExists,
		VaultUnlocked:             vaultUnlocked,
		PendingSave:               pendingSave,
		PendingLabel:              pendingLabel,
		AuthURL:                   authURL,
		MountBase:                 base,
		Proxy:                     proxy,
		ProxyOK:                   proxyOK,
		CacheFree:                 freeSpace(a.cacheDir),
		HomeFree:                  freeSpace(filepath.Dir(base)),
		GlobalClientID:            globalClientID,
		GlobalClientSecretSet:     globalSecretSet,
		SystemProxy:               systemCfg.Proxy,
		SystemListenAddr:          systemCfg.ListenAddr,
		SystemRclonePath:          systemCfg.RclonePath,
		SystemMountPath:           systemCfg.MountPath,
		SystemUploadConcurrency:   a.uploadConcurrency(),
		SystemDownloadConcurrency: a.downloadConcurrency(),
		ShowThumbnails:            systemCfg.ShowThumbnails,
		ConfigPath:                configPath,
		UserDir:                   userDir,
		RcloneVersion:             rcloneVersion,
		Logs:                      logs,
	}
}

func computedState(st appState, mounts map[string]*accountMount) appState {
	switch st {
	case stateLocked, stateAuth, stateSavePrompt, stateStopping, stateError:
		return st
	}
	anyMounting, anyMounted, anyError := false, false, false
	for _, m := range mounts {
		switch m.snapshotState() {
		case mountStateMounting:
			anyMounting = true
		case mountStateMounted:
			anyMounted = true
		case mountStateError:
			anyError = true
		}
	}
	if anyMounting {
		return stateMounting
	}
	if anyMounted {
		return stateMounted
	}
	if anyError {
		return stateError
	}
	return stateIdle
}

func (a *App) newAccountIDLocked() (string, error) {
	for i := 0; i < 20; i++ {
		id, err := randomHex(6)
		if err != nil {
			return "", fmt.Errorf("无法生成账号 ID: %w", err)
		}
		id = "acct_" + id
		used := false
		for _, acc := range a.accounts {
			if acc.ID == id {
				used = true
				break
			}
		}
		if !used {
			return id, nil
		}
	}
	return "", errors.New("无法生成唯一账号 ID")
}

func (a *App) findAccountLocked(id string) (Account, bool) {
	for _, acc := range a.accounts {
		if acc.ID == id {
			return acc, true
		}
	}
	return Account{}, false
}

func (a *App) labelExistsLocked(label, excludeID string) bool {
	for _, acc := range a.accounts {
		if acc.ID != excludeID && acc.Label == label {
			return true
		}
	}
	return false
}

func accountLabelIssue(accounts []Account) string {
	seen := make(map[string]bool, len(accounts))
	var invalid, duplicate []string
	for _, acc := range accounts {
		if err := validateAccountLabel(acc.Label); err != nil {
			invalid = append(invalid, acc.Label)
			continue
		}
		if seen[acc.Label] {
			duplicate = append(duplicate, acc.Label)
			continue
		}
		seen[acc.Label] = true
	}
	var parts []string
	if len(invalid) > 0 {
		parts = append(parts, "名称不合法: "+strings.Join(invalid, "、"))
	}
	if len(duplicate) > 0 {
		parts = append(parts, "名称重复: "+strings.Join(duplicate, "、"))
	}
	if len(parts) == 0 {
		return ""
	}
	return "账号库已解锁，但存在" + strings.Join(parts, "；") + "。请编辑为合法且不重复的名称后再挂载。"
}

func (a *App) mountState(accountID string) mountState {
	a.mu.Lock()
	m := a.mounts[accountID]
	a.mu.Unlock()
	if m == nil {
		return mountStateIdle
	}
	return m.snapshotState()
}

func (a *App) mountedMount(accountID string) *accountMount {
	a.mu.Lock()
	m := a.mounts[accountID]
	a.mu.Unlock()
	if m == nil || m.snapshotState() != mountStateMounted {
		return nil
	}
	return m
}

// resolveMountedAccount accepts an explicit account ID, or picks the only
// mounted account when exactly one is available.
func (a *App) resolveMountedAccount(accountID string) (Account, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if accountID != "" {
		acc, ok := a.findAccountLocked(accountID)
		if !ok {
			return Account{}, errors.New("账号不存在")
		}
		m := a.mounts[accountID]
		if m == nil || m.snapshotState() != mountStateMounted {
			return Account{}, errors.New("账号尚未挂载")
		}
		return acc, nil
	}
	var mounted []Account
	for _, acc := range a.accounts {
		if m := a.mounts[acc.ID]; m != nil && m.snapshotState() == mountStateMounted {
			mounted = append(mounted, acc)
		}
	}
	switch len(mounted) {
	case 0:
		return Account{}, errors.New("请先挂载账号")
	case 1:
		return mounted[0], nil
	default:
		return Account{}, errors.New("有多个账号已挂载，请指定账号")
	}
}

func (a *App) startAuth(kind, accountID, label, clientID, clientSecret string) error {
	a.authStartMu.Lock()
	defer a.authStartMu.Unlock()

	if kind != "new" && kind != "reauth" {
		return errors.New("授权类型无效")
	}
	if err := a.checkProxy(); err != nil {
		a.setError(err.Error())
		return err
	}

	a.mu.Lock()
	switch a.state {
	case stateLocked, stateAuth, stateSavePrompt, stateStopping:
		a.mu.Unlock()
		return errors.New("当前无法开始授权")
	}
	a.state = stateAuth
	a.statusMsg = "正在启动 Google 授权..."
	a.authURL = ""
	a.authToken = nil
	a.authKind = kind
	a.authAccountID = accountID
	a.authLabel = label
	a.authClientID = clientID
	a.authClientSecret = clientSecret
	exited := make(chan struct{})
	a.authExited = exited
	a.authCmd = nil
	a.authCancel = nil
	a.mu.Unlock()

	if err := os.WriteFile(a.authConfigPath, nil, 0o600); err != nil {
		a.setError("无法创建临时授权配置: " + err.Error())
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), authTimeout)
	if a.binPath == "" {
		cancel()
		return errors.New("未配置可用的 rclone；请在设置 → 运行环境中扫描、配置或自动下载")
	}
	authArgs := []string{"--config", a.authConfigPath}
	if a.proxy != "" {
		authArgs = append(authArgs, "--http-proxy", a.proxy)
	}
	authArgs = append(authArgs, "authorize", "drive", "--auth-no-open-browser")
	cmd := exec.CommandContext(ctx, a.binPath, authArgs...)
	cmd.Env = a.childEnv(clientID, clientSecret)
	cmd.Dir = a.runtimeDir
	writer := &lineWriter{fn: a.handleAuthLine}
	cmd.Stdout = writer
	cmd.Stderr = writer

	a.mu.Lock()
	if a.state == stateStopping {
		a.mu.Unlock()
		cancel()
		close(exited)
		return errors.New("面板正在退出")
	}
	a.authCmd = cmd
	a.authCancel = cancel
	if err := cmd.Start(); err != nil {
		a.authCmd = nil
		a.authCancel = nil
		a.authRemount = false
		a.mu.Unlock()
		cancel()
		close(exited)
		a.setError("无法启动 rclone authorize: " + err.Error())
		return err
	}
	a.mu.Unlock()

	go a.waitAuth(ctx, cmd, writer, exited)
	return nil
}

func (a *App) waitAuth(ctx context.Context, cmd *exec.Cmd, writer *lineWriter, exited chan struct{}) {
	err := cmd.Wait()
	writer.Flush()
	close(exited)

	a.mu.Lock()
	token := a.authToken
	kind := a.authKind
	accountID := a.authAccountID
	label := a.authLabel
	clientID := a.authClientID
	clientSecret := a.authClientSecret
	st := a.state
	remount := a.authRemount
	a.authRemount = false
	a.authCmd = nil
	a.authCancel = nil
	a.mu.Unlock()

	if st == stateStopping {
		return
	}
	if token == nil {
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			a.setError("Google 授权超时，请重试")
		case errors.Is(ctx.Err(), context.Canceled):
			a.setState(stateIdle, "已取消授权")
		default:
			msg := "授权未完成"
			if err != nil {
				msg += ": " + err.Error()
			}
			a.setError(msg)
		}
		if remount {
			a.mu.Lock()
			account, ok := a.findAccountLocked(accountID)
			a.mu.Unlock()
			if ok {
				if err := a.startMount(account); err != nil {
					a.setStatusMessage("恢复挂载失败: " + err.Error())
				}
			}
		}
		return
	}

	config, err := buildAccountConfig(accountID, token, clientID, clientSecret)
	if err != nil {
		a.setError("生成账号配置失败: " + err.Error())
		return
	}

	if kind == "reauth" {
		a.mu.Lock()
		idx := -1
		for i := range a.accounts {
			if a.accounts[i].ID == accountID {
				idx = i
				break
			}
		}
		if idx < 0 {
			a.mu.Unlock()
			a.setError("要重新授权的账号已不存在")
			return
		}
		old := a.accounts[idx]
		updated := old
		updated.Config = config
		updated.ClientID = clientID
		updated.ClientSecret = clientSecret
		updated.LastUsed = time.Now().Format(time.RFC3339)
		a.accounts[idx] = updated

		if updated.Persistent {
			vIdx := -1
			for i := range a.vault.Accounts {
				if a.vault.Accounts[i].ID == accountID {
					vIdx = i
					break
				}
			}
			if vIdx < 0 {
				a.accounts[idx] = old
				a.mu.Unlock()
				a.setError("账号库状态不一致")
				return
			}
			oldVault := a.vault.Accounts[vIdx]
			a.vault.Accounts[vIdx] = updated
			if err := a.vault.Save(); err != nil {
				a.vault.Accounts[vIdx] = oldVault
				a.accounts[idx] = old
				a.mu.Unlock()
				a.setError("保存重新授权后的账号失败: " + err.Error())
				return
			}
		}
		a.state = stateIdle
		a.statusMsg = "重新授权成功，正在挂载…"
		a.mu.Unlock()
		if err := a.startMount(updated); err != nil {
			a.setStatusMessage("重新授权成功，但挂载失败: " + err.Error())
		}
		return
	}

	account := Account{
		ID:           accountID,
		Label:        label,
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Config:       config,
		Created:      time.Now().Format(time.RFC3339),
		Persistent:   false,
	}
	a.mu.Lock()
	a.pending = &pendingAccount{Account: account, Existing: false}
	a.state = stateSavePrompt
	a.statusMsg = "授权成功。是否将这个账号保存到本地加密账号库？"
	a.mu.Unlock()
}

func (a *App) handleAuthLine(line string) {
	line = strings.TrimRight(line, "\r")
	if strings.TrimSpace(line) == "" {
		return
	}
	a.addLog(line)

	if m := authURLRe.FindString(line); m != "" {
		a.mu.Lock()
		if a.state == stateAuth {
			a.authURL = m
			a.statusMsg = "等待 Google 授权"
		}
		a.mu.Unlock()
	}

	if strings.Contains(line, `"access_token"`) {
		if obj, ok := parseJSONObject(line); ok {
			if _, ok := obj["access_token"].(string); ok {
				a.mu.Lock()
				a.authToken = obj
				a.statusMsg = "授权成功，正在处理..."
				a.mu.Unlock()
			}
		}
	}
}

func buildAccountConfig(accountID string, token map[string]any, clientID, clientSecret string) (string, error) {
	if accountID == "" || strings.ContainsAny(accountID, "\r\n[]/\\") {
		return "", errors.New("账号 ID 不合法")
	}
	if _, ok := token["access_token"].(string); !ok {
		return "", errors.New("授权结果缺少 access_token")
	}
	tokenBytes, err := json.Marshal(token)
	if err != nil {
		return "", fmt.Errorf("序列化 token 失败: %w", err)
	}
	if strings.ContainsAny(clientID+clientSecret, "\r\n\x00") {
		return "", errors.New("Client ID/Secret 含非法字符")
	}
	var b strings.Builder
	b.WriteString("[")
	b.WriteString(accountID)
	b.WriteString("]\n")
	b.WriteString("type = drive\n")
	b.WriteString("scope = drive\n")
	b.WriteString("token = ")
	b.Write(tokenBytes)
	b.WriteString("\n")
	if clientID != "" {
		b.WriteString("client_id = ")
		b.WriteString(clientID)
		b.WriteString("\n")
		b.WriteString("client_secret = ")
		b.WriteString(clientSecret)
		b.WriteString("\n")
	}
	return b.String(), nil
}

func (a *App) handlePickFile(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "zenity", "--file-selection", "--title=选择要上传的文件")
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "已取消选择"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "无法打开文件选择器: " + err.Error()})
		return
	}
	selected := strings.TrimSpace(string(out))
	if selected == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未选择文件"})
		return
	}
	abs, err := filepath.Abs(selected)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "选择的路径不是普通文件"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": abs, "size": info.Size()})
}

func (a *App) handleUploadStart(w http.ResponseWriter, r *http.Request) {
	var req uploadStartRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	accountID := strings.TrimSpace(req.AccountID)
	a.mu.Lock()
	account, ok := a.findAccountLocked(accountID)
	a.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if a.activeUploadCount() >= a.uploadConcurrency() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("同时最多运行 %d 个上传任务，请等待已有任务完成或暂停", a.uploadConcurrency())})
		return
	}

	localPath := strings.TrimSpace(req.LocalPath)
	if localPath == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请选择本地文件"})
		return
	}
	abs, err := filepath.Abs(localPath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "本地路径无效"})
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无法读取本地文件: " + err.Error()})
		return
	}
	if !info.Mode().IsRegular() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "只能上传普通文件"})
		return
	}
	if info.Size() < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "文件大小异常"})
		return
	}
	base := filepath.Base(abs)
	if base == "." || base == "/" || strings.ContainsAny(base, "\r\n\x00") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "文件名不合法"})
		return
	}
	remoteDir := strings.TrimSpace(req.RemoteDir)
	finalInput := base
	if remoteDir != "" {
		finalInput = remoteDir + "/" + base
	}
	finalPath, err := cleanRemotePath(finalInput)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "云盘路径无效: " + err.Error()})
		return
	}

	job, err := NewUploadJob(a, account, abs, finalPath, req.Overwrite)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	jobID := job.state.JobID
	a.mu.Lock()
	current, stillThere := a.findAccountLocked(account.ID)
	a.mu.Unlock()
	if !stillThere || current.Label != account.Label || current.Config != account.Config {
		job.Cancel()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号已变更，请刷新后重试"})
		return
	}
	a.uploadMu.Lock()
	if a.uploads == nil {
		a.uploads = make(map[string]*UploadJob)
	}
	active := 0
	for _, existing := range a.uploads {
		if existing.IsActive() {
			active++
		}
	}
	if active >= a.uploadConcurrency() {
		a.uploadMu.Unlock()
		job.Cancel()
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("同时最多运行 %d 个上传任务，请等待已有任务完成或暂停", a.uploadConcurrency())})
		return
	}
	for _, existing := range a.uploads {
		if !existing.IsActive() {
			continue
		}
		if existing.state.JobID == jobID || (existing.account.ID == account.ID && existing.state.RemotePath == finalPath) {
			a.uploadMu.Unlock()
			job.Cancel()
			writeJSON(w, http.StatusConflict, map[string]string{"error": "同一账号的相同目标路径已有上传任务在运行"})
			return
		}
	}
	a.uploads[jobID] = job
	a.uploadMu.Unlock()
	a.mu.Lock()
	current, stillThere = a.findAccountLocked(account.ID)
	a.mu.Unlock()
	if !stillThere || current.Label != account.Label || current.Config != account.Config {
		a.uploadMu.Lock()
		delete(a.uploads, jobID)
		a.uploadMu.Unlock()
		job.Cancel()
		a.removeUploadState(account.ID, jobID)
		a.clearResumable(jobID)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号已变更，上传已取消"})
		return
	}
	go job.Run()
	writeJSON(w, http.StatusOK, job.Snapshot())
}

func (a *App) handleUploadPause(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.uploadMu.Lock()
	jobs := make([]*UploadJob, 0, 2)
	if req.JobID != "" {
		if job := a.uploads[req.JobID]; job != nil {
			jobs = append(jobs, job)
		}
	} else if req.AccountID != "" {
		for _, job := range a.uploads {
			if job.account.ID == req.AccountID {
				jobs = append(jobs, job)
			}
		}
	}
	a.uploadMu.Unlock()
	if len(jobs) == 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "没有找到对应的上传任务"})
		return
	}
	paused := 0
	for _, job := range jobs {
		if job.Pause() {
			paused++
		}
	}
	if paused == 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前上传阶段不可暂停"})
		return
	}
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleUploadResume(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	jobID := strings.TrimSpace(req.JobID)
	accountID := strings.TrimSpace(req.AccountID)

	a.uploadMu.Lock()
	job := a.uploads[jobID]
	if jobID == "" && accountID != "" {
		for id, candidate := range a.uploads {
			if candidate.account.ID == accountID && candidate.IsActive() && candidate.Snapshot().Paused {
				jobID = id
				job = candidate
				break
			}
		}
		if jobID == "" {
			for id, state := range a.resumables {
				if state.AccountID == accountID {
					jobID = id
					break
				}
			}
		}
	}
	if job != nil {
		accountID = job.account.ID
	}
	if accountID == "" && jobID != "" {
		if state := a.resumables[jobID]; state != nil {
			accountID = state.AccountID
		}
	}
	a.uploadMu.Unlock()

	if jobID == "" || accountID == "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "没有可恢复的上传"})
		return
	}
	if job != nil && job.IsActive() {
		if !job.Snapshot().Paused {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "该上传正在运行，无需继续"})
			return
		}
		job.Resume()
		writeJSON(w, http.StatusOK, a.status())
		return
	}
	if job != nil {
		a.uploadMu.Lock()
		delete(a.uploads, jobID)
		a.uploadMu.Unlock()
	}
	if a.activeUploadCount() >= a.uploadConcurrency() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("同时最多运行 %d 个上传任务，请等待已有任务完成或暂停", a.uploadConcurrency())})
		return
	}

	state, err := a.loadUploadState(accountID, jobID)
	if err != nil || state == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "没有可恢复的上传"})
		return
	}
	a.mu.Lock()
	account, ok := a.findAccountLocked(accountID)
	a.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	newJob, err := NewUploadJob(a, account, state.LocalPath, state.RemotePath, state.Overwrite)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	newJobID := newJob.state.JobID
	a.uploadMu.Lock()
	active := 0
	for _, existing := range a.uploads {
		if existing.IsActive() {
			active++
		}
	}
	if active >= a.uploadConcurrency() {
		a.uploadMu.Unlock()
		newJob.Cancel()
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("同时最多运行 %d 个上传任务，请等待已有任务完成或暂停", a.uploadConcurrency())})
		return
	}
	for _, existing := range a.uploads {
		if !existing.IsActive() {
			continue
		}
		if existing.state.JobID == newJobID || (existing.account.ID == accountID && existing.state.RemotePath == newJob.state.RemotePath) {
			a.uploadMu.Unlock()
			newJob.Cancel()
			writeJSON(w, http.StatusConflict, map[string]string{"error": "同一账号的相同目标路径已有上传任务在运行"})
			return
		}
	}
	a.uploads[newJobID] = newJob
	a.uploadMu.Unlock()
	a.mu.Lock()
	current, stillThere := a.findAccountLocked(accountID)
	a.mu.Unlock()
	if !stillThere || current.Label != account.Label || current.Config != account.Config {
		a.uploadMu.Lock()
		delete(a.uploads, newJobID)
		a.uploadMu.Unlock()
		newJob.Cancel()
		a.removeUploadState(accountID, newJobID)
		a.clearResumable(newJobID)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号已变更，上传已取消"})
		return
	}
	go newJob.Run()
	writeJSON(w, http.StatusOK, newJob.Snapshot())
}

func (a *App) handleUploadCancel(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeOptionalBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	if req.JobID == "" && req.AccountID == "" {
		a.cancelUploads()
		a.removeAllUploadStates()
		writeJSON(w, http.StatusOK, a.status())
		return
	}
	if req.AccountID != "" && req.JobID == "" {
		a.uploadMu.Lock()
		jobs := make([]*UploadJob, 0, 2)
		for _, job := range a.uploads {
			if job.account.ID == req.AccountID {
				jobs = append(jobs, job)
			}
		}
		a.uploadMu.Unlock()
		for _, job := range jobs {
			if job.IsActive() {
				job.Cancel()
			} else {
				snapshot := job.Snapshot()
				if snapshot.Phase != "done" && snapshot.Phase != "canceled" {
					job.cleanupRemote()
				}
			}
		}
		a.uploadMu.Lock()
		for id, job := range a.uploads {
			if job.account.ID == req.AccountID {
				delete(a.uploads, id)
			}
		}
		for id, state := range a.resumables {
			if state.AccountID == req.AccountID {
				delete(a.resumables, id)
			}
		}
		a.uploadMu.Unlock()
		a.removeAccountUploads(req.AccountID)
		writeJSON(w, http.StatusOK, a.status())
		return
	}

	a.uploadMu.Lock()
	job := a.uploads[req.JobID]
	var state *uploadState
	if job != nil {
		state = job.state
	} else {
		state = a.resumables[req.JobID]
	}
	a.uploadMu.Unlock()
	if job == nil && state == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "没有找到对应的上传任务"})
		return
	}
	accountID := req.AccountID
	if job != nil {
		accountID = job.account.ID
	} else if state != nil {
		accountID = state.AccountID
	}
	if job != nil && job.IsActive() {
		snapshot := job.Snapshot()
		if !uploadPhaseCancelable(snapshot.Phase) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "当前上传阶段正在完成或取消，请稍候"})
			return
		}
		job.Cancel()
		writeJSON(w, http.StatusOK, a.status())
		return
	}
	if job != nil {
		snapshot := job.Snapshot()
		if snapshot.Phase != "done" && snapshot.Phase != "canceled" {
			job.cleanupRemote()
		}
		a.uploadMu.Lock()
		delete(a.uploads, req.JobID)
		a.uploadMu.Unlock()
	} else {
		a.cleanupResumableRemote(accountID, req.JobID)
	}
	a.removeUploadState(accountID, req.JobID)
	a.clearResumable(req.JobID)
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) uploadActiveFor(accountID string) bool {
	a.uploadMu.Lock()
	defer a.uploadMu.Unlock()
	for _, job := range a.uploads {
		if job.account.ID == accountID && job.IsActive() {
			return true
		}
	}
	return false
}

func (a *App) anyUploadActive() bool {
	return a.activeUploadCount() > 0
}

func (a *App) activeUploadCount() int {
	a.uploadMu.Lock()
	defer a.uploadMu.Unlock()
	n := 0
	for _, job := range a.uploads {
		if job.IsActive() {
			n++
		}
	}
	return n
}

func (a *App) uploadSnapshotFor(accountID string) *uploadStatus {
	a.uploadMu.Lock()
	var job *UploadJob
	for _, candidate := range a.uploads {
		if candidate.account.ID == accountID {
			job = candidate
			break
		}
	}
	a.uploadMu.Unlock()
	if job == nil {
		return nil
	}
	s := job.Snapshot()
	return &s
}

func (a *App) uploadSnapshotByID(jobID string) *uploadStatus {
	a.uploadMu.Lock()
	job := a.uploads[jobID]
	a.uploadMu.Unlock()
	if job == nil {
		return nil
	}
	s := job.Snapshot()
	return &s
}

func (a *App) uploadSnapshots() []uploadStatus {
	a.uploadMu.Lock()
	jobs := make([]*UploadJob, 0, len(a.uploads))
	for _, job := range a.uploads {
		jobs = append(jobs, job)
	}
	a.uploadMu.Unlock()
	out := make([]uploadStatus, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, job.Snapshot())
	}
	return out
}

func (a *App) cancelUploads() {
	a.uploadMu.Lock()
	jobs := make([]*UploadJob, 0, len(a.uploads))
	for _, job := range a.uploads {
		if job.IsActive() {
			jobs = append(jobs, job)
		}
	}
	a.uploadMu.Unlock()
	for _, job := range jobs {
		job.Cancel()
	}
}

func (a *App) interruptUploads() {
	a.uploadMu.Lock()
	jobs := make([]*UploadJob, 0, len(a.uploads))
	for _, job := range a.uploads {
		if job.IsActive() {
			jobs = append(jobs, job)
		}
	}
	a.uploadMu.Unlock()
	for _, job := range jobs {
		job.Interrupt()
	}
}

func (a *App) runRcloneContext(ctx context.Context, configPath string, args ...string) error {
	cmd := a.rcloneCommand(ctx, configPath, args...)
	cmd.Stdout = io.Discard
	var stderr limitedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%v: %s", err, stderr.String())
	}
	return nil
}

func (a *App) runRcloneOutput(ctx context.Context, configPath string, args ...string) (string, error) {
	cmd := a.rcloneCommand(ctx, configPath, args...)
	var stdout bytes.Buffer
	var stderr limitedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, stderr.String())
	}
	return stdout.String(), nil
}

func (a *App) rcloneCommand(ctx context.Context, configPath string, args ...string) *exec.Cmd {
	if configPath == "" {
		configPath = a.activeConfigPath
	}
	full := []string{
		"--config", configPath,
		"--log-level", "ERROR",
		"--stats", "0",
	}
	if a.proxy != "" {
		full = append(full, "--http-proxy", a.proxy)
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, a.binPath, full...)
	cmd.Env = a.childEnv("", "")
	cmd.Dir = a.runtimeDir
	return cmd
}

func (a *App) requestShutdown(reason string) {
	a.shutdownOnce.Do(func() {
		a.mu.Lock()
		a.shutdownReason = reason
		a.state = stateStopping
		a.statusMsg = "正在断开并清理临时数据..."
		a.mu.Unlock()
		close(a.shutdownCh)
	})
}

func (a *App) cleanup() {
	a.cleanupOnce.Do(func() {
		a.mu.Lock()
		a.state = stateStopping
		authCancel := a.authCancel
		authExited := a.authExited
		baseCreated := a.mountBaseCreated
		mountPath := a.mountPath
		runtimeDir := a.runtimeDir
		lockFile := a.lockFile
		a.lockFile = nil
		vault := a.vault
		a.mu.Unlock()

		a.interruptUploads()
		a.interruptDownloads()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && (a.anyUploadActive() || a.anyDownloadActive()) {
			time.Sleep(50 * time.Millisecond)
		}
		a.mu.Lock()
		zeroBytes(a.stateKey)
		a.stateKey = nil
		a.mu.Unlock()
		if authCancel != nil {
			authCancel()
		}
		if authExited != nil {
			select {
			case <-authExited:
			case <-time.After(5 * time.Second):
			}
		}
		a.stopAllMounts()
		if baseCreated {
			if err := os.Remove(mountPath); err != nil && !os.IsNotExist(err) {
				log.Printf("挂载根目录未能删除（可能非空）: %v", err)
			}
		}
		if runtimeDir != "" {
			if err := os.RemoveAll(runtimeDir); err != nil {
				log.Printf("清理运行时目录失败: %v", err)
			}
		}
		if vault != nil {
			zeroBytes(vault.Key)
			vault.Key = nil
		}
		if lockFile != nil {
			releaseLock(lockFile)
		}
	})
}

func (a *App) setState(st appState, msg string) {
	a.mu.Lock()
	a.state = st
	a.statusMsg = msg
	a.mu.Unlock()
}

func (a *App) setError(msg string) {
	a.setState(stateError, msg)
}

func (a *App) addLog(line string) {
	line = strings.TrimSpace(redact(line))
	if line == "" {
		return
	}
	if len(line) > maxLogLine {
		line = line[:maxLogLine] + "…"
	}
	a.mu.Lock()
	a.logs = append(a.logs, line)
	if len(a.logs) > maxLogLines {
		a.logs = a.logs[len(a.logs)-maxLogLines:]
	}
	a.mu.Unlock()
}

func (a *App) childEnv(clientID, clientSecret string) []string {
	env := make([]string, 0, len(os.Environ())+10)
	for _, kv := range os.Environ() {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if strings.HasPrefix(key, "RCLONE_") {
			continue
		}
		switch key {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
			"http_proxy", "https_proxy", "all_proxy", "no_proxy":
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+a.runtimeDir,
		"XDG_CONFIG_HOME="+filepath.Join(a.runtimeDir, ".config"),
		"XDG_CACHE_HOME="+filepath.Join(a.runtimeDir, ".cache"),
		"TMPDIR="+a.tmpDir,
		"PATH=/usr/local/bin:/usr/bin:/bin",
	)
	if clientID != "" {
		env = append(env,
			"RCLONE_DRIVE_CLIENT_ID="+clientID,
			"RCLONE_DRIVE_CLIENT_SECRET="+clientSecret,
		)
	}
	return env
}

func (a *App) checkProxy() error {
	if strings.TrimSpace(a.proxy) == "" {
		a.mu.Lock()
		a.proxyOK = true
		a.mu.Unlock()
		return nil
	}
	u, err := url.Parse(a.proxy)
	if err != nil {
		a.mu.Lock()
		a.proxyOK = false
		a.mu.Unlock()
		return fmt.Errorf("代理地址无效: %w", err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		a.mu.Lock()
		a.proxyOK = false
		a.mu.Unlock()
		return fmt.Errorf("SOCKS5 代理 %s 不可达: %w", u.Host, err)
	}
	_ = conn.Close()
	a.mu.Lock()
	a.proxyOK = true
	a.mu.Unlock()
	return nil
}

func validateProxy(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("代理地址无效: %w", err)
	}
	if u.Scheme != "socks5" && u.Scheme != "socks5h" {
		return fmt.Errorf("代理协议必须是 socks5:// 或 socks5h://，当前为 %q", u.Scheme)
	}
	if u.User != nil {
		return errors.New("当前只支持无认证的 SOCKS5 代理")
	}
	if u.Host == "" {
		return errors.New("代理地址缺少主机和端口")
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		return fmt.Errorf("代理地址必须包含端口: %w", err)
	}
	if host == "" {
		return errors.New("代理主机为空")
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("代理端口无效: %q", port)
	}
	if u.Path != "" && u.Path != "/" {
		return errors.New("代理地址不应包含路径")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("代理地址不应包含查询参数或片段")
	}
	return nil
}

func validateNewPassword(password, confirm string) error {
	if len(password) < 8 {
		return errors.New("密码至少需要 8 个字符")
	}
	if len(password) > 256 {
		return errors.New("密码过长")
	}
	if strings.ContainsRune(password, 0) {
		return errors.New("密码不能包含 NUL 字符")
	}
	if password != confirm {
		return errors.New("两次输入的密码不一致")
	}
	return nil
}

func acquireLock(lockPath string) (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("无法创建面板锁文件: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("另一个面板正在运行（%s）", lockPath)
	}
	return f, nil
}

func releaseLock(f *os.File) {
	if f == nil {
		return
	}
	name := f.Name()
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
	_ = os.Remove(name)
}

func cleanupStale(base string) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "rclone-web-") {
			continue
		}
		p := filepath.Join(base, e.Name())
		fi, err := e.Info()
		if err != nil || !ownedByUID(fi, os.Getuid()) {
			continue
		}
		pid := readOwnerPID(p)
		if pid > 0 && processAlive(pid) {
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			log.Printf("清理旧临时目录 %s 失败: %v", p, err)
		}
	}
}

func readOwnerPID(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, ".owner"))
	if err != nil {
		return 0
	}
	var o ownerInfo
	if err := json.Unmarshal(b, &o); err != nil {
		return 0
	}
	return o.PID
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func ownedByUID(fi os.FileInfo, uid int) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

func detectVersion(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return "rclone（版本未知）"
	}
	line := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if line == "" {
		return "rclone（版本未知）"
	}
	return line
}

func resolveMountPath(raw string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法获取用户主目录: %w", err)
	}
	if raw == "~" {
		raw = home
	} else if strings.HasPrefix(raw, "~/") {
		raw = filepath.Join(home, raw[2:])
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("解析挂载目录失败: %w", err)
	}
	abs = filepath.Clean(abs)
	if abs == "/" {
		return "", errors.New("不能挂载到根目录 /")
	}
	return abs, nil
}

func isMountpoint(p string) bool {
	cmd := exec.Command("mountpoint", "-q", p)
	return cmd.Run() == nil
}

func freeSpace(p string) string {
	var st syscall.Statfs_t
	if err := syscall.Statfs(p, &st); err != nil {
		return ""
	}
	return humanBytes(uint64(st.Bavail) * uint64(st.Bsize))
}

func humanBytes(n uint64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	div := uint64(1024)
	for i := 0; i < len(units); i++ {
		if n/div < 1024 || i == len(units)-1 {
			return fmt.Sprintf("%.1f %s", float64(n)/float64(div), units[i])
		}
		div *= 1024
	}
	return fmt.Sprintf("%d B", n)
}

func cleanRemotePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("请填写云盘路径")
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if strings.ContainsRune(p, 0) {
		return "", errors.New("路径含非法字符")
	}
	for _, r := range p {
		if r < 0x20 {
			return "", errors.New("路径含控制字符")
		}
	}
	p = path.Clean("/" + p)
	p = strings.TrimPrefix(p, "/")
	if p == "" || p == "." {
		return "", errors.New("路径无效")
	}
	if len(p) > 1024 {
		return "", errors.New("路径过长")
	}
	return p, nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func tokenEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func isHex64(s string) bool {
	return len(s) == 64 && isHex(s)
}

func isHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func parseJSONObject(line string) (map[string]any, bool) {
	start := strings.IndexByte(line, '{')
	end := strings.LastIndexByte(line, '}')
	if start < 0 || end <= start {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(line[start:end+1]), &obj); err != nil {
		return nil, false
	}
	return obj, true
}

func isQuotaError(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "ratelimitexceeded") ||
		strings.Contains(low, "quota exceeded") ||
		strings.Contains(low, "quotaexceeded") ||
		(strings.Contains(low, "403") && strings.Contains(low, "drive.googleapis.com"))
}

func redact(s string) string {
	s = tokenJSONRe.ReplaceAllString(s, `"$1":"<已隐藏>"`)
	s = bearerRe.ReplaceAllString(s, "Bearer <已隐藏>")
	s = secretEqRe.ReplaceAllString(s, "$1=<已隐藏>")
	return s
}

func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func decodeOptionalBody(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

type lineWriter struct {
	mu  sync.Mutex
	buf []byte
	fn  func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := string(w.buf[:i])
		w.buf = w.buf[i+1:]
		if w.fn != nil {
			w.fn(line)
		}
	}
	if len(w.buf) > 1<<20 {
		if w.fn != nil {
			w.fn(string(w.buf))
		}
		w.buf = nil
	}
	return len(p), nil
}

func (w *lineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		if w.fn != nil {
			w.fn(string(w.buf))
		}
		w.buf = nil
	}
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > maxRcloneErrBytes {
		b.buf = b.buf[len(b.buf)-maxRcloneErrBytes:]
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return redact(string(b.buf))
}
