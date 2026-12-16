# Mooncell 轻量远程浏览器 — 验收报告与性能基线

> 上位规范：[`docs/remote-browser-technical-design.md`](./remote-browser-technical-design.md)（v1.1）  
> 任务基线：[`docs/remote-browser-todo.md`](./remote-browser-todo.md)  
> 报告日期：2026-12-15
>
> 2026-12-16 更新。下文的 20 MiB 单文件和 64 MiB 会话限额仅适用于历史基线。当前版本取消了这两项限制，升级与回退见[技术方案第 8 节](./remote-browser-technical-design.md)。
>
> 状态说明：本报告严格区分**真实浏览器通过**、**模拟+单测通过**、**本机演练通过（目标机未验证）**与**未验证**，不伪造未实测环境数据。

---

## 1. 测试与构建环境

| 项目 | 实测值 |
|---|---|
| 宿主机 OS / 架构 | `darwin 24.6.0` / `arm64`（10 核 CPU） |
| Go 工具链 | `go version go1.26.4 darwin/arm64` |
| Node / 前端构建 | `v24.13.1` / Vite + Chrome 92 兼容检查（`check-compat.sh` + `check-icons.mjs`） |
| 远端浏览器运行时 | Playwright `chrome-headless-shell`（`HeadlessChrome/149.0.7827.55`） |
| 离线自检（`mooncell-browser --check --json`） | `ok=true`（非 root `uid=501`、私有 CDP 管道、视口/标签/中英文输入、中文测试图 `13146 bytes`、正常关闭 `17.3ms` / 异常关闭 `5.3ms` 零残留；非 Linux 宿主机 `/dev/shm` 与 `/proc` 监听关联检查标为 `warn`/跳过，生产 Linux 为强制项） |
| 目标交付交叉编译 | `linux/amd64`、`linux/arm64`（`CGO_ENABLED=0`，静态编译均通过；目标机实机运行**未验证**） |

---

## 2. 验收矩阵（A01–A12）

| 编号 | 场景摘要 | 判定等级 | 关键观察结果与验证证据 | 遗留/未覆盖边界 |
|---|---|---|---|---|
| **A01** | 旧配置、未装浏览器、功能关闭、纯文本 404 | **真实浏览器通过** | `enabled=false` 时不要求 `sites_file`/Chromium，侧栏无入口，`/api/remote-browser/*` 返回纯文本 404，无 Worker 连接/Chromium 进程，既有模块正常。证据：`console/e2e/remote-browser/a01-a02.rb.js`、`console/internal/consoleapp/remote_browser_integration_test.go`。 | 目标内网旧版本现场升级未实测。 |
| **A02** | 缺运行时、沙箱/共享内存诊断、套接字身份不符、单站点宕机 | **真实浏览器通过 + 模拟单测通过** | 单站点离线按站点返回诊断状态，创建失败不伪装 ready、不占用可恢复会话，其他站点可用；`--check` 逐项输出诊断；`browserworker.ValidateLaunchArgs` 禁止 `--no-sandbox`/`--remote-debugging-port`。证据：`a01-a02.rb.js`、`browserworker/worker_test.go`、`--check --json`。 | Linux 内核 `SO_PEERCRED`、`setuid chrome-sandbox`、`/dev/shm` 不足实机触发**未验证**。 |
| **A03** | 模拟 OA 站（图片、接口、登录跳转、WS、详情页）流量出口 | **真实浏览器通过** | 客户端仅连接 Mooncell HTTPS/WSS，无向业务站直连请求；OA 服务端访问日志证实请求来自 Worker 进程每会话受控出口；无辅助资源直连泄漏。证据：`a03-a07.rb.js`、`remotebrowser/live_oa_test.go`。 | 生产 Linux `nftables`/UID 出站白名单未在目标机验证。 |
| **A04** | 未授权导航、弹窗、跨站重定向、后台/WS 请求、共享地址隔离 | **真实浏览器通过 + 模拟单测通过** | 非允许源导航、资源源作顶层页、跨站重定向、反斜杠/重复 `Location` 头、未知 frame 均 fail-closed 拦截；`egress_proxy` 阻断 DNS 重绑定/回环元数据/自连端口，非 TLS 明文 CONNECT 须为 WebSocket Upgrade 且在允许源内；测试接收端无越界命中。证据：`a03-a07.rb.js`、`browserworker/session_controller_live_test.go`、`browserworker/egress_proxy_test.go`、`browserworker/session_events_test.go`。 | 真实业务 SSO（如 CAS/OIDC/SAML）未接入测试。 |
| **A05** | 多用户、同用户多登录、同名重建、授权事务、旧客户端编辑 | **真实浏览器通过 + 单测通过** | 按不可变 `user_id` 持久化授权，同名删除重建无授权继承；旧客户端未提交 `remoteBrowserGrants` 字段时保留原授权，提交 `[]` 显式清空；单事务原子提交，失败整笔回滚；单会话配额拒绝并发第二会话。证据：`a05-users.rb.js`、`consoleapp/remote_browser_integration_test.go`、`remotebrowser/remotebrowser_test.go`。 | 无。 |
| **A06** | 原生下拉/日期、右键、HTTP 401 Basic Auth、打印、中文输入、Tab/提交 | **真实浏览器通过（人工输入法未验证）** | 普通文本框/`textarea`/`contenteditable` 中文提交值正确且无重复输入；悬浮 IME 输入条与最近点击定位工作正常；HTTP 401 Basic Auth 挑战由 `Fetch.authRequired` 主动取消并向工作台提示且限频，不挂起、不传 Mooncell 凭据；`window.print()` 返回不受支持提示不阻塞；网页自绘右键菜单正常。证据：`a03-a07.rb.js`、`browserworker/session_controller_live_test.go`、`browserworker/input_commands_live_test.go`。 | 真实操作系统拼音输入法候选框位置/组合键体验需人工实测（**未验证**）；无头 Chromium 下原生 `<select>` 与 `<input type="date">` 系统弹层不可见（与设计 §7.1 一致，须以键盘/输入替代并按目标机浏览器复测）。 |
| **A07** | 1366×768、1920×1080、125% 缩放、视口调整、三标签切换 | **真实浏览器通过** | Canvas 按真实帧尺寸等比绘制并换算 CSS 坐标，边角/表格点击准确，双击选词不受聚焦切换污染；切标签/调窗递增 `epoch` 防止旧帧覆盖；失焦/移出自动释放按键与鼠标状态。证据：`a03-a07.rb.js`、`browserworker/session_controller_live_test.go`。 | 真实 125% 系统 DPI 物理显示器人工观感未测。 |
| **A08** | 首次进入/204/F5/重挂载/结束后刷新、短线与超时、并发控制端、慢端 | **真实浏览器通过 + 单测通过** | 进入/刷新仅查 `GET /sessions/current`，`204` 时仅显「启动会话」；同 `requestId` 幂等；F5 与重挂载恢复当前会话；结束后刷新不复活；第二控制端收到冲突提示不抢占；短线重连恢复，超过 `reconnect_seconds` 自动回收；慢控制端按有界队列覆盖旧帧、控制消息优先、过慢断开不阻塞站点多路复用。证据：`a08-session.rb.js`、`remotebrowser/stream_test.go`、`remotebrowser/worker_client_test.go`。 | 真实跨机房高丢包弱网未实测。 |
| **A09** | 空闲预警/误触阻断/其他页续期/主动继续/退出/到期/撤权/改密/删用户竞态 | **真实浏览器通过 + 并发 `-race` 单测通过** | 工作台挂载期间停用全局 `touchSession` 与 5 秒轮询；纯鼠标移动不续期；预警遮罩期拦截普通键鼠输入，仅合法 `continue`（校验登录/授权/控制端/截止时间）可解除；其他标签延长登录态不自动延长远程浏览器会话；到期、撤权、改密、删用户及创建竞态均在 1 秒内存巡检/撤权围栏下及时清屏停传并回收。证据：`a09-idle.rb.js`、`remotebrowser/remotebrowser_test.go`、`remotebrowser/stream_test.go`。 | 无。 |
| **A10** | 受控剪贴板、单文件上传与下载（开关、中文名、取消、大文件、跨登录、密码框/iframe） | **真实浏览器通过 + `-race` 单测通过** | 三项能力默认关闭且各自独立校验；开启剪贴板时仅在 CDP 隔离世界运行编译期常量 `ReadOnlySelectionProbeJS`，拒绝密码框/隐藏域/无选区/跨域 iframe/超 16 KiB，不后台同步；开启上传时拦截文件选择器并签发一次性 `(session, tab, epoch, backendNodeId)` `chooserId`，Console 零落盘流式透传 Worker，校验单文件请求完整性，文档替换或取消时清理；开启下载时仅对已完成文件签发 `transferId`，附件头含 RFC 5987 中文文件名与 `nosniff`/`no-store`，流中复核登录与会话归属，双端 SHA-256 哈希一致；审计仅记方向、字节数、结果与 `traceId`。证据：`a10-clipboard.rb.js`、`a10-transfers.rb.js`、`browserworker/session_clipboard_live_test.go`、`browserworker/session_transfers_test.go`、`remotebrowser/transfers_test.go`。 | 大文件在真实内网反代缓冲配置下（如 nginx `proxy_request_buffering off`）的端到端传输未实测。 |
| **A11** | 自更新与创建竞争、更新失败回退、Worker 异常退出及重启 | **真实浏览器通过 + `-race` 单测通过** | 活动会话期间自更新返回 `409`，排空态拒绝新建；更新失败调用 `EndDrain` 恢复准入；Worker 异常退出后 Console 事件面立即收尾会话，无僵尸进程残留，Worker 重启后无法认领旧会话。证据：`a11-lifecycle.rb.js`、`consoleapp/remote_browser_integration_test.go`、`remotebrowser/stream_test.go`、`browserworker/server_integration_test.go`。 | Linux `systemd` `KillMode=control-group` 真机强杀回收未实测。 |
| **A12** | 离线安装、兼容升级、关闭功能并回退 | **本机演练通过（目标机未验证）** | `deploy/build-release.sh` 与 `deploy/install.sh` 保持零变更、基础包零浏览器依赖；`deploy/build-remote-browser.sh` 离线产出 Linux `amd64`/`arm64` 可选包及 `SHA256SUMS`；本机演练启用并授予用户站点权限后，将 `enabled` 改回 `false` 重启同库 Console，确认 `/api/remote-browser/sites` 恢复纯文本 404、`features.remoteBrowser=false` 且既有用户登录与数据完好。证据：本报告第 3、4 节实测与全量既有 `pnpm test:e2e` 回归。 | 目标内网离线主机（UOS/麒麟）实际执行 `install-remote-browser.sh` 与 systemd 启动**未验证**。 |

### 2026-12-16 文件传输与会话回归

| 复核范围 | 本机结果 |
|---|---|
| 上传提交 | 多文件、附加字段和截断请求在交付前被拒绝，已绑定的传输取消。空文件、整分片边界及超过旧配置的文件均可提交。见 [Console 回归用例](../console/internal/remotebrowser/transfers_test.go#L219) |
| 回收确认 | 模拟 Worker 关闭失败及真实文件系统清理错误。未确认时保留名额并阻止排空，清理成功后释放。首次回归发现连接离线站点会误占用名额，已将未发送 `IPCOpen` 的失败与发出后的超时分开处理。见 [Console 名额测试](../console/internal/remotebrowser/remotebrowser_test.go#L817)和 [Worker 清理测试](../console/internal/browserworker/server_integration_test.go#L284) |
| 弹窗与列表 | 刷新后原弹窗仍可响应。恢复下载链接、已交付文件及已取消记录，取消记录不能下载，新会话列表为空。见 [弹窗测试](../console/e2e/remote-browser/a03-a07.rb.js#L132)和 [传输测试](../console/e2e/remote-browser/a10-transfers.rb.js#L122) |
| 暂存生命周期 | 真实 Chromium 验证文档切换清理，同一会话内直接触发同文档失效处理，检查文件保留。用推进清理时间的方式检查过期文件、在读下载、停滞上传及子框架清理。见 [生命周期测试](../console/internal/browserworker/session_transfers_test.go#L461) |
| 大文件 | 真实 Worker 与 Chromium 双向传输 65 MiB + 17 字节并核对 SHA-256。HTTPS/WSS 端到端上传 21 MiB + 7 字节并核对 SHA-256，下载未声明总长的 21 MiB + 13 字节并逐字节核对 |
| 工程检查 | macOS 上 Console 和 Agent 的 `go test -race -count=1 ./...` 与 `go vet ./...` 通过。Console 含子测试 463 项通过，Linux 专用自更新架构和摘要检查 2 项跳过。远程浏览器 HTTPS/WSS 11 项和原有前端 49 项通过。Console 和 Worker 交叉编译通过 Linux amd64、arm64 |

本次未在目标 Linux 主机部署，也未验证实际内网代理、业务站点、GB 级长时传输或真实磁盘写满。暂存盘不足使用 `ENOSPC` 和 `EDQUOT` 错误映射测试。下文历史制品与性能数据不代表本次工作区构建。

### M1 专项安全与审计回归证据（§10.1 补充要求）
- **Origin / 代理 / WSS 校验**：`TestOriginGuardStrictHTTPSAndTrustedProxies`、`TestOriginGuardRejectsAmbiguousHeadersAndBadOrigins`、`TestOriginAndSiteHardeningEdgeCases`、`TestSessionStreamRejectsMissingRequiredSubprotocol` 覆盖直连 TLS、可信/非可信代理、伪造/多值转发头、缺失/`null`/错误 Origin、多入口拒绝及生产/Vite WSS 双向收发。
- **审计完整性**：`TestGrantsAtomicityAndConcurrentAudit`、`TestAuditTraceCorrelationAndCloseAlwaysExecutes`、`TestAdmissionAuditFailureRejectsCreateAndCloseStillExecutesWhenAuditFails` 覆盖并发写无覆盖、`traceId` 关联、准入审计失败拒建、关闭路径始终执行及保留条数裁剪。

---

## 3. 轻量化测量数据（§10.2）

> **测量口径声明**：本组数据在本机 `macOS arm64`（回环 RTT < 1 ms）下使用独立隔离测试 OA 页与真实 `chrome-headless-shell`（`HeadlessChrome/149.0.7827.55`）采集。macOS 无 Linux `/proc/<pid>/smaps_rollup` PSS 与 systemd cgroup 统计，表中浏览器内存为**完整进程树（浏览器主进程 + 全部子进程）RSS 求和**（因重复计入共享只读页，通常高于 Linux 实际 PSS）；Linux 真机 PSS/cgroup 与 `/dev/shm` 峰值须在目标机复测。

### 3.1 延迟、滚动与回收指标

| 指标 | 测法与样本量 | 实测结果 | §10.2 试点参考目标 | 达标与分析 |
|---|---|---|---:|---|
| **冷启动首屏**（1 标签 1366×768） | 点击「启动新会话」至首个可识别业务帧（排除空白帧），连续 20 次 | Min `185.05 ms` / P50 `200.32 ms` / **P95 `218.47 ms`** / Max `219.20 ms` | P95 ≤ 5,000 ms | 达标（远优于目标） |
| **输入响应**（1 标签 1366×768） | 按键触发远端页高对比色块翻转，同客户端计时至 Canvas 像素变化，100 次 | Min `22.66 ms` / P50 `90.82 ms` / **P95 `94.74 ms`** / Max `95.04 ms` | P95 ≤ 250 ms | 达标 |
| **30 秒连续滚动与收敛**（1 标签 1366×768） | 连续 30.01 秒每 120 ms 滚轮往返滚动，记录帧数、带宽与停滚后末帧收敛时间 | 共 `248` 帧（均 `8.26 fps`）、下行 `667.6 KiB/s`、**停滚后末帧收敛 `727.9 ms`** | 停滚后 ≤ 500 ms | **高于 500 ms 目标（保留原始数据）**：实测 30 秒内帧率稳定无累积积压，超出主要源于 Chromium 默认平滑滚动减速惯性叠加 12 fps 采帧间隔（~83 ms）；若目标业务含高频长列表滚动，建议在目标机结合真实内网 RTT 复测并评估调高滚动帧率上限或平滑滚动策略。 |
| **Fetch 拦截首屏开销**（20 资源页：1 HTML + 19 SVG） | 同站 20 资源页加载完成时间：经 Worker `Fetch.enable` + 出口代理（9 次有效）对比直连基线（10 次） | 经 Worker：P50 `11.9 ms` / P95 `38.3 ms` / 均 `15.94 ms`；直连：P50 `9.1 ms` / P95 `12.3 ms` / 均 `9.63 ms` | 记录真实影响 | 净拦截额外开销约 **P50 `+2.8 ms` / 均 `+6.3 ms`**（P95 尾延 `+26.0 ms`），对办公页首屏影响轻微。 |
| **20 轮连续开关回收** | 连续 20 轮创建→首帧→关闭，核对每轮回收耗时、进程与临时目录残留、Worker RSS/FD | 回收耗时 Min `28.03 ms` / P50 `29.23 ms` / **P95 `32.74 ms`** / Max `35.10 ms`；残留进程 **`0/20`**、残留目录 **`0/20`**；20 轮后 Worker RSS `18.00 MiB`、FD `14`（空闲基线 `10`） | ≤ 10,000 ms，零残留，无持续增长 | 达标，无进程、目录或 FD 泄漏。 |

### 3.2 服务器资源与带宽基线

| 场景 | Console RSS / CPU | Worker RSS / CPU / FD | Chromium 进程树（进程数 / RSS 求和 / CPU） | 会话临时目录 | 活跃滚动下行带宽 |
|---|---|---|---|---|---|
| **模块关闭**（`enabled=false`） | `46.03 MiB` / `0.1%` | 未启动 | `0` 进程 | `0 MiB` | — |
| **模块开启、Worker 空闲** | `45.92 MiB` / `0.1%` | `9.70 MiB` / `0.0%` / `10 FD` | `0` 进程 | `0 MiB` | — |
| **1 会话 × 1 标签（1366×768）** | ~`46 MiB` | `18.39 MiB` / `1.2%` | `4` 进程 / `267.45 MiB` / `11.5%` | `1.70 MiB` | `667.6 KiB/s`（`8.26 fps`） |
| **1 会话 × 3 标签（1920×1080）** | ~`46 MiB` | `20.97 MiB` / `2.6%` | `6` 进程 / `638.03 MiB` / `20.1%` | `1.70 MiB` | `1251.3 KiB/s`（`9.22 fps`） |

> **容量建议**：单会话 3 标签 1080p 进程树 RSS 求和为 `638 MiB`（`mooncell-browser@.service` 默认保守 `MemoryMax=1536M` 已留 >2.4× 余量）。正式试点按单会话起步，结合目标机实际业务页复杂度与 Linux cgroup `memory.peak` 实测后再调大并发。

---

## 4. 离线交付物与校验清单（A12）

- **基础发布包零变更核验**：`git diff deploy/build-release.sh deploy/install.sh` 为空，既有基础包不含任何浏览器依赖。
- **可选附加包构建命令**（`VERSION=db0491f ARCH=all ./deploy/build-remote-browser.sh`，离线交付目录 `deploy/release/mooncell-browser-{amd64,arm64}/`）：

| 架构 | 制品文件 | 大小 | SHA-256（构建基线 `db0491f`） |
|---|---|---|---|
| `linux/amd64` | `mooncell-browser` | `7.5 MiB` | `bd3797cbdb56c9fcb976aef6de5d47cb5285120e38e4686729c63e112ce87892` |
| `linux/arm64` | `mooncell-browser` | `6.9 MiB` | `5413294be939119586610a3bd698ca196113653e5a19445a12224176d1327f76` |
| 通用模板 | `mooncell-browser@.service` | — | `1bc6052e3817096c1f7158a6f9cd945b408abcc51c13b2795b321682c56974b8` |
| 通用模板 | `sites.toml.example` | — | `d595a54286103f9c1ed797631f7e7f7322a2eb6a82aec82ea5a36343588fbaac` |
| 通用模板 | `worker.toml.example` | — | `0a5d690b57974659e06cba7dea5b9c3ba453cc32cb0d12fb6a988902eb05cf07` |
| 通用模板 | `console-remote-browser.toml.example` | — | `6b581f13716e045aceefb7133117999d6a03e7b680be158273773b3346711ce9` |
| 通用脚本 | `install-remote-browser.sh` | — | `7a7a2b43605419e99f48e776da5609115ec75b62aba669b68e035dfb48d5b802` |
| 通用文档 | `README.md` | — | `662d1dfe5a70fd1e8171b4c68da9211d05b3eb6d1c9db235ffc01df6545c66fc` |

> 正式打标发布时，以构建脚本同目录生成的 `SHA256SUMS` 为准并在目标内网机通过 `sha256sum -c SHA256SUMS` 复核。快速停用与回滚演练见 [`deploy/remote-browser/README.md`](../deploy/remote-browser/README.md)。

---

## 5. 代码 Review 修复记录摘要

在接手 Devin 已完成的 M0.1–M2.1 后，通过并行安全/并发/前端审计修复了以下关键缺陷并补充回归测试：
1. **Worker 网络出口、Fetch 与生命周期加固**（`15ef947`）：补全 `egress_proxy` 解析后 IP 的 DNS 重绑定/云元数据/自连端口拦截，非 TLS CONNECT 拨号前验证 WebSocket Upgrade 请求头；`isTopLevelFrame` 改为 fail-closed；拦截含反斜杠或重复 `Location` 重定向头；修正 `lowCh` 帧满不再断开站点控制连接；限制 IME 文本 512B/换行；清理残留 `ws_*` 目录；Linux `/proc/<pgid>/fd` 监听关联检查加固；拒绝通知改为令牌桶限频。
2. **Console 会话竞态、重连与空闲/权限边界修复**（`ace03c4`）：增加 `OpeningDone` 屏障消除并发 `OpenSession`/`CloseSession` 竞态；`AbortReservation`/`AbortAttachController` 保留 `DetachedAt` 并校验 `reconnect_seconds`；站点多路复用断开自动回收活动会话；分离帧丢弃与控制可靠通道（`ErrWorkerConsumerSlow`）；修正纯鼠标移动不续期空闲/登录；修正 `idleWarningLead = min(1m, idleTimeout/3)`；严格校验非 root `worker_user`、`Origin`/`Host`、`DecodeStrictJSON("null")` 与 `NaN` DSF；授权差异计算与审计纳入 `updateUserBundle` 事务并与封禁/解封围栏联动。
3. **前端工作台 IME/指针/WSS 与 E2E 修复**（`48083aa`）：修正悬浮 `.rb-ime-float` 唯一焦点宿主、`keyCode=229`/`Process`/`Dead` 放行、Esc 取消与去重标志；修正指针捕获坐标裁剪、聚焦切换误判双击、侧键屏蔽、非 passive 原生 `wheel` 监听；清理过期 WS `onclose`/`createImageBitmap` 回调；补齐隐藏页/空闲继续恢复推流与 §7.1 启动重试契约；Console 拆出 1 秒零 DB 内存巡检消除过期释放延迟。
4. **M2.2 单文件上传/下载闭环**（`db0491f`）：补全文件选择器拦截、一次性绑定 `chooserId`、Console 零落盘流式上传与认证附件下载、64 MiB/单文件限额、幂等取消与脱敏审计，并通过 live Chromium 单测与 HTTPS/WSS E2E（A10）验证。

---

## 6. 未验证项（上线前须在目标内网机实测）

以下条目因当前环境为 macOS arm64 开发机且未连接真实内网业务，**明确标记为 `未验证`**：

1. **目标操作系统与架构真机运行**：UOS（统信）、银河麒麟（`linux/amd64` 与 `linux/arm64`）实机部署、Chromium 沙箱（user namespace 或 setuid `chrome-sandbox`）及中文字体（`fonts-noto-cjk`/`wqy-zenhei`）渲染清晰度。
2. **Linux 内核与宿主机隔离机制**：`SO_PEERCRED` 跨 UID 拒绝实测、`/dev/shm` 容量校验、`/proc/<pid>/fd` 无外部调试端口监听检查、systemd `KillMode=control-group`/`MemoryMax`/`TasksMax` 实机回收、以及宿主机 `nftables` 按站点 UID 出站白名单。
3. **Linux 精确内存与共享内存峰值**：`/proc/<pid>/smaps_rollup` PSS 与 systemd cgroup `memory.peak`、`/dev/shm` 峰值统计。
4. **内网 CA 根证书信任**：企业自签根证书写入系统信任库后 Chromium 对内网 HTTPS 业务站的证书链校验证明（严禁关闭证书校验）。
5. **真实人工中文输入法体验**：在 Windows / macOS / 麒麟 / UOS 客户端使用搜狗、微软拼音、fcitx/ibus 实测拼音候选框定位、连续中英文切换、退格/取消与快捷键交互。
6. **生产反向代理与弱网场景**：真实 Nginx/LB 终止 TLS 配合 `trusted_proxies` 的 WSS 长连接、大文件上传流式关闭缓冲（`proxy_request_buffering off`）及跨机房 10–20 ms RTT 下的 30 秒滚动收敛实测。
7. **真实业务系统验收**：实际内网 OA/ERP/SSO 登录链路、复杂表单、原生 `<select>` / `<input type="date">` 键盘回退可用性、审批打印导出替代流程与业务侧文件上传落库确认。
