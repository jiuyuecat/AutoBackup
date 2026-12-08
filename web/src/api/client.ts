import type {
  BatchResult,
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

export async function fetchVersion(): Promise<string> {
  const data = await request<{ ok: true; version?: string }>('/version')
  return data.version ?? ''
}
