# Mooncell 轻量远程浏览器 — 开发约束、骨架说明与任务 TODO（Devin 执行基线）

> 上位规范（SSoT）：[`docs/remote-browser-technical-design.md`](./remote-browser-technical-design.md)（v1.1）
>
> 本文档列出已完成的基础骨架、不可违背的工程与安全红线、分里程碑 TODO 清单与 Git Commit 节点约定。接手开发前请完整通读上位规范与本文档。

---

## 1. 不可违背的硬约束与红线（Hard Guardrails）

任何提交若违反下列任意一条，Code Review 将直接打回：

### 1.1 安全与架构红线
1. **禁止引入通用代理、开放调试端口、关闭沙箱或要求 Agent 装浏览器**：
   - 严禁给 Chromium 传递 `--no-sandbox`、`--disable-setuid-sandbox`、`--remote-debugging-port`、`--ignore-certificate-errors`、`--disable-web-security`、`--password-store=basic`（`browserworker.ValidateLaunchArgs` 已固化校验，不得删改或绕过）。
   - 严禁向远端页面、Worker 或目标业务站点传递 Mooncell `mc_sid` Cookie、数据库凭据或 Agent Token。
   - 严禁通过本机 IPC 或 WebSocket 暴露原始 CDP 方法名、任意 JS 脚本、任意 CLI 参数或宿主文件路径。M2 纯文本复制只允许调用编译期常量 `browserworker.ReadOnlySelectionProbeJS`（零外部参数）。
   - 严禁把业务站点域名加入 Console 的 CSP（`console/internal/consoleapp/app.go`）。
2. **严格 Origin / HTTPS 校验**：
   - 禁止照抄 `serverops/origin.go` 放行空 `Origin`；WebSocket 升级与所有变更状态接口必须经 `remotebrowser.OriginGuard` 校验 `Origin == public_origin` 与可信代理边界。
   - 禁止信任未经 `trusted_proxies` 校验的 `X-Forwarded-Proto` 或多值转发头。
3. **进程权限与故障边界**：
   - `mooncell-browser` 禁止以 `root` 运行；Linux 上 Console 与 Worker 双向通过 `SO_PEERCRED` 校验对端 UID。
   - `remote_browser.enabled = false` 时不得要求 `sites_file` 或 Chromium 存在，不得注册 `/api/remote-browser/*` 路由，不得影响登录、部署、还原、日志、数据资源、SSH、ETL 或 Console 自更新。
   - 保留 `deploy/build-release.sh` 基础包零浏览器依赖；`mooncell-browser` 仅作为可选附加交付物。
4. **数据库与并发边界**：
   - SQLite 维持 `MaxOpenConns(1)`：所有查询必须关闭 `rows` 后再发起下一条查询；事务内禁止等待浏览器退出、另取数据库连接或写外部审计。
   - 所有 SQL 使用显式列与参数化绑定；禁止为全库开启 `PRAGMA foreign_keys = ON`。
   - 远程浏览器审计使用 `remotebrowser.WriteAudit`（只插入、随机 ID + `traceId`），禁止记录 Cookie、真实会话 ID、完整 URL、查询串、页面标题、按键、剪贴板或文件内容。
5. **前端兼容与交互红线**：
   - 严守 Chrome 92+ 基线，每次前端改动必须通过 `(cd console && pnpm build)`（自动执行 `scripts/check-compat.sh` 和 `scripts/check-icons.mjs`）。
   - 工作台 `/#/remote-browser/{siteId}` 挂载/刷新时**只允许**调用 `GET /sessions/current`；返回 `204` 时仅展示「启动会话」按钮，严禁隐式或刷新自动建会话。
   - 工作台挂载期间不得恢复 `App.jsx` 的全局 `touchSession` 或 5 秒 `listAppConfigs` 轮询；空闲提醒遮罩期间严禁转发普通键鼠输入。
6. **工作区与 Git 纪律**：
   - 严禁修改、覆盖或提交用户已有未提交改动（例如 `.github/workflows/check.yml` 如有本地修改请保持不动，切勿 `git add -A`）。
   - 严禁在未实测的环境伪造验收结果；未实测项必须诚实标记 `未验证`。

---

## 2. 已搭建的骨架与核心代码清单（可直接复用）

以下骨架已通过 `go test -race ./...`、`go vet ./...`、`pnpm build` 及 Linux `amd64`/`arm64` 交叉编译验证：

| 模块 | 文件路径 | 已完成能力 | 待补全重点 |
|---|---|---|---|
| **共享协议** | `console/internal/browserproto/{protocol,frame,messages,protocol_test}.go` | 协议版本、WSS 子协议、错误码、严格 JSON 解码（拒未知字段）、§7.2 二进制帧编解码（4B BE 头长 + 4KiB 头/8MiB 载荷上限）、Unix Socket 长度前缀封装、单测 | 按 M0–M2 实测按需微调字段，保持严格校验与大小上限 |
| **Console 核心** | `console/internal/remotebrowser/{config,origin,context,store,peercred_*,worker_client,session,service,remotebrowser_test}.go` | `[remote_browser]` & `sites.toml` 校验与规范化、SHA-256 `PolicyDigest`（改 `name` 不变）、导航 URL 校验与展示脱敏、`OriginGuard`（直连 TLS + `trusted_proxies`）、`remote_browser_grants` 迁移与事务 CRUD、无覆盖审计 `WriteAudit`、会话状态机/配额/幂等/单控制端/`BeginDrain`/`EndDrain`、REST 路由骨架、单测 | `UnixWorkerClient` 持久多路复用连接与租约续期；`handleSessionStream` WSS↔IPC 双向桥接与节流 `touchSession`；空闲提醒下发；M2 流式上传/下载 handler |
| **Worker 核心** | `console/internal/browserworker/{config,launch_args,cdp_pipe,screencast,clipboard_probe,proc_*,check,server,worker_test}.go` + `console/cmd/mooncell-browser/main.go` | `worker.toml` 校验、加固 Chromium 参数基线与禁参校验、纯 Go `--remote-debugging-pipe`（fd 3/4 + NUL 分帧 + EOF 唤醒等待者）、有界 2 槽 `FrameGate`（代次 `epoch` + 覆盖丢帧）、固定只读选区探针 `ReadOnlySelectionProbeJS`、Linux `Setpgid`/`KillProcessGroup`/`SO_PEERCRED`/`/dev/shm` 诊断、`--check` CLI 框架、单测 | 真实 Chromium 启动（`ExtraFiles` fd 3/4）与进程树回收；`--check` 实机探针与中文渲染测试图；Target/Fetch 导航事前拦截；Screencast + Input/IME + 多标签/弹窗；M2 文件选择/下载/剪贴板实现 |
| **Console 主干接线** | `console/internal/consoleapp/{config,db,users,auth,app,selfupdate,remote_browser_integration_test}.go` + `console/vite.config.js` | `[remote_browser]` 配置、无条件表迁移、`loginSession.UserID`、`listUsers`/`createUserBundle`/`updateUserBundle`/`deleteUserWithID` 原子 `user_id` 授权、`features.remoteBrowser`、登录过期/撤权/改密/删用户失效钩子、`selfUpdate` 排空门禁、Vite `/api` `ws:true` 代理、集成单测 | 补充完整端到端 HTTP/WSS/撤权竞态/自更新竞态单测 |
| **前端骨架与样式** | `console/src/lib/remotebrowser-api.js`、`console/src/styles/remote-browser.css`、`console/src/pages/{RemoteBrowser,BrowserWorkspace}.jsx`、`console/src/components/Shell.jsx`、`console/src/App.jsx`、`console/src/pages/Users.jsx` | 兼容纯文本 404/204 的 API 客户端与二进制帧解码器、Mooncell 令牌全屏工作台完整 UI/样式（浅色+深色、Chrome 92 兼容）、显式启动流程、单控制端冲突/断线/结束/空闲倒计时/JS 弹窗 UI、跳过 `App.jsx` 全局续期与轮询、用户管理页 `RemoteBrowserGrantPicker`（防误清空 + 过期摘要提示） | 完整指针/滚轮/键盘/IME 去重与失焦释放、`ResizeObserver` 防抖视口同步与隐藏页停流、M2 上传选择器/下载进度取消/剪贴板交互 |

---

## 3. 分里程碑任务 TODO 与关键 Commit 节点

请按 **M0 → M1 → M2 → M3** 严格推进，**每完成一个关键节点（小里程碑）必须跑通对应验证并创建一个清晰的 Conventional Commit**。

### Milestone M0：真实 Chromium 技术验证（打通端到端最小闭环）

- [x] **M0.1 Worker 真实 Chromium 生命周期与 `--check` 实机探针**
  - 在 `browserworker` 实现 Chromium 启动器：`os.Pipe()` 构造 fd 3/4（通过 `exec.Cmd.ExtraFiles` 仅传两端，关闭子进程未用端）、每会话独立 `--user-data-dir`、`ApplyProcessGroup`、优雅 `Browser.close` → 超时 `KillProcessGroup` → `Wait()` → 后代残留检查 → 删除临时目录。
  - 完善 `browserworker.RunCheck`（`mooncell-browser --check`）：用随包内置的无敏感数据 HTML 测试页（含“审批金额 ¥1,234.50”），真机实测沙箱启动、无外部调试监听、私有 CDP 管道、`Page.startScreencast` + `Page.screencastFrameAck`、`Emulation.setDeviceMetricsOverride`、`Input.insertText`、切标签、保存脱敏测试图、验证正常与异常退出后零进程/零目录残留，记录真实 `browserVersion`。
  - 补充 Worker 进程管理与协议替身单测。
  - **Commit 节点**：`feat(browserworker): implement Chromium pipe launcher, lifecycle cleanup, and live --check probe`

- [x] **M0.2 Worker CDP 会话控制器（画面推流 + 键鼠/中文输入 + 导航/多标签/原生控件处理）**
  - 实现单会话多标签管理（`Target.setAutoAttach(waitForDebuggerOnStart=true, flatten=true)`、新建/激活/关闭标签、`target="_blank"`/`window.open` 保留 opener、超 `max_tabs` 明确提示、`Page.frameNavigated` 同步脱敏地址栏与前后退状态）。
  - 实现 `Fetch.enable` 请求阶段导航与子框架起源校验（拒绝非允许来源、用户凭据、内部协议及资源源作顶层页，每个暂停请求必须 continue/fail/超时取消；同时处理 `Fetch.authRequired` 主动取消 HTTP Basic/Digest 挑战并给工作台发提示，限频防死循环）。
  - 实现活动标签 `Page.startScreencast`（JPEG 80 起步，动态 ≤ 12fps，≤ 1920×1080）：解码 Base64 → 立即发 `Page.screencastFrameAck`（不在回调中阻塞网络写）→ 经 `FrameGate` 限流发帧；处理 `frameAck` 与隐藏页暂停/恢复重发首帧。
  - 实现 `Input.dispatchMouseEvent`（按下/抬起/移动/双击/滚轮）、`Input.dispatchKeyEvent`、`Input.insertText`（中文输入）、`Page.javascriptDialogOpening`/`Page.handleJavaScriptDialog`（弹窗转发）、拦截 `window.print()` 发不受支持提示。
  - 升级 Console ↔ Worker Unix Socket 为每站点持久多路复用连接（含管理连接断开与租约超时回收）。
  - **Commit 节点**：`feat(browserworker): implement CDP tab manager, Fetch origin guard, screencast, and input bridge`

- [x] **M0.3 Console WSS 桥接 + BrowserWorkspace 完整交互闭环（完成 M0 实测）**
  - 实现 `remotebrowser/service.go` 的 `handleSessionStream`（`coder/websocket` 协商 `mooncell.browser.v1`、严格 Origin/HTTPS 校验、单控制端 `AttachController`/`DetachController`、单写协程控制消息优先、读写超时与限流、仅接受有效输入/导航/continue 时节流调用 `touchSession`）。
  - 完善 `BrowserWorkspace.jsx`：`ResizeObserver` 防抖发 `resize`、`visibilitychange` 隐藏页停流与切回补帧、完整鼠标移动（节流）/拖拽/滚轮归一化/键盘快捷键/失焦释放按键、中文 IME `compositionend`/`beforeinput`/`input` 去重与固定输入条联动。
  - 编写本地隔离测试 OA 页（含中文表单、原生 `<select>`、`<input type="date">`、右键菜单、HTTP 401 Basic Auth、审批打印按钮、表格筛选、`target="_blank"` 详情页、WebSocket、跨站重定向），用真实 Chromium 跑通 M0 端到端验证并记录 M0 控件行为与性能数据。
  - **Commit 节点**：`feat(remote-browser): complete M0 WSS bridge, workspace input/resize, and live Chromium verification`

---

### Milestone M1：核心功能完善、安全与全量验收（A01–A09、A11–A12）

- [x] **M1.1 完整生命周期、空闲提醒、撤权竞态与自更新排空测试**
  - 实现服务端空闲倒计时预警（到期前下发 `idleWarning` 带 `deadlineUnixMs`，遮蔽普通输入，仅接受合法 `continue` 复核登录+授权+控制端+截止时间后续期；超期不可复活）。
  - 完善周期巡检：校验 `loginSessionActive`、当前 `HasValidSiteGrant`、断线 `reconnect_seconds` 回收与启动超时回收。
  - 补全单测与并发竞态测试（`-race`）：
    - `OriginGuard`（直连 TLS、可信/非可信代理、伪造/多值转发头、缺失/null/错误 Origin、多入口拒绝）；
    - `WriteAudit` 并发无覆盖、`traceId` 关联、准入审计失败拒绝创建、关闭始终执行；
    - 创建/重连/撤权/改密/删用户/策略变化并发竞态、自更新 `BeginDrain`/`EndDrain` 与活动会话 `409`。
  - **Commit 节点**：`feat(remotebrowser): complete idle warning, lifecycle sweeps, and security regression tests`

- [x] **M1.2 独立 HTTPS/WSS Playwright E2E 与 M1 验收（A01–A09、A11）**
  - 在 `console/e2e/` 新增独立的远程浏览器 E2E 套件与临时自签名 HTTPS 测试启动器（不修改现有 HTTP `playwright.config.js` 的默认行为，不为测试放宽生产授权/TLS/沙箱策略）。
  - 覆盖 A01–A09、A11 核心场景，删除 M0 遗留的临时硬编码入口（如有）。
  - 确认现有全量回归（`pnpm build`、`go test -race ./...`、`go vet ./...`、`pnpm test:e2e`）全部通过。
  - **Commit 节点**：`test(remote-browser): add HTTPS/WSS E2E suite covering A01-A09 and A11`

---

### Milestone M2：办公增强（受控剪贴板、单文件上传与下载，A10）

- [ ] **M2.1 受控纯文本复制粘贴**
  - Worker 侧实现 `IPCCopy`（在 CDP 隔离执行环境运行固定常量 `ReadOnlySelectionProbeJS`，校验授权、文档代次、活动标签与焦点，拒绝密码框/隐藏域/无选区/跨域 iframe/超 16 KiB）与 `IPCPaste`（校验授权、焦点与 16 KiB 上限后 `Input.insertText`）。
  - 前端 `BrowserWorkspace.jsx` 接入主动复制（写入本地剪贴板失败给清晰提示）与主动粘贴（弹出确认或用户主动触发，不后台同步）。
  - **Commit 节点**：`feat(remote-browser): add controlled plain-text copy/paste with fixed isolated probe`

- [ ] **M2.2 受控单文件上传与下载（进度、限额与取消）**
  - Worker 侧实现 `Page.setInterceptFileChooserDialog` → 签发绑定 `(session, tab, epoch)` 的一次性短期 `chooserId` → 流式写入专属目录（校验单文件 ≤ `max_file_mib`、会话暂存目录 ≤ 64 MiB、拒目录/路径穿越/符号链接）→ `DOM.setFileInputFiles` 交给原输入框；任何导航/超时/撤权/取消立即作废并清理。
  - Worker 侧实现 `Browser.setDownloadBehavior`（落会话专属目录）+ `Browser.downloadWillBegin` / `Browser.downloadProgress` → 仅对已完成文件签发 `transferId`；超限立即中止并删残余。
  - Console 侧实现 `POST /sessions/{id}/uploads/{chooserId}`（流式透传 Worker，不落 Console 盘，`MaxBytesReader` 硬截断）与 `GET /sessions/{id}/downloads/{transferId}`（认证流式附件、`Content-Disposition: attachment`、`Cache-Control: no-store`），及 `cancelTransfer` 幂等取消与审计（仅记方向、字节数、结果与 `traceId`）。
  - 补全 A10 单测与隔离测试站双向哈希一致、取消、超限、跨登录、中文文件名验证。
  - **Commit 节点**：`feat(remote-browser): add controlled single-file upload/download and A10 verification`

---

### Milestone M3：离线交付物、安装模板与验收报告（A12）

- [ ] **M3.1 离线构建、部署模板与回滚文档**
  - 保持 `deploy/build-release.sh` 原基础包不变，新增可选附加打包脚本或参数产出 `mooncell-browser`（Linux `amd64`/`arm64`）、systemd 服务模板（显式非 root `User=`/`Group=`、`MemoryMax`/`TasksMax` 示例、目录 `0750` 权限）、`sites.toml` 与 `worker.toml` 脱敏样例、离线安装/卸载/回滚说明。
  - 完成 A12（离线兼容升级、关闭功能回退）验证与 §10.2 轻量化测量（1 标签 1366×768、3 标签 1080p、PSS/内存/带宽/首屏/输入延迟/20 轮回收）。
  - 输出验收报告 `docs/remote-browser-acceptance-report.md`：按 A01–A12 列明环境、步骤、实测结果、性能数据，**如实单列未验证项**（如 UOS/麒麟真机、内网 CA、真实人工中文输入法、真实反向代理等）。
  - **Commit 节点**：`chore(deploy): add mooncell-browser packaging, systemd templates, and acceptance report`

---

## 4. 每次 Commit 前的必跑验证命令

```sh
# 1. 前端构建 + Chrome 92 兼容检查 + 图标完整性检查
(cd console && pnpm build)

# 2. Go 全量单测（含竞态检测）与静态检查
(cd console && go test -race ./...)
(cd console && go vet ./...)

# 3. Linux amd64 / arm64 静态交叉编译验证（Console + Worker）
(cd console && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/mc-console-amd64 . && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/mc-browser-amd64 ./cmd/mooncell-browser)
(cd console && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/mc-console-arm64 . && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/mc-browser-arm64 ./cmd/mooncell-browser)
rm -f /tmp/mc-console-amd64 /tmp/mc-browser-amd64 /tmp/mc-console-arm64 /tmp/mc-browser-arm64

# 4. 里程碑收尾必跑：现有全量 E2E + 远程浏览器专项 E2E
(cd console && pnpm test:e2e)
```
