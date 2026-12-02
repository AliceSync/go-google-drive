package main

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func downloadLatestRclone(ctx context.Context, proxy, binDir string) (string, string, error) {
	if runtime.GOOS != "linux" {
		return "", "", fmt.Errorf("自动下载目前只支持 Linux（当前 %s）", runtime.GOOS)
	}
	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		return "", "", fmt.Errorf("自动下载暂不支持架构 %s", arch)
	}
	client, err := newDriveHTTPClient(proxy)
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/rclone/rclone/releases/latest", nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "go-drive-panel")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("访问 GitHub 失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return "", "", fmt.Errorf("GitHub API 返回 %s", resp.Status)
	}
	var release struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&release); err != nil {
		_ = resp.Body.Close()
		return "", "", fmt.Errorf("解析 GitHub Release 失败: %w", err)
	}
	_ = resp.Body.Close()
	if release.TagName == "" {
		return "", "", fmt.Errorf("GitHub Release 缺少版本号")
	}
	zipName := fmt.Sprintf("rclone-%s-linux-%s.zip", release.TagName, arch)
	var zipURL, sumsURL string
	for _, asset := range release.Assets {
		switch asset.Name {
		case zipName:
			zipURL = asset.BrowserDownloadURL
		case "SHA256SUMS":
			sumsURL = asset.BrowserDownloadURL
		}
	}
	if zipURL == "" {
		return "", "", fmt.Errorf("Release %s 中没有找到 %s", release.TagName, zipName)
	}
	if sumsURL == "" {
		return "", "", fmt.Errorf("Release %s 中没有找到 SHA256SUMS", release.TagName)
	}

	sumsReq, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return "", "", err
	}
	sumsReq.Header.Set("User-Agent", "go-drive-panel")
	sumsResp, err := client.Do(sumsReq)
	if err != nil {
		return "", "", fmt.Errorf("下载 SHA256SUMS 失败: %w", err)
	}
	if sumsResp.StatusCode != http.StatusOK {
		defer sumsResp.Body.Close()
		return "", "", fmt.Errorf("下载 SHA256SUMS 返回 %s", sumsResp.Status)
	}
	sumsData, err := io.ReadAll(io.LimitReader(sumsResp.Body, 2<<20))
	_ = sumsResp.Body.Close()
	if err != nil {
		return "", "", fmt.Errorf("读取 SHA256SUMS 失败: %w", err)
	}
	wantHash := ""
	for _, line := range strings.Split(string(sumsData), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == zipName {
			wantHash = strings.ToLower(fields[0])
			break
		}
	}
	if !isHex64(wantHash) {
		return "", "", fmt.Errorf("SHA256SUMS 中没有找到 %s 的有效校验值", zipName)
	}

	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return "", "", fmt.Errorf("无法创建工具目录: %w", err)
	}
	_ = os.Chmod(binDir, 0o700)
	zipFile, err := os.CreateTemp(binDir, ".rclone-*.zip")
	if err != nil {
		return "", "", fmt.Errorf("无法创建下载临时文件: %w", err)
	}
	zipPath := zipFile.Name()
	defer os.Remove(zipPath)
	zipReq, err := http.NewRequestWithContext(ctx, http.MethodGet, zipURL, nil)
	if err != nil {
		_ = zipFile.Close()
		return "", "", err
	}
	zipReq.Header.Set("User-Agent", "go-drive-panel")
	zipResp, err := client.Do(zipReq)
	if err != nil {
		_ = zipFile.Close()
		return "", "", fmt.Errorf("下载 rclone 压缩包失败: %w", err)
	}
	if zipResp.StatusCode != http.StatusOK {
		_ = zipFile.Close()
		_ = zipResp.Body.Close()
		return "", "", fmt.Errorf("下载 rclone 压缩包返回 %s", zipResp.Status)
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(zipFile, h), zipResp.Body)
	_ = zipResp.Body.Close()
	closeErr := zipFile.Close()
	if copyErr != nil {
		return "", "", fmt.Errorf("写入 rclone 压缩包失败: %w", copyErr)
	}
	if closeErr != nil {
		return "", "", fmt.Errorf("关闭 rclone 压缩包失败: %w", closeErr)
	}
	gotHash := hex.EncodeToString(h.Sum(nil))
	if !tokenEqual(gotHash, wantHash) {
		return "", "", fmt.Errorf("rclone 压缩包 SHA-256 校验失败（实际 %s，期望 %s）", gotHash, wantHash)
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", "", fmt.Errorf("打开 rclone 压缩包失败: %w", err)
	}
	defer zr.Close()
	dst := filepath.Join(binDir, "rclone")
	tmp := dst + ".tmp"
	_ = os.Remove(tmp)
	found := false
	for _, file := range zr.File {
		if file.FileInfo().IsDir() || filepath.Base(file.Name) != "rclone" {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return "", "", fmt.Errorf("读取 rclone 二进制失败: %w", err)
		}
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
		if err != nil {
			_ = rc.Close()
			return "", "", fmt.Errorf("无法写入 rclone: %w", err)
		}
		_, copyErr = io.Copy(out, rc)
		_ = rc.Close()
		closeErr = out.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			return "", "", fmt.Errorf("解压 rclone 失败: %w", copyErr)
		}
		if closeErr != nil {
			_ = os.Remove(tmp)
			return "", "", fmt.Errorf("关闭 rclone 失败: %w", closeErr)
		}
		if err := os.Chmod(tmp, 0o700); err != nil {
			_ = os.Remove(tmp)
			return "", "", err
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			return "", "", fmt.Errorf("保存 rclone 失败: %w", err)
		}
		found = true
		break
	}
	if !found {
		return "", "", fmt.Errorf("压缩包中没有找到 rclone 二进制")
	}
	return dst, detectVersion(dst), nil
}
