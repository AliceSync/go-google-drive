package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListComputerFolders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/files" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query().Get("q")
		if !strings.Contains(q, "mimeType = 'application/vnd.google-apps.folder'") || !strings.Contains(q, "trashed = false") {
			t.Errorf("unexpected query %q", q)
		}
		if r.URL.Query().Get("corpora") != "user" {
			t.Errorf("corpora = %q, want user", r.URL.Query().Get("corpora"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"files": []map[string]any{
				{"id": "root", "name": "root", "mimeType": folderMimeType, "ownedByMe": true, "parents": []string{}},
				{"id": "laptop", "name": "笔记本", "mimeType": folderMimeType, "ownedByMe": true, "parents": []string{}},
				{"id": "nested", "name": "子目录", "mimeType": folderMimeType, "ownedByMe": true, "parents": []string{"laptop"}},
				{"id": "shared", "name": "共享目录", "mimeType": folderMimeType, "ownedByMe": false, "parents": []string{}},
				{"id": "desktop", "name": "台式机", "mimeType": folderMimeType, "ownedByMe": true, "parents": []string{}},
			},
		})
	}))
	defer server.Close()

	client := &driveClient{
		app:        &App{},
		token:      oauthToken{AccessToken: "test-token"},
		httpClient: server.Client(),
		baseURL:    server.URL,
	}
	files, err := client.listComputerFolders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].ID != "laptop" || files[1].ID != "desktop" {
		t.Fatalf("unexpected computer folders: %+v", files)
	}
}

func TestHandleDriveListComputersVirtualFolder(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		files := []map[string]any{}
		if strings.Contains(q, "mimeType = '"+folderMimeType+"'") {
			files = []map[string]any{
				{"id": "laptop", "name": "笔记本", "mimeType": folderMimeType, "ownedByMe": true, "parents": []string{}},
			}
		} else {
			files = []map[string]any{
				{"id": "file1", "name": "文档.txt", "mimeType": "text/plain", "size": "12", "parents": []string{"root"}},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": files})
	}))
	defer server.Close()

	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})

	code, out := apiPostJSON(t, app.handleDriveList, "/api/drive/list", map[string]any{
		"account_id": "acct_test", "folder_id": "", "page_token": "",
	})
	if code != http.StatusOK {
		t.Fatalf("root list status=%d out=%v", code, out)
	}
	files, _ := out["files"].([]any)
	if len(files) != 2 {
		t.Fatalf("root files = %+v, want virtual folder + one file", files)
	}
	first, _ := files[0].(map[string]any)
	if first["virtual"] != true || first["name"] != "计算机" {
		t.Fatalf("first root item = %+v, want virtual Computers folder", first)
	}

	code, out = apiPostJSON(t, app.handleDriveList, "/api/drive/list", map[string]any{
		"account_id": "acct_test", "folder_id": computersFolderID, "page_token": "",
	})
	if code != http.StatusOK {
		t.Fatalf("computers list status=%d out=%v", code, out)
	}
	files, _ = out["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("computers files = %+v, want one computer folder", files)
	}
	first, _ = files[0].(map[string]any)
	if first["id"] != "laptop" || first["name"] != "笔记本" {
		t.Fatalf("computer folder = %+v", first)
	}
}

func TestComputersVirtualFolderIsReadOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
	}))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})

	cases := []struct {
		name    string
		handler http.HandlerFunc
		payload map[string]any
	}{
		{"mkdir", app.handleDriveMkdir, map[string]any{"account_id": "acct_test", "parent_id": computersFolderID, "name": "新目录"}},
		{"rename", app.handleDriveRename, map[string]any{"account_id": "acct_test", "file_id": computersFolderID, "name": "改名"}},
		{"delete", app.handleDriveDelete, map[string]any{"account_id": "acct_test", "file_id": computersFolderID}},
		{"download", app.handleDriveDownload, map[string]any{"account_id": "acct_test", "file_id": computersFolderID, "local_dir": t.TempDir()}},
	}
	for _, tc := range cases {
		code, _ := apiPostJSON(t, tc.handler, "/api/drive/"+tc.name, tc.payload)
		if code != http.StatusBadRequest {
			t.Errorf("%s status=%d, want 400", tc.name, code)
		}
	}
}

func TestDriveThumbnailProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/files/file1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "file1", "name": "a.png", "mimeType": "image/png",
				"thumbnailLink": "http://" + r.Host + "/thumb",
			})
		case "/drive/v3/files/file2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "file2", "name": "b.txt", "mimeType": "text/plain",
			})
		case "/thumb":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("png-data"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	app.systemConfig.ShowThumbnails = true

	req := httptest.NewRequest(http.MethodGet, "/api/drive/thumbnail?account_id=acct_test&file_id=file1", nil)
	rec := httptest.NewRecorder()
	app.handleDriveThumbnail(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "png-data" {
		t.Fatalf("thumbnail status=%d body=%q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/drive/thumbnail?account_id=acct_test&file_id=file2", nil)
	rec = httptest.NewRecorder()
	app.handleDriveThumbnail(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("no-thumbnail status=%d, want 404", rec.Code)
	}
}

func TestDriveViewThumbnailFlag(t *testing.T) {
	if view := driveViewFromFile(driveFile{ID: "f", Name: "a.png", MimeType: "image/png", ThumbnailLink: "https://example/thumb"}); !view.Thumbnail {
		t.Fatal("thumbnail flag was not set")
	}
	if view := driveViewFromFile(driveFile{ID: "f", Name: "a.txt", MimeType: "text/plain"}); view.Thumbnail {
		t.Fatal("thumbnail flag should be false without a link")
	}
}

func TestDriveThumbnailDisabled(t *testing.T) {
	app := &App{systemConfig: defaultSystemConfig()}
	app.systemConfig.ShowThumbnails = false
	req := httptest.NewRequest(http.MethodGet, "/api/drive/thumbnail?account_id=acct_test&file_id=file1", nil)
	rec := httptest.NewRecorder()
	app.handleDriveThumbnail(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled thumbnail status=%d, want 403", rec.Code)
	}
}
