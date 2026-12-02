package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestConcurrentLocalMounts verifies that two accounts can be mounted at the
// same time, each into its own directory below the shared mount root. It uses
// rclone's local backend so no Google credentials are needed.
func TestConcurrentLocalMounts(t *testing.T) {
	rclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone binary not present in PATH")
	}
	if _, err := exec.LookPath("fusermount3"); err != nil {
		t.Skip("fusermount3 not available")
	}
	if _, err := exec.LookPath("mountpoint"); err != nil {
		t.Skip("mountpoint not available")
	}
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "runtime")
	cacheDir := filepath.Join(dir, "cache")
	tmpDir := filepath.Join(dir, "tmp")
	configDir := filepath.Join(runtimeDir, "configs")
	for _, d := range []string{runtimeDir, cacheDir, tmpDir, configDir, filepath.Join(runtimeDir, ".config"), filepath.Join(runtimeDir, ".cache")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	app := &App{
		state:            stateIdle,
		statusMsg:        "test",
		mounts:           make(map[string]*accountMount),
		uploads:          make(map[string]*UploadJob),
		mountPath:        filepath.Join(dir, "GoogleDrive"),
		proxy:            "",
		binPath:          rclone,
		runtimeDir:       runtimeDir,
		configDir:        configDir,
		cacheDir:         cacheDir,
		tmpDir:           tmpDir,
		activeConfigPath: filepath.Join(runtimeDir, "active.conf"),
	}
	defer app.cleanup()

	if err := app.checkProxy(); err != nil {
		t.Skipf("proxy unavailable: %v", err)
	}

	accounts := make([]Account, 0, 2)
	for i, label := range []string{"账号一", "账号二"} {
		root := filepath.Join(dir, fmt.Sprintf("root%d", i))
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file%d.txt", i)), []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("acct_local%d", i)
		accounts = append(accounts, Account{
			ID:     id,
			Label:  label,
			Config: fmt.Sprintf("[%s]\ntype = alias\nremote = %s\n", id, root),
		})
	}

	app.accounts = accounts
	for _, account := range accounts {
		if err := app.startMount(account); err != nil {
			t.Fatalf("startMount(%s): %v", account.Label, err)
		}
	}

	deadline := time.Now().Add(mountWait)
	for time.Now().Before(deadline) {
		allMounted := true
		for _, account := range accounts {
			if app.mountState(account.ID) != mountStateMounted {
				allMounted = false
				break
			}
		}
		if allMounted {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for i, account := range accounts {
		if st := app.mountState(account.ID); st != mountStateMounted {
			t.Fatalf("%s state = %s", account.Label, st)
		}
		want := accountMountPath(app.mountPath, account.Label)
		if !isMountpoint(want) {
			t.Fatalf("%s is not a mountpoint: %s", account.Label, want)
		}
		entries, err := os.ReadDir(want)
		if err != nil {
			t.Fatalf("read %s: %v", want, err)
		}
		wantFile := fmt.Sprintf("file%d.txt", i)
		found := false
		for _, e := range entries {
			if e.Name() == wantFile {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s does not contain %s", want, wantFile)
		}
	}

	status := app.status()
	if status.State != stateMounted {
		t.Fatalf("status state = %s", status.State)
	}
	if len(status.Accounts) != 2 {
		t.Fatalf("status accounts = %d", len(status.Accounts))
	}
	for _, view := range status.Accounts {
		if view.MountState != string(mountStateMounted) {
			t.Fatalf("%s mount state = %s", view.Label, view.MountState)
		}
	}

	for _, account := range accounts {
		app.stopMount(account.ID)
		if isMountpoint(accountMountPath(app.mountPath, account.Label)) {
			t.Fatalf("%s still mounted after stop", account.Label)
		}
	}
}
