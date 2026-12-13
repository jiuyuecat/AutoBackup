import type {
  ActiveProgress,
  CleanupReport,
  ConfigImportAction,
  ConfigImportItem,
  ConfigImportResult,
  CustomSourceInfo,
  FsEntry,
  FsListing,
  LogEntry,
  LogPage,
  LogQuery,
  Notice,
  OrphanItem,
  OrphanReport,
  OrphanType,
  RebuildReport,
  RepairBadVolume,
  RepairJob,
  RepairJobStatus,
  RepairMode,
  RepairReport,
  RestoreFileEntry,
  RestoreFilePage,
  RestoreJob,
  RestoreJobStatus,
  RestoreRequest,
  RestoreVersion,
  SettingsMap,
  SettingsUpdateResult,
  StateSnapshot,
  SystemHistoryPoint,
  SystemStatus,
  TaskDTO,
  TaskPayload,
  UpdateApplyResult,
  UpdateAsset,
  UpdateCheckResult,
  UpdateDownloadResult,
  UpdateSource,
  UpdateStatus,
} from './types'
import { t } from '../i18n'

/**
 * ApiError 把 HTTP 状态码与服务端的 field/step 一起保留，向导据此跳到
 * 对应步骤并高亮字段。message 始终是可直接展示的中文文本。
 */
export class ApiError extends Error {
  readonly status: number
  readonly field?: string
  readonly step?: number

  constructor(message: string, status = 0, field?: string, step?: number) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.field = field
    this.step = step
  }
}

interface RequestOptions {
  method?: string
  body?: unknown
  /** rawBody 用于发送 JSON 之外的原始请求体（如 YAML 导入）。 */
  rawBody?: string
  contentType?: string
  signal?: AbortSignal
}

interface ErrorBody {
  ok?: boolean
  error?: unknown
  field?: unknown
  step?: unknown
}

async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const hasRawBody = options.rawBody !== undefined
  const hasBody = options.body !== undefined || hasRawBody
  let response: Response
  try {
    response = await fetch(`/api${path}`, {
      method: options.method ?? 'GET',
      headers: {
        Accept: 'application/json',
        ...(hasBody
          ? {
              'Content-Type': hasRawBody
                ? (options.contentType ?? 'application/yaml; charset=utf-8')
                : 'application/json',
            }
          : {}),
      },
      body: hasRawBody
        ? options.rawBody
        : options.body !== undefined
          ? JSON.stringify(options.body)
          : undefined,
      cache: 'no-store',
      signal: options.signal,
    })
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') {
      throw err
    }
    throw new ApiError('无法连接到服务，请确认 AutoBackup 正在运行。', 0)
  }

  const text = await response.text()
  let data: unknown = null
  if (text.trim() !== '') {
    try {
      data = JSON.parse(text)
    } catch {
      throw new ApiError('服务返回了无法解析的响应。', response.status)
    }
  }

  const body = data !== null && typeof data === 'object' ? (data as ErrorBody) : null
  if (!response.ok || body?.ok === false) {
    const message =
      typeof body?.error === 'string' && body.error !== ''
        ? body.error
        : `请求失败（HTTP ${response.status}）`
    const field = typeof body?.field === 'string' ? body.field : undefined
    const step = typeof body?.step === 'number' ? body.step : undefined
    throw new ApiError(message, response.status, field, step)
  }

  return (data ?? {}) as T
}

function asArray<T>(value: unknown): T[] {
  return Array.isArray(value) ? (value as T[]) : []
}

/**
 * 单条运行中任务归一化：started_at 缺失时填空串，前端 ETA 会据此显示“计算中”。
 * 其余字段按空值/0 处理，避免旧后端或 mock 缺字段导致页面崩溃。
 */
export function normalizeActive(raw: unknown): ActiveProgress {
  const record = asRecord(raw)
  return {
    task_id: textField(record, 'task_id'),
    phase: textField(record, 'phase'),
    files_total: numberField(record, 'files_total'),
    files_done: numberField(record, 'files_done'),
    bytes_total: numberField(record, 'bytes_total'),
    bytes_done: numberField(record, 'bytes_done'),
    current_file: textField(record, 'current_file'),
    read_speed: numberField(record, 'read_speed'),
    write_speed: numberField(record, 'write_speed'),
    output_path: textField(record, 'output_path'),
    started_at: textField(record, 'started_at'),
    paused: record.paused === true,
    // kind/job_id 是恢复与导出作业新增字段；备份任务与旧后端缺失时补空串，
    // 页面把空 kind 视作备份，避免因缺字段而无法操作。
    kind: textField(record, 'kind'),
    job_id: textField(record, 'job_id'),
  }
}

/** 运行中作业类型；空 kind 与未知值都按备份处理，与旧后端兼容。 */
export type ActiveKind = 'backup' | 'restore' | 'export'

export function activeKindOf(item: Pick<ActiveProgress, 'kind'>): ActiveKind {
  const kind = item.kind ?? ''
  return kind === 'restore' || kind === 'export' ? kind : 'backup'
}

/**
 * 运行中卡片的展示名：备份任务保持任务名，恢复/导出加前缀以区分同一任务的
 * 多种运行作业。base 为空时由调用方传入兜底文本。
 */
export function activeDisplayName(kind: ActiveKind, base: string): string {
  if (kind === 'restore') return t('system.activeRestoreName', { name: base })
  if (kind === 'export') return t('system.activeExportName', { name: base })
  return base
}

/**
 * 运行中卡片的列表 key：同一任务可能同时有备份与恢复/导出作业，
 * 只用 task_id 会重复，因此用 kind + job_id（备份回落 task_id）。
 */
export function activeKeyOf(item: ActiveProgress): string {
  return `${activeKindOf(item)}:${item.job_id || item.task_id}`
}

/** 通知级别只接受 info/warn/error，其余按 info 处理，避免脏数据破坏样式。 */
function normalizeNotice(raw: unknown): Notice | null {
  const record = asRecord(raw)
  const text = textField(record, 'text')
  if (text === '') return null
  const level = record.level
  return {
    text,
    level: level === 'warn' || level === 'error' ? level : 'info',
  }
}

/** /api/state 返回裸快照；字段缺失时按空值/0 处理，避免页面崩溃。 */
export function normalizeSnapshot(raw: unknown): StateSnapshot {
  const record = raw !== null && typeof raw === 'object' ? (raw as Partial<StateSnapshot>) : {}
  return {
    tasks: asArray(record.tasks),
    active: asArray<unknown>(record.active).map(normalizeActive),
    logs: asArray(record.logs),
    warnings: asArray(record.warnings),
    notices: asArray<unknown>(record.notices)
      .map(normalizeNotice)
      .filter((notice): notice is Notice => notice !== null),
    message: typeof record.message === 'string' ? record.message : '',
    error_count: Number(record.error_count) || 0,
    warning_count: Number(record.warning_count) || 0,
  }
}

/** 任务列表行归一化：filters/schedule_days 缺失时补默认值。 */
export function normalizeTask(raw: TaskDTO): TaskDTO {
  return {
    ...raw,
    filters: Array.isArray(raw.filters) ? raw.filters : [],
    schedule_days: raw.schedule_days || 'all',
  }
}

export async function fetchState(signal?: AbortSignal): Promise<StateSnapshot> {
  const data = await request<StateSnapshot>('/state', { signal })
  return normalizeSnapshot(data)
}
export async function listTasks(signal?: AbortSignal): Promise<TaskDTO[]> {
  const data = await request<{ ok: true; tasks?: TaskDTO[] }>('/tasks', { signal })
  return asArray<TaskDTO>(data.tasks).map(normalizeTask)
}

export async function getTask(id: string, signal?: AbortSignal): Promise<TaskDTO> {
  const data = await request<{ ok: true; task: TaskDTO }>(
    `/tasks/${encodeURIComponent(id)}`,
    { signal },
  )
  return normalizeTask(data.task)
}

export async function createTask(payload: TaskPayload): Promise<TaskDTO> {
  const data = await request<{ ok: true; task: TaskDTO }>('/tasks', {
    method: 'POST',
    body: payload,
  })
  return normalizeTask(data.task)
}

export async function updateTask(id: string, payload: TaskPayload): Promise<TaskDTO> {
  const data = await request<{ ok: true; task: TaskDTO }>(
    `/tasks/${encodeURIComponent(id)}`,
    { method: 'PUT', body: payload },
  )
  return normalizeTask(data.task)
}

/** 保存主页任务拖动排序；ids 必须是完整顺序，服务端在单事务中写入。 */
export async function reorderTasks(ids: string[]): Promise<void> {
  await request<{ ok: true }>('/tasks/order', { method: 'PUT', body: { ids } })
}

export interface DeleteTaskOptions {
  /** 同时删除整个备份文件夹与该任务的本地索引库。 */
  deleteData?: boolean
}

export interface DeleteTaskResult {
  data_removed: boolean
  warnings: string[]
}

export async function deleteTask(
  id: string,
  options: DeleteTaskOptions = {},
): Promise<DeleteTaskResult> {
  const params = new URLSearchParams()
  if (options.deleteData === true) params.set('delete_data', '1')
  const suffix = params.toString()
  const data = await request<{ ok: true; data_removed?: boolean; warnings?: string[] }>(
    `/tasks/${encodeURIComponent(id)}${suffix === '' ? '' : `?${suffix}`}`,
    { method: 'DELETE' },
  )
  return {
    data_removed: data.data_removed === true,
    warnings: Array.isArray(data.warnings) ? data.warnings : [],
  }
}

export async function runTask(id: string): Promise<void> {
  await request<{ ok: true }>(`/tasks/${encodeURIComponent(id)}/run`, { method: 'POST' })
}

export async function cancelTask(id: string): Promise<void> {
  await request<{ ok: true }>(`/tasks/${encodeURIComponent(id)}/cancel`, { method: 'POST' })
}

/** 临时暂停正在运行（或排队中）的备份任务。 */
export async function pauseTask(id: string): Promise<void> {
  await request<{ ok: true }>(`/tasks/${encodeURIComponent(id)}/pause`, { method: 'POST' })
}

/** 继续已暂停的备份任务。 */
export async function resumeTask(id: string): Promise<void> {
  await request<{ ok: true }>(`/tasks/${encodeURIComponent(id)}/resume`, { method: 'POST' })
}

/**
 * 暂停正在运行的恢复/导出作业。按 job_id 定位，与备份任务的 pauseTask 分开；
 * 作业不存在或状态不符时服务端返回 409。
 */
export async function pauseRestore(jobId: string): Promise<void> {
  await request<{ ok: true }>(`/restore/${encodeURIComponent(jobId)}/pause`, { method: 'POST' })
}

/** 继续已暂停的恢复/导出作业。 */
export async function resumeRestore(jobId: string): Promise<void> {
  await request<{ ok: true }>(`/restore/${encodeURIComponent(jobId)}/resume`, { method: 'POST' })
}

export function normalizeLogEntry(raw: unknown): LogEntry | null {
  const record = asRecord(raw)
  const time = textField(record, 'time')
  const msg = textField(record, 'msg')
  if (time === '' && msg === '') return null
  const level = textField(record, 'level') || 'info'
  const date = textField(record, 'date')
  return { time, level, msg, ...(date !== '' ? { date } : {}) }
}

/**
 * 读取历史日志。offset 以最新条目为 0 向旧分页，返回的 logs 按时间正序；
 * total/has_more 描述服务端扫描窗口内的匹配结果。
 */
export async function fetchLogs(
  query: LogQuery = {},
  signal?: AbortSignal,
): Promise<LogPage> {
  const params = new URLSearchParams()
  if (query.task !== undefined && query.task !== '') params.set('task', query.task)
  if (query.level !== undefined && query.level !== '') params.set('level', query.level)
  if (query.limit !== undefined) params.set('limit', String(query.limit))
  if (query.offset !== undefined) params.set('offset', String(query.offset))
  const suffix = params.toString()
  const data = await request<{
    ok: true
    logs?: unknown
    total?: unknown
    has_more?: unknown
  }>(`/logs${suffix === '' ? '' : `?${suffix}`}`, { signal })
  const logs = Array.isArray(data.logs)
    ? data.logs
        .map((item) => normalizeLogEntry(item))
        .filter((item): item is LogEntry => item !== null)
    : []
  const total = Number(data.total)
  return {
    logs,
    total: Number.isFinite(total) && total >= 0 ? total : logs.length,
    has_more: data.has_more === true,
  }
}

function asRecord(value: unknown): Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {}
}

function textField(record: Record<string, unknown>, key: string): string {
  const value = record[key]
  return typeof value === 'string' ? value : ''
}

function numberField(record: Record<string, unknown>, key: string): number {
  const value = Number(record[key])
  return Number.isFinite(value) ? value : 0
}

/** 字符串数组字段；非数组或空串元素按缺失处理。 */
function stringArrayField(record: Record<string, unknown>, key: string): string[] {
  const value = record[key]
  if (!Array.isArray(value)) return []
  return value.filter((item): item is string => typeof item === 'string' && item !== '')
}

export function normalizeVersion(raw: unknown): RestoreVersion | null {
  const record = asRecord(raw)
  if (record.kind === 'incremental') {
    const id = numberField(record, 'id')
    if (id <= 0) return null
    return {
      kind: 'incremental',
      id,
      timestamp: textField(record, 'timestamp'),
      display: textField(record, 'display'),
      file_count: numberField(record, 'file_count'),
      total_size: numberField(record, 'total_size'),
      source_os: textField(record, 'source_os'),
    }
  }
  if (record.kind !== 'full') return null
  const name = textField(record, 'name')
  if (name === '') return null
  return {
    kind: 'full',
    name,
    size: numberField(record, 'size'),
    mtime: textField(record, 'mtime'),
  }
}

function normalizeFileEntry(raw: unknown): RestoreFileEntry | null {
  const record = asRecord(raw)
  const path = textField(record, 'path')
  if (path === '') return null
  const type =
    record.type === 'dir' || record.type === 'symlink' ? record.type : ('file' as const)
  const attrs = record.attrs
  return {
    path,
    type,
    size: numberField(record, 'size'),
    mtime_ns: numberField(record, 'mtime_ns'),
    mode: numberField(record, 'mode'),
    attrs: typeof attrs === 'number' || typeof attrs === 'string' ? attrs : 0,
    uid: numberField(record, 'uid'),
    gid: numberField(record, 'gid'),
    link_target: textField(record, 'link_target'),
  }
}

const JOB_STATUSES: RestoreJobStatus[] = ['queued', 'running', 'done', 'error', 'cancelled']

function normalizeJobStatus(value: unknown): RestoreJobStatus {
  // 只接受服务端真实状态；未知值显式落到 error，避免作业看起来一直运行。
  return JOB_STATUSES.includes(value as RestoreJobStatus)
    ? (value as RestoreJobStatus)
    : 'error'
}

function normalizeRestoreJob(raw: unknown): RestoreJob {
  const record = asRecord(raw)
  const status = normalizeJobStatus(record.status)
  const warnings = stringArrayField(record, 'warnings')
  const warningCount = Math.max(warnings.length, numberField(record, 'warning_count'))
  return {
    id: textField(record, 'id'),
    task_id: textField(record, 'task_id'),
    job_kind: textField(record, 'job_kind'),
    status,
    phase: textField(record, 'phase') || status,
    files_total: numberField(record, 'files_total'),
    files_done: numberField(record, 'files_done'),
    bytes_total: numberField(record, 'bytes_total'),
    bytes_done: numberField(record, 'bytes_done'),
    current_file: textField(record, 'current_file'),
    restored: numberField(record, 'restored'),
    skipped: numberField(record, 'skipped'),
    export_zip: record.export_zip === true,
    exported: numberField(record, 'exported'),
    output_path: textField(record, 'output_path'),
    warnings,
    warning_count: warningCount,
    error: textField(record, 'error'),
    started_at: textField(record, 'started_at'),
    finished_at: textField(record, 'finished_at'),
  }
}

function normalizeRepairMode(value: unknown, fallback: RepairMode = 'repair'): RepairMode {
  return value === 'verify' ||
    value === 'repair' ||
    value === 'rebuild' ||
    value === 'cleanup'
    ? value
    : fallback
}

function normalizeRepairBadVolume(raw: unknown): RepairBadVolume | null {
  const record = asRecord(raw)
  const name = textField(record, 'name')
  if (name === '') return null
  return {
    name,
    type: textField(record, 'type'),
    problem: textField(record, 'problem'),
    blocks: numberField(record, 'blocks'),
    affected_files: numberField(record, 'affected_files'),
  }
}

function normalizeRepairReport(raw: unknown, fallbackMode: RepairMode): RepairReport {
  const record = asRecord(raw)
  const affectedFiles = stringArrayField(record, 'affected_files')
  const rawCount = Number(record.affected_files_count)
  return {
    mode: normalizeRepairMode(record.mode, fallbackMode),
    volumes_checked: numberField(record, 'volumes_checked'),
    bad_volumes: Array.isArray(record.bad_volumes)
      ? record.bad_volumes
          .map((item) => normalizeRepairBadVolume(item))
          .filter((item): item is RepairBadVolume => item !== null)
      : [],
    affected_files: affectedFiles,
    affected_files_count:
      Number.isFinite(rawCount) && rawCount >= 0 ? rawCount : affectedFiles.length,
    affected_files_truncated: record.affected_files_truncated === true,
    affected_versions: stringArrayField(record, 'affected_versions'),
    repaired_metadata: stringArrayField(record, 'repaired_metadata'),
    recovered_blocks: numberField(record, 'recovered_blocks'),
    unrecovered_blocks: numberField(record, 'unrecovered_blocks'),
    unrecoverable_files: stringArrayField(record, 'unrecoverable_files'),
    warnings: stringArrayField(record, 'warnings'),
    errors: stringArrayField(record, 'errors'),
  }
}

function normalizeRebuildReport(raw: unknown): RebuildReport {
  const record = asRecord(raw)
  return {
    versions: numberField(record, 'versions'),
    files: numberField(record, 'files'),
    blocks: numberField(record, 'blocks'),
    block_sets: numberField(record, 'block_sets'),
    index_backup: textField(record, 'index_backup'),
    warnings: stringArrayField(record, 'warnings'),
  }
}

function normalizeCleanupReport(raw: unknown): CleanupReport {
  const record = asRecord(raw)
  return {
    quarantine_dir: textField(record, 'quarantine_dir'),
    quarantined: numberField(record, 'quarantined'),
    deleted: numberField(record, 'deleted'),
    skipped: stringArrayField(record, 'skipped'),
    bytes: numberField(record, 'bytes'),
  }
}

/** RepairJob 的字段缺失时按空值/0 处理，避免轮询期间页面崩溃。 */
function normalizeRepairJob(raw: unknown): RepairJob {
  const record = asRecord(raw)
  const status = normalizeJobStatus(record.status) as RepairJobStatus
  const mode = normalizeRepairMode(record.mode)
  const job: RepairJob = {
    id: textField(record, 'id'),
    task_id: textField(record, 'task_id'),
    mode,
    status,
    phase: textField(record, 'phase') || status,
    volumes_total: numberField(record, 'volumes_total'),
    volumes_checked: numberField(record, 'volumes_checked'),
    bad_volumes: numberField(record, 'bad_volumes'),
    blocks_total: numberField(record, 'blocks_total'),
    blocks_checked: numberField(record, 'blocks_checked'),
    blocks_recovered: numberField(record, 'blocks_recovered'),
    current_volume: textField(record, 'current_volume'),
    error: textField(record, 'error'),
    warnings: stringArrayField(record, 'warnings'),
    created_at: textField(record, 'created_at'),
    started_at: textField(record, 'started_at'),
    finished_at: textField(record, 'finished_at'),
  }
  if (
    record.report !== null &&
    typeof record.report === 'object' &&
    !Array.isArray(record.report)
  ) {
    job.report = normalizeRepairReport(record.report, mode)
  }
  if (
    record.rebuild !== null &&
    typeof record.rebuild === 'object' &&
    !Array.isArray(record.rebuild)
  ) {
    job.rebuild = normalizeRebuildReport(record.rebuild)
  }
  if (
    record.cleanup !== null &&
    typeof record.cleanup === 'object' &&
    !Array.isArray(record.cleanup)
  ) {
    job.cleanup = normalizeCleanupReport(record.cleanup)
  }
  return job
}

/**
 * 扫描未注册为任务的备份目录。返回的 token 以 `custom:<id>` 作为后续
 * versions/files/restore/export 的 taskId 使用。
 */
export async function scanRestoreSource(
  path: string,
  signal?: AbortSignal,
): Promise<CustomSourceInfo> {
  const data = await request<{ ok: true; source?: unknown }>('/restore/scan', {
    method: 'POST',
    body: { path },
    signal,
  })
  const source = asRecord(data.source)
  const id = textField(source, 'id')
  if (id === '') throw new ApiError('服务没有返回恢复来源编号。', 0)
  return {
    id,
    path: textField(source, 'path'),
    kind: source.kind === 'full' ? 'full' : 'incremental',
    task_id: textField(source, 'task_id'),
  }
}

export async function listVersions(
  taskId: string,
  signal?: AbortSignal,
): Promise<RestoreVersion[]> {
  const data = await request<{ ok: true; versions?: unknown }>(
    `/tasks/${encodeURIComponent(taskId)}/versions`,
    { signal },
  )
  if (!Array.isArray(data.versions)) return []
  return data.versions
    .map((item) => normalizeVersion(item))
    .filter((item): item is RestoreVersion => item !== null)
}

export interface ListFilesParams {
  version: string | number
  path?: string
  offset?: number
  limit?: number
}

export async function listFiles(
  taskId: string,
  params: ListFilesParams,
  signal?: AbortSignal,
): Promise<RestoreFilePage> {
  const query = new URLSearchParams()
  query.set('version', String(params.version))
  if (params.path !== undefined && params.path !== '') query.set('path', params.path)
  query.set('offset', String(params.offset ?? 0))
  query.set('limit', String(params.limit ?? 200))
  const data = await request<{
    ok: true
    files?: unknown
    total?: unknown
    records_total?: unknown
  }>(
    `/tasks/${encodeURIComponent(taskId)}/files?${query.toString()}`,
    { signal },
  )
  const files = Array.isArray(data.files)
    ? data.files
        .map((item) => normalizeFileEntry(item))
        .filter((item): item is RestoreFileEntry => item !== null)
    : []
  const total = Number(data.total)
  const recordsTotal = Number(data.records_total)
  return {
    files,
    total: Number.isFinite(total) && total >= 0 ? total : files.length,
    records_total:
      Number.isFinite(recordsTotal) && recordsTotal >= 0
        ? recordsTotal
        : Number.isFinite(total) && total >= 0
          ? total
          : files.length,
  }
}

/** 删除一个增量版本；最新版本由服务端拒绝（HTTP 409）。 */
export async function deleteVersion(taskId: string, versionId: number): Promise<void> {
  await request<{ ok: true }>(
    `/tasks/${encodeURIComponent(taskId)}/versions/${encodeURIComponent(String(versionId))}/delete`,
    { method: 'POST' },
  )
}

export async function startRestore(taskId: string, payload: RestoreRequest): Promise<string> {  const data = await request<{ ok: true; job_id?: unknown }>(
    `/tasks/${encodeURIComponent(taskId)}/restore`,
    { method: 'POST', body: payload },
  )
  if (typeof data.job_id !== 'string' || data.job_id === '') {
    throw new ApiError('服务没有返回恢复任务编号。', 0)
  }
  return data.job_id
}

export async function getRestoreJob(jobId: string, signal?: AbortSignal): Promise<RestoreJob> {
  const data = await request<{ ok: true; job?: unknown }>(
    `/restore/${encodeURIComponent(jobId)}`,
    { signal },
  )
  if (data.job === undefined || data.job === null) {
    throw new ApiError('服务没有返回恢复进度。', 0)
  }
  return normalizeRestoreJob(data.job)
}

export async function cancelRestore(jobId: string): Promise<void> {
  await request<{ ok: true }>(`/restore/${encodeURIComponent(jobId)}/cancel`, {
    method: 'POST',
  })
}

/** 启动校验/修复作业；mode 缺省为 repair。 */
export async function startRepair(
  taskId: string,
  mode: RepairMode = 'repair',
  reuseLastVerify = false,
): Promise<RepairJob> {
  const body: Record<string, unknown> = { mode }
  if (reuseLastVerify) body.reuse_last_verify = true
  const data = await request<{ ok: true; job?: unknown }>(
    `/tasks/${encodeURIComponent(taskId)}/repair`,
    { method: 'POST', body },
  )
  if (data.job === undefined || data.job === null) {
    throw new ApiError('服务没有返回校验任务。', 0)
  }
  const job = normalizeRepairJob(data.job)
  if (job.id === '') throw new ApiError('服务没有返回校验任务编号。', 0)
  return job
}

export async function getRepairJob(
  jobId: string,
  signal?: AbortSignal,
): Promise<RepairJob> {
  const data = await request<{ ok: true; job?: unknown }>(
    `/repair/${encodeURIComponent(jobId)}`,
    { signal },
  )
  if (data.job === undefined || data.job === null) {
    throw new ApiError('服务没有返回校验进度。', 0)
  }
  return normalizeRepairJob(data.job)
}

/** 取消校验/修复作业，返回取消后的最新作业状态。 */
export async function cancelRepair(jobId: string): Promise<RepairJob> {
  const data = await request<{ ok: true; job?: unknown }>(
    `/repair/${encodeURIComponent(jobId)}/cancel`,
    { method: 'POST' },
  )
  if (data.job === undefined || data.job === null) {
    throw new ApiError('服务没有返回校验进度。', 0)
  }
  return normalizeRepairJob(data.job)
}

// ---- 未记录卷分析与索引重建/清理 ----

function normalizeOrphanType(value: unknown): OrphanType {
  return value === 'dlist' || value === 'dblock' || value === 'dindex' ? value : 'other'
}

function normalizeOrphanItem(raw: unknown): OrphanItem | null {
  const record = asRecord(raw)
  const name = textField(record, 'name')
  if (name === '') return null
  const rel = textField(record, 'rel')
  return {
    name,
    rel,
    type: normalizeOrphanType(record.type),
    size: numberField(record, 'size'),
  }
}

/** 未记录卷报告；统计值直接取服务端字段，不在前端重复推算。 */
function normalizeOrphanReport(raw: unknown): OrphanReport {
  const record = asRecord(raw)
  const items = Array.isArray(record.items)
    ? record.items
        .map((item) => normalizeOrphanItem(item))
        .filter((item): item is OrphanItem => item !== null)
    : []
  const others = asArray<unknown>(record.others)
    .map((item) => normalizeOrphanItem(item))
    .filter((item): item is OrphanItem => item !== null)

  const byType: Record<string, number> = {}
  for (const [key, value] of Object.entries(asRecord(record.by_type))) {
    const count = Number(value)
    if (Number.isFinite(count) && count >= 0) byType[key] = count
  }
  return {
    items,
    others,
    by_type: byType,
    total_size: numberField(record, 'total_size'),
    others_size: numberField(record, 'others_size'),
    recoverable: numberField(record, 'recoverable'),
    blocked_reason: textField(record, 'blocked_reason'),
  }
}

/** 分析目标目录中未被索引记录的卷；任务忙碌时服务端返回 409。 */
export async function fetchOrphans(
  taskId: string,
  signal?: AbortSignal,
): Promise<OrphanReport> {
  const data = await request<{ ok: true; report?: unknown }>(
    `/tasks/${encodeURIComponent(taskId)}/orphans`,
    { signal },
  )
  return normalizeOrphanReport(data.report)
}

/** 从目标目录中的卷重建任务索引；返回异步作业。 */
export async function startRebuild(taskId: string): Promise<RepairJob> {
  const data = await request<{ ok: true; job?: unknown }>(
    `/tasks/${encodeURIComponent(taskId)}/rebuild`,
    { method: 'POST' },
  )
  if (data.job === undefined || data.job === null) {
    throw new ApiError('服务没有返回索引重建任务。', 0)
  }
  const job = normalizeRepairJob(data.job)
  if (job.id === '') throw new ApiError('服务没有返回索引重建任务编号。', 0)
  return job
}

export type CleanupMode = 'quarantine' | 'delete'

/**
 * 隔离或删除目标目录中的文件。
 * names 为“未记录的卷”的文件名；others 为“其他文件”的 rel（相对目标目录路径）。
 * 两组都显式发送（即使为空数组），避免服务端把缺省理解成“处理全部 items”。
 * allowDlist 仅在清理未记录 dlist 时必须显式传 true，服务端据此放行；
 * 不传由服务端返回 409 拒绝。
 */
export async function startCleanup(
  taskId: string,
  mode: CleanupMode,
  names: string[],
  others: string[],
  allowDlist = false,
): Promise<RepairJob> {
  const data = await request<{ ok: true; job?: unknown }>(
    `/tasks/${encodeURIComponent(taskId)}/orphans/cleanup`,
    {
      method: 'POST',
      body: { mode, names, others, ...(allowDlist ? { allow_dlist: true } : {}) },
    },
  )
  if (data.job === undefined || data.job === null) {
    throw new ApiError('服务没有返回清理任务。', 0)
  }
  const job = normalizeRepairJob(data.job)
  if (job.id === '') throw new ApiError('服务没有返回清理任务编号。', 0)
  return job
}

export async function fetchVersion(): Promise<string> {
  const data = await request<{ ok: true; version?: string }>('/version')
  return data.version ?? ''
}

// ---- 检查更新 ----

const UPDATE_STATUSES: UpdateStatus[] = [
  'update_available',
  'up_to_date',
  'no_releases',
  'dev_build',
]

/** 只接受契约内的四种状态；未知值直接报错，避免把异常结果当正常版本展示。 */
function normalizeUpdateStatus(value: unknown): UpdateStatus {
  if (typeof value !== 'string' || !UPDATE_STATUSES.includes(value as UpdateStatus)) {
    throw new ApiError('服务返回了无法识别的更新状态。', 0)
  }
  return value as UpdateStatus
}

function normalizeUpdateAssets(raw: unknown): UpdateAsset[] {
  if (!Array.isArray(raw)) return []
  const assets: UpdateAsset[] = []
  for (const item of raw) {
    const record = asRecord(item)
    const name = textField(record, 'name')
    const url = textField(record, 'url')
    if (name === '' || url === '') continue
    assets.push({ name, url, size: numberField(record, 'size') })
  }
  return assets
}

function normalizeUpdateResult(raw: unknown): UpdateCheckResult {
  const record = asRecord(raw)
  return {
    status: normalizeUpdateStatus(record.status),
    current_version: textField(record, 'current_version'),
    latest_version: textField(record, 'latest_version'),
    published_at: textField(record, 'published_at'),
    release_notes: textField(record, 'release_notes'),
    release_url: textField(record, 'release_url'),
    download_url_github: textField(record, 'download_url_github'),
    assets: normalizeUpdateAssets(record.assets),
    sources_checked: stringArrayField(record, 'sources_checked'),
    sources_ok: stringArrayField(record, 'sources_ok'),
  }
}

/** GET /api/update/check：查询最新发布版本，错误由 request 统一归一化为 ApiError。 */
export async function checkUpdate(signal?: AbortSignal): Promise<UpdateCheckResult> {
  return normalizeUpdateResult(await request<unknown>('/update/check', { signal }))
}

/**
 * POST /api/update/apply：自动下载并替换程序，stage 表示进度。
 * 无权限/目录只读时后端返回 403，request 会把服务端 message 放进 ApiError。
 */
export async function applyUpdate(source: UpdateSource): Promise<UpdateApplyResult> {
  const data = await request<unknown>('/update/apply', { method: 'POST', body: { source } })
  const record = asRecord(data)
  const latestVersion = textField(record, 'latest_version')
  const message = textField(record, 'message')
  return {
    ok: true,
    stage: textField(record, 'stage'),
    ...(latestVersion === '' ? {} : { latest_version: latestVersion }),
    ...(message === '' ? {} : { message }),
  }
}

/** POST /api/update/download：只下载新版本到本地，由用户手动替换。 */
export async function downloadUpdate(source: UpdateSource): Promise<UpdateDownloadResult> {
  const data = await request<unknown>('/update/download', { method: 'POST', body: { source } })
  const record = asRecord(data)
  return {
    ok: true,
    path: textField(record, 'path'),
    version: textField(record, 'version'),
  }
}

function normalizeSystemHistory(raw: unknown): SystemHistoryPoint[] {
  if (!Array.isArray(raw)) return []
  const points: SystemHistoryPoint[] = []
  for (const item of raw) {
    const record = asRecord(item)
    const time = Number(record.time)
    if (!Number.isFinite(time) || time <= 0) continue
    points.push({
      time,
      cpu_usage: numberField(record, 'cpu_usage'),
      process_cpu_usage: numberField(record, 'process_cpu_usage'),
      process_memory: numberField(record, 'process_memory'),
      heap_alloc: numberField(record, 'heap_alloc'),
      network_rx_speed: numberField(record, 'network_rx_speed'),
      network_tx_speed: numberField(record, 'network_tx_speed'),
      read_speed: numberField(record, 'read_speed'),
      write_speed: numberField(record, 'write_speed'),
    })
  }
  return points
}

/** GET /api/system 的运行状态；缺失字段按空值/零处理，避免页面崩溃。 */
function normalizeSystemStatus(raw: unknown): SystemStatus {
  const record = asRecord(raw)
  return {
    ok: record.ok !== false,
    version: textField(record, 'version'),
    started_at: textField(record, 'started_at'),
    sampled_at: textField(record, 'sampled_at'),
    uptime_seconds: numberField(record, 'uptime_seconds'),
    data_dir: textField(record, 'data_dir'),
    listen: textField(record, 'listen'),
    go_version: textField(record, 'go_version'),
    os: textField(record, 'os'),
    arch: textField(record, 'arch'),
    num_cpu: numberField(record, 'num_cpu'),
    goroutines: numberField(record, 'goroutines'),
    heap_alloc: numberField(record, 'heap_alloc'),
    heap_sys: numberField(record, 'heap_sys'),
    sys: numberField(record, 'sys'),
    cpu_usage: numberField(record, 'cpu_usage'),
    process_cpu_usage: numberField(record, 'process_cpu_usage'),
    memory_total: numberField(record, 'memory_total'),
    memory_available: numberField(record, 'memory_available'),
    process_memory: numberField(record, 'process_memory'),
    network_rx_speed: numberField(record, 'network_rx_speed'),
    network_tx_speed: numberField(record, 'network_tx_speed'),
    sample_interval_ms: numberField(record, 'sample_interval_ms'),
    tasks_total: numberField(record, 'tasks_total'),
    active_tasks: numberField(record, 'active_tasks'),
    warnings: numberField(record, 'warnings'),
    errors: numberField(record, 'errors'),
    history: normalizeSystemHistory(record.history),
  }
}

export async function fetchSystemStatus(): Promise<SystemStatus> {
  return normalizeSystemStatus(await request<unknown>('/system'))
}

// ---- 设置 ----

function normalizeSettings(raw: unknown): SettingsMap {
  const record = asRecord(raw)
  const out: SettingsMap = {}
  for (const [key, value] of Object.entries(record)) {
    if (typeof value === 'string') {
      out[key] = value
    } else if (typeof value === 'number' || typeof value === 'boolean') {
      out[key] = String(value)
    }
  }
  return out
}

export async function getSettings(signal?: AbortSignal): Promise<SettingsMap> {
  const data = await request<{ ok: true; settings?: unknown }>('/settings', { signal })
  return normalizeSettings(data.settings)
}

export async function updateSettings(
  settings: Record<string, string>,
): Promise<SettingsUpdateResult> {
  const data = await request<{
    ok: true
    settings?: unknown
    restart_required?: unknown
  }>('/settings', { method: 'PUT', body: { settings } })
  return {
    settings: normalizeSettings(data.settings),
    restartRequired: data.restart_required === true,
  }
}

// ---- 任务配置 YAML 导入导出 ----

export function normalizeImportResult(raw: unknown): ConfigImportResult {
  const record = asRecord(raw)
  const imported: ConfigImportItem[] = Array.isArray(record.imported)
    ? record.imported.flatMap((item) => {
        const entry = asRecord(item)
        const id = textField(entry, 'id')
        if (id === '') return []
        const action: ConfigImportAction = entry.action === 'updated' ? 'updated' : 'created'
        return [{ id, action }]
      })
    : []
  const errors = Array.isArray(record.errors)
    ? record.errors.flatMap((item) => {
        const entry = asRecord(item)
        const error = textField(entry, 'error')
        if (error === '') return []
        return [{ id: textField(entry, 'id'), error }]
      })
    : []
  return { imported, errors }
}

/** 下载任务导出文件；返回原始 Blob，由调用方触发浏览器保存。 */
export async function exportConfig(): Promise<Blob> {
  let response: Response
  try {
    response = await fetch('/api/config/export', {
      headers: { Accept: 'application/yaml' },
      cache: 'no-store',
    })
  } catch {
    throw new ApiError('无法连接到服务，请确认 AutoBackup 正在运行。', 0)
  }
  if (!response.ok) {
    let message = `导出失败（HTTP ${response.status}）`
    try {
      const text = await response.text()
      const parsed = JSON.parse(text) as { error?: unknown }
      if (typeof parsed.error === 'string' && parsed.error !== '') message = parsed.error
    } catch {
      // 保留默认错误文本。
    }
    throw new ApiError(message, response.status)
  }
  return response.blob()
}

export async function importConfig(text: string): Promise<ConfigImportResult> {
  const data = await request<{ ok: true; imported?: unknown; errors?: unknown }>(
    '/config/import',
    { method: 'POST', rawBody: text },
  )
  return normalizeImportResult(data)
}

/** 版本导出下载地址；全量用 version，增量用 version_id。 */
export function versionExportURL(taskId: string, version: RestoreVersion): string {
  const params = new URLSearchParams()
  if (version.kind === 'full') params.set('version', version.name)
  else params.set('version_id', String(version.id))
  return `/api/tasks/${encodeURIComponent(taskId)}/export?${params.toString()}`
}

// ---- 目录浏览 ----

function normalizeFsEntries(raw: unknown): FsEntry[] {
  if (!Array.isArray(raw)) return []
  const entries: FsEntry[] = []
  for (const item of raw) {
    const record = asRecord(item)
    const name = textField(record, 'name')
    const path = textField(record, 'path')
    if (name === '' || path === '') continue
    entries.push({ name, path, is_dir: record.is_dir !== false })
  }
  return entries
}

export async function listFs(path = '', signal?: AbortSignal): Promise<FsListing> {
  const query = path === '' ? '' : `?path=${encodeURIComponent(path)}`
  const data = await request<{
    ok: true
    roots?: unknown
    path?: unknown
    parent?: unknown
    entries?: unknown
  }>(`/fs/list${query}`, { signal })
  return {
    roots: Array.isArray(data.roots)
      ? data.roots.filter((item): item is string => typeof item === 'string')
      : [],
    path: typeof data.path === 'string' ? data.path : '',
    parent: typeof data.parent === 'string' ? data.parent : '',
    entries: normalizeFsEntries(data.entries),
  }
}
