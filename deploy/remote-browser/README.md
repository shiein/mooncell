# Mooncell 轻量远程浏览器 — 离线交付、安装与回滚说明

> 上位规范：`docs/remote-browser-technical-design.md`（§3、§5、§6、§11）

本目录为 Mooncell 轻量远程浏览器的**可选附加交付物**。基础发布包（`deploy/build-release.sh` 产出的 `mooncell-<arch>`）保持零浏览器依赖；未启用 `[remote_browser]` 时，Console、Agent 与既有业务模块行为不变。

---

## 1. 离线构建（在联网构建机执行）

```bash
# 仅打包 amd64 可选浏览器 Worker 包
ARCH=amd64 ./deploy/build-remote-browser.sh

# 仅打包 arm64（麒麟 / UOS ARM64）
ARCH=arm64 ./deploy/build-remote-browser.sh

# 同时打包 amd64 与 arm64
ARCH=all ./deploy/build-remote-browser.sh
```

构建产物位于 `deploy/release/mooncell-browser-<arch>/`，包含：
- `mooncell-browser`：静态编译二进制（`CGO_ENABLED=0`）
- `mooncell-browser@.service`：systemd 模板（显式非 root `User=mooncell-browser-%i`、`KillMode=control-group`、`MemoryMax=1536M`、`TasksMax=256`、`RuntimeDirectoryMode=0750`、`StateDirectoryMode=0700`）
- `sites.toml.example`、`worker.toml.example`、`console-remote-browser.toml.example`
- `install-remote-browser.sh`：离线安装/站点初始化/自检/停用脚本
- `SHA256SUMS`：全部交付文件的 SHA-256 校验清单

---

## 2. 离线安装与上线前自检（在目标内网机执行）

1. **发布前备份**（§11）：备份当前 Console 二进制、`config.toml`、`mooncell.db` 与 `mooncell-etl.key`：
   ```bash
   /opt/mooncell/install.sh backup
   ```
2. **先以关闭状态升级 Console**：将含远程浏览器模块的 Console 保持 `[remote_browser] enabled = false` 启动，验证登录、应用、部署、数据资源、SSH 与 ETL 均无异常。
3. **准备离线浏览器运行时**：使用内网已有离线源/制品库安装目标架构的 Chromium/Chrome（确认保留沙箱，**严禁** `--no-sandbox`）与必要中文字体包（如 `fonts-noto-cjk` / `wqy-zenhei`），确认 `/dev/shm` 可用空间充足（建议 ≥ 256 MiB）。
4. **安装 `mooncell-browser` 附加包**：
   ```bash
   cd mooncell-browser-amd64   # 或 mooncell-browser-arm64
   sha256sum -c SHA256SUMS
   sudo ./install-remote-browser.sh install
   ```
5. **配置只读站点策略 `/etc/mooncell-browser/sites.toml`**：
   - 仅登记需放行的内网业务站点（精确 `navigation_origins` 与 `resource_origins`，无通配符、无凭据）。
   - 试点期将 `allow_upload`、`allow_download`、`allow_clipboard` 全部设为 `false`。
   - 确认 `sites.toml` 权限为 `0640 root:mooncell-browser`。
6. **初始化单站点非 root 服务账号与配置**：
   ```bash
   sudo MC_CONSOLE_USER=root ./install-remote-browser.sh setup-site oa
   # 编辑 /etc/mooncell-browser/oa.toml 核对 browser_bin 与 console_user
   ```
7. **以目标非 root 账号执行离线自检（必须通过才可上线）**：
   ```bash
   sudo ./install-remote-browser.sh check oa
   ```
   自检覆盖：非 root 身份、`/dev/shm`、中文字体、无调试端口监听、私有 CDP 管道、沙箱启动、截图与中文输入、退出后零进程与零目录残留。
8. **启动站点 Worker 并配置本机出站隔离**：
   ```bash
   sudo systemctl enable --now mooncell-browser@oa
   sudo systemctl status mooncell-browser@oa
   ```
   **Linux 本机出站隔离建议（`nftables` 按站点 UID 限流，§2.1 / §5.2）**：
   除 Worker 内置每会话受控出口外，建议在生产 Linux 宿主机叠加基于 `meta skuid` 的出站白名单，限制 `mooncell-browser-oa` 仅可访问本机回环（受控出口）及该站点允许的业务目标 IP/端口与内网 DNS，阻断到其他内网网段与宿主管理端口的直连。
9. **开启 Console HTTPS 入口与模块开关**：
   - 将 `console-remote-browser.toml.example` 片段合并至 `/opt/mooncell/console/config.toml`，配置单个正式 HTTPS `public_origin`（直连 TLS 或精确 `trusted_proxies`），将 `enabled = true` 后重启 `mooncell-console`。
   - 管理员登录 Console，在「远程浏览器」核对各站点 `Worker 在线` 与内核版本，在「用户管理」按需授予站点权限。

---

## 3. 快速停用与版本回滚（§11）

### 3.1 快速停用远程浏览器（不删库、不删授权表、不卸共享 Chromium）

1. 通知在线用户保存业务表单并结束会话；紧急情况直接停用站点 Worker：
   ```bash
   sudo ./install-remote-browser.sh disable oa
   ```
2. 编辑 `/opt/mooncell/console/config.toml`，将 `[remote_browser]` 下的 `enabled` 设为 `false`，重启 Console：
   ```bash
   sudo systemctl restart mooncell-console
   ```
3. 验证回退结果：
   - 侧栏隐藏「远程浏览器」菜单，`/api/remote-browser/*` 恢复纯文本 404；
   - `ps aux | grep mooncell-browser` 与 `ls /var/lib/mooncell-browser/oa` 均无残留会话进程和 `ws_*` 临时目录；
   - 既有应用、数据资源、SSH、ETL 及 `remote_browser_grants` 授权表均完好保留。

### 3.2 Console 版本回退

- 新增表 `remote_browser_grants` 为增量迁移，旧版 Console 会自然忽略，无需强制回滚数据库。
- 如需恢复旧版二进制，按 `install.sh` 升级前备份快照还原 `mc-console` 与匹配配置，并停用 `mooncell-browser@*` 服务即可。
- 若旧版运行期间有用户被删除或重建，重新启用新版前管理员应在「用户管理」复核站点授权。
