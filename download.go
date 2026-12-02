package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	downloadBufferSize   = 256 << 10
	downloadSaveInterval = 4 << 20
	downloadRetryWindow  = 30 * time.Minute
)

func (a *App) downloadConcurrency() int {
	if a.maxDownloads > 0 {
		return a.maxDownloads
	}
	return defaultConcurrency
}

type downloadStatus struct {
	JobID        string  `json:"job_id"`
	AccountID    string  `json:"account_id"`
	AccountLabel string  `json:"account_label"`
	FileID       string  `json:"file_id"`
	FileName     string  `json:"file_name"`
	LocalPath    string  `json:"local_path"`
	TempPath     string  `json:"temp_path,omitempty"`
	Active       bool    `json:"active"`
	Paused       bool    `json:"paused"`
	Resumable    bool    `json:"resumable"`
	Phase        string  `json:"phase"`
	Percent      float64 `json:"percent"`
	Bytes        int64   `json:"bytes"`
	Total        int64   `json:"total"`
	Speed        string  `json:"speed"`
	ETA          string  `json:"eta"`
	SpeedBps     int64   `json:"speed_bps"`
	ETASeconds   int64   `json:"eta_seconds"`
	Message      string  `json:"message"`
	Error        string  `json:"error,omitempty"`
	RemoteMD5    string  `json:"remote_md5,omitempty"`
	LocalMD5     string  `json:"local_md5,omitempty"`
	RetryCount   int     `json:"retry_count"`
	LastError    string  `json:"last_error,omitempty"`
	Started      string  `json:"started"`
	Finished     string  `json:"finished,omitempty"`
	Updated      string  `json:"updated,omitempty"`
	LastActivity string  `json:"last_activity,omitempty"`
}

type DownloadJob struct {
	app     *App
	account Account
	state   *downloadState
	client  *driveClient

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}

	mu              sync.Mutex
	active          bool
	paused          bool
	cancelRequested bool
	interrupted     bool
	resumable       bool
	phase           string
	message         string
	errMsg          string
	bytes           int64
	total           int64
	percent         float64
	speed           string
	eta             string
	speedBps        float64
	etaSeconds      int64
	lastBytes       int64
	lastTime        time.Time
	lastSaved       int64
	retryCount      int
	lastError       string
	started         time.Time
	finished        time.Time
	lastActivity    time.Time
	retryDeadline   time.Time
	backoff         time.Duration
}

type downloadStartRequest struct {
	AccountID string `json:"account_id"`
	FileID    string `json:"file_id"`
	LocalDir  string `json:"local_dir"`
	Overwrite bool   `json:"overwrite"`
}

func expandHome(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return path
}

func safeDownloadFileName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.NewReplacer("/", "_", "\\", "_", "\r", "_", "\n", "_", "\x00", "_").Replace(name)
	if name == "" || name == "." || name == ".." {
		return "_"
	}
	return name
}

func NewDownloadJob(a *App, account Account, file *driveFile, localDir string, overwrite bool) (*DownloadJob, error) {
	if file == nil {
		return nil, errors.New("云端文件信息为空")
	}
	if file.MimeType == "application/vnd.google-apps.folder" {
		return nil, errors.New("不能下载目录")
	}
	if strings.HasPrefix(file.MimeType, "application/vnd.google-apps.") {
		return nil, errors.New("Google 原生文档不支持直接下载，请使用导出功能")
	}
	if file.ShortcutDetails != nil {
		return nil, errors.New("快捷方式暂不支持下载")
	}
	total := file.sizeInt()
	if total <= 0 {
		return nil, errors.New("文件大小未知或为空，无法下载")
	}
	if strings.TrimSpace(localDir) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("无法确定下载目录: %w", err)
		}
		localDir = filepath.Join(home, "Downloads")
	}
	localDir = expandHome(strings.TrimSpace(localDir))
	absDir, err := filepath.Abs(localDir)
	if err != nil {
		return nil, fmt.Errorf("下载目录无效: %w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("无法访问下载目录: %w", err)
		}
		if err := os.MkdirAll(absDir, 0o700); err != nil {
			return nil, fmt.Errorf("无法创建下载目录: %w", err)
		}
	} else if !info.IsDir() {
		return nil, errors.New("下载目标不是目录")
	}
	fileName := safeDownloadFileName(file.Name)
	if fileName == "" {
		return nil, errors.New("云端文件名为空")
	}
	finalPath := filepath.Join(absDir, fileName)
	if info, err := os.Stat(finalPath); err == nil {
		if info.IsDir() {
			return nil, errors.New("本地已存在同名目录")
		}
		if !overwrite {
			return nil, fmt.Errorf("本地文件已存在：%s（如需覆盖请勾选允许覆盖）", finalPath)
		}
	}
	jobID := downloadJobID(account.ID, file.ID, finalPath)
	state, err := a.loadDownloadState(account.ID, jobID)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if state != nil {
		if state.FileID != file.ID || state.LocalPath != finalPath {
			return nil, errors.New("下载状态与当前文件不匹配")
		}
		if state.Total != total {
			return nil, errors.New("云端文件大小已变化，无法继续上次下载")
		}
		if state.RemoteMD5 != "" && file.MD5 != "" && !strings.EqualFold(state.RemoteMD5, file.MD5) {
			return nil, errors.New("云端文件内容已变化，无法继续上次下载")
		}
		state.Overwrite = overwrite
		state.AccountLabel = account.Label
		if state.RemoteMD5 == "" {
			state.RemoteMD5 = file.MD5
		}
	} else {
		state = &downloadState{
			Version:      downloadStateVersion,
			JobID:        jobID,
			AccountID:    account.ID,
			AccountLabel: account.Label,
			FileID:       file.ID,
			FileName:     fileName,
			LocalPath:    finalPath,
			TempPath:     filepath.Join(absDir, ".gdrive-download-"+jobID+".part"),
			Total:        total,
			Offset:       0,
			RemoteMD5:    file.MD5,
			Overwrite:    overwrite,
			Created:      time.Now().Format(time.RFC3339),
		}
	}
	if err := a.saveDownloadState(state); err != nil {
		return nil, err
	}
	a.setDownloadResumable(state)

	ctx, cancel := context.WithCancel(context.Background())
	job := &DownloadJob{
		app:          a,
		account:      account,
		state:        state,
		ctx:          ctx,
		cancel:       cancel,
		wake:         make(chan struct{}, 1),
		active:       true,
		phase:        "starting",
		message:      "准备下载…",
		bytes:        state.Offset,
		total:        state.Total,
		lastSaved:    state.Offset,
		started:      time.Now(),
		lastActivity: time.Now(),
		backoff:      time.Second,
	}
	if state.Total > 0 {
		job.percent = float64(state.Offset) / float64(state.Total) * 100
	}
	return job, nil
}

func (j *DownloadJob) Snapshot() downloadStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := downloadStatus{
		JobID:        j.state.JobID,
		AccountID:    j.account.ID,
		AccountLabel: j.account.Label,
		FileID:       j.state.FileID,
		FileName:     j.state.FileName,
		LocalPath:    j.state.LocalPath,
		TempPath:     j.state.TempPath,
		Active:       j.active,
		Paused:       j.paused,
		Resumable:    j.resumable,
		Phase:        j.phase,
		Percent:      j.percent,
		Bytes:        j.bytes,
		Total:        j.total,
		Speed:        j.speed,
		ETA:          j.eta,
		SpeedBps:     int64(j.speedBps),
		ETASeconds:   j.etaSeconds,
		Message:      j.message,
		Error:        j.errMsg,
		RemoteMD5:    j.state.RemoteMD5,
		LocalMD5:     j.state.LocalMD5,
		RetryCount:   j.retryCount,
		LastError:    j.lastError,
		Started:      j.started.Format(time.RFC3339),
		LastActivity: j.lastActivity.Format(time.RFC3339),
	}
	if !j.finished.IsZero() {
		s.Finished = j.finished.Format(time.RFC3339)
	}
	s.Updated = j.state.Updated
	return s
}

func (j *DownloadJob) IsActive() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.active
}

func downloadPhasePausable(phase string) bool {
	switch phase {
	case "starting", "connecting", "downloading", "waiting_network", "retrying":
		return true
	default:
		return false
	}
}

func downloadPhaseCancelable(phase string) bool {
	return phase != "verifying" && phase != "finalizing" && phase != "canceling"
}

func (j *DownloadJob) Pause() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.active || j.paused || !downloadPhasePausable(j.phase) {
		return false
	}
	j.paused = true
	j.phase = "paused"
	j.message = "已暂停，断点已保存。"
	j.speed = "—"
	j.eta = "—"
	j.etaSeconds = 0
	j.lastActivity = time.Now()
	return true
}

func (j *DownloadJob) Resume() {
	j.mu.Lock()
	if !j.active || !j.paused {
		j.mu.Unlock()
		return
	}
	j.paused = false
	j.phase = "downloading"
	j.message = "正在下载…"
	j.speed = ""
	j.eta = ""
	j.etaSeconds = 0
	j.speedBps = 0
	j.lastTime = time.Time{}
	j.lastBytes = j.bytes
	j.lastActivity = time.Now()
	j.mu.Unlock()
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

func (j *DownloadJob) Cancel() {
	j.mu.Lock()
	if !j.active || j.cancelRequested {
		j.mu.Unlock()
		return
	}
	j.cancelRequested = true
	j.phase = "canceling"
	j.message = "正在取消下载…"
	j.mu.Unlock()
	j.cancel()
}

func (j *DownloadJob) Interrupt() {
	j.mu.Lock()
	if !j.active || j.interrupted {
		j.mu.Unlock()
		return
	}
	j.interrupted = true
	j.phase = "interrupting"
	j.message = "正在中断下载…"
	j.mu.Unlock()
	j.cancel()
}

func (j *DownloadJob) setPhase(phase, message string) {
	j.mu.Lock()
	if j.active && !j.paused {
		j.phase = phase
		j.message = message
		j.lastActivity = time.Now()
	}
	j.mu.Unlock()
}

func (j *DownloadJob) setMessage(message string) {
	j.mu.Lock()
	if j.active && !j.paused {
		j.message = message
	}
	j.mu.Unlock()
}

func (j *DownloadJob) updateSpeedLocked(now time.Time) {
	if j.lastTime.IsZero() {
		j.lastTime = now
		j.lastBytes = j.bytes
		return
	}
	if now.Sub(j.lastTime) < 250*time.Millisecond {
		return
	}
	delta := j.bytes - j.lastBytes
	elapsed := now.Sub(j.lastTime).Seconds()
	if elapsed > 0 && delta > 0 {
		instant := float64(delta) / elapsed
		if j.speedBps == 0 {
			j.speedBps = instant
		} else {
			j.speedBps = 0.7*j.speedBps + 0.3*instant
		}
		j.speed = humanBytes(uint64(j.speedBps)) + "/s"
		if j.speedBps > 0 && j.total > j.bytes {
			remaining := float64(j.total-j.bytes) / j.speedBps
			j.eta = formatETA(remaining)
			j.etaSeconds = int64(remaining + 0.5)
		}
	}
	j.lastTime = now
	j.lastBytes = j.bytes
}

func (j *DownloadJob) setProgress(offset int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if offset < 0 {
		offset = 0
	}
	if j.total > 0 && offset > j.total {
		offset = j.total
	}
	j.bytes = offset
	j.state.Offset = offset
	if j.total > 0 {
		j.percent = float64(offset) / float64(j.total) * 100
	}
	now := time.Now()
	j.lastActivity = now
	j.updateSpeedLocked(now)
}

func (j *DownloadJob) saveOffset(offset int64) error {
	j.mu.Lock()
	j.state.Offset = offset
	j.state.Updated = time.Now().Format(time.RFC3339)
	copy := *j.state
	j.mu.Unlock()
	return j.app.saveDownloadState(&copy)
}

func (j *DownloadJob) saveState() error {
	j.mu.Lock()
	j.state.Offset = j.bytes
	j.state.Updated = time.Now().Format(time.RFC3339)
	copy := *j.state
	j.mu.Unlock()
	return j.app.saveDownloadState(&copy)
}

func (j *DownloadJob) Run() {
	defer func() {
		if r := recover(); r != nil {
			j.fail(fmt.Sprintf("下载任务异常: %v", r), false)
		}
		j.finish()
	}()
	j.setPhase("connecting", "连接 Google Drive…")
	client, err := newDriveClient(j.ctx, j.app, j.account)
	if err != nil {
		if j.ctx.Err() != nil {
			j.handleStop()
			return
		}
		j.failUpload(err, "连接 Google Drive 失败")
		return
	}
	j.client = client
	j.setPhase("downloading", "正在下载…")
	if err := j.downloadLoop(); err != nil {
		if j.ctx.Err() != nil {
			j.handleStop()
			return
		}
		j.failUpload(err, "下载失败")
		return
	}
	j.setDone()
}

func (j *DownloadJob) downloadLoop() error {
	f, err := os.OpenFile(j.state.TempPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("无法创建本地临时文件: %w", err)
	}
	defer f.Close()

	offset := j.state.Offset
	total := j.state.Total
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("无法读取临时文件: %w", err)
	}
	if offset == 0 {
		if err := f.Truncate(0); err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
	} else {
		if info.Size() < offset {
			offset = 0
			if err := f.Truncate(0); err != nil {
				return err
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			j.setProgress(0)
		} else {
			if info.Size() > offset {
				if err := f.Truncate(offset); err != nil {
					return err
				}
			}
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				return err
			}
		}
	}
	lastSaved := offset
	buf := make([]byte, downloadBufferSize)
	for {
		if err := j.waitIfPaused(); err != nil {
			return err
		}
		if j.ctx.Err() != nil {
			return j.ctx.Err()
		}
		j.mu.Lock()
		offset = j.state.Offset
		total = j.state.Total
		j.mu.Unlock()
		if offset >= total {
			break
		}
		resp, err := j.client.download(j.ctx, j.state.FileID, offset)
		if err != nil {
			if j.ctx.Err() != nil {
				return j.ctx.Err()
			}
			if err := j.retryWait("连接中断", err); err != nil {
				return err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			de := parseDriveError(resp)
			if isPermanentDriveError(de) {
				return de
			}
			if err := j.retryWait("下载请求失败", de); err != nil {
				return err
			}
			continue
		}
		if resp.StatusCode == http.StatusOK && offset > 0 {
			offset = 0
			lastSaved = 0
			j.setProgress(0)
			if err := f.Truncate(0); err != nil {
				_ = resp.Body.Close()
				return err
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				_ = resp.Body.Close()
				return err
			}
		} else if resp.StatusCode == http.StatusPartialContent {
			start, _, rangeTotal, perr := parseContentRange(resp.Header.Get("Content-Range"))
			if perr != nil {
				_ = resp.Body.Close()
				return perr
			}
			if start != offset {
				if start < offset {
					offset = start
					lastSaved = start
					j.setProgress(start)
					if _, err := f.Seek(start, io.SeekStart); err != nil {
						_ = resp.Body.Close()
						return err
					}
				} else {
					_ = resp.Body.Close()
					return fmt.Errorf("服务器返回的下载范围异常: %d > %d", start, offset)
				}
			}
			if rangeTotal > 0 && rangeTotal != total {
				total = rangeTotal
				j.mu.Lock()
				j.total = total
				j.state.Total = total
				j.mu.Unlock()
			}
		}
		paused := false
		var readErr error
		for {
			if j.isPaused() {
				paused = true
				break
			}
			n, er := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := f.Write(buf[:n]); werr != nil {
					_ = resp.Body.Close()
					return fmt.Errorf("写入本地文件失败: %w", werr)
				}
				offset += int64(n)
				j.setProgress(offset)
				if offset-lastSaved >= downloadSaveInterval {
					if err := j.saveOffset(offset); err != nil {
						_ = resp.Body.Close()
						return err
					}
					lastSaved = offset
				}
			}
			if er == io.EOF {
				break
			}
			if er != nil {
				readErr = er
				break
			}
		}
		_ = resp.Body.Close()
		if paused {
			if err := j.saveOffset(offset); err != nil {
				return err
			}
			continue
		}
		if readErr != nil {
			if j.ctx.Err() != nil {
				return j.ctx.Err()
			}
			if err := j.retryWait("下载连接中断", readErr); err != nil {
				return err
			}
			continue
		}
		if offset < total {
			if err := j.saveOffset(offset); err != nil {
				return err
			}
			if err := j.retryWait("下载未完成", errors.New("连接提前结束")); err != nil {
				return err
			}
			continue
		}
		break
	}
	if err := f.Truncate(total); err != nil {
		return fmt.Errorf("调整本地文件大小失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("同步本地文件失败: %w", err)
	}
	j.setPhase("verifying", "正在校验 MD5…")
	localMD5, err := fileMD5(j.state.TempPath)
	if err != nil {
		return fmt.Errorf("计算本地 MD5 失败: %w", err)
	}
	j.mu.Lock()
	j.state.LocalMD5 = localMD5
	remoteMD5 := j.state.RemoteMD5
	j.mu.Unlock()
	if remoteMD5 != "" && !strings.EqualFold(localMD5, remoteMD5) {
		_ = os.Remove(j.state.TempPath)
		return fmt.Errorf("MD5 不一致：本地 %s，云端 %s。已删除临时文件", localMD5, remoteMD5)
	}
	if info, err := os.Stat(j.state.LocalPath); err == nil {
		if info.IsDir() {
			return errors.New("本地目标路径是目录")
		}
		if !j.state.Overwrite {
			return fmt.Errorf("本地文件已存在：%s", j.state.LocalPath)
		}
		if err := os.Remove(j.state.LocalPath); err != nil {
			return fmt.Errorf("无法覆盖本地文件: %w", err)
		}
	}
	j.setPhase("finalizing", "正在移动到目标位置…")
	if err := os.Rename(j.state.TempPath, j.state.LocalPath); err != nil {
		return fmt.Errorf("移动下载文件失败: %w", err)
	}
	return nil
}

func (j *DownloadJob) retryWait(prefix string, err error) error {
	j.mu.Lock()
	if j.retryDeadline.IsZero() {
		j.retryDeadline = time.Now().Add(downloadRetryWindow)
	}
	if time.Now().After(j.retryDeadline) {
		j.mu.Unlock()
		return errors.New("网络中断超过 30 分钟，已停止重试；可稍后继续")
	}
	j.retryCount++
	retries := j.retryCount
	j.lastError = err.Error()
	backoff := j.backoff
	j.mu.Unlock()
	if isNetworkError(err) {
		j.setPhase("waiting_network", "网络中断，正在重试…")
	} else {
		j.setPhase("retrying", "下载请求失败，正在重试…")
	}
	j.setMessage(fmt.Sprintf("%s，第 %d 次重试，%s 后重试：%v", prefix, retries, backoff, err))
	if err := j.sleepContext(backoff); err != nil {
		return err
	}
	j.mu.Lock()
	if j.backoff < 30*time.Second {
		j.backoff *= 2
		if j.backoff > 30*time.Second {
			j.backoff = 30 * time.Second
		}
	}
	j.mu.Unlock()
	return nil
}

func (j *DownloadJob) failUpload(err error, prefix string) {
	if j.ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(j.ctx.Err(), context.Canceled)) {
		j.handleStop()
		return
	}
	keep := true
	if isPermanentDriveError(err) || strings.Contains(err.Error(), "MD5 不一致") || strings.Contains(err.Error(), "Google 原生文档") {
		keep = false
	}
	j.fail(prefix+": "+err.Error(), keep)
}

func (j *DownloadJob) fail(message string, keepState bool) {
	j.mu.Lock()
	if !j.active {
		j.mu.Unlock()
		return
	}
	j.active = false
	j.paused = false
	j.phase = "error"
	j.errMsg = message
	j.message = message
	j.finished = time.Now()
	j.speed = "—"
	j.eta = "—"
	j.etaSeconds = 0
	j.lastActivity = time.Now()
	j.resumable = keepState
	stateCopy := *j.state
	j.mu.Unlock()
	j.cancel()
	if keepState {
		stateCopy.LastError = message
		if err := j.app.saveDownloadState(&stateCopy); err == nil {
			j.app.setDownloadResumable(&stateCopy)
		}
	} else {
		_ = os.Remove(j.state.TempPath)
		j.app.removeDownloadState(j.state.AccountID, j.state.JobID)
		j.app.clearDownloadResumable(j.state.JobID)
	}
}

func (j *DownloadJob) setDone() {
	j.mu.Lock()
	if !j.active {
		j.mu.Unlock()
		return
	}
	j.active = false
	j.paused = false
	j.phase = "done"
	j.percent = 100
	j.bytes = j.total
	j.speed = ""
	j.eta = ""
	if j.state.RemoteMD5 != "" {
		j.message = "下载完成，MD5 校验通过。"
	} else {
		j.message = "下载完成（云端未提供 MD5）。"
	}
	j.resumable = false
	j.lastActivity = time.Now()
	j.finished = time.Now()
	j.mu.Unlock()
	j.cancel()
	j.app.removeDownloadState(j.state.AccountID, j.state.JobID)
	j.app.clearDownloadResumable(j.state.JobID)
}

func (j *DownloadJob) setCanceled() {
	j.mu.Lock()
	if !j.active {
		j.mu.Unlock()
		return
	}
	j.active = false
	j.paused = false
	j.phase = "canceled"
	j.message = "已取消下载。"
	j.speed = "—"
	j.eta = "—"
	j.etaSeconds = 0
	j.resumable = false
	j.lastActivity = time.Now()
	j.finished = time.Now()
	j.mu.Unlock()
	j.cancel()
	_ = os.Remove(j.state.TempPath)
	j.app.removeDownloadState(j.state.AccountID, j.state.JobID)
	j.app.clearDownloadResumable(j.state.JobID)
}

func (j *DownloadJob) setInterrupted() {
	j.mu.Lock()
	if !j.active {
		j.mu.Unlock()
		return
	}
	j.active = false
	j.paused = false
	j.phase = "resumable"
	j.message = "已中断，断点已保存，可继续。"
	j.speed = "—"
	j.eta = "—"
	j.etaSeconds = 0
	j.resumable = true
	j.lastActivity = time.Now()
	j.finished = time.Now()
	stateCopy := *j.state
	j.mu.Unlock()
	_ = j.app.saveDownloadState(&stateCopy)
	j.app.setDownloadResumable(&stateCopy)
}

func (j *DownloadJob) finish() {
	j.mu.Lock()
	if j.active {
		j.active = false
		j.finished = time.Now()
		if j.phase != "done" && j.phase != "error" && j.phase != "canceled" && j.phase != "resumable" {
			j.phase = "error"
			if j.errMsg == "" {
				j.errMsg = "下载未完成"
			}
			j.message = j.errMsg
			j.resumable = false
		}
	}
	j.mu.Unlock()
}

func (j *DownloadJob) handleStop() {
	j.mu.Lock()
	if !j.active {
		j.mu.Unlock()
		return
	}
	canceled := j.cancelRequested
	interrupted := j.interrupted
	j.mu.Unlock()
	switch {
	case canceled:
		j.setCanceled()
	case interrupted:
		j.setInterrupted()
	default:
		j.fail("下载已停止", true)
	}
}

func (j *DownloadJob) waitIfPaused() error {
	for {
		j.mu.Lock()
		paused := j.paused
		j.mu.Unlock()
		if !paused {
			return nil
		}
		select {
		case <-j.ctx.Done():
			return j.ctx.Err()
		case <-j.wake:
		}
	}
}

func (j *DownloadJob) isPaused() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.paused
}

func (j *DownloadJob) sleepContext(d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-j.ctx.Done():
		return j.ctx.Err()
	case <-timer.C:
		return nil
	}
}

func parseContentRange(value string) (int64, int64, int64, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "bytes ") {
		return 0, 0, 0, fmt.Errorf("无法解析 Content-Range: %q", value)
	}
	parts := strings.SplitN(strings.TrimPrefix(value, "bytes "), "/", 2)
	if len(parts) != 2 {
		return 0, 0, 0, fmt.Errorf("无法解析 Content-Range: %q", value)
	}
	rangePart := strings.SplitN(parts[0], "-", 2)
	if len(rangePart) != 2 {
		return 0, 0, 0, fmt.Errorf("无法解析 Content-Range: %q", value)
	}
	start, err := strconv.ParseInt(rangePart[0], 10, 64)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("无法解析 Content-Range 起点: %w", err)
	}
	end, err := strconv.ParseInt(rangePart[1], 10, 64)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("无法解析 Content-Range 终点: %w", err)
	}
	total := int64(0)
	if parts[1] != "*" {
		total, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("无法解析 Content-Range 总大小: %w", err)
		}
	}
	return start, end, total, nil
}

func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	buf := make([]byte, 1<<20)
	for {
		n, er := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if er == io.EOF {
			break
		}
		if er != nil {
			return "", er
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (a *App) handleDriveDownload(w http.ResponseWriter, r *http.Request) {
	var req downloadStartRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.FileID) == computersFolderID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "“计算机”是虚拟目录，不能下载"})
		return
	}
	if a.activeDownloadCount() >= a.downloadConcurrency() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("同时最多运行 %d 个下载任务", a.downloadConcurrency())})
		return
	}
	account, err := a.accountForDrive(req.AccountID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	client, err := a.driveClientFor(ctx, account)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "连接 Google Drive 失败: " + err.Error()})
		return
	}
	file, err := client.getFile(ctx, strings.TrimSpace(req.FileID))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "读取文件信息失败: " + err.Error()})
		return
	}
	job, err := NewDownloadJob(a, account, file, req.LocalDir, req.Overwrite)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	jobID := job.state.JobID
	a.downloadMu.Lock()
	if a.downloads == nil {
		a.downloads = make(map[string]*DownloadJob)
	}
	active := 0
	for _, existing := range a.downloads {
		if existing.IsActive() {
			active++
		}
	}
	if active >= a.downloadConcurrency() {
		a.downloadMu.Unlock()
		job.Cancel()
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("同时最多运行 %d 个下载任务", a.downloadConcurrency())})
		return
	}
	a.downloads[jobID] = job
	a.downloadMu.Unlock()
	a.mu.Lock()
	current, stillThere := a.findAccountLocked(account.ID)
	a.mu.Unlock()
	if !stillThere || current.Label != account.Label || current.Config != account.Config {
		a.downloadMu.Lock()
		delete(a.downloads, jobID)
		a.downloadMu.Unlock()
		job.Cancel()
		a.removeDownloadState(account.ID, jobID)
		a.clearDownloadResumable(jobID)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号已变更，下载已取消"})
		return
	}
	go job.Run()
	writeJSON(w, http.StatusOK, job.Snapshot())
}

func (a *App) handleDownloadPause(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.downloadMu.Lock()
	job := a.downloads[req.JobID]
	a.downloadMu.Unlock()
	if job == nil || !job.IsActive() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "没有找到对应的下载任务"})
		return
	}
	if !job.Pause() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前下载阶段不可暂停"})
		return
	}
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleDownloadResume(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.downloadMu.Lock()
	job := a.downloads[req.JobID]
	if job != nil && job.IsActive() {
		a.downloadMu.Unlock()
		snapshot := job.Snapshot()
		if !snapshot.Paused {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "该下载正在运行，无需继续"})
			return
		}
		job.Resume()
		writeJSON(w, http.StatusOK, a.status())
		return
	}
	if job != nil {
		delete(a.downloads, req.JobID)
	}
	var state *downloadState
	if req.JobID != "" {
		state = a.downloadResumable[req.JobID]
	}
	a.downloadMu.Unlock()
	if state == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "没有可恢复的下载"})
		return
	}
	if a.activeDownloadCount() >= a.downloadConcurrency() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("同时最多运行 %d 个下载任务", a.downloadConcurrency())})
		return
	}
	account, err := a.accountForDrive(state.AccountID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	client, err := a.driveClientFor(ctx, account)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "连接 Google Drive 失败: " + err.Error()})
		return
	}
	file, err := client.getFile(ctx, state.FileID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "读取文件信息失败: " + err.Error()})
		return
	}
	newJob, err := NewDownloadJob(a, account, file, filepath.Dir(state.LocalPath), state.Overwrite)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	a.downloadMu.Lock()
	if a.downloads == nil {
		a.downloads = make(map[string]*DownloadJob)
	}
	active := 0
	for _, existing := range a.downloads {
		if existing.IsActive() {
			active++
		}
	}
	if active >= a.downloadConcurrency() {
		a.downloadMu.Unlock()
		newJob.Cancel()
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("同时最多运行 %d 个下载任务", a.downloadConcurrency())})
		return
	}
	a.downloads[newJob.state.JobID] = newJob
	a.downloadMu.Unlock()
	a.mu.Lock()
	current, stillThere := a.findAccountLocked(account.ID)
	a.mu.Unlock()
	if !stillThere || current.Label != account.Label || current.Config != account.Config {
		a.downloadMu.Lock()
		delete(a.downloads, newJob.state.JobID)
		a.downloadMu.Unlock()
		newJob.Cancel()
		a.removeDownloadState(account.ID, newJob.state.JobID)
		a.clearDownloadResumable(newJob.state.JobID)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "账号已变更，下载已取消"})
		return
	}
	go newJob.Run()
	writeJSON(w, http.StatusOK, newJob.Snapshot())
}

func (a *App) handleDownloadCancel(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeOptionalBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.downloadMu.Lock()
	job := a.downloads[req.JobID]
	var state *downloadState
	if job != nil {
		state = job.state
	} else if req.JobID != "" {
		state = a.downloadResumable[req.JobID]
	}
	a.downloadMu.Unlock()
	if job == nil && state == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "没有找到对应的下载任务"})
		return
	}
	if job != nil && job.IsActive() {
		snapshot := job.Snapshot()
		if !downloadPhaseCancelable(snapshot.Phase) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "当前下载阶段正在校验或写入，请稍候"})
			return
		}
		job.Cancel()
		writeJSON(w, http.StatusOK, a.status())
		return
	}
	if job != nil {
		a.downloadMu.Lock()
		delete(a.downloads, req.JobID)
		a.downloadMu.Unlock()
	}
	accountID := ""
	if job != nil {
		accountID = job.account.ID
	} else if state != nil {
		accountID = state.AccountID
	}
	temp := ""
	if state != nil {
		temp = state.TempPath
	}
	if temp != "" {
		_ = os.Remove(temp)
	}
	a.removeDownloadState(accountID, req.JobID)
	a.clearDownloadResumable(req.JobID)
	writeJSON(w, http.StatusOK, a.status())
}

func (a *App) handleDownloadRemove(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.JobID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少任务 ID"})
		return
	}
	a.downloadMu.Lock()
	job := a.downloads[req.JobID]
	a.downloadMu.Unlock()
	if job == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "没有找到对应的下载任务"})
		return
	}
	if job.IsActive() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "任务还在运行，请先取消"})
		return
	}
	accountID := job.account.ID
	a.downloadMu.Lock()
	delete(a.downloads, req.JobID)
	a.downloadMu.Unlock()
	a.removeDownloadState(accountID, req.JobID)
	a.clearDownloadResumable(req.JobID)
	writeJSON(w, http.StatusOK, a.status())
}

type downloadOpenRequest struct {
	Path string `json:"path"`
}

func (a *App) handleOpenDownloadDir(w http.ResponseWriter, r *http.Request) {
	var req downloadOpenRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	raw := strings.TrimSpace(req.Path)
	if raw == "" {
		raw = "~/Downloads"
	}
	if strings.ContainsRune(raw, 0) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "下载目录不合法"})
		return
	}
	dir := expandHome(raw)
	abs, err := filepath.Abs(dir)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "下载目录不合法: " + err.Error()})
		return
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "无法创建下载目录: " + err.Error()})
		return
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "下载路径不是目录"})
		return
	}
	cmd := exec.Command("xdg-open", abs)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "无法打开下载目录: " + err.Error()})
		return
	}
	go func() { _ = cmd.Wait() }()
	writeJSON(w, http.StatusOK, map[string]string{"path": abs})
}

func (a *App) activeDownloadCount() int {
	a.downloadMu.Lock()
	defer a.downloadMu.Unlock()
	n := 0
	for _, job := range a.downloads {
		if job.IsActive() {
			n++
		}
	}
	return n
}

func (a *App) downloadSnapshots() []downloadStatus {
	a.downloadMu.Lock()
	jobs := make([]*DownloadJob, 0, len(a.downloads))
	for _, job := range a.downloads {
		jobs = append(jobs, job)
	}
	a.downloadMu.Unlock()
	out := make([]downloadStatus, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, job.Snapshot())
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Started != out[j].Started {
			return out[i].Started < out[j].Started
		}
		return out[i].JobID < out[j].JobID
	})
	return out
}

func (a *App) interruptDownloads() {
	a.downloadMu.Lock()
	jobs := make([]*DownloadJob, 0, len(a.downloads))
	for _, job := range a.downloads {
		if job.IsActive() {
			jobs = append(jobs, job)
		}
	}
	a.downloadMu.Unlock()
	for _, job := range jobs {
		job.Interrupt()
	}
}

func (a *App) anyDownloadActive() bool {
	return a.activeDownloadCount() > 0
}

func (a *App) downloadActiveFor(accountID string) bool {
	a.downloadMu.Lock()
	defer a.downloadMu.Unlock()
	for _, job := range a.downloads {
		if job.account.ID == accountID && job.IsActive() {
			return true
		}
	}
	return false
}
