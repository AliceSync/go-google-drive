package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateListenAddr(t *testing.T) {
	valid := []string{"127.0.0.1:8099", "127.0.0.1:1", "127.0.0.1:65535"}
	for _, addr := range valid {
		if err := validateListenAddr(addr); err != nil {
			t.Errorf("validateListenAddr(%q) error: %v", addr, err)
		}
	}
	invalid := []string{"", "0.0.0.0:8099", "192.168.1.2:8099", "127.0.0.1", "127.0.0.1:0", "127.0.0.1:70000"}
	for _, addr := range invalid {
		if err := validateListenAddr(addr); err == nil {
			t.Errorf("validateListenAddr(%q) expected error", addr)
		}
	}
}

func TestSystemConfigSaveLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, configFileName)
	cfg := systemConfig{
		Proxy:      "socks5://127.0.0.1:8090",
		ListenAddr: "127.0.0.1:8100",
		MountPath:  filepath.Join(dir, "mount"),
	}
	if err := saveSystemConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadSystemConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Proxy != cfg.Proxy || loaded.ListenAddr != cfg.ListenAddr || loaded.MountPath != cfg.MountPath {
		t.Fatalf("loaded config mismatch: %+v", loaded)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestSystemConfigEmptyProxyAllowed(t *testing.T) {
	cfg := systemConfig{
		ListenAddr:          "127.0.0.1:8099",
		UploadConcurrency:   defaultConcurrency,
		DownloadConcurrency: defaultConcurrency,
	}
	if err := validateSystemConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestSystemConfigHandler(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, configFileName)
	app := &App{
		configPath:   path,
		systemConfig: defaultSystemConfig(),
		mounts:       make(map[string]*accountMount),
	}
	code, out := apiPostJSON(t, app.handleSystemConfig, "/api/system/config", map[string]any{
		"proxy":       "socks5://127.0.0.1:8090",
		"listen_addr": "127.0.0.1:8100",
		"rclone_path": "",
		"mount_path":  "",
	})
	if code != http.StatusOK {
		t.Fatalf("system config status=%d out=%v", code, out)
	}
	loaded, err := loadSystemConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ListenAddr != "127.0.0.1:8100" || loaded.Proxy != "socks5://127.0.0.1:8090" {
		t.Fatalf("config not saved: %+v", loaded)
	}
}

func TestSystemConfigImmediateWithoutMounts(t *testing.T) {
	dir := t.TempDir()
	app := &App{
		configPath: filepath.Join(dir, configFileName),
		systemConfig: systemConfig{
			Proxy:      "socks5://127.0.0.1:8090",
			ListenAddr: "127.0.0.1:8099",
		},
		mounts:    make(map[string]*accountMount),
		mountPath: filepath.Join(dir, "mount"),
		userDir:   filepath.Join(dir, userDirName),
	}
	code, out := apiPostJSON(t, app.handleSystemConfig, "/api/system/config", map[string]any{
		"proxy":       "",
		"listen_addr": "127.0.0.1:8099",
		"rclone_path": "",
		"mount_path":  "",
	})
	if code != http.StatusOK {
		t.Fatalf("system config status=%d out=%v", code, out)
	}
	msg, _ := out["message"].(string)
	if !strings.Contains(msg, "立即生效") || !strings.Contains(msg, "代理") {
		t.Fatalf("message should report immediate proxy change, got %q", msg)
	}
	if app.proxy != "" {
		t.Fatalf("proxy was not applied immediately: %q", app.proxy)
	}

	code, out = apiPostJSON(t, app.handleSystemConfig, "/api/system/config", map[string]any{
		"proxy":       "",
		"listen_addr": "127.0.0.1:8100",
		"rclone_path": "",
		"mount_path":  "",
	})
	if code != http.StatusOK {
		t.Fatalf("system config status=%d out=%v", code, out)
	}
	msg, _ = out["message"].(string)
	if !strings.Contains(msg, "重启后生效") || !strings.Contains(msg, "监听地址") {
		t.Fatalf("message should report listen restart, got %q", msg)
	}
}

func TestSystemConfigConcurrency(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, configFileName)
	cfg := defaultSystemConfig()
	cfg.UploadConcurrency = 5
	cfg.DownloadConcurrency = 4
	if err := saveSystemConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadSystemConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.UploadConcurrency != 5 || loaded.DownloadConcurrency != 4 {
		t.Fatalf("concurrency not saved: %+v", loaded)
	}
	bad := cfg
	bad.UploadConcurrency = maxConcurrency + 1
	if err := validateSystemConfig(bad); err == nil {
		t.Fatal("expected out-of-range upload concurrency to be rejected")
	}
}

func TestSystemConfigConcurrencyImmediate(t *testing.T) {
	dir := t.TempDir()
	app := &App{
		configPath:   filepath.Join(dir, configFileName),
		systemConfig: defaultSystemConfig(),
		mounts:       make(map[string]*accountMount),
		mountPath:    filepath.Join(dir, "mount"),
		userDir:      filepath.Join(dir, userDirName),
	}
	code, out := apiPostJSON(t, app.handleSystemConfig, "/api/system/config", map[string]any{
		"proxy":                "",
		"listen_addr":          "127.0.0.1:8099",
		"rclone_path":          "",
		"mount_path":           "",
		"upload_concurrency":   5,
		"download_concurrency": 4,
	})
	if code != http.StatusOK {
		t.Fatalf("status=%d out=%v", code, out)
	}
	if app.maxUploads != 5 || app.maxDownloads != 4 {
		t.Fatalf("concurrency not applied: upload=%d download=%d", app.maxUploads, app.maxDownloads)
	}
	msg, _ := out["message"].(string)
	if !strings.Contains(msg, "上传并发") || !strings.Contains(msg, "下载并发") {
		t.Fatalf("message missing concurrency: %q", msg)
	}
}

func TestSystemConfigThumbnailToggle(t *testing.T) {
	dir := t.TempDir()
	app := &App{
		configPath:   filepath.Join(dir, configFileName),
		systemConfig: defaultSystemConfig(),
		mounts:       make(map[string]*accountMount),
		mountPath:    filepath.Join(dir, "mount"),
		userDir:      filepath.Join(dir, userDirName),
	}
	code, out := apiPostJSON(t, app.handleSystemConfig, "/api/system/config", map[string]any{
		"proxy":                "",
		"listen_addr":          "127.0.0.1:8099",
		"rclone_path":          "",
		"mount_path":           "",
		"upload_concurrency":   3,
		"download_concurrency": 3,
		"show_thumbnails":      false,
	})
	if code != http.StatusOK {
		t.Fatalf("status=%d out=%v", code, out)
	}
	if app.systemConfig.ShowThumbnails {
		t.Fatal("show_thumbnails was not disabled")
	}
	msg, _ := out["message"].(string)
	if !strings.Contains(msg, "缩略图") {
		t.Fatalf("message missing thumbnail toggle: %q", msg)
	}
}
