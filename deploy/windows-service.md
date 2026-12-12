# Windows 服务安装说明

AutoBackup 可以注册为 Windows 服务，由服务控制管理器（SCM）开机自启。
默认配置：

| 项 | 值 |
|---|---|
| 服务名 | `AutoBackup` |
| 显示名 | `AutoBackup` |
| 启动类型 | 自动 |
| 运行账户 | `LocalSystem`（`NT AUTHORITY\SYSTEM`） |
| 数据目录 | 安装时通过 `--data-dir` 指定，推荐 `C:\ProgramData\AutoBackup` |
| 可执行文件 | `autobackup-v1.2.7_win_x64.exe`（格式 `autobackup-v{版本}_{平台}.exe`） |

安装、卸载和启动/停止服务都需要管理员权限。程序本身不会自动提权。

## 1. 准备目录

以管理员身份打开 PowerShell：

```powershell
$exe  = "C:\Program Files\AutoBackup\autobackup-v1.2.7_win_x64.exe"
$data = "C:\ProgramData\AutoBackup"

New-Item -ItemType Directory -Force -Path (Split-Path -Parent $exe) | Out-Null
New-Item -ItemType Directory -Force -Path $data | Out-Null
Copy-Item .\autobackup-v1.2.7_win_x64.exe $exe -Force
```

`--data-dir` 必须写入服务命令行，否则服务会使用“可执行文件同级目录”作为
数据目录（即 `C:\Program Files\AutoBackup`），该位置对服务写入不友好。

## 2. 安装服务

### 方式 A：辅助脚本（推荐）

脚本使用 `sc.exe create`，并已处理含空格路径的引号问题：

```powershell
.\scripts\install-service.ps1 -Name AutoBackup -ExePath $exe -DataDir $data
```

脚本会检查管理员权限、确认可执行文件存在、创建数据目录、注册自动启动服务、
设置描述并启动服务。服务已存在时会报错并提示先卸载。

### 方式 B：PowerShell 手动安装

```powershell
New-Service -Name "AutoBackup" `
  -BinaryPathName ('"{0}" --data-dir="{1}"' -f $exe, $data) `
  -DisplayName "AutoBackup" `
  -Description "AutoBackup 自动备份服务" `
  -StartupType Automatic

Start-Service -Name "AutoBackup"
```

`New-Service` 的 `-BinaryPathName` 会原样传给 SCM，因此可执行文件路径必须用
双引号包住，`--data-dir=...` 跟在后面。

### 等价的 sc.exe 命令

必须在**管理员 cmd.exe**（不是 PowerShell）中执行，`\"` 用于保留内层引号：

```bat
sc.exe create AutoBackup binPath= "\"C:\Program Files\AutoBackup\autobackup-v1.2.7_win_x64.exe\" --data-dir=\"C:\ProgramData\AutoBackup\"" start= auto DisplayName= "AutoBackup"
sc.exe description AutoBackup "AutoBackup 自动备份服务"
sc.exe start AutoBackup
```

注意 `binPath=`、`start=`、`DisplayName=` 等号后必须有空格，这是 `sc.exe`
的语法要求。

## 3. 验证

```powershell
Get-Service -Name AutoBackup
sc.exe qc AutoBackup
sc.exe queryex AutoBackup
```

`sc.exe qc` 的 `BINARY_PATH_NAME` 应类似：

```text
"C:\Program Files\AutoBackup\autobackup-v1.2.7_win_x64.exe" --data-dir="C:\ProgramData\AutoBackup"
```

启动后打开 WebUI（默认监听所有网卡，端口 8234）：

```text
http://<主机IP>:8234/
http://127.0.0.1:8234/   # 本机
```

需要自定义端口时，在 WebUI 设置中修改 `web.port` 后重启，或在服务命令行追加
`--listen=0.0.0.0:9000`（修改后需重新安装或 `sc.exe config`）。
v1 没有内置 HTTPS 与认证，请自行控制防火墙与网络边界。

## 4. 运行账户与权限

默认使用 `LocalSystem`，对本机文件有很高权限，通常无需额外配置。需要注意：

- 备份源必须对运行账户可读。其他用户配置文件、加密目录、网络共享可能不可读。
- 备份目标必须对运行账户可写。
- `LocalSystem` 访问网络共享时使用计算机账户（`DOMAIN\COMPUTER$`），需要在
  共享端授权；否则请改用域账户。

改用专用账户（推荐在 `services.msc` 中操作，避免命令行口令泄露）：

1. `Win+R` 输入 `services.msc`，找到 `AutoBackup`；
2. 属性 → “登录”选项卡 → “此账户”，填写账户与密码；
3. 给数据目录和备份目标授予该账户“修改”权限，例如：

```powershell
icacls "C:\ProgramData\AutoBackup" /grant "DOMAIN\svc-autobackup:(OI)(CI)M"
```

如果希望收紧数据目录权限（仅 SYSTEM 与 Administrators）：

```powershell
icacls "C:\ProgramData\AutoBackup" /inheritance:r `
  /grant "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F"
```

使用专用账户时，再为上一条命令追加该账户的 `(OI)(CI)M` 授权。

## 5. 日志与排障

服务没有控制台，`stdout`/`stderr` 不可见。主要日志在数据目录：

```text
C:\ProgramData\AutoBackup\logs\YYYY.M.D_HHMM.log
```

内容格式为 `[HH:MM:SS] [LEVEL] msg`。SCM 层面的启动/停止事件在事件查看器
“Windows 日志 → 系统”，来源为 `Service Control Manager`：

```powershell
Get-WinEvent -FilterHashtable @{LogName='System'; ProviderName='Service Control Manager'} -MaxEvents 20
```

常见错误：

| 现象 | 原因与处理 |
|---|---|
| 错误 5：拒绝访问 | 未以管理员身份运行安装/卸载命令 |
| 错误 1073：服务已存在 | 先执行卸载，或换一个服务名 |
| 错误 1053：服务未及时响应 | 手动运行 `& $exe --data-dir=$data` 查看错误；检查数据目录权限、端口占用、杀毒软件拦截 |
| 错误 1067：进程意外终止 | 查看数据目录日志与事件查看器；多为路径/权限/数据库损坏 |
| 服务启动但 WebUI 打不开 | 默认监听 `0.0.0.0:8234`；确认防火墙放行端口，或检查 `web.host`/`--listen` 是否被改为仅本机 |
| 提示数据目录已被另一个实例使用 | 服务与手工启动的进程同时运行；先停止其中一个（单实例锁 `backupd.lock`） |
| 备份任务报拒绝访问 | 运行账户对源目录无读权限，或目标目录不可写 |

修改服务命令行（例如调整数据目录）后需要重启服务。先以管理员身份打开
cmd.exe：

```bat
sc.exe config AutoBackup binPath= "\"C:\Program Files\AutoBackup\autobackup-v1.2.7_win_x64.exe\" --data-dir=\"D:\AutoBackupData\""
```

再在 PowerShell 中重启：

```powershell
Restart-Service -Name AutoBackup
```

## 6. 停止、重启与卸载

```powershell
Stop-Service -Name AutoBackup
Start-Service -Name AutoBackup
Restart-Service -Name AutoBackup
```

卸载（推荐脚本）：

```powershell
.\scripts\uninstall-service.ps1 -Name AutoBackup
```

手动卸载：

```powershell
Stop-Service -Name AutoBackup -Force
sc.exe delete AutoBackup
```

`sc.exe delete` 只是标记删除；若服务仍在运行，SCM 会等它停止后才真正删除。
数据目录不会自动删除，确认不再需要后手动清理：

```powershell
Remove-Item -Recurse -Force "C:\ProgramData\AutoBackup"
```

## 7. 开发说明

`internal/service` 包提供同一套 Go API：`IsWindowsService`、`Run`、`Install`、
`Uninstall`。其中 `Install` 使用 `svc/mgr.CreateService`，自动启动并写入
`--data-dir` 参数；安装仍需管理员权限，不会自动提权。当前发布流程以
`sc.exe`/辅助脚本为准，后续 CLI 子命令可直接复用该包。
