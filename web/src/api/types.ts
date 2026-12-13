// 与 docs/DEVELOPMENT.md 14.3 及 P1-2 API 契约保持一致的共享类型。
// 前端只依赖这些字段；服务端新增字段不会影响现有页面。

export type TaskType = 'full' | 'incremental'
export type FilterKind = 'include' | 'exclude' | 'exclude_dir'

export interface TaskFilter {
  kind: FilterKind
  pattern: string
}

export interface TaskDTO {
  id: string
  name: string
  type: TaskType
  enabled: boolean
  source_path: string
  target_path: string
  depth: number
  schedule: string
  schedule_days: string
  compression_level: number
  auto_delete: boolean
  keep_count: number
  keep_versions: number
  keep_time: string
  blocksize: number
  dblock_size: number
  filters: TaskFilter[]
  created_at: string
  updated_at: string
  /** 主页拖动排序序号，由任务列表接口返回并作为唯一排序依据。 */
  sort_order: number
  status: string
  next_run: string
  last_run: string
  last_elapsed: string
}

/** POST /api/tasks、PUT /api/tasks/{id} 的可写字段。 */
export interface TaskPayload {
  id?: string
  name: string
  type: TaskType
  enabled: boolean
  source_path: string
  target_path: string
  depth: number
  schedule: string
  schedule_days: string
  compression_level: number
  auto_delete: boolean
  keep_count: number
  keep_versions: number
  keep_time: string
  blocksize: number
  dblock_size: number
  filters: TaskFilter[]
}

/** /api/state 中 tasks 的运行视图。 */
export interface TaskRuntime {
  id: string
  name: string
  type: string
  schedule: string
  source: string
  next_run: string
  status: string
  last_run: string
  last_elapsed: string
}

export interface ActiveProgress {
  task_id: string
  phase: string
  files_total: number
  files_done: number
  bytes_total: number
  bytes_done: number
  current_file: string
  read_speed: number
  write_speed: number
  output_path: string
  /** 本次任务开始运行的时刻（UTC RFC3339）；缺失时 ETA 显示“计算中”。 */
  started_at: string
  /** 任务是否被临时暂停；暂停期间进度冻结，前端 ETA 显示“已暂停”。 */
  paused: boolean
  /**
   * 运行中作业类型："backup"（空串按备份处理）/"restore"/"export"。
   * 旧后端或 mock 可能不返回，归一化时补空串。
   */
  kind?: string
  /** 恢复/导出作业的 ID；备份任务为空串。取消恢复/导出作业按此 ID 调用接口。 */
  job_id?: string
}

export interface LogEntry {
  time: string
  level: string
  msg: string
  /** 历史日志文件名的日期（YYYY-MM-DD）；SSE 实时日志没有该字段。 */
  date?: string
}

/** GET /api/logs 的查询参数；limit 默认 500，最大 1000。 */
export interface LogQuery {
  task?: string
  level?: string
  limit?: number
  offset?: number
}

/** GET /api/logs 的响应；offset 从最新往旧分页，logs 按时间正序。 */
export interface LogPage {
  logs: LogEntry[]
  total: number
  has_more: boolean
}

export type NoticeLevel = 'info' | 'warn' | 'error'

/** /api/state 的一条分级通知；info 为正常摘要，不计入 warning_count。 */
export interface Notice {
  text: string
  level: NoticeLevel
}

export interface StateSnapshot {
  tasks: TaskRuntime[]
  active: ActiveProgress[]
  logs: LogEntry[]
  /** 真正的警告文本（只含 warn，旧字段，保留兼容）。 */
  warnings: string[]
  /** 完整通知列表（info/warn/error），通知面板的数据源。 */
  notices: Notice[]
  message: string
  error_count: number
  warning_count: number
}

// ---- 系统状态（GET /api/system） ----

/** GET /api/system 的历史采样点，服务端保留最近 5 分钟。 */
export interface SystemHistoryPoint {
  /** 毫秒时间戳，与前端图表坐标一致。 */
  time: number
  cpu_usage: number
  process_cpu_usage: number
  process_memory: number
  heap_alloc: number
  network_rx_speed: number
  network_tx_speed: number
  read_speed: number
  write_speed: number
}

/** GET /api/system 的运行状态快照；字段均为 snake_case。 */
export interface SystemStatus {
  ok: boolean
  version: string
  started_at: string
  sampled_at: string
  uptime_seconds: number
  data_dir: string
  listen: string
  go_version: string
  os: string
  arch: string
  num_cpu: number
  goroutines: number
  heap_alloc: number
  heap_sys: number
  sys: number
  cpu_usage: number
  process_cpu_usage: number
  memory_total: number
  memory_available: number
  process_memory: number
  network_rx_speed: number
  network_tx_speed: number
  sample_interval_ms: number
  tasks_total: number
  active_tasks: number
  warnings: number
  errors: number
  /** 最近 5 分钟的采样历史，按时间正序；页面刷新或后台恢复后直接回填图表。 */
  history: SystemHistoryPoint[]
}

/** 任务表一行：完整配置与运行视图合并后的展示数据。 */
export interface TaskRow {
  id: string
  name: string
  type: string
  /** 拖动排序值，唯一来源是任务详情的 sort_order。 */
  sort_order: number
  schedule: string
  source: string
  target_path: string
  next_run: string
  status: string
  last_run: string
  last_elapsed: string
  enabled: boolean
}

// ---- 恢复相关（docs/DEVELOPMENT.md 第 15 节、P3-3 API 契约） ----

/**
 * POST /api/restore/scan 扫描未注册备份目录的结果。
 * id 是服务端一次性 token；后续以 `custom:<id>` 复用任务版本/恢复接口。
 */
export interface CustomSourceInfo {
  id: string
  path: string
  kind: TaskType
  /** 从卷文件名推断出的任务前缀，仅用于展示。 */
  task_id: string
}

/** 全量任务的版本就是目标目录中的 zip 文件。 */
export interface FullVersion {
  kind: 'full'
  name: string
  size: number
  mtime: string
}

/** 增量任务的一个 fileset。 */
export interface IncrementalVersion {
  kind: 'incremental'
  id: number
  timestamp: string
  display: string
  file_count: number
  total_size: number
  source_os: string
}

export type RestoreVersion = FullVersion | IncrementalVersion

export type RestoreEntryType = 'file' | 'dir' | 'symlink'

/** GET /api/tasks/{id}/files 返回的单条目；前端只依赖展示字段。 */
export interface RestoreFileEntry {
  path: string
  type: RestoreEntryType
  size: number
  mtime_ns: number
  mode: number
  attrs: number | string
  uid: number
  gid: number
  link_target: string
}

export interface RestoreFilePage {
  files: RestoreFileEntry[]
  /** 当前目录的直接子项总数。 */
  total: number
  /** 当前目录下（含所有层级）的文件记录总数。 */
  records_total: number
}

export type RestoreConflict = 'overwrite' | 'skip' | 'rename'

/** POST /api/tasks/{id}/restore 的请求体。 */
export interface RestoreRequest {
  version_id?: number
  version?: string
  paths?: string[]
  target_dir: string
  conflict: RestoreConflict
  /** 为 true 时把整个版本打包成 zip 写入 target_dir，不展开恢复文件。 */
  export_zip?: boolean
}

export type RestoreJobStatus = 'queued' | 'running' | 'done' | 'error' | 'cancelled'

export interface RestoreJob {
  id: string
  task_id: string
  job_kind: string
  status: RestoreJobStatus
  phase: string
  files_total: number
  files_done: number
  bytes_total: number
  bytes_done: number
  current_file: string
  restored: number
  skipped: number
  export_zip: boolean
  exported: number
  output_path: string
  warnings: string[]
  warning_count: number
  error: string
  started_at: string
  finished_at: string
}

// ---- 未记录卷分析、索引重建与清理（GET /api/tasks/{id}/orphans 等） ----

export type OrphanType = 'dlist' | 'dblock' | 'dindex' | 'other'

/** 目标目录中存在、但索引未记录的卷文件。 */
export interface OrphanItem {
  name: string
  /** 相对目标目录的路径，例如 dblock/x.dblock.zip；根目录文件即文件名。 */
  rel: string
  type: OrphanType
  size: number
}

/** GET /api/tasks/{id}/orphans 的报告；recoverable 是未记录 dlist 的数量。 */
export interface OrphanReport {
  items: OrphanItem[]
  /** 目标目录中不属于本任务有效卷的其他文件；路径相对目标目录。 */
  others: OrphanItem[]
  by_type: Record<string, number>
  total_size: number
  others_size: number
  recoverable: number
  /** 存在未记录 dlist 时的中文说明；否则为空串。 */
  blocked_reason: string
}

// ---- 校验与坏卷修复（POST /api/tasks/{id}/repair、GET /api/repair/{jobid}） ----

export type RepairMode = 'verify' | 'repair' | 'rebuild' | 'cleanup'
export type RepairJobStatus = 'queued' | 'running' | 'done' | 'error' | 'cancelled'

/** 报告中一个损坏卷的详情；blocks/affected_files 为数量。 */
export interface RepairBadVolume {
  name: string
  type: string
  problem: string
  blocks: number
  affected_files: number
}

/** 校验/修复结束后的完整报告；缺失字段由 client 归一化为空值/0。 */
export interface RepairReport {
  mode: RepairMode
  volumes_checked: number
  bad_volumes: RepairBadVolume[]
  affected_files: string[]
  affected_files_count: number
  affected_files_truncated: boolean
  affected_versions: string[]
  repaired_metadata: string[]
  recovered_blocks: number
  unrecovered_blocks: number
  unrecoverable_files: string[]
  warnings: string[]
  errors: string[]
}

/** 索引重建结束后的摘要；index_backup 为旧索引备份路径。 */
export interface RebuildReport {
  versions: number
  files: number
  blocks: number
  block_sets: number
  index_backup: string
  warnings: string[]
}

/** 清理未记录卷结束后的摘要；skipped 是不兼容或失败的卷名。 */
export interface CleanupReport {
  quarantine_dir: string
  quarantined: number
  deleted: number
  skipped: string[]
  bytes: number
}

/** 校验/修复异步作业；report 只在进入终态后返回。 */
export interface RepairJob {
  id: string
  task_id: string
  mode: RepairMode
  status: RepairJobStatus
  phase: string
  volumes_total: number
  volumes_checked: number
  /** 已发现的坏卷数量；报告里的 bad_volumes 是明细。 */
  bad_volumes: number
  blocks_total: number
  blocks_checked: number
  blocks_recovered: number
  current_volume: string
  error: string
  warnings: string[]
  created_at: string
  started_at: string
  finished_at: string
  report?: RepairReport
  rebuild?: RebuildReport
  cleanup?: CleanupReport
}

// ---- 设置、YAML 导入导出与目录浏览（docs/DEVELOPMENT.md 第 14.3 节） ----

/** GET/PUT /api/settings 的设置映射；值统一为字符串。 */
export type SettingsMap = Record<string, string>

export interface SettingsUpdateResult {
  settings: SettingsMap
  restartRequired: boolean
}

/** GET /api/fs/list 的子目录条目；后端只返回目录。 */
export interface FsEntry {
  name: string
  path: string
  is_dir: boolean
}

export interface FsListing {
  roots: string[]
  path: string
  parent: string
  entries: FsEntry[]
}

// ---- 检查更新（GET /api/update/check） ----

/** 更新检查结果状态；后端固定返回这四种之一。 */
export type UpdateStatus = 'update_available' | 'up_to_date' | 'no_releases' | 'dev_build'

/** 新版本发布附带的下载文件。 */
export interface UpdateAsset {
  name: string
  url: string
  size: number
}

/** GET /api/update/check 的响应；缺失字段由 client 归一化为空值。 */
export interface UpdateCheckResult {
  status: UpdateStatus
  current_version: string
  latest_version: string
  /** 发布时间（RFC3339）；为空串表示未提供。 */
  published_at: string
  /** 更新说明，保留原始换行。 */
  release_notes: string
  release_url: string
  /** GitHub 下载入口（国外）；release_url 为国内 Gitee 入口。 */
  download_url_github: string
  assets: UpdateAsset[]
  /** 本次实际查询的发布源。 */
  sources_checked: string[]
  /** 本次查询成功的发布源。 */
  sources_ok: string[]
}

/** 更新下载源：gitee 为国内，github 为国外。 */
export type UpdateSource = 'gitee' | 'github'

/** POST /api/update/apply 的响应；stage 由后端定义（如 downloaded/restarting）。 */
export interface UpdateApplyResult {
  ok: true
  stage: string
  latest_version?: string
  message?: string
}

/** POST /api/update/download 的响应；path 为下载文件的本地路径。 */
export interface UpdateDownloadResult {
  ok: true
  path: string
  version: string
}

export type ConfigImportAction = 'created' | 'updated'

export interface ConfigImportItem {
  id: string
  action: ConfigImportAction
}

export interface ConfigImportError {
  id: string
  error: string
}

export interface ConfigImportResult {
  imported: ConfigImportItem[]
  errors: ConfigImportError[]
}
