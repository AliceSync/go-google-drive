package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeDriveFile struct {
	ID           string
	Name         string
	Parent       string
	MD5          string
	Size         int64
	Folder       bool
	Content      []byte
	ModifiedTime string
}

type fakeDriveSession struct {
	ID     string
	Name   string
	Parent string
	Total  int64
	Data   []byte
}

type fakeDrive struct {
	mu            sync.Mutex
	files         map[string]*fakeDriveFile
	sessions      map[string]*fakeDriveSession
	nextID        int
	chunkDelay    time.Duration
	failNextChunk bool
}

func newFakeDrive() *fakeDrive {
	return &fakeDrive{
		files:    make(map[string]*fakeDriveFile),
		sessions: make(map[string]*fakeDriveSession),
	}
}

var (
	fakeNameRe   = regexp.MustCompile(`name = '((?:\\.|[^'])*)'`)
	fakeParentRe = regexp.MustCompile(`'([^']+)' in parents`)
	fakeRangeRe  = regexp.MustCompile(`bytes (\d+)-(\d+)/(\d+)`)
	fakeStarRe   = regexp.MustCompile(`bytes \*/(\d+)`)
)

func fakeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

func fakeFileJSON(file *fakeDriveFile) map[string]any {
	mime := "application/octet-stream"
	if file.Folder {
		mime = folderMimeType
	}
	return map[string]any{
		"id":           file.ID,
		"name":         file.Name,
		"size":         strconv.FormatInt(file.Size, 10),
		"md5Checksum":  file.MD5,
		"mimeType":     mime,
		"modifiedTime": file.ModifiedTime,
	}
}

func (f *fakeDrive) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
		var meta struct {
			Name    string   `json:"name"`
			Parents []string `json:"parents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&meta); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		total, _ := strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64)
		f.nextID++
		id := fmt.Sprintf("session%d", f.nextID)
		parent := "root"
		if len(meta.Parents) > 0 {
			parent = meta.Parents[0]
		}
		f.sessions[id] = &fakeDriveSession{ID: id, Name: meta.Name, Parent: parent, Total: total}
		w.Header().Set("Location", "http://"+r.Host+"/session/"+id)
		w.WriteHeader(http.StatusOK)
		return

	case strings.HasPrefix(r.URL.Path, "/session/"):
		id := strings.TrimPrefix(r.URL.Path, "/session/")
		session := f.sessions[id]
		if session == nil {
			http.Error(w, "upload session not found", http.StatusNotFound)
			return
		}
		contentRange := r.Header.Get("Content-Range")
		if f.failNextChunk && strings.HasPrefix(contentRange, "bytes ") && !strings.HasPrefix(contentRange, "bytes */") {
			f.failNextChunk = false
			if hijacker, ok := w.(http.Hijacker); ok {
				conn, _, err := hijacker.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "simulated network interruption", http.StatusInternalServerError)
			return
		}
		if m := fakeStarRe.FindStringSubmatch(contentRange); len(m) == 2 {
			if int64(len(session.Data)) == session.Total {
				file := f.completeSession(session)
				fakeJSON(w, http.StatusOK, fakeFileJSON(file))
				return
			}
			if len(session.Data) > 0 {
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(session.Data)-1))
			}
			w.WriteHeader(308)
			return
		}
		m := fakeRangeRe.FindStringSubmatch(contentRange)
		if len(m) != 4 {
			http.Error(w, "bad content range", http.StatusBadRequest)
			return
		}
		start, _ := strconv.ParseInt(m[1], 10, 64)
		total, _ := strconv.ParseInt(m[3], 10, 64)
		if start != int64(len(session.Data)) || total != session.Total {
			http.Error(w, "bad offset", http.StatusBadRequest)
			return
		}
		chunk, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if f.chunkDelay > 0 {
			time.Sleep(f.chunkDelay)
		}
		session.Data = append(session.Data, chunk...)
		if int64(len(session.Data)) < session.Total {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(session.Data)-1))
			w.WriteHeader(308)
			return
		}
		file := f.completeSession(session)
		fakeJSON(w, http.StatusOK, fakeFileJSON(file))
		return

	case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
		q := r.URL.Query().Get("q")
		name := ""
		if m := fakeNameRe.FindStringSubmatch(q); len(m) == 2 {
			name = strings.ReplaceAll(strings.ReplaceAll(m[1], `\'`, `'`), `\\`, `\`)
		}
		parent := ""
		if m := fakeParentRe.FindStringSubmatch(q); len(m) == 2 {
			parent = m[1]
		}
		folderOnly := strings.Contains(q, folderMimeType)
		files := make([]map[string]any, 0)
		for _, file := range f.files {
			if file.Parent != parent {
				continue
			}
			if name != "" && file.Name != name {
				continue
			}
			if folderOnly && !file.Folder {
				continue
			}
			files = append(files, fakeFileJSON(file))
		}
		fakeJSON(w, http.StatusOK, map[string]any{"files": files})
		return

	case r.Method == http.MethodPost && r.URL.Path == "/drive/v3/files":
		var meta struct {
			Name     string   `json:"name"`
			MimeType string   `json:"mimeType"`
			Parents  []string `json:"parents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&meta); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.nextID++
		parent := "root"
		if len(meta.Parents) > 0 {
			parent = meta.Parents[0]
		}
		file := &fakeDriveFile{
			ID:     fmt.Sprintf("folder%d", f.nextID),
			Name:   meta.Name,
			Parent: parent,
			Folder: meta.MimeType == folderMimeType,
		}
		f.files[file.ID] = file
		fakeJSON(w, http.StatusOK, fakeFileJSON(file))
		return

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/") && r.URL.Query().Get("alt") == "media":
		id := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
		file := f.files[id]
		if file == nil {
			http.Error(w, "file not found", http.StatusNotFound)
			return
		}
		content := file.Content
		start := int64(0)
		status := http.StatusOK
		if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
			if !strings.HasPrefix(rangeHeader, "bytes=") {
				http.Error(w, "bad range", http.StatusBadRequest)
				return
			}
			value := strings.TrimPrefix(rangeHeader, "bytes=")
			if idx := strings.IndexByte(value, '-'); idx >= 0 {
				value = value[:idx]
			}
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil || parsed < 0 {
				http.Error(w, "bad range", http.StatusBadRequest)
				return
			}
			start = parsed
			if start >= int64(len(content)) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(content)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(content)-1, len(content)))
			status = http.StatusPartialContent
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(content)-int(start)))
		w.WriteHeader(status)
		_, _ = w.Write(content[start:])
		return

	case strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
		id := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
		file := f.files[id]
		if file == nil {
			http.Error(w, "file not found", http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodPatch:
			var meta struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&meta); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			file.Name = meta.Name
			fakeJSON(w, http.StatusOK, fakeFileJSON(file))
			return
		case http.MethodGet:
			fakeJSON(w, http.StatusOK, fakeFileJSON(file))
			return
		case http.MethodDelete:
			delete(f.files, id)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	http.Error(w, "not found", http.StatusNotFound)
}

func (f *fakeDrive) completeSession(session *fakeDriveSession) *fakeDriveFile {
	sum := md5.Sum(session.Data)
	id := fmt.Sprintf("file%d", f.nextID)
	f.nextID++
	file := &fakeDriveFile{
		ID:      id,
		Name:    session.Name,
		Parent:  session.Parent,
		MD5:     hex.EncodeToString(sum[:]),
		Size:    int64(len(session.Data)),
		Content: append([]byte(nil), session.Data...),
	}
	f.files[id] = file
	delete(f.sessions, session.ID)
	return file
}

func testUploadApp(t *testing.T, server *httptest.Server, account Account) *App {
	t.Helper()
	account.Persistent = true
	dir := t.TempDir()
	app := &App{
		state:             stateIdle,
		accounts:          []Account{account},
		stateKey:          []byte("0123456789abcdef0123456789abcdef"),
		uploads:           make(map[string]*UploadJob),
		resumables:        make(map[string]*uploadState),
		downloads:         make(map[string]*DownloadJob),
		downloadResumable: make(map[string]*downloadState),
		stateDir:          filepath.Join(dir, "uploads"),
		configDir:         filepath.Join(dir, "configs"),
		runtimeDir:        dir,
		proxy:             "",
		driveAPIBase:      server.URL + "/drive/v3",
		driveUploadBase:   server.URL + "/upload/drive/v3",
	}
	if err := os.MkdirAll(app.configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(app.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return app
}

func testAccountConfig() string {
	return `[acct_test]
type = drive
token = {"access_token":"test-token","token_type":"Bearer","refresh_token":"test-refresh","expiry":"2099-01-01T00:00:00Z"}
`
}

func waitJob(t *testing.T, job *UploadJob, timeout time.Duration) uploadStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !job.IsActive() {
			return job.Snapshot()
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("upload job did not finish; snapshot=%+v", job.Snapshot())
	return uploadStatus{}
}

func TestUploadResumableDriveAPI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(newFakeDrive().handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	local := filepath.Join(dir, "small.bin")
	data := []byte("hello resumable drive api")
	if err := os.WriteFile(local, data, 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := NewUploadJob(app, app.accounts[0], local, "备份/small.bin", false)
	if err != nil {
		t.Fatal(err)
	}
	app.uploads[job.state.JobID] = job
	go job.Run()
	status := waitJob(t, job, 10*time.Second)
	if status.Phase != "done" {
		t.Fatalf("phase=%s error=%s message=%s", status.Phase, status.Error, status.Message)
	}
	if status.LocalMD5 == "" || status.LocalMD5 != status.RemoteMD5 {
		t.Fatalf("MD5 mismatch: local=%s remote=%s", status.LocalMD5, status.RemoteMD5)
	}
	if _, err := os.Stat(app.uploadStatePath("acct_test", job.state.JobID)); !os.IsNotExist(err) {
		t.Fatalf("upload state still exists: %v", err)
	}
}

func TestUploadResumeFromSavedState(t *testing.T) {
	drive := newFakeDrive()
	server := httptest.NewServer(http.HandlerFunc(drive.handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	local := filepath.Join(dir, "big.bin")
	total := int64(uploadChunkSize + 1024*1024)
	data := make([]byte, total)
	for i := range data {
		data[i] = byte(i * 31)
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
		Name:   ".rclone-web-upload-resume",
		Parent: "root",
		Total:  total,
		Data:   append([]byte(nil), data[:uploadChunkSize]...),
	}
	drive.mu.Unlock()

	state := &uploadState{
		Version:       uploadStateVersion,
		JobID:         uploadJobID("acct_test", local, "big.bin"),
		AccountID:     "acct_test",
		AccountLabel:  "测试",
		LocalPath:     local,
		RemotePath:    "big.bin",
		TempName:      ".rclone-web-upload-resume",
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
	app.setResumable(state)

	job, err := NewUploadJob(app, app.accounts[0], local, "big.bin", false)
	if err != nil {
		t.Fatal(err)
	}
	app.uploads[job.state.JobID] = job
	go job.Run()
	status := waitJob(t, job, 20*time.Second)
	if status.Phase != "done" {
		t.Fatalf("phase=%s error=%s message=%s", status.Phase, status.Error, status.Message)
	}
	if status.LocalMD5 == "" || status.LocalMD5 != status.RemoteMD5 {
		t.Fatalf("MD5 mismatch: local=%s remote=%s", status.LocalMD5, status.RemoteMD5)
	}
	drive.mu.Lock()
	defer drive.mu.Unlock()
	found := false
	for _, file := range drive.files {
		if file.Name == "big.bin" && file.Size == total {
			found = true
			sum := md5.Sum(file.Content)
			if hex.EncodeToString(sum[:]) != status.LocalMD5 {
				t.Fatalf("fake drive content MD5 mismatch")
			}
		}
	}
	if !found {
		t.Fatal("final file not found in fake drive")
	}
}

func TestUploadPauseResumeCancel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(newFakeDrive().handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	local := filepath.Join(dir, "small.bin")
	if err := os.WriteFile(local, []byte("pause resume cancel"), 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := NewUploadJob(app, app.accounts[0], local, "small.bin", false)
	if err != nil {
		t.Fatal(err)
	}
	job.Pause()
	if snap := job.Snapshot(); !snap.Paused || snap.Phase != "paused" {
		t.Fatalf("pause snapshot=%+v", snap)
	}
	job.Resume()
	if snap := job.Snapshot(); snap.Paused || snap.Phase != "uploading" {
		t.Fatalf("resume snapshot=%+v", snap)
	}
	job.Cancel()
	app.uploads[job.state.JobID] = job
	go job.Run()
	waitJob(t, job, 10*time.Second)
	if _, err := os.Stat(app.uploadStatePath("acct_test", job.state.JobID)); !os.IsNotExist(err) {
		t.Fatalf("canceled upload state still exists: %v", err)
	}
}

func TestMultipleConcurrentUploadsSameAccount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(newFakeDrive().handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	jobs := make([]*UploadJob, 0, 2)
	for i := 0; i < 2; i++ {
		local := filepath.Join(dir, fmt.Sprintf("multi-%d.bin", i))
		if err := os.WriteFile(local, []byte(fmt.Sprintf("concurrent upload %d", i)), 0o600); err != nil {
			t.Fatal(err)
		}
		job, err := NewUploadJob(app, app.accounts[0], local, fmt.Sprintf("并发/multi-%d.bin", i), false)
		if err != nil {
			t.Fatal(err)
		}
		app.uploads[job.state.JobID] = job
		jobs = append(jobs, job)
	}
	for _, job := range jobs {
		go job.Run()
	}
	for _, job := range jobs {
		status := waitJob(t, job, 10*time.Second)
		if status.Phase != "done" {
			t.Fatalf("phase=%s error=%s", status.Phase, status.Error)
		}
		if status.LocalMD5 == "" || status.LocalMD5 != status.RemoteMD5 {
			t.Fatalf("MD5 mismatch: local=%s remote=%s", status.LocalMD5, status.RemoteMD5)
		}
		if _, err := os.Stat(app.uploadStatePath("acct_test", job.state.JobID)); !os.IsNotExist(err) {
			t.Fatalf("upload state still exists for %s", job.state.JobID)
		}
	}
}

func TestUploadNetworkInterruptionRetry(t *testing.T) {
	drive := newFakeDrive()
	drive.failNextChunk = true
	server := httptest.NewServer(http.HandlerFunc(drive.handler))
	defer server.Close()
	app := testUploadApp(t, server, Account{ID: "acct_test", Label: "测试", Config: testAccountConfig()})
	dir := t.TempDir()
	local := filepath.Join(dir, "network.bin")
	if err := os.WriteFile(local, []byte("network interruption retry"), 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := NewUploadJob(app, app.accounts[0], local, "network.bin", false)
	if err != nil {
		t.Fatal(err)
	}
	app.uploads[job.state.JobID] = job
	go job.Run()
	status := waitJob(t, job, 10*time.Second)
	if status.Phase != "done" {
		t.Fatalf("phase=%s error=%s message=%s", status.Phase, status.Error, status.Message)
	}
	if status.RetryCount == 0 {
		t.Fatalf("expected at least one retry, got %+v", status)
	}
	if status.LocalMD5 == "" || status.LocalMD5 != status.RemoteMD5 {
		t.Fatalf("MD5 mismatch: local=%s remote=%s", status.LocalMD5, status.RemoteMD5)
	}
}
