# 构建前端并交叉编译。默认构建 Windows/Linux x64 两个产物；
# -All 构建全部 7 个目标；-Target NAME 只构建指定目标。
# 用法: powershell -File scripts/build.ps1 [-All] [-Target NAME] [-SkipWeb]
param(
    [switch]$All,
    [string]$Target,
    [switch]$SkipWeb
)

$ErrorActionPreference = "Stop"
Set-Location (Join-Path $PSScriptRoot "..")

# 目标表: Name / Goos / Goarch / Goarm（arm 用 7，其余空字符串）/ Out
# {VER} 在构建时替换为纯版本号（如 v1.2.7），便于区分不同版本产物。
$targets = @(
    @{ Name = "win_x64";      Goos = "windows"; Goarch = "amd64"; Goarm = ""; Out = "autobackup-{VER}_win_x64.exe" }
    @{ Name = "win_arm64";    Goos = "windows"; Goarch = "arm64"; Goarm = ""; Out = "autobackup-{VER}_win_arm64.exe" }
    @{ Name = "win_x86";      Goos = "windows"; Goarch = "386";   Goarm = ""; Out = "autobackup-{VER}_win_x86.exe" }
    @{ Name = "linux_x64";    Goos = "linux";   Goarch = "amd64"; Goarm = ""; Out = "autobackup-{VER}_linux_x64" }
    @{ Name = "linux_arm64";  Goos = "linux";   Goarch = "arm64"; Goarm = ""; Out = "autobackup-{VER}_linux_arm64" }
    @{ Name = "linux_x86";    Goos = "linux";   Goarch = "386";   Goarm = ""; Out = "autobackup-{VER}_linux_x86" }
    @{ Name = "linux_arm32v7"; Goos = "linux";  Goarch = "arm";   Goarm = "7"; Out = "autobackup-{VER}_linux_arm32v7" }
)
$defaultTargets = @("win_x64", "linux_x64")

if ($All -and $Target) { throw "-All 与 -Target 不能同时使用" }

# 选则要构建的目标。
if ($All) {
    $selected = $targets
} elseif ($Target) {
    $selected = @($targets | Where-Object { $_.Name -eq $Target })
    if ($selected.Count -eq 0) { throw "未知目标: $Target（可用: $(($targets.Name) -join ', ')）" }
} else {
    $selected = @($targets | Where-Object { $defaultTargets -contains $_.Name })
}

if (-not $SkipWeb -and (Test-Path "web/package.json")) {
    Write-Host "==> 构建前端"
    Push-Location web
    try {
        # 用户级 npm 配置可能指向不可用代理；项目使用镜像直连，构建时清空代理。
        $env:npm_config_proxy = ""
        $env:npm_config_https_proxy = ""
        npm ci
        if ($LASTEXITCODE -ne 0) { throw "npm ci 失败" }
        npm run build
        if ($LASTEXITCODE -ne 0) { throw "npm run build 失败" }
    }
    finally {
        Pop-Location
    }
}

$version = (git describe --tags --always --dirty 2>$null)
if (-not $version) { $version = "dev" }
# 产物文件名用的纯版本号：取最近的 tag，去掉 -dirty/-N-gSHA 后缀。
$verTag = (git describe --tags --abbrev=0 2>$null)
if ($verTag) { $fileVer = $verTag }
else { $fileVer = $version -replace '-dirty$','' -replace '-[0-9]+-g[0-9a-f]+$','' }
$commit = (git rev-parse --short HEAD 2>$null)
if (-not $commit) { $commit = "none" }
$buildDate = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")

$ldflags = "-s -w -X autobackup/internal/version.Version=$version " +
           "-X autobackup/internal/version.Commit=$commit " +
           "-X autobackup/internal/version.BuildDate=$buildDate"

New-Item -ItemType Directory -Force -Path bin | Out-Null

$env:CGO_ENABLED = "0"
$built = @()
foreach ($t in $selected) {
    $out = $t.Out -replace '\{VER\}', $fileVer
    $suffix = if ($t.Goarm) { ", GOARM=$($t.Goarm)" } else { "" }
    Write-Host "==> $($t.Name) ($($t.Goos)/$($t.Goarch)$suffix) -> $out"
    $env:GOOS = $t.Goos
    $env:GOARCH = $t.Goarch
    if ($t.Goarm) { $env:GOARM = $t.Goarm } else { Remove-Item Env:GOARM -ErrorAction SilentlyContinue }
    go build -trimpath -ldflags $ldflags -o "bin/$out" ./cmd/autobackup
    if ($LASTEXITCODE -ne 0) { throw "$($t.Name) 构建失败" }
    $built += "bin/$out"
}

Write-Host "==> 完成:"
$built | ForEach-Object { Write-Host "  $_" }
