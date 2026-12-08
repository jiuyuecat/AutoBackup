# 构建前端并交叉编译 Windows/Linux amd64 两个产物。
# 用法: powershell -File scripts/build.ps1 [-SkipWeb]
param(
    [switch]$SkipWeb
)

$ErrorActionPreference = "Stop"
Set-Location (Join-Path $PSScriptRoot "..")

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
$commit = (git rev-parse --short HEAD 2>$null)
if (-not $commit) { $commit = "none" }
$buildDate = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")

$ldflags = "-s -w -X autobackup/internal/version.Version=$version " +
           "-X autobackup/internal/version.Commit=$commit " +
           "-X autobackup/internal/version.BuildDate=$buildDate"

New-Item -ItemType Directory -Force -Path bin | Out-Null

$env:CGO_ENABLED = "0"

Write-Host "==> Windows amd64"
$env:GOOS = "windows"; $env:GOARCH = "amd64"
go build -trimpath -ldflags $ldflags -o bin/autobackup_windows_amd64.exe ./cmd/autobackup
if ($LASTEXITCODE -ne 0) { throw "Windows 构建失败" }

Write-Host "==> Linux amd64"
$env:GOOS = "linux"; $env:GOARCH = "amd64"
go build -trimpath -ldflags $ldflags -o bin/autobackup_linux_amd64 ./cmd/autobackup
if ($LASTEXITCODE -ne 0) { throw "Linux 构建失败" }

Write-Host "==> 完成: bin/autobackup_windows_amd64.exe, bin/autobackup_linux_amd64"
