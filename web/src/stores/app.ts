import { reactive } from 'vue'
import { ApiError, fetchState, listTasks, normalizeSnapshot } from '../api/client'
import type { StateSnapshot, TaskDTO } from '../api/types'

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
    message: '',
    error_count: 0,
    warning_count: 0,
  }
}

const state = reactive<AppState>({
  tasks: [],
  tasksLoading: false,
  tasksError: '',
  snapshot: emptySnapshot(),
  connection: 'connecting',
  version: '读取中…',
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
  return '操作失败，请稍后重试。'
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

function applySnapshot(snapshot: StateSnapshot, via: 'sse' | 'poll'): void {
  // SSE 已经在推送时，轮询响应通常更旧，直接丢弃避免进度/日志回退。
  if (via === 'poll' && state.connection === 'sse' && hasSSEData) return
  state.snapshot = snapshot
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

async function pollOnce(): Promise<void> {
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

function startPolling(): void {
  if (pollTimer !== undefined) return
  void pollOnce()
  pollTimer = window.setInterval(() => {
    void pollOnce()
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
