# AutoBackup

用 Go 重写的自动备份程序，目标是在 Windows 和 Linux 上提供一个单文件、带 WebUI 的备份工具。

## 两种任务类型

- **full（全量）**：每次运行把整个源目录流式打包成一个 zip。命名、日志、清理逻辑沿用原 Python 项目 `autobackup`。
- **incremental（增量）**：参考 Duplicati 的块级去重模型。文件按固定块大小切块、SHA256 去重，数据写入 `dblock` / `dindex` / `dlist` 三类 zip 卷，本地 SQLite 索引记录版本与块引用。未变化的文件只登记引用，不重复上传内容。

## 核心特性

- 任务级 `full` / `incremental` 两种类型，独立配置。
- 计划任务：每天固定时间（`HH:MM`）或间隔（`Nm` / `Nh` / `Nd`），支持按星期过滤。
- 包含/排除正则、目录深度、自动保留清理（`keep_count` / `keep_versions` / `keep_time`）。
- 增量块级去重：首次全量块、二次零上传、改一文件只上传变化块。
- 完整恢复：全量 zip 或增量版本 → 目标目录；支持整版本/文件/目录范围、覆盖/跳过/重命名、路径安全与跨系统元数据映射；目标步骤支持使用原路径；可将单个版本导出为 zip 写入恢复目录或用浏览器下载；未注册为任务的备份目录也可直接扫描恢复；有备份运行/排队时拒绝恢复。
- 版本删除、浪费空间 compact、从 dlist/dindex/dblock 重建索引库；目标目录中“索引库未记录的卷”可分析、隔离到 `orphan-时间戳/` 或删除，存在可恢复 dlist 时支持“尝试重建 / 仅隔离 / 删除多余的”。
- 增量卷分层存放：dlist 在备份目录根目录，dblock 在 `dblock/`，dindex 在 `dindex/`。
- 删除任务时可选同时删除整个备份目录与索引库；不勾选则两者保留，便于以后恢复。
- WebUI：Duplicati 风格主页（备份/恢复快捷卡片、我的备份）、左侧导航、明暗主题切换、4 步向导、实时进度与日志、恢复向导、设置、YAML 手工导入导出、系统状态页面（CPU/内存/网络/源读取实时曲线）；右下角全局通知面板集中展示警告，新警告自动弹出。
- 控制台日志按级别着色：双击 exe 或直接在终端运行时，TRACE/DEBUG、INFO、WARN、ERROR 使用不同颜色；文件日志保持原格式。
- 单文件：前端构建产物通过 `go:embed` 打包；SQLite 使用纯 Go 驱动，无 cgo。
- 双端：Windows amd64 与 Linux amd64；Windows 服务与 systemd 部署支持。
- 跨系统恢复：Windows 备份可在 Linux 恢复，反之亦然；权限/属性按目标系统尽力映射。

## 当前状态

P0–P6 已完成并打 tag（`phase-0` ~ `phase-6`），发布版本 `V1.23`。最终全量测试、race、Linux/WSL 测试、双端构建与浏览器验收均通过；Windows 服务已在本机管理员 UAC 下完成安装/启动/停止/卸载验收，正式 Linux 发行版的 systemd 部署建议在目标机复验一次。
详细设计与阶段计划见：

- [开发规格与阶段计划](docs/DEVELOPMENT.md)
- [进度清单](docs/PROGRESS.md)
- [部署与使用](docs/DEPLOYMENT.md)

## 构建

前置：Go 1.26+、Node.js 20+（仅构建前端时需要）。

```bash
# 前端 + 双端产物
scripts/build.sh

# 仅使用已提交的 web/dist
scripts/build.sh --skip-web

# 当前平台
go build -trimpath -o bin/autobackup ./cmd/autobackup
```

运行时数据默认放在可执行文件同级：

```text
data/              应用库与每任务索引库（--data-dir 可覆盖）
logs/              运行日志
```

systemd 部署建议 `--data-dir=/var/lib/autobackup`；Windows 服务建议 `C:\ProgramData\AutoBackup`。

## 快速开始

```bash
./bin/autobackup_linux_amd64 --data-dir=/var/lib/autobackup
# Windows: bin\autobackup_windows_amd64.exe --data-dir="C:\ProgramData\AutoBackup"
```

启动后终端会输出 WebUI 访问地址（默认监听所有网卡，端口 8234：本机 `http://127.0.0.1:8234/`，局域网地址会自动识别并显示实际 IP）；程序不会自动打开浏览器，请手动访问。在任务向导中创建第一个备份任务。
服务安装与升级见 [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md)。

## 目录结构

```text
cmd/autobackup/    程序入口
internal/          后端实现（config/scheduler/fsutil/backup/logfile/state/web/...）
web/               前端源码与构建产物（dist 会被 go:embed）
deploy/            systemd unit、Windows 服务说明
docs/              开发、部署与进度文档
reference/         参考项目源码（不提交）
tmp/               临时文件与手工测试数据（不提交）
```
