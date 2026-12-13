<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import AppIcon from '../components/AppIcon.vue'
import LogPanel from '../components/LogPanel.vue'
import { fetchLogs } from '../api/client'
import type { LogEntry } from '../api/types'
import { t } from '../i18n'
import { normalizeLogLevel } from '../utils/format'
import { messageOf, useAppStore } from '../stores/app'

const PAGE_SIZE = 500
/** 历史日志的 DOM 上限；超过后丢弃最旧记录，避免无限增长。 */
const MAX_HISTORY = 2000

const store = useAppStore()
const route = useRoute()

function queryTaskId(): string {
  return typeof route.query.task === 'string' ? route.query.task : ''
}

const taskFilter = ref(queryTaskId())
const levelFilter = ref('')

const history = ref<LogEntry[]>([])
const hasMore = ref(false)
const historyLimited = ref(false)
const loadingHistory = ref(false)
const loadingMore = ref(false)
const historyError = ref('')
const panelRef = ref<InstanceType<typeof LogPanel> | null>(null)

// 每次筛选变化递增；异步请求返回时据此丢弃过期结果。
let generation = 0
// 已请求的历史条数（服务端 offset 语义：0 为最新）。
let loadedOffset = 0

const LEVELS: { value: string; labelKey: string; label: string }[] = [
  { value: '', labelKey: 'logs.allLevels', label: '' },
  { value: 'trace', labelKey: '', label: 'TRACE' },
  { value: 'debug', labelKey: '', label: 'DEBUG' },
  { value: 'info', labelKey: '', label: 'INFO' },
  { value: 'warn', labelKey: '', label: 'WARN' },
  { value: 'error', labelKey: '', label: 'ERROR' },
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

function matchesLevel(entry: LogEntry): boolean {
  return levelFilter.value === '' || normalizeLogLevel(entry.level) === levelFilter.value
}

function matchesTask(entry: LogEntry): boolean {
  if (taskFilter.value === '') return true
  const message = String(entry.msg ?? '').toLowerCase()
  if (message.includes(taskFilter.value.toLowerCase())) return true
  const task = currentTask.value
  return task !== undefined && task.name !== '' && message.includes(task.name.toLowerCase())
}

/** 实时日志不带日期，按当天本地日期补齐后与历史日志使用同一个去重键。 */
function localDateKey(): string {
  const now = new Date()
  const month = String(now.getMonth() + 1).padStart(2, '0')
  const day = String(now.getDate()).padStart(2, '0')
  return `${now.getFullYear()}-${month}-${day}`
}

/** 历史与实时统一按 date+time+level+msg 去重，避免同一时刻的跨天日志误合并。 */
function entryKey(entry: LogEntry): string {
  const date = entry.date ?? localDateKey()
  return `${date}\u0000${entry.time}\u0000${normalizeLogLevel(entry.level)}\u0000${entry.msg}`
}

const filteredHistory = computed(() =>
  history.value.filter((entry) => matchesLevel(entry) && matchesTask(entry)),
)

const liveEntries = computed(() =>
  store.snapshot.logs.filter((entry) => matchesLevel(entry) && matchesTask(entry)),
)

const liveVisible = computed(() => {
  const seen = new Set(filteredHistory.value.map((entry) => entryKey(entry)))
  return liveEntries.value.filter((entry) => !seen.has(entryKey(entry)))
})

const mergedEntries = computed(() => [...filteredHistory.value, ...liveVisible.value])

const emptyText = computed(() => {
  if (loadingHistory.value) return t('logs.loadingHistory')
  if (historyError.value !== '') return t('logs.historyFailed')
  if (taskFilter.value !== '' || levelFilter.value !== '') return t('logs.noFiltered')
  return t('logs.noLogs')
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
  hasMore.value = false
  historyLimited.value = false
  historyError.value = ''
  loadingHistory.value = true
  try {
    const page = await fetchLogs(queryFor(0))
    if (current !== generation) return
    history.value = page.logs
    hasMore.value = page.has_more
    loadedOffset = page.logs.length
    if (current !== generation) return
    // 历史日志是异步加载的；渲染完成后主动贴到底部，避免首次打开停在最旧一条。
    await nextTick()
    if (panelRef.value?.isPaused() === true) {
      panelRef.value?.restoreScrollPosition()
    } else {
      panelRef.value?.scrollToBottom()
    }
  } catch (err) {
    if (current === generation) historyError.value = messageOf(err)
  } finally {
    if (current === generation) loadingHistory.value = false
  }
}

async function loadMore(): Promise<void> {
  if (loadingHistory.value || loadingMore.value || !hasMore.value) return
  const current = generation
  const anchor = panelRef.value?.captureScroll() ?? null
  loadingMore.value = true
  try {
    const page = await fetchLogs(queryFor(loadedOffset))
    if (current !== generation) return
    const existing = new Set(history.value.map((entry) => entryKey(entry)))
    const older = page.logs.filter((entry) => !existing.has(entryKey(entry)))
    const combined = [...older, ...history.value]
    loadedOffset += page.logs.length
    if (combined.length > MAX_HISTORY) {
      // 只保留最近的 MAX_HISTORY 条，丢弃数组头部（最旧）的记录。
      history.value = combined.slice(combined.length - MAX_HISTORY)
      historyLimited.value = true
      hasMore.value = false
    } else {
      history.value = combined
      if (combined.length >= MAX_HISTORY && page.has_more) {
        // 已到上限，继续加载也会被丢弃，直接停止分页并提示。
        historyLimited.value = true
        hasMore.value = false
      } else {
        hasMore.value = page.has_more
      }
    }
    await nextTick()
    panelRef.value?.restoreScroll(anchor)
  } catch (err) {
    if (current === generation) historyError.value = messageOf(err)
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
    <section class="card logs-card" :aria-label="t('logs.title')">
      <div v-if="historyError" class="inline-banner" role="alert">
        {{ t('logs.historyError', { error: historyError }) }}
        <button
          type="button"
          class="link-btn"
          :disabled="loadingHistory"
          @click="reloadHistory"
        >
          {{ loadingHistory ? t('common.retrying') : t('common.retry') }}
        </button>
      </div>
      <LogPanel
        ref="panelRef"
        :entries="mergedEntries"
        fill
        :empty-text="emptyText"
      >
        <template #filters>
          <div class="logs-filterbar">
            <label class="logs-filter">
              <span class="logs-filter-label">{{ t('logs.taskFilter') }}</span>
              <select v-model="taskFilter" class="text-input logs-select">
                <option value="">{{ t('logs.allTasks') }}</option>
                <option v-if="taskFilterMissing" :value="taskFilter">
                  {{ t('logs.missingTask', { id: taskFilter }) }}
                </option>
                <option v-for="task in taskOptions" :key="task.id" :value="task.id">
                  {{ task.name }}（{{ task.id }}）
                </option>
              </select>
            </label>
            <label class="logs-filter">
              <span class="logs-filter-label">{{ t('logs.levelFilter') }}</span>
              <select v-model="levelFilter" class="text-input logs-select logs-select-level">
                <option v-for="level in LEVELS" :key="level.value" :value="level.value">
                  {{ level.labelKey ? t(level.labelKey) : level.label }}
                </option>
              </select>
            </label>
          </div>
          <p v-if="historyLimited" class="hint logs-history-limit">
            {{ t('logs.historyLimit', { count: MAX_HISTORY }) }}
          </p>
        </template>

        <template #actions>
          <button
            type="button"
            class="btn btn-sm btn-ghost"
            :disabled="loadingHistory"
            @click="reloadHistory()"
          >
            <AppIcon name="refresh" :size="12" :class="{ 'icon-busy': loadingHistory }" />
            {{ loadingHistory ? t('logs.loading') : t('logs.refreshHistory') }}
          </button>
          <button
            v-if="hasMore"
            type="button"
            class="btn btn-sm btn-primary"
            :disabled="loadingHistory || loadingMore"
            @click="loadMore()"
          >
            <AppIcon name="download" :size="12" />
            {{ loadingMore ? t('logs.loading') : t('logs.loadMore') }}
          </button>
        </template>
      </LogPanel>
    </section>
  </div>
</template>

<style scoped>
.logs-card {
  display: flex;
  flex-direction: column;
  min-height: 0;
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
  gap: 8px 14px;
  margin-bottom: 0;
}

.logs-history-limit {
  margin: 6px 0 0;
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
}
</style>
