# Google Drive Panel

[中文 README](README.md)

A local-only Go web panel that mounts Google Drive through rclone. It supports:

- **Multiple Google accounts mounted concurrently**, each in its own directory;
- Account names are used as directory names (Chinese, letters, digits, spaces, underscores and hyphens; must be unique);
- Optional **encrypted local vault** so accounts survive restarts;
- Closing the browser does not stop the panel; mounts, uploads and downloads keep running;
- Tabbed UI: Accounts, Mounts, Uploads, Cloud, Settings and Logs;
- Multiple concurrent uploads per account with resume, pause/resume, live speed and ETA;
- Upload activity for files copied into mounted directories;
- Cloud metadata monitoring every 60 seconds (path, size, modification time);
- Browse, download, create directories, rename and delete cloud files without mounting;
- MD5 verification for uploads and downloads;
- Built-in **Chinese and English** UI; more languages can be added with the same dictionary pattern.

## Screenshots

Demo account and temporary user directory; for layout demonstration only.

| Accounts | Runtime settings |
| --- | --- |
| ![Accounts](docs/screenshots/en/01-accounts.png) | ![Runtime settings](docs/screenshots/en/02-runtime-settings.png) |

| Runtime notice | Security |
| --- | --- |
| ![Runtime notice](docs/screenshots/en/03-runtime-scan-notice.png) | ![Security](docs/screenshots/en/04-security.png) |

Chinese screenshots are used in [README.md](README.md).

## Browser and process lifecycle

- The browser is only the control UI. Closing the browser, sleeping the tab, locking the screen or a browser crash does not exit the panel.
- Closing the terminal window (SIGHUP) does not exit the panel either.
- Mounts, uploads and downloads run in the panel process (and rclone child processes), independent of the browser.
- Only **Exit panel**, Ctrl-C / SIGTERM, or an HTTP server failure stops the panel and cleans temporary data.
- Reopen the panel URL after closing the browser; the same process session token remains valid.

## Portable directory layout

```text
gdrive-panel/
  gdrive-panel          program binary (not committed to Git)
  go-drive.json         system settings (proxy, listen address, rclone path, mount root)
  go-drive.example.json settings example
  go-drive-user/        user data (0700, not committed)
    accounts.enc        encrypted vault (0600)
    uploads/<account>/<job>.json
    downloads/<account>/<job>.json
    bin/rclone          downloaded rclone
    runtime/            fixed runtime directory, cleared on start/exit
    mount/<account>     default mount directory
  docs/screenshots/     zh/ and en/ screenshots
  README.md             Chinese README
  README.en.md          this file
  .gitignore
```

- `go-drive.json` is `0600` and contains no accounts or OAuth tokens.
- Runtime config, OAuth token temp files and VFS cache live in `go-drive-user/runtime`; rclone is **not** copied there.
- The program executes `rclone_path` directly. Auto-download saves to `go-drive-user/bin/rclone`.
- `GO_DRIVE_HOME=/path/to/portable-dir` can relocate the program directory.

## Quick start

1. Start the panel:

```bash
./启动面板.sh
```

2. The browser opens `http://127.0.0.1:8099/`.
3. If rclone is missing, open **Settings → Runtime**:
   - click **Auto scan**, or
   - click **Download latest rclone**; the panel downloads from GitHub Releases through the current proxy and verifies `SHA256SUMS`;
   - click **Save system settings** to apply immediately.
4. Optional SOCKS5 proxy: `socks5://127.0.0.1:8090`; leave empty for direct connection.

First run without a vault:

- Add an account under **Accounts**;
- Complete Google authorization;
- Save to the encrypted vault or use it for this session only;
- The account mounts under `go-drive-user/mount/<account name>`.

Later starts:

- Unlock the vault;
- Mount one or all accounts;
- Closing the browser does not stop mounts.

## Languages

- Built-in **Chinese** and **English**; switch in the top-right selector.
- The choice is stored in browser `localStorage`; changing it reloads the page without affecting the panel process or mounts.
- To add another language:
  1. Copy the `I18N_EN` dictionary in `index.html` and translate the values;
  2. Add matching `I18N_HTML_XX` / `I18N_PATTERNS_XX` entries if you need full HTML paragraphs or dynamic-message patterns;
  3. Register the language in `I18N_PACKS`, `I18N_PATTERNS_PACKS` and `I18N_HTML_PACKS`;
  4. Add an `<option>` to the language selector.
- Chinese README: [README.md](README.md).

## UI tabs

- **Accounts**: account table, mount status, directories, uploads, OAuth Client, actions.
- **Mounts**: mount directory table, current transfers, upload activity and recent completions.
- **Uploads**: upload task table and new upload form.
- **Cloud**: cloud browser, download tasks, change monitoring.
- **Settings**: vault, global Client, runtime, OAuth guide, security.
- **Logs**: runtime logs with tokens automatically redacted.

The UI uses dark-mode support, fixed-height scrolling tables and only re-renders when data changes, avoiding idle flicker.

## System settings

Settings are saved in `go-drive.json` and can be changed while the vault is locked.

- **SOCKS5 proxy**: `socks5://host:port`; empty means direct.
- **Listen address**: default `127.0.0.1:8099`; the panel listens only on `127.0.0.1` by default. The port can be changed, but the host must remain `127.0.0.1`.
- **rclone path**: manual path or auto scan.
- **Mount root**: empty uses `go-drive-user/mount`; cannot be changed while accounts are mounted.
- **Upload/download concurrency**: default **3**, range **1–10**; applies immediately to new tasks.
- **Show cloud thumbnails**: enabled by default; disable to reduce Google API calls. Hovering a thumbnail previews the already-loaded image at its natural size without another request.
- **Save system settings**: proxy, rclone path, mount root, concurrency and thumbnail toggle apply immediately. Only a listen-address change requires a restart. Existing mounts keep their current connection and rclone process until remounted.

Example:

```json
{
  "proxy": "socks5://127.0.0.1:8090",
  "listen_addr": "127.0.0.1:8099",
  "rclone_path": "/path/to/rclone",
  "mount_path": "",
  "upload_concurrency": 3,
  "download_concurrency": 3,
  "show_thumbnails": true
}
```

## rclone download, path and effect rules

### Auto download

1. Query the GitHub Releases API through the current proxy;
2. Download `rclone-<version>-linux-<arch>.zip` and `SHA256SUMS`;
3. Verify SHA-256 before extracting;
4. Atomically replace `go-drive-user/bin/rclone`;
5. Save the absolute path to `go-drive.json` and use it immediately.

Only Linux amd64/arm64 is supported. Manually configured rclone binaries are your responsibility.

### Effect rules

| Change | Effect |
| --- | --- |
| Proxy | Immediate for new requests; existing mounts keep their connection |
| rclone path / auto download | Immediate for new authorization, token refresh, mounts and commands; existing mounts keep their process |
| Mount root | Immediate when no mounts; blocked while mounted |
| Listen address | Requires a panel restart |
| Upload/download concurrency | Immediate for new tasks |
| Thumbnails | Immediate; disabled means no thumbnail requests |

## Multiple accounts

- Accounts are mounted concurrently into separate directories.
- The account name is the directory name; names may contain Chinese, letters, digits, spaces, underscores and hyphens, up to 64 characters, and must be unique.
- Renaming requires unmounting first.
- **Mount all** / **Disconnect all** operate on every account.

## Encrypted vault

- `go-drive-user/accounts.enc`, `0600`.
- AES-256-GCM; key derived with PBKDF2-HMAC-SHA256 (600,000 iterations).
- Password is not stored; enter it on each start.
- Client ID/Secret and OAuth refresh tokens are encrypted together.
- Forgot password means deleting the vault and reauthorizing all accounts.

## Uploads

- Uses Google Drive resumable upload sessions directly; does not require mounting.
- Multiple uploads per account; same target path only one at a time.
- Default concurrency 3, configurable 1–10.
- 8 MiB upload buffer + 1 MiB MD5 buffer, streamed; memory does not grow with file size.
- Pause/resume, resumable state, automatic network retries up to 30 minutes.
- Local and cloud MD5 compared before finalizing; mismatch never reported as success.
- Resumable state in `go-drive-user/uploads/<account>/<job>.json`, encrypted.

## Downloads

- Panel process downloads directly from Google Drive; resumable with Range.
- Default concurrency 3, configurable 1–10.
- Pause/resume/cancel; finished/failed tasks can be removed with **Delete task** (does not delete the downloaded file).
- **Open download directory** opens the current download directory.
- Tasks are sorted by start time; no random jumping.
- Local MD5 compared with Google Drive metadata MD5.
- Resumable state in `go-drive-user/downloads/<account>/<job>.json`, encrypted.

## Cloud browser

- Browse My Drive root and subdirectories without mounting.
- Download, create directory, rename and delete (permanent delete with confirmation).
- MD5 from Google Drive metadata; native Google Docs and shortcuts have no directly downloadable MD5.
- Thumbnails are proxied by the panel; hover preview uses the already-loaded image, no extra request.
- Directory switching shows a loading spinner; breadcrumb and account selector are disabled during loading to prevent stale content.
- The root has a **计算机** entry (type **PC**) for Google Drive PC data. Google's API has no direct Computers endpoint; the panel detects orphaned owned directories as a best-effort workaround. The virtual directory is read-only; open a specific PC entry to browse its files.
- Shared drives (Team Drives) do not show the 计算机 entry.

## Security

- Listens only on `127.0.0.1` by default; not exposed to the LAN.
- Random session token per start; HttpOnly + SameSite=Strict cookie; mutating requests require same-origin POST.
- Auto-downloaded rclone verified with GitHub Release `SHA256SUMS`; manual paths are your responsibility.
- No third-party Go dependencies; no other downloads except the user-initiated rclone download.
- Temporary account config, OAuth token and VFS cache live in `go-drive-user/runtime` (`0700`); normal exit, Ctrl-C and SIGTERM clean them.
- Each mount uses its own local rclone RC port and random password on `127.0.0.1`.
- Upload/download resumable state is encrypted with the vault key.
- Large uploads/downloads use MD5 integrity checks; MD5 detects corruption but is not a cryptographic signature.

## FAQ

**Another panel is already running**
Exit the old panel; the lock file is `go-drive-user/go-drive.lock`.

**Forgot vault password**
Delete the vault and reauthorize all accounts. The password cannot be recovered.

**SOCKS5 proxy unreachable**
Check the proxy is listening on `127.0.0.1:8090` with `ss -lntp | grep 8090`.

**Why does the cloud browser show 计算机 but not local directories?**
The Cloud tab browses Google Drive only. Local mount directories are under `go-drive-user/mount/<account>` and in the Mounts tab. 计算机 shows Google Drive PC data; it does not show local computer directories.

**Why is a directory named 计算机 but the type is PC?**
The directory label is 计算机; the type column uses PC.

**Do proxy/rclone changes require a restart?**
No. They apply to new operations immediately; existing mounts keep their current connection/process until remounted. Only listen-address changes require a restart.

**Why did the old version report `runtime/rclone-web-xxxx/rclone: no such file or directory`?**
Old versions copied rclone into a random runtime directory. Current versions execute `go-drive-user/bin/rclone` or the configured path directly and never create that directory.

**Upload session expired**
Google resumable sessions usually last about 7 days; cancel and restart the upload.

**Port 8099 is in use**
Use `-addr 127.0.0.1:8100`.

## Build and test

Requires Go 1.24+:

```bash
cd /path/to/gdrive-panel
go test ./...
go vet ./...
go build -trimpath -ldflags="-s -w" -o gdrive-panel .
```

The local `gdrive-panel` binary is a build artifact and is not committed.

## Publishing to GitHub

The repository contains source, `index.html`, README files, screenshots, launcher scripts and the example config. Ignored:

- `gdrive-panel` binary;
- `go-drive.json`;
- `go-drive-user/`;
- test output and temporary files.

Upload built binaries as Release assets, not source commits. Screenshots live in `docs/screenshots/zh/` and `docs/screenshots/en/`.

## Files

- `README.md` — Chinese README
- `README.en.md` — English README
- `.gitignore` / `.gitattributes`
- `go-drive.example.json`
- Go sources: `main.go`, `config.go`, `system.go`, `rclone_download.go`, `mounts.go`, `drive_client.go`, `drive_browser.go`, `credentials.go`, `upload.go`, `upload_state.go`, `download.go`, `download_state.go`, `vault.go`
- `*_test.go` — tests
- `index.html` — embedded web UI and i18n dictionaries
- `启动面板.sh` — launcher
- `Google云盘面板.desktop` — desktop entry
- `docs/screenshots/{zh,en}/*.png` — bilingual screenshots
