package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// errSessionExpired means Google no longer knows the resumable upload session.
var errSessionExpired = errors.New("Google 上传会话已过期")

type oauthToken struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	Expiry       string `json:"expiry"`
}

func (t oauthToken) expired(now time.Time) bool {
	if t.Expiry == "" {
		return false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		exp, err := time.Parse(layout, t.Expiry)
		if err != nil {
			continue
		}
		return now.Add(2 * time.Minute).After(exp)
	}
	return false
}

type parsedAccountConfig struct {
	Token              oauthToken
	ClientID           string
	ClientSecret       string
	RootFolderID       string
	TeamDrive          string
	ServiceAccountFile string
}

func parseAccountConfig(raw string) (*parsedAccountConfig, error) {
	cfg := &parsedAccountConfig{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch key {
		case "token":
			if err := json.Unmarshal([]byte(value), &cfg.Token); err != nil {
				return nil, fmt.Errorf("解析 OAuth token 失败: %w", err)
			}
		case "client_id":
			cfg.ClientID = value
		case "client_secret":
			cfg.ClientSecret = value
		case "root_folder_id":
			cfg.RootFolderID = value
		case "team_drive":
			cfg.TeamDrive = value
		case "service_account_file":
			cfg.ServiceAccountFile = value
		}
	}
	if cfg.ServiceAccountFile != "" {
		return nil, errors.New("当前账号使用服务账号，暂不支持断点续传上传")
	}
	if cfg.Token.AccessToken == "" {
		return nil, errors.New("账号配置缺少 OAuth access_token，请重新授权")
	}
	return cfg, nil
}

func (a *App) updateAccountConfig(accountID, config string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	idx := -1
	for i := range a.accounts {
		if a.accounts[i].ID == accountID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	a.accounts[idx].Config = config
	if !a.accounts[idx].Persistent || a.vault == nil || !a.vault.Unlocked {
		return
	}
	for i := range a.vault.Accounts {
		if a.vault.Accounts[i].ID == accountID {
			a.vault.Accounts[i].Config = config
			if err := a.vault.Save(); err != nil {
				log.Printf("保存刷新后的 OAuth token 失败: %v", err)
			}
			return
		}
	}
}

// refreshAccountToken asks rclone to refresh the OAuth token. This works for
// both custom and rclone's built-in Google client IDs because rclone owns the
// refresh logic and writes the new token back to its config file.
func (a *App) refreshAccountToken(ctx context.Context, account Account, force bool) (*parsedAccountConfig, error) {
	a.tokenRefreshMu.Lock()
	defer a.tokenRefreshMu.Unlock()

	configPath, err := a.configPathFor(account)
	if err != nil {
		return nil, err
	}
	var raw string
	var cfg *parsedAccountConfig
	a.configMu.Lock()
	err = func() error {
		data, err := os.ReadFile(configPath)
		if err != nil {
			return fmt.Errorf("无法读取账号配置: %w", err)
		}
		raw = string(data)
		cfg, err = parseAccountConfig(raw)
		if err != nil {
			return err
		}
		if !force && !cfg.Token.expired(time.Now()) {
			return nil
		}
		refreshCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if err := a.runRcloneContext(refreshCtx, configPath, "about", account.ID+":"); err != nil {
			return fmt.Errorf("刷新 Google OAuth token 失败: %w", err)
		}
		data, err = os.ReadFile(configPath)
		if err != nil {
			return fmt.Errorf("刷新后无法读取账号配置: %w", err)
		}
		raw = string(data)
		refreshed, err := parseAccountConfig(raw)
		if err != nil {
			return err
		}
		if refreshed.Token.AccessToken == cfg.Token.AccessToken {
			return errors.New("刷新后 token 未变化，请重新授权该账号")
		}
		cfg = refreshed
		return nil
	}()
	if err == nil && cfg != nil {
		a.updateAccountConfig(account.ID, raw)
	}
	a.configMu.Unlock()
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

type driveFile struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Size            string   `json:"size"`
	MD5             string   `json:"md5Checksum"`
	MimeType        string   `json:"mimeType"`
	ModifiedTime    string   `json:"modifiedTime"`
	Parents         []string `json:"parents"`
	OwnedByMe       bool     `json:"ownedByMe"`
	ThumbnailLink   string   `json:"thumbnailLink"`
	ShortcutDetails *struct {
		TargetID       string `json:"targetId"`
		TargetMimeType string `json:"targetMimeType"`
	} `json:"shortcutDetails"`
}

func (f driveFile) sizeInt() int64 {
	n, _ := strconv.ParseInt(f.Size, 10, 64)
	return n
}

type driveAPIError struct {
	Status  int
	Message string
	Reasons []string
}

func (e *driveAPIError) Error() string {
	msg := fmt.Sprintf("Google Drive API 错误 (%d): %s", e.Status, e.Message)
	if len(e.Reasons) > 0 {
		msg += " [" + strings.Join(e.Reasons, ", ") + "]"
	}
	return msg
}

func parseDriveError(resp *http.Response) error {
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	de := &driveAPIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(data))}
	var obj struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &obj) == nil && obj.Error.Message != "" {
		de.Message = obj.Error.Message
		for _, item := range obj.Error.Errors {
			if item.Reason != "" {
				de.Reasons = append(de.Reasons, item.Reason)
			}
		}
	}
	if de.Message == "" {
		de.Message = resp.Status
	}
	return de
}

func isNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return true
	}
	return false
}

func isRetryableDriveError(err error) bool {
	var de *driveAPIError
	if errors.As(err, &de) {
		return de.Status == 401 || de.Status == 408 || de.Status == 429 || de.Status >= 500
	}
	return false
}

func isPermanentDriveError(err error) bool {
	var de *driveAPIError
	if errors.As(err, &de) {
		if de.Status == 401 || de.Status == 408 || de.Status == 429 || de.Status >= 500 {
			return false
		}
		if de.Status == 403 && isQuotaError(de.Error()) {
			return false
		}
		return true
	}
	return false
}

// validSessionURL prevents a tampered upload state file from redirecting the
// OAuth bearer token to an arbitrary host. In production the only allowed host
// is the configured Drive API host (www.googleapis.com).
func (a *App) validSessionURL(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.User != nil || u.Fragment != "" {
		return false
	}
	base := a.driveAPIBase
	if base == "" {
		base = "https://www.googleapis.com/drive/v3"
	}
	b, err := url.Parse(base)
	if err != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, b.Scheme) || !strings.EqualFold(u.Host, b.Host) {
		return false
	}
	return true
}

type driveClient struct {
	app        *App
	account    Account
	token      oauthToken
	httpClient *http.Client
	baseURL    string
	uploadURL  string
	rootID     string
	driveID    string
}

func newDriveClient(ctx context.Context, app *App, account Account) (*driveClient, error) {
	configPath, err := app.configPathFor(account)
	if err != nil {
		return nil, err
	}
	app.configMu.Lock()
	raw, err := os.ReadFile(configPath)
	app.configMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("无法读取账号配置: %w", err)
	}
	cfg, err := parseAccountConfig(string(raw))
	if err != nil {
		return nil, err
	}
	if cfg.Token.expired(time.Now()) {
		cfg, err = app.refreshAccountToken(ctx, account, false)
		if err != nil {
			return nil, err
		}
	}
	httpClient, err := newDriveHTTPClient(app.proxy)
	if err != nil {
		return nil, err
	}
	baseURL := app.driveAPIBase
	if baseURL == "" {
		baseURL = "https://www.googleapis.com/drive/v3"
	}
	uploadURL := app.driveUploadBase
	if uploadURL == "" {
		uploadURL = "https://www.googleapis.com/upload/drive/v3"
	}
	rootID := cfg.RootFolderID
	if rootID == "" {
		if cfg.TeamDrive != "" {
			rootID = cfg.TeamDrive
		} else {
			rootID = "root"
		}
	}
	return &driveClient{
		app:        app,
		account:    account,
		token:      cfg.Token,
		httpClient: httpClient,
		baseURL:    strings.TrimRight(baseURL, "/"),
		uploadURL:  strings.TrimRight(uploadURL, "/"),
		rootID:     rootID,
		driveID:    cfg.TeamDrive,
	}, nil
}

func (c *driveClient) refreshToken(ctx context.Context) error {
	cfg, err := c.app.refreshAccountToken(ctx, c.account, true)
	if err != nil {
		return err
	}
	c.token = cfg.Token
	return nil
}

func (c *driveClient) do(ctx context.Context, method, rawURL string, headers map[string]string, body []byte, progress ...func(int)) (*http.Response, error) {
	var onRead func(int)
	if len(progress) > 0 {
		onRead = progress[0]
	}
	for attempt := 0; attempt < 2; attempt++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		if onRead != nil && reader != nil {
			reader = &countingReader{reader: reader, fn: onRead}
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
		if err != nil {
			return nil, err
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		req.Header.Set("Authorization", "Bearer "+c.token.AccessToken)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusUnauthorized {
			return resp, nil
		}
		_ = resp.Body.Close()
		if attempt == 1 {
			return nil, errors.New("Google API 返回 401，刷新 token 后仍被拒绝，请重新授权该账号")
		}
		if err := c.refreshToken(ctx); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("Google API 认证失败")
}

func (c *driveClient) filesParams() url.Values {
	params := url.Values{}
	params.Set("supportsAllDrives", "true")
	params.Set("includeItemsFromAllDrives", "true")
	if c.driveID != "" {
		params.Set("corpora", "drive")
		params.Set("driveId", c.driveID)
	} else {
		params.Set("corpora", "user")
	}
	return params
}

func escapeDriveQuery(value string) string {
	return strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(value)
}

func decodeDriveJSON(resp *http.Response, value any) error {
	defer resp.Body.Close()
	dec := json.NewDecoder(io.LimitReader(resp.Body, 2<<20))
	return dec.Decode(value)
}

func (c *driveClient) listFiles(ctx context.Context, parent, name string, folderOnly bool) ([]driveFile, error) {
	q := fmt.Sprintf("name = '%s' and '%s' in parents and trashed = false", escapeDriveQuery(name), escapeDriveQuery(parent))
	if folderOnly {
		q += " and mimeType = 'application/vnd.google-apps.folder'"
	}
	params := c.filesParams()
	params.Set("q", q)
	params.Set("fields", "files(id,name,size,md5Checksum,mimeType)")
	params.Set("pageSize", "1000")

	var all []driveFile
	pageToken := ""
	for page := 0; page < 10; page++ {
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		resp, err := c.do(ctx, http.MethodGet, c.baseURL+"/files?"+params.Encode(), nil, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, parseDriveError(resp)
		}
		var out struct {
			Files         []driveFile `json:"files"`
			NextPageToken string      `json:"nextPageToken"`
		}
		if err := decodeDriveJSON(resp, &out); err != nil {
			return nil, fmt.Errorf("解析云端文件列表失败: %w", err)
		}
		all = append(all, out.Files...)
		if out.NextPageToken == "" {
			break
		}
		pageToken = out.NextPageToken
	}
	return all, nil
}

func (c *driveClient) listChildren(ctx context.Context, parentID, pageToken string) ([]driveFile, string, error) {
	q := fmt.Sprintf("'%s' in parents and trashed = false", escapeDriveQuery(parentID))
	params := c.filesParams()
	params.Set("q", q)
	params.Set("fields", "nextPageToken,files(id,name,size,md5Checksum,mimeType,modifiedTime,parents,shortcutDetails,thumbnailLink)")
	params.Set("pageSize", "200")
	params.Set("orderBy", "folder,name")
	if pageToken != "" {
		params.Set("pageToken", pageToken)
	}
	resp, err := c.do(ctx, http.MethodGet, c.baseURL+"/files?"+params.Encode(), nil, nil)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", parseDriveError(resp)
	}
	var out struct {
		Files         []driveFile `json:"files"`
		NextPageToken string      `json:"nextPageToken"`
	}
	if err := decodeDriveJSON(resp, &out); err != nil {
		return nil, "", fmt.Errorf("解析云端目录失败: %w", err)
	}
	return out.Files, out.NextPageToken, nil
}

// listComputerFolders finds Google Drive "Computers" backup folders.
//
// The Drive API has no direct endpoint for the web UI's "Computers" area
// (Google issue tracker 172775993). Computer folders are returned as orphaned
// folders: they have no parents. We therefore scan owned folders and keep the
// ones without parents. This is a best-effort workaround, not an official API.
func (c *driveClient) listComputerFolders(ctx context.Context) ([]driveFile, error) {
	params := c.filesParams()
	params.Set("q", "mimeType = '"+folderMimeType+"' and trashed = false")
	params.Set("fields", "nextPageToken,files(id,name,size,md5Checksum,mimeType,modifiedTime,parents,ownedByMe)")
	params.Set("pageSize", "1000")
	params.Set("orderBy", "name")

	var all []driveFile
	pageToken := ""
	for page := 0; page < 50; page++ {
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		resp, err := c.do(ctx, http.MethodGet, c.baseURL+"/files?"+params.Encode(), nil, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, parseDriveError(resp)
		}
		var out struct {
			Files         []driveFile `json:"files"`
			NextPageToken string      `json:"nextPageToken"`
		}
		if err := decodeDriveJSON(resp, &out); err != nil {
			return nil, fmt.Errorf("解析计算机列表失败: %w", err)
		}
		for _, file := range out.Files {
			if file.ID == "root" || file.ID == "appDataFolder" {
				continue
			}
			if file.OwnedByMe && len(file.Parents) == 0 {
				all = append(all, file)
			}
		}
		if out.NextPageToken == "" {
			break
		}
		pageToken = out.NextPageToken
	}
	return all, nil
}

func (c *driveClient) download(ctx context.Context, fileID string, offset int64) (*http.Response, error) {
	params := url.Values{}
	params.Set("alt", "media")
	params.Set("supportsAllDrives", "true")
	headers := map[string]string{}
	if offset > 0 {
		headers["Range"] = fmt.Sprintf("bytes=%d-", offset)
	}
	return c.do(ctx, http.MethodGet, c.baseURL+"/files/"+url.PathEscape(fileID)+"?"+params.Encode(), headers, nil)
}

func (c *driveClient) findFolder(ctx context.Context, parent, name string) (string, error) {
	files, err := c.listFiles(ctx, parent, name, true)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", nil
	}
	return files[0].ID, nil
}

func (c *driveClient) createFolder(ctx context.Context, parent, name string) (string, error) {
	meta := map[string]any{
		"name":     name,
		"mimeType": "application/vnd.google-apps.folder",
		"parents":  []string{parent},
	}
	body, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	params := url.Values{}
	params.Set("supportsAllDrives", "true")
	params.Set("fields", "id,name")
	resp, err := c.do(ctx, http.MethodPost, c.baseURL+"/files?"+params.Encode(), map[string]string{"Content-Type": "application/json; charset=UTF-8"}, body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", parseDriveError(resp)
	}
	var out driveFile
	if err := decodeDriveJSON(resp, &out); err != nil {
		return "", fmt.Errorf("解析新建目录结果失败: %w", err)
	}
	if out.ID == "" {
		return "", errors.New("Google Drive 未返回新目录 ID")
	}
	return out.ID, nil
}

func (c *driveClient) resolveFolderPath(ctx context.Context, remoteDir string) (string, error) {
	parent := c.rootID
	remoteDir = strings.Trim(strings.ReplaceAll(remoteDir, "\\", "/"), "/")
	if remoteDir == "" || remoteDir == "." {
		return parent, nil
	}
	for _, component := range strings.Split(remoteDir, "/") {
		if component == "" {
			continue
		}
		id, err := c.findFolder(ctx, parent, component)
		if err != nil {
			return "", err
		}
		if id == "" {
			id, err = c.createFolder(ctx, parent, component)
			if err != nil {
				return "", err
			}
		}
		parent = id
	}
	return parent, nil
}

func (c *driveClient) createResumableSession(ctx context.Context, parentID, name string, size int64) (string, error) {
	meta := map[string]any{
		"name":     name,
		"parents":  []string{parentID},
		"mimeType": "application/octet-stream",
	}
	body, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	params := url.Values{}
	params.Set("uploadType", "resumable")
	params.Set("supportsAllDrives", "true")
	params.Set("fields", "id,name,size,md5Checksum,mimeType,thumbnailLink")
	headers := map[string]string{
		"Content-Type":            "application/json; charset=UTF-8",
		"X-Upload-Content-Type":   "application/octet-stream",
		"X-Upload-Content-Length": strconv.FormatInt(size, 10),
	}
	resp, err := c.do(ctx, http.MethodPost, c.uploadURL+"/files?"+params.Encode(), headers, body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", parseDriveError(resp)
	}
	_ = resp.Body.Close()
	location := resp.Header.Get("Location")
	if location == "" {
		return "", errors.New("Google Drive 未返回断点续传会话地址")
	}
	if !c.app.validSessionURL(location) {
		return "", errors.New("Google Drive 返回的断点续传会话地址不合法")
	}
	return location, nil
}

func parseRangeOffset(header string) (int64, bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, false
	}
	header = strings.TrimPrefix(header, "bytes=")
	parts := strings.SplitN(header, "-", 2)
	if len(parts) != 2 {
		return 0, false
	}
	end, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil || end < 0 {
		return 0, false
	}
	return end + 1, true
}

func (c *driveClient) querySession(ctx context.Context, sessionURL string, total int64) (*driveFile, int64, error) {
	if !c.app.validSessionURL(sessionURL) {
		return nil, 0, errors.New("上传会话地址不合法")
	}
	headers := map[string]string{
		"Content-Range": fmt.Sprintf("bytes */%d", total),
	}
	resp, err := c.do(ctx, http.MethodPut, sessionURL, headers, []byte{})
	if err != nil {
		return nil, 0, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var file driveFile
		if err := decodeDriveJSON(resp, &file); err != nil {
			return nil, 0, fmt.Errorf("解析上传结果失败: %w", err)
		}
		return &file, total, nil
	case 308:
		offset, _ := parseRangeOffset(resp.Header.Get("Range"))
		_ = resp.Body.Close()
		return nil, offset, nil
	case http.StatusNotFound, http.StatusGone:
		_ = resp.Body.Close()
		return nil, 0, errSessionExpired
	default:
		return nil, 0, parseDriveError(resp)
	}
}

func (c *driveClient) uploadChunk(ctx context.Context, sessionURL string, chunk []byte, start, total int64, onRead func(int)) (*driveFile, int64, error) {
	if !c.app.validSessionURL(sessionURL) {
		return nil, start, errors.New("上传会话地址不合法")
	}
	end := start + int64(len(chunk)) - 1
	headers := map[string]string{
		"Content-Type":  "application/octet-stream",
		"Content-Range": fmt.Sprintf("bytes %d-%d/%d", start, end, total),
	}
	resp, err := c.do(ctx, http.MethodPut, sessionURL, headers, chunk, onRead)
	if err != nil {
		return nil, start, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var file driveFile
		if err := decodeDriveJSON(resp, &file); err != nil {
			return nil, start, fmt.Errorf("解析上传结果失败: %w", err)
		}
		return &file, total, nil
	case 308:
		offset, ok := parseRangeOffset(resp.Header.Get("Range"))
		_ = resp.Body.Close()
		if !ok {
			offset = start + int64(len(chunk))
		}
		return nil, offset, nil
	case http.StatusNotFound, http.StatusGone:
		_ = resp.Body.Close()
		return nil, start, errSessionExpired
	default:
		return nil, start, parseDriveError(resp)
	}
}

func (c *driveClient) deleteFile(ctx context.Context, fileID string) error {
	params := url.Values{}
	params.Set("supportsAllDrives", "true")
	resp, err := c.do(ctx, http.MethodDelete, c.baseURL+"/files/"+url.PathEscape(fileID)+"?"+params.Encode(), nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil
	}
	return parseDriveError(resp)
}

func (c *driveClient) renameFile(ctx context.Context, fileID, name string) (*driveFile, error) {
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return nil, err
	}
	params := url.Values{}
	params.Set("supportsAllDrives", "true")
	params.Set("fields", "id,name,size,md5Checksum,mimeType,thumbnailLink")
	resp, err := c.do(ctx, http.MethodPatch, c.baseURL+"/files/"+url.PathEscape(fileID)+"?"+params.Encode(), map[string]string{"Content-Type": "application/json; charset=UTF-8"}, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, parseDriveError(resp)
	}
	var file driveFile
	if err := decodeDriveJSON(resp, &file); err != nil {
		return nil, fmt.Errorf("解析重命名结果失败: %w", err)
	}
	return &file, nil
}

func (c *driveClient) getFile(ctx context.Context, fileID string) (*driveFile, error) {
	params := url.Values{}
	params.Set("supportsAllDrives", "true")
	params.Set("fields", "id,name,size,md5Checksum,mimeType,thumbnailLink")
	resp, err := c.do(ctx, http.MethodGet, c.baseURL+"/files/"+url.PathEscape(fileID)+"?"+params.Encode(), nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, parseDriveError(resp)
	}
	var file driveFile
	if err := decodeDriveJSON(resp, &file); err != nil {
		return nil, fmt.Errorf("解析文件信息失败: %w", err)
	}
	return &file, nil
}

func (c *driveClient) cancelSession(ctx context.Context, sessionURL string) {
	if sessionURL == "" || !c.app.validSessionURL(sessionURL) {
		return
	}
	resp, err := c.do(ctx, http.MethodDelete, sessionURL, nil, nil)
	if err == nil {
		_ = resp.Body.Close()
	}
}

type countingReader struct {
	reader io.Reader
	fn     func(int)
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 && r.fn != nil {
		r.fn(n)
	}
	return n, err
}

func newDriveHTTPClient(proxy string) (*http.Client, error) {
	transport := &http.Transport{
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 10 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   2,
	}
	if proxy != "" {
		dial, err := newSOCKS5DialContext(proxy, 10*time.Second)
		if err != nil {
			return nil, err
		}
		transport.DialContext = dial
	}
	return &http.Client{Transport: transport}, nil
}

// newSOCKS5DialContext implements a minimal SOCKS5 client so Drive API calls
// use the same proxy as rclone without adding third-party dependencies.
func newSOCKS5DialContext(proxyURL string, timeout time.Duration) (func(context.Context, string, string) (net.Conn, error), error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("代理地址无效: %w", err)
	}
	if u.Scheme != "socks5" && u.Scheme != "socks5h" {
		return nil, fmt.Errorf("代理协议必须是 socks5:// 或 socks5h://")
	}
	proxyAddr := u.Host
	if proxyAddr == "" {
		return nil, errors.New("代理地址缺少主机和端口")
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialer := net.Dialer{Timeout: timeout}
		conn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
		if err != nil {
			return nil, fmt.Errorf("连接 SOCKS5 代理失败: %w", err)
		}
		if deadline, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(deadline)
		}
		if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS5 握手失败: %w", err)
		}
		reply := make([]byte, 2)
		if _, err := io.ReadFull(conn, reply); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS5 握手响应失败: %w", err)
		}
		if reply[0] != 0x05 || reply[1] != 0x00 {
			_ = conn.Close()
			return nil, errors.New("SOCKS5 代理不支持无认证连接")
		}
		host, portText, err := net.SplitHostPort(addr)
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("目标地址无效: %w", err)
		}
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			_ = conn.Close()
			return nil, fmt.Errorf("目标端口无效: %q", portText)
		}
		request := []byte{0x05, 0x01, 0x00}
		if ip := net.ParseIP(host); ip != nil {
			if ip4 := ip.To4(); ip4 != nil {
				request = append(request, 0x01)
				request = append(request, ip4...)
			} else {
				request = append(request, 0x04)
				request = append(request, ip.To16()...)
			}
		} else {
			if len(host) > 255 {
				_ = conn.Close()
				return nil, errors.New("目标域名过长")
			}
			request = append(request, 0x03, byte(len(host)))
			request = append(request, []byte(host)...)
		}
		request = append(request, byte(port>>8), byte(port))
		if _, err := conn.Write(request); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS5 连接请求失败: %w", err)
		}
		head := make([]byte, 4)
		if _, err := io.ReadFull(conn, head); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS5 连接响应失败: %w", err)
		}
		if head[0] != 0x05 {
			_ = conn.Close()
			return nil, errors.New("SOCKS5 响应版本异常")
		}
		if head[1] != 0x00 {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS5 代理拒绝连接（code %d）", head[1])
		}
		switch head[3] {
		case 0x01:
			_, err = io.ReadFull(conn, make([]byte, 4+2))
		case 0x03:
			length := make([]byte, 1)
			if _, err = io.ReadFull(conn, length); err == nil {
				_, err = io.ReadFull(conn, make([]byte, int(length[0])+2))
			}
		case 0x04:
			_, err = io.ReadFull(conn, make([]byte, 16+2))
		default:
			err = errors.New("SOCKS5 响应地址类型异常")
		}
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS5 响应地址读取失败: %w", err)
		}
		_ = conn.SetDeadline(time.Time{})
		return conn, nil
	}, nil
}
