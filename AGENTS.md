# AutoBackup 开发代理工作手册

> 本文件是本项目所有 AI 开发会话的最高优先级工作说明。每次开始工作，先读本文件、`docs/DEVELOPMENT.md`、`docs/PROGRESS.md`，再动手。

## 1. 项目使命

用 Go 重写自动备份程序 `AutoBackup`，交付一个 Windows 与 Linux 双端、单文件、带 WebUI 的备份工具。

- `full` 任务：完整 zip 备份，行为 1:1 对齐 `reference/autobackup`。
- `incremental` 任务：Duplicati 风格块级去重，`dblock`/`dindex`/`dlist` 三类 zip 卷 + 每任务 SQLite 索引。
- WebUI 的操作流程参考 Duplicati（任务列表、5 步向导、进度、恢复），视觉沿用原项目的深色面板。

规格细节以 `docs/DEVELOPMENT.md` 为唯一来源。

## 2. 已锁定决策

以下决策已由用户确认，不得擅自更改。需要变更时，先向用户说明理由和影响，得到确认后先改 `docs/DEVELOPMENT.md`，再改代码。

| # | 决策 |
|---|---|
| 1 | 增量采用**块级去重**（`dblock`/`dindex`/`dlist` + 本地索引库），不做文件级增量链 |
| 2 | 第一版 WebUI 提供**完整恢复**（版本 → 文件树 → 目标目录） |
| 3 | 任务配置**只存 SQLite**；不读取 `config.yaml`，不做 YAML 自动导入/迁移；YAML 仅作手工导入/导出 |
| 4 | `full` 与 `incremental` 是**独立任务类型**，由 `task.type` 区分 |
| 5 | 全量任务保留原命名 `{taskid}_{YYYYMMDD_HHMMSS}.zip`、`.tmp` 原子改名、`keep_count` 按 mtime 清理 |
| 6 | 日志保留原格式：`logs/YYYY.M.D_HHMM.log`，正文 `[HH:MM:SS] [LEVEL] msg`，文件头/尾格式不变 |
| 7 | v1 只备份本地磁盘；不做加密、远端后端、VSS、USN journal |
| 8 | 使用 `modernc.org/sqlite`，全项目禁止 cgo |
| 9 | 双端支持 Windows amd64 与 Linux amd64；纯 Go 交叉编译，产物为两个可执行文件 |
| 10 | 跨系统恢复双向尽力支持：权限/属性按目标系统映射，非法文件名/大小写冲突跳过并汇总报告 |
| 11 | Linux 保存 mode + uid/gid；root 运行时恢复属主与权限，非 root 只恢复 mode 并告警 |

## 3. 角色与分工

### 主代理

- 负责：架构与接口设计、任务拆解、依赖排序、子代理简报、代码审查、集成、质量门禁、Git、文档、向用户汇报。
- 不负责：可由子代理完成的大块实现。主代理只写关键接口、骨架、疑难修复和最终集成。
- 必须自己读关键 diff 和测试输出，不盲信子代理的“已完成”。

### 子代理

- 只做简报里明确的范围，不扩大需求。
- 返回：改了什么、文件路径、如何验证、测试结果、遗留风险。不要贴大段代码或完整日志。
- 发现规格冲突时停下来报告，不自行改设计。

### 并发原则

满足以下条件就并发派发：

1. 任务之间文件不重叠；
2. 接口/数据格式已在 `docs/DEVELOPMENT.md` 或主代理给出的契约中定义；
3. 不依赖另一个未完成任务的结果；
4. 写入范围可以合并（不同 package / 不同文档 / 不同前端模块）。

有依赖时串行：先定接口 → 并行实现 → 主代理集成。默认同时开 2–4 个子代理，不要为了并发拆出无法验收的碎任务。

### 子代理任务简报模板

```text
【背景】当前处于 Px，已完成 …；本次任务属于 Px-y。
【目标】一句话说明要交付的能力。
【范围】允许修改/创建的文件或目录；明确禁止改动的文件。
【契约】接口签名、数据结构、错误语义、命名规则（引用 docs/DEVELOPMENT.md 章节）。
【验收】可执行的测试命令 + 预期结果；需要覆盖的边界条件。
【约束】遵循已锁定决策；不得引入新依赖（除非简报允许）；不得提交 reference/、tmp/。
【输出】改动摘要、文件列表、测试命令与结果、未解决问题。
```

## 4. 每一步的工作流

1. 读 `docs/PROGRESS.md` 确认当前阶段与下一个任务 ID。
2. 用 TodoWrite 列出本步任务；更新 PROGRESS.md 状态为进行中。
3. 定义或确认接口契约（写入代码注释或文档）。
4. 按并发原则派发子代理；主代理同时做接口/骨架/评审。
5. 汇总改动，解决冲突，跑质量门禁。
6. 更新 `docs/PROGRESS.md`（勾选、记录偏差、写下一步）。
7. Git 提交并推送；phase 完成时打 tag。
8. 向用户汇报：完成了什么、验证结果、已知问题、下一步。

## 5. 质量门禁（全部通过才能提交）

```bash
gofmt -l .            # 必须无输出
go vet ./...
go test ./...
go build ./...
GOOS=windows GOARCH=amd64 go build ./...
GOOS=linux   GOARCH=amd64 go build ./...
```

- 涉及 WebUI：启动程序，用浏览器验证关键路径；控制台无报错。
- 涉及备份格式：用 `tmp/` 下的测试数据跑集成测试，校验卷结构、清单、恢复结果。
- 涉及恢复：恢复后做逐字节/哈希比对。
- 涉及并发/取消：验证取消后无残留 `.tmp`、索引库无半提交状态。

门禁不通过不得提交；修复后重跑。确实无法修复时，在 PROGRESS.md 记录阻塞原因并告知用户。

## 6. Git 协议

- 远程：`http://jy.jiuyuecat.top:30000/jiuyuecat/AutoBackup.git`，分支 `main`。
- 网络环境直连 Gitea，不使用代理；如果 git 报代理连接错误，先检查 `git config --global --get http.proxy`，不要给仓库加代理配置。
- 单人项目直接在 `main` 开发，不强制开分支。
- 提交粒度：一个可验收任务（Px-y）一次提交；phase 完成后打 tag `phase-x`。
- 提交信息：`type(scope): 中文摘要`，type 用 `feat/fix/refactor/test/docs/chore`。
- 只提交源码、文档、前端 `dist/` 构建产物、`go.mod/go.sum`。
- 禁止提交：`reference/`、`tmp/`、`data/`、`logs/`、`web/node_modules/`、任何 `.db`/`.exe`。
- 每完成一步立即 `git push origin main`（有 tag 时一并 `--tags`）。

## 7. 文档纪律

- `docs/DEVELOPMENT.md` 是唯一规格来源；代码注释只解释“为什么”，不重复规格。
- 实现与文档冲突时先停下：判断是文档过时还是实现跑偏，更新文档后再继续。
- 每步完成后更新 `docs/PROGRESS.md`，保持“当前阶段 / 已完成 / 下一步 / 偏差”准确。
- 新增公共接口、数据库字段、文件名格式，必须同步更新 DEVELOPMENT.md 对应章节。

## 8. v1 禁止事项

- 不读取或迁移 `config.yaml`；不把 YAML 当第二真源。
- 不做加密、远端存储、VSS、USN journal、跨任务去重。
- 不引入 cgo；不引入需要系统依赖的库。
- 不在业务层写 `runtime.GOOS` 分支；平台差异只能落在 `internal/fsutil` 的 build tag 文件中。
- 不备份 Unix socket、FIFO、设备文件；扫描时跳过并告警。
- 不做 Windows ACL、Unix xattr 的保存/恢复（v1 边界）。
- 不改全量任务的命名、日志格式、`.tmp` 原子改名、`keep_count` 语义。
- 不实现 `hybrid` 的“多读单写”：配置值保留兼容，行为等同 `serial`。
- 不在 WebUI 引入重型组件库；沿用深色自定义样式与 SSE 推送。
- 不为了“优化”提前重构格式或引入插件系统。

## 9. 阶段索引

详细任务、交付物、验收标准见 `docs/DEVELOPMENT.md` 第 13 节。

| 阶段 | 目标 | 退出条件 |
|---|---|---|
| P0 | 项目骨架：应用库、日志、状态、调度、HTTP 壳、平台抽象层 | 程序可启动，`/api/state` 可用，日志格式正确，双端交叉编译通过 |
| P1 | 全量引擎 + 任务 CRUD + 基础 UI | 通过 UI 创建并跑通 full 任务，产物/日志/清理符合规格 |
| P2 | 增量引擎核心 | 首次全量块、二次零上传、改一文件只传变化块，取消可恢复 |
| P3 | 完整恢复 | 全量与增量恢复逐字节一致，跨系统恢复与路径安全生效 |
| P4 | 保留、删除与 compact | 旧版本按策略删除，空间可回收，旧版本仍可恢复 |
| P5 | UI 完善与配置导入导出 | 向导/设置/日志/批量操作完整，关键路径通过 |
| P6 | 发布与运维 | 双端构建、Windows 服务、systemd unit、优雅退出、发布文档 |

## 10. 常见陷阱

- Windows 路径：统一用 `filepath`，但写入 zip/清单时统一转 `/`。
- 文件名大小写：Windows 不区分，索引比较按原始大小写；恢复冲突要检测。
- 长路径：使用 `\\?\` 前缀或 Go 的长路径支持，测试超过 260 字符的路径。
- 文件被占用：跳过并告警，不中断任务；任务结束汇总 warning。
- 时间：内部统一 UTC，展示用本地时间；测试注入 clock，避免卡点。
- SQLite：开启 WAL；写事务串行；索引库按任务分文件，避免全局锁。
- 取消：所有长循环检查 `context.Context`；取消后清理临时卷并回滚索引事务。
- 崩溃：索引库以“卷写完 → 记录提交 → 清单最后”为顺序；启动时对账 `Temporary` 卷与磁盘文件。
- 平台：任何 `syscall`、文件属性、锁、长路径逻辑都必须放进 `internal/fsutil` 的 build tag 文件；业务包不得直接 import `syscall`。
- Windows 恢复：用 `filepath.IsLocal` 校验路径，额外检查 `CON/NUL/COM1` 等保留名、非法字符、结尾点/空格、260 字符长路径。
- Linux 恢复：文件名可能是非 UTF-8 字节；v1 检测到无效 UTF-8 时跳过并告警，不得静默替换字符。
- 跨系统恢复：不兼容的权限/属性忽略并告警；Windows 不区分大小写，恢复前检测 `A`/`a` 冲突。
- 构建：每次提交前必须跑 Windows 与 Linux 两个 `GOOS` 的 `go build ./...`；只在本机跑测试不够。
