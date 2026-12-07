#!/usr/bin/env bash
# Mooncell 离线安装脚本 —— 把 Agent 与 Console 安装为 systemd 常驻服务。
#
# 适用:内网 / 单机 / 离线交付。把本脚本与 mooncell-agent、mooncell-console 两个二进制
# 放在同一目录(由 build-release.sh 产出的 release bundle),在目标机以 root 运行即可。
#
# 用法:
#   ./install.sh install     # 安装(默认);首装生成随机共享 token,写好两端配置并启动
#   ./install.sh upgrade     # 升级:先自动备份数据库与凭据密钥,再替换二进制并重启
#   ./install.sh backup      # 手工备份数据库 + mooncell-etl.key + 配置到 $PREFIX/backups/<时间戳>/
#   ./install.sh status      # 查看服务状态与访问信息
#   ./install.sh uninstall   # 卸载服务(默认保留数据;加 --purge 连数据一并删除)
#
# 可用环境变量覆盖默认值:
#   MC_PREFIX            安装根目录(默认 /opt/mooncell)
#   MC_CONSOLE_PORT      Console 端口(默认 8787)
#   MC_AGENT_PORT        Agent 端口(默认 9100)
#   MC_ADMIN_USER        管理员用户名(默认 admin)
#   MC_ADMIN_PASSWORD    管理员密码(默认随机生成并打印)
#   MC_DEPLOY_ROOTS      Agent 允许部署的根目录,逗号分隔(默认 /srv/apps,/data/web)
set -euo pipefail
umask 077

PREFIX="${MC_PREFIX:-/opt/mooncell}"
CONSOLE_PORT="${MC_CONSOLE_PORT:-8787}"
AGENT_PORT="${MC_AGENT_PORT:-9100}"
AGENT_ADDR="${MC_AGENT_ADDR:-127.0.0.1}"
ADMIN_USER="${MC_ADMIN_USER:-admin}"
DEPLOY_ROOTS="${MC_DEPLOY_ROOTS:-/srv/apps,/data/web}"

AGENT_DIR="$PREFIX/agent"
CONSOLE_DIR="$PREFIX/console"
SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

log()  { printf '\033[0;36m[mooncell]\033[0m %s\n' "$*"; }
warn() { printf '\033[0;33m[mooncell] 警告:\033[0m %s\n' "$*"; }
die()  { printf '\033[0;31m[mooncell] 错误:\033[0m %s\n' "$*" >&2; exit 1; }

require_root() { [ "$(id -u)" = "0" ] || die "请以 root 运行(systemd 服务安装需要)"; }
require_systemd() { command -v systemctl >/dev/null 2>&1 || die "未检测到 systemd(systemctl),本脚本依赖 systemd 托管服务"; }

# gen_token 生成高熵共享 token;优先 openssl,退化到 /dev/urandom。
gen_token() {
  if command -v openssl >/dev/null 2>&1; then
    echo "mc_$(openssl rand -hex 20)"
  else
    echo "mc_$(head -c 40 /dev/urandom | od -An -tx1 | tr -d ' \n' | head -c 40)"
  fi
}

# toml_escape 对 TOML 基本字符串值转义反斜杠、双引号与换行。
toml_escape() {
  local s="$1"
  s="${s//$'\n'/}"
  s="${s//$'\r'/}"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  printf '%s' "$s"
}

# toml_get 从 TOML 文件的 [section] 中读取 key 的值(忽略注释与其它 section)。
toml_get() {
  local file="$1" section="$2" key="$3"
  [ -f "$file" ] || return 0
  awk -v sec="$section" -v k="$key" '
    function ltrim(s){ sub(/^[ \t]+/, "", s); return s }
    function rtrim(s){ sub(/[ \t\r]+$/, "", s); return s }
    {
      line = ltrim($0)
      if (line == "" || substr(line, 1, 1) == "#") next
      if (substr(line, 1, 1) == "[") {
        sub(/^\[[ \t]*/, "", line)
        sub(/[ \t]*\].*$/, "", line)
        in_sec = (line == sec)
        next
      }
      if (!in_sec) next
      eq = index(line, "=")
      if (eq == 0) next
      lk = rtrim(substr(line, 1, eq - 1))
      if (lk != k) next
      val = ltrim(substr(line, eq + 1))
      if (substr(val, 1, 1) == "\"") {
        sub(/^"/, "", val)
        out = ""
        esc = 0
        for (i = 1; i <= length(val); i++) {
          c = substr(val, i, 1)
          if (esc) {
            if (c == "n") out = out "\n"
            else out = out c
            esc = 0
          } else if (c == "\\") {
            esc = 1
          } else if (c == "\"") {
            print out
            exit
          } else {
            out = out c
          }
        }
      } else {
        sub(/[ \t]*#.*$/, "", val)
        print rtrim(val)
        exit
      }
    }
  ' "$file"
}

# toml_roots 把逗号分隔的根目录转成 TOML 数组字面量:a,b → "a", "b"
toml_roots() {
  local out="" r
  IFS=',' read -ra arr <<< "$1"
  for r in "${arr[@]}"; do
    r="$(echo "$r" | xargs)" # trim
    [ -n "$r" ] && out="$out\"$(toml_escape "$r")\", "
  done
  echo "${out%, }"
}

write_unit() {
  local name="$1" desc="$2" wd="$3" exe="$4"
  cat > "/etc/systemd/system/${name}.service" <<EOF
[Unit]
Description=${desc}
After=network.target

[Service]
Type=simple
WorkingDirectory=${wd}
ExecStart=${exe}
Restart=on-failure
RestartSec=3
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
EOF
  chmod 0644 "/etc/systemd/system/${name}.service"
}

do_install() {
  require_root; require_systemd
  [ -f "$SRC_DIR/mooncell-agent" ]   || die "找不到 mooncell-agent(应与本脚本同目录)"
  [ -f "$SRC_DIR/mooncell-console" ] || die "找不到 mooncell-console(应与本脚本同目录)"

  log "安装到 $PREFIX"
  mkdir -p "$AGENT_DIR/backups" "$CONSOLE_DIR" "$PREFIX/backups"
  chmod 0755 "$PREFIX" "$AGENT_DIR" "$CONSOLE_DIR"
  chmod 0700 "$AGENT_DIR/backups" "$PREFIX/backups"
  install -m 0755 "$SRC_DIR/mooncell-agent"   "$AGENT_DIR/mc-agent"
  install -m 0755 "$SRC_DIR/mooncell-console" "$CONSOLE_DIR/mc-console"

  # 首装才生成 token / 写配置;已存在则保留(支持重复运行 install 不覆盖配置)。
  local token
  if [ -f "$AGENT_DIR/config.toml" ]; then
    token="$(toml_get "$AGENT_DIR/config.toml" security token)"
    [ -n "$token" ] || die "无法从 $AGENT_DIR/config.toml 读取 [security].token"
    log "复用已有共享 token(配置已存在,不覆盖)"
  else
    token="$(gen_token)"
    log "生成共享 token"
    cat > "$AGENT_DIR/config.toml" <<EOF
# Mooncell Agent 配置(由 install.sh 生成)
[server]
addr = "$(toml_escape "$AGENT_ADDR")"
port = ${AGENT_PORT}

[security]
token = "$(toml_escape "$token")"

[paths]
deploy_roots = [$(toml_roots "$DEPLOY_ROOTS")]
log_roots    = [$(toml_roots "$DEPLOY_ROOTS"), "/var/log"]
backup_dir   = "$(toml_escape "${AGENT_DIR}/backups")"
EOF
  fi

  local admin_pw="${MC_ADMIN_PASSWORD:-}"
  if [ -f "$CONSOLE_DIR/config.toml" ]; then
    log "Console 配置已存在,保留(管理员账号不变)"
  else
    if [ -z "$admin_pw" ]; then admin_pw="$(gen_token | cut -c4-15)"; GENERATED_PW="$admin_pw"; fi
    cat > "$CONSOLE_DIR/config.toml" <<EOF
# Mooncell Console 配置(由 install.sh 生成)
[server]
addr = "0.0.0.0"
port = ${CONSOLE_PORT}

[database]
path = "$(toml_escape "${CONSOLE_DIR}/mooncell.db")"

[session]
ttl_hours = 1

[admin]
username = "$(toml_escape "${ADMIN_USER}")"
password = "$(toml_escape "${admin_pw}")"

[agent]
addr  = "127.0.0.1:${AGENT_PORT}"
token = "$(toml_escape "${token}")"
EOF
  fi
  chmod 0600 "$AGENT_DIR/config.toml" "$CONSOLE_DIR/config.toml"

  write_unit mooncell-agent   "Mooncell Agent"   "$AGENT_DIR"   "$AGENT_DIR/mc-agent"
  write_unit mooncell-console "Mooncell Console" "$CONSOLE_DIR" "$CONSOLE_DIR/mc-console"
  systemctl daemon-reload
  systemctl enable --now mooncell-agent mooncell-console >/dev/null 2>&1

  _health_check || die "服务已安装但健康检查未通过，请查看 systemctl status / journalctl"
  _print_summary "${GENERATED_PW:-}"
}

# console_db_path 从 [database].path 读库文件位置,缺省 $CONSOLE_DIR/mooncell.db。
console_db_path() {
  local custom
  custom="$(toml_get "$CONSOLE_DIR/config.toml" database path)"
  console_data_path "${custom:-mooncell.db}"
}

# Console 的 systemd WorkingDirectory 与调用 install.sh 的目录独立。
console_data_path() {
  case "$1" in
    /*) printf '%s\n' "$1" ;;
    *) printf '%s/%s\n' "$CONSOLE_DIR" "$1" ;;
  esac
}

# etl_key_path 定位数据集成凭据密钥文件:[etl].key_file 可自定义,缺省与数据库同目录。
etl_key_path() {
  local custom
  custom="$(toml_get "$CONSOLE_DIR/config.toml" etl key_file)"
  if [ -n "$custom" ]; then console_data_path "$custom"; else echo "$(dirname "$(console_db_path)")/mooncell-etl.key"; fi
}

# backup_console_data 快照 Console 数据库(WAL/SHM 一并拷)与凭据密钥。
# mooncell-etl.key 与数据库必须成对保管:密钥丢失后库内已保存的连接密码全部无法解密。
# 任何一步失败(数据库缺失、目录建不出、拷贝失败如磁盘写满)都报警并返回非零,
# 调用方据此中止——不把残缺快照当成功备份。
# 注意:本函数会在 `if !` / `||` 条件里被调用,此时 bash 对函数体禁用 set -e,
# 因此每条命令都必须显式检查返回值,不能依赖 errexit。
backup_console_data() {
  local dest="$1" db key_file; db="$(console_db_path)"; key_file="$(etl_key_path)"
  if [ ! -f "$db" ]; then
    warn "数据库文件不存在:$db —— 备份不完整,已中止"
    return 1
  fi
  mkdir -p "$dest" || { warn "无法创建备份目录:$dest"; return 1; }
  chmod 0700 "$dest" || { warn "无法收紧备份目录权限:$dest"; return 1; }
  local f
  for f in "$db" "$db-wal" "$db-shm"; do
    if [ -f "$f" ]; then
      cp -p "$f" "$dest/" || { warn "拷贝失败:$f → $dest(磁盘空间/权限?)"; return 1; }
      chmod 0600 "$dest/$(basename "$f")" || { warn "无法收紧库副本权限:$dest/$(basename "$f")"; return 1; }
    fi
  done
  if [ -f "$CONSOLE_DIR/config.toml" ]; then
    cp -p "$CONSOLE_DIR/config.toml" "$dest/" || { warn "拷贝失败:$CONSOLE_DIR/config.toml → $dest"; return 1; }
    chmod 0600 "$dest/config.toml" || { warn "无法收紧配置副本权限:$dest/config.toml"; return 1; }
  fi
  if [ -f "$key_file" ]; then
    cp -p "$key_file" "$dest/mooncell-etl.key" || { warn "拷贝凭据密钥失败:$key_file → $dest"; return 1; }
    chmod 0600 "$dest/mooncell-etl.key" || { warn "无法收紧密钥副本权限:$dest/mooncell-etl.key"; return 1; }
  else
    warn "未发现凭据密钥 $key_file(数据集成尚未初始化);若已在用,请自行确认密钥随库备份"
  fi
}

do_backup() {
  require_root
  [ -f "$CONSOLE_DIR/config.toml" ] || die "未发现已安装实例($PREFIX),请先 install"
  local dest="${1:-$PREFIX/backups/$(date +%Y%m%d-%H%M%S)}"
  log "备份数据库与凭据密钥到 $dest"
  warn "运行中复制为近似快照;要求强一致请先 systemctl stop mooncell-console"
  backup_console_data "$dest" || die "备份失败(见上方原因),$dest 下的内容不完整,不可作为恢复依据"
  log "备份完成:$dest —— mooncell-etl.key 丢失则库内连接密码无法解密,请随库一同保管"
}

do_upgrade() (
  require_root; require_systemd
  [ -f "$AGENT_DIR/config.toml" ] || die "未发现已安装实例($PREFIX),请先 install"
  [ -f "$SRC_DIR/mooncell-agent" ] && [ -f "$SRC_DIR/mooncell-console" ] || die "找不到新版二进制"

  agent_bin="$AGENT_DIR/mc-agent"
  console_bin="$CONSOLE_DIR/mc-console"
  [ -f "$agent_bin" ] && [ -f "$console_bin" ] || die "缺少旧版二进制，无法准备升级回滚"
  agent_stage="" console_stage="" snap=""
  trap 'if [ -n "$agent_stage" ]; then rm -rf -- "$agent_stage"; fi
        if [ -n "$console_stage" ]; then rm -rf -- "$console_stage"; fi' EXIT

  # 暂存目录与对应的安装路径在同一文件系统。写盘失败在停服前暴露，切换与回滚只需重命名。
  agent_stage="$(mktemp -d "$AGENT_DIR/.upgrade.XXXXXX")" || die "无法暂存新版 Agent"
  console_stage="$(mktemp -d "$CONSOLE_DIR/.upgrade.XXXXXX")" || die "无法暂存新版 Console"
  install -m 0755 "$SRC_DIR/mooncell-agent" "$agent_stage/new" || die "写入新版 Agent 失败，升级中止"
  install -m 0755 "$SRC_DIR/mooncell-console" "$console_stage/new" || die "写入新版 Console 失败，升级中止"

  log "停服前预检新版二进制(--selftest)"
  (cd "$AGENT_DIR" && "$agent_stage/new" --selftest >/dev/null) || die "新版 mooncell-agent --selftest 未通过，升级中止"
  (cd "$CONSOLE_DIR" && "$console_stage/new" --selftest >/dev/null) || die "新版 mooncell-console --selftest 未通过，升级中止"
  mkdir -p "$PREFIX/backups" || die "无法创建备份目录"

  restart_old() {
    if systemctl start mooncell-agent mooncell-console && _health_check; then
      die "$1，旧版服务已恢复"
    fi
    die "$1，旧版服务启动或健康检查失败，请查看 systemctl status / journalctl"
  }

  log "升级二进制(保留配置与数据库)"
  if ! systemctl stop mooncell-agent mooncell-console; then
    restart_old "停服失败，升级中止"
  fi
  if ! snap="$(mktemp -d "$PREFIX/backups/pre-upgrade-$(date +%Y%m%d-%H%M%S)-XXXXXX")" ||
     ! backup_console_data "$snap" ||
     ! ln -- "$agent_bin" "$agent_stage/old" ||
     ! ln -- "$console_bin" "$console_stage/old" ||
     ! cp -p "$agent_stage/old" "$snap/mc-agent" ||
     ! cp -p "$console_stage/old" "$snap/mc-console"; then
    if [ -n "$snap" ] && ! rm -rf -- "$snap"; then
      warn "无法删除不完整的升级快照:$snap"
    fi
    restart_old "升级前备份失败，升级中止"
  fi
  log "升级前快照:$snap"

  agent_swapped=0 console_swapped=0
  if mv -fT -- "$agent_stage/new" "$agent_bin"; then
    agent_swapped=1
    if mv -fT -- "$console_stage/new" "$console_bin"; then
      console_swapped=1
      if systemctl start mooncell-agent mooncell-console && _health_check; then
        log "升级完成"
        return 0
      fi
    fi
  fi

  warn "切换或启动新版失败，正在恢复旧版二进制"
  systemctl stop mooncell-agent mooncell-console || die "回滚前停服失败，请从快照手工恢复:$snap"
  restore_failed=0
  if [ "$agent_swapped" = 1 ] && ! mv -fT -- "$agent_stage/old" "$agent_bin"; then
    warn "恢复旧 Agent 二进制失败"
    restore_failed=1
  fi
  if [ "$console_swapped" = 1 ] && ! mv -fT -- "$console_stage/old" "$console_bin"; then
    warn "恢复旧 Console 二进制失败"
    restore_failed=1
  fi
  [ "$restore_failed" = 0 ] || die "二进制回滚失败，请从快照手工恢复:$snap"
  restart_old "升级失败，已回滚二进制（快照 ${snap}）"
)

do_uninstall() {
  require_root
  log "停止并移除服务"
  systemctl disable --now mooncell-agent mooncell-console >/dev/null 2>&1 || true
  rm -f /etc/systemd/system/mooncell-agent.service /etc/systemd/system/mooncell-console.service
  systemctl daemon-reload
  if [ "${1:-}" = "--purge" ]; then
    warn "清除全部数据:$PREFIX"
    rm -rf "$PREFIX"
  else
    log "已保留数据目录 $PREFIX(如需彻底清除,加 --purge)"
  fi
}

do_status() {
  systemctl --no-pager status mooncell-agent mooncell-console 2>/dev/null || true
  _print_summary ""
}

_health_check() {
  local token agent_port console_port agent_ok=0 console_ok=0 i code agent_scheme=http console_scheme=http
  local agent_origin console_origin
  local agent_ca=() console_ca=()
  token="$(toml_get "$AGENT_DIR/config.toml" security token)"
  agent_port="$(toml_get "$AGENT_DIR/config.toml" server port)"
  [ -n "$agent_port" ] || agent_port="$AGENT_PORT"
  console_port="$(toml_get "$CONSOLE_DIR/config.toml" server port)"
  [ -n "$console_port" ] || console_port="$CONSOLE_PORT"
  [ -z "$(toml_get "$AGENT_DIR/config.toml" security tls_cert)" ] || agent_scheme=https
  [ -z "$(toml_get "$CONSOLE_DIR/config.toml" server tls_cert)" ] || console_scheme=https
  agent_origin="${MC_AGENT_HEALTH_ORIGIN:-$agent_scheme://127.0.0.1:$agent_port}"
  console_origin="${MC_CONSOLE_HEALTH_ORIGIN:-$console_scheme://127.0.0.1:$console_port}"
  [ -z "${MC_AGENT_HEALTH_CA:-}" ] || agent_ca=(--cacert "$MC_AGENT_HEALTH_CA")
  [ -z "${MC_CONSOLE_HEALTH_CA:-}" ] || console_ca=(--cacert "$MC_CONSOLE_HEALTH_CA")

  for i in 1 2 3 4 5; do
    if [ "$agent_ok" = "0" ]; then
      if [ -n "$token" ] && printf 'header = "Authorization: Bearer %s"\n' "$(toml_escape "$token")" | curl -fsS -m 5 ${agent_ca[@]+"${agent_ca[@]}"} -K - "${agent_origin%/}/api/ping" >/dev/null 2>&1; then
        agent_ok=1
      fi
    fi
    if [ "$console_ok" = "0" ]; then
      code="$(curl -s -m 5 ${console_ca[@]+"${console_ca[@]}"} -o /dev/null -w '%{http_code}' "${console_origin%/}/api/session" 2>/dev/null || true)"
      if [ "$code" = "200" ] || [ "$code" = "401" ]; then
        console_ok=1
      fi
    fi
    [ "$agent_ok" = "1" ] && [ "$console_ok" = "1" ] && break
    sleep 1
  done

  if [ "$agent_ok" = "1" ]; then
    log "Agent 健康(:${agent_port})"
  else
    warn "Agent 未通过健康检查,查看:journalctl -u mooncell-agent -n 50"
  fi
  if [ "$console_ok" = "1" ]; then
    log "Console 健康(:${console_port})"
  else
    warn "Console 未通过健康检查,查看:journalctl -u mooncell-console -n 50"
  fi
  [ "$agent_ok" = "1" ] && [ "$console_ok" = "1" ]
}

_print_summary() {
  local pw="$1" ip console_scheme=http
  ip="$(hostname -I 2>/dev/null | awk '{print $1}')"; [ -n "$ip" ] || ip="<本机IP>"
  echo
  log "============ Mooncell 已就绪 ============"
  [ -z "$(toml_get "$CONSOLE_DIR/config.toml" server tls_cert)" ] || console_scheme=https
  log "控制台:  ${MC_CONSOLE_HEALTH_ORIGIN:-$console_scheme://$ip:$CONSOLE_PORT}"
  log "管理员:  ${ADMIN_USER}"
  [ -n "$pw" ] && log "初始密码: ${pw}  (请尽快登录修改)"
  log "服务:    systemctl status mooncell-agent | mooncell-console"
  log "日志:    journalctl -u mooncell-agent -f"
  log "备份:    $0 backup   (数据库+mooncell-etl.key 成对保管,丢密钥则连接密码无法解密)"
  log "========================================"
}

case "${1:-install}" in
  install)   do_install ;;
  upgrade)   do_upgrade ;;
  backup)    do_backup "${2:-}" ;;
  uninstall) do_uninstall "${2:-}" ;;
  status)    do_status ;;
  *) die "未知命令:$1(支持 install|upgrade|backup|uninstall|status)" ;;
esac
