package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	configFileName     = "go-drive.json"
	userDirName        = "go-drive-user"
	defaultConcurrency = 3
	maxConcurrency     = 10
)

type systemConfig struct {
	Proxy               string `json:"proxy"`
	ListenAddr          string `json:"listen_addr"`
	RclonePath          string `json:"rclone_path"`
	MountPath           string `json:"mount_path"`
	UploadConcurrency   int    `json:"upload_concurrency"`
	DownloadConcurrency int    `json:"download_concurrency"`
	ShowThumbnails      bool   `json:"show_thumbnails"`
}

func defaultSystemConfig() systemConfig {
	return systemConfig{
		ListenAddr:          "127.0.0.1:8099",
		UploadConcurrency:   defaultConcurrency,
		DownloadConcurrency: defaultConcurrency,
		ShowThumbnails:      true,
	}
}

func normalizeSystemConfig(cfg systemConfig) systemConfig {
	if cfg.UploadConcurrency == 0 {
		cfg.UploadConcurrency = defaultConcurrency
	}
	if cfg.DownloadConcurrency == 0 {
		cfg.DownloadConcurrency = defaultConcurrency
	}
	return cfg
}

func resolveProgramDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("GO_DRIVE_HOME")); override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", fmt.Errorf("解析 GO_DRIVE_HOME 失败: %w", err)
		}
		return filepath.Clean(abs), nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("无法确定程序目录: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Dir(exe), nil
}

func loadSystemConfig(path string) (systemConfig, error) {
	cfg := defaultSystemConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("无法读取配置文件 %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("配置文件格式错误 %s: %w", path, err)
	}
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = defaultSystemConfig().ListenAddr
	}
	cfg = normalizeSystemConfig(cfg)
	if cfg.RclonePath != "" {
		if abs, err := filepath.Abs(cfg.RclonePath); err == nil {
			cfg.RclonePath = abs
		}
	}
	return cfg, validateSystemConfig(cfg)
}

func saveSystemConfig(path string, cfg systemConfig) error {
	cfg = normalizeSystemConfig(cfg)
	if err := validateSystemConfig(cfg); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("无法写入配置文件: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("写入配置文件失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("同步配置文件失败: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("关闭配置文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("保存配置文件失败: %w", err)
	}
	return nil
}

func validateSystemConfig(cfg systemConfig) error {
	if cfg.Proxy != "" {
		if err := validateProxy(cfg.Proxy); err != nil {
			return err
		}
	}
	if err := validateListenAddr(cfg.ListenAddr); err != nil {
		return err
	}
	if cfg.UploadConcurrency < 1 || cfg.UploadConcurrency > maxConcurrency {
		return fmt.Errorf("上传并发必须在 1 到 %d 之间", maxConcurrency)
	}
	if cfg.DownloadConcurrency < 1 || cfg.DownloadConcurrency > maxConcurrency {
		return fmt.Errorf("下载并发必须在 1 到 %d 之间", maxConcurrency)
	}
	if cfg.RclonePath != "" {
		abs, err := filepath.Abs(cfg.RclonePath)
		if err != nil {
			return fmt.Errorf("rclone 路径无效: %w", err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return fmt.Errorf("rclone 路径不可访问: %w", err)
		}
		if !info.Mode().IsRegular() {
			return errors.New("rclone 路径不是普通文件")
		}
		if info.Mode()&0o111 == 0 {
			return errors.New("rclone 文件没有执行权限")
		}
	}
	if cfg.MountPath != "" {
		abs, err := filepath.Abs(cfg.MountPath)
		if err != nil {
			return fmt.Errorf("挂载路径无效: %w", err)
		}
		if filepath.Clean(abs) == "/" {
			return errors.New("不能挂载到根目录 /")
		}
	}
	return nil
}

func validateListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("监听地址格式不正确: %w", err)
	}
	if host != "127.0.0.1" {
		return errors.New("监听地址只允许 127.0.0.1")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("监听端口不合法")
	}
	return nil
}

func resolveUserDir(programDir string) string {
	return filepath.Join(programDir, userDirName)
}

func defaultMountPath(userDir string) string {
	return filepath.Join(userDir, "mount")
}
