# 进度清单

> 每完成一个任务（Px-y）更新本文件，再提交并推送。规格以 `docs/DEVELOPMENT.md` 为准。

## 当前状态

- 阶段：**P2 增量引擎核心（已完成）**
- 下一步：P3-3 恢复队列与 API（优先于备份）、P3-4 恢复向导 UI
- 最近更新：2026-12-08（P2 端到端验收通过；P3-1/P3-2 恢复引擎完成并完成 P2→P3 真实备份联调）

## 阶段总览

| 阶段 | 状态 | 完成标准 |
|---|---|---|
| P0 地基 | 已完成 | 可启动、日志/状态/调度/HTTP 壳/平台层可用，双端交叉编译通过 |
| P1 全量与任务管理 | 已完成 | full 任务 UI 全流程跑通，格式/日志/清理符合规格 |
| P2 增量引擎核心 | 已完成 | 首次全量块、二次零上传、改一文件只传变化块 |
| P3 恢复 | 未开始 | 全量/增量恢复逐字节一致，跨系统恢复通过 |
| P4 保留与 compact | 未开始 | 旧版本删除、空间回收、索引可重建 |
| P5 UI 完善 | 未开始 | 所有页面与配置导入导出完成，双端验收 |
| P6 发布与运维 | 未开始 | 双端产物、Windows 服务、systemd、优雅退出 |

## P0 地基

- [ ] P0-1 Go module、入口、`--data-dir`/`--listen`/`--version`、版本信息
- [x] P0-2 应用库 schema/迁移、设置与任务 DAO 骨架
- [x] P0-3 `logs/YYYY.M.D_HHMM.log` 文件日志、内存环形缓冲、状态广播
- [x] P0-4 调度器骨架：计划解析、队列、触发、取消、防重复
- [x] P0-5 `net/http` 服务、`/api/state`、`/api/events`、占位前端、`go:embed`
- [x] P0-6 单元测试、`scripts/build.ps1`、`scripts/build.sh`、`go vet`/`go test` 通过
- [x] P0-7 平台抽象层：元数据、文件锁、长路径、目录 sync、文件系统根（`internal/fsutil/`）
- [x] P0-8 双端交叉编译检查（windows/amd64 + linux/amd64）

## P1 全量与任务管理

- [x] P1-1 全量引擎：扫描统计、流式 zip、进度、`.tmp` 原子改名、keep_count、启动清理
- [x] P1-2 任务 CRUD/校验/运行历史 API
- [x] P1-3 前端：任务列表、全量任务表单、进度与日志面板
- [x] P1-4 全量集成测试（内容、过滤、深度、取消、清理）
- [x] P1-5 手动验收：UI 创建任务并跑通，日志格式与参考项目一致；Windows + Linux 各一次

## P2 增量引擎核心

- [x] P2-1 索引库 schema 与 DAO（第 6 节全部表）
- [x] P2-2 dblock/dindex/dlist 读写、manifest、卷命名
- [x] P2-3 扫描/过滤/深度/变化检测/平台元数据/meta_hash
- [x] P2-4 切块、SHA256、blocklist、文件级/块级去重
- [x] P2-5 增量编排：预检→扫描→处理→封卷→dlist→提交
- [x] P2-6 取消/失败清理、启动对账
- [x] P2-7 集成测试：首次全量块、二次零上传、单文件变化、删除、去重率

## P3 恢复

- [x] P3-1 全量恢复：解压、路径安全、冲突策略、平台元数据
- [x] P3-2 增量恢复：版本、文件树、块解析、哈希校验、平台元数据
- [ ] P3-3 恢复队列（优先于备份）与 API
- [ ] P3-4 恢复向导 UI（版本/文件树/目标/进度）
- [ ] P3-5 恢复集成测试（逐字节/哈希比对、单文件、子目录、冲突、跨系统）

## P4 保留、删除与 compact

- [ ] P4-1 `keep_versions` / `keep_time` 计算与版本删除
- [ ] P4-2 浪费空间统计、compact、卷替换
- [ ] P4-3 版本列表/删除 API 与 UI
- [ ] P4-4 从 dlist + dindex 重建索引
- [ ] P4-5 测试：删除后旧版本可恢复、compact 回收空间、中断安全、重建正确

## P5 UI 完善

- [ ] P5-1 5 步向导完善（新建/编辑/字段校验/错误定位）
- [ ] P5-2 设置页、YAML 导入/导出、界面文本、消息模板
- [ ] P5-3 日志页、批量运行、警告区、恢复进度
- [ ] P5-4 文件系统选择器（Windows 盘符 / Linux 根目录）
- [ ] P5-5 UI 全流程手工验收并记录结果（双端各一次）

## P6 发布与运维

- [ ] P6-1 双端构建脚本、版本注入、发布产物
- [ ] P6-2 Windows 服务安装/卸载 + Linux systemd unit
- [ ] P6-3 优雅退出、崩溃日志、单实例锁
- [ ] P6-4 双端安装/使用文档与发布说明

## 偏差与决策记录

| 日期 | 内容 | 原因 | 影响 |
|---|---|---|---|
| 2026-12-08 | 不做 YAML 自动导入/迁移 | 用户确认按全新项目开发 | 任务只存 SQLite；YAML 仅手工导入导出 |
| 2026-12-08 | `hybrid` 行为等同 `serial` | v1 简化，Duplicati 本身也是单队列 | 配置值保留，UI 不建议选 hybrid |
| 2026-12-08 | 双端支持 Windows/Linux amd64 | 用户要求双端 | 新增 `internal/fsutil` 平台层；时间字段改 `mtime_ns`；构建两个产物 |
| 2026-12-08 | 跨系统恢复双向尽力支持 | 用户确认 | 元数据按目标平台映射，非法文件名/大小写冲突跳过并报告 |
| 2026-12-08 | Linux 保存 mode + uid/gid | 用户确认 | root 恢复属主，非 root 只恢复 mode 并告警 |
| 2026-12-08 | P0 占位前端用无构建静态 HTML/CSS/JS | 先满足 P0 单文件与浏览器验收，避免把 npm 变成 Go 构建前置；技术栈不变 | P1-3 引入 Vue 3 + Vite，构建产物仍提交到 `web/dist` |
| 2026-12-08 | 日志文件名小时也补零（`%H%M`） | reference 实际实现与文档原描述冲突 | 已更新 DEVELOPMENT 第 13 节；示例 `2026.12.8_0305.log` |
| 2026-12-08 | 清单 `mode` 统一为 Unix 权限位（如 493） | DEVELOPMENT 7.2 目录示例混用了 Go FileMode 高位，与 7.3 定义冲突 | 已修正 7.2 示例；fsutil 返回 07777 权限位 |
| 2026-12-08 | 工程要求 Go 1.26+ | modernc.org/sqlite v1.64.0 与 x/sys v0.50.0 的 go.mod 要求 1.26 | README 与 DEVELOPMENT 已同步 |
| 2026-12-08 | 全量 zip 条目 mtime 写本地时间 | Go 的 zip.SetModTime 会强制转 UTC，解压工具按本地时间解释会偏移时区 | 改用 FileHeader.Modified 本地时间并加断言 |
| 2026-12-08 | 全量目标目录不存在时自动创建 | 参考实现 mkdir(parents=True)，且任务 API 允许目标不存在 | DEVELOPMENT 8.1/12 已更新；Cleanup 对不存在目标跳过 |
| 2026-12-08 | 间隔型任务创建后立即运行 | DEVELOPMENT 11.1 规定；因此创建后手动再运行会产生同秒 `_2` 文件 | UI 向导默认固定时间，避免误触发 |
| 2026-12-08 | P1-5 Linux 实机验收 | 通过 WSL Ubuntu 24.04 运行交叉编译的 Linux 测试二进制；除 P2-5/app 外的包全部通过 | P2-5/app 完成后补跑；正式 Linux 发行版仍建议 CI/实机复验 |
| 2026-12-08 | P1-3 引入 Vue 3 + Vite | 符合 3.1 锁定技术栈；本机 npm 全局代理不可用 | 构建脚本清空 npm 代理，web/.npmrc 锁定 npmmirror；dist 已提交 |
| 2026-12-08 | 增量模块拆为 core/index/volume/scan/chunk 子包 | 同一 Go 包内多文件并行开发会互相阻塞编译；子包边界清晰、可独立测试 | DEVELOPMENT 3.2 目录说明已更新；pipeline 留在 incr 包编排 |
| 2026-12-08 | `remotevolume.state` 增加 `missing` | 第 12 节要求“DB 有记录、磁盘缺失 → state=missing”，原 CHECK 未包含 | DEVELOPMENT 第 6 节已更新；P2-1 schema 按 5 种状态实现 |
| 2026-12-08 | P2-5/P2-6 与 P3-1/P3-2/P2-7 并行 | P2 卷/索引格式已提交稳定；恢复与校验只消费已定格式，独立子包无文件冲突 | 提前推进 P3 恢复与卷校验；P2 关键路径不拆 pipeline，避免强耦合返工 |
| 2026-12-08 | 空文件统一为 `blockset_id=NULL` 且不建 blockset | DEVELOPMENT 第 6 节“NULL 表示空文件”与“空文件建 length=0 blockset”自相矛盾 | 已更新第 6 节；pipeline 不产生无引用 blockset；恢复对空文件不告警 |
| 2026-12-08 | 大小写文件系统探测收敛到 `fsutil.CaseInsensitiveFS` | 平台差异必须只落在 fsutil；恢复包原先用 build tag 常量 | P3-1/P3-2 共用运行时探测；Linux ext4 与 Windows NTFS 行为一致 |
| 2026-12-08 | P2 端到端验收通过 | 真实 API 跑增量任务：首次 4 条目/3 文件、二次 no_changes、改 1MiB 只增 1 数据块+blocklist、删除后新版本不含旧文件、取消无残留、对账标记 missing、verify 5 卷/9 块无错误 | 用 P3-2 引擎恢复最新版本，2 文件哈希与源逐字节一致；16 个包 Linux 测试经 WSL 通过 |

## 下一步

P3-3 恢复队列与 API（恢复优先于备份）→ P3-4 恢复向导 UI → P3-5 恢复集成测试；同时可并行 P4-1/P4-2 保留与 compact（索引/卷格式已稳定）。
