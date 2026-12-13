import { reactive } from 'vue'
import { ApiError, fetchState, listTasks, normalizeSnapshot } from '../api/client'
import type { StateSnapshot, TaskDTO } from '../api/types'
import { t } from '../i18n'

export type BannerKind = 'info' | 'success' | 'warning' | 'error'

export interface Banner {
  kind: BannerKind
  text: string
  details?: string[]
}

export type ConnectionState = 'connecting' | 'sse' | 'poll' | 'offline'

interface AppState {
  tasks: TaskDTO[]
  tasksLoading: boolean
  tasksError: string
  snapshot: StateSnapshot
  connection: ConnectionState
  version: string
  banner: Banner | null
}

function emptySnapshot(): StateSnapshot {
  return {
    tasks: [],
    active: [],
    logs: [],
    warnings: [],
    notices: [],
    message: '',
    error_count: 0,
    warning_count: 0,
  }
}

/** App.vue 取到真实版本号后写入；为空时由 version 访问器按当前语言返回占位文案。 */
let versionValue = ''

const state = reactive<AppState>({
  tasks: [],
  tasksLoading: false,
  tasksError: '',
  snapshot: emptySnapshot(),
  connection: 'connecting',
  // 用访问器而不是模块初始化时调用 t()，使占位文案随语言切换即时更新。
  get version(): string {
    return versionValue === '' ? t('misc.versionLoading') : versionValue
  },
  set version(value: string) {
    versionValue = value
  },
  banner: null,
})

let started = false
let source: EventSource | null = null
let pollTimer: number | undefined
let refreshTimer: number | undefined
let bannerTimer: number | undefined
let refreshDebounce: number | undefined
let lastTasksAttempt = 0
let visibilityHandler: (() => void) | null = null
/** 状态请求序列号：只允许最后一次发起的请求写回，避免慢响应覆盖新快照。 */
let stateRequestSeq = 0
/** SSE 是否已经送来过至少一帧；有 SSE 数据时轮询结果不再回写。 */
let hasSSEData = false

export function useAppStore(): AppState {
  return state
}

export function messageOf(err: unknown): string {
  if (err instanceof ApiError) return err.message
  if (err instanceof Error && err.message !== '') return err.message
  return t('misc.operationFailed')
}

export function setBanner(kind: BannerKind, text: string, details?: string[]): void {
  if (bannerTimer !== undefined) {
    window.clearTimeout(bannerTimer)
    bannerTimer = undefined
  }
  state.banner = { kind, text, details }
  if (kind === 'success' || kind === 'info') {
    bannerTimer = window.setTimeout(() => {
      state.banner = null
      bannerTimer = undefined
    }, 6000)
  }
}

export function clearBanner(): void {
  if (bannerTimer !== undefined) {
    window.clearTimeout(bannerTimer)
    bannerTimer = undefined
  }
  state.banner = null
}

export async function refreshTasks(): Promise<void> {
  if (state.tasksLoading) return
  state.tasksLoading = true
  lastTasksAttempt = Date.now()
  try {
    state.tasks = await listTasks()
    state.tasksError = ''
  } catch (err) {
    state.tasksError = messageOf(err)
  } finally {
    state.tasksLoading = false
  }
}

function sameTaskIDs(runtimeIDs: string[]): boolean {
  const loaded = state.tasks.map((task) => task.id).sort()
  const runtime = [...runtimeIDs].sort()
  if (loaded.length !== runtime.length) return false
  return loaded.every((id, index) => id === runtime[index])
}

function scheduleTaskRefresh(snapshot: StateSnapshot): void {
  const runtimeIDs = snapshot.tasks.map((task) => task.id)
  if (sameTaskIDs(runtimeIDs)) return
  if (Date.now() - lastTasksAttempt < 4000) return
  if (refreshTimer !== undefined) return
  refreshTimer = window.setTimeout(() => {
    refreshTimer = undefined
    void refreshTasks()
  }, 250)
}

/**
 * 同一位置的两条日志是否等价。SSE 每 500ms 推一次完整快照，数组元素每次都是
 * 新对象，引用比较永远不等；逐条深比较 500 条又太贵，因此用“长度 + 首尾内容”
 * 判断：日志只追加/从头部淘汰，长度不变且首尾相同时内容必然相同。
 */
function sameLogList(left: StateSnapshot['logs'], right: StateSnapshot['logs']): boolean {
  if (left === right) return true
  if (left.length !== right.length) return false
  if (left.length === 0) return true
  const first = left[0]
  const firstRight = right[0]
  const last = left[left.length - 1]
  const lastRight = right[right.length - 1]
  return (
    first.time === firstRight.time &&
    first.level === firstRight.level &&
    first.msg === firstRight.msg &&
    first.date === firstRight.date &&
    last.time === lastRight.time &&
    last.level === lastRight.level &&
    last.msg === lastRight.msg &&
    last.date === lastRight.date
  )
}

/** 警告列表同理：只追加、满 200 条从头部淘汰。 */
function sameStringList(left: string[], right: string[]): boolean {
  if (left === right) return true
  if (left.length !== right.length) return false
  if (left.length === 0) return true
  return left[0] === right[0] && left[left.length - 1] === right[right.length - 1]
}

/**
 * 通知列表同样只追加、满 200 条从头部淘汰；元素是 {text, level} 对象，
 * 每次都是新引用，因此比较首尾文本与级别。
 */
function sameNoticeList(left: StateSnapshot['notices'], right: StateSnapshot['notices']): boolean {
  if (left === right) return true
  if (left.length !== right.length) return false
  if (left.length === 0) return true
  const first = left[0]
  const firstRight = right[0]
  const last = left[left.length - 1]
  const lastRight = right[right.length - 1]
  return (
    first.text === firstRight.text &&
    first.level === firstRight.level &&
    last.text === lastRight.text &&
    last.level === lastRight.level
  )
}

/** 运行中任务列表很短，直接序列化比较，避免漏掉中途字段变化。 */
function sameActiveList(
  left: StateSnapshot['active'],
  right: StateSnapshot['active'],
): boolean {
  if (left === right) return true
  if (left.length !== right.length) return false
  return JSON.stringify(left) === JSON.stringify(right)
}

function sameTaskList(left: StateSnapshot['tasks'], right: StateSnapshot['tasks']): boolean {
  if (left === right) return true
  if (left.length !== right.length) return false
  return JSON.stringify(left) === JSON.stringify(right)
}

/**
 * 把快照逐字段写入响应式状态，内容未变的字段不赋值。
 *
 * 每帧整体替换 state.snapshot 会让所有依赖 snapshot 的组件重渲染；SSE 500ms
 * 一帧、内容大多不变，这里做浅层比较后只写变化字段，让 Vue 的依赖追踪跳过
 * 未变化的部分（日志面板、任务列表、通知面板各自独立更新）。
 */
function applySnapshot(snapshot: StateSnapshot, via: 'sse' | 'poll'): void {
  // SSE 已经在推送时，轮询响应通常更旧，直接丢弃避免进度/日志回退。
  if (via === 'poll' && state.connection === 'sse' && hasSSEData) return
  const current = state.snapshot
  // 连接方式切换（poll ↔ sse、断线重连）时两边的列表可能长度相同但内容不同，
  // 长度+首尾的增量比较会误判为“未变化”，因此这时强制整体写入一次。
  const modeChanged =
    (via === 'sse' && state.connection !== 'sse') ||
    (via === 'poll' && state.connection !== 'poll')
  if (modeChanged || !sameTaskList(current.tasks, snapshot.tasks)) {
    current.tasks = snapshot.tasks
  }
  if (modeChanged || !sameActiveList(current.active, snapshot.active)) {
    current.active = snapshot.active
  }
  if (modeChanged || !sameLogList(current.logs, snapshot.logs)) {
    current.logs = snapshot.logs
  }
  if (modeChanged || !sameStringList(current.warnings, snapshot.warnings)) {
    current.warnings = snapshot.warnings
  }
  if (modeChanged || !sameNoticeList(current.notices, snapshot.notices)) {
    current.notices = snapshot.notices
  }
  if (current.message !== snapshot.message) current.message = snapshot.message
  if (current.error_count !== snapshot.error_count) current.error_count = snapshot.error_count
  if (current.warning_count !== snapshot.warning_count) current.warning_count = snapshot.warning_count
  if (via === 'sse') {
    hasSSEData = true
    state.connection = 'sse'
  } else if (state.connection !== 'sse') {
    state.connection = 'poll'
  }
  scheduleTaskRefresh(snapshot)
}

export async function refreshState(): Promise<void> {
  const seq = ++stateRequestSeq
  try {
    const snapshot = await fetchState()
    if (seq !== stateRequestSeq) return
    applySnapshot(snapshot, 'poll')
  } catch {
    if (seq !== stateRequestSeq) return
    if (state.connection !== 'sse') state.connection = 'offline'
  }
}

function stopPolling(): void {
  if (pollTimer !== undefined) {
    window.clearInterval(pollTimer)
    pollTimer = undefined
  }
}

function startPolling(): void {
  if (pollTimer !== undefined) return
  void refreshState()
  pollTimer = window.setInterval(() => {
    void refreshState()
  }, 2000)
}

export function startLiveUpdates(): void {
  if (started) return
  started = true
  hasSSEData = false
  state.connection = 'connecting'

  void refreshTasks()
  void refreshState()

  visibilityHandler = () => {
    if (document.visibilityState !== 'visible') return
    if (refreshDebounce !== undefined) window.clearTimeout(refreshDebounce)
    // focus 与 visibilitychange 往往同时触发，去抖成一次刷新。
    refreshDebounce = window.setTimeout(() => {
      refreshDebounce = undefined
      void refreshState()
      void refreshTasks()
    }, 150)
  }
  window.addEventListener('focus', visibilityHandler)
  document.addEventListener('visibilitychange', visibilityHandler)

  if (typeof EventSource !== 'function') {
    startPolling()
    return
  }

  try {
    source = new EventSource('/api/events')
  } catch {
    startPolling()
    return
  }

  source.onopen = () => {
    state.connection = 'sse'
    stopPolling()
  }
  source.onmessage = (event: MessageEvent<string>) => {
    let parsed: unknown
    try {
      parsed = JSON.parse(event.data)
    } catch {
      return
    }
    const snapshot = normalizeSnapshot(parsed)
    applySnapshot(snapshot, 'sse')
    stopPolling()
  }
  source.onerror = () => {
    // SSE 已经不可用，恢复轮询写回，避免 hasSSEData 永久屏蔽 poll。
    hasSSEData = false
    if (state.connection === 'sse' || state.connection === 'connecting') {
      state.connection = 'offline'
    }
    startPolling()
  }
}

export function stopLiveUpdates(): void {
  if (!started) return
  started = false
  if (source !== null) {
    source.close()
    source = null
  }
  stopPolling()
  if (refreshTimer !== undefined) {
    window.clearTimeout(refreshTimer)
    refreshTimer = undefined
  }
  if (refreshDebounce !== undefined) {
    window.clearTimeout(refreshDebounce)
    refreshDebounce = undefined
  }
  hasSSEData = false
  if (visibilityHandler !== null) {
    window.removeEventListener('focus', visibilityHandler)
    document.removeEventListener('visibilitychange', visibilityHandler)
    visibilityHandler = null
  }
}
