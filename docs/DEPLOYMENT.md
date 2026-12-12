# AutoBackup 部署与使用

本文面向最终部署：Windows 与 Linux 的单文件运行、Windows 服务、systemd 与故障排查。
开发规格见 [DEVELOPMENT.md](DEVELOPMENT.md)，进度见 [PROGRESS.md](PROGRESS.md)。

## 1. 产物与运行要求

| 平台 | 产物 | 说明 |
|---|---|---|
| Windows x64 | `bin/autobackup-v1.2.7_win_x64.exe` | 单文件，无额外 DLL |
| Linux x64 | `bin/autobackup-v1.2.7_linux_x64` | 静态链接（CGO_ENABLED=0），无系统依赖 |

产物命名格式为 `autobackup-v{版本}_{平台}`，版本号取构建时的 git tag/commit，平台为 `win_x64`/`win_arm64`/`win_x86`/`linux_x64`/`linux_arm64`/`linux_x86`/`linux_arm32v7`；上表以 v1.2.7 为例。

- 数据目录默认是可执行文件同级目录；生产环境建议用 `--data-dir` 指定独立目录。
- 数据目录包含：`backupd.db`（任务/设置/运行历史）、`index/`（增量索引库）、`locks/`、`logs/`、`backupd.lock`（单实例锁）。
- 备份目标目录保存全量 zip 或增量的 `dblock`/`dindex`/`dlist` 卷；增量任务另需数据目录下的 `index/{taskid}.db`。
- 默认监听 `0.0.0.0:8234`：局域网可用 `http://<主机IP>:8234/`，本机可用 `http://127.0.0.1:8234/`。
- 没有独立配置文件：任务与设置存 SQLite。`--listen` 可临时覆盖监听地址/端口；WebUI 设置页也可修改 `web.host` / `web.port`，重启后生效。
- v1 没有登录认证。默认监听所有网卡，只在本机使用时建议 `--listen=127.0.0.1:8234`，或只允许可信来源访问防火墙端口。

```bash
# 使用默认 0.0.0.0:8234
./autobackup-v1.2.7_linux_x64 --data-dir=/var/lib/autobackup
# 仅本机
./autobackup-v1.2.7_linux_x64 --data-dir=/var/lib/autobackup --listen=127.0.0.1:8234
# 自定义端口
./autobackup-v1.2.7_linux_x64 --data-dir=/var/lib/autobackup --listen=0.0.0.0:9000

autobackup-v1.2.7_win_x64.exe --data-dir=C:\ProgramData\AutoBackup
autobackup-v1.2.7_win_x64.exe --data-dir=C:\ProgramData\AutoBackup --listen=127.0.0.1:8234
```

`--version` 输出版本、提交、构建时间与平台。

## 2. Windows 部署

### 2.1 命令行运行

1. 解压/复制 `autobackup-v1.2.7_win_x64.exe` 到目标目录（如 `C:\Program Files\AutoBackup\`）。
2. 创建数据目录（如 `C:\ProgramData\AutoBackup\`），确保运行账户可读写。
3. 运行：

```powershell
.\autobackup-v1.2.7_win_x64.exe --data-dir="C:\ProgramData\AutoBackup"
```

4. 启动日志会输出访问地址（本机 `http://127.0.0.1:8234/`；局域网地址会自动识别并显示实际 IP）；程序不会自动打开浏览器，请手动访问。

### 2.2 安装为 Windows 服务

管理员 PowerShell：

```powershell
.\scripts\install-service.ps1 -ExePath "C:\Program Files\AutoBackup\autobackup-v1.2.7_win_x64.exe" -DataDir "C:\ProgramData\AutoBackup"
Get-Service AutoBackup
Start-Service AutoBackup
```

- 服务名固定为 `AutoBackup`（与程序内 `svc.Run` 名称一致）；显示名可在脚本参数中修改，但服务名不要改。
- 服务以 LocalSystem 运行；如需专用账户，在 `services.msc` 中修改登录账户，并给数据目录/备份目标授予读写权限。
- 停止/重启：

```powershell
Stop-Service AutoBackup
Restart-Service AutoBackup
```

停止时 SCM 发送 Stop，程序取消运行中的任务、关闭 WebUI 并释放单实例锁（最长等待 30 秒）。

卸载：

```powershell
.\scripts\uninstall-service.ps1
```

卸载不会删除数据目录与备份文件。服务运行中直接删除会由 SCM 延迟执行，建议先 `Stop-Service`。

更细的排查与账户/权限说明见 [deploy/windows-service.md](../deploy/windows-service.md)。

## 3. Linux 部署（systemd）

### 3.1 创建用户与目录

```bash
sudo useradd --system --home /var/lib/autobackup --shell /usr/sbin/nologin autobackup
sudo install -d -m 0750 -o autobackup -g autobackup /var/lib/autobackup
sudo install -m 0755 autobackup-v1.2.7_linux_x64 /usr/local/bin/autobackup
```

备份目标目录必须对 `autobackup` 用户可写；如果目标在外部磁盘，请先挂载并设置权限。

### 3.2 安装 unit

```bash
sudo install -m 0644 deploy/autobackup.service /etc/systemd/system/autobackup.service
sudo systemctl daemon-reload
sudo systemctl enable --now autobackup
systemctl status autobackup
journalctl -u autobackup -f
```

unit 默认：

- `ExecStart=/usr/local/bin/autobackup --data-dir=/var/lib/autobackup`
- 用户/组 `autobackup`
- `Restart=on-failure`，`TimeoutStopSec=30`
- 停止时 systemd 发送 SIGTERM；程序已捕获 SIGTERM/SIGINT，会优雅退出。

完整步骤与权限说明见 [deploy/install-linux.md](../deploy/install-linux.md)。

### 3.3 卸载

```bash
sudo systemctl disable --now autobackup
sudo rm /etc/systemd/system/autobackup.service
sudo systemctl daemon-reload
```

按需删除 `/usr/local/bin/autobackup` 与 `/var/lib/autobackup`（后者包含任务配置与索引，请先确认）。

## 4. WebUI 使用

| 页面 | 用途 |
|---|---|
| 主页 | 备份/恢复快捷卡片、我的备份列表、运行/取消、进度；右下角全局通知 |
| 新建/编辑 | 4 步向导：常规、数据源、目标、计划与选项 |
| 恢复 | 选择任务 → 版本 → 整版本或文件树 → 目标目录/冲突策略 → 执行与进度；目标步骤支持“使用原路径”与导出单版本 zip |
| 系统状态 | 运行中任务、任务队列、CPU/内存/网络/源读取实时曲线、服务器运行时信息 |
| 日志 | 实时日志、任务/级别筛选、暂停滚动 |
| 设置 | Web/日志、YAML 导入导出 |

- 任务配置只存 SQLite；YAML 仅用于手工导出/导入，不会作为运行时第二真源。
- 增量任务按版本保留（`keep_versions` / `keep_time`）；全量任务按份数保留（`keep_count`）。
- 恢复目标目录不能与任务备份目标相同；覆盖/跳过/重命名策略只作用于恢复目标内已存在文件。
- 删除任务不会删除已生成的备份文件。

## 5. 数据布局与故障排查

```text
{data-dir}/
  backupd.db              任务、设置、运行历史
  backupd.lock            单实例锁
  index/{taskid}.db       增量索引
  locks/{taskid}.lock     任务运行锁
  logs/YYYY.M.D_HHMM.log  运行日志

{target}/
  {taskid}_{时间}.zip                全量
  {taskid}_b{hex}.dblock.zip         增量数据卷
  {taskid}_i{hex}.dindex.zip         增量索引卷
  {taskid}_{时间}.dlist.zip          增量版本清单
```

应用库与索引库均为单 v1 schema；不兼容旧版本数据，旧库不自动升级，需重建数据目录并重新备份。

常见问题：

- **启动提示“已被另一个实例使用”**：同一数据目录已有进程运行；确认旧进程退出或换 `--data-dir`。
- **端口被占用**：`--listen` 换端口，或在设置页修改 `web.port` 后重启；默认端口为 `8234`。
- **Windows 服务启动失败 1053**：确认二进制是接入服务支持后的版本，且服务名 `AutoBackup`；查看 Windows 事件查看器与数据目录日志。
- **Linux 备份目标不可写**：检查挂载点、`autobackup` 用户权限与 systemd 的 `ReadWritePaths`（若启用了 `ProtectSystem`）。
- **日志为空/权限错误**：数据目录必须可写；日志文件按启动分钟创建。
- **索引库损坏/丢失**：保留卷文件，P4 提供重建库函数（当前未暴露 WebUI/CLI，需开发者工具调用）；不要在卷目录手工改文件名。
- **npm 构建失败**：本机 npm 全局代理可能不可用；`scripts/build.sh` 已清空 npm 代理，手动构建可在 `web/` 使用 `npm_config_proxy= npm_config_https_proxy= npm ci`。

## 6. 构建与发布

```bash
scripts/build.sh                 # 前端 + Windows/Linux 产物（bin/）
scripts/build.sh --skip-web      # 使用已提交的 web/dist
scripts/build.ps1 -SkipWeb       # PowerShell 等价
```

版本信息由 git tag/commit 通过 `-ldflags -X autobackup/internal/version.*` 注入；发布前建议打 tag（如 `V1.13`）再构建。

发布前检查：

```bash
gofmt -l . && go vet ./... && go test -race ./...
GOOS=windows GOARCH=amd64 go build ./...
GOOS=linux   GOARCH=amd64 go build ./...
```

发布产物为 `bin/autobackup-v1.2.7_win_x64.exe` 与 `bin/autobackup-v1.2.7_linux_x64`，附 `deploy/` 下的 unit 与安装说明。
