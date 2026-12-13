#!/usr/bin/env bash
# 构建前端并交叉编译。默认构建 Windows/Linux x64 两个产物；
# --all 构建全部 7 个目标；--target=NAME 只构建指定目标。
# 发布产物只保留 gz 压缩包：构建后立即压缩并删除未压缩文件，
# 最后在 bin/checksums.txt 写入全部 gz 的 SHA256（供自动更新校验）。
# 用法: scripts/build.sh [--all] [--target=NAME] [--skip-web]
set -euo pipefail

cd "$(dirname "$0")/.."

# 目标表: 名称|GOOS|GOARCH|GOARM|产物文件名（GOARM 仅 arm 需要，其余留空）
# 产物名固定不带版本号，便于双击启动与原地覆盖更新；版本信息由 ldflags 注入。
TARGETS=(
  "win_x64|windows|amd64||autobackup_win_x64.exe"
  "win_arm64|windows|arm64||autobackup_win_arm64.exe"
  "win_x86|windows|386||autobackup_win_x86.exe"
  "linux_x64|linux|amd64||autobackup_linux_x64"
  "linux_arm64|linux|arm64||autobackup_linux_arm64"
  "linux_x86|linux|386||autobackup_linux_x86"
  "linux_arm32v7|linux|arm|7|autobackup_linux_arm32v7"
)
DEFAULT_TARGETS=(win_x64 linux_x64)

usage() {
  cat <<'EOF'
用法: scripts/build.sh [选项]
  （无参数）      构建默认的 Windows/Linux x64 两个产物
  --all           构建全部 7 个产物
  --target=NAME   只构建指定目标（见下方名称列表）
  --skip-web      跳过前端构建，使用已提交的 web/dist
  -h, --help      显示本帮助

可用目标: win_x64 win_arm64 win_x86 linux_x64 linux_arm64 linux_x86 linux_arm32v7
EOF
}

all=0
skip_web=0
want_target=""
for arg in "$@"; do
  case "$arg" in
    --all) all=1 ;;
    --skip-web) skip_web=1 ;;
    --target=*) want_target="${arg#--target=}" ;;
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数: $arg" >&2; usage >&2; exit 1 ;;
  esac
done
if [ "${SKIP_WEB:-0}" = "1" ]; then
  skip_web=1
fi
if [ "$all" -eq 1 ] && [ -n "$want_target" ]; then
  echo "--all 与 --target 不能同时使用" >&2
  exit 1
fi

# 按名称查找目标规格；找不到返回 1。
find_target() {
  local want="$1" spec
  for spec in "${TARGETS[@]}"; do
    if [ "${spec%%|*}" = "$want" ]; then
      printf '%s' "$spec"
      return 0
    fi
  done
  return 1
}

# 选择要构建的目标规格列表。
selected_specs=()
if [ "$all" -eq 1 ]; then
  selected_specs=("${TARGETS[@]}")
elif [ -n "$want_target" ]; then
  spec="$(find_target "$want_target")" || {
    echo "未知目标: $want_target" >&2
    usage >&2
    exit 1
  }
  selected_specs=("$spec")
else
  for name in "${DEFAULT_TARGETS[@]}"; do
    selected_specs+=("$(find_target "$name")")
  done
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

# 构建一个目标: 名称|GOOS|GOARCH|GOARM|产物
build_target() {
  local name="$1" goos="$2" goarch="$3" goarm="$4" out="$5"
  echo "==> ${name} (${goos}/${goarch}${goarm:+, GOARM=${goarm}}) -> ${out}"
  if [ -n "$goarm" ]; then
    CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" GOARM="$goarm" \
      go build -trimpath -ldflags "$ldflags" -o "bin/$out" ./cmd/autobackup
  else
    CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
      go build -trimpath -ldflags "$ldflags" -o "bin/$out" ./cmd/autobackup
  fi
}

# 发布产物只保留 gz 压缩包（Gitee 对 >10MB 单文件有限制）。
# -n 去掉头部原始文件名与时间戳，保证同样输入产生同样字节。
gzip_target() {
  local out="$1"
  echo "==> gzip -> ${out}.gz"
  gzip -9 -n -c "bin/$out" > "bin/${out}.gz"
  rm -f "bin/$out"
}

built=()
for spec in "${selected_specs[@]}"; do
  IFS='|' read -r name goos goarch goarm out <<< "$spec"
  build_target "$name" "$goos" "$goarch" "$goarm" "$out"
  gzip_target "$out"
  built+=("bin/${out}.gz")
done

# 校验和覆盖 bin 下全部 gz，使 checksums.txt 始终与发布目录内容一致：
# 任何已发布的 gz 都能被自动更新端查到哈希，且 sha256sum -c 不会报缺文件。
: > bin/checksums.txt
for f in bin/*.gz; do
  [ -e "$f" ] || continue
  hash="$(sha256sum "$f" | awk '{print $1}')"
  printf '%s  %s\n' "$hash" "${f#bin/}" >> bin/checksums.txt
done

echo "==> 完成:"
printf '  %s\n' "${built[@]}" "bin/checksums.txt"
