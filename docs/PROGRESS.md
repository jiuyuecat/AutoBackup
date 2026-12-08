# 进度清单

> 每完成一个任务（Px-y）更新本文件，再提交并推送。规格以 `docs/DEVELOPMENT.md` 为准。

## 当前状态

- 阶段：**P0–P6 全部完成**
- 发布：tag `phase-0` ~ `phase-6`；最终门禁、21 个包 Linux/WSL 测试、双端构建与浏览器验收通过
- 已验收：Windows 服务真实安装/启动/停止/卸载（UAC 提权，临时服务已卸载）；systemd 用户级 transient 启停与 SIGTERM 优雅退出
- 待复验：正式 Linux 发行版的 systemd 部署
- 最近更新：2026-12-09（备份任务改为默认无上限并发，移除运行模式/并行上限设置；设置页移除分类导航、消息模板与界面文本；默认监听 0.0.0.0:8200）

## 阶段总览

| 阶段 | 状态 | 完成标准 |
|---|---|---|
| P0 地基 | 已完成 | 可启动、日志/状态/调度/HTTP 壳/平台层可用，双端交叉编译通过 |
| P1 全量与任务管理 | 已完成 | full 任务 UI 全流程跑通，格式/日志/清理符合规格 |
| P2 增量引擎核心 | 已完成 | 首次全量块、二次零上传、改一文件只传变化块 |
| P3 恢复 | 已完成 | 全量/增量恢复逐字节一致，跨系统恢复通过 |
| P4 保留、删除与 compact | 已完成 | 旧版本删除、空间回收、旧版本可恢复、索引可重建 |
| P5 UI 完善 | 已完成 | 所有页面与配置导入导出完成，双端验收 |
| P6 发布与运维 | 已完成 | 双端产物、Windows 服务、systemd、优雅退出 |

## P0 地基

- [x] P0-1 Go module、入口、`--data-dir`/`--listen`/`--version`、版本信息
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
- [x] P3-3 恢复队列（优先于备份）与 API
- [x] P3-4 恢复向导 UI（版本/文件树/目标/进度）
- [x] P3-5 恢复集成测试（逐字节/哈希比对、单文件、子目录、冲突、跨系统）

## P4 保留、删除与 compact

- [x] P4-1 `keep_versions` / `keep_time` 计算与版本删除
- [x] P4-2 浪费空间统计、compact、卷替换
- [x] P4-3 版本列表/删除 API 与 UI
- [x] P4-4 从 dlist + dindex 重建索引
- [x] P4-5 测试：删除后旧版本可恢复、compact 回收空间、中断安全、重建正确

## P5 UI 完善

- [x] P5-1 5 步向导完善（新建/编辑/字段校验/错误定位）
- [x] P5-2 设置页、YAML 导入/导出
- [x] P5-3 日志页、批量运行、警告区、恢复进度
- [x] P5-4 文件系统选择器（Windows 盘符 / Linux 根目录）
- [x] P5-5 UI 全流程手工验收并记录结果（双端各一次）

## P6 发布与运维

- [x] P6-1 双端构建脚本、版本注入、发布产物
- [x] P6-2 Windows 服务安装/卸载 + Linux systemd unit
- [x] P6-3 优雅退出、崩溃日志、单实例锁
- [x] P6-4 双端安装/使用文档与发布说明

## 偏差与决策记录

| 日期 | 内容 | 原因 | 影响 |
|---|---|---|---|
| 2026-12-08 | 不做 YAML 自动导入/迁移 | 用户确认按全新项目开发 | 任务只存 SQLite；YAML 仅手工导入导出 |
| 2026-12-08 | `hybrid` 行为等同 `serial` | v1 简化，Duplicati 本身也是单队列 | 已由 2026-12-09“无上限并发”决策取代；`mode` 设置已删除 |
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
| 2026-12-08 | P3 跨系统恢复验收通过 | WSL Ubuntu 24.04 中的 Linux 二进制恢复 Windows 生成的增量备份（2 文件）与全量 zip（4 文件），含中文/空格名 | 哈希与 Windows 源逐字节一致；mode/mtime 由 fsutil 映射；无警告 |
| 2026-12-08 | 恢复优先采用“暂停调度 + 等待运行中备份” | 不抢占已运行的备份，避免任务锁冲突；暂停期间不再触发/入队新备份 | 恢复作业串行执行，结束后恢复调度；已在 P3-3 测试与真实恢复中验证 |
| 2026-12-08 | P4 保留/compact/重建验收通过 | 真实任务 keep_versions=1：第二次运行后仅保留 1 个版本，compact 删除 4 个旧卷、回收 1.05MB；恢复最新版本哈希与源一致 | rebuild 测试用 pipeline 真实三次备份逐版本恢复比对，WSL Linux 实跑通过 |
| 2026-12-08 | 手动删除最新版本返回 409 | 最新版本是默认恢复目标，允许删除会让“最新版本”语义跳变；P4-3 默认保护 | UI 对最新版本禁用删除按钮；如需强制删除后续再加显式参数 |
| 2026-12-08 | Windows 服务真实 SCM 端到端未验证 | 安装/启动/停止需要管理员权限与测试机；代码与参数已通过编译和单测 | 部署文档给出 `install-service.ps1` 操作步骤；建议发布前在测试机执行一次 |
| 2026-12-08 | 服务名固定 `AutoBackup`；systemd 使用默认 SIGTERM | main 已捕获 SIGINT/SIGTERM，unit 无需 KillSignal；与服务安装脚本默认名一致 | 安装脚本可按参数改名，但 main 的 svc.Run 名需一致；文档已说明 |
| 2026-12-08 | 设置页部分键需重启生效 | app 未做热应用；web.host/port、log.level 变更后提示重启 | Web/日志设置变更后提示重启；YAML 仅 version 1，未知字段忽略 |
| 2026-12-08 | 文件浏览同时接受 GET/POST | DEVELOPMENT 14.3 写 POST，前端使用 GET；两种都实现 | 只读浏览，不跟随符号链接，最多 1000 项 |
| 2026-12-08 | 历史日志只读最近 10 文件/2MB/5000 行 | 避免超大日志一次性加载；total/has_more 仅描述该窗口 | 更早日志可后续分段扫描；当前窗口覆盖常规排障 |
| 2026-12-08 | P5-5 Linux 验收使用 WSL Ubuntu 24.04 | 无独立 Linux 桌面；WSL 用户级 systemd 可用 | Windows 浏览器通过 WSL IP 验证任务/设置/恢复/选择器；正式发行版仍建议复验 |
| 2026-12-08 | P6 systemd 用用户级 transient service 验收 | sudo 需要密码，未安装系统级 unit；systemd-analyze verify 已通过 | transient 启停、SIGTERM 优雅退出、日志关闭时间通过；Windows 服务安装需管理员测试机 |
| 2026-12-08 | compact 小卷合并触发未实现 | P4 只实现空卷与 25% 浪费阈值；文档已注明 v1 范围 | 不影响当前回收主路径；后续版本可补 |
| 2026-12-08 | 最终验收完成 | `gofmt/vet/test/test -race` 全通过；21 个包 Linux 测试在 WSL 全通过；`scripts/build.sh` 双端构建成功；历史日志页显示 119 条并支持筛选 | 版本注入 `phase-6`；Windows 服务真实安装与正式 Linux 发行版部署留待目标机器复验 |
| 2026-12-08 | Windows 服务 SCM 端到端验收通过 | UAC 提权运行临时验收脚本：安装 `AutoBackup` 服务→Running→`/api/state` 可访问→Stop 后日志含 `# 关闭时间`→卸载后服务不存在 | 数据目录 `tmp/svc-data` 已清理；未留系统服务；正式 Linux 发行版 systemd 仍建议目标机复验 |
| 2026-12-08 | WebUI 改为 Duplicati 风格 | 用户要求左侧一列主菜单与 Duplicati 任务展开交互；功能/API 不变 | 全局 sidebar + 可展开任务列表 + About 页；真实浏览器验收首页/向导/恢复/日志/设置/关于 |
| 2026-12-08 | v1 不自动打开浏览器 | 用户要求；Windows/Linux 统一在控制台与日志输出 WebUI 访问地址 | 设置键 `web.open_browser` 保留兼容但不再生效；设置页移除该选项；双击 exe 可在终端看到访问地址 |
| 2026-12-08 | 默认监听改为 `0.0.0.0:8200` | 用户要求：8765 是 DDNS 默认端口；Linux 无图形界面时需要能直接进入 WebUI 修改 | migration v2 把旧默认 127.0.0.1/8765 迁移为新默认；`--listen` 仍优先；WebUI 设置 `web.host`/`web.port` 重启生效；文档已同步 |
| 2026-12-08 | 移除消息模板、界面文本与设置分类导航 | 用户确认不需要这些选项；设置内容是同一页的不同区块，不是独立页面 | 设置页改为单页直接滚动；删除前端 labels store 与两个区块；“调度”改名“任务执行”并说明并发含义；migration v3 清理旧键；API 拒绝 `msg`/`ui.labels`；文档已同步 |
| 2026-12-09 | 备份任务默认无上限并发 | 用户要求：Python 版本因性能需要串行/上限，Go 可以多线程；有任务就一起并行 | 调度器改为每个任务独立 goroutine，不设并发上限；删除 `mode`/`parallel.max` 设置与设置页“任务执行”区块；migration v4 清理旧键；同一任务仍由任务锁与状态机防重复；测试验证 5 个任务同时运行 |
| 2026-12-09 | 修复任务向导旧校验错误不消失 | 用户反馈已填入目标目录仍显示“请输入目标目录” | 表单字段变化时清除当前步骤的旧错误提示；浏览器复现确认输入后错误自动消失，再次“下一步”可正常前进 |

## 下一步

v1 收尾完成。建议在正式 Linux 发行版按 `deploy/install-linux.md` 部署一次 systemd 服务并观察完整备份/恢复周期；可选遗留项：compact 小卷合并触发、rebuild CLI/UI、全量 zip 删除 UI、恢复作业跨页面恢复。
