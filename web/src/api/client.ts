import type {
  BatchResult,
  RestoreFileEntry,
  RestoreFilePage,
  RestoreJob,
  RestoreJobStatus,
  RestoreRequest,
  RestoreVersion,
  RunRecord,
  StateSnapshot,
  TaskDTO,
  TaskPayload,
} from './types'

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
  signal?: AbortSignal
}

interface ErrorBody {
  ok?: boolean
  error?: unknown
  field?: unknown
  step?: unknown
}

async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const hasBody = options.body !== undefined
  let response: Response
  try {
    response = await fetch(`/api${path}`, {
      method: options.method ?? 'GET',
      headers: {
        Accept: 'application/json',
        ...(hasBody ? { 'Content-Type': 'application/json' } : {}),
      },
      body: hasBody ? JSON.stringify(options.body) : undefined,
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

// /api/state 是裸快照（没有 ok 包装）；同时兼容未来可能包一层 snapshot 的实现。
type StateResponse = Partial<StateSnapshot> & {
  ok?: boolean
  snapshot?: Partial<StateSnapshot>
}

function asArray<T>(value: unknown): T[] {
  return Array.isArray(value) ? (value as T[]) : []
}

/** 统一 /api/state 与 SSE 帧的形状，避免服务端字段缺失导致页面崩溃。 */
export function normalizeSnapshot(raw: unknown): StateSnapshot {
  const record = raw !== null && typeof raw === 'object' ? (raw as StateResponse) : {}
  const source = record.snapshot ?? record
  return {
    tasks: asArray(source.tasks),
    active: asArray(source.active),
    logs: asArray(source.logs),
    warnings: asArray(source.warnings),
    message: typeof source.message === 'string' ? source.message : '',
    error_count: Number(source.error_count) || 0,
    warning_count: Number(source.warning_count) || 0,
  }
}

function normalizeTask(raw: TaskDTO): TaskDTO {
  return {
    ...raw,
    filters: Array.isArray(raw.filters) ? raw.filters : [],
    schedule_days: raw.schedule_days || 'all',
  }
}

export async function fetchState(signal?: AbortSignal): Promise<StateSnapshot> {
  const data = await request<StateResponse>('/state', { signal })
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

export async function deleteTask(id: string): Promise<void> {
  await request<{ ok: true }>(`/tasks/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

export async function runTask(id: string): Promise<void> {
  await request<{ ok: true }>(`/tasks/${encodeURIComponent(id)}/run`, { method: 'POST' })
}

export async function cancelTask(id: string): Promise<void> {
  await request<{ ok: true }>(`/tasks/${encodeURIComponent(id)}/cancel`, { method: 'POST' })
}

export async function runTasks(ids: string[]): Promise<BatchResult[]> {
  const data = await request<{ ok: true; results?: BatchResult[] }>('/tasks/run', {
    method: 'POST',
    body: { ids },
  })
  return asArray<BatchResult>(data.results)
}

export async function cancelTasks(ids: string[]): Promise<BatchResult[]> {
  const data = await request<{ ok: true; results?: BatchResult[] }>('/tasks/cancel', {
    method: 'POST',
    body: { ids },
  })
  return asArray<BatchResult>(data.results)
}

export async function listRuns(id: string, limit = 50): Promise<RunRecord[]> {
  const data = await request<{ ok: true; runs?: RunRecord[] }>(
    `/tasks/${encodeURIComponent(id)}/runs?limit=${encodeURIComponent(String(limit))}`,
  )
  return asArray<RunRecord>(data.runs)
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

function normalizeVersion(raw: unknown): RestoreVersion | null {
  const record = asRecord(raw)
  if (record.kind === 'incremental' || (record.kind === undefined && record.id !== undefined)) {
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
  if (value === 'canceled') return 'cancelled'
  if (value === 'success' || value === 'complete' || value === 'completed') return 'done'
  if (value === 'failed' || value === 'failure') return 'error'
  return JOB_STATUSES.includes(value as RestoreJobStatus)
    ? (value as RestoreJobStatus)
    : 'running'
}

function normalizeRestoreJob(raw: unknown): RestoreJob {
  const record = asRecord(raw)
  const status = normalizeJobStatus(record.status)
  const warnings: string[] = []
  let warningCount = 0
  if (Array.isArray(record.warnings)) {
    for (const item of record.warnings) {
      if (typeof item === 'string' && item !== '') {
        warnings.push(item)
        continue
      }
      const detail = asRecord(item)
      const message = textField(detail, 'message') || textField(detail, 'text')
      if (message !== '') warnings.push(message)
    }
    warningCount = record.warnings.length
  } else {
    warningCount = numberField(record, 'warnings')
  }
  warningCount = Math.max(warningCount, numberField(record, 'warning_count'))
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
    warnings,
    warning_count: warningCount,
    error: textField(record, 'error'),
    started_at: textField(record, 'started_at'),
    finished_at: textField(record, 'finished_at'),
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
  const data = await request<{ ok: true; files?: unknown; total?: unknown }>(
    `/tasks/${encodeURIComponent(taskId)}/files?${query.toString()}`,
    { signal },
  )
  const files = Array.isArray(data.files)
    ? data.files
        .map((item) => normalizeFileEntry(item))
        .filter((item): item is RestoreFileEntry => item !== null)
    : []
  const total = Number(data.total)
  return { files, total: Number.isFinite(total) && total >= 0 ? total : files.length }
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

export async function fetchVersion(): Promise<string> {
  const data = await request<{ ok: true; version?: string }>('/version')
  return data.version ?? ''
}
