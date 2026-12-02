package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type driveListRequest struct {
	AccountID string `json:"account_id"`
	FolderID  string `json:"folder_id"`
	PageToken string `json:"page_token"`
}

const computersFolderID = "__computers__"

type driveListView struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	MimeType     string `json:"mime_type"`
	IsFolder     bool   `json:"is_folder"`
	Size         int64  `json:"size"`
	MD5          string `json:"md5"`
	ModifiedTime string `json:"modified_time"`
	Downloadable bool   `json:"downloadable"`
	NativeDoc    bool   `json:"native_doc"`
	Shortcut     bool   `json:"shortcut"`
	Virtual      bool   `json:"virtual,omitempty"`
	Thumbnail    bool   `json:"thumbnail,omitempty"`
}

type driveListResponse struct {
	AccountID     string          `json:"account_id"`
	FolderID      string          `json:"folder_id"`
	Files         []driveListView `json:"files"`
	NextPageToken string          `json:"next_page_token,omitempty"`
}

type driveMkdirRequest struct {
	AccountID string `json:"account_id"`
	ParentID  string `json:"parent_id"`
	Name      string `json:"name"`
}

type driveRenameRequest struct {
	AccountID string `json:"account_id"`
	FileID    string `json:"file_id"`
	Name      string `json:"name"`
}

type driveFileRequest struct {
	AccountID string `json:"account_id"`
	FileID    string `json:"file_id"`
}

func (a *App) accountForDrive(accountID string) (Account, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	account, ok := a.findAccountLocked(strings.TrimSpace(accountID))
	if !ok {
		return Account{}, fmt.Errorf("账号不存在")
	}
	return account, nil
}

func (a *App) driveClientFor(ctx context.Context, account Account) (*driveClient, error) {
	return newDriveClient(ctx, a, account)
}

func validateDriveName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("名称不能为空")
	}
	if len(name) > 255 {
		return fmt.Errorf("名称过长")
	}
	if name == "." || name == ".." {
		return fmt.Errorf("名称不合法")
	}
	if strings.ContainsAny(name, "/\\\r\n\x00") {
		return fmt.Errorf("名称不能包含 / \\ 或控制字符")
	}
	return nil
}

func driveViewFromFile(file driveFile) driveListView {
	isFolder := file.MimeType == "application/vnd.google-apps.folder"
	nativeDoc := strings.HasPrefix(file.MimeType, "application/vnd.google-apps.") && !isFolder
	shortcut := file.ShortcutDetails != nil
	return driveListView{
		ID:           file.ID,
		Name:         file.Name,
		MimeType:     file.MimeType,
		IsFolder:     isFolder,
		Size:         file.sizeInt(),
		MD5:          file.MD5,
		ModifiedTime: file.ModifiedTime,
		Downloadable: !isFolder && !nativeDoc && !shortcut && file.sizeInt() > 0,
		NativeDoc:    nativeDoc,
		Shortcut:     shortcut,
		Thumbnail:    file.ThumbnailLink != "",
	}
}

func (a *App) handleDriveList(w http.ResponseWriter, r *http.Request) {
	var req driveListRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	account, err := a.accountForDrive(req.AccountID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	client, err := a.driveClientFor(ctx, account)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "连接 Google Drive 失败: " + err.Error()})
		return
	}
	folderID := strings.TrimSpace(req.FolderID)
	if folderID == "" {
		folderID = client.rootID
	}
	if folderID == computersFolderID {
		files, err := client.listComputerFolders(ctx)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "读取 PC 目录失败: " + err.Error()})
			return
		}
		out := driveListResponse{AccountID: account.ID, FolderID: computersFolderID}
		for _, file := range files {
			out.Files = append(out.Files, driveViewFromFile(file))
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	files, next, err := client.listChildren(ctx, folderID, strings.TrimSpace(req.PageToken))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "读取云端目录失败: " + err.Error()})
		return
	}
	out := driveListResponse{AccountID: account.ID, FolderID: folderID, NextPageToken: next}
	if folderID == client.rootID && client.driveID == "" && strings.TrimSpace(req.PageToken) == "" {
		out.Files = append(out.Files, driveListView{
			ID:       computersFolderID,
			Name:     "计算机",
			MimeType: folderMimeType,
			IsFolder: true,
			Virtual:  true,
		})
	}
	for _, file := range files {
		out.Files = append(out.Files, driveViewFromFile(file))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleDriveThumbnail(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	enabled := a.systemConfig.ShowThumbnails
	a.mu.Unlock()
	if !enabled {
		http.Error(w, "缩略图已关闭", http.StatusForbidden)
		return
	}
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	fileID := strings.TrimSpace(r.URL.Query().Get("file_id"))
	if accountID == "" || fileID == "" {
		http.Error(w, "缺少账号或文件 ID", http.StatusBadRequest)
		return
	}
	account, err := a.accountForDrive(accountID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	client, err := a.driveClientFor(ctx, account)
	if err != nil {
		http.Error(w, "连接 Google Drive 失败", http.StatusBadGateway)
		return
	}
	file, err := client.getFile(ctx, fileID)
	if err != nil {
		http.Error(w, "读取缩略图信息失败", http.StatusBadGateway)
		return
	}
	if file.ThumbnailLink == "" {
		http.NotFound(w, r)
		return
	}
	resp, err := client.do(ctx, http.MethodGet, file.ThumbnailLink, nil, nil)
	if err != nil {
		http.Error(w, "读取缩略图失败", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		http.Error(w, "缩略图不可用", http.StatusNotFound)
		return
	}
	contentType := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(contentType, "image/") {
		http.Error(w, "缩略图格式不支持", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=600")
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 5<<20))
}

func (a *App) handleDriveMkdir(w http.ResponseWriter, r *http.Request) {
	var req driveMkdirRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	if err := validateDriveName(req.Name); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	account, err := a.accountForDrive(req.AccountID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	client, err := a.driveClientFor(ctx, account)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "连接 Google Drive 失败: " + err.Error()})
		return
	}
	parentID := strings.TrimSpace(req.ParentID)
	if parentID == "" {
		parentID = client.rootID
	}
	if parentID == computersFolderID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "不能直接在“计算机”虚拟目录下创建目录，请先进入具体计算机目录"})
		return
	}
	id, err := client.createFolder(ctx, parentID, strings.TrimSpace(req.Name))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "创建目录失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "name": strings.TrimSpace(req.Name), "parent_id": parentID})
}

func (a *App) handleDriveRename(w http.ResponseWriter, r *http.Request) {
	var req driveRenameRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.FileID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少文件 ID"})
		return
	}
	if strings.TrimSpace(req.FileID) == computersFolderID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "“计算机”是虚拟目录，不能重命名"})
		return
	}
	if err := validateDriveName(req.Name); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	account, err := a.accountForDrive(req.AccountID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	client, err := a.driveClientFor(ctx, account)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "连接 Google Drive 失败: " + err.Error()})
		return
	}
	file, err := client.renameFile(ctx, strings.TrimSpace(req.FileID), strings.TrimSpace(req.Name))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "重命名失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, driveViewFromFile(*file))
}

func (a *App) handleDriveDelete(w http.ResponseWriter, r *http.Request) {
	var req driveFileRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.FileID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少文件 ID"})
		return
	}
	if strings.TrimSpace(req.FileID) == computersFolderID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "“计算机”是虚拟目录，不能删除"})
		return
	}
	account, err := a.accountForDrive(req.AccountID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	client, err := a.driveClientFor(ctx, account)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "连接 Google Drive 失败: " + err.Error()})
		return
	}
	if err := client.deleteFile(ctx, strings.TrimSpace(req.FileID)); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "删除失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
