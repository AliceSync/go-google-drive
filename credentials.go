package main

import (
	"net/http"
	"strings"
)

type credentialsResponse struct {
	AccountID    string `json:"account_id,omitempty"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Builtin      bool   `json:"builtin"`
	Persistent   bool   `json:"persistent"`
}

func (a *App) handleAccountCredentials(w http.ResponseWriter, r *http.Request) {
	var req accountIDRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	a.mu.Lock()
	account, ok := a.findAccountLocked(strings.TrimSpace(req.AccountID))
	a.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, credentialsResponse{
		AccountID:    account.ID,
		ClientID:     account.ClientID,
		ClientSecret: account.ClientSecret,
		Builtin:      account.ClientID == "",
		Persistent:   account.Persistent,
	})
}

func (a *App) handleGlobalCredentials(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	vault := a.vault
	if vault == nil || !vault.Unlocked {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "请先解锁账号库"})
		return
	}
	clientID := vault.DefaultClientID
	clientSecret := vault.DefaultClientSecret
	a.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, credentialsResponse{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Builtin:      clientID == "",
	})
}
