# AutoBackup

用 Go 重写的自动备份程序，目标是在 Windows 上提供一个单 exe、带 WebUI 的备份工具。

## 两种任务类型

- **full（全量）**：每次运行把整个源目录流式打包成一个 zip。命名、日志、清理逻辑沿用原 Python 项目 `autobackup`。
- **incremental（增量）**：参考 Duplicati 的块级去重模型。文件按固定块大小切块、SHA256 去重，数据写入 `dblock` / `dindex` / `dlist` 三类 zip 卷，本地 SQLite 索引记录版本与块引用。未变化的文件只登记引用，不重复上传内容。

## 核心特性

- 任务级 `full` / `incremental` 两种类型，独立配置。
- 计划任务：每天固定时间（`HH:MM`）或间隔（`Nm` / `Nh` / `Nd`），支持按星期过滤。
- 包含/排除正则、目录深度、自动保留清理。
- WebUI：任务列表、5 步编辑向导、实时进度、日志、版本浏览、完整恢复。
- 单 exe：前端构建产物通过 `go:embed` 打包，运行时只需要 exe。
- SQLite 存配置与索引（`modernc.org/sqlite`，纯 Go、无 cgo）。

## 当前状态

项目处于 **P0 阶段（地基）**。设计与阶段计划见：

- [开发规格与阶段计划](docs/DEVELOPMENT.md)
- [进度清单](docs/PROGRESS.md)
- [AI 开发代理工作手册](AGENTS.md)

## 构建

前置：Go 1.25+、Node.js 20+（仅构建前端时需要）。

```bash
# 前端
cd web
npm ci
npm run build

# 后端（产物在 bin/）
go build -trimpath -o bin/autobackup.exe ./cmd/autobackup
```

运行时数据默认放在 exe 同级：

```text
data/              应用库与每任务索引库
logs/              运行日志
```

可用 `--data-dir` 覆盖。

## 目录结构

```text
cmd/autobackup/    程序入口
internal/          后端实现
web/               前端源码与构建产物（dist 会被 go:embed）
docs/              开发文档
reference/         参考项目源码（不提交）
tmp/               临时文件与手工测试数据（不提交）
```
