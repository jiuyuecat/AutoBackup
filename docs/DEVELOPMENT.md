# AutoBackup 开发规格与阶段计划

> 本文件是项目唯一规格来源。代码实现、测试、UI 文案必须与本文一致；变更流程见第 20 节。

## 1. 项目目标与边界

### 1.1 目标

用 Go 重写自动备份程序，交付 Windows 与 Linux 双端、单文件、带 WebUI 的备份工具：

- 支持两种任务类型：`full`（完整 zip）与 `incremental`（块级去重）。
- 计划任务、手动运行、取消、实时进度、历史日志。
- WebUI：任务列表、4 步编辑向导、进度面板、日志、版本浏览、完整恢复。
- 配置与索引存 SQLite；增量索引按任务分库，可重建。
- 单文件：前端构建产物 `go:embed`，运行时只需可执行文件 + 数据目录。

### 1.2 v1 不做

- 加密（AES 等）、远端后端（S3/FTP/WebDAV 等）、VSS 快照、USN journal。
- 跨任务块去重、增量链跨机器迁移、断点续传。
- 旧版本数据兼容：应用库与索引库均为单 v1 schema，不读取、不自动升级旧库；旧库需重建数据目录后重新备份。
- 移动端适配、多用户/权限系统。
- Windows ACL、Unix xattr/ACL、硬链接、稀疏文件、Unix socket/FIFO/设备文件。
- macOS 构建；后续需要时再加。

### 1.3 参考来源

- 全量行为、日志格式、文件命名：`reference/autobackup`（只读参考，不提交）。
- 增量模型、WebUI 操作流：`reference/duplicati`（只读参考，不提交）。

## 2. 已锁定决策

| # | 决策 |
|---|---|
| 1 | 增量采用块级去重：`dblock` / `dindex` / `dlist` 三类 zip 卷 + 每任务 SQLite 索引 |
| 2 | 第一版 WebUI 提供完整恢复（版本 → 文件树 → 目标目录） |
| 3 | 任务配置只存 SQLite；不读取 `config.yaml`，不做 YAML 自动导入；YAML 仅手工导入/导出 |
| 4 | `full` 与 `incremental` 是独立任务类型，由 `tasks.type` 区分 |
| 5 | 全量任务保留 `{taskid}_{YYYYMMDD_HHMMSS}.zip`、`.tmp` 原子改名、`keep_count` 按 mtime 清理 |
| 6 | 日志保留 `logs/YYYY.M.D_HHMM.log` 与 `[HH:MM:SS] [LEVEL] msg` 格式 |
| 7 | v1 只备份本地磁盘；不做加密、远端、VSS、USN |
| 8 | SQLite 驱动固定 `modernc.org/sqlite`；全项目禁止 cgo |
| 9 | 双端支持 Windows 与 Linux，覆盖 amd64/arm64/386，另附 Linux ARMv7（`GOARM=7`）；纯 Go 交叉编译，默认构建脚本产出 amd64 两个，其余架构按需单独构建 |
| 10 | 跨系统恢复双向尽力支持：Windows 备份可在 Linux 恢复，反之亦然；权限/属性按目标系统映射，非法文件名/大小写冲突跳过并汇总报告 |
| 11 | Linux 保存 mode + uid/gid；root 运行时恢复属主与权限，非 root 只恢复 mode 并告警 |
| 12 | 备份任务默认无上限并发：到点/手动任务各自独立执行；不提供串行/并行上限设置；同一任务不得并发 |

## 3. 技术栈与目录结构

### 3.1 技术栈

| 层 | 选型 | 说明 |
|---|---|---|
| 语言 | Go 1.26+ | Windows / Linux：amd64、arm64、386；Linux 另有 ARMv7（`GOARM=7`） |
| SQLite | `modernc.org/sqlite` | 纯 Go，无 cgo |
| 压缩 | 标准库 `archive/zip` + `compress/flate` | zip deflate，级别 6 默认 |
| 哈希 | 标准库 `crypto/sha256` | 块哈希、文件哈希 |
| HTTP | 标准库 `net/http` | REST + SSE |
| 系统调用 | `golang.org/x/sys` | 文件锁、Windows 服务、服务控制 |
| 前端 | Vue 3 + Vite + TypeScript | 构建产物通过 `go:embed` 打包 |
| 样式 | 手写 CSS | 沿用原项目深色变量，不引入组件库 |

### 3.2 目录结构

```text
cmd/autobackup/            程序入口、命令行参数
internal/
  app/                     应用装配、生命周期、单实例锁
  config/                  应用库、任务/设置 DAO、校验
  scheduler/               计划解析、队列、触发/取消
  fsutil/                  平台抽象层（build tag）
    meta_unix.go           读取/恢复 mode、uid/gid、mtime
    meta_windows.go        读取/恢复 attrs、mtime
    lock_unix.go           flock 实现
    lock_windows.go        LockFileEx 实现
    path_unix.go           路径校验
    path_windows.go        长路径、保留名、非法字符、盘符
    sync_unix.go           目录 fsync
    sync_windows.go        目录 fsync no-op
    roots_unix.go          文件系统根
    roots_windows.go       盘符枚举
    rename.go              原子改名 + Windows 重试
  backup/
    full/                  全量引擎、全量恢复
    incr/                  增量引擎
      core/                共享类型（Entry、BlockRef、FileContent、哈希/元数据）
      index/               索引库 DAO 与事务
      volume/              dblock/dindex/dlist 读写与 manifest
      scan/                枚举、过滤、变化检测
      chunk/               切块、哈希、blocklist
      pipeline.go          增量备份编排
      retention.go         版本删除
      compact/             compact（统一候选筛选与批量重打包）
      rebuild.go           从卷重建索引
      reconcile/           启动对账
      verifytest/          仅测试用的卷/索引一致性校验参考实现（生产校验走 repair）
      restore/             增量恢复
  logfile/                 文件日志、内存环形缓冲
  state/                   共享状态、SSE 广播
  web/                     HTTP 路由、API、embed
  version/                 版本信息（ldflags 注入）
web/                       前端源码；dist/ 为构建产物
deploy/                    systemd unit、Windows 服务安装说明
docs/                      开发文档
scripts/                   构建与交叉编译脚本
```

### 3.3 跨平台设计

核心原则：业务层不出现 `runtime.GOOS` 分支；所有平台差异收敛到 `internal/fsutil`，对上层暴露同一套接口。

| 关注点 | Windows | Linux | 统一策略 |
|---|---|---|---|
| 路径分隔符 | `\` | `/` | 配置存本机绝对路径；清单/zip 内统一 `/`，恢复时转本机 |
| 大小写 | 不区分 | 区分 | 按原始大小写存储；恢复目标为 Windows 时检测 `strings.EqualFold` 冲突 |
| 非法文件名 | `<>:"\|?*`、`CON/NUL/COM1` 等保留名、结尾点/空格 | 仅 `/` 和 NUL | 恢复前用 `filepath.IsLocal` + 平台校验；非法文件跳过并计入报告 |
| 长路径 | 260 字符历史限制 | 4096 | Windows 超 240 字符加 `\\?\` 前缀；测试 >260 字符 |
| 文件元数据 | 只读/隐藏/系统/归档属性 | mode + uid/gid | `Meta` 结构统一收集；`meta_json` 记录全部字段 |
| 符号链接 | 创建需权限/开发者模式 | 普通操作 | 存 `link_target`；创建失败告警，不中断任务 |
| 文件锁 | `LockFileEx` | `flock` | `fsutil.Lock` 接口，build tag 实现 |
| 原子改名 | 目标被占用会失败 | 同文件系统原子 | 临时文件 + 重命名；Windows 失败重试/退避 |
| 目录 fsync | 不支持 | 支持 | Unix 真正 fsync，Windows no-op |
| 特殊文件 | 无 | socket/FIFO/设备 | 扫描时跳过并告警 |
| 文件系统根 | 盘符枚举 | `/` | `/api/fs/list` 按平台返回根列表 |
| 时间精度 | 100ns | ns | 统一 `mtime_ns`（int64） |

补充规则：

- 文件名按 UTF-8 处理。Linux 上遇到非 UTF-8 字节的文件名，v1 跳过并告警，不做静默替换（后续可加百分号编码）。
- 备份数据平台中立：路径为相对路径，元数据带平台字段；跨系统恢复时只应用目标平台支持的字段。
- 同一个应用库不要在两套系统间共享（任务里的绝对路径不同）；备份目标目录可以共享。
- 数据目录默认在可执行文件同级；Linux 以 systemd 运行时用 `--data-dir=/var/lib/autobackup`，目录权限 0750，属主为运行用户。
- 新建卷文件权限 0644、目录 0755（受 umask 影响）；不继承源文件的权限到备份目录。

## 4. 运行时数据布局

默认数据目录 = 可执行文件所在目录；可用 `--data-dir` 覆盖。Linux 以 systemd 运行时建议 `--data-dir=/var/lib/autobackup`（0750，属主为服务用户）。

```text
{data-dir}/
  backupd.db               应用库（任务、设置、运行历史）
  backupd.lock             单实例锁
  index/{taskid}.db        增量任务索引库
  locks/{taskid}.lock      任务运行锁
  logs/YYYY.M.D_HHMM.log   运行日志（进程启动时新建）

{target}/                  全量：zip 文件；增量：分层卷
  {taskid}_{YYYYMMDD_HHMMSS}.zip           全量产物
  {taskid}_{YYYYMMDD_HHMMSS}.dlist.zip     增量版本清单（根目录）
  dblock/{taskid}_b{32hex}.dblock.zip      增量数据卷
  dindex/{taskid}_i{32hex}.dindex.zip      增量索引卷
  tmp/                                     增量临时卷（运行时）
  corrupt-YYYYMMDD_HHMMSS/                 修复时替换下来的坏卷文件（运行时产生）
  orphan-YYYYMMDD_HHMMSS/                  用户显式隔离的未记录卷（运行时产生）
```

- dblock/dindex 必须放在对应子目录；读取与写入统一通过 `internal/backup/incr/volume` 的 `Path`/`ScanLayout`，业务包不得直接拼路径。
- 卷布局固定为 dlist 在根目录、dblock/dindex 在各自子目录；不兼容任何旧布局或旧库。应用库与索引库均为单 v1 schema，旧库不自动升级，需重建数据目录后重新备份。

约束：

- 任务 ID：`^[A-Za-z0-9_.-]{1,64}$`，全局唯一。
- `source_path`、`target_path` 必须是绝对路径。
- 目标目录不能位于源目录内部；源目录也不能位于目标目录内部。
- 目标目录必须可写；增量任务的目标必须是本地路径。
- 全量与增量任务可以共用目标目录（靠前缀区分），但推荐分开。
- 同一份应用库不要跨 Windows/Linux 共用（任务内是绝对路径）；备份目标目录和增量卷可以跨系统共享。
- 数据目录、索引库、锁文件需要运行用户可写；备份目标需要可写。Linux 下不要用 root 运行整个服务，只有需要恢复属主时才用 root 执行恢复。

## 5. 应用数据库（data/backupd.db）

SQLite 开启 WAL、`busy_timeout=5000`、`foreign_keys=ON`。

```sql
CREATE TABLE schema_migrations (
  version    INTEGER PRIMARY KEY,
  applied_at TEXT NOT NULL
);

CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE tasks (
  id                TEXT PRIMARY KEY,
  name              TEXT NOT NULL,
  type              TEXT NOT NULL CHECK (type IN ('full','incremental')),
  enabled           INTEGER NOT NULL DEFAULT 1,
  source_path       TEXT NOT NULL,
  target_path       TEXT NOT NULL,
  depth             INTEGER NOT NULL DEFAULT 0,
  schedule          TEXT NOT NULL,              -- "02:00" | "08:00,20:00" | "90m" | "2h" | "1d"
  schedule_days     TEXT NOT NULL DEFAULT 'all',-- "all" | "1,3,5"
  sort_order        INTEGER NOT NULL DEFAULT 0, -- 主页拖动排序位置
  compression_level INTEGER NOT NULL DEFAULT 6,
  auto_delete       INTEGER NOT NULL DEFAULT 0,
  keep_count        INTEGER NOT NULL DEFAULT 0, -- full
  keep_versions     INTEGER NOT NULL DEFAULT 0, -- incremental
  keep_time         TEXT NOT NULL DEFAULT '',   -- 如 "30d"
  blocksize         INTEGER NOT NULL DEFAULT 1048576,
  dblock_size       INTEGER NOT NULL DEFAULT 52428800,
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);

CREATE TABLE task_filters (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  kind    TEXT NOT NULL CHECK (kind IN ('include','exclude','exclude_dir')),
  pattern TEXT NOT NULL,
  ord     INTEGER NOT NULL
);

CREATE TABLE task_state (
  task_id        TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
  next_run       TEXT,
  last_run       TEXT,
  last_status    TEXT,
  last_elapsed_ms INTEGER,
  last_error     TEXT
);

CREATE TABLE run_history (
  id           TEXT PRIMARY KEY,
  task_id      TEXT NOT NULL,
  kind         TEXT NOT NULL,   -- backup | restore | verify | compact
  started_at   TEXT NOT NULL,
  finished_at  TEXT,
  status       TEXT NOT NULL,   -- running | done | no_changes | cancelled | error
  files_total  INTEGER NOT NULL DEFAULT 0,
  files_done   INTEGER NOT NULL DEFAULT 0,
  bytes_total  INTEGER NOT NULL DEFAULT 0,
  bytes_done   INTEGER NOT NULL DEFAULT 0,
  output       TEXT,
  error        TEXT
);
```

设置键：

| key | 默认值 | 说明 |
|---|---|---|
| `web.host` | `::` | 监听地址（默认 `::` 双栈同时监听 IPv4 与 IPv6；`0.0.0.0` 仅 IPv4） |
| `web.port` | `8234` | 端口 |
| `log.level` | `info` | trace/debug/info/warn/error |
| `incr.seal_async` | `true` | 增量封卷双缓冲：`true` 后台写入（适合固态盘），`false` 同步封卷等待磁盘（适合机械盘）。`RestartRequired=false`：保存后对下次启动的任务立即生效，运行中的任务沿用启动时快照的模式。 |
| `update.prerelease` | `false` | 检查更新时是否接收测试版（预发布）版本：`true` 时包含 `vX.Y.Z-dev1`、`dev2` 这类预发布；`false`（默认）只看正式版。`RestartRequired=false`：保存后下次检查更新立即生效。版本排序遵循标准 SemVer：正式版 > 任意 dev 版，`dev2 > dev1`。 |

应用库固定为单 v1 schema（`schema_migrations` 只有 v1）；不读取、不升级旧版本数据库，旧库需重建数据目录。v1 不自动打开浏览器，启动日志输出 WebUI 访问地址。

时间统一存 RFC3339 UTC 字符串；展示时转本地时间。

已下线的设置键不再出现在设置 GET/PUT，也不做任何兼容读取；PUT 传未知键返回 400。

## 6. 索引数据库（data/index/{taskid}.db）

每个增量任务一个库；全量任务不需要。索引库只有 v1：创建时即包含下列全部表与二级索引；不读取、不升级旧索引库，旧库需重建数据目录。开启 WAL、`busy_timeout=5000`、`foreign_keys=ON`。

```sql
CREATE TABLE config (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
-- 固定键：format_version=1, task_id, blocksize, hash_algorithm=SHA256,
--         compression=zip, created_at

CREATE TABLE remotevolume (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  name       TEXT NOT NULL UNIQUE,     -- 文件名，不含路径
  type       TEXT NOT NULL CHECK (type IN ('blocks','index','files')),
  size       INTEGER NOT NULL DEFAULT 0,
  hash       TEXT NOT NULL DEFAULT '', -- 整个卷文件的 SHA256（base64url）
  state      TEXT NOT NULL,            -- temporary | uploaded | deleting | deleted | missing
  created_at TEXT NOT NULL
);

CREATE TABLE fileset (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  volume_id  INTEGER NOT NULL REFERENCES remotevolume(id),
  timestamp  TEXT NOT NULL,            -- UTC RFC3339
  file_count INTEGER NOT NULL,
  total_size INTEGER NOT NULL,
  is_full    INTEGER NOT NULL DEFAULT 1,
  source_os  TEXT NOT NULL DEFAULT ''  -- windows | linux
);

CREATE TABLE filelookup (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  path        TEXT NOT NULL,           -- 相对路径，'/' 分隔
  type        TEXT NOT NULL CHECK (type IN ('file','dir','symlink')),
  size        INTEGER NOT NULL,
  mtime_ns    INTEGER NOT NULL,
  meta_hash   TEXT NOT NULL,
  meta_json   TEXT NOT NULL,
  blockset_id INTEGER,
  link_target TEXT
);

CREATE UNIQUE INDEX ux_filelookup
  ON filelookup(path, type, ifnull(blockset_id, 0), meta_hash);

CREATE TABLE filesetentry (
  fileset_id INTEGER NOT NULL REFERENCES fileset(id) ON DELETE CASCADE,
  file_id    INTEGER NOT NULL REFERENCES filelookup(id),
  PRIMARY KEY (fileset_id, file_id)
);

CREATE TABLE blockset (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  length    INTEGER NOT NULL,          -- 文件字节数
  full_hash TEXT NOT NULL,
  UNIQUE (full_hash, length)
);

CREATE TABLE block (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  hash      TEXT NOT NULL,             -- base64url(SHA256)
  size      INTEGER NOT NULL,
  volume_id INTEGER NOT NULL REFERENCES remotevolume(id),
  UNIQUE (hash, size)
);

CREATE TABLE blocksetentry (
  blockset_id INTEGER NOT NULL REFERENCES blockset(id) ON DELETE CASCADE,
  idx         INTEGER NOT NULL,
  block_id    INTEGER NOT NULL REFERENCES block(id),
  PRIMARY KEY (blockset_id, idx)
);

CREATE TABLE blocklisthash (
  blockset_id INTEGER NOT NULL REFERENCES blockset(id) ON DELETE CASCADE,
  idx         INTEGER NOT NULL,
  hash        TEXT NOT NULL,
  PRIMARY KEY (blockset_id, idx)
);

CREATE TABLE deletedblock (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  hash      TEXT NOT NULL,
  size      INTEGER NOT NULL,
  volume_id INTEGER NOT NULL,
  UNIQUE (hash, size, volume_id)
);

CREATE TABLE indexblocklink (
  index_volume_id INTEGER NOT NULL REFERENCES remotevolume(id),
  block_volume_id INTEGER NOT NULL REFERENCES remotevolume(id),
  PRIMARY KEY (index_volume_id, block_volume_id)
);

-- 校验后修复的块级计划（单行，id 恒为 1）：verify 落盘，repair 复用。
-- 每次打开索引库都会幂等建表，老 v1 库平滑获得该能力，不引入 schema 版本升级。
CREATE TABLE IF NOT EXISTS repair_verify_plan (
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  signature  TEXT NOT NULL,  -- 卷集合签名 name|size|hash 的 SHA256
  created_at TEXT NOT NULL,  -- UTC RFC3339，超过 24h 视为陈旧
  payload    TEXT NOT NULL   -- JSON：坏卷缺失块(hash/size/ID)、goodKeys、卷元信息、关联 dindex
);
```

说明：

- `blockset_id` 为 `NULL` 表示目录/符号链接/空文件；空文件不建 blockset、不写块引用，恢复时创建空文件。
- `filelookup.meta_json` 保存平台元数据的规范化 JSON；`mtime_ns` 单独成列用于排序/展示，变更检测以 `meta_hash` 为准。
- 块是全局去重单位；`block(hash,size)` 唯一。
- blocklist 块也是普通块，存在 `block` 表里；`blocklisthash` 只记录文件 blockset 与 blocklist 块的顺序关系。
- 不设引用计数字段；删除时按“是否仍被 `blocksetentry` 或 `blocklisthash` 引用”判断存活。
- v1 建库时即创建 6 个二级索引：`ix_block_volume(block.volume_id)`、`ix_blocksetentry_block(blocksetentry.block_id)`、`ix_blocklisthash_hash(blocklisthash.hash)`、`ix_filesetentry_file(filesetentry.file_id)`、`ix_filelookup_blockset(filelookup.blockset_id)`、`ix_deletedblock_volume(deletedblock.volume_id)`，避免对账/删除时的 correlated SCAN。

## 7. 备份格式

### 7.1 全量任务

- 文件名：`{taskid}_{YYYYMMDD_HHMMSS}.zip`（本地时间）；严格正则 `^{taskid}_\d{8}_\d{6}(?:_\d+)?\.zip$`，任务 ID 前缀重叠的其他任务 zip 与 `*_notes.zip` 不作为本任务版本。
- 同秒冲突：已存在时追加 `_2`、`_3`，如 `dfk_20261208_030000_2.zip`。
- 任务锁：`Run` 在预检前获取 `{data-dir}/locks/{taskid}.lock`，持有到保留清理结束；启动清理与独立维护同样取锁，取不到则跳过并告警。
- 临时文件：`{zipname}.tmp`，写完 `fsync` 后原子改名为正式文件（Windows 失败重试/退避）。
- zip 内容：文件条目使用相对路径、`/` 分隔；目录条目不写（保持原项目行为）；文件 mtime 保留；通过 `zip.FileHeader.SetMode` 写入权限位（Linux 恢复时应用，Windows 忽略）。
- 符号链接：跟随（与原项目一致）；必须记录已访问目录的 inode/文件 ID，避免循环和重复遍历。
- 压缩：deflate，级别 `compression_level`（默认 6）。
- 平台：文件枚举使用 `fsutil` 的 `Lstat`/`ReadDir` 抽象；Windows 长路径、Linux 特殊文件跳过规则在 `fsutil` 内处理。
- 进度阶段：`scanning`（统计文件数/字节数）→ `compressing`（流式写入）→ `done`。
- 保留：`auto_delete=1` 且 `keep_count>0` 时，按 `{taskid}_*.zip` 的 mtime 倒序保留最新 N 个；启动时清理残留 `{taskid}_*.zip.tmp` 并执行同样清理。

### 7.2 增量任务卷

| 类型 | 文件名 | 位置 | 内容 |
|---|---|---|---|
| 数据卷 | `{taskid}_b{32位小写hex}.dblock.zip` | `{target}/dblock/` | `manifest.json` + 块条目 |
| 索引卷 | `{taskid}_i{32位小写hex}.dindex.zip` | `{target}/dindex/` | `manifest.json` + `vol/<dblock名>.json` + `list/<hash>` |
| 清单卷 | `{taskid}_{YYYYMMDD_HHMMSS}.dlist.zip` | `{target}/` | `manifest.json` + `fileset.json` + `filelist.json` |

临时目录固定为 `{target}/tmp/`；卷写入顺序为“临时文件 → fsync → 原子改名到类型子目录 → 索引库提交”。运行结束（成功、无变化、失败、取消）及修复作业结束后尝试删除空 `tmp/`，非空目录保留。

#### manifest.json

```json
{
  "format": "autobackup/1",
  "volume_type": "blocks",
  "task_id": "dfk",
  "source_os": "windows",
  "created_at": "2026-12-08T03:00:00Z",
  "blocksize": 1048576,
  "hash_algorithm": "SHA256",
  "compression": "zip"
}
```

`volume_type`：`blocks` / `index` / `files`。

#### dblock

zip 条目名 = `base64.RawURLEncoding(SHA256(block))`，条目内容 = 原始块字节（由 zip deflate 压缩）。manifest 之外不写别的文件。

#### dindex

- `vol/<dblock 文件名>.json`：

```json
{
  "volume": "dfk_b0123456789abcdef0123456789abcdef.dblock.zip",
  "volume_hash": "<整个 dblock 文件的 SHA256 base64url>",
  "volume_size": 52428800,
  "blocks": [
    {"hash": "<base64url>", "size": 1048576}
  ]
}
```

- `list/<blocklist hash 的 base64url>`：该 blocklist 块的原始内容（即若干 32 字节块哈希顺序拼接后的字节）。

#### dlist

- `fileset.json`：

```json
{
  "timestamp": "2026-12-08T03:00:00Z",
  "is_full": true,
  "file_count": 193391,
  "total_size": 147897548032
}
```

- `filelist.json`：数组，每个文件/目录/符号链接一条：

```json
{
  "path": "plugins/foo.jar",
  "type": "file",
  "size": 123456,
  "mtime_ns": 1765000000123000000,
  "mode": 420,
  "attrs": 32,
  "uid": 0,
  "gid": 0,
  "blockhash": "<base64url>"        // 0 < size <= blocksize 时存在
}
```

大文件（`size > blocksize`）用 `blocklists` 代替 `blockhash`：

```json
{
  "path": "world/region/r.0.0.mca",
  "type": "file",
  "size": 10485760,
  "mtime_ns": 1765000000123000000,
  "mode": 420,
  "attrs": 0,
  "uid": 1000,
  "gid": 1000,
  "blocklists": ["<base64url>", "<base64url>"]
}
```

目录：

```json
{"path": "plugins", "type": "dir", "size": 0, "mtime_ns": 1765000000123000000, "mode": 493, "attrs": 0}
```

符号链接：

```json
{"path": "link", "type": "symlink", "size": 0, "mtime_ns": 1765000000123000000, "link_target": "target"}
```

空文件：不写 `blockhash`/`blocklists`，`size=0`；恢复时创建空文件。

### 7.3 哈希与块算法

- 块大小默认 1 MiB；文件按块大小顺序切分，最后一块可小于块大小。
- 块哈希：SHA256(原始块字节)，base64url 无填充存储。
- 文件完整哈希：SHA256(整个文件内容)，用于 `blockset.full_hash`。
- blocklist：把所有数据块哈希的原始 32 字节按顺序拼接；按 `blocksize` 切分这个字节流，每段作为一个 blocklist 块，计算其块哈希并写入 dblock。
- 单块文件不需要 blocklist；多块文件的 dlist 只记录 blocklist 块哈希。
- 恢复时：dlist → blocklist 块 → 数据块哈希序列 → 数据块。
- 元数据 `meta_json`：规范化 JSON（字段固定顺序，平台不支持的字段写 0/空串，保证哈希稳定）：
  `{"type":"file","size":123,"mtime_ns":1765000000123000000,"mode":420,"attrs":32,"uid":0,"gid":0,"link_target":""}`
  `meta_hash = base64url(SHA256(meta_json 字节))`。元数据不单独做块存储，直接放在 dlist/`filelookup` 中（v1 简化）。
- 平台字段说明：`mode` 为 Unix 权限位（Windows 用只读位近似）；`attrs` 为 Windows 文件属性；`uid/gid` 仅 Unix 有效；`link_target` 仅符号链接有效。

## 8. 全量备份流程

状态机：`queued → scanning → compressing → finalizing → done | no_changes | cancelled | error`。

1. **预检**：源目录存在；目标目录不存在时创建（0755），存在时必须可写；任务未在运行；获取任务锁。
2. **扫描**：递归遍历源目录，应用深度、include/exclude 文件正则与 exclude_dir 文件夹规则；命中 exclude_dir 的目录整棵子树不扫描；统计文件数、总字节数；读取失败的文件记 warning 并跳过。
3. **压缩**：再次遍历收集文件清单，按文件并行压缩（单个任务内 worker 数 = CPU 核数，多任务并发时各自使用全部核）；压缩结果由单一写线程按遍历顺序写入 `.tmp` zip。单任务并行压缩缓冲上限 128 MiB，原始大小超过 64 MiB 的文件改为由写线程流式顺序压缩。每写一个文件更新进度；文件被占用/无权限时跳过并 warning。
4. **落盘**：关闭 zip、`fsync`、原子改名为正式文件。
5. **清理**：`auto_delete` 开启时按 mtime 保留最新 `keep_count` 个；记录本次运行到 `run_history`。
6. **取消**：任意阶段收到取消 → 关闭 zip、删除 `.tmp`、状态 `cancelled`；不影响已有备份。
7. **启动清理**：删除 `<target>/{taskid}_*.zip.tmp`；执行一次 keep_count 清理。

并行压缩使用预压缩条目写回（`zip.Writer.CreateRaw`），条目内容、名称、mtime、权限位、压缩级别与顺序压缩一致；每个任务独立使用 128 MiB 缓冲上限，内存峰值不随单个备份的总大小增长（多个全量任务并发时各自独立计数）。

日志节奏（与原项目一致）：

- `[扫描] 正在统计文件: <source>`
- `[扫描] 完成，共 N 个文件，总大小 X MB`
- `[压缩] 准备中...`
- 每 3 秒：`[压缩] done/total 文件, pct%, <相对路径>`
- 每 1 秒：`[遍历] <目录>`
- 跳过：`跳过文件 <相对路径>: <错误>`
- 结束：`[<taskid>] 完成 — N files, 用时 X, <输出路径>`

## 9. 增量备份流程

一次运行 = 一个新版本（完整快照）。未变化文件只在新版本登记引用，只有新增/变化的块写入新卷。

状态机：`queued → precheck → scanning → processing → sealing → finalizing → retention → compacting → done | no_changes | cancelled | error`。

### 9.1 预检

- 打开/创建索引库；校验 `blocksize`、`hash_algorithm`、`format_version` 与库中记录一致；不一致直接报错，不猜测。
- 校验源目录存在、目标目录可写、任务锁可用。目标目录不存在时：索引库没有版本则创建；索引库已有版本则视为备份盘未挂载或路径错误，直接报错并清理刚创建的空目录。
- 读取上一个 `fileset`（最新版本）及其 `filesetentry`，建立 `path → filelookup` 映射。
- 核对上一版本引用的 dblock 卷是否仍在目标目录：
  - 全部存在 → 复用旧版本，按正常增量流程；
  - 任一缺失 → 本次重新基线：忽略上一版本的 `filelookup`/`blockset` 复用，所有文件重新读取切块；块查重只复用所属卷文件仍存在的块，缺失卷里的块重新上传并把 `block.volume_id` 改挂到新卷；成功后生成完整新版本，并在 warning 中记录缺少的卷数与示例。旧版本记录保留，但恢复会因缺卷失败。
- 清理 `<target>/tmp` 下本任务的残留临时卷（单实例前提下）。

### 9.2 扫描与变化检测

递归遍历源目录：

- 应用 `depth`、include/exclude 文件正则与 exclude_dir 文件夹规则（与全量同一套语义）；exclude_dir 命中后整棵子树不扫描、不记录目录条目。
- `exclude_dir` 匹配相对目录路径（无结尾 `/`，区分大小写）：`^map$` 只排除源目录根层的 `map`，`(^|/)map$` 排除任意层级的 `map`。
- 对每个条目 `lstat`（不跟随符号链接）；记录 `type/size/mtime_ns/mode/attrs/uid/gid/link_target`。
- 计算 `meta_hash`；元数据字段由 `fsutil` 按平台收集。
- Unix socket、FIFO、设备文件跳过并计入 warning；非 UTF-8 文件名跳过并计入 warning。
- 与上一版本同路径条目比较：`type`、`size`、`meta_hash` 全部相同 → 未变化，复用旧 `filelookup.id`。
- 不存在于上一版本 → 新文件。
- 上一版本存在但本次未扫描到 → 视为删除（不写入新版本）。

### 9.3 处理变化文件

对每个新增/变化文件：

1. 打开文件，按 `blocksize` 顺序切块；同时计算完整文件 SHA256。
2. 对每块计算 SHA256；查 `block(hash,size)`：
   - 命中且块所属 dblock 卷文件仍存在 → 复用 `block.id`，不写数据。
   - 命中但所属卷文件已缺失（重新基线场景）→ 重新上传，提交时用 `UpdateBlockVolume` 把该块记录改挂到新卷。
   - 未命中 → 写入当前 dblock writer；记录待提交的块。
3. 多块文件：生成 blocklist 流，按 `blocksize` 切分，将每个 blocklist 块按普通块处理（查重/写入），并在 `blocklisthash` 记录顺序。
4. 文件级去重：查 `blockset(full_hash,length)`；命中则复用 `blockset.id`（即使路径/元数据不同）。
5. 写入/复用 `filelookup`，加入本次 fileset 的待写列表。

增量文件处理为串行（当前没有 worker pool），dblock 写入、索引库写入、fileset 组装保持单写者；Chunker 复用读取缓冲避免逐文件分配。

### 9.4 封卷

- 当前 dblock 的压缩后大小达到 `dblock_size - blocksize` 时封卷：
  1. 关闭 zip、fsync、原子改名为最终 dblock 文件名。
  2. 写对应 dindex（临时文件 → fsync → 改名）。
  3. 在索引库事务中：插入 `remotevolume`（blocks、index）、`block` 行、`indexblocklink`；提交。
- 运行结束或取消时，把未满的 dblock 按同样流程封卷（取消时不封卷，直接删除临时文件）。

### 9.5 收尾

- 若有任何新增/修改/删除：
  1. 写 `dlist`（临时文件 → fsync → 改名）。
  2. 索引库事务：插入 `remotevolume`（files）、`fileset`、`filesetentry`；提交。
  3. 更新 `run_history` 和 `task_state`。
- 若无变化：
  - 不创建新版本、不写 dlist；记录 `no_changes`；删除本次产生的临时块卷（如有）。
- 每次增量备份成功后都执行 `retention`（如配置了保留策略）和按需 `compact`；两者失败只记 warning。

### 9.6 失败与取消

- 失败/取消发生在 fileset 提交前：
  - 删除本次写出的临时卷；
  - 回滚未提交事务；
  - 删除本次已提交但尚未被任何 blockset 引用的 `block` 行（按本次 run 记录的 volume/block id）；
  - 旧版本保持可用。
- 崩溃恢复：启动时执行第 12 节对账。

## 10. 保留、删除与 compact

### 10.1 保留策略（增量）

- `keep_versions > 0`：保留最新 N 个版本。
- `keep_time` 非空：保留 `now - keep_time` 之后的版本；支持 `Nm/Nh/Nd`（如 `30d`）。
- 两者同时配置时：满足任一条件即保留（即“更宽松”的并集）；最新版本永远保留。
- 未配置任何策略：保留全部版本。

### 10.2 删除版本

删除一个 `fileset`：

1. 删除 `filesetentry`、`fileset` 行、对应 dlist 文件与 `remotevolume` 行。
2. 删除不再被任何 `filesetentry` 引用的 `filelookup`。
3. 删除不再被任何 `filelookup` 引用的 `blockset`，以及其 `blocksetentry`、`blocklisthash`。
4. 把不再被 `blocksetentry` 引用、也不匹配任何 `blocklisthash.hash` 的 `block` 行复制到 `deletedblock`，然后从 `block` 删除。

### 10.3 compact

执行时机：每次增量备份成功后自动执行一次按需 compact（在 `retention` 之后）。compact 失败只记 warning，不影响已完成的备份与已有版本；任务锁被其他实例占用时跳过。

候选筛选（统一一条路线，不再有互斥分支）：一个 dblock 入选当且仅当满足任一条件：

1. **空卷**：存活块数为 0；
2. **有死块**：存在不再被任何 blockset 引用的块（`wasted > 0`）；
3. **未封满**：磁盘实际文件大小 < `dblock_size - blocksize`（留一个块的容差，按磁盘实际大小判断，不按索引记录大小）。

已满且干净的卷不碰。**满卷判定**：`size >= dblock_size - blocksize` 即算满，不要求精确等于 `dblock_size`（例如 `dblock_size = 512MiB` 时约 511MiB 以上都算满）。

候选数下限：包级常量 `minCompactVolumeCount = 2`（写死，不提供设置）；候选卷不足 2 个时本次不做任何处理。

处理：

1. 所有候选卷的存活块按卷创建时间从老到新混合排序，依次写入新 dblock，按当前 `dblock_size` 装填，尽量写满一卷；末尾装不满的零头单独封成小卷保留（下次备份后仍可能入选）。
2. 死块直接丢弃，不迁移。
3. 写新 dindex；单个事务登记新卷与 `indexblocklink`，用 `UpdateBlockVolumes` 批量迁移 `block.volume_id`，并删除死块与旧卷记录。
4. 事务提交后才删除旧的 dblock/dindex 文件；提交前失败或取消只清理本次写出的新卷，旧卷与索引保持不变。
5. 块 ID/hash/size 不变；全程使用临时文件 + 原子改名，删除旧文件前先释放读句柄，避免 Windows 上文件被占用。

v1 不实现 `retention-policy` 的复杂时间框架，只支持 `keep_versions` + `keep_time`。

## 11. 调度与并发

### 11.1 计划解析

- `HH:MM` 或 `HH:MM,HH:MM,...`：每天一个或多个固定时间（本地时区）。服务端落库前规范化为按时刻升序、去重的逗号串（无空格）；逗号串不能与间隔写法混写，空项/非法时刻报错。
- `Nm/Nh/Nd`：从上次运行/启动时间起算的间隔。
- `schedule_days`：仅对固定时间有效，对所有时间点统一生效；`all` 或 `1,3,5`（1=周一，7=周日）。
- 间隔任务：创建后首次运行立即执行，之后按间隔。
- 固定任务：在所有候选时刻中取最早的未来运行时间；启动时若 `next_run` 已过且在 10 分钟容差内，立即补跑一次；超过容差则顺延到下一个有效时刻。多个时刻的补跑只入队一次。

### 11.2 队列

- 全局队列，任务按入队顺序派发；每个任务在独立 goroutine 中执行，不设并发上限。
- 同一任务永不并发；任务锁继续防止跨进程重复运行。
- 手动运行：若任务未在队列/运行中，入队；否则忽略。
- 取消：运行中设置 `context.CancelFunc`；排队中从队列原子移除。
- 恢复任务优先于备份任务入队；恢复前暂停调度并等待运行中的备份结束。

### 11.3 防重复

- 任务锁文件 `{data-dir}/locks/{taskid}.lock`（`fsutil.Lock`：Unix `flock` / Windows `LockFileEx`），运行结束释放。
- 应用单实例锁 `{data-dir}/backupd.lock`，进程生命周期内持有。
- 调度触发与手动触发共用同一队列去重逻辑。

## 12. 启动对账

程序启动时对每个增量任务执行：

1. 删除 `<target>/tmp` 下本任务的残留临时卷。
2. 扫描目标目录中的卷文件，与 `remotevolume` 对比：
   - DB 有记录、磁盘缺失 → 标记 `state=missing`，日志 error；磁盘文件重新出现且大小匹配（或记录 size=0）时在同一事务里批量改回 `uploaded`。
   - 磁盘有文件、DB 无记录 → 记录 warning，不自动删除（可能来自中断的运行）；提供后续 `verify` 命令处理。
3. 清理逻辑孤儿：`block` 行若既不被 `blocksetentry` 引用，也不匹配任何 `blocklisthash.hash` → 按 500 个一批移到 `deletedblock`。
4. `remotevolume.state=temporary` 的行：删除对应记录与临时文件。
5. 全部处理结束后尝试删除空的 `<target>/tmp`（`os.Remove`，非空忽略），用于 pending 清单清空后的收尾。
6. 全量任务：删除 `{taskid}_*.zip.tmp`，执行 keep_count 清理；目标目录不存在时跳过。

## 13. 日志规范

- 文件：进程启动时创建 `logs/YYYY.M.D_HHMM.log`（月/日不补零，时/分两位补零，与参考实现 `strftime("%H%M")` 一致）；同分钟冲突追加 `_2`。
- 头部：

```text
# 启动时间 2026-12-08 12:00:00
# 日志文件 2026.12.8_1200.log

```

- 正文：`[HH:MM:SS] [LEVEL] msg`，立即 flush。
- 控制台副本：输出直连终端且支持 ANSI 时按级别着色（trace/debug 灰、info 青、warn 黄、error 红）；文件与内存日志保持纯文本。
- 尾部：`# 关闭时间 2026-12-08 12:30:00`。
- 级别：`TRACE/DEBUG/INFO/WARN/ERROR`，由 `log.level` 控制。
- 内存环形缓冲 500 行，供 WebUI SSE 推送；历史日志从 `logs/*.log` 读取（最近 10 个文件 / 2MB / 5000 行窗口，分页返回）。
- 备份日志内容：
  - 全量：见第 8 节。
  - 增量：`[扫描]`、`[切块]`、`[去重]`、`[写卷]`、`[保留]`、`[压缩]`、`[恢复]`。
  - 每次运行结束：`[<taskid>] 完成 — N files, 用时 X, <产物或版本>`；无变化：`[<taskid>] 无变化，跳过新版本`。

## 14. WebUI 与 API

### 14.1 页面

| 路由 | 页面 | 内容 |
|---|---|---|
| `/` | 主页 | 备份/恢复快捷卡片、我的备份列表（每个任务独立卡片，操作固定在标题行右侧；增量任务操作行提供“校验修复”；卡片可拖动排序，位置持久化到 `tasks.sort_order`）、空状态大按钮 |
| `/tasks/new` | 新建任务 | 先选类型 → 4 步向导 |
| `/tasks/:id/edit` | 编辑任务 | 同一向导，预填现有配置 |
| `/restore` | 恢复 | 任务 → 版本与内容 → 目标 → 执行；目标步骤用“原路径 → 新路径”映射；执行页可选正常恢复、导出 zip 到恢复目录或浏览器下载；有备份运行/排队时禁止提交恢复 |
| `/system` | 系统状态 | 运行中任务、任务队列、CPU/内存/网络/源读取曲线、服务器运行时信息 |
| `/logs` | 日志 | 全局/按任务、级别过滤、实时追加 |
| `/settings` | 设置 | Web、日志、导入/导出 |
| `/about` | 关于 | 版本、构建信息、链接 |

所有页面右下角固定显示系统状态入口与通知铃铛；警告集中在通知面板中，有新警告时自动展开。

主页任务卡片支持多个任务同时展开，展开/收起使用高度过渡；页面切换、向导/恢复步骤切换、确认弹窗、通知面板和按钮使用轻量过渡动画，不改变任何操作语义。

**国际化**：全部界面文案支持简体中文 / English，由 `web/src/i18n` 轻量实现（`t(key, params)`、`locale`、`setLocale`，无第三方依赖）；语言偏好存 `localStorage`（键 `autobackup-locale`），首次访问跟随浏览器语言（`zh*` → 简体中文，其余 → English）。字典按模块拆分到 `web/src/i18n/locales/` 的 `zh-*` / `en-*` 分片，key 采用 `模块.名称`，中英分片 key 集合必须一一对应。设置页提供语言切换卡片（`#settings-language`）。后端日志、任务名、路径等用户数据不翻译。

### 14.2 任务向导（4 步）

1. **General**：名称、任务 ID、类型（full/incremental）、启用开关。
2. **Source Data**：源目录、目录深度、include/exclude 文件正则、exclude_dir 文件夹正则（chip 输入；可从源目录选择文件夹自动生成规则）。
3. **Destination**：备份目录、压缩级别；增量额外显示块大小、dblock 大小。
4. **Schedule & Options**：可添加多个运行时间（逐条添加/删除，升序去重）或改用间隔、星期过滤、启用计划；保留策略（full → `auto_delete`、`keep_count`；incremental → `keep_versions`、`keep_time`）。compact 为备份后自动执行的按需整理，不提供阈值设置。

保存前在服务端重新校验全部字段；错误定位到具体步骤并返回字段路径。服务端错误里的 `step` 仍按原始 1–5 编号，前端把计划/选项两步合并映射到向导第 4 步。

### 14.3 API

统一前缀 `/api`，JSON，`Cache-Control: no-store`。成功 `{"ok":true,...}`，失败 `{"ok":false,"error":"..."}`。
所有非 GET/HEAD/OPTIONS 的 `/api` 请求做同源校验：`Sec-Fetch-Site: cross-site` 或 Origin/Referer 的 host 与请求 Host 不一致时返回 403；无 Origin/Referer 的 curl/脚本请求保留可用（自用/内网部署场景）。
内部错误统一返回 500 + 通用中文提示，原始错误只写日志；校验/冲突/未找到分别返回 400/409/404。

| 方法 | 路径 | 用途 |
|---|---|---|
| GET | `/api/version` | 版本信息 |
| GET | `/api/state` | 全量状态快照 |
| GET | `/api/events` | SSE 状态流（0.5s 或事件触发） |
| GET | `/api/system` | 进程与机器资源信息（启动时间、uptime、数据目录、监听地址、Go 运行时、CPU/内存、网络收发速率、任务/警告计数） |
| GET | `/api/tasks` | 任务列表 |
| POST | `/api/tasks` | 新建任务 |
| GET | `/api/tasks/{id}` | 任务详情 |
| PUT | `/api/tasks/{id}` | 更新任务 |
| PUT | `/api/tasks/order` | 批量保存任务显示顺序（`{"ids":[...]}`），单事务写入 `sort_order` |
| DELETE | `/api/tasks/{id}` | 删除任务；`delete_data=1` 时同时删除整个备份文件夹与索引库，否则两者都保留 |
| POST | `/api/tasks/{id}/run` | 立即运行 |
| POST | `/api/tasks/{id}/cancel` | 取消运行/排队 |
| POST | `/api/tasks/run` | 批量运行 |
| POST | `/api/tasks/cancel` | 批量取消 |
| GET | `/api/tasks/{id}/versions` | 增量版本列表 |
| GET | `/api/tasks/{id}/files` | 版本文件树（`version`、`path`）；按当前目录的直接子项分页，`total` 为子项数、`records_total` 为含所有层级的记录数 |
| GET | `/api/tasks/{id}/export` | 导出单个版本为 zip（全量 `version` / 增量 `version_id`） |
| POST | `/api/tasks/{id}/restore` | 启动恢复任务 |
| POST | `/api/restore/scan` | 扫描自定义备份目录，返回可继续使用的恢复源 |
| GET | `/api/restore/{jobid}` | 恢复进度 |
| POST | `/api/restore/{jobid}/cancel` | 取消恢复/导出作业 |
| POST | `/api/repair/{jobid}/cancel` | 取消校验/修复作业 |
| GET | `/api/repair/{jobid}` | 校验/修复作业进度与报告 |
| POST | `/api/tasks/{id}/repair` | 启动增量任务校验/修复（`mode=verify|repair`） |
| GET | `/api/tasks/{id}/orphans` | 分析目标目录中索引库未记录的卷 |
| POST | `/api/tasks/{id}/rebuild` | 从目标目录的 dlist/dindex/dblock 重建索引库 |
| POST | `/api/tasks/{id}/orphans/cleanup` | 隔离或删除未记录的卷（`mode=quarantine|delete`） |
| POST | `/api/tasks/{id}/versions/{vid}/delete` | 删除版本（P4） |
| GET | `/api/logs` | 历史日志（task/level/limit/offset，返回 date/total/has_more） |
| GET | `/api/settings` | 全局设置 |
| PUT | `/api/settings` | 更新设置（返回 restart_required） |
| GET | `/api/config/export` | 导出任务为 YAML |
| POST | `/api/config/import` | 从 YAML 导入任务（手动触发） |
| GET/POST | `/api/fs/list` | 目录浏览（Windows 盘符 / Linux 根目录，由 `fsutil` 提供） |

`POST /api/tasks/{id}/restore` 的 `export_zip=true` 表示不展开恢复文件，而是把整个版本打包成 zip 写入 `target_dir`；作业响应中的 `export_zip`、`exported`、`output_path` 描述导出结果。浏览器下载仍使用 `GET /api/tasks/{id}/export`。有备份正在运行或排队时，恢复提交返回 409。

自定义恢复源使用 `custom:<token>` 作为任务 ID，复用 `/api/tasks/custom:<token>/{versions,files,export,restore}`；token 由 `POST /api/restore/scan` 返回，只保存在服务端内存中，重启后需重新扫描。

`/api/system` 的采样由服务端从进程启动起独立执行，每秒一次，内存中保留最近 5 分钟（约 300 个点）。
响应中的 `history` 数组按时间正序返回这些点（`time` 为毫秒时间戳，含 CPU/进程 CPU/进程内存/Go 堆/网络收发/源读取），
浏览器切到后台、刷新页面或重新打开时都能直接回填曲线，不依赖前端定时器是否被节流。

#### 校验与坏卷修复

主页任务详情里的“校验与修复”只对 incremental 任务开放。作业串行执行，开始前暂停调度器、等待运行中的备份并获取任务锁。
任务正在备份或排队时拒绝开启校验修复（HTTP 409），前端对应按钮同时禁用；校验修复也不会与恢复作业并发执行同一任务。

- `mode=verify`：只读校验，不改任何卷或索引库（除了写入块级修复计划表 `repair_verify_plan`）；索引库不存在时返回不可用错误，绝不新建空库。校验结束后把坏卷缺失块、goodKeys、卷元信息与卷集合签名落盘到该表，供后续“校验后修复”复用。
- `mode=repair`：先校验，再重建缺失/损坏的 dindex 与 dlist；校验 dblock 时同时检查 manifest 与整体大小/哈希，块可读但索引记录陈旧时重算并更新 `remotevolume`；对坏 dblock，汇总所有坏卷的缺失块后只扫一次源目录，按哈希补回并写入新卷。请求体可选 `reuse_last_verify=true`（“校验后直接修复”按钮自动带上）：repair 先尝试复用上次 verify 落盘的计划，命中时跳过整轮卷校验与重复 dindex 哈希；签名不匹配、计划超过 24h TTL 或卷文件 stat 不一致时自动回退完整校验。修复成功后删除计划，不传该字段时保持原有全量扫描行为。
- 进度分母固定为实际会校验的卷数（被版本引用的 dlist + 有块记录的 dblock + 去重后的 dindex + 1 个收尾名额），扫描过程中只递增 done，保证 done ≤ total；最后一个卷校验完成后停在收尾名额上，直到作业真正完成才到 100%。同一 dindex 被多个 dblock 引用时只整文件读取+哈希一次。
- 报告列出坏卷、受影响文件/版本、已恢复块、未恢复块和不可恢复文件；无法从源目录找回的历史块不会被伪造为成功。manifest 缺失/损坏且无法自动修复的卷单列在 `unrepairable_volumes` 并写入 Errors，不再反复报坏。Warnings/Errors 最多保留 500 条并附截断计数。被替换下来的坏/陈旧卷文件移动到 `{target}/corrupt-YYYYMMDD_HHMMSS/` 保留，不再留在 dblock/dindex 布局中。
- `internal/backup/incr/verifytest` 是仅测试使用的参考校验实现；生产校验统一走 repair 引擎。

作业状态与报告通过 `/api/repair/{jobid}` 轮询；取消只终止后续处理，已提交的卷和索引事务保持原子一致。

#### 未记录的卷、索引重建与清理

写卷顺序是“卷文件原子改名 → 索引库事务提交”，进程被强杀、索引库被重建或旧任务残留都可能在目标目录留下索引库没有记录的卷。处理规则：

- 启动对账不再逐文件刷 WARN，改为每个任务一条汇总（数量、dlist/dblock/dindex 分布、总大小）。对账处理结束（pending 清单清空后）会尝试删除空的 `{target}/tmp`；目录不存在、非空或不是目录时保留。
- 写卷前把“已落盘、尚未记账”的卷名写入 `{target}/tmp/{taskid}.pending.json`；正常提交后移除。启动对账读取该清单，删除仍未被索引库记录的残留（已记账或文件名不合法的条目跳过），并删除清单。该清单是唯一会被自动删除的未记录卷来源。备份/修复运行结束时（成功、无变化、失败、取消）同样尝试删除空的 `tmp`，非空目录保留。
- `GET /api/tasks/{id}/orphans` 只读分析，返回 `items`、`others`、`by_type`、`total_size`、`others_size`、`recoverable`（未记录 dlist 数量）与 `blocked_reason`。每个条目包含 `name`、`rel`、`type`、`size`，`rel` 始终是相对目标目录的路径（根文件就是文件名，dblock/dindex 形如 `dblock/x.dblock.zip`）。分类规则：
  - 正式未记录卷（`items`）：文件名能被 `volume.Classify` 识别、匹配本任务前缀，且实际位于 `volume.SubdirForVolume` 给出的子目录（根目录只认 dlist，`dblock/` 只认 dblock，`dindex/` 只认 dindex），同时索引库未记录。
  - 其他文件（`others`）：根目录、`dblock/`、`dindex/` 下其余全部普通文件，包括其他任务卷、命名不合法、放错子目录的卷和普通文件；`type` 能识别卷类型时保留 `dlist`/`dblock`/`dindex`，否则为 `other`。已记录名字出现在错误子目录时属于磁盘上的错位副本，也进入 `others`（不因名字已记录而忽略）。
  - `by_type`、`total_size`、`recoverable`、`blocked_reason` 只统计 `items`；`others_size` 是 `others` 的总大小。
- `POST /api/tasks/{id}/rebuild` 调用 `rebuild` 引擎：在 `index/.{taskid}.rebuild-{jobid}.db` 生成新库，成功后旧库（含 `-wal/-shm/-journal`）改名为 `{taskid}.db.bak-YYYYMMDD_HHMMSS`，再原子启用新库；失败或取消不动旧库。目标目录中的所有 dlist 版本都会被恢复。
- `POST /api/tasks/{id}/orphans/cleanup`：`mode=quarantine` 把目标移入 `{target}/orphan-YYYYMMDD_HHMMSS/`（可手动还原），`mode=delete` 彻底删除。隔离保留相对目录结构（`orphan-<时间戳>/dblock/x.dblock.zip`，根文件仍是 `orphan-<时间戳>/x.dlist.zip`），需要时创建父目录；删除模式删除 `rel` 指向的实际文件。请求体字段与选择语义：
  - `names`：只处理点名的 `items`（卷名）；为空且 `others` 也为空时处理全部 `items`（受 dlist 保护约束）。
  - `others`：只处理 `report.others` 中精确匹配的 `rel`；`names` 为空时只处理这些文件，绝不顺带处理 `items`；`names` 非空时可同时带 `others`。客户端传来的未知 `rel` 一律跳过（服务端只使用本次分析结果，防止路径穿越）。
  - 两种选择都为空（或全部跳过）时返回 409（`ErrNothingToClean`）。`allow_dlist=true` 表示用户已确认连同未记录 dlist 一起处理；本次会处理 `items`（点了 `names`，或两者都为空）且存在未记录 dlist 时，不带该字段返回 409；只处理 `others` 时不受 dlist 保护约束。
- 只存在未记录 dblock/dindex（没有 dlist）时无法重建索引，界面只提供隔离/删除；存在 dlist 时同时提供“尝试重建 / 仅移动到隔离目录 / 删除”三个选项。
- 卷名严格校验：dblock `_b{32 位小写 hex}`、dindex `_i{32 位小写 hex}`、dlist `_YYYYMMDD_HHMMSS[_N]`。对账、重建、未记录卷分析、pending 清理统一使用 `volume.MatchTaskName`；同秒冲突的 `_N` dlist 必须被识别。
- 三个接口都要求 incremental 任务空闲：任务运行/排队时分别返回 409；重建与清理作业与校验/修复共用串行队列、调度器暂停和任务锁。

`/api/state` 载荷：

```json
{
  "tasks": [{"id":"dfk","name":"dfk","type":"incremental","schedule":"02:00","source":"L:\\mc\\dfk","next_run":"2026.12.8 2:00","status":"idle","last_run":"3:00:02","last_elapsed":"12.3m"}],
  "active": [{"task_id":"dfk","phase":"processing","files_total":1000,"files_done":120,"bytes_total":123,"bytes_done":45,"current_file":"world/level.dat","read_speed":0,"write_speed":0,"output_path":""}],
  "logs": [{"time":"03:00:00","level":"info","msg":"..."}],
  "warnings": ["..."],
  "message": "本次任务结束...",
  "error_count": 0,
  "warning_count": 0
}
```

`read_speed` / `write_speed` 由 `state.Bus.UpdateActive` 按两次进度采样的 `bytes_done` / `bytes_written` 增量计算，带指数平滑；阶段变化时归零。全量写速按 zip 压缩后字节、增量写速按上传到 dblock 的块字节统计，恢复任务读写按已恢复字节统计；系统状态页的“源读取”直接汇总当前运行任务的 `read_speed`。

## 15. 恢复

提交恢复前必须确认：

- 恢复目标不能与任务备份目标相等、位于备份目标内，或包含备份目标（含大小写折叠与符号链接解析后的真实路径）。
- 有备份正在运行/排队时拒绝恢复（409）；删除任务或删除版本时，如果该任务有排队/运行中的恢复、导出、校验/修复/重建/清理作业，也拒绝并返回 409。
- 删除任务数据（`delete_data=1`）前解析目标真实路径，并检查它不能与数据目录、源目录、其他任务的 target/source 相等或互为祖先/后代。

### 15.1 全量恢复

- 列出 `<target>/{taskid}_*.zip`，按 mtime 倒序。
- 选择 zip → 解压到目标目录；冲突策略：`overwrite` / `skip` / `rename`。
- 路径安全：**归档条目名**拒绝绝对路径、`..`、Windows 盘符、UNC；由 `fsutil.NormalizeArchiveName` 按平台规范化（Windows 把 `\` 视为分隔符，Linux 保留 `\` 作为文件名字符）后，再转本机路径并用 `filepath.IsLocal` 校验，解压后路径必须位于目标目录内。恢复**目标目录**本身在 Windows 可为盘符/UNC/长路径，由前端按绝对路径规则校验。
- 恢复文件 mtime；目录按需创建。

### 15.2 增量恢复

1. 选择任务与版本（`fileset`）。
2. 浏览文件树：按 `filelookup.path` 的父目录聚合，支持分页/搜索。
3. 选择恢复范围（整版本 / 目录 / 单个文件）。
4. 选择目标目录与冲突策略。
5. 解析 blockset：
   - 单块文件：`blockhash` → `block` → dblock。
   - 多块文件：`blocksetentry` 给出块顺序；按 `block.volume_id` 分组读取 dblock。
   - 块读取后校验 SHA256；不一致则该文件失败并记录 error。
6. 写入临时文件 → fsync → 原子改名；恢复 `mtime/mode/attrs`；符号链接按 `link_target` 重建（失败则告警）。
7. 恢复任务进入队列且优先于备份；进度通过 `/api/events` 推送。

### 15.3 跨平台恢复规则
- 路径：清单内 `/` 转本机分隔符（Windows 把 `\` 视为分隔符，Linux 保留 `\` 作为文件名字符），再用 `filepath.IsLocal` 校验；拒绝绝对路径、`..`、UNC；盘符只在 Windows 拒绝，Linux 允许 `C:foo` 形式的合法文件名。
- Windows：额外检查保留名（`CON/NUL/COM1...`）、非法字符、结尾点/空格、260 字符长路径；对本次恢复涉及的文件检测大小写冲突（`strings.EqualFold`），祖先目录大小写冲突同样跳过并告警。
- Linux：检查单段文件名长度、非 UTF-8 字节；非法项跳过并写入恢复报告。
- 元数据映射：

| 源 → 目标 | 处理 |
|---|---|
| Windows → Windows | 恢复 attrs 与 mtime |
| Linux → Linux | 恢复 mode、mtime；root 时恢复 uid/gid，非 root 告警 |
| Windows → Linux | 忽略 attrs/uid/gid；只读文件映射为 0444，其余 0644；恢复 mtime |
| Linux → Windows | 忽略 uid/gid/attrs；无写权限的文件设置只读属性；恢复 mtime |

- 全量 zip：优先使用 zip 条目中的 Unix mode；缺失时按上表默认值处理。
- 符号链接：按 `link_target` 重建；Windows 权限不足时告警并跳过，不中断整体恢复。
- 恢复报告：汇总“非法文件名跳过、权限不足、哈希不匹配、符号链接失败、属主未恢复”等条目，UI 可查看。
- 任何情况下不得写到目标目录之外；冲突策略只作用于目标目录内的已存在文件。

### 15.4 导出版本为单个 zip

- 全量任务：直接流式下载目标目录中的原始 zip，不重新打包。
- 增量任务：按 fileset 读取 dlist/索引库/dblock，逐条写出独立 zip：
  - 目录以 `/` 结尾写空条目；符号链接写 `os.ModeSymlink` 条目和 link target；普通文件按块顺序写入并校验单块 SHA256 与整文件 SHA256。
  - zip 内路径保持版本内相对路径，不复刻恢复目标，也不修改备份卷。
- 导出只读；不写入索引库，不影响增量去重存储。
- 全量下载沿用原 zip 文件名；增量使用 `{taskid}_{YYYYMMDD_HHMMSS}.zip`。

### 15.5 自定义恢复目录

未注册为任务的备份目录也可以直接恢复：

- 恢复页第 1 步可在“已注册任务”和“自定义恢复目录”之间切换；选择或输入目录后扫描。
- 扫描只读取目录顶层的卷文件，按文件名推断任务前缀：
  - 存在 `{id}_{YYYYMMDD}_{HHMMSS}.dlist.zip` → 增量备份；同一目录只允许一个任务前缀，且不能同时存在全量 zip。
  - 存在 `{id}_{YYYYMMDD}_{HHMMSS}.zip`（排除 dblock/dindex/dlist）→ 全量备份。
- 增量目录使用 `rebuild` 引擎在 `{data-dir}/restore-cache/{token}/` 重建临时索引；同一目录再次扫描按 dlist 的名称/大小/mtime 签名复用缓存。服务启动时清空整个缓存目录。
- 扫描返回 `{id, path, kind, task_id}`；后续版本列表、文件树、导出与恢复都使用 `custom:<id>` 作为任务 ID，恢复作业从缓存索引读取版本并只读访问该目录的卷。
- 自定义恢复作业同样在备份运行时拒绝提交（409）、暂停调度器并使用推断任务 ID 的任务锁；版本删除对自定义来源不开放。
- 恢复目标不能等于自定义备份目录；作业日志与普通恢复一致。
- 索引库丢失时，优先用任务的“校验与修复 → 重建索引”恢复历史版本；自定义恢复目录用于任务配置已删除或备份目录来自其他机器的场景。

## 16. 阶段计划

> 每一步（Px-y）都是一个可验收、可提交、可推送的单元。主代理按依赖关系并发派发无冲突任务。

### P0 地基

| ID | 任务 | 交付物 |
|---|---|---|
| P0-1 | Go module、入口、参数、版本信息 | `go.mod`、`cmd/autobackup/main.go`、`internal/version` |
| P0-2 | 应用库、迁移、设置/任务 DAO 骨架 | `internal/config/` |
| P0-3 | 文件日志、内存日志、状态广播 | `internal/logfile/`、`internal/state/` |
| P0-4 | 调度器骨架、队列、取消、计划解析 | `internal/scheduler/` |
| P0-5 | HTTP 服务、SSE、占位 UI、embed | `internal/web/`、`web/dist/index.html` |
| P0-6 | P0 测试与构建脚本 | 单元测试、`scripts/build.ps1`、`scripts/build.sh` |
| P0-7 | 平台抽象层：元数据、锁、长路径、目录 sync、文件系统根 | `internal/fsutil/` |
| P0-8 | 双端交叉编译检查 | `GOOS=windows/linux go build ./...` 脚本与结果 |

**退出条件**：`go build ./...`、`GOOS=windows GOARCH=amd64 go build ./...`、`GOOS=linux GOARCH=amd64 go build ./...` 均通过；程序启动生成日志；浏览器打开占位页；`/api/state` 返回任务与日志；调度器能触发/取消一个 dummy 任务；`go test ./...` 通过。

### P1 全量与任务管理

| ID | 任务 | 交付物 |
|---|---|---|
| P1-1 | 全量引擎（扫描、zip、进度、保留、启动清理） | `internal/backup/full/` |
| P1-2 | 任务 CRUD、校验、运行历史 API | `internal/config/`、`internal/web/` |
| P1-3 | 前端外壳、任务列表、全量任务表单、进度/日志面板 | `web/src/` |
| P1-4 | 全量集成测试 | `internal/backup/full/*_test.go` |
| P1-5 | 双端全量验证（Windows + Linux/CI） | 测试记录 |

**退出条件**：通过 UI 创建 full 任务并运行；产物命名/内容/日志格式符合规格；过滤与深度生效；取消删除 `.tmp`；keep_count 清理正确；启动清理正确；Windows 本机与 Linux（CI/WSL/实机至少一种）各跑通一次。

### P2 增量引擎核心

| ID | 任务 | 交付物 |
|---|---|---|
| P2-1 | 索引库 schema 与 DAO | `internal/backup/incr/index/` |
| P2-2 | dblock/dindex/dlist 读写与 manifest | `internal/backup/incr/volume.go` |
| P2-3 | 扫描、过滤、变化检测、平台元数据、metadata hash | `internal/backup/incr/scan.go`、`internal/fsutil/` |
| P2-4 | 切块、块哈希、blocklist、文件级去重 | `internal/backup/incr/chunk.go` |
| P2-5 | 增量编排、封卷、进度、取消 | `internal/backup/incr/pipeline.go` |
| P2-6 | 启动对账、失败清理 | `internal/backup/incr/reconcile.go` |
| P2-7 | 增量集成测试与卷检查工具 | `internal/backup/incr/*_test.go` |

依赖：P2-1 与 P2-2 可并行；P2-3/P2-4 可并行；P2-5 依赖前三者；P2-6/P2-7 依赖 P2-5。

**退出条件**：首次运行写入全部块并生成 dlist；源无变化时二次运行不产生新版本/新数据卷；修改一个文件只上传变化块；删除文件后新版本不含该文件；取消后无临时卷、旧版本可恢复；块去重率可验证；`mtime_ns`、`mode/attrs/uid/gid` 正确写入 dlist 与索引库。

### P3 恢复

| ID | 任务 | 交付物 |
|---|---|---|
| P3-1 | 全量恢复（解压、路径安全、冲突策略、平台元数据） | `internal/backup/full/restore.go` |
| P3-2 | 增量恢复（版本、文件树、块读取、校验、平台元数据） | `internal/backup/incr/restore.go` |
| P3-3 | 恢复队列与 API | `internal/scheduler/`、`internal/web/` |
| P3-4 | 恢复向导 UI | `web/src/` |
| P3-5 | 恢复集成测试（逐字节/哈希比对、跨系统用例） | `*_test.go` |

**退出条件**：全量与增量恢复到空目录后与源逐字节一致；单文件/子目录恢复正确；覆盖/跳过/重命名策略生效；路径穿越被拒绝；恢复任务优先于备份；Windows 与 Linux 之间的跨系统恢复用例通过（权限按目标系统映射并记录告警）。

### P4 保留、删除与 compact

| ID | 任务 | 交付物 |
|---|---|---|
| P4-1 | 保留策略与版本删除 | `internal/backup/incr/retention.go` |
| P4-2 | compact（候选筛选、批量重打包、卷替换） | `internal/backup/incr/compact/` |
| P4-3 | 版本列表/删除 API 与 UI | `internal/web/`、`web/src/` |
| P4-4 | 从 dlist+dindex 重建索引 | `internal/backup/incr/rebuild.go` |
| P4-5 | 删除/compact/重建测试 | `*_test.go` |

**退出条件**：超过 keep_versions/keep_time 的版本被删除；被引用块保留；compact 后空卷与死块被清理、满且干净的卷保留、旧版本仍可恢复；中断 compact 不损坏数据；索引可从卷重建。

### P5 UI 完善

| ID | 任务 | 交付物 |
|---|---|---|
| P5-1 | 任务向导完善（新建/编辑/校验/错误定位） | `web/src/` |
| P5-2 | 设置页、YAML 导入/导出 | `web/src/`、`internal/web/` |
| P5-3 | 日志页、批量运行、警告区、恢复进度 | `web/src/` |
| P5-4 | 文件系统选择器（Windows 盘符 / Linux 根目录） | `web/src/`、`internal/web/` |
| P5-5 | UI 手工验收与修复（双端各一次） | 验收记录 |

**退出条件**：所有页面可用；新建/编辑/删除/运行/取消/恢复/设置全流程通过；刷新/重连后状态正确；无控制台错误；Windows 与 Linux 各完成一次手工验收。

### P6 发布与运维

| ID | 任务 | 交付物 |
|---|---|---|
| P6-1 | 双端构建脚本、版本注入、发布产物 | `scripts/`、`internal/version` |
| P6-2 | Windows 服务安装/卸载 + Linux systemd unit | `internal/service/`、`deploy/autobackup.service` |
| P6-3 | 优雅退出、崩溃日志、单实例锁 | `internal/app/`、`internal/fsutil/` |
| P6-4 | 双端安装/使用文档、发布说明 | `README.md`、`docs/DEPLOYMENT.md` |

**退出条件**：干净 Windows 与 Linux 环境解压即用；Windows 服务可开机自启；Linux systemd 可 `enable --now`；退出时任务取消且无残留；日志/数据目录正确；两个平台均产出可执行文件。

## 17. 测试策略

- 单元测试：计划解析、校验、过滤器、深度、卷命名、blocklist 切分、保留策略计算、路径校验、元数据映射。
- 集成测试：`t.TempDir()` 构造目录树，跑 full/incr，检查 zip 条目、索引库、恢复结果。
- 边界：空目录、空文件、大文件、长路径（>260 字符）、中文/空格路径、只读文件、被占用文件、符号链接、删除/改名、重复运行、Windows 保留名、大小写冲突、非 UTF-8 文件名。
- 失败注入：取消、磁盘满（可用小分区/模拟 writer）、索引库损坏、卷缺失。
- 平台矩阵：Windows 与 Linux 各自运行 `go test ./...`；提交前额外跑两个 `GOOS` 的交叉编译。Linux 无实机时用 CI 或 WSL。
- `go test -race ./...` 必须通过。
- UI：浏览器手工验收关键路径（双端各一次）；后续可加 Playwright。

## 18. 构建与发布

构建与交叉编译统一通过构建脚本完成，脚本会先构建前端（可用 `--skip-web` / `-SkipWeb` 跳过，使用已提交的 `web/dist`），再编译目标产物：

```bash
# Linux / Git Bash
scripts/build.sh                  # 默认: Windows/Linux x64 两个产物
scripts/build.sh --all            # 全部 7 个架构产物
scripts/build.sh --target=linux_arm64  # 只构建指定目标
scripts/build.sh --all --skip-web # 使用已有 web/dist
```

```powershell
# Windows
powershell -File scripts/build.ps1                    # 默认: Windows/Linux x64 两个产物
powershell -File scripts/build.ps1 -All               # 全部 7 个架构产物
powershell -File scripts/build.ps1 -Target linux_arm64
powershell -File scripts/build.ps1 -All -SkipWeb
```

可用目标名：`win_x64` / `win_arm64` / `win_x86` / `linux_x64` / `linux_arm64` / `linux_x86` / `linux_arm32v7`。Linux ARMv7 目标由脚本设置 `GOARM=7`。不要手写 `CGO_ENABLED` / `GOOS` / `GOARCH` 命令，以免遗漏版本注入参数。

- 所有目标统一带 `-trimpath -ldflags`；`internal/version` 的 `Version`、`Commit`、`BuildDate` 由脚本通过 ldflags 注入，避免命令副本漏传参数导致产物显示 `dev/none/unknown`。
- `web/dist` 提交到仓库，保证 `go build` 不依赖 npm。
- 发布产物：`bin/` 下上述七个平台单文件，命名为固定名 `autobackup_{平台}`（如 `autobackup_win_x64.exe`、`autobackup_linux_arm32v7`），**不带版本号**，便于双击启动与原地覆盖更新；版本信息由 ldflags 注入 `internal/version`，并在 WebUI“关于”页展示。附 `deploy/` 下的 systemd unit 与 Windows 服务安装说明。
- 需要新架构时，在构建脚本的目标表中增加一项即可，不改业务代码。

## 19. 编码约定

- 包名小写、短；接口在使用方定义。
- 错误用 `fmt.Errorf("...: %w", err)` 包装；对外 API 返回可读中文错误。
- 所有长任务接收 `context.Context`；循环内定期检查 `ctx.Err()`。
- 文件写入统一 `writeTemp + fsync + rename`；路径用 `filepath`，zip/清单内用 `/`。
- 平台差异只允许出现在 `internal/fsutil` 的 build tag 文件中；业务包不得 import `syscall` 或直接判断 `runtime.GOOS`。
- 时间统一 `mtime_ns`（int64）；内部时区 UTC，展示用本地时间。
- 路径进入清单前必须校验：相对路径、`/` 分隔、无 `..`、无盘符/UNC、无 NUL；盘符检查只在 Windows 生效（`fsutil.HasDriveLetter`），Linux 允许 `C:foo` 这类合法文件名。
- SQLite 查询参数化；事务边界清晰；禁止在事务中做磁盘 IO。
- 日志不要打印敏感信息（v1 无凭据）。
- 测试不依赖真实时钟：注入 clock 或使用可配置的 now 函数；平台相关测试用 build tag 分开。

## 20. 变更控制

1. 锁定决策变更：先向用户说明，确认后更新本文第 2 节，再改代码。
2. 格式变更：`manifest.format` 后续版本再规划；v1 不读取也不转换旧格式卷，旧数据不迁移。
3. 数据库变更：应用库与索引库均为单 v1 schema，不提供旧库自动升级；旧库需重建数据目录并重新备份。
4. 接口变更：同步更新第 14 节与前端；破坏性变更需在 PROGRESS.md 标注。
5. 文档与实现冲突：以本文为准；若本文过期，先改本文再改代码。
