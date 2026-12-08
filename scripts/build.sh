#!/usr/bin/env bash
# 构建前端并交叉编译 Windows/Linux amd64 两个产物。
# 用法: scripts/build.sh [--skip-web]
set -euo pipefail

cd "$(dirname "$0")/.."

skip_web=0
if [ "${1:-}" = "--skip-web" ] || [ "${SKIP_WEB:-0}" = "1" ]; then
  skip_web=1
fi

if [ "$skip_web" -eq 0 ] && [ -f web/package.json ]; then
  echo "==> 构建前端"
  (
    cd web
    # 用户级 npm 配置可能指向不可用代理；项目使用镜像直连，构建时清空代理。
    npm_config_proxy= npm_config_https_proxy= npm ci
    npm_config_proxy= npm_config_https_proxy= npm run build
  )
fi

version="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
commit="$(git rev-parse --short HEAD 2>/dev/null || echo none)"
build_date="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
ldflags="-s -w \
  -X autobackup/internal/version.Version=${version} \
  -X autobackup/internal/version.Commit=${commit} \
  -X autobackup/internal/version.BuildDate=${build_date}"

mkdir -p bin

echo "==> Windows amd64"
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$ldflags" \
  -o bin/autobackup_windows_amd64.exe ./cmd/autobackup

echo "==> Linux amd64"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$ldflags" \
  -o bin/autobackup_linux_amd64 ./cmd/autobackup

echo "==> 完成: bin/autobackup_windows_amd64.exe, bin/autobackup_linux_amd64"
