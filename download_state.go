package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	downloadStateVersion = 1
	downloadStateMagic   = "GDPD1"
)

type downloadState struct {
	Version      int    `json:"version"`
	JobID        string `json:"job_id"`
	AccountID    string `json:"account_id"`
	AccountLabel string `json:"account_label"`
	FileID       string `json:"file_id"`
	FileName     string `json:"file_name"`
	LocalPath    string `json:"local_path"`
	TempPath     string `json:"temp_path"`
	Total        int64  `json:"total"`
	Offset       int64  `json:"offset"`
	RemoteMD5    string `json:"remote_md5,omitempty"`
	LocalMD5     string `json:"local_md5,omitempty"`
	Overwrite    bool   `json:"overwrite"`
	LastError    string `json:"last_error,omitempty"`
	Created      string `json:"created"`
	Updated      string `json:"updated"`
}

func downloadJobID(accountID, fileID, localPath string) string {
	sum := sha256.Sum256([]byte(accountID + "\x00" + fileID + "\x00" + localPath))
	return "dl_" + hex.EncodeToString(sum[:8])
}

func (a *App) downloadDir(accountID string) string {
	if a.stateDir == "" || !validAccountID(accountID) {
		return ""
	}
	return filepath.Join(filepath.Dir(a.stateDir), "downloads", accountID)
}

func (a *App) downloadStatePath(accountID, jobID string) string {
	dir := a.downloadDir(accountID)
	if dir == "" || !validJobID(jobID) {
		return ""
	}
	return filepath.Join(dir, jobID+".json")
}

func encryptDownloadState(state *downloadState, key []byte) ([]byte, error) {
	if len(key) != vaultKeyLen {
		return nil, errors.New("下载状态加密密钥无效")
	}
	plain, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("序列化下载状态失败: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ciphertext := gcm.Seal(nil, nonce, plain, []byte(downloadStateMagic))
	out := make([]byte, 0, len(downloadStateMagic)+len(nonce)+len(ciphertext))
	out = append(out, downloadStateMagic...)
	out = append(out, nonce...)
	out = append(out, ciphertext...)
	return out, nil
}

func decryptDownloadState(data, key []byte) (*downloadState, error) {
	if len(key) != vaultKeyLen {
		return nil, errors.New("下载状态解密密钥无效")
	}
	if len(data) < len(downloadStateMagic)+12+16 {
		return nil, errors.New("下载状态文件损坏")
	}
	if string(data[:len(downloadStateMagic)]) != downloadStateMagic {
		return nil, errors.New("不是本程序的下载状态文件")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := data[len(downloadStateMagic) : len(downloadStateMagic)+gcm.NonceSize()]
	ciphertext := data[len(downloadStateMagic)+gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, []byte(downloadStateMagic))
	if err != nil {
		return nil, errors.New("下载状态解密失败（账号库密钥不匹配或文件损坏）")
	}
	var state downloadState
	if err := json.Unmarshal(plain, &state); err != nil {
		return nil, fmt.Errorf("下载状态内容损坏: %w", err)
	}
	return &state, nil
}

func (a *App) loadDownloadState(accountID, jobID string) (*downloadState, error) {
	a.downloadStateMu.Lock()
	defer a.downloadStateMu.Unlock()
	key := a.uploadStateKey()
	if len(key) != vaultKeyLen {
		return nil, os.ErrNotExist
	}
	path := a.downloadStatePath(accountID, jobID)
	if path == "" {
		return nil, os.ErrNotExist
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	state, err := decryptDownloadState(data, key)
	if err != nil {
		return nil, err
	}
	if state.Version != downloadStateVersion {
		return nil, fmt.Errorf("不支持的下载状态版本: %d", state.Version)
	}
	if state.AccountID != accountID || state.JobID != jobID {
		return nil, errors.New("下载状态与账号/任务不匹配")
	}
	if state.Total <= 0 || state.Offset < 0 || state.Offset > state.Total {
		return nil, errors.New("下载状态进度异常")
	}
	if state.FileID == "" || state.LocalPath == "" || state.TempPath == "" {
		return nil, errors.New("下载状态缺少必要字段")
	}
	return state, nil
}

func (a *App) saveDownloadState(state *downloadState) error {
	if state == nil {
		return errors.New("下载状态为空")
	}
	key := a.uploadStateKey()
	if len(key) != vaultKeyLen {
		return nil
	}
	if state.Version == 0 {
		state.Version = downloadStateVersion
	}
	if state.Created == "" {
		state.Created = time.Now().Format(time.RFC3339)
	}
	state.Updated = time.Now().Format(time.RFC3339)

	a.downloadStateMu.Lock()
	defer a.downloadStateMu.Unlock()
	path := a.downloadStatePath(state.AccountID, state.JobID)
	if path == "" {
		return errors.New("下载状态目录或任务 ID 不可用")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("无法创建下载状态目录: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	data, err := encryptDownloadState(state, key)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("无法写入下载状态: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("写入下载状态失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("同步下载状态失败: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("关闭下载状态失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("保存下载状态失败: %w", err)
	}
	return nil
}

func (a *App) removeDownloadState(accountID, jobID string) {
	a.downloadStateMu.Lock()
	defer a.downloadStateMu.Unlock()
	path := a.downloadStatePath(accountID, jobID)
	if path != "" {
		_ = os.Remove(path)
		_ = os.Remove(path + ".tmp")
	}
}

func (a *App) removeAccountDownloads(accountID string) {
	a.downloadStateMu.Lock()
	defer a.downloadStateMu.Unlock()
	dir := a.downloadDir(accountID)
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func (a *App) setDownloadResumable(state *downloadState) {
	if state == nil || state.JobID == "" {
		return
	}
	copy := *state
	a.downloadMu.Lock()
	if a.downloadResumable == nil {
		a.downloadResumable = make(map[string]*downloadState)
	}
	a.downloadResumable[state.JobID] = &copy
	a.downloadMu.Unlock()
}

func (a *App) clearDownloadResumable(jobID string) {
	a.downloadMu.Lock()
	delete(a.downloadResumable, jobID)
	a.downloadMu.Unlock()
}

func downloadStatusFromState(state *downloadState) downloadStatus {
	percent := 0.0
	if state.Total > 0 {
		percent = float64(state.Offset) / float64(state.Total) * 100
		if percent > 100 {
			percent = 100
		}
	}
	message := "上次下载中断，可继续。"
	if state.LastError != "" {
		message = "上次下载失败：" + state.LastError + "。可继续。"
	}
	return downloadStatus{
		JobID:        state.JobID,
		AccountID:    state.AccountID,
		AccountLabel: state.AccountLabel,
		FileID:       state.FileID,
		FileName:     state.FileName,
		LocalPath:    state.LocalPath,
		TempPath:     state.TempPath,
		Active:       false,
		Resumable:    true,
		Phase:        "resumable",
		Percent:      percent,
		Bytes:        state.Offset,
		Total:        state.Total,
		Speed:        "—",
		ETA:          "—",
		Message:      message,
		Error:        state.LastError,
		RemoteMD5:    state.RemoteMD5,
		LocalMD5:     state.LocalMD5,
		Started:      state.Created,
		Finished:     state.Updated,
		Updated:      state.Updated,
		LastActivity: state.Updated,
	}
}

func (a *App) loadResumableDownloads() {
	if a.stateDir == "" || len(a.uploadStateKey()) != vaultKeyLen {
		return
	}
	a.mu.Lock()
	known := make(map[string]bool, len(a.accounts))
	for _, account := range a.accounts {
		known[account.ID] = true
	}
	a.mu.Unlock()

	root := filepath.Join(filepath.Dir(a.stateDir), "downloads")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	loaded := make(map[string]*downloadState)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		accountID := entry.Name()
		dir := filepath.Join(root, accountID)
		if !validAccountID(accountID) || !known[accountID] {
			_ = os.RemoveAll(dir)
			continue
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, file := range files {
			if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
				continue
			}
			jobID := strings.TrimSuffix(file.Name(), ".json")
			state, err := a.loadDownloadState(accountID, jobID)
			if err != nil {
				log.Printf("移除无效下载状态 %s/%s: %v", accountID, file.Name(), err)
				_ = os.Remove(filepath.Join(dir, file.Name()))
				continue
			}
			copy := *state
			loaded[state.JobID] = &copy
		}
	}
	a.downloadMu.Lock()
	a.downloadResumable = loaded
	a.downloadMu.Unlock()
}

func (a *App) removeAllDownloadStates() {
	a.downloadStateMu.Lock()
	defer a.downloadStateMu.Unlock()
	root := filepath.Join(filepath.Dir(a.stateDir), "downloads")
	if a.stateDir != "" {
		_ = os.RemoveAll(root)
	}
	a.downloadMu.Lock()
	a.downloadResumable = make(map[string]*downloadState)
	a.downloadMu.Unlock()
}

func (a *App) downloadResumableSnapshot(jobID string) *downloadStatus {
	a.downloadMu.Lock()
	state := a.downloadResumable[jobID]
	var copy downloadState
	if state != nil {
		copy = *state
	}
	a.downloadMu.Unlock()
	if state == nil {
		return nil
	}
	s := downloadStatusFromState(&copy)
	return &s
}

func (a *App) downloadResumableSnapshots() []downloadStatus {
	a.downloadMu.Lock()
	states := make([]downloadState, 0, len(a.downloadResumable))
	for _, state := range a.downloadResumable {
		states = append(states, *state)
	}
	a.downloadMu.Unlock()
	out := make([]downloadStatus, 0, len(states))
	for i := range states {
		out = append(out, downloadStatusFromState(&states[i]))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Started != out[j].Started {
			return out[i].Started < out[j].Started
		}
		return out[i].JobID < out[j].JobID
	})
	return out
}
