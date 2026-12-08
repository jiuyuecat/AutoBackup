#Requires -RunAsAdministrator
<#
.SYNOPSIS
    卸载 AutoBackup Windows 服务。

.DESCRIPTION
    停止服务并通过 sc.exe delete 删除。数据目录与日志不会自动删除。
    需要管理员权限；脚本不会自动提权。

.PARAMETER Name
    服务名，默认 AutoBackup。

.EXAMPLE
    .\uninstall-service.ps1 -Name AutoBackup
#>
[CmdletBinding()]
param(
    [string]$Name = "AutoBackup"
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

$svc = Get-Service -Name $Name -ErrorAction SilentlyContinue
if (-not $svc) {
    throw "服务 $Name 不存在。"
}

if ($svc.Status -ne "Stopped") {
    Write-Host "正在停止服务 $Name ..."
    Stop-Service -Name $Name -Force
    $svc.WaitForStatus("Stopped", [TimeSpan]::FromSeconds(30))
}

# Start-Process 单个字符串参数原样传递，避免服务名中的空格被拆分。
$proc = Start-Process -FilePath "sc.exe" -ArgumentList ('delete "{0}"' -f $Name) -Wait -PassThru -NoNewWindow
if ($proc.ExitCode -ne 0) {
    throw "sc.exe delete 失败（退出码 $($proc.ExitCode)）。"
}

Write-Host "服务 $Name 已删除。"
Write-Host "数据目录与日志未删除，如不再需要请手动清理。"
