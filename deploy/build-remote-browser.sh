#!/usr/bin/env bash
# Mooncell 轻量远程浏览器可选附加包离线构建脚本（§3.1 / A12）
#
# 严守边界：
#   - 不修改 deploy/build-release.sh，基础包始终零浏览器依赖。
#   - 仅打包可选低权限 Worker（mooncell-browser）、systemd 模板、脱敏配置样例与校验清单。
#   - 绝不自动下载或捆绑 Chromium 二进制（由内网离线制品源提供并与本机内核/字体匹配）。
#
# 用法：
#   ./deploy/build-remote-browser.sh              # 默认 linux/amd64
#   ARCH=arm64 ./deploy/build-remote-browser.sh   # 麒麟/UOS linux/arm64
#   ARCH=all ./deploy/build-remote-browser.sh     # 同时构建 amd64 与 arm64
#   VERSION=v0.3.0 ./deploy/build-remote-browser.sh
set -euo pipefail

ARCH="${ARCH:-amd64}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TPL_DIR="$ROOT/deploy/remote-browser"

if [ -z "${VERSION:-}" ]; then
  VERSION="$(cd "$ROOT" && git describe --tags --always 2>/dev/null || echo dev)"
fi

log() { printf '\033[0;36m[build-remote-browser]\033[0m %s\n' "$*"; }
die() { printf '\033[0;31m[build-remote-browser] 错误:\033[0m %s\n' "$*" >&2; exit 1; }

command -v go >/dev/null 2>&1 || die "需要 go 工具链"

sha256_cmd() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$@"
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$@"
  else
    die "缺少 sha256sum 或 shasum 工具"
  fi
}

build_one() {
  local target_arch="$1"
  case "$target_arch" in
    amd64|arm64) ;;
    *) die "不支持的架构: $target_arch（仅支持 amd64 | arm64 | all）" ;;
  esac

  local out="$ROOT/deploy/release/mooncell-browser-${target_arch}"
  log "构建可选远程浏览器包: linux/${target_arch}  版本:${VERSION}"
  rm -rf "$out"
  mkdir -p "$out"

  ( cd "$ROOT/console" && CGO_ENABLED=0 GOOS=linux GOARCH="$target_arch" go build -trimpath \
      -ldflags "-s -w -X main.workerVersion=${VERSION}" \
      -o "$out/mooncell-browser" ./cmd/mooncell-browser )

  cp "$TPL_DIR/mooncell-browser@.service" "$out/"
  cp "$TPL_DIR/sites.toml.example" "$out/"
  cp "$TPL_DIR/worker.toml.example" "$out/"
  cp "$TPL_DIR/console-remote-browser.toml.example" "$out/"
  cp "$TPL_DIR/install-remote-browser.sh" "$out/"
  cp "$TPL_DIR/README.md" "$out/"
  chmod 0755 "$out/mooncell-browser" "$out/install-remote-browser.sh"
  chmod 0644 "$out/mooncell-browser@.service" "$out/sites.toml.example" \
             "$out/worker.toml.example" "$out/console-remote-browser.toml.example" "$out/README.md"

  ( cd "$out" && sha256_cmd \
      mooncell-browser \
      mooncell-browser@.service \
      sites.toml.example \
      worker.toml.example \
      console-remote-browser.toml.example \
      install-remote-browser.sh \
      README.md > SHA256SUMS )

  log "完成: $out"
  cat "$out/SHA256SUMS"
}

if [ "$ARCH" = "all" ]; then
  build_one amd64
  build_one arm64
else
  build_one "$ARCH"
fi
