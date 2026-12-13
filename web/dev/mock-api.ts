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
  CustomSourceInfo,
  LogEntry,
  Notice,
  OrphanItem,
  OrphanReport,
  RepairJob,
  RestoreEntryType,
  RestoreFileEntry,
  RestoreJob,
  RestoreVersion,
  StateSnapshot,
  TaskDTO,
  TaskFilter,
  TaskType,
} from '../src/api/types'
import { patternError } from '../src/utils/pattern.ts'

const MiB = 1024 * 1024
const MAX_LOGS = 500
const MAX_BATCH_IDS = 1000
/** 与真实 config.SortOrderStep 一致，排序值按 0、10、20… 递增。 */
const SORT_ORDER_STEP = 10

type Next = (err?: unknown) => void
type MockTimer = {
  interval?: ReturnType<typeof setInterval>
  timeout?: ReturnType<typeof setTimeout>
}

class BadRequest extends Error {}

/** 仅 mock 批量接口使用；前端不再依赖该响应类型。 */
interface MockBatchResult {
  id: string
  ok: boolean
  error?: string
}

const tasks = new Map<string, TaskDTO>()
const activeTasks = new Map<string, ActiveProgress>()
const timers = new Map<string, MockTimer>()
const sseClients = new Set<ServerResponse>()
const logBuffer: LogEntry[] = []
const warningBuffer: string[] = []
// 完整通知列表：与真实后端一致，含 info（正常摘要）/warn/error 三级。
const noticeBuffer: Notice[] = []
const mockSettings: Record<string, string> = {
  'web.host': '::',
  'web.port': '8234',
  'log.level': 'info',
  'incr.seal_async': 'true',
  'update.prerelease': 'false',
}
/** 检查更新是否包含测试版；由 PUT /api/settings 的 update.prerelease 驱动。 */
let mockUpdatePrerelease = false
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

const CLOCK_TIME_PATTERN = /^([01]\d|2[0-3]):[0-5]\d$/

/** 与真实后端一致：逗号串只接受 HH:MM，升序去重后返回，非法返回 null。 */
function parseFixedTimes(schedule: string): string[] | null {
  const parts = schedule.split(',').map((part) => part.trim())
  const times: string[] = []
  for (const part of parts) {
    if (!CLOCK_TIME_PATTERN.test(part)) return null
    if (!times.includes(part)) times.push(part)
  }
  return times.sort()
}

/** 与真实后端一致：规范化计划；空值、混写、空项与非法时刻返回 null。 */
function normalizeSchedule(schedule: string): string | null {
  const trimmed = schedule.trim()
  if (trimmed === '') return null
  if (trimmed.includes(',')) {
    const times = parseFixedTimes(trimmed)
    return times === null ? null : times.join(',')
  }
  if (CLOCK_TIME_PATTERN.test(trimmed) || /^\d+[mhd]$/.test(trimmed)) return trimmed
  return null
}

function nextRunLabel(schedule: string, days: string): string {
  const fixedTimes = parseFixedTimes(schedule.trim())
  if (fixedTimes !== null) {
    const allowed =
      days.trim() !== '' && days.trim().toLowerCase() !== 'all'
        ? new Set(days.split(',').map((part) => Number(part.trim())))
        : null
    const date = new Date()
    // 逐日、逐时刻扫描，取所有候选中最早的未来时刻。
    for (let offset = 0; offset < 8; offset += 1) {
      const day = new Date(date)
      day.setDate(day.getDate() + offset)
      for (const time of fixedTimes) {
        const [hour, minute] = time.split(':').map(Number)
        const candidate = new Date(day)
        candidate.setHours(hour, minute, 0, 0)
        if (candidate.getTime() <= Date.now()) continue
        if (allowed !== null) {
          const weekday = candidate.getDay() === 0 ? 7 : candidate.getDay()
          if (!allowed.has(weekday)) continue
        }
        return dateTimeLabel(candidate)
      }
    }
    return '—'
  }
  const interval = /^(\d+)([mhd])$/.exec(schedule.trim())
  if (interval) {
    const n = Number(interval[1])
    const unit = interval[2]
    const ms = unit === 'm' ? 60_000 : unit === 'h' ? 3_600_000 : 86_400_000
    return dateTimeLabel(new Date(Date.now() + n * ms))
  }
  return '—'
}

/** 与真实后端一致：把匹配 prefix 的扁平记录折叠成当前目录的直接子项。 */
function immediateChildren(prefix: string, files: RestoreFileEntry[]): RestoreFileEntry[] {
  const base = prefix === '' ? '' : `${prefix}/`
  const byPath = new Map<string, RestoreFileEntry>()
  for (const file of files) {
    if (file.path === prefix) continue
    let rel = file.path
    if (base !== '') {
      if (!file.path.startsWith(base)) continue
      rel = file.path.slice(base.length)
    }
    if (rel === '') continue
    const slash = rel.indexOf('/')
    if (slash >= 0) {
      const child = `${base}${rel.slice(0, slash)}`
      if (!byPath.has(child)) {
        byPath.set(child, {
          path: child,
          type: 'dir',
          size: 0,
          mtime_ns: 0,
          mode: 0,
          attrs: 0,
          uid: 0,
          gid: 0,
          link_target: '',
        })
      }
      continue
    }
    byPath.set(file.path, file)
  }
  return [...byPath.values()].sort((a, b) => a.path.localeCompare(b.path))
}

function outputPath(task: TaskDTO): string {
  const separator = task.target_path.includes('\\') ? '\\' : '/'
  const now = new Date()
  const stamp = `${now.getFullYear()}${pad2(now.getMonth() + 1)}${pad2(now.getDate())}_${pad2(
    now.getHours(),
  )}${pad2(now.getMinutes())}${pad2(now.getSeconds())}`
  return `${task.target_path.replace(/[\\/]+$/, '')}${separator}${task.id}_${stamp}.zip`
}

/** 任务列表统一按 sort_order 排序，缺失时退化为 id 字典序，与真实后端展示一致。 */
function orderedTasks(): TaskDTO[] {
  const orderOf = (task: TaskDTO): number =>
    typeof task.sort_order === 'number' && Number.isFinite(task.sort_order)
      ? task.sort_order
      : Number.MAX_SAFE_INTEGER
  return [...tasks.values()].sort((a, b) => {
    const left = orderOf(a)
    const right = orderOf(b)
    return left === right ? a.id.localeCompare(b.id) : left - right
  })
}

function nextSortOrder(): number {
  let max = -SORT_ORDER_STEP
  for (const task of tasks.values()) {
    if (typeof task.sort_order === 'number' && Number.isFinite(task.sort_order)) {
      max = Math.max(max, task.sort_order)
    }
  }
  return max + SORT_ORDER_STEP
}

function stateSnapshot(): StateSnapshot {
  const runtimeTasks = orderedTasks().map((task) => ({
    id: task.id,
    name: task.name,
    type: task.type,
    sort_order: task.sort_order,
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
    notices: noticeBuffer.map((notice) => ({ ...notice })),
    message,
    error_count: errorCount,
    // 与真实后端一致：warning_count 只统计 warn/error，info 摘要不计。
    warning_count: noticeBuffer.filter((notice) => notice.level !== 'info').length,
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
    sort_order: 0,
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
  warningBuffer.push('photos: 跳过 1 个被占用的文件（示例警告）')
  // 分级通知示例：一条正常完成摘要（info）+ 一条警告（warn）。
  noticeBuffer.push(
    {
      text: '[dfk] 完成 — 1200 files, 用时 1.2m, D:\\backup\\dfk_20261208_020000.zip',
      level: 'info',
    },
    { text: 'photos: 跳过 1 个被占用的文件（示例警告）', level: 'warn' },
  )
  logBuffer.push(
    { time: '02:00:00', level: 'INFO', msg: '[dfk] 完成 — 1200 files, 用时 1.2m, D:\\backup\\dfk_20261208_020000.zip' },
    { time: '02:00:01', level: 'INFO', msg: '[photos] 版本 v3 完成，新增 42 个块' },
    { time: '02:00:02', level: 'WARN', msg: '[photos] 跳过文件 photos/raw/locked.raw: 文件被占用' },
  )
}

seed()

// ---- 恢复 mock：版本、文件树、恢复任务队列 ----

const versionsByTask = new Map<string, RestoreVersion[]>()
const filesByTaskVersion = new Map<string, RestoreFileEntry[]>()
const restoreJobs = new Map<string, RestoreJob>()
const restoreFiles = new Map<string, RestoreFileEntry[]>()
const restoreIntervals = new Map<string, ReturnType<typeof setInterval>>()
const restoreTimeouts = new Map<string, ReturnType<typeof setTimeout>>()
let restoreCounter = 0

// 自定义恢复目录 mock：扫描固定返回一个增量来源，复用任务 123 的版本数据。
const CUSTOM_SOURCE_ID = 'mock-source'
const CUSTOM_TASK_ID = '123'
const CUSTOM_TASK_KEY = `custom:${CUSTOM_SOURCE_ID}`
const customMockTask = createTaskDTO({
  id: CUSTOM_TASK_ID,
  name: '自定义恢复目录',
  type: 'incremental',
  source_path: '',
  target_path: 'D:\\backup',
})

function fileEntry(
  path: string,
  type: RestoreEntryType,
  size = 0,
  ageMs = 0,
  linkTarget = '',
): RestoreFileEntry {
  return {
    path,
    type,
    size,
    mtime_ns: (Date.now() - ageMs) * 1_000_000,
    mode: type === 'dir' ? 0o755 : 0o644,
    attrs: 0,
    uid: 0,
    gid: 0,
    link_target: linkTarget,
  }
}

function sortFileEntries(entries: RestoreFileEntry[]): RestoreFileEntry[] {
  return [...entries].sort((a, b) => a.path.localeCompare(b.path))
}

function fullFileSet(index: number): RestoreFileEntry[] {
  const age = index * 3_600_000
  const entries: RestoreFileEntry[] = [
    fileEntry('server.properties', 'file', 928, age + 20_000),
    fileEntry('world', 'dir', 0, age + 30_000),
    fileEntry('world/level.dat', 'file', 2_048, age + 18_000),
    fileEntry('world/region', 'dir', 0, age + 30_000),
    fileEntry('world/data', 'dir', 0, age + 30_000),
    fileEntry('mods', 'dir', 0, age + 30_000),
    fileEntry('config', 'dir', 0, age + 30_000),
    fileEntry('config/settings.json', 'file', 1_536, age + 12_000),
  ]
  for (let i = 0; i < 24; i += 1) {
    entries.push(
      fileEntry(
        `world/region/r.${i}.${i % 3}.mca`,
        'file',
        1_200_000 + i * 4096,
        age + i * 1_000,
      ),
    )
  }
  for (let i = 0; i < 6; i += 1) {
    entries.push(fileEntry(`world/data/map_${i}.dat`, 'file', 8_192 + i * 512, age + i * 800))
  }
  for (let i = 0; i < 5; i += 1) {
    entries.push(fileEntry(`mods/fabric-api-0.${i}.jar`, 'file', 450_000 + i * 20_000, age + i * 900))
  }
  return sortFileEntries(entries)
}

function incrementalFileSet(versionId: number): RestoreFileEntry[] {
  const age = (4 - versionId) * 3_600_000
  const entries: RestoreFileEntry[] = [
    fileEntry('Photos', 'dir', 0, age + 30_000),
    fileEntry('Photos/2026', 'dir', 0, age + 30_000),
    fileEntry('Photos/2026/01', 'dir', 0, age + 30_000),
    fileEntry('Photos/2026/02', 'dir', 0, age + 30_000),
    fileEntry('Photos/raw', 'dir', 0, age + 30_000),
    fileEntry('Photos/notes.txt', 'file', 512, age + 10_000),
    fileEntry('Photos/raw/locked.raw', 'file', 4_194_304, age + 9_000),
  ]
  for (let i = 0; i < 8; i += 1) {
    entries.push(
      fileEntry(`Photos/2026/01/IMG_00${i}.jpg`, 'file', 2_400_000 + i * 25_000, age + i * 700),
    )
  }
  if (versionId >= 2) {
    for (let i = 0; i < 5; i += 1) {
      entries.push(
        fileEntry(`Photos/2026/02/IMG_10${i}.jpg`, 'file', 2_800_000 + i * 30_000, age + i * 600),
      )
    }
  }
  if (versionId >= 3) {
    entries.push(fileEntry('Photos/latest', 'symlink', 0, age + 5_000, '2026/02'))
  }
  return sortFileEntries(entries)
}

function fileStats(entries: RestoreFileEntry[]): { fileCount: number; totalSize: number } {
  let fileCount = 0
  let totalSize = 0
  for (const entry of entries) {
    if (entry.type === 'file') {
      fileCount += 1
      totalSize += entry.size
    }
  }
  return { fileCount, totalSize }
}

function seedRestoreData(): void {
  const fullVersions: RestoreVersion[] = []
  const fullSpecs = [
    { name: 'dfk_20261208_020000.zip', mtime: '2026.12.8 2:00', size: 34_603_008 },
    { name: 'dfk_20261207_020000.zip', mtime: '2026.12.7 2:00', size: 33_554_432 },
    { name: 'dfk_20261206_020000.zip', mtime: '2026.12.6 2:00', size: 32_505_856 },
  ]
  fullSpecs.forEach((spec, index) => {
    fullVersions.push({ kind: 'full', ...spec })
    filesByTaskVersion.set(`full:${spec.name}`, fullFileSet(index))
  })
  versionsByTask.set('dfk', fullVersions)

  const incrementalVersions: RestoreVersion[] = []
  const incrementalSpecs = [
    { id: 3, timestamp: '2026-12-08T03:00:00Z', display: '2026.12.8 3:00' },
    { id: 2, timestamp: '2026-12-07T03:00:00Z', display: '2026.12.7 3:00' },
    { id: 1, timestamp: '2026-12-06T03:00:00Z', display: '2026.12.6 3:00' },
  ]
  for (const spec of incrementalSpecs) {
    const entries = incrementalFileSet(spec.id)
    filesByTaskVersion.set(`incremental:${spec.id}`, entries)
    const stats = fileStats(entries)
    incrementalVersions.push({
      kind: 'incremental',
      id: spec.id,
      timestamp: spec.timestamp,
      display: spec.display,
      file_count: stats.fileCount,
      total_size: stats.totalSize,
      source_os: 'windows',
    })
  }
  versionsByTask.set('photos', incrementalVersions)
  versionsByTask.set(CUSTOM_TASK_ID, incrementalVersions)
}

seedRestoreData()

// ---- 未记录卷 mock：默认 1 个 dblock + 1 个 dindex；可切换为额外含 dlist 的场景 ----
// 清理会从数组里移除条目，因此保持可变，关闭再打开弹窗即可看到结果。

let orphanVolumes: OrphanItem[] = [
  {
    name: 'dblock-orphan-0001.dblock.zip',
    rel: 'dblock/dblock-orphan-0001.dblock.zip',
    type: 'dblock',
    size: 1_887_437,
  },
  {
    name: 'dindex-orphan-0001.dindex.zip',
    rel: 'dindex/dindex-orphan-0001.dindex.zip',
    type: 'dindex',
    size: 28_672,
  },
]

let orphanDlistVolume: OrphanItem | null = {
  name: 'dlist-orphan-0001.dlist.zip',
  rel: 'dlist/dlist-orphan-0001.dlist.zip',
  type: 'dlist',
  size: 4_096,
}

/** 目标目录中不属于本任务有效卷的其他文件：其他任务的 dblock + 根目录普通文件。 */
let orphanOthers: OrphanItem[] = [
  {
    name: 'dblock-other-task-0001.dblock.zip',
    rel: 'dblock/dblock-other-task-0001.dblock.zip',
    type: 'dblock',
    size: 2_097_152,
  },
  {
    name: 'notes.txt',
    rel: 'notes.txt',
    type: 'other',
    size: 312,
  },
]

/** 本地验收开关：true 时 /orphans 额外返回未记录 dlist，recoverable=1。 */
let orphanDlistScenario = false

function orphanVolumeList(): OrphanItem[] {
  return orphanDlistScenario && orphanDlistVolume !== null
    ? [...orphanVolumes, orphanDlistVolume]
    : orphanVolumes
}

function mockOrphanReport(): OrphanReport {
  const volumes = orphanVolumeList()
  const others = [...orphanOthers]
  const byType: Record<string, number> = {}
  for (const item of volumes) byType[item.type] = (byType[item.type] ?? 0) + 1
  const hasDlist = volumes.some((item) => item.type === 'dlist')
  return {
    items: volumes.map((item) => ({ ...item })),
    others: others.map((item) => ({ ...item })),
    by_type: byType,
    total_size: volumes.reduce((sum, item) => sum + item.size, 0),
    others_size: others.reduce((sum, item) => sum + item.size, 0),
    recoverable: volumes.filter((item) => item.type === 'dlist').length,
    blocked_reason: hasDlist ? '包含未记录的版本清单，删除后该版本将无法恢复' : '',
  }
}

let repairCounter = 0

function repairJobBase(taskId: string, mode: RepairJob['mode']): RepairJob {
  const now = new Date().toISOString()
  repairCounter += 1
  return {
    id: `repair-${taskId}-${Date.now()}-${repairCounter}`,
    task_id: taskId,
    mode,
    status: 'done',
    phase: 'done',
    volumes_total: 0,
    volumes_checked: 0,
    bad_volumes: 0,
    blocks_total: 0,
    blocks_checked: 0,
    blocks_recovered: 0,
    current_volume: '',
    error: '',
    warnings: [],
    created_at: now,
    started_at: now,
    finished_at: now,
  }
}

function completedRebuildJob(taskId: string): RepairJob {
  const job = repairJobBase(taskId, 'rebuild')
  job.rebuild = {
    versions: 3,
    files: 42,
    blocks: 1280,
    block_sets: 7,
    index_backup: 'D:\\AutoBackupData\\index\\mock\\index.db.bak',
    warnings: ['示例警告：1 个 dblock 的引用已按卷内容补全。'],
  }
  return job
}

function completedCleanupJob(
  taskId: string,
  mode: 'quarantine' | 'delete',
  names: string[],
  others: string[],
): RepairJob {
  const job = repairJobBase(taskId, 'cleanup')
  // 兼容旧行为：names 与 others 都为空表示处理全部未记录卷。
  const selectedNames =
    names.length === 0 && others.length === 0
      ? orphanVolumeList().map((item) => item.name)
      : names
  const selectedVolumes = orphanVolumeList().filter((item) =>
    selectedNames.includes(item.name),
  )
  const selectedOthers = orphanOthers.filter((item) => others.includes(item.rel))
  const cleaned = [...selectedVolumes, ...selectedOthers]
  const bytes = cleaned.reduce((sum, item) => sum + item.size, 0)
  job.cleanup = {
    quarantine_dir:
      mode === 'quarantine'
        ? 'D:\\AutoBackupData\\quarantine\\orphan-20260101_010101'
        : '',
    quarantined: mode === 'quarantine' ? cleaned.length : 0,
    deleted: mode === 'delete' ? cleaned.length : 0,
    skipped: [],
    bytes,
  }
  // 清理后从 mock 数据中移除，关闭再打开弹窗即可看到结果。
  orphanVolumes = orphanVolumes.filter((item) => !selectedNames.includes(item.name))
  if (orphanDlistVolume !== null && selectedNames.includes(orphanDlistVolume.name)) {
    orphanDlistVolume = null
  }
  orphanOthers = orphanOthers.filter((item) => !others.includes(item.rel))
  return job
}

// ---- 校验/修复作业 mock：POST 后 queued → running → done，可轮询与取消 ----

const repairJobs = new Map<string, RepairJob>()
const repairTimers = new Map<string, MockTimer>()

function isRepairMode(value: unknown): value is RepairJob['mode'] {
  return (
    value === 'verify' ||
    value === 'repair' ||
    value === 'rebuild' ||
    value === 'cleanup'
  )
}

function clearRepairTimer(id: string): void {
  const timer = repairTimers.get(id)
  if (timer === undefined) return
  if (timer.interval !== undefined) clearInterval(timer.interval)
  if (timer.timeout !== undefined) clearTimeout(timer.timeout)
  repairTimers.delete(id)
}

function startMockRepair(taskId: string, mode: RepairJob['mode']): RepairJob {
  repairCounter += 1
  const now = new Date().toISOString()
  const job: RepairJob = {
    id: `repair-${taskId}-${Date.now()}-${repairCounter}`,
    task_id: taskId,
    mode,
    status: 'queued',
    phase: 'queued',
    volumes_total: 6,
    volumes_checked: 0,
    bad_volumes: 0,
    blocks_total: 48,
    blocks_checked: 0,
    blocks_recovered: 0,
    current_volume: '',
    error: '',
    warnings: [],
    created_at: now,
    started_at: '',
    finished_at: '',
  }
  repairJobs.set(job.id, job)
  const timeout = setTimeout(() => {
    const current = repairJobs.get(job.id)
    if (current === undefined || current.status !== 'queued') return
    current.status = 'running'
    current.phase = mode === 'verify' ? 'verifying' : 'repairing'
    current.started_at = new Date().toISOString()
    broadcast()
    const interval = setInterval(() => tickMockRepair(job.id), 450)
    repairTimers.set(job.id, { interval })
  }, 300)
  repairTimers.set(job.id, { timeout })
  return job
}

function tickMockRepair(id: string): void {
  const job = repairJobs.get(id)
  if (job === undefined) return
  job.volumes_checked = Math.min(job.volumes_total, job.volumes_checked + 2)
  job.blocks_checked = Math.min(
    job.blocks_total,
    Math.round((job.volumes_checked / job.volumes_total) * job.blocks_total),
  )
  job.current_volume =
    job.volumes_checked >= job.volumes_total
      ? ''
      : `dblock-${pad2(job.volumes_checked)}.dblock.zip`
  if (job.volumes_checked >= job.volumes_total) {
    finishMockRepair(id, false)
  } else {
    broadcast()
  }
}

function finishMockRepair(id: string, cancelled: boolean): void {
  clearRepairTimer(id)
  const job = repairJobs.get(id)
  if (job === undefined) return
  job.finished_at = new Date().toISOString()
  job.current_volume = ''
  if (cancelled) {
    job.status = 'cancelled'
    job.phase = 'cancelled'
    appendLog('WARN', `[${job.task_id}] 校验作业已取消`)
    broadcast()
    return
  }
  job.status = 'done'
  job.phase = 'done'
  job.volumes_checked = job.volumes_total
  job.blocks_checked = job.blocks_total
  if (job.mode === 'rebuild') {
    job.rebuild = {
      versions: 3,
      files: 42,
      blocks: 1280,
      block_sets: 7,
      index_backup: 'D:\\AutoBackupData\\index\\mock\\index.db.bak',
      warnings: [],
    }
  } else if (job.mode === 'cleanup') {
    job.cleanup = {
      quarantine_dir: '',
      quarantined: 0,
      deleted: 0,
      skipped: [],
      bytes: 0,
    }
  } else {
    job.report = {
      mode: job.mode,
      volumes_checked: job.volumes_total,
      bad_volumes: [],
      affected_files: [],
      affected_files_count: 0,
      affected_files_truncated: false,
      affected_versions: [],
      repaired_metadata: [],
      recovered_blocks: 0,
      unrecovered_blocks: 0,
      unrecoverable_files: [],
      warnings: ["读取源文件 world/session.lock 失败: 读取文件 D:\\plot\\world\\session.lock 失败: read D:\\plot\\world\\session.lock: The process cannot access the file because another process has locked a portion of the file."],
      errors: [],
    }
  }
  appendLog('INFO', `[${job.task_id}] ${job.mode === 'verify' ? '校验' : '校验与修复'}完成`)
  broadcast()
}

function cancelMockRepair(id: string): boolean {
  const job = repairJobs.get(id)
  if (job === undefined) return false
  if (job.status === 'done' || job.status === 'error' || job.status === 'cancelled') {
    return true
  }
  finishMockRepair(id, true)
  return true
}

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
    // 用任务实际启动时刻，前端据此计算累积平均 ETA。
    started_at: new Date().toISOString(),
    paused: false,
  })
  appendLog('INFO', `[扫描] 正在统计文件: ${task.source_path}`)
  const interval = setInterval(() => tickRun(id), 700)
  timers.set(id, { interval })
}

function tickRun(id: string): void {
  const task = tasks.get(id)
  const item = activeTasks.get(id)
  if (task === undefined || item === undefined) return
  // 暂停时冻结进度：不推进文件/字节，也不改速度；保留当前 active 供 UI 显示"已暂停"。
  if (item.paused === true) {
    broadcast()
    return
  }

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
  const output = progress?.output_path ?? outputPath(task)
  const text = cancelled
    ? `[${id}] 已取消`
    : `[${id}] 完成 — ${filesTotal} files, 用时 0.2m, ${output}`
  message = text
  // 与真实后端一致：结束摘要作为 info（取消时 warn）通知进入通知列表。
  noticeBuffer.push({ text, level: cancelled ? 'warn' : 'info' })

  appendLog(cancelled ? 'WARN' : 'INFO', text)
}

function cancelRun(id: string): string | undefined {
  const task = tasks.get(id)
  if (task === undefined) return '任务不存在'
  if (!isRunning(task.status)) return undefined
  finishRun(id, true)
  return undefined
}

interface RestoreStartResult {
  jobId?: string
  error?: string
}

function startMockRestore(task: TaskDTO, body: Record<string, unknown>): RestoreStartResult {
  const target = str(body.target_dir).trim()
  if (!isAbsolutePath(target)) {
    return { error: '恢复目标必须是绝对路径' }
  }
  const conflict = str(body.conflict)
  if (conflict !== 'overwrite' && conflict !== 'skip' && conflict !== 'rename') {
    return { error: '冲突策略必须是 overwrite、skip 或 rename' }
  }

  let versionLabel = ''
  let entries: RestoreFileEntry[] = []
  if (task.type === 'full') {
    const version = str(body.version).trim()
    if (version === '') return { error: '请选择要恢复的 zip 文件' }
    entries = filesByTaskVersion.get(`full:${version}`) ?? []
    if (entries.length === 0) return { error: '找不到指定的 zip 备份' }
    versionLabel = version
  } else {
    const versionId = num(body.version_id, 0)
    if (!Number.isInteger(versionId) || versionId <= 0) {
      return { error: '请选择要恢复的版本' }
    }
    const all = filesByTaskVersion.get(`incremental:${versionId}`) ?? []
    if (all.length === 0) return { error: '找不到指定的版本' }
    const paths = Array.isArray(body.paths)
      ? body.paths
          .map((value) => str(value).trim().replace(/\\/g, '/').replace(/^\/+|\/+$/g, ''))
          .filter((value) => value !== '')
      : []
    if (paths.length > 0) {
      entries = all.filter((entry) =>
        paths.some(
          (path) => entry.path === path || entry.path.startsWith(`${path}/`),
        ),
      )
      if (entries.length === 0) return { error: '选择的内容在该版本中不存在' }
    } else {
      entries = all
    }
    versionLabel = `v${versionId}`
  }

  const fileEntries = entries.filter((entry) => entry.type !== 'dir')
  const filesTotal = fileEntries.length
  const bytesTotal = fileEntries.reduce((sum, entry) => sum + entry.size, 0)
  const id = `restore-${Date.now()}-${(restoreCounter += 1)}`
  const job: RestoreJob = {
    id,
    task_id: task.id,
    job_kind: 'restore',
    status: 'queued',
    phase: 'queued',
    files_total: filesTotal,
    files_done: 0,
    bytes_total: bytesTotal,
    bytes_done: 0,
    current_file: '',
    restored: 0,
    skipped: 0,
    export_zip: false,
    exported: 0,
    output_path: '',
    warnings: [],
    warning_count: 0,
    error: '',
    started_at: new Date().toISOString(),
    finished_at: '',
  }
  restoreJobs.set(id, job)
  restoreFiles.set(id, fileEntries)
  const timeout = setTimeout(() => beginMockRestore(id), 350)
  restoreTimeouts.set(id, timeout)
  appendLog(
    'INFO',
    `[恢复] ${task.id} ${versionLabel} → ${target}，${filesTotal} 个文件，策略 ${conflict}`,
  )
  return { jobId: id }
}

function beginMockRestore(id: string): void {
  restoreTimeouts.delete(id)
  const job = restoreJobs.get(id)
  if (job === undefined || job.status !== 'queued') return
  job.status = 'running'
  job.phase = 'restoring'
  const interval = setInterval(() => tickMockRestore(id), 500)
  restoreIntervals.set(id, interval)
}

function tickMockRestore(id: string): void {
  const job = restoreJobs.get(id)
  if (job === undefined) return
  const files = restoreFiles.get(id) ?? []
  const step = Math.max(1, Math.ceil(job.files_total / 8))
  job.files_done = Math.min(job.files_total, job.files_done + step)
  job.current_file = files[Math.max(0, job.files_done - 1)]?.path ?? ''
  let bytes = 0
  for (let i = 0; i < job.files_done && i < files.length; i += 1) {
    bytes += files[i].size
  }
  job.bytes_done = Math.min(job.bytes_total, bytes)
  job.phase = job.files_done >= job.files_total ? 'finalizing' : 'restoring'
  if (job.files_done >= job.files_total) {
    finishMockRestore(id, false)
  } else {
    broadcast()
  }
}

function finishMockRestore(id: string, cancelled: boolean): void {
  const interval = restoreIntervals.get(id)
  if (interval !== undefined) clearInterval(interval)
  restoreIntervals.delete(id)
  const timeout = restoreTimeouts.get(id)
  if (timeout !== undefined) clearTimeout(timeout)
  restoreTimeouts.delete(id)

  const job = restoreJobs.get(id)
  restoreFiles.delete(id)
  if (job === undefined) return
  job.status = cancelled ? 'cancelled' : 'done'
  job.phase = cancelled ? 'cancelled' : 'done'
  job.finished_at = new Date().toISOString()
  job.current_file = ''
  if (cancelled) {
    job.restored = job.files_done
    appendLog('WARN', `[恢复] ${job.task_id} 已取消，已恢复 ${job.restored} 个文件`)
    return
  }
  job.files_done = job.files_total
  job.bytes_done = job.bytes_total
  job.restored = job.files_total
  job.warnings = ['示例警告：1 个符号链接或只读属性按目标系统规则处理。']
  job.warning_count = job.warnings.length
  appendLog(
    'INFO',
    `[恢复] ${job.task_id} 完成，恢复 ${job.restored} 个文件，跳过 ${job.skipped} 个`,
  )
}

function cancelMockRestore(id: string): boolean {
  const job = restoreJobs.get(id)
  if (job === undefined) return false
  if (job.status === 'done' || job.status === 'error' || job.status === 'cancelled') {
    return true
  }
  finishMockRestore(id, true)
  return true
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

/** 目录浏览 mock：固定 D:\ 与 D:\backup，便于验收 FsPicker 选中后自动扫描。 */
function mockFsListing(rawPath: string): {
  roots: string[]
  path: string
  parent: string
  entries: Array<{ name: string; path: string; is_dir: boolean }>
} {
  const roots = ['D:\\']
  const normalized = rawPath.replace(/\//g, '\\').replace(/\\+$/, '')
  if (normalized === '') {
    return {
      roots,
      path: '',
      parent: '',
      entries: [{ name: 'backup', path: 'D:\\backup', is_dir: true }],
    }
  }
  if (normalized.toLowerCase() === 'd:') {
    return {
      roots,
      path: 'D:\\',
      parent: '',
      entries: [{ name: 'backup', path: 'D:\\backup', is_dir: true }],
    }
  }
  if (normalized.toLowerCase() === 'd:\\backup') {
    return { roots, path: 'D:\\backup', parent: 'D:\\', entries: [] }
  }
  throw new BadRequest('目录不存在')
}

function parseFilters(value: unknown): TaskFilter[] {
  if (!Array.isArray(value)) return []
  const result: TaskFilter[] = []
  for (const raw of value) {
    if (raw === null || typeof raw !== 'object') continue
    const item = raw as Record<string, unknown>
    const kind: TaskFilter['kind'] =
      item.kind === 'include'
        ? 'include'
        : item.kind === 'exclude_dir'
          ? 'exclude_dir'
          : 'exclude'
    result.push({
      kind,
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
  if (normalizeSchedule(schedule) === null) {
    return {
      field: 'schedule',
      step: 4,
      error: '调度计划应为 HH:MM、HH:MM,HH:MM,... 或 Nm、Nh、Nd',
    }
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
      if (item.kind !== 'include' && item.kind !== 'exclude' && item.kind !== 'exclude_dir') {
        return { field: 'filters', step: 3, error: '过滤器类型必须是 include、exclude 或 exclude_dir' }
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
  const rawSchedule = body.schedule !== undefined ? str(body.schedule).trim() : (existing?.schedule ?? '02:00')
  const schedule = normalizeSchedule(rawSchedule) ?? rawSchedule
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
    // 编辑任务不得清零排序值（与真实后端一致）。
    sort_order: existing?.sort_order ?? 0,
    created_at: existing?.created_at ?? nowIso,
    updated_at: nowIso,
    status: existing?.status ?? 'idle',
    next_run: nextRunLabel(schedule, scheduleDays),
    last_run: existing?.last_run ?? '',
    last_elapsed: existing?.last_elapsed ?? '',
  }
}

/**
 * 与真实后端 normalizeTaskDefaults 对齐：YAML 导入允许省略字段，
 * 校验前先补默认值（压缩级别、块参数、schedule_days），否则必填校验会误报。
 */
function normalizeImportDefaults(entry: Record<string, unknown>): Record<string, unknown> {
  const out = { ...entry }
  const type = str(out.type)
  // YAML 省略的字段在 Go 里是零值；这里补同样的零值语义，避免必填校验误报。
  if (out.depth === undefined) out.depth = 0
  if (out.keep_count === undefined) out.keep_count = 0
  if (out.keep_versions === undefined) out.keep_versions = 0
  if (str(out.schedule_days).trim() === '') out.schedule_days = 'all'
  if (num(out.compression_level, 0) === 0) out.compression_level = 6
  if (type === 'full') {
    out.blocksize = MiB
    out.dblock_size = 50 * MiB
    out.keep_versions = 0
    out.keep_time = ''
  } else if (type === 'incremental') {
    if (num(out.blocksize, 0) === 0) out.blocksize = MiB
    if (num(out.dblock_size, 0) === 0) out.dblock_size = 50 * MiB
  }
  return out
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

async function readText(req: IncomingMessage): Promise<string> {
  const chunks: Buffer[] = []
  let size = 0
  for await (const chunk of req) {
    const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk as string)
    size += buf.length
    if (size > 1_000_000) throw new BadRequest('请求体过大')
    chunks.push(buf)
  }
  return Buffer.concat(chunks).toString('utf8').trim()
}

async function readJSON(req: IncomingMessage): Promise<Record<string, unknown>> {
  const text = await readText(req)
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

/**
 * 与真实 GET /api/config/export 对应的配置文档。
 * mock 没有 YAML 编解码器，输出 JSON 文档（JSON 是 YAML 1.2 的子集，仍是合法 YAML），
 * 同时 import 也只解析该格式；真实后端负责完整 YAML 语义。
 */
function configExportDocument(): { version: number; tasks: Record<string, unknown>[] } {
  return {
    version: 1,
    tasks: orderedTasks().map((task) => ({
      id: task.id,
      name: task.name,
      type: task.type,
      enabled: task.enabled,
      source_path: task.source_path,
      target_path: task.target_path,
      depth: task.depth,
      schedule: task.schedule,
      schedule_days: task.schedule_days,
      compression_level: task.compression_level,
      auto_delete: task.auto_delete,
      keep_count: task.keep_count,
      keep_versions: task.keep_versions,
      keep_time: task.keep_time,
      blocksize: task.blocksize,
      dblock_size: task.dblock_size,
      filters: task.filters.map((filter) => ({ kind: filter.kind, pattern: filter.pattern })),
    })),
  }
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

  // 检查更新：按测试版开关模拟不同结果，便于开发环境验证设置页卡片。
  if (path === '/api/update/check') {
    const currentVersion = 'v1.2.7'
    if (!mockUpdatePrerelease) {
      sendJSON(res, 200, {
        status: 'up_to_date',
        current_version: currentVersion,
        latest_version: currentVersion,
        published_at: '',
        release_notes: '',
        release_url: '',
        download_url_github: '',
        assets: [],
        sources_checked: ['github', 'gitee'],
        sources_ok: ['github'],
      })
      return
    }
    const releaseUrl = 'https://github.com/jiuyuecat/AutoBackup/releases'
    sendJSON(res, 200, {
      status: 'update_available',
      current_version: currentVersion,
      latest_version: 'v1.2.8-001',
      published_at: '2026-12-12T08:00:00Z',
      release_notes:
        '新增：恢复向导支持只恢复选中目录。\n修复：增量任务取消后可能残留临时卷的问题。',
      release_url: 'https://gitee.com/jiuyuecat/AutoBackup/tree/main/bin',
      download_url_github: 'https://github.com/jiuyuecat/AutoBackup/tree/main/bin',
      assets: [
        {
          name: 'AutoBackup-v1.2.8-001-x64.exe',
          url: `${releaseUrl}/download/v1.2.8-001/AutoBackup-v1.2.8-001-x64.exe`,
          size: 12_345_678,
        },
      ],
      sources_checked: ['github', 'gitee'],
      sources_ok: ['github'],
    })
    return
  }

  // 自动更新 / 下载新版本：只校验 source，返回固定成功结果，便于开发验证。
  if (path === '/api/update/apply' || path === '/api/update/download') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const body = await readJSON(req)
    const source = str(body.source).trim().toLowerCase()
    if (source !== 'gitee' && source !== 'github') {
      sendError(res, 400, '下载源必须是 gitee 或 github')
      return
    }
    const sourceLabel = source === 'gitee' ? 'Gitee' : 'GitHub'
    if (path === '/api/update/apply') {
      sendJSON(res, 200, {
        ok: true,
        stage: 'restarting',
        latest_version: 'v1.2.8-001',
        message: `已从 ${sourceLabel} 下载新版本，AutoBackup 正在重启。`,
      })
      return
    }
    sendJSON(res, 200, {
      ok: true,
      path: 'D:\\AutoBackupData\\updates\\AutoBackup-v1.2.8-001-x64.exe',
      version: 'v1.2.8-001',
    })
    return
  }

  if (path === '/api/notifications/clear') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    warningBuffer.length = 0
    noticeBuffer.length = 0
    message = ''
    errorCount = 0
    broadcast()
    sendJSON(res, 200, { ok: true })
    return
  }
  if (path === '/api/logs') {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const rawLimit = Number(url.searchParams.get('limit') ?? '500')
    const limit = Math.max(
      1,
      Math.min(1000, Number.isFinite(rawLimit) ? Math.trunc(rawLimit) : 500),
    )
    const offset = Math.max(
      0,
      Math.trunc(Number(url.searchParams.get('offset') ?? '0')) || 0,
    )
    const taskQuery = (url.searchParams.get('task') ?? '').trim()
    const task = taskQuery.toLowerCase()
    const level = (url.searchParams.get('level') ?? '').trim().toLowerCase()
    const taskName =
      tasks.get(taskQuery)?.name ??
      [...tasks.values()].find((item) => item.name.toLowerCase() === task)?.name ??
      ''
    const filtered = logBuffer.filter((entry) => {
      if (level !== '' && entry.level.toLowerCase() !== level) return false
      if (task === '') return true
      const haystack = entry.msg.toLowerCase()
      if (haystack.includes(task)) return true
      return taskName !== '' && haystack.includes(taskName.toLowerCase())
    })
    // 与真实 API 一致：offset 从最新往旧分页，响应内按时间正序。
    const newestFirst = [...filtered].reverse()
    const page = newestFirst.slice(offset, offset + limit).reverse()
    sendJSON(res, 200, {
      ok: true,
      logs: page,
      total: filtered.length,
      has_more: offset + limit < filtered.length,
    })
    return
  }

  if (path === '/api/settings') {
    if (method === 'GET') {
      sendJSON(res, 200, { ok: true, settings: { ...mockSettings } })
      return
    }
    if (method !== 'PUT') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const body = await readJSON(req)
    const settingsRaw = body.settings
    const updates =
      settingsRaw !== null && typeof settingsRaw === 'object' && !Array.isArray(settingsRaw)
        ? (settingsRaw as Record<string, unknown>)
        : body
    for (const key of Object.keys(mockSettings)) {
      const value = updates[key]
      if (typeof value === 'string' || typeof value === 'number' || typeof value === 'boolean') {
        mockSettings[key] = String(value)
      }
    }
    const prereleaseRaw = mockSettings['update.prerelease']
    mockUpdatePrerelease = prereleaseRaw === 'true' || prereleaseRaw === '1'
    mockSettings['update.prerelease'] = mockUpdatePrerelease ? 'true' : 'false'
    sendJSON(res, 200, {
      ok: true,
      settings: { ...mockSettings },
      restart_required: false,
    })
    return
  }

  if (path === '/api/config/export') {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const body = JSON.stringify(configExportDocument(), null, 2) + '\n'
    res.statusCode = 200
    res.setHeader('Content-Type', 'application/yaml; charset=utf-8')
    res.setHeader('Content-Disposition', 'attachment; filename="autobackup-tasks.yaml"')
    res.setHeader('Cache-Control', 'no-store')
    res.setHeader('Content-Length', String(Buffer.byteLength(body)))
    res.end(body)
    return
  }

  if (path === '/api/config/import') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    let doc: Record<string, unknown>
    try {
      doc = await readJSON(req)
    } catch (err) {
      sendError(res, 400, `配置解析失败: ${err instanceof Error ? err.message : '未知错误'}`)
      return
    }
    if (num(doc.version, 0) !== 1) {
      sendError(res, 400, 'YAML 版本必须为 1')
      return
    }
    const items = Array.isArray(doc.tasks) ? doc.tasks : []
    if (items.length === 0) {
      sendError(res, 400, 'YAML 中没有任务')
      return
    }
    const imported: Array<{ id: string; action: 'created' | 'updated' }> = []
    const errors: Array<{ id: string; error: string }> = []
    for (const raw of items) {
      if (raw === null || typeof raw !== 'object' || Array.isArray(raw)) {
        errors.push({ id: '', error: '任务条目必须是对象' })
        continue
      }
      const entry = normalizeImportDefaults(raw as Record<string, unknown>)
      const id = str(entry.id).trim()
      const issue = validate(entry, id, true)
      if (issue !== null) {
        errors.push({ id, error: issue.error })
        continue
      }
      const existing = tasks.get(id)
      const task = buildTask(entry, id, existing)
      if (existing === undefined) {
        task.sort_order = nextSortOrder()
        tasks.set(id, task)
        imported.push({ id, action: 'created' })
      } else {
        tasks.set(id, task)
        imported.push({ id, action: 'updated' })
      }
    }
    appendLog('INFO', `配置导入完成：成功 ${imported.length} 个，失败 ${errors.length} 个`)
    sendJSON(res, 200, { ok: true, imported, errors })
    return
  }

  // 本地验收开关：GET 查看当前场景；POST ?dlist=1/0 或 {"dlist":true} 切换。
  if (path === '/api/mock/orphans') {
    if (method === 'POST') {
      const body = await readJSON(req)
      const raw = url.searchParams.get('dlist') ?? body.dlist
      if (raw === null || raw === undefined) {
        orphanDlistScenario = !orphanDlistScenario
      } else {
        orphanDlistScenario = raw === true || raw === 1 || raw === '1' || raw === 'true'
      }
    } else if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    sendJSON(res, 200, { ok: true, dlist: orphanDlistScenario, report: mockOrphanReport() })
    return
  }

  if (path === '/api/fs/list') {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const target = (url.searchParams.get('path') ?? '').trim()
    sendJSON(res, 200, { ok: true, ...mockFsListing(target) })
    return
  }

  if (path === '/api/system') {
    const snapshot = stateSnapshot()
    const now = Date.now()
    const seconds = now / 1000
    const clamp = (value: number) => Math.max(0, Math.min(1, value))
    // 与真实服务端一致：返回最近 5 分钟、每秒一个点的历史，刷新页面也能立刻出图。
    const history = Array.from({ length: 300 }, (_, index) => {
      const time = now - (299 - index) * 1000
      const stamp = time / 1000
      return {
        time,
        cpu_usage: clamp(0.23 + 0.13 * Math.sin(stamp / 9)),
        process_cpu_usage: clamp(0.045 + 0.03 * Math.sin(stamp / 5)),
        process_memory: Math.round((92 + 12 * Math.sin(stamp / 11)) * 1024 ** 2),
        heap_alloc: Math.round((18 + 1.4 * Math.sin(stamp / 13)) * 1024 ** 2),
        network_rx_speed: Math.round((2.4 + 1.2 * Math.sin(stamp / 4)) * 1024 ** 2),
        network_tx_speed: Math.round((0.6 + 0.4 * Math.sin(stamp / 6)) * 1024 ** 2),
        read_speed: Math.round(Math.max(0, Math.sin(stamp / 17)) * 6 * 1024 ** 2),
        write_speed: Math.round(Math.max(0, Math.sin(stamp / 17 + 1)) * 3 * 1024 ** 2),
      }
    })
    sendJSON(res, 200, {
      ok: true,
      version: '0.1.0-dev-mock',
      started_at: new Date(now - 3_600_000).toISOString(),
      sampled_at: new Date(now).toISOString(),
      uptime_seconds: 3600,
      data_dir: 'D:\\AutoBackupData',
      listen: '0.0.0.0:8234',
      go_version: 'go1.27.0',
      os: 'windows',
      arch: 'amd64',
      num_cpu: 8,
      goroutines: 38,
      heap_alloc: 18_874_368,
      heap_sys: 42_991_616,
      sys: 67_108_864,
      cpu_usage: clamp(0.23 + 0.13 * Math.sin(seconds / 9)),
      process_cpu_usage: clamp(0.045 + 0.03 * Math.sin(seconds / 5)),
      memory_total: 32 * 1024 ** 3,
      memory_available: Math.round((14 + 2 * Math.sin(seconds / 7)) * 1024 ** 3),
      process_memory: Math.round((92 + 12 * Math.sin(seconds / 11)) * 1024 ** 2),
      network_rx_speed: Math.round((2.4 + 1.2 * Math.sin(seconds / 4)) * 1024 ** 2),
      network_tx_speed: Math.round((0.6 + 0.4 * Math.sin(seconds / 6)) * 1024 ** 2),
      sample_interval_ms: 1000,
      tasks_total: snapshot.tasks.length,
      active_tasks: snapshot.active.length,
      warnings: snapshot.warning_count,
      errors: snapshot.error_count,
      history,
    })
    return
  }

  if (path === '/api/restore/scan') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const body = await readJSON(req)
    const target = str(body.path).trim()
    if (target === '') {
      sendError(res, 400, '请输入备份目录路径')
      return
    }
    if (!isAbsolutePath(target)) {
      sendError(res, 400, '备份目录必须是绝对路径')
      return
    }
    // 模拟增量目录重建临时索引的耗时，便于验收加载状态。
    await new Promise((resolve) => setTimeout(resolve, 500))
    const source: CustomSourceInfo = {
      id: CUSTOM_SOURCE_ID,
      path: target,
      kind: 'incremental',
      task_id: CUSTOM_TASK_ID,
    }
    sendJSON(res, 200, { ok: true, source })
    return
  }

  const restoreMatch = /^\/api\/restore\/([^/]+)(?:\/(cancel))?$/.exec(path)
  if (restoreMatch !== null) {
    const jobId = decodeID(restoreMatch[1])
    const action = restoreMatch[2] ?? ''
    if (action === 'cancel') {
      if (method !== 'POST') {
        sendError(res, 405, 'method not allowed')
        return
      }
      if (!cancelMockRestore(jobId)) {
        sendError(res, 404, '恢复任务不存在')
        return
      }
      sendJSON(res, 200, { ok: true })
      return
    }
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const job = restoreJobs.get(jobId)
    if (job === undefined) {
      sendError(res, 404, '恢复任务不存在')
      return
    }
    sendJSON(res, 200, { ok: true, job: { ...job, warnings: [...job.warnings] } })
    return
  }

  const repairJobMatch = /^\/api\/repair\/([^/]+)(?:\/(cancel))?$/.exec(path)
  if (repairJobMatch !== null) {
    const jobId = decodeID(repairJobMatch[1])
    const action = repairJobMatch[2] ?? ''
    if (action === 'cancel') {
      if (method !== 'POST') {
        sendError(res, 405, 'method not allowed')
        return
      }
      if (!cancelMockRepair(jobId)) {
        sendError(res, 404, '校验作业不存在')
        return
      }
      sendJSON(res, 200, { ok: true, job: repairJobs.get(jobId) })
      return
    }
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const job = repairJobs.get(jobId)
    if (job === undefined) {
      sendError(res, 404, '校验作业不存在')
      return
    }
    sendJSON(res, 200, { ok: true, job })
    return
  }

  if (path === '/api/tasks') {
    if (method === 'GET') {
      sendJSON(res, 200, { ok: true, tasks: orderedTasks() })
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
      task.sort_order = nextSortOrder()
      tasks.set(id, task)
      appendLog('INFO', `[${id}] 任务已创建`)
      sendJSON(res, 201, { ok: true, task })
      return
    }
    sendError(res, 405, 'method not allowed')
    return
  }

  if (path === '/api/tasks/order') {
    if (method !== 'PUT') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const body = await readJSON(req)
    const ids = Array.isArray(body.ids)
      ? body.ids.map((raw) => (typeof raw === 'string' ? raw.trim() : ''))
      : []
    if (ids.length === 0) {
      sendError(res, 400, 'ids 不能为空')
      return
    }
    if (ids.length > MAX_BATCH_IDS) {
      sendError(res, 400, `ids 数量不能超过 ${MAX_BATCH_IDS}`)
      return
    }
    const seen = new Set<string>()
    for (const id of ids) {
      if (id === '') {
        sendError(res, 400, '任务 ID 不能为空')
        return
      }
      if (seen.has(id)) {
        sendError(res, 400, `任务 ID ${JSON.stringify(id)} 重复`)
        return
      }
      seen.add(id)
    }
    // 先完成全部校验，再一次性写入新排序值，模拟真实后端的单事务语义：失败不留下半提交状态。
    const updates = ids.map((id, index) => ({ id, sortOrder: index * SORT_ORDER_STEP }))
    for (const { id } of updates) {
      if (!tasks.has(id)) {
        sendError(res, 404, '排序任务不存在')
        return
      }
    }
    for (const { id, sortOrder } of updates) {
      const task = tasks.get(id)
      if (task !== undefined) task.sort_order = sortOrder
    }
    sendJSON(res, 200, { ok: true })
    return
  }

  if (path === '/api/tasks/run' || path === '/api/tasks/cancel') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const body = await readJSON(req)
    const ids = Array.isArray(body.ids) ? body.ids.map((id) => str(id)).filter((id) => id !== '') : []
    const results: MockBatchResult[] = ids.map((id) => {
      const error = path === '/api/tasks/run' ? startTask(id) : cancelRun(id)
      return error === undefined ? { id, ok: true } : { id, ok: false, error }
    })
    sendJSON(res, 200, { ok: true, results })
    return
  }

  const taskRepairMatch = /^\/api\/tasks\/([^/]+)\/repair$/.exec(path)
  if (taskRepairMatch !== null) {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const id = decodeID(taskRepairMatch[1])
    const task = tasks.get(id)
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    if (isRunning(task.status)) {
      sendError(res, 409, '任务正在运行，无法启动校验')
      return
    }
    const body = await readJSON(req)
    const requested = body.mode === undefined ? 'repair' : str(body.mode)
    if (!isRepairMode(requested)) {
      sendError(res, 400, '校验模式必须是 verify、repair、rebuild 或 cleanup')
      return
    }
    const job = startMockRepair(id, requested)
    appendLog('INFO', `[${id}] 已启动校验作业（${requested}）`)
    sendJSON(res, 202, { ok: true, job })
    return
  }

  const cleanupMatch = /^\/api\/tasks\/([^/]+)\/orphans\/cleanup$/.exec(path)
  if (cleanupMatch !== null) {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const id = decodeID(cleanupMatch[1])
    const task = tasks.get(id)
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    if (isRunning(task.status)) {
      sendError(res, 409, '任务正在运行，无法清理未记录卷')
      return
    }
    const body = await readJSON(req)
    const mode = str(body.mode)
    if (mode !== 'quarantine' && mode !== 'delete') {
      sendError(res, 400, '清理方式必须是 quarantine 或 delete')
      return
    }
    const names = Array.isArray(body.names)
      ? body.names.map((value) => str(value)).filter((value) => value !== '')
      : []
    const others = Array.isArray(body.others)
      ? body.others.map((value) => str(value)).filter((value) => value !== '')
      : []
    // 与真实后端一致：列表含未记录 dlist 时必须显式确认，否则 409。
    if (
      orphanDlistVolume !== null &&
      names.includes(orphanDlistVolume.name) &&
      body.allow_dlist !== true
    ) {
      sendError(res, 409, '列表包含未记录的版本清单，需确认后才可清理')
      return
    }
    sendJSON(res, 202, { ok: true, job: completedCleanupJob(id, mode, names, others) })
    return
  }

  const orphansMatch = /^\/api\/tasks\/([^/]+)\/orphans$/.exec(path)
  if (orphansMatch !== null) {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const id = decodeID(orphansMatch[1])
    const task = tasks.get(id)
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    if (isRunning(task.status)) {
      sendError(res, 409, '任务正在运行，无法分析未记录卷')
      return
    }
    sendJSON(res, 200, { ok: true, report: mockOrphanReport() })
    return
  }

  const rebuildMatch = /^\/api\/tasks\/([^/]+)\/rebuild$/.exec(path)
  if (rebuildMatch !== null) {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const id = decodeID(rebuildMatch[1])
    const task = tasks.get(id)
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    if (isRunning(task.status)) {
      sendError(res, 409, '任务正在运行，无法重建索引')
      return
    }
    sendJSON(res, 202, { ok: true, job: completedRebuildJob(id) })
    return
  }

  const versionDeleteMatch = /^\/api\/tasks\/([^/]+)\/versions\/([^/]+)\/delete$/.exec(path)
  if (versionDeleteMatch !== null) {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    const id = decodeID(versionDeleteMatch[1])
    const rawVid = decodeID(versionDeleteMatch[2])
    const task = tasks.get(id)
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    if (task.type !== 'incremental') {
      sendError(res, 400, `任务 ${task.id} 的类型是 "${task.type}"，只有增量任务支持删除版本`)
      return
    }
    const versionID = Math.trunc(Number(rawVid))
    if (!Number.isInteger(versionID) || versionID <= 0) {
      sendError(res, 400, '版本 ID 必须是正整数')
      return
    }
    if (isRunning(task.status)) {
      sendError(res, 409, '任务正在运行或排队中，无法删除版本')
      return
    }
    const versions = versionsByTask.get(id) ?? []
    const target = versions.find(
      (item): item is Extract<RestoreVersion, { kind: 'incremental' }> =>
        item.kind === 'incremental' && item.id === versionID,
    )
    if (target === undefined) {
      sendError(res, 404, `版本 ${versionID} 不存在`)
      return
    }
    const latestID = Math.max(
      ...versions.flatMap((item) => (item.kind === 'incremental' ? [item.id] : [])),
    )
    // 最新版本是默认恢复目标，与真实后端 retention.ErrLatestVersion 语义一致。
    if (versionID === latestID) {
      sendError(res, 409, '不能删除最新版本')
      return
    }
    versionsByTask.set(
      id,
      versions.filter((item) => item.kind !== 'incremental' || item.id !== versionID),
    )
    filesByTaskVersion.delete(`incremental:${versionID}`)
    appendLog('INFO', `[${id}] 版本 v${versionID} 已删除`)
    sendJSON(res, 200, { ok: true })
    return
  }

  const match = /^\/api\/tasks\/([^/]+)(?:\/(run|cancel|pause|resume|versions|files|restore|export))?$/.exec(path)
  if (match === null) {
    sendError(res, 404, 'not found')
    return
  }
  const id = decodeID(match[1])
  const action = match[2] ?? ''
  const task = tasks.get(id)
  // custom:<id> 来源复用固定任务 123 的只读恢复数据。
  const customAlias = id === CUSTOM_TASK_KEY
  const sourceTask = customAlias ? customMockTask : task
  const versionsKey = customAlias ? CUSTOM_TASK_ID : id

  if (action === 'pause' || action === 'resume') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    if (task === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    const item = activeTasks.get(id)
    if (action === 'pause') {
      // queued 或 running 都可暂停；没有 active 条目时先建占位，与后端 SetActivePaused 一致。
      if (!isRunning(task.status)) {
        sendError(res, 409, '任务不在运行或排队中，无法暂停')
        return
      }
      if (item === undefined) {
        activeTasks.set(id, {
          task_id: id, phase: 'queued', files_total: 0, files_done: 0,
          bytes_total: 0, bytes_done: 0, current_file: '', read_speed: 0,
          write_speed: 0, output_path: outputPath(task),
          started_at: new Date().toISOString(), paused: true,
        })
      } else {
        item.paused = true
      }
    } else {
      if (item === undefined || item.paused !== true) {
        sendError(res, 409, '任务未暂停或不在调度器中')
        return
      }
      item.paused = false
    }
    broadcast()
    sendJSON(res, 200, { ok: true })
    return
  }

  if (action === 'versions') {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    if (sourceTask === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    sendJSON(res, 200, { ok: true, versions: versionsByTask.get(versionsKey) ?? [] })
    return
  }

  if (action === 'files') {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    if (sourceTask === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    const versionParam = (url.searchParams.get('version') ?? '').trim()
    if (versionParam === '') {
      sendError(res, 400, '缺少 version 参数')
      return
    }
    const key =
      sourceTask.type === 'full'
        ? `full:${versionParam}`
        : `incremental:${Math.trunc(Number(versionParam))}`
    const all = filesByTaskVersion.get(key)
    if (all === undefined) {
      sendError(res, 404, '找不到指定版本的文件清单')
      return
    }
    const prefix = (url.searchParams.get('path') ?? '')
      .replace(/\\/g, '/')
      .replace(/^\/+|\/+$/g, '')
    const matched =
      prefix === ''
        ? all
        : all.filter((entry) => entry.path === prefix || entry.path.startsWith(`${prefix}/`))
    const offset = Math.max(
      0,
      Math.trunc(Number(url.searchParams.get('offset') ?? '0')) || 0,
    )
    const rawLimit = Number(url.searchParams.get('limit') ?? '200')
    const limit = Math.max(
      1,
      Math.min(1000, Number.isFinite(rawLimit) ? Math.trunc(rawLimit) : 200),
    )
    const children = immediateChildren(prefix, matched)
    sendJSON(res, 200, {
      ok: true,
      files: children.slice(offset, offset + limit),
      total: children.length,
      records_total: matched.length,
    })
    return
  }

  if (action === 'restore') {
    if (method !== 'POST') {
      sendError(res, 405, 'method not allowed')
      return
    }
    if (sourceTask === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    const body = await readJSON(req)
    const result = startMockRestore(sourceTask, body)
    if (result.error !== undefined) {
      sendError(res, 400, result.error)
      return
    }
    sendJSON(res, 202, { ok: true, job_id: result.jobId ?? '' })
    return
  }

  if (action === 'export') {
    if (method !== 'GET') {
      sendError(res, 405, 'method not allowed')
      return
    }
    if (sourceTask === undefined) {
      sendError(res, 404, '任务不存在')
      return
    }
    // 空 zip（仅 EOCD），用于验证浏览器下载路径。
    const zip = Buffer.from('504b0506' + '0'.repeat(36), 'hex')
    res.statusCode = 200
    res.setHeader('Content-Type', 'application/zip')
    res.setHeader('Content-Disposition', 'attachment; filename="mock-export.zip"')
    res.setHeader('Content-Length', String(zip.length))
    res.end(zip)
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
    const deleteData = url.searchParams.get('delete_data') === '1'
    appendLog('INFO', `[${id}] 任务已删除${deleteData ? '（含备份数据）' : ''}`)
    sendJSON(res, 200, { ok: true, data_removed: deleteData, warnings: [] })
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
        for (const timer of repairTimers.values()) {
          if (timer.interval !== undefined) clearInterval(timer.interval)
          if (timer.timeout !== undefined) clearTimeout(timer.timeout)
        }
        repairTimers.clear()
        for (const interval of restoreIntervals.values()) clearInterval(interval)
        restoreIntervals.clear()
        for (const timeout of restoreTimeouts.values()) clearTimeout(timeout)
        restoreTimeouts.clear()
        for (const client of sseClients) client.end()
        sseClients.clear()
      })
    },
    configurePreviewServer(server) {
      server.middlewares.use(middleware)
    },
  }
}
