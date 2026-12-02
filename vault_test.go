package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVaultRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "accounts.enc")
	v := NewVault(path)
	if v.Exists {
		t.Fatal("new vault should not exist")
	}
	accounts := []Account{{
		ID:           "acct_111111111111",
		Label:        "个人",
		ClientID:     "custom-client-id.apps.googleusercontent.com",
		ClientSecret: "custom-client-secret",
		Config:       "[acct_111111111111]\ntype = local\n",
	}}
	if err := v.Create([]byte("correct horse battery"), accounts); err != nil {
		t.Fatalf("Create: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("vault mode = %o, want 600", fi.Mode().Perm())
	}

	wrong := NewVault(path)
	if err := wrong.Unlock([]byte("wrong password")); err == nil {
		t.Fatal("wrong password should fail")
	}
	if wrong.Unlocked {
		t.Fatal("wrong password should not unlock")
	}

	loaded := NewVault(path)
	if err := loaded.Unlock([]byte("correct horse battery")); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if !loaded.Unlocked || len(loaded.Accounts) != 1 {
		t.Fatalf("unexpected vault state: %+v", loaded)
	}
	if !loaded.Accounts[0].Persistent {
		t.Fatal("loaded account should be persistent")
	}
	if loaded.Accounts[0].ClientID != "custom-client-id.apps.googleusercontent.com" || loaded.Accounts[0].ClientSecret != "custom-client-secret" {
		t.Fatal("client ID/secret were not preserved in encrypted vault")
	}
	loaded.Accounts = append(loaded.Accounts, Account{
		ID:     "acct_222222222222",
		Label:  "工作",
		Config: "[acct_222222222222]\ntype = local\n",
	})
	if err := loaded.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	again := NewVault(path)
	if err := again.Unlock([]byte("correct horse battery")); err != nil {
		t.Fatalf("Unlock after save: %v", err)
	}
	if len(again.Accounts) != 2 {
		t.Fatalf("accounts = %d, want 2", len(again.Accounts))
	}
	if err := again.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("vault still exists after Reset: %v", err)
	}
}

func TestVaultRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("not a vault"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "accounts.enc")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	v := NewVault(link)
	if err := v.Unlock([]byte("password123")); err == nil {
		t.Fatal("symlink vault should be rejected")
	}
}

func TestVaultGlobalClient(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "accounts.enc")
	v := NewVault(path)
	if err := v.CreateWithClient([]byte("global-password"), nil, "global-id.apps.googleusercontent.com", "global-secret"); err != nil {
		t.Fatalf("CreateWithClient: %v", err)
	}
	loaded := NewVault(path)
	if err := loaded.Unlock([]byte("global-password")); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if loaded.DefaultClientID != "global-id.apps.googleusercontent.com" || loaded.DefaultClientSecret != "global-secret" {
		t.Fatalf("global client not preserved: %+v", loaded)
	}
}
