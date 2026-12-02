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
	"strings"
	"time"
)

const (
	uploadStateVersion = 1
	uploadStateMagic   = "GDPU1"
)

// uploadState is persisted under uploads/<accountID>/<jobID>.json and encrypted
// with the vault key. It contains no OAuth token, only the resumable session
// capability and upload metadata.
type uploadState struct {
	Version       int    `json:"version"`
	JobID         string `json:"job_id"`
	AccountID     string `json:"account_id"`
	AccountLabel  string `json:"account_label"`
	LocalPath     string `json:"local_path"`
	RemotePath    string `json:"remote_path"`
	TempName      string `json:"temp_name"`
	ParentID      string `json:"parent_id,omitempty"`
	SessionURL    string `json:"session_url,omitempty"`
	FileID        string `json:"file_id,omitempty"`
	Total         int64  `json:"total"`
	Offset        int64  `json:"offset"`
	SourceSize    int64  `json:"source_size"`
	SourceModTime string `json:"source_mod_time"`
	LocalMD5      string `json:"local_md5,omitempty"`
	RemoteMD5     string `json:"remote_md5,omitempty"`
	Overwrite     bool   `json:"overwrite"`
	LastError     string `json:"last_error,omitempty"`
	Created       string `json:"created"`
	Updated       string `json:"updated"`
}

func validJobID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\`+"\x00")
}

func uploadJobID(accountID, localPath, remotePath string) string {
	sum := sha256.Sum256([]byte(accountID + "\x00" + localPath + "\x00" + remotePath))
	return "up_" + hex.EncodeToString(sum[:8])
}

func (a *App) uploadDir(accountID string) string {
	if a.stateDir == "" || !validAccountID(accountID) {
		return ""
	}
	return filepath.Join(a.stateDir, accountID)
}

func (a *App) uploadStatePath(accountID, jobID string) string {
	dir := a.uploadDir(accountID)
	if dir == "" || !validJobID(jobID) {
		return ""
	}
	return filepath.Join(dir, jobID+".json")
}

func (a *App) uploadStateKey() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.stateKey) != vaultKeyLen {
		return nil
	}
	return append([]byte(nil), a.stateKey...)
}

func encryptUploadState(state *uploadState, key []byte) ([]byte, error) {
	if len(key) != vaultKeyLen {
		return nil, errors.New("上传状态加密密钥无效")
	}
	plain, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("序列化上传状态失败: %w", err)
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
	ciphertext := gcm.Seal(nil, nonce, plain, []byte(uploadStateMagic))
	out := make([]byte, 0, len(uploadStateMagic)+len(nonce)+len(ciphertext))
	out = append(out, uploadStateMagic...)
	out = append(out, nonce...)
	out = append(out, ciphertext...)
	return out, nil
}

func decryptUploadState(data, key []byte) (*uploadState, error) {
	if len(key) != vaultKeyLen {
		return nil, errors.New("上传状态解密密钥无效")
	}
	if len(data) < len(uploadStateMagic)+12+16 {
		return nil, errors.New("上传状态文件损坏")
	}
	if string(data[:len(uploadStateMagic)]) != uploadStateMagic {
		return nil, errors.New("不是本程序的上传状态文件")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := data[len(uploadStateMagic) : len(uploadStateMagic)+gcm.NonceSize()]
	ciphertext := data[len(uploadStateMagic)+gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, []byte(uploadStateMagic))
	if err != nil {
		return nil, errors.New("上传状态解密失败（账号库密钥不匹配或文件损坏）")
	}
	var state uploadState
	if err := json.Unmarshal(plain, &state); err != nil {
		return nil, fmt.Errorf("上传状态内容损坏: %w", err)
	}
	return &state, nil
}

func (a *App) loadUploadState(accountID, jobID string) (*uploadState, error) {
	a.uploadStateMu.Lock()
	defer a.uploadStateMu.Unlock()
	key := a.uploadStateKey()
	if len(key) != vaultKeyLen {
		return nil, os.ErrNotExist
	}
	path := a.uploadStatePath(accountID, jobID)
	if path == "" {
		return nil, os.ErrNotExist
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	state, err := decryptUploadState(data, key)
	if err != nil {
		return nil, err
	}
	if state.Version != uploadStateVersion {
		return nil, fmt.Errorf("不支持的上传状态版本: %d", state.Version)
	}
	if state.AccountID != accountID || state.JobID != jobID {
		return nil, errors.New("上传状态与账号/任务不匹配")
	}
	if state.Total < 0 || state.Offset < 0 || state.Offset > state.Total {
		return nil, errors.New("上传状态进度异常")
	}
	if state.LocalPath == "" || state.RemotePath == "" || state.TempName == "" {
		return nil, errors.New("上传状态缺少必要字段")
	}
	if state.SessionURL != "" && !a.validSessionURL(state.SessionURL) {
		return nil, errors.New("上传状态中的会话地址不合法")
	}
	return state, nil
}

func (a *App) saveUploadState(state *uploadState) error {
	if state == nil {
		return errors.New("上传状态为空")
	}
	key := a.uploadStateKey()
	if len(key) != vaultKeyLen {
		// Ephemeral accounts or a locked vault: keep the state only in memory.
		return nil
	}
	if state.Version == 0 {
		state.Version = uploadStateVersion
	}
	if state.Created == "" {
		state.Created = time.Now().Format(time.RFC3339)
	}
	state.Updated = time.Now().Format(time.RFC3339)

	a.uploadStateMu.Lock()
	defer a.uploadStateMu.Unlock()
	path := a.uploadStatePath(state.AccountID, state.JobID)
	if path == "" {
		return errors.New("上传状态目录或任务 ID 不可用")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("无法创建上传状态目录: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	data, err := encryptUploadState(state, key)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("无法写入上传状态: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("写入上传状态失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("同步上传状态失败: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("关闭上传状态失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("保存上传状态失败: %w", err)
	}
	return nil
}

func (a *App) removeUploadState(accountID, jobID string) {
	a.uploadStateMu.Lock()
	defer a.uploadStateMu.Unlock()
	path := a.uploadStatePath(accountID, jobID)
	if path != "" {
		_ = os.Remove(path)
		_ = os.Remove(path + ".tmp")
	}
}

func (a *App) removeAccountUploads(accountID string) {
	a.uploadStateMu.Lock()
	defer a.uploadStateMu.Unlock()
	dir := a.uploadDir(accountID)
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func (a *App) setResumable(state *uploadState) {
	if state == nil || state.JobID == "" {
		return
	}
	copy := *state
	a.uploadMu.Lock()
	if a.resumables == nil {
		a.resumables = make(map[string]*uploadState)
	}
	a.resumables[state.JobID] = &copy
	a.uploadMu.Unlock()
}

func (a *App) clearResumable(jobID string) {
	a.uploadMu.Lock()
	delete(a.resumables, jobID)
	a.uploadMu.Unlock()
}

func (a *App) resumableSnapshot(jobID string) *uploadStatus {
	a.uploadMu.Lock()
	state := a.resumables[jobID]
	var copy uploadState
	if state != nil {
		copy = *state
	}
	a.uploadMu.Unlock()
	if state == nil {
		return nil
	}
	s := uploadStatusFromState(&copy)
	return &s
}

func (a *App) resumableSnapshots() []uploadStatus {
	a.uploadMu.Lock()
	states := make([]uploadState, 0, len(a.resumables))
	for _, state := range a.resumables {
		states = append(states, *state)
	}
	a.uploadMu.Unlock()
	out := make([]uploadStatus, 0, len(states))
	for i := range states {
		out = append(out, uploadStatusFromState(&states[i]))
	}
	return out
}

func uploadStatusFromState(state *uploadState) uploadStatus {
	percent := 0.0
	if state.Total > 0 {
		percent = float64(state.Offset) / float64(state.Total) * 100
		if percent > 100 {
			percent = 100
		}
	}
	message := "上次上传中断，可继续。"
	if state.LastError != "" {
		message = "上次上传失败：" + state.LastError + "。可继续。"
	}
	return uploadStatus{
		JobID:         state.JobID,
		AccountID:     state.AccountID,
		AccountLabel:  state.AccountLabel,
		Active:        false,
		Resumable:     true,
		Phase:         "resumable",
		Percent:       percent,
		Bytes:         state.Offset,
		Total:         state.Total,
		Speed:         "—",
		ETA:           "—",
		Message:       message,
		Error:         state.LastError,
		QuotaExceeded: isQuotaError(state.LastError),
		LocalPath:     state.LocalPath,
		RemotePath:    state.RemotePath,
		LocalMD5:      state.LocalMD5,
		RemoteMD5:     state.RemoteMD5,
		Started:       state.Created,
		Finished:      state.Updated,
		Updated:       state.Updated,
		LastActivity:  state.Updated,
		ChunkSize:     uploadChunkSize,
	}
}

// loadResumableUploads decrypts states after the vault is unlocked. States for
// accounts that no longer exist are removed.
func (a *App) loadResumableUploads() {
	if a.stateDir == "" || len(a.uploadStateKey()) != vaultKeyLen {
		return
	}
	a.mu.Lock()
	known := make(map[string]bool, len(a.accounts))
	for _, account := range a.accounts {
		known[account.ID] = true
	}
	a.mu.Unlock()

	entries, err := os.ReadDir(a.stateDir)
	if err != nil {
		return
	}
	loaded := make(map[string]*uploadState)
	for _, entry := range entries {
		if !entry.IsDir() {
			if strings.HasSuffix(entry.Name(), ".json") || strings.HasSuffix(entry.Name(), ".json.tmp") {
				_ = os.Remove(filepath.Join(a.stateDir, entry.Name()))
			}
			continue
		}
		accountID := entry.Name()
		dir := filepath.Join(a.stateDir, accountID)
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
			state, err := a.loadUploadState(accountID, jobID)
			if err != nil {
				log.Printf("移除无效上传状态 %s/%s: %v", accountID, file.Name(), err)
				_ = os.Remove(filepath.Join(dir, file.Name()))
				continue
			}
			copy := *state
			loaded[state.JobID] = &copy
		}
	}
	a.uploadMu.Lock()
	a.resumables = loaded
	a.uploadMu.Unlock()
}

func (a *App) removeAllUploadStates() {
	a.uploadStateMu.Lock()
	defer a.uploadStateMu.Unlock()
	if a.stateDir != "" {
		entries, err := os.ReadDir(a.stateDir)
		if err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					_ = os.RemoveAll(filepath.Join(a.stateDir, entry.Name()))
					continue
				}
				if strings.HasSuffix(entry.Name(), ".json") || strings.HasSuffix(entry.Name(), ".json.tmp") {
					_ = os.Remove(filepath.Join(a.stateDir, entry.Name()))
				}
			}
		}
	}
	a.uploadMu.Lock()
	a.resumables = make(map[string]*uploadState)
	a.uploadMu.Unlock()
}
