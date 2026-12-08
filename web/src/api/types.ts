// 与 docs/DEVELOPMENT.md 14.3 及 P1-2 API 契约保持一致的共享类型。
// 前端只依赖这些字段；服务端新增字段不会影响现有页面。

export type TaskType = 'full' | 'incremental'
export type FilterKind = 'include' | 'exclude'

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
}

export interface LogEntry {
  time: string
  level: string
  msg: string
}

export interface StateSnapshot {
  tasks: TaskRuntime[]
  active: ActiveProgress[]
  logs: LogEntry[]
  warnings: string[]
  message: string
  error_count: number
  warning_count: number
}

export interface RunRecord {
  id: string
  task_id: string
  kind: string
  started_at: string
  finished_at: string
  status: string
  files_total: number
  files_done: number
  bytes_total: number
  bytes_done: number
  output: string
  error: string
}

export interface BatchResult {
  id: string
  ok: boolean
  error?: string
}

/** 任务表一行：完整配置与运行视图合并后的展示数据。 */
export interface TaskRow {
  id: string
  name: string
  type: string
  schedule: string
  source: string
  next_run: string
  status: string
  last_run: string
  last_elapsed: string
  enabled: boolean
}
