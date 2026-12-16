#!/usr/bin/env bash
# Mooncell 轻量远程浏览器可选组件离线安装/自检/停用脚本（§3 / §11）
#
# 适用场景：已离线安装 Mooncell 基础包，现需在同一台或指定内网节点按需启用可选的
# mooncell-browser Worker 服务。本脚本绝不访问公网、不安装/卸载系统 Chromium，
# 也不修改现有 mooncell-agent 或业务数据。
#
# 用法：
#   ./install-remote-browser.sh install              # 安装二进制与 systemd 模板、创建配置目录
#   ./install-remote-browser.sh setup-site <siteId>  # 为指定站点创建非 root 服务账号与样例配置
#   ./install-remote-browser.sh check <siteId>       # 以站点非 root 服务账号执行 --check 自检
#   ./install-remote-browser.sh disable <siteId>     # 紧急停用指定站点 Worker（保留配置与授权表）
#   ./install-remote-browser.sh uninstall            # 仅移除 mooncell-browser 二进制与模板（保留数据与 Chromium）
set -euo pipefail
umask 027

UNIT_DIR="/etc/systemd/system"
PREFIX="${MC_BROWSER_PREFIX:-/opt/mooncell/browser}"
ETC_DIR="${MC_BROWSER_ETC:-/etc/mooncell-browser}"
RUN_ROOT="/run/mooncell-browser"
VAR_ROOT="/var/lib/mooncell-browser"
GROUP_NAME="${MC_BROWSER_GROUP:-mooncell-browser}"
CONSOLE_USER="${MC_CONSOLE_USER:-root}"
SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

log()  { printf '\033[0;36m[mooncell-browser]\033[0m %s\n' "$*"; }
warn() { printf '\033[0;33m[mooncell-browser] 警告:\033[0m %s\n' "$*"; }
die()  { printf '\033[0;31m[mooncell-browser] 错误:\033[0m %s\n' "$*" >&2; exit 1; }

require_root() { [ "$(id -u)" = "0" ] || die "请以 root 运行本脚本（用于创建低权限服务账号与 systemd 模板）"; }

validate_site_id() {
  local sid="${1:-}"
  [[ "$sid" =~ ^[a-z0-9][a-z0-9_-]{0,63}$ ]] || die "非法 siteId: '$sid'（需匹配 ^[a-z0-9][a-z0-9_-]{0,63}$）"
}

# Keep the historical name wherever it fits. Longer IDs remain intact in
# unit names, directory paths and site policies, only the Unix identity is short.
site_account() {
  local sid="$1" digest
  if (( ${#sid} <= 15 )); then
    printf 'mooncell-browser-%s' "$sid"
  else
    digest="$(printf '%s' "$sid" | sha256sum)" || return 1
    printf 'mcbr-%.26s' "$digest"
  fi
}

validate_settings() {
  local dir
  for dir in "$PREFIX" "$ETC_DIR"; do
    [[ "$dir" =~ ^/[a-zA-Z0-9._/-]+$ && "$dir/" != *"/../"* && "$dir/" != *"/./"* && "$dir" != *//* && "$dir" != "/" ]] || die "安装路径必须是无特殊字符的绝对路径"
  done
  [[ "$GROUP_NAME" =~ ^[a-z_][a-z0-9_-]{0,31}$ && "$GROUP_NAME" != root ]] || die "访问组名无效"
  [[ "$CONSOLE_USER" =~ ^[A-Za-z_][A-Za-z0-9_-]*$ ]] || die "Console 账号名无效"
}

ensure_runtime() {
  local sid="$1" svc_user="$2"
  install -d -m 0750 -o root -g "$GROUP_NAME" "$RUN_ROOT"
  install -d -m 0750 -o "$svc_user" -g "$svc_user" "$RUN_ROOT/$sid"
}

do_install() {
  require_root
  [ -f "$SRC_DIR/mooncell-browser" ] || die "找不到同目录下的 mooncell-browser 二进制"
  [ -f "$SRC_DIR/mooncell-browser@.service" ] || die "找不到 mooncell-browser@.service 模板"

  if [ -f "$SRC_DIR/SHA256SUMS" ] && command -v sha256sum >/dev/null 2>&1; then
    log "校验离线制品 SHA-256"
    (cd "$SRC_DIR" && sha256sum -c SHA256SUMS) || die "SHA-256 校验失败，请检查传输完整性"
  fi

  if ! getent group "$GROUP_NAME" >/dev/null 2>&1; then
    groupadd --system "$GROUP_NAME"
    log "已创建系统组 $GROUP_NAME"
  fi

  mkdir -p "$PREFIX" "$ETC_DIR" "$VAR_ROOT"
  chmod 0755 "$PREFIX"
  chown root:"$GROUP_NAME" "$ETC_DIR" "$VAR_ROOT"
  chmod 0750 "$ETC_DIR" "$VAR_ROOT"

  install -m 0755 "$SRC_DIR/mooncell-browser" "$PREFIX/mooncell-browser"
  local template
  template="$(mktemp "$UNIT_DIR/.mooncell-browser.XXXXXX")"
  sed -e "s|/opt/mooncell/browser|$PREFIX|g" -e "s|/etc/mooncell-browser|$ETC_DIR|g" \
      -e "s|^Group=mooncell-browser$|Group=$GROUP_NAME|" "$SRC_DIR/mooncell-browser@.service" > "$template"
  chmod 0644 "$template"
  mv -f "$template" "$UNIT_DIR/mooncell-browser@.service"

  if [ ! -f "$ETC_DIR/sites.toml" ] && [ -f "$SRC_DIR/sites.toml.example" ]; then
    install -m 0640 -o root -g "$GROUP_NAME" "$SRC_DIR/sites.toml.example" "$ETC_DIR/sites.toml"
    log "已生成只读站点策略样例 $ETC_DIR/sites.toml（请按实际内网业务地址修改）"
  fi
  if [ -f "$SRC_DIR/console-remote-browser.toml.example" ]; then
    install -m 0640 -o root -g "$GROUP_NAME" "$SRC_DIR/console-remote-browser.toml.example" "$ETC_DIR/console-remote-browser.toml.example"
  fi

  if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload
  fi

  log "安装完成：$PREFIX/mooncell-browser"
  log "下一步："
  log "  1. 编辑 $ETC_DIR/sites.toml，登记受控站点（默认能力保持 false）"
  log "  2. 运行: $0 setup-site <siteId>"
  log "  3. 运行: $0 check <siteId>"
  log "  4. 运行: systemctl enable --now mooncell-browser@<siteId>"
}

do_setup_site() {
  require_root
  local sid="${1:-}"
  validate_site_id "$sid"
  local svc_user
  svc_user="$(site_account "$sid")"
  [[ "$svc_user" != "$GROUP_NAME" && "$svc_user" != "$CONSOLE_USER" ]] || die "站点身份必须独立"

  if ! getent group "$GROUP_NAME" >/dev/null 2>&1; then
    groupadd --system "$GROUP_NAME"
  fi
  id "$CONSOLE_USER" >/dev/null 2>&1 || die "Console 用户不存在: $CONSOLE_USER"
  if ! getent group "$svc_user" >/dev/null 2>&1; then
    groupadd --system "$svc_user"
  fi
  if ! id "$svc_user" >/dev/null 2>&1; then
    useradd --system --no-create-home --shell /usr/sbin/nologin -g "$svc_user" -G "$GROUP_NAME" "$svc_user"
  else
    [[ "$(id -u "$svc_user")" != 0 ]] || die "不能使用 root 身份"
    usermod -aG "$GROUP_NAME,$svc_user" "$svc_user"
  fi
  if [ "$CONSOLE_USER" != root ]; then
    usermod -aG "$GROUP_NAME,$svc_user" "$CONSOLE_USER"
  fi
  ensure_runtime "$sid" "$svc_user"
  install -d -m 0700 -o "$svc_user" -g "$svc_user" "$VAR_ROOT/$sid"
  local dropin="$UNIT_DIR/mooncell-browser@$sid.service.d"
  install -d -m 0755 "$dropin"
  printf '[Service]\nUser=%s\nGroup=%s\n' "$svc_user" "$svc_user" > "$dropin/20-mooncell-identity.conf"
  if [[ "$sid" == sites ]]; then
    printf 'ExecStart=\nExecStart=%s/mooncell-browser --config %s/sites.worker.toml\n' "$PREFIX" "$ETC_DIR" >> "$dropin/20-mooncell-identity.conf"
  fi
  chmod 0644 "$dropin/20-mooncell-identity.conf"
  if command -v systemctl >/dev/null 2>&1; then systemctl daemon-reload; fi
  log "请在 sites.toml 为站点 $sid 设置 worker_user = \"$svc_user\""

  local cfg="$ETC_DIR/$sid.toml"
  if [[ "$sid" == sites ]]; then cfg="$ETC_DIR/sites.worker.toml"; fi
  if [ ! -f "$cfg" ]; then
    cat > "$cfg" <<EOF
# 自动生成的站点 Worker 配置，请核对 browser_bin 与 console_user
site_id = "${sid}"
console_user = "${CONSOLE_USER}"
sites_file = "${ETC_DIR}/sites.toml"
browser_bin = "/usr/bin/chromium"
work_dir = "${VAR_ROOT}/${sid}"
EOF
    log "已生成 $cfg"
  else
    log "保留已有配置 $cfg"
  fi
  chown root:"$svc_user" "$cfg"
  chmod 0640 "$cfg"
}

do_check() {
  require_root
  local sid="${1:-}"
  validate_site_id "$sid"
  local svc_user
  svc_user="$(site_account "$sid")"
  [[ "$svc_user" != "$GROUP_NAME" && "$svc_user" != "$CONSOLE_USER" ]] || die "站点身份必须独立"
  local cfg="$ETC_DIR/$sid.toml"
  if [[ "$sid" == sites ]]; then cfg="$ETC_DIR/sites.worker.toml"; fi
  [ -f "$cfg" ] || die "配置文件不存在: $cfg"
  id "$svc_user" >/dev/null 2>&1 || die "服务账号不存在: ${svc_user}（请先运行 $0 setup-site ${sid}）"

  ensure_runtime "$sid" "$svc_user"
  log "以非 root 服务账号 $svc_user 执行离线自检（--check）"
  if command -v runuser >/dev/null 2>&1; then
    runuser -u "$svc_user" -- "$PREFIX/mooncell-browser" --config "$cfg" --check
  else
    su -s /bin/sh "$svc_user" -c "$(printf '%q --config %q --check' "$PREFIX/mooncell-browser" "$cfg")"
  fi
}

do_disable() {
  require_root
  local sid="${1:-}"
  validate_site_id "$sid"
  if command -v systemctl >/dev/null 2>&1; then
    systemctl disable --now "mooncell-browser@$sid"
  fi
  rm -f "$RUN_ROOT/$sid/control.sock" 2>/dev/null || true
  log "已停用站点 Worker mooncell-browser@${sid}（未删除配置、数据库授权表或系统 Chromium）"
}

do_uninstall() {
  require_root
  if command -v systemctl >/dev/null 2>&1; then
    local units files unit
    units="$(systemctl list-units --type=service --all --plain --no-legend --no-pager 'mooncell-browser@*.service')"
    files="$(systemctl list-unit-files --type=service --no-legend --no-pager 'mooncell-browser@*.service')"
    while read -r unit; do
      [[ "$unit" =~ ^mooncell-browser@[a-z0-9][a-z0-9_-]{0,63}\.service$ ]] || continue
      systemctl disable --now "$unit"
    done < <(printf '%s\n' "$units" "$files" | awk '{print $1}' | sort -u)
    rm -f "$UNIT_DIR"/mooncell-browser@*.service.d/20-mooncell-identity.conf
    rm -f "$UNIT_DIR/mooncell-browser@.service"
    systemctl daemon-reload
  fi
  rm -f "$PREFIX/mooncell-browser"
  log "已卸载 mooncell-browser 二进制与 systemd 模板（保留 ${ETC_DIR}、Console 数据库与系统 Chromium）"
}

validate_settings
case "${1:-install}" in
  install)    do_install ;;
  setup-site) do_setup_site "${2:-}" ;;
  check)      do_check "${2:-}" ;;
  disable)    do_disable "${2:-}" ;;
  uninstall)  do_uninstall ;;
  *) die "未知命令: ${1:-}（支持 install | setup-site <siteId> | check <siteId> | disable <siteId> | uninstall）" ;;
esac
