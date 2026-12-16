# Mooncell 轻量远程浏览器建设方案

> 开发交接稿 v1.1 · 2026-12-15 · 基线 `main@0be9a3d3a854b5b484ec7ba4bb9bc6793e8980be`
>
> 面向 Gemini 和接手开发的工程师。现有代码见第 4 节，拟新增的组件、配置、接口和验收目标尚未实现。第 7.1 节记录了一次本机 CDP 控件测试，目标服务器尚未验收。

## 1. 开发结论

采用 **服务端 Headless Chromium + Chrome DevTools Protocol（CDP）+ Mooncell 全屏工作台**。用户用现有浏览器打开 Mooncell，选择获授权的内网系统。服务器上的 Chromium 负责访问网页、执行脚本、管理站点登录态。用户端显示页面图像，并传递键鼠和中文输入。

首要场景是 OA、ERP、后台管理、表单、报表和普通数据表格。优先保证文字清晰、输入准确、滚动不积压、会话可回收。首版不做高清视频、音频、复杂 WebGL、桌面共享、硬件重定向或浏览器扩展。无需引入桌面环境、Docker、Node.js 服务或用户端代理。

**先做出一条可测的完整操作流程。** 从 Mooncell 登录，打开一个测试站点，输入中文、筛选表格、打开详情标签、返回、退出，最后确认服务器无残留浏览器。第 9 节的 M0 验证通过后，再完善权限管理、文件传输和发布包。

### 1.1 服务器要装离线 Chromium 吗

**运行浏览器的节点必须有可用的浏览器运行时。是否另装离线包取决于现有环境。** CDP 只负责控制浏览器。Go 编译产物不包含排版、脚本和渲染引擎。Chrome 官方说明了[无头模式与常规 Chrome 的关系](https://developer.chrome.com/docs/automation-and-testing/headless)。

| 环境 | 交付方式 |
|---|---|
| 已有受维护的 Chromium 或 Chrome | 指定绝对路径，用实际运行账号完成第 3 节自检。通过即可复用，不重复安装 |
| 仅有国产 Chromium 内核浏览器 | 先测无头启动、CDP 管道、沙箱、截图、输入和关闭。不按品牌或版本号直接认定兼容 |
| 裸机无浏览器，内网有对应发行版软件源 | 由运维从可信内网源安装浏览器、依赖、字体和证书 |
| 完全离线或现有版本不兼容 | 在同系统版本、同架构环境准备离线包和依赖，导入后离线自检。已有合规便携包且依赖齐全时可以解压运行 |
| 功能关闭、仅运行 Agent 的服务器、用户电脑 | 不增加 Chromium 安装要求。电脑仍需能打开 Mooncell 的普通浏览器 |

首版建议将浏览器服务与 Console **同机分权**。因此通常只有 Console 这台服务器需要浏览器。服务端必须已有访问获批站点及其依赖的网络条件。若只有其他网段的 Agent 能访问目标，本版不具备该能力，应先确认可用的授权运行节点。

**轻量化重点在于按需启动和只传活动页面。** 无头浏览器仍有独立的渲染进程和系统依赖。先测已有运行时能否复用，再决定是否制作离线包。不要为了体积选用未经业务验证的精简内核。

### 1.2 交付边界

| 范围 | 功能 |
|---|---|
| 核心版本 | 站点授权、地址栏、前进后退、刷新停止、首页、多标签、弹窗、表单、中文输入、鼠标选择、滚动、缩放、全屏、断线恢复、结束会话、审计 |
| 办公增强 | 用户主动触发的纯文本复制粘贴、受控单文件上传和下载。按站点分别开关，默认关闭，独立验收 |
| 暂缓 | 永久登录、跨会话浏览历史、书签同步、多机调度、大文件续传、录像与内容检索 |

从工作台发起的站点请求应由远端 Chromium 发出。用户本机的其他标签和应用网络行为不改变。绝不提供通用代理、任意目标转发、Agent 隧道或浏览器调试入口。没有网络授权的站点保持不可达。

## 2. 组件和部署

```text
用户浏览器
  └─ Mooncell 全屏工作台（React，Canvas，输入和工具栏）
         ↕ 同源 HTTPS / WSS
Mooncell Console（原有 Go 进程）
  └─ 登录校验、站点授权、会话归属、限额、审计
         ↕ 本机 Unix 域套接字，限定消息类型
mooncell-browser（可选 Go 服务，独立低权限账号）
  └─ 运行时自检、会话生命周期、输入和帧处理、临时文件
         ↕ 私有 CDP 管道
每个活动会话独立的 Chromium 进程树和临时用户目录
         ↕ 受现有网络策略约束
已批准的业务站点、登录服务和依赖资源
```

- **Console** 继续提供唯一的用户入口。使用原有登录 Cookie，禁止向远端页面、浏览器服务或目标网站传递 Mooncell Cookie、数据库凭据和 Agent Token。站点自身登录在远端完成。
- **浏览器服务** 作为可选组件单独交付，只监听本机 Unix 域套接字。服务不得读取 Console 的配置、数据库、密钥、部署目录或其他用户主目录。浏览器子进程不得继承管理套接字、Console 环境变量或无关文件描述符。无会话时不常驻 Chromium，不维护预热池。
- **进程权限** 见 [deploy/install.sh:122–139](../deploy/install.sh#L122-L139) 和 [208–211](../deploy/install.sh#L208-L211)。现有系统服务模板未指定 `User=`，[systemd 默认以 root 运行系统服务](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html)。浏览器服务必须使用独立非 root 身份，保留 [Chromium Linux 沙箱](https://chromium.googlesource.com/chromium/src/+/HEAD/sandbox/linux/README.md)。沙箱不可用时停止该功能，不能关闭沙箱过关。
- **隔离单位** 为站点和登录会话。一个站点可以包含同一业务系统的几个获批来源。同会话各标签可按网页标准共享站点状态，用户之间、同一用户不同登录之间不共享目录、Cookie、下载或控制权。切换授权范围时创建新会话。单站点试点只运行一个 Worker，不同访问范围的 Worker 分别使用独立运行身份和出站策略。
- **故障边界** 为单个站点。缺少浏览器、依赖、策略、服务或版本不匹配时，返回该站点的明确诊断。不得阻塞其他站点、登录、部署、SSH、数据资源或 ETL。基础包、Agent 及现有升级路径继续支持完全未安装浏览器的机器。

### 2.1 本机服务身份

- 一个站点对应一个受运维控制的套接字路径。安装时创建专属运行目录，建议目录权限 `0750`、套接字 `0660`，只给指定 Worker 和 Console 所需权限。父目录不可由普通用户替换。各站点的目录、访问组和工作目录分离，禁止以可写公共目录代替。
- Linux 上两端在交换业务数据前都用 [`SO_PEERCRED`](https://man7.org/linux/man-pages/man7/unix.7.html) 验证连接对端。Worker 只接受部署时配置的 Console UID，Console 只接受该站点预期的 Worker UID。校验失败直接断开。凭据检查只能识别操作系统身份，同一 UID 的其他进程不能仅凭此被区分。若 Console 以 root 运行，主机 root 属于信任边界。
- 管理连接绑定 `siteId`、策略摘要和协议版本。逐站点设置超时、记录状态，禁止将失联站点的请求转给别的 Worker。

## 3. 离线交付和运行时自检

### 3.1 交付清单

1. 保留 [deploy/build-release.sh:30–42](../deploy/build-release.sh#L30-L42) 的基础包。另提供可选的 `mooncell-browser`、服务模板、站点配置样例、自检说明和卸载说明。显式启用才安装附加服务，不改变原有服务身份。
2. 浏览器运行时按 **发行版 + 系统版本 + CPU 架构** 准备。记录 UOS 或麒麟的具体版本、`amd64` 或 `arm64`、glibc、内核、可用内存、临时盘和共享内存。首选该发行版维护的 Chromium 包。使用自带文件包时须保留资源文件、区域数据、沙箱组件和依赖。可参考 [Debian Chromium 的实际依赖示例](https://packages.debian.org/trixie/chromium)，不能照搬到另一发行版。
3. 备齐中文字体、字体配置、企业 CA 信任链和目标环境需要的证书。用实际服务账号验证中文、粗体、数字、货币符号及 HTTPS。缺少 CA 时提示导入受信 CA，禁止忽略证书错误。
4. 为每个可分发包提供来源、版本、架构、系统要求、许可证、签名或可信校验清单、SHA-256、补丁更新负责人及可回退版本。未确认再分发条件时仅提供安装清单，由运维提供包。生产首次启动及运行时不在线下载任何依赖。

### 3.2 自检接口

新增 `mooncell-browser --check`，由运维以与实际服务相同的身份、文件权限和隔离条件执行。检查只使用随包提供的无敏感数据测试页，真实站点联调单独进行。输出人类可读结果和可选 JSON，任何必需项失败均返回非零退出码。

| 自检项 | 通过条件 | 失败时的排查方向 |
|---|---|---|
| 运行环境 | 路径可信、架构正确、依赖完整、账号非 root、临时目录可用 | 缺库、包架构、目录权限、剩余空间 |
| 共享内存 | 记录 `/dev/shm` 容量、可用量、单页及三标签峰值，检查内存与磁盘限额 | 空间不足、渲染进程异常退出、页面崩溃。根据目标机实测定告警阈值 |
| 启动隔离 | 服务身份实际启动成功，确认渲染沙箱有效、临时用户目录独立、私有调试管道可用且无外部调试监听 | 检查用户命名空间、系统安全策略、发行版辅助程序和挂载限制 |
| 协议能力 | 能创建页面、接收并确认图像帧、调整视口、输入中英文、切换标签、关闭会话 | 输出浏览器版本与缺失方法，拒绝未经验证的组合 |
| 字体和显示 | 测试页可正确显示“审批金额 ¥1,234.50”，保存无敏感内容的测试图供人工核对 | 检查中文字体及字体缓存 |
| 清理 | 正常和异常退出后均无遗留进程、用户目录或测试文件 | 检查服务管理和工作目录边界 |

浏览器服务与 Console 建立连接时交换协议主版本、运行时版本、站点策略摘要和已通过的能力。版本或策略不一致时拒绝新会话。Console 现有 [`--selftest`](../console/internal/consoleapp/app.go#L36-L49) 仍只校验自身，避免自更新依赖可选服务在线。Chrome 对调试和用户目录的要求见[官方变更说明](https://developer.chrome.com/blog/remote-debugging-port)。

### 3.3 Linux 启动与进程回收

1. **启动基线。** 使用受维护版本支持的 [`--headless`](https://developer.chrome.com/docs/automation-and-testing/headless)、私有 `--remote-debugging-pipe` 和每会话独立的 `--user-data-dir`。固定参数由 Worker 生成，不接受网页传参。按实装版本验证禁用同步、非必要扩展及后台联网的策略，离线验收检查实际出站记录。默认保留浏览器的图形后端选择，不强制关闭 GPU、切换明文密码存储或削弱沙箱。
2. **诊断沙箱。** 如果系统提供 `kernel.unprivileged_userns_clone`，记录其值，同时检查命名空间配额及 [AppArmor 等限制](https://pptr.dev/troubleshooting#issues-with-apparmor-on-ubuntu)。使用发行版辅助程序时核对其包来源、属主、权限及挂载条件。以实际服务身份下的沙箱验证结果为准。不能只看单个内核开关，也不自动为便携包提权。[Chromium 的旧 SUID 开发说明](https://chromium.googlesource.com/chromium/src/+/HEAD/docs/linux/suid_sandbox_development.md)已标注大部分内容过时。
3. **私有管道。** 先验证所选 Go 库能否接管该管道。若缺少适配，只补传输层。Linux 上以 Chromium 进程为视角，默认 JSON 管道从 fd 3 读取命令，向 fd 4 写响应或事件，消息由 NUL 分隔。参照 [Playwright 的管道连接](https://github.com/microsoft/playwright/blob/main/packages/playwright-core/src/server/browserType.ts)与[分帧实现](https://github.com/microsoft/playwright/blob/main/packages/playwright-core/src/server/pipeTransport.ts)。使用 [Go Cmd.ExtraFiles](https://pkg.go.dev/os/exec#Cmd) 时只传需要的两端，关闭未用端。测试半包、粘包、超长消息、并发事件、请求超时及 EOF 唤醒全部等待者。CDP 消息包含 Base64 图像，管道上限须容纳编码后的最大帧及元数据，不能套用第 7.2 节的前端控制消息限制。
4. **进程回收。** 每个会话记录自己启动的进程和资源。先请求正常关闭，超时后仅终止所属进程组，调用 `Wait` 并检查后代是否退出。服务级使用 [systemd 的控制组清理](https://www.freedesktop.org/software/systemd/man/latest/systemd.kill.html)，测试 Worker 异常退出、重启、渲染进程崩溃及多会话互不误杀。普通会话关闭时不能终止整个共享服务。[父线程退出信号](https://man7.org/linux/man-pages/man2/PR_SET_PDEATHSIG.2const.html)在 fork 后会被清除，无法单独保证整棵进程树退出。若清理结果不明，标记站点不可新建并告警。

## 4. 仓库落点

开始开发前复核当前分支、工作区、模块接口和行号。保留已有改动。以下为基线定位，文件名可以随现有代码组织微调。

| 位置 | 开发要求 |
|---|---|
| 新增 `console/internal/remotebrowser/` | Console 侧站点目录、授权存取、会话、HTTP/WS 处理和本机服务客户端 |
| 新增 `console/cmd/mooncell-browser/`、`console/internal/browserworker/` | 可选服务入口、Chromium 生命周期、CDP 适配、帧和输入、隔离目录、自检。Linux 专有代码隔离编译，保留其他宿主的开发构建 |
| 新增 `console/internal/browserproto/` | 两个进程共用有限消息类型、校验与协议版本。不得将任意 CDP 调用直接暴露给前端 |
| [config.go:17–35](../console/internal/consoleapp/config.go#L17-L35)、[app.go:144–175](../console/internal/consoleapp/app.go#L144-L175)、[app.go:313–322](../console/internal/consoleapp/app.go#L313-L322) | 新增配置、按开关组装运行服务、注入回调、按开关注册路由。不要依赖 SSH 开关 |
| [auth.go:170–215](../console/internal/consoleapp/auth.go#L170-L215)、[app.go:198–208](../console/internal/consoleapp/app.go#L198-L208)、[users.go:138–198](../console/internal/consoleapp/users.go#L138-L198) | 增加 `features.remoteBrowser`，接入退出、过期清理、撤权、改密、删用户。定时清理和显式退出都要覆盖 |
| [db.go:44–68](../console/internal/consoleapp/db.go#L44-L68)、[db.go:127–139](../console/internal/consoleapp/db.go#L127-L139)、[db.go:313–337](../console/internal/consoleapp/db.go#L313-L337) | 复用 SQLite 和用户身份，新增幂等授权表迁移与授权批量读取。现有连接池上限为 1，结果集关闭后才能发起下一次独立查询 |
| [terminal_ws.go:19–55](../console/internal/serverops/terminal_ws.go#L19-L55)、[auth.go:317–326](../console/internal/consoleapp/auth.go#L317-L326) | 参考精确登录会话绑定和 WebSocket 生命周期，复用 [coder/websocket](../console/go.mod#L9)。浏览器模块独立校验来源 |
| [selfupdate.go:54–95](../console/internal/consoleapp/selfupdate.go#L54-L95)、[selfupdate.go:208–228](../console/internal/consoleapp/selfupdate.go#L208-L228)、[app.go:371–391](../console/internal/consoleapp/app.go#L371-L391) | 分别处理自更新替换进程映像、失败恢复和常规停机，见第 5.4 节 |
| [Shell.jsx:7–18](../console/src/components/Shell.jsx#L7-L18)、[App.jsx:32–45](../console/src/App.jsx#L32-L45)、[App.jsx:606–640](../console/src/App.jsx#L606-L640) | 菜单、普通用户路由白名单、独立全屏工作台。新增 `RemoteBrowser.jsx`、`BrowserWorkspace.jsx` 和独立 API 客户端，工作台单独管理续期及数据请求 |
| [UsersPage](../console/src/pages/Users.jsx#L120-L123)、[CreateUserDialog](../console/src/pages/Users.jsx#L238-L302)、[EditUserDialog](../console/src/pages/Users.jsx#L304-L379) | 将 `features.remoteBrowser` 传入新建和编辑弹窗，复用站点授权选择器。未启用或加载失败时不提交该字段，不能把读取失败当作授权为空 |
| [vite.config.js:4–5](../console/vite.config.js#L4-L5)、[vite.config.js:26–32](../console/vite.config.js#L26-L32)、[app.go:503–523](../console/internal/consoleapp/app.go#L503-L523) | 保留原浏览器兼容目标。为开发代理显式启用 WebSocket 升级，按第 6.1 节验证 HTTPS 和来源。不得给 Console CSP 添加业务站点 |

优先沿用 Go + React。M0 先验证 Go CDP 库是否支持私有管道、所需事件和严格生命周期，再锁定版本并记录许可证。不能为了某个库自动切换为开放调试端口，不能让库在启动时下载浏览器。

## 5. 站点、授权与会话

### 5.1 最小配置

Console 的 `config.toml` 新增以下可选段。数值为首批试点建议值，使用已有结构体默认值模式。关闭时不要求路径存在。启用时拒绝无效上限、相对路径和不明确的站点配置。

```toml
[remote_browser]
enabled = false
public_origin = "https://mooncell.example.invalid"
trusted_proxies = []
sites_file = "/etc/mooncell-browser/sites.toml"
max_sessions_total = 1
max_sessions_per_user = 1
max_tabs = 3
startup_timeout_seconds = 15
idle_timeout_minutes = 15
reconnect_seconds = 30
```

`public_origin` 仅表示用户访问 Mooncell 的一个 HTTPS 来源。`trusted_proxies` 只列出可终止 TLS 的可信直接上游 IP 或窄网段，默认不信任。规则见第 6.1 节。套接字身份由部署配置绑定，下例的账号名仅作示意，自检必须能在本机解析到预期 UID。

`sites.toml` 由运维维护，Console 与浏览器服务只读。以下为保留示例域名，实施时替换为经批准的实际值。每个 `id` 对应一个明确授权范围，首页必须属于可导航来源。登录跳转、接口、静态资源和实时消息需要按业务依赖逐项登记。

```toml
[[sites]]
id = "oa"
name = "办公系统"
home_url = "https://oa.example.invalid/"
navigation_origins = ["https://oa.example.invalid", "https://login.example.invalid"]
resource_origins = ["https://assets.example.invalid", "wss://events.example.invalid"]
socket = "/run/mooncell-browser/oa/control.sock"
worker_user = "mooncell-browser-oa"
allow_upload = false
allow_download = false
allow_clipboard = false
```

浏览器服务自身使用独立 `worker.toml`。`site_id` 选择对应站点和套接字，禁止浏览器服务读取完整的 Console 配置。单站点只需一个服务实例。不同授权范围若需要独立实例，可复用同一份已安装的浏览器运行时。

```toml
site_id = "oa"
console_user = "root"   # 对应当前默认安装方式，按实际 Console 身份填写
sites_file = "/etc/mooncell-browser/sites.toml"
browser_bin = "/usr/bin/chromium"
work_dir = "/var/lib/mooncell-browser/oa"
```

配置变更首版采用受控重启。先停止受影响会话，再加载策略。对规范化后的站点标识、首页、允许来源、传输权限和文件策略计算策略摘要。授权绑定摘要，策略变化使旧授权失效，由管理员审阅后重新授予。单纯改显示名不影响授权。

限额由服务端强制执行。启动和断线保留期间都占用名额。启动超时或创建后在 `reconnect_seconds` 内无人连接均须回收。单机试点保留服务级内存、CPU、进程数和磁盘限额，按第 10 节的测量结果确定取值，避免浏览器影响原有部署任务。

### 5.2 站点和网络边界

1. 工作台从已授权站点进入。地址栏允许输入当前站点范围内的完整地址或站内路径，不提供任意目标访问。默认使用 HTTPS，已有 HTTP 业务站点须由运维明确列入策略并显示明文提示。禁止把 Mooncell 的 HTTPS 要求降级。
2. 对顶层导航、重定向、弹窗和子框架按协议、规范化主机、有效端口精确校验。拒绝带用户信息、歧义地址、自定义协议、本地文件及浏览器内部页面的外部导航。仅资源来源不能作为顶层页面。初始页及新目标先建立控制再放行，使用 [Target 自动附加](https://github.com/ChromeDevTools/devtools-protocol/blob/master/pdl/domains/Target.pdl) 和 [Fetch 的请求阶段暂停](https://github.com/ChromeDevTools/devtools-protocol/blob/master/pdl/domains/Fetch.pdl)校验可拦截的导航。每个暂停请求必须继续、拒绝或超时取消，附加失败关闭新目标。`Page.frameNavigated` 在导航完成后发出，仅用于同步地址栏。
3. **实际连接另行约束。** 不假定 CDP 覆盖 DNS 预取、WebSocket 握手、后台服务或非 HTTP 流量。将每个站点的 Worker 与浏览器进程树绑定到相应的受限网络身份，默认拒绝未授权目标、回环、链路本地、主机管理接口、云元数据及 Console、Agent 管理面。只允许经核准的目标和必要基础服务。覆盖 IPv4、IPv6、解析结果变化及既有连接复用。
4. **按现场条件选控制方式。** 目标独占地址及端口时，可用现有系统出站策略限制连接。共享地址时，单凭地址和端口不能区分业务。使用现有获批的应用层网关或受控本地出口，限制浏览器身份只能通过该出口访问业务，按实际协议验证目标名称、端口与解析后的地址。仅看到连接主机名或 SNI 不足以证明加密请求的最终虚拟主机或路径。若同源不同路径就是不同授权范围，必须由业务系统或能识别该层的网关执行授权。无法证明隔离时，拒绝启用相关站点。不能将检查地址栏、浏览器策略、代理参数或逐条 CDP 事件当成唯一防线。依据见 [OWASP 的分层控制](https://cheatsheetseries.owasp.org/cheatsheets/Server_Side_Request_Forgery_Prevention_Cheat_Sheet.html)及 [Chromium 代理行为](https://chromium.googlesource.com/chromium/src/+/HEAD/net/docs/proxy.md)。
5. Console 只展示图像和经过校验的文本元数据。不得为网页标题、图标、预览或下载在本地直接请求业务域名。网页对话框内容按纯文本处理。默认拒绝摄像头、麦克风、位置、通知和外部应用唤起。禁用浏览器密码保存和跨会话同步。

### 5.3 授权持久化

- 站点清单以运维文件为准。管理员在“用户管理”按站点授予使用权，普通用户仅见有效授权。管理员可管理清单中的授权、诊断及打开已登记站点，仍受网络和文件策略约束，不能接管其他用户的会话。
- 新增 `remote_browser_grants`，字段为 `user_id`、`site_id`、`policy_digest`、`granted_by`、`granted_at`，主键为 `(user_id, site_id)`。关联 [users.id](../console/internal/consoleapp/db.go#L54-L60)。授权表迁移与已有模块一致，在开关关闭时也幂等执行。会话、明文输入、Cookie、图像及文件内容不写 SQLite。
- 用户管理 API 增加 `remoteBrowserGrants`，元素为 `{siteId, policyDigest}`。新建时省略表示无授权。更新时省略表示保留，空数组表示明确清空。禁用、加载失败或编辑其他权限时不自动提交空数组。后端拒绝未知站点、重复项和过期摘要，整次写入回滚。失效授权在管理端单列提示，未主动重新授权时不得替换为新摘要。
- [现有登录结构](../console/internal/consoleapp/db.go#L668-L699)只携带用户名和 LeaseID。增加内部 `UserID int64`，`sessionWithRole` 的显式列和 `Scan` 同步增加用户 ID。保留已有 LEFT JOIN 的过期清理语义，妥善处理缺失用户，缺失或无效 ID 不得进入浏览器模块。扩展 [featureFlags](../console/internal/consoleapp/auth.go#L173-L188) 的登录和恢复路径，使用服务端当前身份查有效授权。管理员可见诊断，普通用户无有效授权则隐藏模块。
- [用户列表](../console/internal/consoleapp/db.go#L288-L337)查询同时取 ID，在后端按 ID 批量映射授权。无需向客户端公开或接受用户 ID。保持 SQLite 单连接约束，先关闭结果集，再开始下一次查询。SQL 使用显式列与绑定参数。

| 事务入口 | 执行顺序 |
|---|---|
| [createUserBundle](../console/internal/consoleapp/db.go#L400-L443) | 保留插入用户的返回值，检查 `LastInsertId()` 及其错误，在同一事务中写入新 ID 的授权 |
| [updateUserBundle](../console/internal/consoleapp/db.go#L558-L625) | 事务内按目标用户名确定 ID，校验授权版本，按该 ID 读取旧授权并写入新授权。仅在明确修改浏览器权限时替换 |
| [deleteUser](../console/internal/consoleapp/db.go#L522-L555) | 事务内先取 ID，再清理该 ID 的授权，并保留受最后一名管理员保护的用户删除条件。用户删除影响行数不为 1 则整笔回滚，包括已清的授权。同名重建不得继承 |

[openDB](../console/internal/consoleapp/db.go#L31-L48) 没有显式开启外键强制检查。删除不得依赖级联，也不要为此改变全库外键行为。覆盖删除最后一名管理员失败、删后同名重建和旧版客户端只改其他权限的场景。

会话归属固定为 `UserID + LeaseID + siteId + policyDigest + 随机会话 ID`。登录令牌和 LeaseID 不向前端脚本或 Worker 暴露。创建前预占名额，启动完成后再次确认有效性再发布。撤权前封锁新操作，提交后取消在途创建并关闭旧连接，回滚时解除封锁。事务内不得等待浏览器退出、再次占用独立数据库连接或写外部审计。

### 5.4 生命周期

```text
创建并占用名额 → starting → active ⇄ detached → closing → closed
                      任一活动状态遇到失败、到期或撤权 → closing
```

**登录与浏览会话分开计时。** 服务端分别维护下列状态，任一有效期结束都停止远程操作。

| 计时对象 | 允许重置的动作 | 不重置的动作 |
|---|---|---|
| Mooncell 登录 | 其他页面沿用原逻辑。工作台只在服务端接受有效输入、导航、显式上传或保存到本地的有效传输进度、明确继续后，节流调用 [touchLeaseSession](../console/internal/consoleapp/db.go#L715-L727) | 心跳、轮询、帧确认、被拒绝的操作均不续期。遵守已有绝对寿命 |
| 浏览器空闲 | 从会话建立开始计时，已接受的键鼠操作、输入、导航和主动文件操作更新活动时间。默认 15 分钟 | 其他标签页对 Mooncell 的操作、后台页面活动、移动鼠标、自动重连均不延长 |
| 断线保留 | 单控制端断线后暂停画面与输入，默认最多保留 30 秒，只允许原登录恢复 | 不重置登录或空闲时间。断线窗口不能越过已有到期时间，不向新登录移交 |

- [App.jsx:164–178](../console/src/App.jsx#L164-L178) 的全局事件监听会触发登录续期。独立远程工作台挂载时跳过它，同时跳过[无关数据水合及应用列表轮询](../console/src/App.jsx#L200-L247)。将工作台路由状态纳入 effect 依赖，进入时清理旧监听、计时器及在途请求，离开时按原逻辑恢复。保留会话恢复与 401 清理。
- 浏览器即将空闲到期时由服务端下发带截止时间的提醒，工作台遮住页面并暂停转发普通输入。提醒期间仅处理明确的“继续会话”或“结束会话”。继续时复核当前登录、授权、控制端及截止时间，过期后不允许复活。普通误触和别处的登录续期均不得解除提醒。
- 退出、撤权、改密、删除用户、登录过期、结束会话或关闭最后一个标签时，立即禁止输入、清空画面、取消传输、结束进程树并清理目录。清理操作幂等，进程确认退出后归还名额。定期校验 [loginSessionActive](../console/internal/consoleapp/db.go#L737-L746) 及站点授权作为漏通知保护。[过期扫描](../console/internal/consoleapp/db.go#L748-L773)继续按 LeaseID 清理，无需依赖新增 UserID。
- Worker 监测 Console 管理连接。管理连接断开或授权租约过期则回收所辖会话。服务重启时只清理专属目录内可确认归属的过期数据，不按进程名批量结束浏览器。清理失败写脱敏错误并隔离残留目录。
- **自更新。** 参照 [ETL 排空机制](../console/internal/consoleapp/selfupdate.go#L54-L95)实现 `BeginDrain/EndDrain`。在与会话创建相同的锁下封闭准入并检查占用。创建中、活动、断线保留、传输中或关闭中都返回 `409`，失败路径恢复准入。无占用时保持排空直到映像替换，管理套接字等描述符设置 close-on-exec。[`syscall.Exec` 成功](../console/internal/consoleapp/selfupdate.go#L208-L228)不会执行旧进程的 defer 或 HTTP 关停流程。若替换失败，回滚后恢复准入。普通停机另行主动关闭长连接与服务。

## 6. 接口约定

所有路径位于 Console 同源 `/api/remote-browser` 下，只有登录用户可访问。关闭时不注册业务处理器。现有[静态分发](../console/internal/consoleapp/app.go#L397-L436)对不存在的路径通常返回纯文本 404。客户端先看状态码与内容类型，兼容非 JSON 错误以及无正文的 `204`。区分模块关闭、会话不存在和站点不可用，不能把错误当作“无会话”而创建进程。

| 方法与相对路径 | 输入与输出 | 特别约束 |
|---|---|---|
| `GET /sites` | 返回 `sites[]`，包含 `id, name, homeUrl, policyDigest, available, capabilities` | 管理员可查全部已登记站点供授权。普通用户只查有效授权，暂时离线仍显示状态。不暴露内部路径或套接字 |
| `GET /status` | `{sites:[{siteId, connected, checkedAt, browserVersion, capabilities, sessions, errorCode}]}` | 仅管理员。逐站点返回最新状态及检查时间，单站点失败保留其他结果，查询不启动浏览器 |
| `POST /sessions` | `{siteId, requestId, viewport}` → `201 {sessionId, state, limits}` | 仅用户显式启动。服务端选择首页。同登录同请求重试复用结果，参数冲突或原会话已结束返回 `409` |
| `GET /sessions/current` | 查询参数 `siteId`，返回本登录下会话的 ID、状态、是否可恢复，无会话返回 `204` | 只读，不新建或续期，禁止列举其他登录。已有控制端时不得自动抢占 |
| `GET /sessions/{id}/stream` | 升级至 WSS，协商 `mooncell.browser.v1` | 绑定当前登录与站点，首条消息同步标签和视口 |
| `DELETE /sessions/{id}` | 结束会话，完成后 `204` | 清理幂等，不对越权方泄露会话是否存在 |
| `POST /sessions/{id}/uploads/{chooserId}` | 单文件、流式 multipart，成功返回 `transferId` | 办公增强。只绑定当前文件选择动作 |
| `GET /sessions/{id}/downloads/{transferId}` | 认证后流式附件 | 办公增强。仅完成且未过期的本会话文件 |

### 6.1 HTTPS 与 WebSocket 来源

- 首版只支持一个 `public_origin`，规范化为协议、主机、有效端口，不允许凭据、路径、查询或片段。启用时拒绝 HTTP、通配和多入口混用。域名和 IP 同时存在时明确指定一个工作台入口。错误配置使浏览器模块不可用并告警，不改变未启用时 Mooncell 的 HTTP 行为。
- 直连验证 TLS 及实际 Host。反向代理终止 TLS 时，仅对 `RemoteAddr` 属于 `trusted_proxies` 的直接上游接收其覆盖写入的唯一 `X-Forwarded-Proto: https`，要求保留原始外部 Host。拒绝多值、混淆头和非可信明文直连。外部只开放经验证的 HTTPS 入口，保护登录、会话及浏览器请求全程。不要把现有 [isHTTPSRequest](../console/internal/consoleapp/auth.go#L67-L69) 当成可信代理验证，它会读取未经来源校验的转发头。[ServerConfig](../console/internal/consoleapp/config.go#L137-L142) 目前没有可信代理字段，新增配置限定在本模块。
- 生产同源 HTTPS/WSS，保留现有 Cookie 及跨站保护。WS 握手和更改状态的浏览器请求均要求完整 `Origin` 与 `public_origin` 一致，拒绝缺失、`null` 和错误来源。不要照抄 [SSH 接受空 Origin 的规则](../console/internal/serverops/origin.go#L11-L18)。参见 [OWASP WebSocket 指南](https://cheatsheetseries.owasp.org/cheatsheets/WebSocket_Security_Cheat_Sheet.html)。
- [开发代理](../console/vite.config.js#L26-L32) 现为 HTTP 字符串。使用 Vite 联调时，将 `/api` 代理改为含 `target`、`ws: true` 的对象，保留浏览器来源，禁止改写 Origin 以通过校验。浏览器专用联调使用受信的本机 HTTPS 入口，`public_origin` 对齐该入口。若本机 Vite 终止 TLS，仅在独立测试配置中明确指定受控上游并限制后端直连。验证 WS 返回 `101` 且能双向收发，同时回归原 HTTP、SSE 和 SSH。参见 [Vite 5 server.proxy](https://v5.vite.dev/config/server-options#server-proxy)。

### 6.2 协议与错误处理

- 本机协议仅接受明确的 `check/open/input/navigate/tab/resize/continue/close` 等类型和相应事件。由 Console 生成不可猜测的 Worker 会话引用。Worker 校验协议版本、站点、消息尺寸和会话归属，拒绝未知字段、外部脚本、命令、文件路径、启动参数或原始 CDP 消息。第 8 节的固定选区读取操作只接受操作类型，不接收脚本内容。
- 控制消息使用 JSON 文本，画面使用二进制。设置读写超时、消息大小、频率限制及单写协程。客户端接收 `ready/tabs/dialog/idleWarning/transfer/error/closed` 等事件。会话 ID 仅作定位，禁止放置凭据于 URL、浏览历史和日志。
- HTTP 错误统一为 `{code, message, retryable}`。区分 `401` 登录过期、`403` 站点或来源不允许、`404` 会话不可见、`409` 已占用或正在更新、`429` 配额用尽、`503` 运行时不可用或回收未确认、`507` 暂存空间不足。WS 升级后返回同语义的错误事件。明确展示“服务器未配置 Chromium”“站点权限已撤销”“浏览器服务不可用”等具体原因。

### 6.3 审计记录

- [appendAudit](../console/internal/consoleapp/store_data.go#L339-L350) 现用纳秒时间戳生成 ID，底层 [putEntity](../console/internal/consoleapp/store_data.go#L247-L253) 遇到相同键会更新原记录。代码可确认存在覆盖风险，是否实际发生过尚未核实。
- 浏览器模块增加兼容现有审计实体格式的写入函数。每条事件使用独立的随机唯一 ID，使用只插入语义，冲突时有限重试并报告失败。会话关联另用随机 `traceId`，写在独立 JSON 字段中，`target` 仅保存站点标识，`result` 保存脱敏结论。保持现有消费者兼容，不改其他模块的 ID 和写入规则。
- 记录授权变化、创建与结束、拒绝、异常回收、文件方向、大小和结果。不记录 Cookie、真实会话标识、完整 URL、查询、页面标题、按键、剪贴板或文件内容。准入审计失败拒绝新操作并告警，关闭和安全清理始终执行。授权变更若要求审计与授权原子提交，使用已有事务写入，禁止在事务中另取数据库连接。
- 遵循 [audit.keep 默认 5000 条](../console/internal/consoleapp/config.go#L174)和[启动时及每小时裁剪](../console/internal/consoleapp/app.go#L105-L119)的全局规则，勿按帧或按键写审计。并发测试验证事件不覆盖、同会话可关联、日志不泄露敏感内容。

## 7. 工作台与 CDP 实现

### 7.1 用户操作路径

侧栏增加“远程浏览器”。列表展示已授权站点和状态。“打开”只在独立标签进入 `/#/remote-browser/{siteId}`。路由仅表示当前站点，不包含启动指令、会话凭据或目标 URL，不写入 `mc_route`。采用以下明确交互，避免刷新导致隐式操作。

1. 挂载、刷新或切换站点先调用 `GET /sessions/current`。返回 `204` 时展示“启动会话”，仅用户点击后生成新的 `requestId` 并提交一次。创建期间禁用按钮，网络不确定时先查当前会话，再用原请求 ID 重试，不能自动生成第二个 ID。
2. 返回已断线且仍有效的会话时重新绑定并获取当前标签和首帧。旧连接尚未释放时提示“已在其他窗口使用”，可重新检查，不能抢占。登录态或授权失败直接清屏。重连不重放点击、提交、上传等操作。
3. 用户结束、过期或者连接失败后回到明确的结束或错误状态。刷新、路由重挂载、重复渲染和后退均不得启动新进程。只有再次显式选择启动才允许提交新请求。

```text
┌ 办公系统 × │ 审批详情 × │ +                 远程会话 · 已连接 ┐
│ ←  →  ↻  首页 │ https://oa.example.invalid/approvals  │ 100%  全屏 │
├────────────────────────────────────────────────────────────────┤
│                                                                │
│                     远程页面交互区域                            │
│                                                                │
├────────────────────────────────────────────────────────────────┤
│ 站点范围 · 办公系统               文件传输（按权限）    结束会话 │
└────────────────────────────────────────────────────────────────┘
```

- 工具栏、对话框、主题、图标及提示复用现有组件。工作台外框始终标识为远程会话。地址栏由服务端的已提交导航事件更新，默认展示来源与路径，隐藏凭据、查询串和片段。非编辑状态保留真实导航状态，刷新和后退不得用脱敏后的地址重新拼装。
- 标签与远程页面一一对应。处理新窗口、`target="_blank"`、`window.open`、关闭、标题变化、前后退历史和 SPA 路由。登录弹窗需要保留原有 opener 关系，超上限明确告知，不悄悄覆盖表单。网页的确认、提示和离开页面对话框以标明来源的 Mooncell 模态框呈现。
- 消息经过确认后再更新导航状态。切标签、页面崩溃、连接中断时禁止向旧页面继续发送操作。结束前提示临时文件和未保存表单可能丢失。空闲提示按第 5.4 节执行。

**M0 原生控件验证。** 在本机 macOS arm64、Chrome for Testing `148.0.7778.96` 无头模式中，以私有管道打开合成表单并查看 `Page.startScreencast` 的 PNG 帧。点击日期图标后 `:open` 为真，采集帧未显示日历。点击单选下拉框后，采集帧未显示选项，`:open` 为假，测试的方向键和回车也未改变选值。后一项未能证明弹层实际打开。此观察仅用于确定测试优先级，不能推断所有版本或 Linux 机器都有相同行为。

| 场景 | 首版行为与判定 |
|---|---|
| 原生 `select`、日期选择 | 测试展开可见性、选择、取消、焦点和业务端最终值。弹层不可见时，只有实测可用的键盘选择或日期键入才可提示用户采用。关键流程无可用方式时标记该站点不兼容，不接受只在 DOM 中选中 |
| 右键与网页菜单 | 分开测试站点自绘菜单与浏览器系统菜单。原生菜单未显示时指出限制，禁止用本地浏览器菜单冒充远端菜单 |
| HTTP Basic / Digest | 对自建测试服务验证 [Fetch.authRequired](https://github.com/ChromeDevTools/devtools-protocol/blob/master/pdl/domains/Fetch.pdl)。首版未实现认证输入时主动取消挑战并提示，限制重复挑战，不能挂起或自动使用 Mooncell 凭据。普通网页登录和 SSO 分别验收 |
| `window.print()` | 测试审批页打印动作能否正常返回。首版明确提示不支持原生打印，提供站点已有导出入口的使用说明。不能识别调用时预先提示限制。PDF 打印另行评估，不承诺自动转换 |

### 7.2 画面与延迟

1. 仅对活动标签启用 `Page.startScreencast`。该接口在[官方 Page 协议](https://github.com/ChromeDevTools/devtools-protocol/blob/master/pdl/domains/Page.pdl)标为实验性，原生格式是 JPEG、PNG。先测 JPEG 质量 80、动态页面每秒最多发送 12 帧、最大输出 1920 × 1080，静态页面按变化发送。若文字不清，实测比较更高 JPEG 质量和 PNG。以上均为调优起点。
2. Worker 收到 `Page.screencastFrame` 后，检查尺寸和负载上限，将压缩图像从 Base64 解码为字节。对每个接收的帧及时向对应 CDP 会话发 `Page.screencastFrameAck`，包括被丢弃的帧。该确认与客户端绘制确认相互独立。不要在 CDP 事件回调里等待网络写出。
3. 每个控制端最多保留一帧待绘制和一帧最新候选，慢客户端用新帧覆盖过时的候选。只有图像可以丢弃，输入和关闭命令严格有序。对写入和客户端确认设置超时，长期不响应则断开。冻结或切回工作台后主动同步一次完整首帧，静态页也必须可见。
4. 建议每个二进制消息由 4 字节大端 JSON 头长度、UTF-8 头和图像字节组成。头包含 `tabId, epoch, seq, codec, width, height`，头上限 4 KiB、帧上限 8 MiB。文本控制消息上限 64 KiB。拒绝异常尺寸、长度和未知编码。切标签、重连、调整视口均增加 `epoch`，防止旧帧覆盖新画面。
5. Canvas 先按容器 CSS 尺寸确定远程视口和像素预算，再按帧的真实尺寸居中等比绘制。使用 `ResizeObserver` 合并调整。用 `createImageBitmap` 异步解码，完成后复核代次和序号并释放位图。显式检测能力，不支持时给出可理解的提示。避免保存历史帧。隐藏页停止推流，恢复时申请新帧。
6. 客户端显示帧后发送 `frameAck`。监测首帧时间、操作到可见反馈的延迟、丢帧数、未确认帧数和发送字节，不保留页面内容。控制与图像共用一条 WSS 时，发送器优先处理控制消息。

### 7.3 输入与中文

| 操作 | 实现要点 |
|---|---|
| 点击、双击、拖拽、选择文字 | 按实际绘制矩形换算到远端视口的 CSS 像素。扣除留白，不重复乘设备像素比。鼠标移出、工作台失焦时释放按键和鼠标状态 |
| 滚动与缩放 | 规范化滚轮单位，短时间内合并连续移动和滚动。保留按下与抬起顺序。窗口大小、网页缩放、远端视口变化后用新帧校准坐标 |
| 普通键盘 | `Input.dispatchKeyEvent` 处理功能键、方向键、组合键。同一字符只走一条输入路径。工具栏聚焦时不把键盘事件传给远端 |
| 中文输入 | 本地可聚焦控件接收组合输入。当前页内有有效点击时按最近一次点击位置放置候选输入点。Tab 切焦点、切页、滚动或无法确定位置时使用可见的固定输入条。组合期间不转发拼音键，提交后通过 `Input.insertText` 发送一次结果。去重 `compositionend`、`beforeinput` 和 `input`，覆盖取消、失焦、退格、换行和连续中英文切换 |
| 浏览器保留快捷键 | 不承诺拦截本地浏览器全部快捷键。标签关闭、刷新、缩放和全屏都提供可点击入口 |

[CDP Input 协议](https://github.com/ChromeDevTools/devtools-protocol/blob/master/pdl/domains/Input.pdl)中的文本插入能力需按实装版本验证。自动化插入汉字仅能验证文本通路，真实拼音候选、光标位置和快捷键必须用客户端输入法人工验收。

### 7.4 两条消息样例

示例使用工作台内部生成的短标签标识。命令携带当前 `epoch`，服务端拒绝迟到的输入。控制端断线后清空未发送操作。

```json
{"type":"pointer","tabId":"t1","epoch":3,"seq":51,"action":"down","button":0,"x":420,"y":186}
```

```json
{"type":"frameAck","tabId":"t1","epoch":3,"seq":104}
```

## 8. 办公增强与传输控制

三个能力分别验收。关闭某项时，前端明确提示，后端拒绝接口，远程浏览器不得自行弹出服务器文件选择器或把下载留在公共目录。禁止把远端页面当作本地可信来源读取剪贴板。

| 能力 | 用户流程和边界 |
|---|---|
| 文本复制粘贴 | 用户主动触发，只传纯文本，单次上限初值 16 KiB。超限或无法确认选区时拒绝。不读取服务器系统剪贴板或密码框，不后台同步。粘贴仅接受本地用户授权的文本并复核目标焦点 |
| 上传 | 拦截网页文件选择动作，签发短期、一次性、绑定会话、标签及当前文档的 `chooserId`。用户在本地选文件，流式写入 Worker 专属目录。验证完成再交给原文件输入框。取消、超时、导航、撤权或切换文档时作废 |
| 下载 | 仅接受浏览器报告已完成的文件。用户在工作台下载列表主动取回。仅用服务生成的 `transferId` 定位文件，强制附件、禁缓存。拒绝其他会话、部分文件或过期引用 |

**复制实现。** 由 Worker 在 [CDP 隔离执行环境](https://github.com/ChromeDevTools/devtools-protocol/blob/master/pdl/domains/Page.pdl)内运行编译时固定、可审查、无外部参数的只读函数，权限限定于本次请求。拒绝客户端脚本、表达式、选择器及任意求值。校验有效授权、文档代次、活动标签和焦点框架。普通文本使用 [Selection](https://developer.mozilla.org/en-US/docs/Web/API/Window/getSelection)，允许的文本框按选区范围读选中文字。禁止读取密码、隐藏输入或无选区的完整字段。跨域 iframe、焦点不明、文档切换或无法确认类型时明确拒绝并清空待复制结果。仅经用户确认写入本地剪贴板，浏览器拒绝时给出提示。

**文件传输与取消**

- 开始接收文件时即分配 `transferId`，通过 `transfer` 事件报告方向、阶段、已传字节和可选总量。分别显示“正在传到远程浏览器”“已交给网页”“远端下载中”“可保存到本地”。未知总量不显示虚假百分比，本机保存结果以用户浏览器为准。
- 用户可中止本地 HTTP 请求或发送 `cancelTransfer`。Console 先核对所有权，Worker 幂等取消对应的在途操作并清理未完成文件。文件已交给业务系统后，停止传输无法撤销已提交的业务操作，界面必须区分这两种结果。
- 每会话同时接收一个上传或远端下载。Mooncell 对单文件和会话累计字节均不设固定上限，Console 与 Worker 按 256 KiB 分片流式传输。磁盘空间、会话有效期、反向代理与业务站点限制仍然有效。禁止目录上传、绝对路径、路径穿越、符号链接、直接访问服务器文件或执行下载内容。
- 上传只接受一个 `file` 字段。确认 multipart 结束边界后才交给网页。上传中断且 10 分钟没有收到新分片时清理，已交付文件保留到文档替换、框架移除、标签或会话关闭。同文档路由切换保留网页对文件的引用。下载完成后，连续 10 分钟没有取回数据即过期，Worker 定期清理。
- 重连时在 `ready` 后恢复待处理弹窗、进行中的传输、可下载文件和最近 100 条已清理的传输记录（仅显示信息），避免自动重放用户操作。结束会话或切换站点后清空本地列表。清理失败返回 `503 CLEANUP_PENDING`，保留名额。从 10 秒开始指数退避至最多 5 分钟，首次失败和最终回收写审计，确认回收后才释放。
- **升级与回退**。Console 与 Worker 同步升级。原 `max_file_mib` 兼容读取，文件传输站点不再按此值限制大小，策略摘要随之变化。管理员需复核并重新授权这些站点。回退前结束会话，配套恢复旧版 Console、Worker 和原站点配置，按旧策略复核授权。
- 在现有 [Page 协议](https://github.com/ChromeDevTools/devtools-protocol/blob/master/pdl/domains/Page.pdl)和 [Browser 协议](https://github.com/ChromeDevTools/devtools-protocol/blob/master/pdl/domains/Browser.pdl)中核对文件选择和下载事件，并按 [OWASP 文件上传建议](https://cheatsheetseries.owasp.org/cheatsheets/File_Upload_Cheat_Sheet.html)验证文件名、类型和存储。未支持的浏览器版本禁用相应功能并说明原因。
- 上传成功表示文件已交给网页，业务系统是否保存由其自身响应决定。下载取消、网络中断、会话结束或撤权时终止数据流。失败后不自动重传，不把内容写入文件柜或部署目录。

## 9. Gemini 实施顺序

| 阶段 | 交付物 | 进入下一阶段的条件 |
|---|---|---|
| M0 技术验证 | 仅管理员访问固定隔离测试页。验证私有管道、沙箱、输入、帧、控件、临时文件及回收 | 真实 Chromium 跑通中文表单、原生下拉和日期、表格、标签、断线与清理。记录右键、HTTP 认证和打印限制。关键流程缺失时不得宣称通过 |
| M1 核心功能 | 站点策略、用户授权、全屏工作台、会话管理、审计、单机离线安装和禁用开关 | 通过 A01–A09 和 A11–A12。未验收的传输能力保持关闭。M0 的临时入口已删除 |
| M2 办公增强 | 单文件上传和下载、纯文本剪贴板、授权、进度与取消 | 在隔离测试站点分别打开和关闭每项能力，验证 A10。上线时按站点授权，默认关闭 |
| M3 交付 | 离线制品、校验清单、安装升级说明、真实部署验收记录和回滚演练 | 目标系统实测。列明支持与未支持的 OS、CPU、客户端、浏览器版本和业务流程 |

M0 优先回答三个问题。第一，实际服务器能否在保留沙箱的前提下离线启动。第二，真实中文输入、字迹和表格操作是否达到日常办公要求。第三，退出后能否彻底清理。若存在硬性不兼容，列出失败点、影响及可选措施，继续完成独立的测试和兼容性工作。不得静默改用其他浏览器引擎、代理或远程桌面架构。

## 10. 验收清单

### 10.1 功能、隔离与故障

所有站点连接验证使用自建测试页或已授权的测试环境。负面用例使用可控测试服务、模拟地址和明确的访问记录。不要对真实业务系统做未经授权的探测。

| 编号 | 场景 | 必须观察到的结果 |
|---|---|---|
| A01 | 旧配置、未安装浏览器、功能关闭、纯文本 404 | 原模块和自更新正常，菜单隐藏，无 Worker 连接或 Chromium 进程。前端无解析报错或误创建 |
| A02 | 缺运行时、沙箱受限、共享内存不足、套接字身份不符、单站点宕机 | 诊断能区分原因，身份错误拒绝连接。状态按站点返回，其他站点可用，不自动联网安装或提权 |
| A03 | 模拟 OA 站点含图片、接口、登录跳转、WebSocket 和详情页 | 工作台在用户端只连接 Mooncell。业务服务和授权网络日志证实站点访问来自运行节点的预期出口。无本地直连或辅助资源泄漏 |
| A04 | 未授权导航、弹窗、跨站重定向、后台与 WS 请求、共享地址的不同站点 | 测试接收端无越界访问。验证授权站点和 SSO 可用，不能只依赖 CDP 日志。隔离不足的站点拒绝启用 |
| A05 | 多用户、同一用户多登录、同名重建、用户授权事务失败、旧客户端编辑 | 无会话或授权继承。权限保留与清空语义正确，失败整笔回滚。单会话上限下拒绝第二个创建，隔离测试用受控并发配置 |
| A06 | 原生下拉、日期、右键、HTTP 认证挑战、打印、中文拼音、Tab 切焦点、连续提交 | 核心控件可操作且提交值正确，无重复输入。受限能力按第 7.1 节提示，不挂起。覆盖普通输入框、多行文本及可编辑区域 |
| A07 | 1366 × 768、1920 × 1080、125% 缩放、窗口调整、切换三个标签 | 边角及表格目标点击准确，文字可辨，旧画面不会覆盖新标签。无焦点丢失造成的按键卡住 |
| A08 | 首次进入、204、F5、重挂载、结束后刷新、短线与超时、并发控制端、慢连接 | 无点击不创建，重试只创建一次。短线不重放写操作。超时回收，控制端不抢占，慢端不积压 |
| A09 | 提醒时误触、其他标签登录续期、主动继续、退出、到期、撤权、改密、删用户与创建竞态 | 工作台无全局自动续期和应用轮询。只有有效继续才解除提醒，过期或撤权后不复活，清屏、停传、回收 |
| A10 | 上传、下载与剪贴板逐项开关，中文文件名、取消、大文件、跨登录、过期、密码框和 iframe | 默认禁用。双向文件内容哈希一致，进度与取消可用。剪贴板仅返回所选纯文本，无法确认焦点时拒绝，失败无残留或敏感日志 |
| A11 | 自更新和启动竞争、执行失败回退、Worker 异常退出及重启 | 活动时返回 409，更新失败恢复准入。没有遗留进程或跨会话误杀，重启后不能认领旧会话 |
| A12 | 离线安装、兼容升级、关闭功能并回退 | 不访问公网。现有部署、登录、数据资源、SSH、ETL 保持可用，原数据和其他授权无变化 |

**M1 还需提供两组回归证据。** 一组验证直连 TLS、可信和非可信上游、伪造转发头、缺失或错误 Origin、多入口拒绝、Vite 及生产 WSS 双向收发。另一组验证并发审计无覆盖、按追踪号关联、保留条数裁剪和审计失败时拒绝准入但允许关闭。

### 10.2 轻量化测量

下面是建议试点目标，**没有实测数据，不构成既有性能承诺**。基线条件是 1 个会话、1 个活动标签、1366 × 768、内网往返延迟不高于 20 ms、固定测试站点。另测 3 标签和 1080p，分别报告。不要用网页自身耗时替代远程画面传输耗时。

| 指标 | 测法与建议目标 |
|---|---|
| 冷启动首屏 | 从点击“启动会话”到第一张可识别的业务页，排除空白页。至少 20 次，P95 目标 ≤ 5 秒 |
| 输入响应 | 测试页输入后立即改变可见标记，在同一客户端计时到新画面绘制。至少 100 次，P95 目标 ≤ 250 ms |
| 滚动和慢端 | 连续滚动 30 秒，停止后目标 500 ms 内显示最终位置。受限网络下检查有界队列与恢复，无延迟不断增长 |
| 服务器开销 | 分别记录关闭模块、Worker 空闲、1 标签、3 标签的 CPU、内存、共享内存、临时盘和带宽。用进程树 PSS 或独立服务 cgroup 统计，记录口径与峰值。记录请求拦截对真实资源数量下首屏耗时的影响 |
| 回收 | 连续 20 轮开关，正常结束后目标 10 秒内该会话无进程、无临时文件、配额归还。检查文件描述符及内存是否持续增长 |

按实测峰值和现有业务负载留足余量后再提高并发。达不到目标时，保留原始数据并标明影响，优先定位图像编码、帧积压、页面耗时或 CPU 竞争。不能只报平均帧率或按经验给出兼容百分比。

### 10.3 回归测试与交付证据

从仓库根目录运行现有检查。先构建前端供 Go 嵌入。测试使用临时数据库和独立目录，禁止复用工作区内的业务数据库或个人浏览器资料。

```sh
(cd console && pnpm build)
(cd console && go test ./...)
(cd console && go vet ./...)
(cd console && go test -race ./...)
(cd console && pnpm test:e2e)
```

- 模块单测覆盖状态机、消息解析、序号和帧丢弃、超时、并发创建、授权撤销与回收。对无浏览器环境使用协议替身验证错误路径。新模块须保持 [现有前端构建与测试脚本](../console/package.json#L7-L15)可用。
- 增设真实 Chromium 集成测试，明确区分驱动 Mooncell 的本地测试浏览器和 Worker 启动的远程浏览器。现有 [Playwright 配置](../console/playwright.config.js#L12-L25)使用本机 HTTP，应给新模块增加独立的临时 HTTPS/WSS 测试环境。复用测试框架，禁止为测试放宽生产授权、TLS 或沙箱策略。
- 在 CI 和发布记录分别标记模拟通过、真实浏览器通过、目标机通过、失败及未执行。缺少运行时的通用任务可明确报告跳过，专用浏览器验收任务缺依赖必须失败。构建 Linux amd64 和 arm64 产物，分别记录构建与真机运行结果。
- 提交验收报告时按 A01–A12 列出环境、步骤、预期、观察结果、证据和遗留问题。注明是否验证 UOS、麒麟、内网 CA、实际中文输入法、真实反向代理和实际业务登录，缺少哪项就标记哪项未验证。

## 11. 发布与回滚

1. **发布前**备份当前 Console 版本、配置、数据库及配套密钥。保存可选服务、浏览器版本和站点策略。先以关闭状态部署 Console，验证旧业务和旧用户管理请求。
2. **试点**安装或复用浏览器，完成自检、网络隔离检查和测试站点验证。启用一个站点，按最小范围授权，先开单会话，文件与剪贴板保持关闭。确认指标后再扩大范围。
3. **快速停用**停止新建，提醒用户保存业务表单并结束现有会话。紧急情况先停止浏览器服务。将 `remote_browser.enabled` 设为 `false` 并按现有维护流程重启 Console。确认菜单、业务入口、进程树和临时文件已清理。禁用不删除授权表，不卸载其他业务共享的浏览器。
4. **版本回退**恢复之前的 Console 和匹配配置，停用不兼容的 Worker。新增授权表采用增量迁移，旧版可以忽略。旧版期间发生用户或授权变更后重新启用前须复核授权。只有确认需要恢复数据库时才成套还原快照和密钥，先处理备份后的新增业务数据。
5. **交付给 Aesc**时列出实际变更文件、配置样例、离线包与校验值、命令及结果、性能记录、未验证环境、回退演练结果。未经另行授权不提交、不推送、不在真实服务器安装或更改网络策略。

## 12. 可直接交给 Gemini 的任务说明

> 请根据本文件在 Mooncell 仓库实现轻量远程浏览器。先复核现有代码及工作区修改，按 M0 → M1 → M2 → M3 分阶段开发和验证。先用目标 Chromium 验证原生控件、中文输入、表格操作和进程回收，再实现站点授权与完整会话生命周期。M2 分别验证文件上传、下载及纯文本剪贴板。保留基础包离线交付与 Agent 现有边界，浏览器服务采用可选低权限组件。不要引入通用代理、开放 CDP、关闭 Chromium 沙箱或要求每台 Agent 安装浏览器。只在授权测试环境运行，未实测项单列，附验收矩阵、性能数据和回滚方式。
