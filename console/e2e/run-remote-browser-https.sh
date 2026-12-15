#!/bin/sh
# 独立 HTTPS/WSS 远程浏览器 E2E：自签名 loopback Console + 真实 Worker/Chromium + 隔离 OA。
# 不修改也不复用默认 HTTP playwright.config.js；不会下载浏览器或放宽生产沙箱/授权策略。
set -e
cd "$(dirname "$0")/.."

MAIN_PORT="${RB_E2E_MAIN_PORT:-8766}"
IDLE_PORT="${RB_E2E_IDLE_PORT:-8767}"
DISABLED_PORT="${RB_E2E_DISABLED_PORT:-8768}"
OA_PORT="${RB_E2E_OA_PORT:-9311}"
CROSS_PORT="${RB_E2E_CROSS_PORT:-9312}"
ROOT="$(mktemp -d /tmp/mc-rb-e2e.XXXXXX)"
CONSOLE_BIN="$ROOT/mooncell-console"
WORKER_BIN="$ROOT/mooncell-browser"
OA_PID=""
WORKER_PID=""
CAP_WORKER_PID=""
MAIN_PID=""
IDLE_PID=""
DISABLED_PID=""
PRESERVE=0

cleanup() {
  # 先停 Console 让其优雅通知 Worker 并关闭管理连接，再停 Worker 与 OA，最后等待退出并清理临时目录。
  for pid in "$MAIN_PID" "$IDLE_PID" "$DISABLED_PID"; do
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  done
  for pid in "$MAIN_PID" "$IDLE_PID" "$DISABLED_PID"; do
    [ -n "$pid" ] && wait "$pid" 2>/dev/null || true
  done
  if [ -f "$ROOT/worker.pid" ]; then
    pid="$(cat "$ROOT/worker.pid" 2>/dev/null || true)"
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  fi
  for pid in "$WORKER_PID" "$CAP_WORKER_PID" "$OA_PID"; do
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  done
  if [ -f "$ROOT/worker.pid" ]; then
    pid="$(cat "$ROOT/worker.pid" 2>/dev/null || true)"
    if [ -n "$pid" ]; then
      tries=0
      while kill -0 "$pid" 2>/dev/null && [ "$tries" -lt 40 ]; do
        tries=$((tries + 1))
        sleep 0.1
      done
    fi
  fi
  wait 2>/dev/null || true
  if [ "$PRESERVE" -eq 0 ]; then
    rm -rf "$ROOT"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

echo "[rb-e2e] 构建前端、Console 与 mooncell-browser…"
pnpm build >/dev/null
HOST_GOOS="$(go env GOHOSTOS)"
HOST_GOARCH="$(go env GOHOSTARCH)"
CGO_ENABLED=0 GOOS="$HOST_GOOS" GOARCH="$HOST_GOARCH" go build -o "$CONSOLE_BIN" .
CGO_ENABLED=0 GOOS="$HOST_GOOS" GOARCH="$HOST_GOARCH" go build -o "$WORKER_BIN" ./cmd/mooncell-browser

if ! BROWSER_BIN="$(node e2e/find-chromium.mjs 2>/dev/null)"; then
  echo "[rb-e2e] 未找到本机 Chromium/headless-shell；请设置 MOONCELL_TEST_BROWSER_BIN 或安装 Playwright Chromium（套件绝不自动下载）。" >&2
  exit 1
fi
if [ ! -x "$BROWSER_BIN" ]; then
  echo "[rb-e2e] Chromium 不可执行: $BROWSER_BIN" >&2
  exit 1
fi

mkdir -p "$ROOT/socket" "$ROOT/browser-work" "$ROOT/browser-work-cap" "$ROOT/console-main" "$ROOT/console-idle" "$ROOT/console-disabled"
go run ./e2e/gen-cert.go -cert "$ROOT/cert.pem" -key "$ROOT/key.pem"

CURRENT_USER="$(id -un)"
SOCK_PATH="$ROOT/socket/oa.sock"
CAP_SOCK_PATH="$ROOT/socket/oacap.sock"
SITES_FILE="$ROOT/sites.toml"
cat > "$SITES_FILE" <<EOF_SITES
[[sites]]
id = "oa"
name = "隔离 OA"
home_url = "http://localhost:${OA_PORT}/"
navigation_origins = ["http://localhost:${OA_PORT}"]
resource_origins = ["ws://localhost:${OA_PORT}"]
socket = "${SOCK_PATH}"
worker_user = "${CURRENT_USER}"
allow_upload = false
allow_download = false
allow_clipboard = false
max_file_mib = 20

[[sites]]
id = "oacap"
name = "隔离 OA（办公增强）"
home_url = "http://localhost:${OA_PORT}/"
navigation_origins = ["http://localhost:${OA_PORT}"]
resource_origins = ["ws://localhost:${OA_PORT}"]
socket = "${CAP_SOCK_PATH}"
worker_user = "${CURRENT_USER}"
allow_upload = false
allow_download = false
allow_clipboard = true
max_file_mib = 20

[[sites]]
id = "broken"
name = "离线诊断站点"
home_url = "http://127.0.0.1:9399/"
navigation_origins = ["http://127.0.0.1:9399"]
resource_origins = []
socket = "${ROOT}/socket/missing.sock"
worker_user = "${CURRENT_USER}"
allow_upload = false
allow_download = false
allow_clipboard = false
max_file_mib = 20
EOF_SITES
chmod 600 "$SITES_FILE"

WORKER_CONFIG="$ROOT/worker.toml"
cat > "$WORKER_CONFIG" <<EOF_WORKER
site_id = "oa"
console_user = "${CURRENT_USER}"
sites_file = "${SITES_FILE}"
browser_bin = "${BROWSER_BIN}"
work_dir = "${ROOT}/browser-work"
EOF_WORKER
chmod 600 "$WORKER_CONFIG"

CAP_WORKER_CONFIG="$ROOT/worker-cap.toml"
cat > "$CAP_WORKER_CONFIG" <<EOF_CAP_WORKER
site_id = "oacap"
console_user = "${CURRENT_USER}"
sites_file = "${SITES_FILE}"
browser_bin = "${BROWSER_BIN}"
work_dir = "${ROOT}/browser-work-cap"
EOF_CAP_WORKER
chmod 600 "$CAP_WORKER_CONFIG"

write_console_config() {
  dir="$1"; port="$2"; idle_minutes="$3"; enabled="$4"
  {
    printf '[server]\naddr="127.0.0.1"\nport=%s\ntls_cert="%s/cert.pem"\ntls_key="%s/key.pem"\n' "$port" "$ROOT" "$ROOT"
    printf '[database]\npath="%s/e2e.db"\n' "$dir"
    printf '[etl]\nenabled=false\nfile_root="%s/etl-files"\n' "$dir"
    printf '[server_operations]\nenabled=false\n'
    printf '[agent]\naddr="127.0.0.1:1"\ntoken="tok"\n'
    if [ "$enabled" = "true" ]; then
      printf '[remote_browser]\nenabled=true\npublic_origin="https://127.0.0.1:%s"\ntrusted_proxies=[]\nsites_file="%s"\n' "$port" "$SITES_FILE"
      printf 'max_sessions_total=4\nmax_sessions_per_user=1\nmax_tabs=3\nstartup_timeout_seconds=10\n'
      printf 'idle_timeout_minutes=%s\nreconnect_seconds=5\n' "$idle_minutes"
    fi
  } > "$dir/config.toml"
  chmod 600 "$dir/config.toml"
}
write_console_config "$ROOT/console-main" "$MAIN_PORT" 15 true
write_console_config "$ROOT/console-idle" "$IDLE_PORT" 1 true
write_console_config "$ROOT/console-disabled" "$DISABLED_PORT" 15 false

node e2e/remote-browser-oa.mjs --port "$OA_PORT" --cross-port "$CROSS_PORT" >"$ROOT/oa.log" 2>&1 &
OA_PID=$!
"$WORKER_BIN" --config "$WORKER_CONFIG" >"$ROOT/worker.log" 2>&1 &
WORKER_PID=$!
echo "$WORKER_PID" > "$ROOT/worker.pid"
"$WORKER_BIN" --config "$CAP_WORKER_CONFIG" >"$ROOT/worker-cap.log" 2>&1 &
CAP_WORKER_PID=$!
(cd "$ROOT/console-main" && exec "$CONSOLE_BIN") >"$ROOT/console-main.log" 2>&1 &
MAIN_PID=$!
(cd "$ROOT/console-idle" && exec "$CONSOLE_BIN") >"$ROOT/console-idle.log" 2>&1 &
IDLE_PID=$!
(cd "$ROOT/console-disabled" && exec "$CONSOLE_BIN") >"$ROOT/console-disabled.log" 2>&1 &
DISABLED_PID=$!

wait_url() {
  url="$1"; name="$2"; tries=0
  while [ "$tries" -lt 100 ]; do
    code="$(curl -ks -o /dev/null -w '%{http_code}' "$url" 2>/dev/null || true)"
    case "$code" in 200|401|403|404) return 0 ;; esac
    tries=$((tries + 1))
    sleep 0.1
  done
  echo "[rb-e2e] $name 未就绪: $url" >&2
  return 1
}
wait_file() {
  path="$1"; name="$2"; tries=0
  while [ "$tries" -lt 100 ]; do
    [ -e "$path" ] && return 0
    tries=$((tries + 1))
    sleep 0.05
  done
  echo "[rb-e2e] $name 未出现: $path" >&2
  return 1
}

wait_url "http://127.0.0.1:${OA_PORT}/__telemetry" "OA 测试站"
wait_file "$SOCK_PATH" "Worker Unix socket"
wait_file "$CAP_SOCK_PATH" "办公增强 Worker Unix socket"
wait_url "https://127.0.0.1:${MAIN_PORT}/api/session" "主 Console"
wait_url "https://127.0.0.1:${IDLE_PORT}/api/session" "空闲巡检 Console"
wait_url "https://127.0.0.1:${DISABLED_PORT}/api/session" "功能关闭 Console"

export RB_E2E_ROOT="$ROOT"
export RB_E2E_MAIN_URL="https://127.0.0.1:${MAIN_PORT}"
export RB_E2E_IDLE_URL="https://127.0.0.1:${IDLE_PORT}"
export RB_E2E_DISABLED_URL="https://127.0.0.1:${DISABLED_PORT}"
export RB_E2E_OA_URL="http://127.0.0.1:${OA_PORT}"
export RB_E2E_CROSS_URL="http://127.0.0.1:${CROSS_PORT}"
export RB_E2E_WORKER_BIN="$WORKER_BIN"
export RB_E2E_WORKER_CONFIG="$WORKER_CONFIG"
export RB_E2E_WORKER_PID_FILE="$ROOT/worker.pid"
export RB_E2E_WORKER_LOG="$ROOT/worker.log"
export RB_E2E_BROWSER_BIN="$BROWSER_BIN"
export NO_PROXY="127.0.0.1,localhost,${NO_PROXY:-}"
export no_proxy="127.0.0.1,localhost,${no_proxy:-}"

set +e
pnpm exec playwright test --config playwright.remote-browser.config.js "$@"
RC=$?
set -e

if [ "$RC" -ne 0 ]; then
  PRESERVE=1
  echo "[rb-e2e] 失败现场保留在 $ROOT" >&2
  echo "[rb-e2e] OA/Worker/Console 日志: $ROOT/oa.log $ROOT/worker.log $ROOT/console-main.log $ROOT/console-idle.log $ROOT/console-disabled.log $ROOT/worker-cap.log" >&2
fi

exit "$RC"
