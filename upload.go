package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	uploadChunkSize   = 8 << 20
	uploadRetryWindow = 30 * time.Minute
)

const folderMimeType = "application/vnd.google-apps.folder"

func (a *App) uploadConcurrency() int {
	if a.maxUploads > 0 {
		return a.maxUploads
	}
	return defaultConcurrency
}

var (
	errTargetExists = errors.New("目标文件已存在")
	errFinalMD5     = errors.New("最终文件 MD5 不一致")
)

type uploadStatus struct {
	JobID         string  `json:"job_id"`
	AccountID     string  `json:"account_id"`
	AccountLabel  string  `json:"account_label"`
	Active        bool    `json:"active"`
	Paused        bool    `json:"paused"`
	Resumable     bool    `json:"resumable"`
	Phase         string  `json:"phase"`
	Percent       float64 `json:"percent"`
	Bytes         int64   `json:"bytes"`
	Total         int64   `json:"total"`
	Speed         string  `json:"speed"`
	ETA           string  `json:"eta"`
	Message       string  `json:"message"`
	Error         string  `json:"error,omitempty"`
	QuotaExceeded bool    `json:"quota_exceeded"`
	LocalPath     string  `json:"local_path"`
	RemotePath    string  `json:"remote_path"`
	LocalMD5      string  `json:"local_md5,omitempty"`
	RemoteMD5     string  `json:"remote_md5,omitempty"`
	Started       string  `json:"started"`
	Finished      string  `json:"finished,omitempty"`
	Updated       string  `json:"updated,omitempty"`
	SpeedBps      int64   `json:"speed_bps"`
	ETASeconds    int64   `json:"eta_seconds"`
	HashPercent   float64 `json:"hash_percent"`
	RetryCount    int     `json:"retry_count"`
	LastError     string  `json:"last_error,omitempty"`
	LastActivity  string  `json:"last_activity,omitempty"`
	ChunkSize     int64   `json:"chunk_size"`
}

type UploadJob struct {
	app     *App
	account Account
	state   *uploadState
	client  *driveClient

	localPath string
	total     int64

	mu              sync.Mutex
	active          bool
	paused          bool
	cancelRequested bool
	interrupted     bool
	resumable       bool
	phase           string
	percent         float64
	bytes           int64
	speed           string
	eta             string
	message         string
	errMsg          string
	localMD5        string
	remoteMD5       string
	started         time.Time
	finished        time.Time
	lastBytes       int64
	lastTime        time.Time
	speedBps        float64
	etaSeconds      int64
	sentBytes       int64
	hashPercent     float64
	retryCount      int
	lastError       string
	lastActivity    time.Time
	quotaExceeded   bool
	ctx             context.Context
	cancel          context.CancelFunc
	wake            chan struct{}
}

func fileModTimeString(info os.FileInfo) string {
	return info.ModTime().UTC().Format(time.RFC3339Nano)
}

func NewUploadJob(a *App, account Account, localPath, finalPath string, overwrite bool) (*UploadJob, error) {
	info, err := os.Stat(localPath)
	if err != nil {
		return nil, fmt.Errorf("无法读取本地文件: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("只能上传普通文件")
	}
	if info.Size() <= 0 {
		return nil, errors.New("文件大小异常或为空文件")
	}
	modTime := fileModTimeString(info)
	jobID := uploadJobID(account.ID, localPath, finalPath)

	state, err := a.loadUploadState(account.ID, jobID)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if state != nil {
		if state.LocalPath != localPath || state.RemotePath != finalPath {
			return nil, fmt.Errorf("该账号已有未完成的可恢复上传：%s → %s，请先继续或取消它", state.LocalPath, state.RemotePath)
		}
		if state.SourceSize != info.Size() || state.SourceModTime != modTime {
			return nil, errors.New("源文件大小或修改时间已变化，无法继续上次上传；请取消旧任务后重新开始")
		}
		state.Overwrite = overwrite
		state.AccountLabel = account.Label
	} else {
		state = &uploadState{
			Version:       uploadStateVersion,
			JobID:         jobID,
			AccountID:     account.ID,
			AccountLabel:  account.Label,
			LocalPath:     localPath,
			RemotePath:    finalPath,
			TempName:      ".rclone-web-upload-" + randomHexOrPanic(8),
			Total:         info.Size(),
			SourceSize:    info.Size(),
			SourceModTime: modTime,
			Overwrite:     overwrite,
			Created:       time.Now().Format(time.RFC3339),
		}
	}
	if err := a.saveUploadState(state); err != nil {
		return nil, err
	}
	a.setResumable(state)

	ctx, cancel := context.WithCancel(context.Background())
	job := &UploadJob{
		app:          a,
		account:      account,
		state:        state,
		localPath:    localPath,
		total:        state.Total,
		active:       true,
		phase:        "starting",
		message:      "准备上传…",
		started:      time.Now(),
		bytes:        state.Offset,
		sentBytes:    state.Offset,
		localMD5:     state.LocalMD5,
		lastActivity: time.Now(),
		ctx:          ctx,
		cancel:       cancel,
		wake:         make(chan struct{}, 1),
	}
	if state.Total > 0 {
		job.percent = float64(state.Offset) / float64(state.Total) * 100
		if job.percent > 100 {
			job.percent = 100
		}
	}
	return job, nil
}

func (j *UploadJob) Snapshot() uploadStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := uploadStatus{
		JobID:         j.state.JobID,
		AccountID:     j.account.ID,
		AccountLabel:  j.account.Label,
		Active:        j.active,
		Paused:        j.paused,
		Resumable:     j.resumable,
		Phase:         j.phase,
		Percent:       j.percent,
		Bytes:         j.bytes,
		Total:         j.total,
		Speed:         j.speed,
		ETA:           j.eta,
		SpeedBps:      int64(j.speedBps),
		ETASeconds:    j.etaSeconds,
		HashPercent:   j.hashPercent,
		RetryCount:    j.retryCount,
		LastError:     j.lastError,
		ChunkSize:     uploadChunkSize,
		Message:       j.message,
		Error:         j.errMsg,
		QuotaExceeded: j.quotaExceeded,
		LocalPath:     j.localPath,
		RemotePath:    j.state.RemotePath,
		LocalMD5:      j.localMD5,
		RemoteMD5:     j.remoteMD5,
		Started:       j.started.Format(time.RFC3339),
		LastActivity:  j.lastActivity.Format(time.RFC3339),
	}
	if j.state != nil {
		s.LocalPath = j.state.LocalPath
		s.RemotePath = j.state.RemotePath
		s.LocalMD5 = j.state.LocalMD5
		s.RemoteMD5 = j.state.RemoteMD5
		s.Updated = j.state.Updated
	}
	if !j.finished.IsZero() {
		s.Finished = j.finished.Format(time.RFC3339)
	}
	return s
}

func (j *UploadJob) IsActive() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.active
}

func uploadPhasePausable(phase string) bool {
	switch phase {
	case "starting", "connecting", "resolving", "creating_session", "uploading", "waiting_network", "retrying":
		return true
	default:
		return false
	}
}

func uploadPhaseCancelable(phase string) bool {
	return phase != "finalizing" && phase != "canceling"
}

func (j *UploadJob) Pause() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.active || j.paused || !uploadPhasePausable(j.phase) {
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

func (j *UploadJob) Resume() {
	j.mu.Lock()
	if !j.active || !j.paused {
		j.mu.Unlock()
		return
	}
	j.paused = false
	j.phase = "uploading"
	j.message = "正在继续上传…"
	j.lastTime = time.Now()
	j.lastBytes = j.bytes
	j.speedBps = 0
	j.etaSeconds = 0
	j.lastActivity = time.Now()
	j.mu.Unlock()
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

func (j *UploadJob) Cancel() {
	j.mu.Lock()
	if !j.active {
		j.mu.Unlock()
		return
	}
	j.cancelRequested = true
	j.phase = "canceling"
	j.message = "正在取消上传…"
	j.mu.Unlock()
	j.cancel()
}

// Interrupt stops the upload without deleting its resumable state. It is used
// when the panel shuts down or the page is closed.
func (j *UploadJob) Interrupt() {
	j.mu.Lock()
	if !j.active {
		j.mu.Unlock()
		return
	}
	j.interrupted = true
	j.phase = "interrupted"
	j.message = "面板关闭，已保存断点，可下次继续。"
	j.mu.Unlock()
	j.cancel()
}

func (j *UploadJob) setPhase(phase, message string) {
	j.mu.Lock()
	if j.active && !j.paused {
		j.phase = phase
		j.message = message
		j.lastActivity = time.Now()
	}
	j.mu.Unlock()
}

func (j *UploadJob) setMessage(message string) {
	j.mu.Lock()
	if j.active && !j.paused {
		j.message = message
	}
	j.mu.Unlock()
}

func (j *UploadJob) updateSpeedLocked(now time.Time) {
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
		} else {
			j.eta = "—"
			j.etaSeconds = 0
		}
	}
	j.lastTime = now
	j.lastBytes = j.bytes
}

func (j *UploadJob) setProgress(offset int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if offset < 0 {
		offset = 0
	}
	if j.total > 0 && offset > j.total {
		offset = j.total
	}
	j.bytes = offset
	j.sentBytes = offset
	if j.total > 0 {
		j.percent = float64(offset) / float64(j.total) * 100
		if j.percent > 100 {
			j.percent = 100
		}
	}
	now := time.Now()
	j.lastActivity = now
	j.updateSpeedLocked(now)
}

func (j *UploadJob) beginChunk(start int64) {
	j.mu.Lock()
	j.sentBytes = start
	if start > j.bytes {
		j.bytes = start
	}
	if j.total > 0 {
		j.percent = float64(j.bytes) / float64(j.total) * 100
	}
	j.lastActivity = time.Now()
	j.mu.Unlock()
}

func (j *UploadJob) setSentProgress(start int64, n int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	abs := start + int64(n)
	if abs > j.sentBytes {
		j.sentBytes = abs
	}
	if abs > j.bytes {
		j.bytes = abs
		if j.total > 0 {
			j.percent = float64(abs) / float64(j.total) * 100
			if j.percent > 100 {
				j.percent = 100
			}
		}
		now := time.Now()
		j.lastActivity = now
		j.updateSpeedLocked(now)
	}
}

func (j *UploadJob) setHashProgress(n int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.total <= 0 || !j.active || j.paused {
		return
	}
	pct := float64(n) / float64(j.total) * 100
	if pct > 100 {
		pct = 100
	}
	j.hashPercent = pct
	j.lastActivity = time.Now()
	if j.phase == "uploading" || j.phase == "starting" || j.phase == "resolving" || j.phase == "creating_session" || j.phase == "connecting" {
		j.message = fmt.Sprintf("上传中，同时校验本地 MD5：%.0f%%", pct)
	}
}

func (j *UploadJob) fail(message string, keepState bool) {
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
	if isQuotaError(message) {
		j.quotaExceeded = true
	}
	stateCopy := *j.state
	j.mu.Unlock()

	j.cancel()
	if keepState {
		stateCopy.LastError = message
		if err := j.app.saveUploadState(&stateCopy); err == nil {
			j.app.setResumable(&stateCopy)
		}
	} else {
		j.app.removeUploadState(j.state.AccountID, j.state.JobID)
		j.app.clearResumable(j.state.JobID)
	}
}

func (j *UploadJob) setDone() {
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
	j.message = "上传完成，MD5 校验通过。"
	j.resumable = false
	j.lastActivity = time.Now()
	j.finished = time.Now()
	j.mu.Unlock()
	j.cancel()
	j.app.removeUploadState(j.state.AccountID, j.state.JobID)
	j.app.clearResumable(j.state.JobID)
}

func (j *UploadJob) setCanceled() {
	j.mu.Lock()
	if !j.active {
		j.mu.Unlock()
		return
	}
	j.active = false
	j.paused = false
	j.phase = "canceled"
	j.message = "已取消上传。"
	j.speed = "—"
	j.eta = "—"
	j.etaSeconds = 0
	j.resumable = false
	j.lastActivity = time.Now()
	j.finished = time.Now()
	j.mu.Unlock()
	j.cancel()
	j.cleanupRemote()
	j.app.removeUploadState(j.state.AccountID, j.state.JobID)
	j.app.clearResumable(j.state.JobID)
}

func (j *UploadJob) setInterrupted() {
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
	_ = j.app.saveUploadState(&stateCopy)
	j.app.setResumable(&stateCopy)
}

func (j *UploadJob) finish() {
	j.mu.Lock()
	if j.active {
		j.active = false
		j.finished = time.Now()
		if j.phase != "done" && j.phase != "error" && j.phase != "canceled" && j.phase != "resumable" {
			j.phase = "error"
			if j.errMsg == "" {
				j.errMsg = "上传未完成"
			}
			j.message = j.errMsg
			j.resumable = false
		}
	}
	j.mu.Unlock()
}

func (j *UploadJob) handleStop() {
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
		j.fail("上传已停止", true)
	}
}

func (j *UploadJob) waitIfPaused() error {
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

func (j *UploadJob) sleepContext(d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-j.ctx.Done():
		return j.ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (j *UploadJob) saveState() error {
	j.mu.Lock()
	j.state.Updated = time.Now().Format(time.RFC3339)
	copy := *j.state
	j.mu.Unlock()
	return j.app.saveUploadState(&copy)
}

func (j *UploadJob) Run() {
	defer func() {
		if r := recover(); r != nil {
			j.fail(fmt.Sprintf("上传任务异常: %v", r), true)
		}
		j.finish()
	}()

	if j.ctx.Err() != nil {
		j.handleStop()
		return
	}

	before, err := os.Stat(j.state.LocalPath)
	if err != nil {
		j.fail("无法读取本地文件: "+err.Error(), false)
		j.cleanupRemote()
		return
	}
	if before.Size() != j.state.SourceSize || fileModTimeString(before) != j.state.SourceModTime {
		j.fail("源文件已变化，无法继续上次上传；请取消旧任务后重新开始。", false)
		j.cleanupRemote()
		return
	}

	j.setPhase("connecting", "连接 Google Drive…")
	client, err := newDriveClient(j.ctx, j.app, j.account)
	if err != nil {
		if j.ctx.Err() != nil {
			j.handleStop()
			return
		}
		keep := !strings.Contains(err.Error(), "服务账号")
		j.fail("连接 Google Drive 失败: "+err.Error(), keep)
		return
	}
	j.client = client

	hashStarted := false
	hashCh := make(chan error, 1)
	j.mu.Lock()
	needHash := j.localMD5 == ""
	j.mu.Unlock()
	if needHash {
		hashStarted = true
		go func() {
			hashCh <- j.hashLocalFileWithProgress()
		}()
	}

	if j.state.FileID == "" {
		if j.state.SessionURL == "" {
			j.setPhase("resolving", "解析云盘目录…")
			parentID, err := client.resolveFolderPath(j.ctx, path.Dir(j.state.RemotePath))
			if err != nil {
				j.failUpload(err, "解析云盘目录失败")
				return
			}
			finalName := path.Base(j.state.RemotePath)
			existing, err := client.listFiles(j.ctx, parentID, finalName, false)
			if err != nil {
				j.failUpload(err, "检查目标文件失败")
				return
			}
			for _, file := range existing {
				if file.MimeType == folderMimeType {
					j.fail("目标位置存在同名目录，无法上传文件。", false)
					j.cleanupRemote()
					return
				}
			}
			if len(existing) > 0 && !j.state.Overwrite {
				j.fail("目标文件已存在；请勾选“允许覆盖”或修改目标目录/文件名。", false)
				j.cleanupRemote()
				return
			}
			j.mu.Lock()
			j.state.ParentID = parentID
			j.state.LastError = ""
			j.mu.Unlock()
			j.setPhase("creating_session", "创建断点续传会话…")
			sessionURL, err := client.createResumableSession(j.ctx, parentID, j.state.TempName, j.state.Total)
			if err != nil {
				j.failUpload(err, "创建断点续传会话失败")
				return
			}
			j.mu.Lock()
			j.state.SessionURL = sessionURL
			j.state.Offset = 0
			j.mu.Unlock()
			j.setProgress(0)
			if err := j.saveState(); err != nil {
				j.fail("保存上传状态失败: "+err.Error(), false)
				return
			}
		} else {
			j.setPhase("uploading", "检查上次上传进度…")
			file, offset, err := client.querySession(j.ctx, j.state.SessionURL, j.state.Total)
			if err != nil {
				if errors.Is(err, errSessionExpired) {
					j.fail("Google 上传会话已过期（通常约 7 天），请取消后重新开始。", false)
					return
				}
				j.failUpload(err, "查询上次上传进度失败")
				return
			}
			if file != nil {
				j.mu.Lock()
				j.state.FileID = file.ID
				j.state.RemoteMD5 = file.MD5
				j.state.Offset = j.state.Total
				j.mu.Unlock()
				j.setProgress(j.state.Total)
			} else {
				j.mu.Lock()
				j.state.Offset = offset
				j.mu.Unlock()
				j.setProgress(offset)
			}
			if err := j.saveState(); err != nil {
				j.fail("保存上传状态失败: "+err.Error(), false)
				return
			}
		}

		if j.state.FileID == "" {
			if err := j.uploadLoop(); err != nil {
				if j.ctx.Err() != nil {
					j.handleStop()
					return
				}
				j.failUpload(err, "上传失败")
				return
			}
		}
	}

	if hashStarted {
		j.setPhase("hashing", "上传完成，等待本地 MD5 校验…")
		select {
		case err := <-hashCh:
			if err != nil {
				if j.ctx.Err() != nil {
					j.handleStop()
					return
				}
				j.fail("计算本地 MD5 失败: "+err.Error(), false)
				j.cleanupRemote()
				return
			}
		case <-j.ctx.Done():
			j.handleStop()
			return
		}
	}

	j.mu.Lock()
	localMD5 := j.localMD5
	remoteMD5 := j.state.RemoteMD5
	fileID := j.state.FileID
	parentID := j.state.ParentID
	j.mu.Unlock()
	if localMD5 == "" {
		j.fail("本地 MD5 为空，无法校验上传结果。", false)
		j.cleanupRemote()
		return
	}
	if fileID == "" {
		j.fail("上传未完成，没有拿到云端文件 ID。", true)
		return
	}
	if remoteMD5 == "" {
		file, err := client.getFile(j.ctx, fileID)
		if err != nil {
			j.failUpload(err, "获取云端 MD5 失败")
			return
		}
		remoteMD5 = file.MD5
		j.mu.Lock()
		j.state.RemoteMD5 = remoteMD5
		j.mu.Unlock()
	}
	if !strings.EqualFold(localMD5, remoteMD5) {
		j.fail(fmt.Sprintf("MD5 不一致：本地 %s，云端 %s。已删除云端临时文件，未覆盖目标文件。", localMD5, remoteMD5), false)
		j.cleanupRemote()
		return
	}

	after, err := os.Stat(j.state.LocalPath)
	if err != nil || !sourceUnchanged(before, after) {
		j.fail("源文件在上传期间发生变化，已停止并删除云端临时文件。", false)
		j.cleanupRemote()
		return
	}

	j.setPhase("finalizing", "校验通过，正在移动到目标位置…")
	if parentID == "" {
		parentID, err = client.resolveFolderPath(j.ctx, path.Dir(j.state.RemotePath))
		if err != nil {
			j.failUpload(err, "解析云盘目录失败")
			return
		}
	}
	if err := j.finalize(client, parentID, path.Base(j.state.RemotePath)); err != nil {
		if j.ctx.Err() != nil {
			j.handleStop()
			return
		}
		j.failUpload(err, "移动到目标位置失败")
		return
	}
	j.setDone()
}

func (j *UploadJob) uploadLoop() error {
	f, err := os.Open(j.state.LocalPath)
	if err != nil {
		return fmt.Errorf("无法打开本地文件: %w", err)
	}
	defer f.Close()

	buf := make([]byte, uploadChunkSize)
	for {
		if err := j.waitIfPaused(); err != nil {
			return err
		}
		j.mu.Lock()
		offset := j.state.Offset
		total := j.state.Total
		j.mu.Unlock()
		if offset >= total {
			return nil
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return fmt.Errorf("定位本地文件失败: %w", err)
		}
		n := int64(len(buf))
		if total-offset < n {
			n = total - offset
		}
		if _, err := io.ReadFull(f, buf[:n]); err != nil {
			return fmt.Errorf("读取本地文件失败: %w", err)
		}
		j.beginChunk(offset)
		file, next, err := j.uploadChunkWithRetry(buf[:n], offset)
		if err != nil {
			return err
		}
		if file != nil {
			j.mu.Lock()
			j.state.FileID = file.ID
			j.state.RemoteMD5 = file.MD5
			j.state.Offset = total
			j.state.LastError = ""
			j.mu.Unlock()
			j.setProgress(total)
			if err := j.saveState(); err != nil {
				return fmt.Errorf("保存上传进度失败: %w", err)
			}
			return nil
		}
		if next > total {
			next = total
		}
		if next <= offset {
			return errors.New("服务器没有确认任何上传进度")
		}
		j.mu.Lock()
		j.state.Offset = next
		j.state.LastError = ""
		j.mu.Unlock()
		j.setProgress(next)
		if err := j.saveState(); err != nil {
			return fmt.Errorf("保存上传进度失败: %w", err)
		}
	}
}

func (j *UploadJob) uploadChunkWithRetry(chunk []byte, start int64) (*driveFile, int64, error) {
	backoff := time.Second
	deadline := time.Now().Add(uploadRetryWindow)
	for {
		if err := j.waitIfPaused(); err != nil {
			return nil, start, err
		}
		if j.ctx.Err() != nil {
			return nil, start, j.ctx.Err()
		}
		j.beginChunk(start)
		file, next, err := j.client.uploadChunk(j.ctx, j.state.SessionURL, chunk, start, j.state.Total, func(n int) {
			j.setSentProgress(start, n)
		})
		if err == nil {
			j.mu.Lock()
			j.lastError = ""
			j.mu.Unlock()
			j.setPhase("uploading", "正在上传…")
			return file, next, nil
		}
		if errors.Is(err, errSessionExpired) {
			return nil, start, err
		}
		if isPermanentDriveError(err) || isQuotaError(err.Error()) {
			return nil, start, err
		}
		if j.ctx.Err() != nil {
			return nil, start, j.ctx.Err()
		}
		if time.Now().After(deadline) {
			return nil, start, errors.New("网络中断超过 30 分钟，已停止重试；可稍后继续")
		}
		j.mu.Lock()
		j.retryCount++
		retries := j.retryCount
		j.lastError = err.Error()
		j.mu.Unlock()
		if isNetworkError(err) {
			j.setPhase("waiting_network", "网络中断，正在重试…")
			j.setMessage(fmt.Sprintf("网络中断，第 %d 次重试，%s 后重试：%v", retries, backoff, err))
		} else {
			j.setPhase("retrying", "服务器/代理返回错误，正在重试…")
			j.setMessage(fmt.Sprintf("请求失败，第 %d 次重试，%s 后重试：%v", retries, backoff, err))
		}
		if err := j.sleepContext(backoff); err != nil {
			return nil, start, err
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
		file, offset, qerr := j.client.querySession(j.ctx, j.state.SessionURL, j.state.Total)
		if qerr == nil {
			if file != nil {
				return file, j.state.Total, nil
			}
			if offset > start {
				return nil, offset, nil
			}
			continue
		}
		if errors.Is(qerr, errSessionExpired) || isPermanentDriveError(qerr) || isQuotaError(qerr.Error()) {
			return nil, start, qerr
		}
		j.mu.Lock()
		j.lastError = qerr.Error()
		j.mu.Unlock()
	}
}

func (j *UploadJob) failUpload(err error, prefix string) {
	if j.ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(j.ctx.Err(), context.Canceled)) {
		j.handleStop()
		return
	}
	keep := true
	if errors.Is(err, errSessionExpired) || errors.Is(err, errTargetExists) || errors.Is(err, errFinalMD5) || isPermanentDriveError(err) {
		keep = false
	}
	if isQuotaError(err.Error()) {
		keep = true
	}
	j.fail(prefix+": "+err.Error(), keep)
	if !keep {
		j.cleanupRemote()
	}
}

func (a *App) cleanupResumableRemote(accountID, jobID string) {
	state, err := a.loadUploadState(accountID, jobID)
	if err != nil || state == nil {
		return
	}
	a.mu.Lock()
	account, ok := a.findAccountLocked(accountID)
	a.mu.Unlock()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client, err := newDriveClient(ctx, a, account)
	if err != nil {
		return
	}
	if state.FileID != "" {
		_ = client.deleteFile(ctx, state.FileID)
		return
	}
	if state.SessionURL != "" {
		client.cancelSession(ctx, state.SessionURL)
	}
}

func (j *UploadJob) cleanupRemote() {
	if j.state == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := j.client
	if client == nil {
		var err error
		client, err = newDriveClient(ctx, j.app, j.account)
		if err != nil {
			return
		}
	}
	if j.state.FileID != "" {
		_ = client.deleteFile(ctx, j.state.FileID)
		return
	}
	if j.state.SessionURL != "" {
		client.cancelSession(ctx, j.state.SessionURL)
	}
}

func (j *UploadJob) finalize(client *driveClient, parentID, finalName string) error {
	existing, err := client.listFiles(j.ctx, parentID, finalName, false)
	if err != nil {
		return err
	}
	alreadyFinal := false
	for _, file := range existing {
		if file.ID == j.state.FileID {
			alreadyFinal = true
			break
		}
	}
	if len(existing) > 0 && !alreadyFinal {
		if !j.state.Overwrite {
			return errTargetExists
		}
		for _, file := range existing {
			if file.ID == j.state.FileID {
				continue
			}
			if file.MimeType == folderMimeType {
				return errTargetExists
			}
			if err := client.deleteFile(j.ctx, file.ID); err != nil {
				return fmt.Errorf("删除同名目标文件失败: %w", err)
			}
		}
	} else if alreadyFinal && j.state.Overwrite {
		for _, file := range existing {
			if file.ID == j.state.FileID {
				continue
			}
			if file.MimeType == folderMimeType {
				return errTargetExists
			}
			if err := client.deleteFile(j.ctx, file.ID); err != nil {
				return fmt.Errorf("删除同名目标文件失败: %w", err)
			}
		}
	}
	if !alreadyFinal {
		renamed, err := client.renameFile(j.ctx, j.state.FileID, finalName)
		if err != nil {
			return err
		}
		if renamed.MD5 == "" {
			return errFinalMD5
		}
		if !strings.EqualFold(renamed.MD5, j.localMD5) {
			_ = client.deleteFile(context.Background(), renamed.ID)
			return errFinalMD5
		}
	}
	final, err := client.getFile(j.ctx, j.state.FileID)
	if err != nil {
		return err
	}
	if final.MD5 == "" || !strings.EqualFold(final.MD5, j.localMD5) {
		_ = client.deleteFile(context.Background(), final.ID)
		return errFinalMD5
	}
	j.mu.Lock()
	j.state.RemoteMD5 = final.MD5
	j.remoteMD5 = final.MD5
	j.mu.Unlock()
	return nil
}

func (j *UploadJob) hashLocalFileWithProgress() error {
	f, err := os.Open(j.state.LocalPath)
	if err != nil {
		return err
	}
	defer f.Close()
	h := md5.New()
	buf := make([]byte, 1<<20)
	var n int64
	for {
		if err := j.ctx.Err(); err != nil {
			return err
		}
		nr, er := f.Read(buf)
		if nr > 0 {
			_, _ = h.Write(buf[:nr])
			n += int64(nr)
			j.setHashProgress(n)
		}
		if er == io.EOF {
			break
		}
		if er != nil {
			return er
		}
	}
	hash := hex.EncodeToString(h.Sum(nil))
	j.mu.Lock()
	j.localMD5 = hash
	j.state.LocalMD5 = hash
	j.mu.Unlock()
	return j.saveState()
}

// hashLocalFile is kept for unit tests that exercise the hashing routine.
func (j *UploadJob) hashLocalFile() (string, error) {
	f, err := os.Open(j.localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	buf := make([]byte, 1<<20)
	for {
		if err := j.ctx.Err(); err != nil {
			return "", err
		}
		nr, er := f.Read(buf)
		if nr > 0 {
			_, _ = h.Write(buf[:nr])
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

func sourceUnchanged(before, after os.FileInfo) bool {
	if before == nil || after == nil {
		return false
	}
	return before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func formatETA(seconds float64) string {
	if seconds <= 0 || seconds > 30*24*3600 {
		return "—"
	}
	total := int64(seconds + 0.5)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func randomHexOrPanic(n int) string {
	s, err := randomHex(n)
	if err != nil {
		panic(err)
	}
	return s
}
