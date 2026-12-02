package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func addFakeFile(drive *fakeDrive, id, name, parent string, content []byte) *fakeDriveFile {
	sum := md5.Sum(content)
	file := &fakeDriveFile{
		ID:           id,
		Name:         name,
		Parent:       parent,
		MD5:          hex.EncodeToString(sum[:]),
		Size:         int64(len(content)),
		Content:      append([]byte(nil), content...),
		ModifiedTime: time.Now().UTC().Format(time.RFC3339),
	}
	drive.files[id] = file
	return file
}

func waitDownload(t *testing.T, app *App, jobID string, timeout time.Duration) downloadStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, s := range app.downloadSnapshots() {
			if s.JobID == jobID && !s.Active {
				return s
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("download did not finish: %+v", app.downloadSnapshots())
	return downloadStatus{}
}

func TestDriveBrowserOperations(t *testing.T) {
	drive := newFakeDrive()
	server := httptest.NewServer(http.HandlerFunc(drive.handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})

	addFakeFile(drive, "file1", "a.bin", "folder1", []byte("browser file"))
	drive.files["folder1"] = &fakeDriveFile{ID: "folder1", Name: "目录", Parent: "root", Folder: true, ModifiedTime: time.Now().UTC().Format(time.RFC3339)}

	code, out := apiPostJSON(t, app.handleDriveList, "/api/drive/list", map[string]any{"account_id": "acct_test", "folder_id": "folder1"})
	if code != http.StatusOK {
		t.Fatalf("list status=%d out=%v", code, out)
	}
	files, _ := out["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %v", out["files"])
	}

	code, out = apiPostJSON(t, app.handleDriveMkdir, "/api/drive/mkdir", map[string]any{"account_id": "acct_test", "parent_id": "root", "name": "新建目录"})
	if code != http.StatusOK || out["id"] == "" {
		t.Fatalf("mkdir status=%d out=%v", code, out)
	}

	code, out = apiPostJSON(t, app.handleDriveRename, "/api/drive/rename", map[string]any{"account_id": "acct_test", "file_id": "file1", "name": "b.bin"})
	if code != http.StatusOK || out["name"] != "b.bin" {
		t.Fatalf("rename status=%d out=%v", code, out)
	}

	code, _ = apiPostJSON(t, app.handleDriveDelete, "/api/drive/delete", map[string]any{"account_id": "acct_test", "file_id": "file1"})
	if code != http.StatusOK {
		t.Fatalf("delete status=%d", code)
	}
	if drive.files["file1"] != nil {
		t.Fatal("file still exists after delete")
	}
}

func TestDownloadToLocalAndMD5(t *testing.T) {
	drive := newFakeDrive()
	server := httptest.NewServer(http.HandlerFunc(drive.handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	content := bytes.Repeat([]byte("0123456789abcdef"), 64*1024)
	addFakeFile(drive, "file1", "big.bin", "root", content)
	dir := t.TempDir()

	code, out := apiPostJSON(t, app.handleDriveDownload, "/api/drive/download", map[string]any{
		"account_id": "acct_test",
		"file_id":    "file1",
		"local_dir":  dir,
		"overwrite":  false,
	})
	if code != http.StatusOK {
		t.Fatalf("download status=%d out=%v", code, out)
	}
	jobID, _ := out["job_id"].(string)
	if jobID == "" {
		t.Fatalf("missing job id: %v", out)
	}
	status := waitDownload(t, app, jobID, 10*time.Second)
	if status.Phase != "done" {
		t.Fatalf("phase=%s error=%s message=%s", status.Phase, status.Error, status.Message)
	}
	local := filepath.Join(dir, "big.bin")
	got, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatal("downloaded content mismatch")
	}
	sum := md5.Sum(got)
	if status.LocalMD5 != hex.EncodeToString(sum[:]) || status.LocalMD5 != status.RemoteMD5 {
		t.Fatalf("MD5 mismatch: local=%s remote=%s", status.LocalMD5, status.RemoteMD5)
	}
	if _, err := os.Stat(app.downloadStatePath("acct_test", jobID)); !os.IsNotExist(err) {
		t.Fatalf("download state still exists: %v", err)
	}
}

func TestDownloadResumeFromSavedState(t *testing.T) {
	drive := newFakeDrive()
	server := httptest.NewServer(http.HandlerFunc(drive.handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	content := bytes.Repeat([]byte("resume-download-"), 128*1024)
	file := addFakeFile(drive, "file1", "resume.bin", "root", content)
	dir := t.TempDir()
	finalPath := filepath.Join(dir, "resume.bin")
	jobID := downloadJobID("acct_test", "file1", finalPath)
	tempPath := filepath.Join(dir, ".gdrive-download-"+jobID+".part")
	offset := int64(len(content) / 2)
	if err := os.WriteFile(tempPath, content[:offset], 0o600); err != nil {
		t.Fatal(err)
	}
	state := &downloadState{
		Version:      downloadStateVersion,
		JobID:        jobID,
		AccountID:    "acct_test",
		AccountLabel: "测试",
		FileID:       "file1",
		FileName:     "resume.bin",
		LocalPath:    finalPath,
		TempPath:     tempPath,
		Total:        file.Size,
		Offset:       offset,
		RemoteMD5:    file.MD5,
		Created:      time.Now().Format(time.RFC3339),
	}
	if err := app.saveDownloadState(state); err != nil {
		t.Fatal(err)
	}
	app.loadResumableDownloads()
	if snap := app.downloadResumableSnapshot(jobID); snap == nil || !snap.Resumable {
		t.Fatalf("resumable snapshot=%+v", snap)
	}
	code, out := apiPostJSON(t, app.handleDownloadResume, "/api/drive/download/resume", map[string]any{"job_id": jobID})
	if code != http.StatusOK {
		t.Fatalf("resume status=%d out=%v", code, out)
	}
	status := waitDownload(t, app, jobID, 10*time.Second)
	if status.Phase != "done" {
		t.Fatalf("phase=%s error=%s", status.Phase, status.Error)
	}
	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatal("resumed content mismatch")
	}
}

func TestCredentialsReveal(t *testing.T) {
	app := &App{accounts: []Account{{
		ID:           "acct_test",
		Label:        "测试",
		ClientID:     "custom-id",
		ClientSecret: "custom-secret",
		Persistent:   true,
	}}}
	code, out := apiPostJSON(t, app.handleAccountCredentials, "/api/accounts/credentials", map[string]any{"account_id": "acct_test"})
	if code != http.StatusOK || out["client_id"] != "custom-id" || out["client_secret"] != "custom-secret" {
		t.Fatalf("credentials status=%d out=%v", code, out)
	}
	app.vault = &Vault{Unlocked: true, DefaultClientID: "global-id", DefaultClientSecret: "global-secret"}
	code, out = apiPostJSON(t, app.handleGlobalCredentials, "/api/settings/global-credentials", map[string]any{})
	if code != http.StatusOK || out["client_id"] != "global-id" || out["client_secret"] != "global-secret" {
		t.Fatalf("global credentials status=%d out=%v", code, out)
	}
}

func TestDownloadConcurrencyLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(newFakeDrive().handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	for i := 0; i < app.downloadConcurrency(); i++ {
		local := filepath.Join(dir, fmt.Sprintf("d-%d.bin", i))
		state := &downloadState{
			Version:      downloadStateVersion,
			JobID:        fmt.Sprintf("dl_%d", i),
			AccountID:    "acct_test",
			AccountLabel: "测试",
			FileID:       fmt.Sprintf("file%d", i),
			FileName:     fmt.Sprintf("d-%d.bin", i),
			LocalPath:    local,
			TempPath:     local + ".part",
			Total:        100,
			Offset:       0,
			Created:      time.Now().Format(time.RFC3339),
		}
		job := &DownloadJob{app: app, account: app.accounts[0], state: state, active: true, phase: "downloading"}
		app.downloads[state.JobID] = job
	}
	code, _ := apiPostJSON(t, app.handleDriveDownload, "/api/drive/download", map[string]any{
		"account_id": "acct_test",
		"file_id":    "missing",
		"local_dir":  dir,
	})
	if code != http.StatusConflict {
		t.Fatalf("expected conflict, got %d", code)
	}
}

func TestDownloadStateEncryptedAndLocked(t *testing.T) {
	dir := t.TempDir()
	app := &App{stateDir: filepath.Join(dir, "uploads"), stateKey: []byte("0123456789abcdef0123456789abcdef")}
	if err := os.MkdirAll(app.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	state := &downloadState{
		Version:      downloadStateVersion,
		JobID:        "dl_encrypted",
		AccountID:    "acct_test",
		AccountLabel: "测试",
		FileID:       "file1",
		FileName:     "secret-name.bin",
		LocalPath:    filepath.Join(dir, "secret-name.bin"),
		TempPath:     filepath.Join(dir, ".gdrive-download-dl_encrypted.part"),
		Total:        100,
		Offset:       10,
		RemoteMD5:    "abc",
		Created:      time.Now().Format(time.RFC3339),
	}
	if err := app.saveDownloadState(state); err != nil {
		t.Fatal(err)
	}
	path := app.downloadStatePath("acct_test", "dl_encrypted")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("secret-name.bin")) || bytes.Contains(data, []byte("file1")) || bytes.Contains(data, []byte("download")) {
		t.Fatal("download state file is not encrypted")
	}
	locked := &App{stateDir: app.stateDir}
	if _, err := locked.loadDownloadState("acct_test", "dl_encrypted"); err == nil {
		t.Fatal("locked app should not decrypt download state")
	}
}

func TestDownloadPausePhaseGuard(t *testing.T) {
	job := &DownloadJob{active: true, phase: "finalizing"}
	if job.Pause() {
		t.Fatal("finalizing download should not be pausable")
	}
	job.phase = "downloading"
	if !job.Pause() {
		t.Fatal("downloading download should be pausable")
	}
}

func TestDownloadRemoveFinishedTask(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(newFakeDrive().handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	job := &DownloadJob{
		app:     app,
		account: app.accounts[0],
		state: &downloadState{
			JobID:     "dl_finished",
			AccountID: "acct_test",
			FileName:  "done.bin",
			LocalPath: filepath.Join(t.TempDir(), "done.bin"),
		},
	}
	app.downloads["dl_finished"] = job
	code, _ := apiPostJSON(t, app.handleDownloadRemove, "/api/drive/download/remove", map[string]any{"job_id": "dl_finished"})
	if code != http.StatusOK {
		t.Fatalf("remove status=%d", code)
	}
	if _, ok := app.downloads["dl_finished"]; ok {
		t.Fatal("finished download task was not removed")
	}
}
