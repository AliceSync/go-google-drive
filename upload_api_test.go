package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func apiPostJSON(t *testing.T, handler http.HandlerFunc, path string, payload any) (int, map[string]any) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func waitAppUpload(t *testing.T, app *App, accountID string, timeout time.Duration) uploadStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s := app.uploadSnapshotFor(accountID)
		if s != nil && !s.Active {
			return *s
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("upload did not finish; snapshot=%+v", app.uploadSnapshotFor(accountID))
	return uploadStatus{}
}

func TestUploadStartAPIAndStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(newFakeDrive().handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	local := filepath.Join(dir, "api.bin")
	if err := os.WriteFile(local, []byte("api upload"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _ := apiPostJSON(t, app.handleUploadStart, "/api/upload/start", map[string]any{
		"account_id": "acct_test",
		"local_path": local,
		"remote_dir": "备份",
		"overwrite":  false,
	})
	if code != http.StatusOK {
		t.Fatalf("start status=%d", code)
	}
	status := waitAppUpload(t, app, "acct_test", 10*time.Second)
	if status.Phase != "done" {
		t.Fatalf("phase=%s error=%s", status.Phase, status.Error)
	}
	view := app.status().Accounts[0]
	if view.Upload == nil || view.Upload.Phase != "done" {
		t.Fatalf("status upload=%+v", view.Upload)
	}
}

func TestUploadResumeAPIFromState(t *testing.T) {
	drive := newFakeDrive()
	server := httptest.NewServer(http.HandlerFunc(drive.handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	local := filepath.Join(dir, "resume-api.bin")
	total := int64(uploadChunkSize + 1024)
	data := make([]byte, total)
	for i := range data {
		data[i] = byte(i * 17)
	}
	if err := os.WriteFile(local, data, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(local)
	if err != nil {
		t.Fatal(err)
	}
	drive.mu.Lock()
	drive.nextID++
	sessionID := fmt.Sprintf("session%d", drive.nextID)
	drive.sessions[sessionID] = &fakeDriveSession{
		ID:     sessionID,
		Name:   ".rclone-web-upload-api-resume",
		Parent: "root",
		Total:  total,
		Data:   append([]byte(nil), data[:uploadChunkSize]...),
	}
	drive.mu.Unlock()
	state := &uploadState{
		Version:       uploadStateVersion,
		JobID:         uploadJobID("acct_test", local, "resume-api.bin"),
		AccountID:     "acct_test",
		AccountLabel:  "测试",
		LocalPath:     local,
		RemotePath:    "resume-api.bin",
		TempName:      ".rclone-web-upload-api-resume",
		ParentID:      "root",
		SessionURL:    server.URL + "/session/" + sessionID,
		Total:         total,
		Offset:        uploadChunkSize,
		SourceSize:    info.Size(),
		SourceModTime: fileModTimeString(info),
		Created:       time.Now().Format(time.RFC3339),
	}
	if err := app.saveUploadState(state); err != nil {
		t.Fatal(err)
	}
	app.loadResumableUploads()
	jobID := uploadJobID("acct_test", local, "resume-api.bin")
	if snap := app.resumableSnapshot(jobID); snap == nil || !snap.Resumable {
		t.Fatalf("resumable snapshot=%+v", snap)
	}
	code, _ := apiPostJSON(t, app.handleUploadResume, "/api/upload/resume", map[string]any{"account_id": "acct_test", "job_id": jobID})
	if code != http.StatusOK {
		t.Fatalf("resume status=%d", code)
	}
	status := waitAppUpload(t, app, "acct_test", 10*time.Second)
	if status.Phase != "done" {
		t.Fatalf("phase=%s error=%s", status.Phase, status.Error)
	}
	if snap := app.resumableSnapshot(jobID); snap != nil {
		t.Fatalf("resumable snapshot should be cleared: %+v", snap)
	}
}

func TestUploadPauseResumeAPI(t *testing.T) {
	drive := newFakeDrive()
	drive.chunkDelay = 150 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(drive.handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	local := filepath.Join(dir, "pause.bin")
	total := int64(uploadChunkSize*3 + 1024)
	data := make([]byte, total)
	for i := range data {
		data[i] = byte(i * 13)
	}
	if err := os.WriteFile(local, data, 0o600); err != nil {
		t.Fatal(err)
	}
	code, _ := apiPostJSON(t, app.handleUploadStart, "/api/upload/start", map[string]any{
		"account_id": "acct_test",
		"local_path": local,
		"remote_dir": "备份",
		"overwrite":  false,
	})
	if code != http.StatusOK {
		t.Fatalf("start status=%d", code)
	}
	code, _ = apiPostJSON(t, app.handleUploadPause, "/api/upload/pause", map[string]any{"account_id": "acct_test"})
	if code != http.StatusOK {
		t.Fatalf("pause status=%d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s := app.uploadSnapshotFor("acct_test")
		if s != nil && s.Paused {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s := app.uploadSnapshotFor("acct_test"); s == nil || !s.Paused {
		t.Fatalf("upload not paused: %+v", s)
	}
	code, _ = apiPostJSON(t, app.handleUploadResume, "/api/upload/resume", map[string]any{"account_id": "acct_test"})
	if code != http.StatusOK {
		t.Fatalf("resume status=%d", code)
	}
	status := waitAppUpload(t, app, "acct_test", 20*time.Second)
	if status.Phase != "done" {
		t.Fatalf("phase=%s error=%s", status.Phase, status.Error)
	}
}

func TestMultipleUploadsAPI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(newFakeDrive().handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	for i := 0; i < 2; i++ {
		local := filepath.Join(dir, fmt.Sprintf("api-multi-%d.bin", i))
		if err := os.WriteFile(local, []byte(fmt.Sprintf("api concurrent %d", i)), 0o600); err != nil {
			t.Fatal(err)
		}
		code, _ := apiPostJSON(t, app.handleUploadStart, "/api/upload/start", map[string]any{
			"account_id": "acct_test",
			"local_path": local,
			"remote_dir": "并发",
			"overwrite":  false,
		})
		if code != http.StatusOK {
			t.Fatalf("start %d status=%d", i, code)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		snapshots := app.uploadSnapshots()
		if len(snapshots) == 2 && !snapshots[0].Active && !snapshots[1].Active {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	view := app.status().Accounts[0]
	if len(view.Uploads) != 2 {
		t.Fatalf("expected 2 uploads, got %d", len(view.Uploads))
	}
	for _, snapshot := range view.Uploads {
		if snapshot.Phase != "done" {
			t.Fatalf("phase=%s error=%s", snapshot.Phase, snapshot.Error)
		}
		if snapshot.JobID == "" {
			t.Fatal("missing job id")
		}
	}
}

func TestUploadConcurrencyLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(newFakeDrive().handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	for i := 0; i < app.uploadConcurrency(); i++ {
		local := filepath.Join(dir, fmt.Sprintf("limit-%d.bin", i))
		if err := os.WriteFile(local, []byte("limit"), 0o600); err != nil {
			t.Fatal(err)
		}
		job, err := NewUploadJob(app, app.accounts[0], local, fmt.Sprintf("limit/%d.bin", i), false)
		if err != nil {
			t.Fatal(err)
		}
		app.uploads[job.state.JobID] = job
	}
	fifth := filepath.Join(dir, "limit-fifth.bin")
	if err := os.WriteFile(fifth, []byte("limit"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _ := apiPostJSON(t, app.handleUploadStart, "/api/upload/start", map[string]any{
		"account_id": "acct_test",
		"local_path": fifth,
		"remote_dir": "limit",
		"overwrite":  false,
	})
	if code != http.StatusConflict {
		t.Fatalf("expected conflict for fifth upload, got %d", code)
	}
}

func TestDeleteMountedAccountRejected(t *testing.T) {
	app := &App{
		state:    stateIdle,
		accounts: []Account{{ID: "acct_test", Label: "测试"}},
		mounts:   map[string]*accountMount{"acct_test": {accountID: "acct_test", state: mountStateMounted}},
	}
	code, out := apiPostJSON(t, app.handleDeleteAccount, "/api/accounts/delete", map[string]any{"account_id": "acct_test"})
	if code != http.StatusConflict {
		t.Fatalf("expected conflict deleting mounted account, got %d out=%v", code, out)
	}
}
