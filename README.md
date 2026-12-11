# AutoBackup

Windows / Linux 双端单文件备份工具，内置 WebUI。后端用 Go 编写，前端用 Vue 3 + Vite 构建并嵌入可执行文件；配置与任务存 SQLite，无需外部数据库，也不需要 cgo。

## 功能

- **两种备份类型**
  - `full`：每次把源目录打包成一个 zip；按 CPU 核数并行压缩，单文件超过 64 MiB 时改为顺序流式压缩。文件命名、日志格式与清理语义沿用原 `autobackup` 项目。
  - `incremental`：**增量备份逻辑借鉴 Duplicati 的块级去重模型**。文件切块后用 SHA256 去重，数据写入 `dblock`、索引写入 `dindex`、版本清单写入 `dlist`；未变化的文件只登记引用，不重复写入内容。
- **计划与筛选**：每天固定时间或按间隔触发，支持星期过滤；包含/排除正则与目录深度限制；任务默认并发运行，同一任务不会并发。
- **保留与空间回收**：全量按数量清理，增量按版本数/时间清理；compact 回收空卷与浪费空间，并把大量小卷合并成较少的新卷。
- **自愈与对账**：运行前核对上一版本依赖的卷，缺失时自动重新基线；备份盘未挂载时拒绝写入；索引丢失可从卷重建；目标目录中未记录的卷可分析、隔离或删除。
- **恢复**：整版本、指定文件或目录恢复到新路径；覆盖/跳过/重命名策略，路径安全检查与跨系统元数据映射；未注册为任务的备份目录也可直接扫描恢复；可将版本导出为 zip。
- **WebUI**：深色面板、任务向导、实时进度与日志、文件树浏览与恢复、设置、日志检索、系统状态图表、全局通知。默认监听 `0.0.0.0:8234`，可用 `--listen` 修改。
- **运维**：Windows 服务与 systemd unit；控制台日志按级别着色，文件日志保留固定格式；`--data-dir` 可指定数据目录。

## 快速开始

从 [Releases](../../releases) 下载对应平台的可执行文件，或自行构建：

```bash
# 当前平台
go build -trimpath -o bin/autobackup ./cmd/autobackup

# 前端 + Windows/Linux 双端产物（需 Node.js 20+）
scripts/build.sh            # Windows: powershell -File scripts/build.ps1
scripts/build.sh --skip-web # 使用已提交的 web/dist，仅重新编译 Go
```

构建脚本默认产出 Windows/Linux 的 amd64 两个产物。需要全部 7 个架构时用 `--all`，或 `--target=NAME` 只构建其中一个：

```bash
scripts/build.sh --all                  # Windows: powershell -File scripts/build.ps1 -All
scripts/build.sh --target=linux_arm64   # Windows: ... -Target linux_arm64
# 可用目标: win_x64 win_arm64 win_x86 linux_x64 linux_arm64 linux_x86 linux_arm32v7
```

所有目标均由构建脚本统一注入版本信息（`-trimpath -ldflags`：`Version` / `Commit` / `BuildDate`），无需手写 `CGO_ENABLED` / `GOOS` / `GOARCH` 命令；Linux ARMv7 目标由脚本设置 `GOARM=7`。

启动后终端会打印 WebUI 地址，程序不会自动打开浏览器：

```bash
./bin/autobackup_linux_x64 --data-dir=/var/lib/autobackup
# Windows: bin\autobackup_win_x64.exe --data-dir="C:\ProgramData\AutoBackup"
```

打开 `http://127.0.0.1:8234/`，在向导中创建第一个任务。其他参数见 `--help`，安装与服务见 [部署文档](docs/DEPLOYMENT.md)。

运行时目录：

```text
data/    应用库与每任务索引库（可被 --data-dir 覆盖）
logs/    运行日志
```

## 代码结构

```text
cmd/autobackup/   程序入口
internal/         后端实现（配置、调度、备份引擎、恢复、Web 服务、平台抽象等）
web/              前端源码；dist/ 为构建产物，由 go:embed 嵌入
deploy/           systemd unit 与 Windows 服务说明
docs/             规格、进度与部署文档
```

## 文档

- [开发规格与阶段计划](docs/DEVELOPMENT.md)
- [进度清单](docs/PROGRESS.md)
- [安装与服务](docs/DEPLOYMENT.md)

## 当前状态

- 当前版本：`v1.2.0`（开发中 / 待发布，尚未打 tag）。本版为不兼容旧数据的新版：应用库与索引库均为单 v1 schema，旧库不自动升级，需重建数据目录后重新备份。
- 最近发布：`V1.24`（历史发布版本，tag 与产物保留；不属于 `v1.2.0`）。
- P0–P6 已完成；全量测试、竞态检测、Windows/Linux 交叉构建与浏览器验收通过；正式 Linux 发行版的 systemd 部署建议在目标机复验一次。
