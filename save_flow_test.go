package main

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveDecisionCreatesVaultAndMounts(t *testing.T) {
	rclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone binary not present in PATH")
	}
	dir := t.TempDir()
	vaultPath := filepath.Join(dir, "vault.enc")
	runtimeDir := filepath.Join(dir, "runtime")
	mountPath := filepath.Join(dir, "mnt")
	for _, d := range []string{runtimeDir, filepath.Join(runtimeDir, ".config"), filepath.Join(runtimeDir, ".cache"), filepath.Join(runtimeDir, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	app := &App{
		state:            stateSavePrompt,
		statusMsg:        "test",
		vault:            NewVault(vaultPath),
		mountPath:        mountPath,
		proxy:            "",
		binPath:          rclone,
		runtimeDir:       runtimeDir,
		activeConfigPath: filepath.Join(runtimeDir, "active.conf"),
		cacheDir:         filepath.Join(runtimeDir, "cache"),
		tmpDir:           filepath.Join(runtimeDir, "tmp"),
	}
	app.pending = &pendingAccount{Account: Account{
		ID:     "acct_saveflow01",
		Label:  "保存流程测试",
		Config: "[acct_saveflow01]\ntype = local\n",
	}}
	body := `{"save":true,"password":"password-123456","confirm":"password-123456"}`
	req := httptest.NewRequest("POST", "/api/accounts/save", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	app.handleSaveDecision(w, req)
	if w.Code != 200 {
		t.Fatalf("save decision status=%d body=%s", w.Code, w.Body.String())
	}
	if len(app.accounts) != 1 || !app.accounts[0].Persistent {
		t.Fatalf("unexpected accounts: %+v", app.accounts)
	}
	app.cleanup()

	loaded := NewVault(vaultPath)
	if err := loaded.Unlock([]byte("password-123456")); err != nil {
		t.Fatalf("unlock saved vault: %v", err)
	}
	if len(loaded.Accounts) != 1 || loaded.Accounts[0].Label != "保存流程测试" {
		t.Fatalf("unexpected saved accounts: %+v", loaded.Accounts)
	}
}
