/**
 * 开发期 mock API。
 *
 * P1-2 的真实 API 与前端并行开发；这里提供与 docs/DEVELOPMENT.md 14.3
 * 契约一致的内存实现，让 `npm run dev` / `npm run preview` 可以独立验收
 * 列表、向导、运行进度、批量操作与 SSE。生产构建不会启用这些钩子。
 */
import type { IncomingMessage, ServerResponse } from 'node:http'
import type { Plugin } from 'vite'
import type {
  ActiveProgress,
  BatchResult,
  LogEntry,
  RunRecord,
  StateSnapshot,
  TaskDTO,
  TaskFilter,
  TaskType,
} from '../src/api/types'
import { patternError } from '../src/utils/pattern.ts'

const MiB = 1024 * 1024
const MAX_LOGS = 500

type Next = (err?: unknown) => void
type MockTimer = {
  interval?: ReturnType<typeof setInterval>
  timeout?: ReturnType<typeof setTimeout>
}

class BadRequest extends Error {}

const tasks = new Map<string, TaskDTO>()
const runsByTask = new Map<string, RunRecord[]>()
const activeTasks = new Map<string, ActiveProgress>()
const timers = new Map<string, MockTimer>()
const sseClients = new Set<ServerResponse>()
const logBuffer: LogEntry[] = []
const warningBuffer: string[] = []
let message = '开发模式 mock API 已启动'
let errorCount = 0

function pad2(value: number): string {
  return String(value).padStart(2, '0')
}

function timeLabel(date = new Date()): string {
  return `${pad2(date.getHours())}:${pad2(date.getMinutes())}:${pad2(date.getSeconds())}`
}

function dateTimeLabel(date = new Date()): string {
  return `${date.getFullYear()}.${date.getMonth() + 1}.${date.getDate()} ${date.getHours()}:${pad2(date.getMinutes())}`
}

function nextRunLabel(schedule: string, days: string): string {
  const fixed = /^(\d{1,2}):(\d{2})$/.exec(schedule)
  if (fixed) {
    const date = new Date()
    date.setHours(Number(fixed[1]), Number(fixed[2]), 0, 0)
    if (date.getTime() <= Date.now()) {
      date.setDate(date.getDate() + 1)
    }
    // 只在固定时间计划里模拟星期过滤：跳过未选中的星期。
    if (days !== '' && days.toLowerCase() !== 'all') {
      const allowed = new Set(days.split(',').map((part) => Number(part.trim())))
      for (let i = 0; i < 8; i += 1) {
        const weekday = date.getDay() === 0 ? 7 : date.getDay()
        if (allowed.has(weekday)) break
        date.setDate(date.getDate() + 1)
      }
    }
    return dateTimeLabel(date)
  }
  const interval = /^(\d+)([mhd])$/.exec(schedule)
  if (interval) {
    const n = Number(interval[1])
    const unit = interval[2]
    const ms = unit === 'm' ? 60_000 : unit === 'h' ? 3_600_000 : 86_400_000
    return dateTimeLabel(new Date(Date.now() + n * ms))
  }
  return '—'
}

function outputPath(task: TaskDTO): string {
  const separator = task.target_path.includes('\\') ? '\\' : '/'
  const now = new Date()
  const stamp = `${now.getFullYear()}${pad2(now.getMonth() + 1)}${pad2(now.getDate())}_${pad2(
    now.getHours(),
  )}${pad2(now.getMinutes())}${pad2(now.getSeconds())}`
  return `${task.target_path.replace(/[\\/]+$/, '')}${separator}${task.id}_${stamp}.zip`
}

function stateSnapshot(): StateSnapshot {
  const runtimeTasks = [...tasks.values()]
    .sort((a, b) => a.id.localeCompare(b.id))
    .map((task) => ({
      id: task.id,
      name: task.name,
      type: task.type,
      schedule: task.schedule,
      source: task.source_path,
      next_run: task.next_run,
      status: task.status,
      last_run: task.last_run,
      last_elapsed: task.last_elapsed,
    }))
  return {
    tasks: runtimeTasks,
    active: [...activeTasks.values()].map((item) => ({ ...item })),
    logs: logBuffer.map((entry) => ({ ...entry })),
    warnings: [...warningBuffer],
    message,
    error_count: errorCount,
    warning_count: warningBuffer.length,
  }
}

function broadcast(): void {
  const frame = `data: ${JSON.stringify(stateSnapshot())}\n\n`
  for (const client of sseClients) {
    try {
      client.write(frame)
    } catch {
      sseClients.delete(client)
    }
  }
}

function appendLog(level: string, msg: string): void {
  logBuffer.push({ time: timeLabel(), level, msg })
  if (logBuffer.length > MAX_LOGS) {
    logBuffer.splice(0, logBuffer.length - MAX_LOGS)
  }
  broadcast()
}

function createTaskDTO(seed: Pick<TaskDTO, 'id' | 'name' | 'type' | 'source_path' | 'target_path'> & Partial<TaskDTO>): TaskDTO {
  const nowIso = new Date().toISOString()
  const task: TaskDTO = {
    enabled: true,
    depth: 0,
    schedule: '02:00',
    schedule_days: 'all',
    compression_level: 6,
    auto_delete: true,
    keep_count: 5,
    keep_versions: 0,
    keep_time: '',
    blocksize: MiB,
    dblock_size: 50 * MiB,
    filters: [],
    created_at: nowIso,
    updated_at: nowIso,
    status: 'idle',
    next_run: '',
    last_run: '',
    last_elapsed: '',
    ...seed,
  }
  task.next_run = task.next_run || nextRunLabel(task.schedule, task.schedule_days)
  return task
}

function seed(): void {
  tasks.set(
    'dfk',
    createTaskDTO({
      id: 'dfk',
      name: '我的世界存档',
      type: 'full',
      source_path: 'L:\\mc\\dfk',
      target_path: 'D:\\backup',
      schedule: '02:00',
      schedule_days: 'all',
      compression_level: 6,
      auto_delete: true,
      keep_count: 5,
      last_run: '2026.12.8 2:00',
      last_elapsed: '1.2m',
      filters: [
        { kind: 'exclude', pattern: '(?i)\\.tmp$' },
        { kind: 'exclude', pattern: '(?i)\\.lock$' },
      ],
    }),
  )
  tasks.set(
    'photos',
    createTaskDTO({
      id: 'photos',
      name: '照片归档',
      type: 'incremental',
      source_path: 'D:\\Photos',
      target_path: 'E:\\backup',
      schedule: '6h',
      schedule_days: 'all',
      compression_level: 7,
      auto_delete: false,
      keep_versions: 3,
      keep_time: '30d',
      blocksize: MiB,
      dblock_size: 100 * MiB,
    }),
  )
  runsByTask.set('dfk', [
    {
      id: 'run-dfk-1',
      task_id: 'dfk',
      kind: 'full',
      started_at: '2026-12-08T02:00:00Z',
      finished_at: '2026-12-08T02:01:12Z',
      status: 'success',
      files_total: 1200,
      files_done: 1200,
      bytes_total: 5_368_709_120,
      bytes_done: 5_368_709_120,
      output: 'D:\\backup\\dfk_20261208_020000.zip',
      error: '',
    },
  ])
  runsByTask.set('photos', [])
  warningBuffer.push('photos: 跳过 1 个被占用的文件（示例警告）')
  logBuffer.push(
    { time: '02:00:00', level: 'INFO', msg: '[dfk] 完成 — 1200 files, 用时 1.2m, D:\\backup\\dfk_20261208_020000.zip' },
    { time: '02:00:01', level: 'INFO', msg: '[photos] 版本 v3 完成，新增 42 个块' },
    { time: '02:00:02', level: 'WARN', msg: '[photos] 跳过文件 photos/raw/locked.raw: 文件被占用' },
  )
}

seed()

function isRunning(status: string): boolean {
  return [
    'queued',
    'pending',
    'running',
    'scanning',
    'compressing',
    'processing',
    'chunking',
    'uploading',
    'finalizing',
  ].includes(status.toLowerCase())
}

function startTask(id: string): string | undefined {
  const task = tasks.get(id)
  if (task === undefined) return '任务不存在'
  if (isRunning(task.status)) return '任务已在运行'
  task.status = 'queued'
  appendLog('INFO', `[${id}] 已加入运行队列`)
  const timeout = setTimeout(() => beginRun(id), 350)
  timers.set(id, { timeout })
  return undefined
}

function beginRun(id: string): void {
  const task = tasks.get(id)
  if (task === undefined || task.status !== 'queued') return
  task.status = 'running'
  const totalFiles = 120
  const totalBytes = totalFiles * 4 * MiB
  activeTasks.set(id, {
    task_id: id,
    phase: 'scanning',
    files_total: totalFiles,
    files_done: 0,
    bytes_total: totalBytes,
    bytes_done: 0,
    current_file: '',
    read_speed: 0,
    write_speed: 0,
    output_path: outputPath(task),
  })
  appendLog('INFO', `[扫描] 正在统计文件: ${task.source_path}`)
  const interval = setInterval(() => tickRun(id), 700)
  timers.set(id, { interval })
}

function tickRun(id: string): void {
  const task = tasks.get(id)
  const item = activeTasks.get(id)
  if (task === undefined || item === undefined) return

  const filesStep = Math.max(1, Math.ceil(item.files_total / 14))
  item.files_done = Math.min(item.files_total, item.files_done + filesStep)
  item.bytes_done = Math.min(
    item.bytes_total,
    Math.round(item.bytes_total * (item.files_done / item.files_total)),
  )
  item.phase =
    item.files_done < item.files_total * 0.15
      ? 'scanning'
      : item.files_done >= item.files_total
        ? 'finalizing'
        : 'compressing'
  item.current_file = `world/region/r.${pad2(item.files_done % 32)}.${pad2(item.files_done % 24)}.mca`
  item.read_speed = 40 * MiB + Math.random() * 30 * MiB
  item.write_speed = 15 * MiB + Math.random() * 10 * MiB

  if (item.files_done % (filesStep * 3) === 0 || item.files_done >= item.files_total) {
    const pct = ((item.files_done / item.files_total) * 100).toFixed(1)
    appendLog(
      'INFO',
      `[压缩] ${item.files_done}/${item.files_total} 文件, ${pct}%, ${item.current_file}`,
    )
  } else {
    broadcast()
  }

  if (item.files_done >= item.files_total) {
    finishRun(id, false)
  }
}

function finishRun(id: string, cancelled: boolean): void {
  const timer = timers.get(id)
  if (timer !== undefined) {
    if (timer.interval !== undefined) clearInterval(timer.interval)
    if (timer.timeout !== undefined) clearTimeout(timer.timeout)
    timers.delete(id)
  }

  const task = tasks.get(id)
  const progress = activeTasks.get(id)
  activeTasks.delete(id)
  if (task === undefined) return

  task.status = 'idle'
  task.last_run = dateTimeLabel()
  task.last_elapsed = cancelled ? '0.1m' : '0.2m'
  task.next_run = nextRunLabel(task.schedule, task.schedule_days)

  const filesTotal = progress?.files_total ?? 0
  const bytesTotal = progress?.bytes_total ?? 0
  const output = progress?.output_path ?? outputPath(task)
  const text = cancelled
    ? `[${id}] 已取消`
    : `[${id}] 完成 — ${filesTotal} files, 用时 0.2m, ${output}`
  message = text

  const record: RunRecord = {
    id: `run-${id}-${Date.now()}`,
    task_id: id,
    kind: task.type,
    started_at: new Date(Date.now() - 12_000).toISOString(),
    finished_at: new Date().toISOString(),
    status: cancelled ? 'cancelled' : 'success',
    files_total: filesTotal,
    files_done: cancelled ? (progress?.files_done ?? 0) : filesTotal,
    bytes_total: bytesTotal,
    bytes_done: cancelled ? (progress?.bytes_done ?? 0) : bytesTotal,
    output,
    error: '',
  }
  const list = runsByTask.get(id) ?? []
  list.unshift(record)
  runsByTask.set(id, list)

  appendLog(cancelled ? 'WARN' : 'INFO', text)
}

function cancelRun(id: string): string | undefined {
  const task = tasks.get(id)
  if (task === undefined) return '任务不存在'
  if (!isRunning(task.status)) return undefined
  finishRun(id, true)
  return undefined
}

function str(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

function num(value: unknown, fallback: number): number {
  const parsed = Number(value)
  return Number.isFinite(parsed) ? parsed : fallback
}

function bool(value: unknown, fallback: boolean): boolean {
  return typeof value === 'boolean' ? value : fallback
}

function isAbsolutePath(value: string): boolean {
  return /^(?:[A-Za-z]:[\\/]|\\\\[^\\/]+[\\/][^\\/]+|\/)/.test(value.trim())
}

function parseFilters(value: unknown): TaskFilter[] {
  if (!Array.isArray(value)) return []
  const result: TaskFilter[] = []
  for (const raw of value) {
    if (raw === null || typeof raw !== 'object') continue
    const item = raw as Record<string, unknown>
    result.push({
      kind: item.kind === 'include' ? 'include' : 'exclude',
      pattern: str(item.pattern),
    })
  }
  return result
}

interface ValidationIssue {
  field: string
  step: number
  error: string
}

function validate(body: Record<string, unknown>, id: string, isCreate: boolean): ValidationIssue | null {
  if (isCreate && !/^[A-Za-z0-9_.-]{1,64}$/.test(id)) {
    return { field: 'id', step: 1, error: '任务 ID 只能包含字母、数字、下划线、点和短横线，长度 1-64' }
  }
  if (str(body.name).trim() === '') {
    return { field: 'name', step: 1, error: '任务名称不能为空' }
  }
  const type = str(body.type)
  if (type !== 'full' && type !== 'incremental') {
    return { field: 'type', step: 1, error: '任务类型必须是 full 或 incremental' }
  }
  if (!isAbsolutePath(str(body.source_path))) {
    return { field: 'source_path', step: 3, error: '源目录必须是绝对路径' }
  }
  if (!isAbsolutePath(str(body.target_path))) {
    return { field: 'target_path', step: 2, error: '目标目录必须是绝对路径' }
  }
  const compression = num(body.compression_level, 0)
  if (!Number.isInteger(compression) || compression < 1 || compression > 9) {
    return { field: 'compression_level', step: 2, error: '压缩级别必须是 1-9 的整数' }
  }
  const depth = num(body.depth, -1)
  if (!Number.isInteger(depth) || depth < 0) {
    return { field: 'depth', step: 3, error: '目录深度必须大于等于 0' }
  }
  const blocksize = num(body.blocksize, 0)
  if (blocksize <= 0) {
    return { field: 'blocksize', step: 2, error: '块大小必须大于 0' }
  }
  const dblockSize = num(body.dblock_size, 0)
  if (dblockSize <= 0) {
    return { field: 'dblock_size', step: 2, error: '数据卷大小必须大于 0' }
  }
  const keepCount = num(body.keep_count, -1)
  if (!Number.isInteger(keepCount) || keepCount < 0) {
    return { field: 'keep_count', step: 5, error: '保留份数必须大于等于 0' }
  }
  const keepVersions = num(body.keep_versions, -1)
  if (!Number.isInteger(keepVersions) || keepVersions < 0) {
    return { field: 'keep_versions', step: 5, error: '保留版本数必须大于等于 0' }
  }
  const keepTime = str(body.keep_time).trim()
  if (keepTime !== '' && !/^[1-9]\d*[mhd]$/.test(keepTime)) {
    return { field: 'keep_time', step: 5, error: '保留时间格式应为 Nm、Nh 或 Nd' }
  }
  const schedule = str(body.schedule).trim()
  if (schedule === '') {
    return { field: 'schedule', step: 4, error: '调度计划不能为空' }
  }
  if (!/^([01]\d|2[0-3]):[0-5]\d$/.test(schedule) && !/^\d+[mhd]$/.test(schedule)) {
    return { field: 'schedule', step: 4, error: '调度计划应为 HH:MM、Nm、Nh 或 Nd' }
  }
  const days = str(body.schedule_days).trim()
  if (days !== '' && days.toLowerCase() !== 'all') {
    for (const part of days.split(',')) {
      const n = Number(part.trim())
      if (!Number.isInteger(n) || n < 1 || n > 7) {
        return { field: 'schedule_days', step: 4, error: '星期过滤必须是 1-7 或 all' }
      }
    }
  }
  if (body.filters !== undefined) {
    if (!Array.isArray(body.filters)) {
      return { field: 'filters', step: 3, error: '过滤器必须是数组' }
    }
    for (const raw of body.filters) {
      if (raw === null || typeof raw !== 'object') {
        return { field: 'filters', step: 3, error: '过滤器条目格式无效' }
      }
      const item = raw as Record<string, unknown>
      if (item.kind !== 'include' && item.kind !== 'exclude') {
        return { field: 'filters', step: 3, error: '过滤器类型必须是 include 或 exclude' }
      }
      try {
        if (patternError(str(item.pattern)) !== null) {
          return { field: 'filters', step: 3, error: '过滤器正则表达式无效' }
        }
      } catch {
        return { field: 'filters', step: 3, error: '过滤器正则表达式无效' }
      }
    }
  }
  return null
}

function buildTask(
  body: Record<string, unknown>,
  id: string,
  existing: TaskDTO | undefined,
): TaskDTO {
  const nowIso = new Date().toISOString()
  const typeValue = str(body.type)
  const type: TaskType =
    typeValue === 'incremental'
      ? 'incremental'
      : typeValue === 'full'
        ? 'full'
        : (existing?.type ?? 'full')
  const schedule = body.schedule !== undefined ? str(body.schedule).trim() : (existing?.schedule ?? '02:00')
  const scheduleDays =
    body.schedule_days !== undefined ? str(body.schedule_days).trim() : (existing?.schedule_days ?? 'all')
  const filters =
    body.filters !== undefined ? parseFilters(body.filters) : (existing?.filters ?? [])

  return {
    id,
    name: body.name !== undefined ? str(body.name).trim() : (existing?.name ?? ''),
    type,
    enabled: body.enabled !== undefined ? bool(body.enabled, true) : (existing?.enabled ?? true),
    source_path: body.source_path !== undefined ? str(body.source_path).trim() : (existing?.source_path ?? ''),
    target_path: body.target_path !== undefined ? str(body.target_path).trim() : (existing?.target_path ?? ''),
    depth: body.depth !== undefined ? Math.trunc(num(body.depth, 0)) : (existing?.depth ?? 0),
    schedule,
    schedule_days: scheduleDays === '' ? 'all' : scheduleDays,
    compression_level:
      body.compression_level !== undefined
        ? Math.trunc(num(body.compression_level, 6))
        : (existing?.compression_level ?? 6),
    auto_delete:
      body.auto_delete !== undefined ? bool(body.auto_delete, true) : (existing?.auto_delete ?? true),
    keep_count:
      body.keep_count !== undefined ? Math.trunc(num(body.keep_count, 5)) : (existing?.keep_count ?? 5),
    keep_versions:
      body.keep_versions !== undefined
        ? Math.trunc(num(body.keep_versions, 0))
        : (existing?.keep_versions ?? 0),
    keep_time: body.keep_time !== undefined ? str(body.keep_time).trim() : (existing?.keep_time ?? ''),
    blocksize:
      body.blocksize !== undefined ? Math.trunc(num(body.blocksize, MiB)) : (existing?.blocksize ?? MiB),
    dblock_size:
      body.dblock_size !== undefined
        ? Math.trunc(num(body.dblock_size, 50 * MiB))
        : (existing?.dblock_size ?? 50 * MiB),
    filters,
    created_at: existing?.created_at ?? nowIso,
    updated_at: nowIso,
    status: existing?.status ?? 'idle',
    next_run: nextRunLabel(schedule, scheduleDays),
    last_run: existing?.last_run ?? '',
    last_elapsed: existing?.last_elapsed ?? '',
  }
}

function sendJSON(res: ServerResponse, status: number, body: unknown): void {
  if (res.headersSent) return
  const data = JSON.stringify(body)
  res.statusCode = status
  res.setHeader('Content-Type', 'application/json; charset=utf-8')
  res.setHeader('Cache-Control', 'no-store')
  res.end(data)
}

function sendError(
  res: ServerResponse,
  status: number,
  error: string,
  extra?: { field?: string; step?: number },
): void {
  sendJSON(res, status, { ok: false, error, ...extra })
}

async function readJSON(req: IncomingMessage): Promise<Record<string, unknown>> {
  const chunks: Buffer[] = []
  let size = 0
  for await (const chunk of req) {
    const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk as string)
    size += buf.length
    if (size > 1_000_000) throw new BadRequest('请求体过大')
    chunks.push(buf)
  }
  if (chunks.length === 0) return {}
  const text = Buffer.concat(chunks).toString('utf8').trim()
  if (text === '') return {}
  let parsed: unknown
  try {
    parsed = JSON.parse(text)
  } catch {
    throw new BadRequest('请求体不是合法 JSON')
  }
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw new BadRequest('请求体必须是 JSON 对象')
  }
  return parsed as Record<string, unknown>
}

function handleEvents(req: IncomingMessage, res: ServerResponse): void {
  res.writeHead(200, {
    'Content-Type': 'text/event-stream; charset=utf-8',
    'Cache-Control': 'no-store',
    Connection: 'keep-alive',
    'X-Accel-Buffering': 'no',
  })
  res.write('retry: 2000\n\n')
  sseClients.add(res)
  res.write(`data: ${JSON.stringify(stateSnapshot())}\n\n`)
  req.on('close', () => {
    sseClients.delete(res)
  })
}

function decodeID(value: string): string {
  try {
    return decodeURIComponent(value)
  } catch {
    throw new BadRequest('任务 ID 编码无效')
  }
}

async function handleApi(req: IncomingMessage, res: ServerResponse): Promise<void> {
  const url = new URL(req.url ?? '/', 'http://mock.local')
  const path = url.pathname
  const method = (req.method ?? 'GET').toUpperCase()

  if (path === '/api/events') {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    handleEvents(req, res)
    return
  }

  if (path === '/api/state') {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    sendJSON(res, 200, stateSnapshot())
    return
  }

  if (path === '/api/version') {
    sendJSON(res, 200, { ok: true, version: '0.1.0-dev-mock' })
    return
  }

  if (path === '/api/tasks') {
    if (method === 'GET') {
      const list = [...tasks.values()].sort((a, b) => a.id.localeCompare(b.id))
      sendJSON(res, 200, { ok: true, tasks: list })
      return
    }
    if (method === 'POST') {
      const body = await readJSON(req)
      const id = str(body.id).trim()
      const issue = validate(body, id, true)
      if (issue !== null) {
        sendError(res, 400, issue.error, { field: issue.field, step: issue.step })
        return
      }
      if (tasks.has(id)) {
        sendError(res, 409, '任务 ID 已存在', { field: 'id', step: 1 })
        return
      }
      const task = buildTask(body, id, undefined)
      tasks.set(id, task)
      runsByTask.set(id, [])
      appendLog('INFO', `[${id}] 任务已创建`)
      sendJSON(res, 201, { ok: true, task })
      return
    }
    sendError(res, 405, 'method not allowed')
    return
  }

  if (path === '/api/tasks/run' || path === '/api/tasks/cancel') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const body = await readJSON(req)
    const ids = Array.isArray(body.ids) ? body.ids.map((id) => str(id)).filter((id) => id !== '') : []
    const results: BatchResult[] = ids.map((id) => {
      const error = path === '/api/tasks/run' ? startTask(id) : cancelRun(id)
      return error === undefined ? { id, ok: true } : { id, ok: false, error }
    })
    sendJSON(res, 200, { ok: true, results })
    return
  }

  const match = /^\/api\/tasks\/([^/]+)(?:\/(run|cancel|runs))?$/.exec(path)
  if (match === null) {
    sendError(res, 404, 'not found')
    return
  }
  const id = decodeID(match[1])
  const action = match[2] ?? ''
  const task = tasks.get(id)

  if (action === 'runs') {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    const limit = Math.max(1, Math.min(500, Number(url.searchParams.get('limit') ?? '50') || 50))
    const runs = (runsByTask.get(id) ?? []).slice(0, limit)
    sendJSON(res, 200, { ok: true, runs })
    return
  }

  if (action === 'run') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const error = startTask(id)
    if (error !== undefined) {
      sendError(res, task === undefined ? 404 : 409, error)
      return
    }
    sendJSON(res, 200, { ok: true })
    return
  }

  if (action === 'cancel') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const error = cancelRun(id)
    if (error !== undefined) {
      sendError(res, 404, error)
      return
    }
    sendJSON(res, 200, { ok: true })
    return
  }

  if (method === 'GET') {
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    sendJSON(res, 200, { ok: true, task })
    return
  }

  if (method === 'PUT') {
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    const body = await readJSON(req)
    const issue = validate(body, id, false)
    if (issue !== null) {
      sendError(res, 400, issue.error, { field: issue.field, step: issue.step })
      return
    }
    const updated = buildTask(body, id, task)
    tasks.set(id, updated)
    appendLog('INFO', `[${id}] 任务配置已更新`)
    sendJSON(res, 200, { ok: true, task: updated })
    return
  }

  if (method === 'DELETE') {
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    if (isRunning(task.status)) {
      sendError(res, 409, '任务正在运行，无法删除')
      return
    }
    tasks.delete(id)
    runsByTask.delete(id)
    appendLog('INFO', `[${id}] 任务已删除`)
    sendJSON(res, 200, { ok: true })
    return
  }

  sendError(res, 405, 'method not allowed')
}

function middleware(req: IncomingMessage, res: ServerResponse, next: Next): void {
  const path = (req.url ?? '').split('?')[0] ?? ''
  if (!path.startsWith('/api/')) {
    next()
    return
  }
  void handleApi(req, res).catch((err: unknown) => {
    if (err instanceof BadRequest) {
      sendError(res, 400, err.message)
      return
    }
    if (!res.headersSent) {
      const msg = err instanceof Error ? err.message : '未知错误'
      sendError(res, 500, `mock API 错误：${msg}`)
    } else {
      res.end()
    }
  })
}

const heartbeat = setInterval(() => {
  for (const client of sseClients) {
    try {
      client.write(': keep-alive\n\n')
    } catch {
      sseClients.delete(client)
    }
  }
}, 15_000)
heartbeat.unref()

export function mockApiPlugin(): Plugin {
  return {
    name: 'autobackup-mock-api',
    configureServer(server) {
      server.middlewares.use(middleware)
      server.httpServer?.on('close', () => {
        for (const timer of timers.values()) {
          if (timer.interval !== undefined) clearInterval(timer.interval)
          if (timer.timeout !== undefined) clearTimeout(timer.timeout)
        }
        timers.clear()
        for (const client of sseClients) client.end()
        sseClients.clear()
      })
    },
    configurePreviewServer(server) {
      server.middlewares.use(middleware)
    },
  }
}
