package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFormatETA(t *testing.T) {
	if got := formatETA(3661); got != "1h01m" {
		t.Fatalf("formatETA(3661) = %q", got)
	}
	if got := formatETA(65); got != "1m05s" {
		t.Fatalf("formatETA(65) = %q", got)
	}
	if got := formatETA(0); got != "—" {
		t.Fatalf("formatETA(0) = %q", got)
	}
}

func TestHashLocalFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.bin")
	data := []byte("hello, integrity check")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	want := md5.Sum(data)
	j := &UploadJob{
		localPath: path,
		total:     int64(len(data)),
		ctx:       context.Background(),
	}
	got, err := j.hashLocalFile()
	if err != nil {
		t.Fatalf("hashLocalFile: %v", err)
	}
	if got != hex.EncodeToString(want[:]) {
		t.Fatalf("hash = %s, want %s", got, hex.EncodeToString(want[:]))
	}
}

func TestSourceUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.bin")
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if !sourceUnchanged(info, info) {
		t.Fatal("same file info should be unchanged")
	}
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(path, []byte("data2"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	if sourceUnchanged(info, after) {
		t.Fatal("changed file should be detected")
	}
}

func TestIsQuotaError(t *testing.T) {
	sample := `googleapi: Error 403: Quota exceeded for quota metric 'Queries' and limit 'Previous quota: Requests per minute' of service 'drive.googleapis.com' for consumer 'project_number:202264815644'. Details: [ { "@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "RATE_LIMIT_EXCEEDED" } ] , rateLimitExceeded`
	if !isQuotaError(sample) {
		t.Fatal("quota error not detected")
	}
	if isQuotaError("network timeout") {
		t.Fatal("false positive")
	}
}

func TestUploadStateSessionURLValidation(t *testing.T) {
	app := &App{
		stateDir:     t.TempDir(),
		stateKey:     []byte("0123456789abcdef0123456789abcdef"),
		driveAPIBase: "https://www.googleapis.com/drive/v3",
	}
	base := uploadState{
		Version:       uploadStateVersion,
		JobID:         "up_test",
		AccountID:     "acct_test",
		AccountLabel:  "测试",
		LocalPath:     "/tmp/big.bin",
		RemotePath:    "big.bin",
		TempName:      ".rclone-web-upload-test",
		Total:         100,
		Offset:        10,
		SourceSize:    100,
		SourceModTime: time.Now().UTC().Format(time.RFC3339Nano),
		Created:       time.Now().Format(time.RFC3339),
	}
	base.SessionURL = "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&upload_id=abc"
	if err := app.saveUploadState(&base); err != nil {
		t.Fatal(err)
	}
	if _, err := app.loadUploadState("acct_test", "up_test"); err != nil {
		t.Fatalf("valid Google session URL rejected: %v", err)
	}
	base.SessionURL = "https://evil.example/steal-token"
	if err := app.saveUploadState(&base); err != nil {
		t.Fatal(err)
	}
	if _, err := app.loadUploadState("acct_test", "up_test"); err == nil {
		t.Fatal("foreign session URL should be rejected")
	}
}

func TestUploadStateEncryptedAndLocked(t *testing.T) {
	dir := t.TempDir()
	app := &App{
		stateDir:     dir,
		stateKey:     []byte("0123456789abcdef0123456789abcdef"),
		driveAPIBase: "https://www.googleapis.com/drive/v3",
	}
	state := &uploadState{
		Version:       uploadStateVersion,
		JobID:         "up_encrypted",
		AccountID:     "acct_test",
		AccountLabel:  "测试",
		LocalPath:     "/tmp/big.bin",
		RemotePath:    "备份/big.bin",
		TempName:      ".rclone-web-upload-test",
		SessionURL:    "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&upload_id=abc",
		Total:         100,
		Offset:        10,
		SourceSize:    100,
		SourceModTime: time.Now().UTC().Format(time.RFC3339Nano),
		Created:       time.Now().Format(time.RFC3339),
	}
	if err := app.saveUploadState(state); err != nil {
		t.Fatal(err)
	}
	path := app.uploadStatePath("acct_test", "up_encrypted")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "session_url") || strings.Contains(string(data), "big.bin") || strings.Contains(string(data), "upload_id") {
		t.Fatal("upload state file is not encrypted")
	}
	locked := &App{stateDir: dir, driveAPIBase: "https://www.googleapis.com/drive/v3"}
	if _, err := locked.loadUploadState("acct_test", "up_encrypted"); err == nil {
		t.Fatal("locked app should not decrypt upload state")
	}
}

func TestUploadPausePhaseGuard(t *testing.T) {
	job := &UploadJob{active: true, phase: "finalizing"}
	if job.Pause() {
		t.Fatal("finalizing upload should not be pausable")
	}
	job.phase = "uploading"
	if !job.Pause() {
		t.Fatal("uploading upload should be pausable")
	}
}
