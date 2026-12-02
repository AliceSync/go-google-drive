package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

type systemConfigRequest struct {
	Proxy               string `json:"proxy"`
	ListenAddr          string `json:"listen_addr"`
	RclonePath          string `json:"rclone_path"`
	MountPath           string `json:"mount_path"`
	UploadConcurrency   int    `json:"upload_concurrency"`
	DownloadConcurrency int    `json:"download_concurrency"`
	ShowThumbnails      *bool  `json:"show_thumbnails"`
}

type systemDownloadRequest struct {
	Proxy string `json:"proxy"`
}

func (a *App) handleSystemConfig(w http.ResponseWriter, r *http.Request) {
	var req systemConfigRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	cfg := systemConfig{
		Proxy:               strings.TrimSpace(req.Proxy),
		ListenAddr:          strings.TrimSpace(req.ListenAddr),
		RclonePath:          strings.TrimSpace(req.RclonePath),
		MountPath:           strings.TrimSpace(req.MountPath),
		UploadConcurrency:   req.UploadConcurrency,
		DownloadConcurrency: req.DownloadConcurrency,
		ShowThumbnails:      true,
	}
	if req.ShowThumbnails != nil {
		cfg.ShowThumbnails = *req.ShowThumbnails
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = defaultSystemConfig().ListenAddr
	}
	cfg = normalizeSystemConfig(cfg)
	if cfg.RclonePath != "" {
		// Store an absolute path so the saved config, the UI and the process
		// that executes rclone all refer to exactly the same file.
		if abs, err := filepath.Abs(cfg.RclonePath); err == nil {
			cfg.RclonePath = abs
		}
	}
	if err := validateSystemConfig(cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// Serialise system-config writes with rclone downloads so one request
	// cannot overwrite the other's freshly saved path.
	a.systemMu.Lock()
	defer a.systemMu.Unlock()

	a.mountOpsMu.Lock()
	a.mu.Lock()
	oldCfg := a.systemConfig
	if req.ShowThumbnails == nil {
		cfg.ShowThumbnails = oldCfg.ShowThumbnails
	}
	mountsActive := len(a.mounts) > 0
	if mountsActive && cfg.MountPath != oldCfg.MountPath {
		a.mu.Unlock()
		a.mountOpsMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "有账号正在挂载，不能修改挂载根目录；请先断开所有挂载"})
		return
	}
	a.mu.Unlock()
	// Keep mountOpsMu until the new config is applied, so a mount cannot start
	// halfway through a mount-root change.
	if err := saveSystemConfig(a.configPath, cfg); err != nil {
		a.mountOpsMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存系统配置失败: " + err.Error()})
		return
	}

	immediate := make([]string, 0, 3)
	restart := make([]string, 0, 3)
	a.mu.Lock()
	a.systemConfig = cfg
	if cfg.ListenAddr != oldCfg.ListenAddr {
		// Rebinding a listening socket requires a process restart.
		restart = append(restart, "监听地址")
	}
	if cfg.Proxy != oldCfg.Proxy {
		a.proxy = cfg.Proxy
		immediate = append(immediate, "代理")
	}
	if cfg.UploadConcurrency != oldCfg.UploadConcurrency {
		a.maxUploads = cfg.UploadConcurrency
		immediate = append(immediate, "上传并发")
	}
	if cfg.DownloadConcurrency != oldCfg.DownloadConcurrency {
		a.maxDownloads = cfg.DownloadConcurrency
		immediate = append(immediate, "下载并发")
	}
	if cfg.ShowThumbnails != oldCfg.ShowThumbnails {
		immediate = append(immediate, "缩略图")
	}
	if cfg.RclonePath != oldCfg.RclonePath {
		if cfg.RclonePath == "" {
			// "Leave empty to auto-scan" must also work when saving at runtime,
			// not only on the next process start.
			if candidates := scanRcloneCandidates(a.programDir, a.userDir, ""); len(candidates) > 0 {
				a.binPath = candidates[0].Path
				a.rcloneVersion = candidates[0].Version
			} else {
				a.binPath = ""
				a.rcloneVersion = "未配置"
			}
		} else {
			a.binPath = cfg.RclonePath
			a.rcloneVersion = detectVersion(cfg.RclonePath)
		}
		immediate = append(immediate, "rclone")
	}
	if cfg.MountPath != oldCfg.MountPath {
		mp := cfg.MountPath
		if mp == "" {
			mp = defaultMountPath(a.userDir)
		}
		if resolved, err := resolveMountPath(mp); err == nil {
			a.mountPath = resolved
			immediate = append(immediate, "挂载目录")
		} else {
			restart = append(restart, "挂载目录")
		}
	}
	a.mu.Unlock()
	a.mountOpsMu.Unlock()

	if cfg.Proxy != oldCfg.Proxy {
		if err := a.checkProxy(); err != nil {
			a.mu.Lock()
			a.statusMsg = "系统配置已保存并立即生效，但代理检测失败: " + err.Error()
			a.mu.Unlock()
			writeJSON(w, http.StatusOK, a.status())
			return
		}
	}

	a.mu.Lock()
	switch {
	case len(immediate) > 0 && len(restart) > 0:
		a.statusMsg = "系统配置已保存。已立即生效：" + strings.Join(immediate, "、") + "；重启后生效：" + strings.Join(restart, "、") + "。"
	case len(immediate) > 0:
		a.statusMsg = "系统配置已保存并立即生效：" + strings.Join(immediate, "、") + "。"
	case len(restart) > 0:
		a.statusMsg = "系统配置已保存；重启后生效：" + strings.Join(restart, "、") + "。"
	default:
		a.statusMsg = "系统配置已保存。"
	}
	if mountsActive && (cfg.Proxy != oldCfg.Proxy || cfg.RclonePath != oldCfg.RclonePath) {
		a.statusMsg += "已运行的挂载保持原连接和原 rclone 进程，重新挂载后使用新配置。"
	}
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleScanRclone(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	programDir := a.programDir
	userDir := a.userDir
	configured := a.systemConfig.RclonePath
	a.mu.Unlock()
	candidates := scanRcloneCandidates(programDir, userDir, configured)
	writeJSON(w, http.StatusOK, map[string]any{"candidates": candidates})
}

func (a *App) handleDownloadRclone(w http.ResponseWriter, r *http.Request) {
	var req systemDownloadRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.systemMu.Lock()
	defer a.systemMu.Unlock()
	a.mu.Lock()
	proxy := strings.TrimSpace(req.Proxy)
	if proxy == "" {
		proxy = a.systemConfig.Proxy
	}
	userDir := a.userDir
	a.mu.Unlock()
	if proxy != "" {
		if err := validateProxy(proxy); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	path, version, err := downloadLatestRclone(ctx, proxy, filepath.Join(userDir, "bin"))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "下载 rclone 失败: " + err.Error()})
		return
	}
	a.mu.Lock()
	cfg := normalizeSystemConfig(a.systemConfig)
	cfg.RclonePath = path
	a.mu.Unlock()
	if err := saveSystemConfig(a.configPath, cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "rclone 已下载，但保存配置失败: " + err.Error()})
		return
	}
	a.mu.Lock()
	a.systemConfig = cfg
	a.binPath = path
	a.rcloneVersion = version
	mountsActive := len(a.mounts) > 0
	msg := fmt.Sprintf("已下载 %s 到 %s，并立即生效。", version, path)
	if mountsActive {
		msg += "已运行的挂载保持原 rclone 进程，重新挂载后使用新版本。"
	}
	a.statusMsg = msg
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": path, "version": version,
		"immediate": true, "message": msg,
	})
}
