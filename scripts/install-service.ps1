#Requires -RunAsAdministrator
<#
.SYNOPSIS
    安装 AutoBackup Windows 服务。

.DESCRIPTION
    使用 sc.exe create 注册自动启动的服务，并通过 --data-dir 指定数据目录。
    需要管理员权限；脚本不会自动提权。服务已存在时直接报错。

.PARAMETER Name
    服务名，默认 AutoBackup。

.PARAMETER DisplayName
    服务显示名，默认 AutoBackup。

.PARAMETER ExePath
    autobackup-v1.2.7_win_x64.exe 的路径（命名格式 autobackup-v{版本}_{平台}.exe）。

.PARAMETER DataDir
    数据目录。省略时使用可执行文件所在目录。

.EXAMPLE
    .\install-service.ps1 -ExePath "C:\Program Files\AutoBackup\autobackup-v1.2.7_win_x64.exe" -DataDir "C:\ProgramData\AutoBackup"
#>
[CmdletBinding()]
param(
    [string]$Name = "AutoBackup",
    [string]$DisplayName = "AutoBackup",
    [Parameter(Mandatory = $true)]
    [string]$ExePath,
    [string]$DataDir = ""
)

$ErrorActionPreference = "Stop"

function Assert-Administrator {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = New-Object Security.Principal.WindowsPrincipal($identity)
    if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        throw "需要管理员权限：请以管理员身份运行 PowerShell。"
    }
}

Assert-Administrator

# 解析绝对路径：SCM 启动进程时工作目录不是脚本目录。
$exe = [System.IO.Path]::GetFullPath($ExePath)
if (-not (Test-Path -LiteralPath $exe -PathType Leaf)) {
    throw "可执行文件不存在: $exe"
}

if ([string]::IsNullOrWhiteSpace($DataDir)) {
    $DataDir = Split-Path -Parent $exe
}
$data = [System.IO.Path]::GetFullPath($DataDir)
if (-not (Test-Path -LiteralPath $data -PathType Container)) {
    New-Item -ItemType Directory -Force -Path $data | Out-Null
}

if (Get-Service -Name $Name -ErrorAction SilentlyContinue) {
    throw "服务 $Name 已存在。请先运行 uninstall-service.ps1。"
}

# SCM 的服务命令行必须保留 exe 路径两侧的引号，否则含空格的路径会被拆分。
$binPath = '"{0}" --data-dir="{1}"' -f $exe, $data
# sc.exe 用 \" 表示 binPath 值内部的双引号。
$escapedBinPath = $binPath -replace '"', '\"'
$scArgs = 'create "{0}" binPath= "{1}" start= auto DisplayName= "{2}"' -f $Name, $escapedBinPath, $DisplayName

# Start-Process 接收单个字符串时原样传给命令行，避免 PowerShell 拆分引号。
$proc = Start-Process -FilePath "sc.exe" -ArgumentList $scArgs -Wait -PassThru -NoNewWindow
if ($proc.ExitCode -ne 0) {
    throw "sc.exe create 失败（退出码 $($proc.ExitCode)）。请检查服务名是否已存在以及是否具有管理员权限。"
}

# 描述设置失败不影响服务创建，只提示。
& sc.exe description $Name "AutoBackup 自动备份服务" | Out-Null
if ($LASTEXITCODE -ne 0) {
    Write-Warning "设置服务描述失败（退出码 $LASTEXITCODE），服务已创建。"
}

try {
    Start-Service -Name $Name
}
catch {
    throw "服务已安装但启动失败：$($_.Exception.Message)。请查看 $data\logs 与事件查看器，修正后运行 Start-Service $Name。"
}

Write-Host "服务 $Name 已安装并启动。"
Write-Host "  可执行文件: $exe"
Write-Host "  数据目录:   $data"
Write-Host "  日志目录:   $(Join-Path $data 'logs')"
Write-Host "查看状态: Get-Service $Name"
