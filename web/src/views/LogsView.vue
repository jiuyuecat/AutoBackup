<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import AppIcon from '../components/AppIcon.vue'
import LogPanel from '../components/LogPanel.vue'
import { fetchLogs } from '../api/client'
import type { LogEntry } from '../api/types'
import { messageOf, useAppStore } from '../stores/app'

const PAGE_SIZE = 500

const store = useAppStore()
const route = useRoute()

function queryTaskId(): string {
  return typeof route.query.task === 'string' ? route.query.task : ''
}

const taskFilter = ref(queryTaskId())
const levelFilter = ref('')

const history = ref<LogEntry[]>([])
const historyTotal = ref(0)
const hasMore = ref(false)
const loadingHistory = ref(false)
const loadingMore = ref(false)
const loadError = ref('')
const panelRef = ref<InstanceType<typeof LogPanel> | null>(null)

// 每次筛选变化递增；异步请求返回时据此丢弃过期结果。
let generation = 0
// 已请求的历史条数（服务端 offset 语义：0 为最新）。
let loadedOffset = 0

const LEVELS = [
  { value: '', label: '全部级别' },
  { value: 'trace', label: 'TRACE' },
  { value: 'debug', label: 'DEBUG' },
  { value: 'info', label: 'INFO' },
  { value: 'warn', label: 'WARN' },
  { value: 'error', label: 'ERROR' },
]

const taskOptions = computed(() => {
  const byID = new Map<string, { id: string; name: string }>()
  for (const task of store.tasks) {
    if (task.id !== '') byID.set(task.id, { id: task.id, name: task.name || task.id })
  }
  for (const task of store.snapshot.tasks) {
    if (!byID.has(task.id)) byID.set(task.id, { id: task.id, name: task.name || task.id })
  }
  return [...byID.values()].sort((a, b) => a.id.localeCompare(b.id))
})

const currentTask = computed(() => taskOptions.value.find((task) => task.id === taskFilter.value))
const taskFilterMissing = computed(
  () => taskFilter.value !== '' && currentTask.value === undefined,
)

function normalizeLevel(level: string | null | undefined): string {
  const key = String(level ?? 'info').toLowerCase()
  if (['trace', 'debug', 'info', 'warn', 'error'].includes(key)) return key
  return 'info'
}

function matchesLevel(entry: LogEntry): boolean {
  return levelFilter.value === '' || normalizeLevel(entry.level) === levelFilter.value
}

function matchesTask(entry: LogEntry): boolean {
  if (taskFilter.value === '') return true
  const message = String(entry.msg ?? '').toLowerCase()
  if (message.includes(taskFilter.value.toLowerCase())) return true
  const task = currentTask.value
  return task !== undefined && task.name !== '' && message.includes(task.name.toLowerCase())
}

/** 历史与实时合并时按 time+level+msg 去重（与 API 契约一致，忽略日期）。 */
function messageKey(entry: LogEntry): string {
  return `${entry.time}\u0000${normalizeLevel(entry.level)}\u0000${entry.msg}`
}

/** 加载更多时按日期一并去重，避免同一 HH:MM:SS 的跨天日志被误合并。 */
function historyKey(entry: LogEntry): string {
  return `${entry.date ?? ''}\u0000${messageKey(entry)}`
}

const filteredHistory = computed(() =>
  history.value.filter((entry) => matchesLevel(entry) && matchesTask(entry)),
)

const liveEntries = computed(() =>
  store.snapshot.logs.filter((entry) => matchesLevel(entry) && matchesTask(entry)),
)

const liveVisible = computed(() => {
  const seen = new Set(filteredHistory.value.map((entry) => messageKey(entry)))
  return liveEntries.value.filter((entry) => !seen.has(messageKey(entry)))
})

const mergedEntries = computed(() => [...filteredHistory.value, ...liveVisible.value])

const statusText = computed(
  () =>
    `历史 ${filteredHistory.value.length} / ${historyTotal.value} 条 · 实时 ${liveVisible.value.length} 条`,
)

const emptyText = computed(() => {
  if (loadingHistory.value) return '正在加载历史日志…'
  if (taskFilter.value !== '' || levelFilter.value !== '') return '当前筛选条件下没有日志'
  return '暂无日志'
})

function queryFor(offset: number): { task?: string; level?: string; limit: number; offset: number } {
  return {
    task: taskFilter.value === '' ? undefined : taskFilter.value,
    level: levelFilter.value === '' ? undefined : levelFilter.value,
    limit: PAGE_SIZE,
    offset,
  }
}

async function reloadHistory(): Promise<void> {
  const current = ++generation
  loadedOffset = 0
  history.value = []
  historyTotal.value = 0
  hasMore.value = false
  loadError.value = ''
  loadingHistory.value = true
  try {
    const page = await fetchLogs(queryFor(0))
    if (current !== generation) return
    history.value = page.logs
    historyTotal.value = page.total
    hasMore.value = page.has_more
    loadedOffset = page.logs.length
  } catch (err) {
    if (current !== generation) return
    loadError.value = messageOf(err)
  } finally {
    if (current === generation) loadingHistory.value = false
  }
}

async function loadMore(): Promise<void> {
  if (loadingHistory.value || loadingMore.value || !hasMore.value) return
  const current = generation
  const anchor = panelRef.value?.captureScroll() ?? null
  loadingMore.value = true
  loadError.value = ''
  try {
    const page = await fetchLogs(queryFor(loadedOffset))
    if (current !== generation) return
    const existing = new Set(history.value.map((entry) => historyKey(entry)))
    const older = page.logs.filter((entry) => !existing.has(historyKey(entry)))
    if (older.length > 0) history.value = [...older, ...history.value]
    loadedOffset += page.logs.length
    historyTotal.value = page.total
    hasMore.value = page.has_more
    await nextTick()
    panelRef.value?.restoreScroll(anchor)
  } catch (err) {
    if (current === generation) loadError.value = messageOf(err)
  } finally {
    loadingMore.value = false
  }
}

watch([taskFilter, levelFilter], () => {
  void reloadHistory()
})

watch(
  () => route.query.task,
  (value) => {
    const id = typeof value === 'string' ? value : ''
    if (id !== taskFilter.value) taskFilter.value = id
  },
)

onMounted(() => {
  void reloadHistory()
})

onBeforeUnmount(() => {
  // 让尚未返回的请求失效，避免卸载后继续写状态。
  generation++
})
</script>

<template>
  <div class="logs-page">
    <section class="card logs-card" aria-labelledby="logs-title">
      <div class="logs-toolbar">
        <div class="logs-toolbar-left">
          <h2 id="logs-title" class="logs-title">
            <AppIcon name="logs" :size="15" />
            历史与实时日志
          </h2>
          <span class="logs-status">{{ statusText }}</span>
        </div>
        <div class="toolbar logs-actions">
          <button
            type="button"
            class="btn btn-sm btn-ghost"
            :disabled="loadingHistory"
            @click="reloadHistory()"
          >
            <AppIcon name="refresh" :size="12" :class="{ 'icon-busy': loadingHistory }" />
            {{ loadingHistory ? '加载中…' : '刷新历史' }}
          </button>
          <button
            v-if="hasMore"
            type="button"
            class="btn btn-sm btn-primary"
            :disabled="loadingHistory || loadingMore"
            @click="loadMore()"
          >
            <AppIcon name="download" :size="12" />
            {{ loadingMore ? '加载中…' : '加载更多' }}
          </button>
        </div>
      </div>

      <div class="logs-filterbar">
        <label class="logs-filter">
          <span class="logs-filter-label">任务</span>
          <select v-model="taskFilter" class="text-input logs-select">
            <option value="">全部任务</option>
            <option v-if="taskFilterMissing" :value="taskFilter">
              任务 {{ taskFilter }}（未在列表中）
            </option>
            <option v-for="task in taskOptions" :key="task.id" :value="task.id">
              {{ task.name }}（{{ task.id }}）
            </option>
          </select>
        </label>
        <label class="logs-filter">
          <span class="logs-filter-label">级别</span>
          <select v-model="levelFilter" class="text-input logs-select logs-select-level">
            <option v-for="level in LEVELS" :key="level.value" :value="level.value">
              {{ level.label }}
            </option>
          </select>
        </label>
        <span class="hint logs-filter-hint">
          任务筛选用日志文本匹配任务 ID 或名称；历史日志显示文件日期，实时日志按当前时间。
        </span>
      </div>

      <div v-if="loadError" class="inline-banner" role="alert">
        历史日志加载失败：{{ loadError }}
        <button type="button" class="link-btn" @click="reloadHistory()">重试</button>
      </div>

      <LogPanel
        ref="panelRef"
        :entries="mergedEntries"
        :limit="0"
        tall
        :empty-text="emptyText"
      />

      <div class="logs-foot">
        <p v-if="hasMore" class="hint log-more-hint">
          还有更早的匹配日志。已加载历史 {{ history.length }} / {{ historyTotal }} 条。
        </p>
        <p v-else-if="history.length > 0" class="hint log-more-hint">
          已加载全部历史匹配日志（{{ historyTotal }} 条）。
        </p>
        <span v-else class="hint log-more-hint">历史日志按时间从新到旧分页加载。</span>
      </div>
    </section>
  </div>
</template>

<style scoped>
.logs-card {
  display: flex;
  flex-direction: column;
  min-height: 0;
}

.logs-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 9px 14px;
  margin-bottom: 10px;
  padding-bottom: 10px;
  border-bottom: 1px solid var(--border-soft);
}

.logs-toolbar-left {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 6px 12px;
  min-width: 0;
}

.logs-title {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  margin: 0;
  color: #c9c9c9;
  font-size: 12px;
  font-weight: 600;
  letter-spacing: 0.7px;
  text-transform: uppercase;
}

.logs-status {
  color: var(--muted);
  font-size: 11px;
}

.logs-actions {
  flex-shrink: 0;
}

.icon-busy {
  animation: logs-spin 1.1s linear infinite;
}

@keyframes logs-spin {
  to {
    transform: rotate(360deg);
  }
}

.logs-filterbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 9px 14px;
  margin-bottom: 11px;
}

.logs-filter {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.logs-filter-label {
  color: var(--muted);
  font-size: 11px;
}

.logs-select {
  width: auto;
  min-width: 170px;
  min-height: 30px;
  padding: 4px 8px;
  font-size: 11.5px;
}

.logs-select-level {
  min-width: 120px;
}

.logs-filter-hint {
  flex: 1 1 280px;
  min-width: 200px;
}

.logs-foot {
  margin-top: 2px;
}

.logs-foot .log-more-hint {
  margin: 7px 0 0;
}

@media (max-width: 640px) {
  .logs-filter {
    flex-wrap: nowrap;
    width: 100%;
  }

  .logs-filter-label {
    flex-shrink: 0;
  }

  .logs-select {
    flex: 1;
    width: auto;
    min-width: 0;
  }

  .logs-actions {
    width: 100%;
  }

  .logs-actions .btn {
    flex: 1;
  }
}
</style>
