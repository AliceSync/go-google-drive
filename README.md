# Google 云盘临时挂载面板

[English README](README.en.md)

一个只在本机运行的 Go Web 面板，通过 rclone 挂载 Google 云盘。支持：

- **多个 Google 账号并发挂载**：每个账号一个独立目录，互不影响；
- 账号名称同时作为目录名；名称只允许中文、字母、数字、空格、下划线和连字符，且不能重复；
- 授权后可选“保存到本地加密账号库”，下次启动输入密码即可继续使用；
- 关闭浏览器不会退出面板；挂载和上传继续在后台运行。需要退出时点“退出面板”或按 Ctrl-C，才会卸载挂载、中断上传并清理临时数据；
- **按功能分类的 Tab + 表格界面**：账号、挂载、上传、云端、设置、日志；
- 每个账号可同时运行多个大文件上传任务（不同文件/目标路径），支持断点续传、暂停/继续，网页显示实时进度、速度、预估时间；
- 从文件管理器复制到挂载目录的文件也有上传活动/最近完成列表；
- 每个已挂载账号每 60 秒对比云端元数据，记录新增/删除/移动/修改；
- 不挂载也能浏览云端目录、下载到本地、新建目录、重命名、删除，并查看 Google Drive 元数据中的 MD5；
- 云端根目录提供“计算机”入口（类型 PC），用于查看 Google Drive PC 数据；受 Google API 限制，采用孤立目录识别，可能不完整；
- 内置中文和 English，右上角可切换；其它语言可按同一字典模式扩展；
- 上传完成后对比本地与云端 MD5，校验不一致不会覆盖目标文件；
- 关闭浏览器不会中断上传；退出面板会中断上传，但断点保留，下次启动可继续。

## 界面预览

截图使用演示账号和临时用户目录，仅用于展示界面结构。英文截图见 [README.en.md](README.en.md)。

| 账号与挂载 | 运行环境 |
| --- | --- |
| ![账号](docs/screenshots/zh/01-accounts.png) | ![运行环境](docs/screenshots/zh/02-runtime-settings.png) |

| 运行环境提示 | 安全说明 |
| --- | --- |
| ![扫描 rclone 提示](docs/screenshots/zh/03-runtime-scan-notice.png) | ![安全说明](docs/screenshots/zh/04-security.png) |

## 多语言

- 内置 **中文** 和 **English**，右上角语言选择器可切换；选择保存在浏览器 `localStorage` 中。
- 切换语言会重新加载页面，面板进程和挂载不受影响。
- 其它语言可按同一模式扩展：
  1. 在 `index.html` 中复制 `I18N_EN` 字典，改成目标语言；
  2. 如需整段 HTML 或动态文案，添加对应的 `I18N_HTML_XX` 和 `I18N_PATTERNS_XX`；
  3. 在 `I18N_PACKS`、`I18N_PATTERNS_PACKS`、`I18N_HTML_PACKS` 中注册该语言；
  4. 在语言选择器里增加对应 `<option>`。
- 英文 README：[README.en.md](README.en.md)。

## 浏览器与程序生命周期

- 浏览器只是控制界面；关闭浏览器、标签页休眠、锁屏或浏览器崩溃都不会退出面板进程。关闭终端窗口（SIGHUP）也不会退出。
- 挂载、上传和下载由面板进程（以及挂载用的 rclone 子进程）负责，不依赖浏览器保持打开。
- 只有点“退出面板”、按 Ctrl-C / 发送 SIGTERM，或 HTTP 服务自身异常时，程序才会退出并清理。
- 关闭浏览器后重新打开面板地址即可继续查看；同一进程的会话令牌仍然有效。
- 因此不要用“关闭页面”来判断程序是否退出；需要停止时请明确退出面板。

## 可分发目录结构

可分发目录结构如下（`gdrive-panel` 和用户数据不提交到 Git）：

```text
gdrive-panel/
  gdrive-panel          程序二进制（不提交到 Git）
  go-drive.json         系统环境配置（代理、监听地址、rclone 路径、挂载根目录）
  go-drive.example.json 配置示例（可复制为 go-drive.json）
  go-drive-user/        用户数据（0700，不提交到 Git）
    accounts.enc        加密账号库（0600）
    uploads/<账号ID>/<任务ID>.json
    downloads/<账号ID>/<任务ID>.json
    bin/rclone          自动下载的 rclone
    runtime/            固定运行时目录，启动/退出时清理
    mount/<账号名称>    默认挂载目录
  docs/screenshots/     README 截图（zh/ 和 en/）
  README.md
  .gitignore
```

- `go-drive.json` 权限 `0600`，不含账号或 OAuth token；账号库未解锁时也可以编辑系统环境配置。
- 用户数据只放在 `go-drive-user`；账号库、上传断点、下载断点都在这里按类型和账号分目录。
- 运行时配置和缓存固定放在 `go-drive-user/runtime`，启动时清空旧内容，退出时清理；不会写到 `~/.config`、`/dev/shm` 或随机临时目录。
- **rclone 不会复制到 `runtime`**：程序直接执行 `go-drive.json` 里的 `rclone_path`；自动下载默认保存到 `go-drive-user/bin/rclone`。
- 需要把程序放到别处运行时，可设置环境变量 `GO_DRIVE_HOME=/path/to/portable-dir`，程序会在该目录下读写 `go-drive.json` 和 `go-drive-user`。
- 旧版本数据在 `~/.config/gdrive-panel`；首次启动会自动复制到 `go-drive-user`，旧面板未运行时删除旧目录。

## 快速开始

> 如果之前版本的面板还在运行，请先退出旧面板或结束旧进程。同一时间只允许一个面板实例。

1. 双击桌面上的 **Google云盘面板**，或进入程序目录执行：

```bash
./启动面板.sh
```

2. 浏览器自动打开 `http://127.0.0.1:8099/`。
3. 如果本机没有 rclone，进入“设置 → 运行环境”：
   - 点“自动扫描”查找 rclone；
   - 或点“自动下载最新 rclone”，程序会通过当前代理从 GitHub 下载并校验 SHA-256；
   - 点击“保存系统配置”后**立即生效**。如果此时已有挂载，已运行的挂载继续使用原来的 rclone 进程，重新挂载后使用新版本。
4. 如果需要 SOCKS5 代理，在同一个页面填写 `socks5://127.0.0.1:8090` 并保存；留空表示直连。代理保存后立即用于新的网络请求；已运行的挂载保持原连接。

首次使用（还没有加密账号库）：

- 在“账号”Tab 的“添加 Google 账号”里填写账号名称，点“添加并授权”；
- 在 Google 页面登录并允许访问；
- 授权成功后选择：
  - **保存到加密账号库**：设置至少 8 位密码，之后启动输入密码即可；
  - **仅本次使用**：关闭面板后账号消失，下次重新授权。
- 保存/跳过后会自动挂载到程序目录下的 `go-drive-user/mount/<账号名称>`；挂载根目录可在系统设置中修改。

以后启动（已有加密账号库）：

- 输入账号库密码解锁；
- 在“账号”表格里点某个账号的“挂载”，或点“全部挂载”一次挂载所有账号；
- 关闭浏览器不会退出面板；挂载继续运行，加密账号库保留。需要退出时点“退出面板”或按 Ctrl-C。

## 界面

页面按功能分成 6 个 Tab，内容用表格展示，避免所有卡片堆在一页造成无限滚动：

- **账号**：账号表格（名称、挂载状态、目录、上传、OAuth Client、操作），添加账号和编辑账号。
- **挂载**：挂载目录表格、挂载目录上传活动、最近完成。
- **上传**：每个账号的上传任务表格（暂停/继续/取消），以及开始上传表单。
- **云端**：不挂载也能浏览目录、下载文件、新建目录、重命名、删除、查看 MD5；根目录含“计算机”入口（类型 PC）；以及每个账号的云端变更监视状态和记录。
- **设置**：账号库、全局 Client ID/Secret、运行环境、OAuth 配置指南、安全说明。
- **日志**：运行日志（令牌已自动隐藏）。

支持深色模式；表格区域固定最大高度并在内部滚动，表头保持可见。页面轮询状态时只更新有变化的内容，数据未变化不会重绘表格，避免无意义闪烁和滚动跳动。

## 系统环境配置（账号库锁定也可修改）

“设置 → 运行环境”提供：

- **SOCKS5 代理**：`socks5://host:port`；留空表示直连。
- **监听地址**：默认 `127.0.0.1:8099`；面板默认启动后只监听 `127.0.0.1`，可改端口，但监听主机仍只允许 `127.0.0.1`，不能改成 `0.0.0.0` 或局域网地址。
- **rclone 路径**：可手动填写，也可点“自动扫描”；扫描范围包括配置路径、程序目录、`go-drive-user/bin`、`PATH` 和常见安装位置。
- **挂载根目录**：留空使用 `go-drive-user/mount`；有账号挂载时不能修改。
- **上传并发 / 下载并发**：默认 3，范围 1–10；保存后立即用于新任务，已运行任务不受影响。
- **显示云端缩略图**：默认开启；关闭后不再请求缩略图，可减少 Google API 调用。
- **自动下载最新 rclone**：通过当前代理访问 GitHub Release，下载对应 Linux 架构压缩包，使用 Release 的 `SHA256SUMS` 校验后放到 `go-drive-user/bin/rclone`，并把该路径写入 `go-drive.json`。
- **保存系统配置**：写入程序目录 `go-drive.json`；代理、rclone 路径、挂载根目录、上传/下载并发和缩略图开关保存后**立即生效**。监听地址变更需要重启面板。已运行的挂载保持原来的连接和 rclone 进程，重新挂载后使用新配置。

账号库未解锁时：

- 账号、Client Secret、OAuth token、上传/下载断点不可读取；
- 但“设置 → 运行环境”的系统配置仍然可读可写；
- “账号库”和“全局 Client”子 Tab 在锁定状态禁用；
- 删除账号库必须先解锁。

配置示例：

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

## rclone 的下载、路径与生效规则

### 自动下载

点击“设置 → 运行环境 → 自动下载最新 rclone”时，程序会：

1. 通过当前代理请求 GitHub Release API，找到最新的 Linux 压缩包和 `SHA256SUMS`；
2. 下载 `rclone-<版本>-linux-<架构>.zip`，先计算 SHA-256 并与官方校验值比对；
3. 校验通过后解压出 `rclone`，原子替换到 `go-drive-user/bin/rclone`；
4. 把绝对路径写入 `go-drive.json` 的 `rclone_path`，并立即更新当前进程使用的 rclone。

自动下载只支持 Linux amd64 / arm64。手动配置的 rclone 由你保证来源可信。

### 路径一致性

- 程序**直接执行**配置里的 `rclone_path`，不会再把二进制复制到 `runtime` 或其他随机目录。
- 自动下载的固定位置是 `go-drive-user/bin/rclone`；手动填写路径时，保存前会校验文件存在、是普通文件且有执行权限。
- `go-drive-user/runtime` 只保存临时配置、OAuth token 临时文件和 VFS 缓存，固定路径，启动时清空，退出时删除。

### 生效规则

| 修改项 | 生效方式 |
| --- | --- |
| 代理 | 立即生效，用于新的网络请求；已运行的挂载保持原连接 |
| rclone 路径 / 自动下载 | 立即生效，用于新的授权、刷新、挂载和命令；已运行的挂载保持原进程 |
| 挂载根目录 | 无挂载时立即生效；有挂载时禁止修改 |
| 监听地址 | 需要重启面板 |

如果看到类似下面的错误：

```text
fork/exec .../go-drive-user/runtime/rclone-web-3786112057/rclone: no such file or directory
```

这是旧版本的行为：旧版本会把 rclone 复制到 `runtime/rclone-web-<随机数>/rclone` 再执行。`<随机数>` 是临时目录后缀，不是版本号；目录被清理后旧进程仍持有该路径，就会报这个错。当前版本已改为直接使用 `go-drive-user/bin/rclone`，不会再生成这种随机目录。遇到旧路径时，退出旧面板、重新构建/启动当前版本，并删除 `go-drive-user/runtime` 即可。

## 多个 Google 账号（并发挂载）

- 一个账号授权成功后可保存到同一个加密账号库。
- 账号表格里可以“编辑”“删除”。
- **可以同时挂载多个账号**：每个账号挂载到 `go-drive-user/mount/<账号名称>`，互不影响；挂载根目录可在系统设置中修改。
- “账号”表格显示每个账号的挂载状态、目录、上传任务和 OAuth Client。
- “挂载”表格显示每个账号的目录、当前传输、速度/ETA，以及挂载目录上传活动和最近完成。
- 可以单独断开某个账号，也可以“全部断开”。
- “已保存”账号下次启动仍存在；“仅本次”账号关闭面板后消失。

### 账号名称规则

账号名称同时作为目录名，因此有限制：

- 只能包含中文、字母、数字、空格、下划线和连字符；
- 不能以空格、下划线或连字符开头，也不能以空格结尾；
- 不能包含 `/`、`\`、`.`、`:`、`*`、`?`、`"`、`<`、`>`、`|` 等特殊字符；
- 最长 64 个字符；
- 不能与已有账号重名（区分大小写）。

改名需要先断开该账号，因为目录名会随名称改变。已有账号如果名称不合法，编辑成合法名称后才能挂载。

## 加密账号库

- 默认路径：程序目录下 `go-drive-user/accounts.enc`，权限 `0600`。
- 加密：AES-256-GCM；密钥由 PBKDF2-HMAC-SHA256（600,000 次）从你的密码派生。
- 密码不保存；每次启动需要输入。
- 账号库只保存加密后的账号配置和 OAuth refresh token；明文配置只在 `go-drive-user/runtime` 临时存在（0700），正常退出即删除。异常崩溃时临时配置会留在 `go-drive-user/runtime`；如果本机存在同用户恶意进程，仍可能读取该临时配置。
- 忘记密码只能点“删除账号库并重新开始”，所有已保存账号都需要重新授权。
- 这是“方便”和“零残余”的折中：本地会留下一个加密文件。如果要求严格零残余，请选择“仅本次使用”，不要保存账号。

## 大文件上传（断点续传 / 暂停继续）

面板使用 **Google Drive 官方 resumable upload（断点续传）协议** 直接分块上传，不再依赖 rclone 进程，也不要求账号先挂载。

1. 打开“上传”Tab，在“开始上传”里选择目标账号（已挂载或未挂载都可以）。
2. 填写本地文件路径，或点“浏览…”选择文件。
3. 填写云盘目标目录（留空表示根目录）。
4. 如目标文件已存在，默认会拒绝；确认要替换时勾选“允许覆盖同名文件”。
5. 点“开始上传”。
6. 上传中可以点“暂停”；需要时点“继续”。

不同账号可以同时上传；同一账号的不同文件/目标路径也可以并发上传。同一账号的同一目标路径只允许一个上传任务，避免并发写入同一个云端文件。

为避免内存压力，上传并发默认 3 个，可在“设置 → 运行环境”调整（1–10）。每个任务使用 8 MiB 上传缓冲和 1 MiB MD5 缓冲，文件内容流式读取，不会随文件大小增长；300GB 文件不会因为“文件大”而占用 300GB 内存。

### 断点续传与暂停继续

- 每个上传任务会持久化 Google 的 resumable session URI 和已上传偏移量。
- 网络中断时自动重试（指数退避，最长 30 分钟）；网络恢复后继续。
- 会区分错误类型：连接重置/超时/DNS/TLS/代理断开等网络错误进入“等待网络”并保留断点；429/5xx 重试；401 自动刷新 OAuth token；403 配额不足保留断点；目标已存在、源文件变化、会话过期等 4xx 永久错误会清理断点。
- 点“暂停”会停止发送数据并保存断点；点“继续”从断点接着传。
- **关闭浏览器不会中断上传**；退出面板会中断上传，但不会删除断点。下次启动解锁账号库后，在“上传任务”里会显示“可恢复”，点“继续”即可。
- 强制杀进程、断电也只会丢失最后一个分块之后的进度；已保存的偏移量仍然有效。
- Google 上传会话通常保留约 7 天；过期后需要重新开始。
- 点“取消”会删除断点并尝试取消云端会话；已完成的最终文件不会被删除。
- 断点状态保存在 `go-drive-user/uploads/<账号ID>/<任务ID>.json`，权限 `0600`；用账号库密钥 AES-GCM 加密，不包含 OAuth token。账号库未解锁时无法解密读取。
- “仅本次使用”的账号在关闭面板后账号本身会消失，断点也无法继续；需要长期续传请保存到加密账号库。

流程：

```text
本地文件
  → Google Drive resumable upload（8 MiB 分块，断点持久化）
  → 云端临时文件名
  → 本地 MD5 与云端 MD5 对比
  → 一致才重命名为最终文件名
```

界面显示：

- 上传百分比（按已发送字节更新，不是只等 8 MiB 分块完成）；
- 已传输 / 总大小；
- 实时速度（约每 250 ms 采样一次，平滑计算）；
- ETA 预估剩余时间；
- 暂停 / 继续 / 取消；
- 校验阶段、本地与云端 MD5；
- 重试次数、最近错误、最近活动时间、本地 MD5 进度、分块大小、任务 ID。

每个上传任务的状态字段包括：`phase`、`percent`、`bytes`/`total`、`speed_bps`、`eta_seconds`、`hash_percent`、`retry_count`、`last_error`、`last_activity`、`chunk_size`、`job_id`。

完整性保证：

- 上传前记录文件大小和修改时间；
- 上传后、计算 MD5 后再次检查源文件是否变化；
- 本地 MD5 与云端 MD5 必须一致；
- 只有一致才把临时文件重命名为目标文件名；
- 重命名后再校验一次最终文件 MD5；
- 最终 MD5 不一致会删除目标文件并报错，不会报告“上传成功”；
- 目标文件已存在且未勾选覆盖时，直接拒绝，不覆盖原文件。

### 200GB 的现实限制

- 200GB 可能持续数小时；请保持电脑供电和网络稳定。
- 退出面板会中断上传，但断点会保留，下次可继续；强制 `kill -9` 最多丢失当前 8 MiB 分块的进度。关闭浏览器不影响上传。
- 网络中断会自动重试；超过 30 分钟仍失败会停止重试并保留断点，之后可以手动继续。
- Google 上传会话通常约 7 天有效；过期后需要取消并重新开始。
- Google Drive 单文件上限 5 TB；账号可能有每日上传限额（常见约 750 GB/天，具体以账号为准）。
- 速度参考：10 MB/s 约 5.7 小时，50 MB/s 约 1.1 小时，100 MB/s 约 33 分钟；走 SOCKS5 通常更慢。

## 关于完全移除 rclone

**上传、浏览、下载、删除、重命名、新建目录、MD5 查询都已经不依赖 rclone**：这些操作直接调用 Google Drive API。

目前仍使用 rclone 的部分：

- FUSE 挂载（`rclone mount`）；
- 挂载目录的 VFS 写缓存与自动上传；
- 云端变更监视（`rclone lsjson`）；
- OAuth token 刷新（`rclone about`，尤其是 rclone 内置 Client ID）。

完全移除 rclone 需要自己实现：

1. FUSE 文件系统（读写、目录、权限、缓存失效）；
2. Google Drive 目录/文件操作与 VFS 写缓存；
3. 云端变更监视；
4. OAuth 授权与 token 刷新（自定义 Client ID 时可直接做，内置 Client ID 需要 rclone 的客户端密钥）。

其中 FUSE 挂载是工作量和风险最大的一块，需要实现 FUSE 协议或引入 FUSE 依赖。当前没有做这一步，因为会显著增加复杂度和不稳定因素；如果你不需要挂载，上传、浏览、下载、文件操作和 MD5 已经可以完全独立于 rclone 运行。

## 云端文件浏览与下载（不挂载）

“云端”Tab 现在提供独立的 Google Drive 文件浏览器，不需要先挂载账号。它只浏览 Google Drive 云端文件（“我的云端硬盘”根目录及其子目录），不会显示本机目录；本机挂载目录在“挂载”Tab 或文件管理器的 `go-drive-user/mount/<账号名称>`。

根目录会额外显示一个“计算机”虚拟目录（类型 PC），用于查看 Google Drive 网页里的 PC 数据。Google Drive API 目前没有直接列出 Computers 的接口，所以这是实验性的 best-effort 实现，详见下一节。

- 选择账号后浏览根目录和子目录；
- 目录切换时显示加载动画；加载期间面包屑和账号选择暂时禁用，避免并发切换导致面包屑与实际目录不一致，点击一次即可切换；
- 下载文件到本地（默认 `~/Downloads`，可修改下载目录）；
- 新建目录；
- 重命名文件和目录；
- 删除文件和目录（永久删除，界面会二次确认）；
- 如果 Google Drive 返回 `thumbnailLink`，表格会通过面板代理显示缩略图；鼠标悬停时直接使用浏览器已加载的这张缩略图按原始尺寸预览，不会额外请求 Google API；没有缩略图时留空，不影响其他功能；可在“设置 → 运行环境”关闭缩略图以减少 Google API 调用；
- 表格直接显示 Google Drive 元数据中的 MD5。

### Google Drive PC（实验性）

Google Drive API 没有直接列出 Computers 区域的官方接口，Google 的 feature request 见 [issuetracker.google.com/issues/172775993](https://issuetracker.google.com/issues/172775993)。

当前实现方式：

1. 分页查询账号下所有目录；
2. 筛选 `ownedByMe = true` 且 `parents` 为空的“孤立目录”，这些就是 Drive API 返回的 PC 入口；
3. 在“云端”根目录显示虚拟目录“计算机”（类型 PC）；进入后列出这些 PC 项；
4. 点击某个 PC 项后，用它的真实目录 ID 列出内部文件，可正常浏览和下载。

限制：

- 这是 best-effort：Google 没有提供稳定接口，可能漏掉部分 PC 项，或混入少量其他孤立目录；
- “计算机”虚拟目录本身是只读的，不能新建、改名或删除；进入具体计算机目录后可浏览其内容；
- 共享盘（Team Drive）根目录不显示“计算机”入口；
- 如果 Google 以后调整 API 行为，这个功能可能需要跟着调整。

下载由面板进程执行，不依赖浏览器保持打开：

- 支持断点续传：网络中断后从已下载偏移继续；
- 支持暂停 / 继续 / 取消；
- 任务列表按开始时间稳定排序，不会因刷新随机跳动；
- 已完成或已失败的任务可点“删除任务”移除记录（不会删除已下载文件）；
- “打开下载目录”按钮会打开当前下载目录；
- 下载并发默认 3 个，可在“设置 → 运行环境”调整（1–10）；
- 下载完成后用本地 MD5 与 Google Drive 元数据 MD5 对比；
- 断点状态保存在 `go-drive-user/downloads/<账号ID>/<任务ID>.json`，用账号库密钥 AES-GCM 加密，权限 `0600`；
- 关闭浏览器不会影响下载；退出面板会中断下载但保存断点。
- “仅本次使用”的账号关闭面板后账号本身会消失，下载断点也无法继续；需要长期续传请保存到加密账号库。

### MD5 是否正确

- 表格中的 MD5 来自 Google Drive 文件元数据 `md5Checksum`，不是 rclone 计算的；
- 对于普通二进制文件，这是 Google 对文件内容计算的 MD5，上传时我们还会用本地 MD5 对比；
- 下载完成后，本地会重新计算 MD5 并与该元数据对比，不一致会删除临时文件并报错；
- Google Docs / Sheets / Slides 等原生文档、快捷方式、目录没有可直接使用的 MD5，界面显示 `—`；
- MD5 适合检测传输损坏，但它不是抗恶意碰撞的密码学签名；如果要求抗恶意篡改，应使用 SHA-256 或额外的可信校验。

## 遇到 403 配额不足（rateLimitExceeded）

如果上传或授权时出现：

```text
googleapi: Error 403: Quota exceeded ... project_number:202264815644
... reason: RATE_LIMIT_EXCEEDED
```

说明当前账号在使用 **rclone 的内置共享 OAuth Client ID**。项目 `202264815644` 由所有 rclone 用户共用，每分钟请求配额可能被其他用户占满，上传大文件时尤其容易触发。

解决步骤（按当前 Google Auth Platform 界面）：

1. 打开 [Google Auth Platform 概览](https://console.cloud.google.com/auth/overview)，创建或选择一个 Google Cloud 项目。
2. 打开 [Google Drive API 库](https://console.cloud.google.com/apis/library/drive.googleapis.com)，搜索 **Drive**，点击 **启用 / Enable**。
3. 回到 **Google Auth Platform → Overview / 概览**，点 **Get started / 开始使用**：
   - 应用名称：例如 `rclone`；
   - User support email：你的邮箱；
   - Audience：选 **External / 外部**；
   - 填写联系信息，同意条款，创建。
4. 在 **Data Access / 数据访问** 添加 scope：
   - `https://www.googleapis.com/auth/drive`（完整读写 Drive，必须）；
   - 可选：`https://www.googleapis.com/auth/docs`、`https://www.googleapis.com/auth/drive.metadata.readonly`；
   - 保存。
5. 在 **Audience / 受众**：
   - 点 **Add users / 添加用户**，把你的 Google 账号加为测试用户；
   - 建议点 **Publish app / 发布应用**，否则测试模式授权通常 7 天后过期；
   - 如果发布按钮灰色，先在 **Branding / 品牌** 填应用主页和隐私政策 URL，再回来发布。
6. 在 **Overview / 概览** 点 **Create OAuth client / 创建 OAuth 客户端**：
   - 应用类型选 **Desktop app / 桌面应用**；
   - 创建后复制 **Client ID** 和 **Client Secret**。
7. 回到本面板，点账号的 **编辑**，填入新的 Client ID / Client Secret，再点 **保存并重新授权**：
   - 留空会继续使用当前设置；
   - 要替换内置 Client ID，必须同时填写新的 Client ID 和 Client Secret。
8. 重新完成 Google 授权；账号表格会显示“自定义 Client ID”和“Secret 已加密保存”（仅本次使用则显示“Secret 仅内存”）。
9. 等 1–2 分钟再重试上传。

> 桌面应用通常不需要手动填重定向 URI；如果控制台要求，填 `http://127.0.0.1:53682/`。
> rclone 官方文档说明：内置 Client ID 正在 2026 年退役，创建自己的 Client ID 已从“推荐”变成“必需”。

面板会在检测到配额错误时显示专门的“Google API 配额不足”卡片，并提供“配置账号的 Client ID”和“重试上传”按钮。参考：[rclone 创建自己的 Client ID](https://rclone.org/drive/#making-your-own-client-id)。

> 自己的 OAuth 项目也有配额，但只由你自己的请求使用，通常足够；如果仍然触发，等待一分钟再重试。



## 挂载原理与空间占用（不会实时全量下载）

- **按需读取**：rclone mount 只在文件被打开、复制或读取时下载内容；它不会把整个 Google 云盘同步到本地，也不会持续下载所有文件。
- **独立目录**：每个账号挂载到 `go-drive-user/mount/<账号名称>`，每个账号有自己的 rclone 配置、缓存目录和 RC 端口。
- **目录元数据**：目录列表会缓存，并按 `--poll-interval 15s` 刷新；云端删除/移动文件后，本地视图会在下一次刷新时消失/变化。
- **写入缓存**：复制到挂载目录的文件先写入 `go-drive-user/runtime` 的 VFS 写缓存，再由 rclone 上传；上传完成后缓存释放。
- **读取不缓存**：当前 `--vfs-cache-mode writes` 只缓存写入；读取文件直接流式读取，不在本地落盘。
- **本地空间**：正常只占用正在上传文件的临时缓存；不会把 200GB 云盘全部下载到本地。退出面板会删除全部临时缓存。
- **云端变更记录**：每个已挂载账号每 60 秒递归对比文件元数据（路径、大小、修改时间），只读元数据，不下载文件内容；用于发现云端新增/删除/移动/修改。
- **MD5 来源**：Google Drive 文件元数据中的 MD5；浏览/下载不会为了算 MD5 去下载文件。Google Docs / Sheets 等原生文档可能没有 MD5。

## 查看复制到挂载目录的上传进度

除了“大文件上传”页，直接从文件管理器复制到挂载目录（默认 `go-drive-user/mount`）的文件也会显示上传活动：

- 面板“挂载”Tab 里的 **“挂载目录上传活动”** 表格会显示：
  - 当前正在上传的账号、文件名、百分比、已传/总大小、速度、ETA；
  - 最近完成/失败的文件列表和时间。
- 小文件上传很快，可能来不及显示百分比，但会直接出现在“最近完成”里。
- 大文件会显示实时进度条和速度。
- 每个挂载账号使用独立的本机 rclone RC 接口读取；RC 只监听 `127.0.0.1`，并使用随机密码，不对外开放。

> 如果复制的是很小的文件，看到“已完成”就表示 rclone 已经把该文件写入云端；如果显示“上传中”，可以看进度条和 ETA。


## 修改账号名称和 Client ID/Secret

- 账号表格里点 **“编辑”**：
  - 修改 **账号名称**，点 **“只保存名称”** 即可，不需要重新授权。改名需要先断开该账号，因为目录名会随之改变。
  - 修改 **Client ID / Client Secret** 后，必须点 **“保存并重新授权”**，因为 Google 的 refresh token 与 Client ID 绑定。
  - 已有账号如果之前用内置 Client ID，可以点 **“使用全局 Client 并重新授权”**，直接切换到全局配置，不需要手动输入 Secret。
- 修改后的名称、Client ID、Client Secret 会一起更新到加密账号库（如果账号是“已保存”状态）。
- 账号表格会显示：
  - 内置 / 自定义 Client ID；
  - Secret 已加密保存 / 仅内存 / 未保存；
  - 挂载状态、目录、上传任务。

## 全局自定义 Client ID / Secret

面板里新增 **“全局自定义 Client ID / Secret”** 卡片：

- 保存后，**之后新添加的账号默认使用这套 OAuth Client**。
- 已有账号不会自动改变；需要点账号“编辑” → **“使用全局 Client 并重新授权”**。
- 全局 Client ID/Secret 与账号一起加密保存在 `go-drive-user/accounts.enc`。
- 如果还没有加密账号库，保存全局 Client 会要求设置账号库密码并创建账号库；下次启动需要输入密码解锁。
- 可以只填 Client ID 或只填 Secret 来修改其中一项，另一项会保留已保存的值；也可以点“清除全局 Client”回到内置 Client ID。

## Client ID / Client Secret 的保存

- 选择 **“保存到加密账号库”** 时，账号的 **Client ID 和 Client Secret 会一起加密保存**在 `go-drive-user/accounts.enc` 中。
- 选择 **“仅本次使用”** 时，Client ID/Secret 只保存在当前进程内存，关闭面板后消失。
- 账号列表会显示：
  - “内置 Client ID” / “自定义 Client ID”；
  - “Secret 已加密保存” / “Secret 仅内存” / “内置（无 Secret）”。
- 重新授权时可以填写新的 Client ID/Secret；留空会沿用当前账号已有的设置。
- 全局 Client ID/Secret 也加密保存在同一个账号库；新账号默认使用它。
- 账号库密码不保存；每次启动需要输入。
- 账号列表的“凭据”按钮、设置里的“查看已保存 Client ID / Secret”按钮，会在账号库解锁后通过同源 POST 返回当前值；响应带 `Cache-Control: no-store`，不写入日志。Secret 只在用户主动点击后显示在页面 DOM 中，关闭页面或刷新后消失。

## 浏览器也必须走 SOCKS5

面板本身是本机页面，不需要代理；但 **Google 授权页面是在浏览器里打开的**，浏览器也必须能通过 `127.0.0.1:8090` 访问网络。

Firefox：

1. 设置 → 网络设置 → 手动配置代理。
2. SOCKS 主机 `127.0.0.1`，端口 `8090`，选择 **SOCKS v5**。
3. 勾选“使用 SOCKS v5 时代理 DNS”。
4. 在“不使用代理”的例外中加入 `127.0.0.1, localhost`。

如果 Google 提示“应用未验证”或内置 Client ID 受限，添加账号时填自己的 OAuth Client ID/Secret；如果控制台要求重定向 URI，填：

```text
http://127.0.0.1:53682/
```

## 安全设计

- 面板默认启动后只监听 `127.0.0.1:8099`，不对局域网开放；可在设置中改端口，但监听主机仍限制为 `127.0.0.1`。
- 每次启动生成随机会话令牌；HttpOnly + SameSite=Strict Cookie；修改操作只接受同源 POST。
- 自动下载的 rclone 会用 GitHub Release 的 `SHA256SUMS` 校验；手动配置的 rclone 路径由你自行保证来源可信。程序直接执行配置的路径，不会复制到 `go-drive-user/runtime`。
- 不使用第三方 Go 依赖；除你主动点击“自动下载最新 rclone”外，程序不会下载其他程序。
- 每个账号的临时配置、OAuth 令牌、VFS 缓存都在 `go-drive-user/runtime` 的 `0700` 目录；rclone 二进制不在 `runtime`。正常退出、Ctrl-C、SIGTERM 会清理。关闭浏览器或终端不会退出面板。
- 每个挂载账号使用独立的本机 rclone RC 端口和随机密码，只监听 `127.0.0.1`。
- 上传断点状态保存在 `go-drive-user/uploads/<账号ID>/<任务ID>.json`，下载断点状态保存在 `go-drive-user/downloads/<账号ID>/<任务ID>.json`，权限 `0600`，用账号库密钥 AES-GCM 加密。它们只包含 session/文件路径、偏移量和 MD5，不包含 OAuth token；账号库未解锁时无法读取；完成或取消后删除。
- 大文件上传通过 Google Drive API 直连，并使用与 rclone 相同的 SOCKS5 代理；OAuth token 过期时调用 rclone 刷新，刷新后的 token 会重新加密保存到账号库。
- 加密账号库保留在 `go-drive-user/accounts.enc`；权限 `0600`，目录 `0700`。保存账号时 Client ID / Client Secret 与 OAuth token 一起加密；仅本次使用只存在内存。
- 强制 `kill -9` 无法捕获；`go-drive-user/runtime` 中的临时残留会在下次启动时清理。断点续传状态文件会保留，供下次继续上传。
- 大文件上传使用 MD5 做完整性校验。MD5 适合检测传输损坏；它不是抗恶意碰撞的密码学签名。

### rclone 校验

程序不写死 rclone 版本或 SHA-256。点击“设置 → 运行环境 → 自动下载最新 rclone”会从 GitHub Release 下载最新的 Linux 架构压缩包，并用 Release 里的 `SHA256SUMS` 校验后解压到 `go-drive-user/bin/rclone`。如果你自行配置 rclone 路径，程序会直接执行该路径，不再复制到运行时目录；请只使用可信来源的 rclone。

## 常见问题

**提示“另一个面板正在运行”**
先退出旧面板或结束旧进程。锁文件在 `go-drive-user/go-drive.lock`，正常退出会释放。

**忘记账号库密码**
点“删除账号库并重新开始”，然后重新授权所有账号。密码无法恢复。

**账号库文件损坏**
同样删除后重新授权。加密账号库没有明文备份。

**提示“SOCKS5 代理不可达”**
确认代理客户端监听 `127.0.0.1:8090`；可用 `ss -lntp | grep 8090` 检查。

**提示“账号挂载目录必须为空”**
每个账号的目录默认是 `go-drive-user/mount/<账号名称>`。清理该账号目录，或先断开/删除残留挂载。程序不会删除非空目录；挂载根目录可在系统设置中修改。

**面板自己退出了？**
旧版本有一个浏览器心跳 watchdog：挂载中 15 分钟收不到浏览器心跳会执行“面板失联”退出；浏览器 `pagehide` 还会在 5 秒后退出。浏览器锁屏、后台标签页休眠、标签页被丢弃或刷新都可能触发。新版已完全移除浏览器心跳/页面关闭自动退出，关闭浏览器或终端不会影响挂载和上传。若新版仍退出，请检查是否按了 Ctrl-C、发送了 SIGTERM，或系统 OOM/被杀进程。

**300GB 上传会占多少内存？**
不会按文件大小占用内存。每个上传任务使用 8 MiB 上传缓冲 + 1 MiB MD5 缓冲，文件内容流式读取；上传并发默认 3 个，可在设置中调整（1–10）。当前运行实例的 RSS 约 27 MB（不含 rclone 子进程），300GB 文件不会导致 300GB 内存占用。

**下载很慢或中断**
下载由面板进程执行，支持 Range 断点续传。网络中断会自动重试；暂停/继续会保存本地偏移；退出面板会中断但保留断点。下载并发默认 3 个，可在“设置 → 运行环境”调整（1–10）。默认下载到 `~/Downloads`，可在“云端”Tab 修改。

**云端 MD5 可信吗**
普通二进制文件的 MD5 来自 Google Drive 元数据 `md5Checksum`，是 Google 对内容计算的；上传和下载完成后都会用本地 MD5 对比。Google Docs / Sheets / Slides、快捷方式和目录没有可直接使用的 MD5。MD5 能检测传输损坏，但不是抗恶意碰撞的密码学签名。

**怎么查看 Client ID / Secret**
账号列表点“凭据”可查看该账号当前 Client ID 和 Secret；设置里的“查看已保存 Client ID / Secret”可查看全局 Client。两者都只在账号库解锁后通过同源 POST 返回，响应不缓存、不写日志；Secret 只在你主动点击后显示在页面中。

**上传很慢或失败**
检查代理带宽、Google Drive 每日限额、本机到代理的网络稳定性。网络中断会自动重试；可重试的失败（网络、配额、授权）会保留断点并显示为“可恢复”，点“继续”从断点接着传。目标文件已存在、源文件变化、上传会话过期等永久错误需要取消后重新开始。已完成的最终文件不会被覆盖。

**上传期间关闭浏览器 / 退出面板**
关闭浏览器不会影响上传，程序继续在后台运行。退出面板会中断上传，但断点会保存；下次启动解锁账号库后，在“上传任务”里点“继续”即可。点“取消”才会删除断点。未完成的云端临时文件名以 `.rclone-web-upload-` 开头，取消后程序会尝试清理。

**上传会话过期**
Google 的 resumable session 通常保留约 7 天。过期后“继续”会报错，需要取消后重新开始。

**端口 8099 被占用**
用 `-addr 127.0.0.1:8100` 换端口。

**为什么报 `.../runtime/rclone-web-xxxx/rclone: no such file or directory`？**
旧版本会把 rclone 复制到 `go-drive-user/runtime/rclone-web-<随机数>/rclone` 再执行；`<随机数>` 是临时目录后缀，不是版本号。旧进程仍持有该路径、而目录已被清理时就会报错。当前版本已改为直接执行 `go-drive-user/bin/rclone` 或配置的 `rclone_path`，不再生成随机目录。处理方式：退出旧面板，重新构建/启动当前版本，删除 `go-drive-user/runtime` 后重试。

**改了代理或 rclone 路径必须重启吗？**
不需要。保存后立即用于新的网络请求、授权、token 刷新、挂载和 rclone 命令；已运行的挂载继续使用原来的连接和 rclone 进程，重新挂载后使用新配置。只有监听地址变更需要重启面板。

**为什么“云端”看不到本机目录或 Google Drive 的“计算机”？**
“云端”Tab 是 Google Drive 文件浏览器，不显示本机目录；本机挂载目录在“挂载”Tab 或文件管理器的 `go-drive-user/mount/<账号名称>`。Google Drive 的“计算机”区域（类型 PC）现在通过根目录的“计算机”虚拟目录展示，但 Google API 没有直接接口，面板只能通过“孤立目录”识别，因此可能不完整。

## 从源码构建与测试

需要 Go 1.24+：

```bash
cd /path/to/gdrive-panel
go build -trimpath -ldflags="-s -w" -o gdrive-panel .
go test ./...
```

当前目录中的 `gdrive-panel` 是本地构建产物，可直接使用；它不会提交到 Git。

## 发行到 GitHub

仓库只提交源码、`index.html`、README、截图、启动脚本和桌面启动器。以下内容已在 `.gitignore` 中排除：

- `gdrive-panel` 二进制；
- `go-drive.json`（可能包含本机代理和路径）；
- `go-drive-user/`（加密账号库、断点、rclone 和运行时数据）；
- 测试产物、临时文件和构建输出。

发布前建议执行：

```bash
go test ./...
go vet ./...
go build -trimpath -ldflags="-s -w" -o gdrive-panel .
```

如果要把二进制作为 Release 附件，单独上传构建好的 `gdrive-panel`，不要把它提交进源码仓库。截图位于 `docs/screenshots/zh/` 和 `docs/screenshots/en/`，README 直接引用这些相对路径。

## 文件

- `README.md`：中文项目说明（本文件）
- `README.en.md`：英文项目说明
- `.gitignore` / `.gitattributes`：Git 忽略规则和换行/二进制属性
- `go-drive.example.json`：系统配置示例
- `go.mod`：Go 模块定义
- `main.go` / `config.go` / `system.go` / `rclone_download.go` / `mounts.go` / `drive_client.go` / `drive_browser.go` / `credentials.go` / `upload.go` / `upload_state.go` / `download.go` / `download_state.go` / `vault.go`：源码
- `*_test.go`：单元/集成测试
- `index.html`：内嵌 Web UI
- `启动面板.sh`：启动脚本
- `Google云盘面板.desktop`：桌面启动器
- `docs/screenshots/{zh,en}/*.png`：中英文 README 截图
