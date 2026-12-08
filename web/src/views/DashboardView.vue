<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { RouterLink, useRouter } from 'vue-router'
import AppIcon from '../components/AppIcon.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import LogPanel from '../components/LogPanel.vue'
import TaskList from '../components/TaskList.vue'
import {
  cancelTask as apiCancelTask,
  cancelTasks as apiCancelTasks,
  deleteTask as apiDeleteTask,
  runTask as apiRunTask,
  runTasks as apiRunTasks,
} from '../api/client'
import type { BatchResult, TaskRow } from '../api/types'
import {
  messageOf,
  refreshState,
  refreshTasks,
  setBanner,
  useAppStore,
} from '../stores/app'
import { statusInfo } from '../utils/format'

type TypeFilter = 'all' | 'full' | 'incremental'
type StatusFilter = 'all' | 'running' | 'warn' | 'ok' | 'err' | 'idle' | 'disabled'

const store = useAppStore()
const router = useRouter()

const selected = ref<string[]>([])
const busy = ref(false)
const pendingDelete = ref<TaskRow | null>(null)
const search = ref('')
const typeFilter = ref<TypeFilter>('all')
const statusFilter = ref<StatusFilter>('all')
const warningsOpen = ref(false)

const rows = computed<TaskRow[]>(() => {
  const runtimeById = new Map(store.snapshot.tasks.map((task) => [task.id, task]))
  const fullById = new Map(store.tasks.map((task) => [task.id, task]))
  const ids = new Set<string>([
    ...store.tasks.map((task) => task.id),
    ...store.snapshot.tasks.map((task) => task.id),
  ])
  return [...ids]
    .sort((a, b) => a.localeCompare(b))
    .map((id) => {
      const full = fullById.get(id)
      const runtime = runtimeById.get(id)
      return {
        id,
        name: full?.name ?? runtime?.name ?? id,
        type: full?.type ?? runtime?.type ?? 'full',
        schedule: full?.schedule ?? runtime?.schedule ?? '',
        source: full?.source_path ?? runtime?.source ?? '',
        target_path: full?.target_path ?? '',
        next_run: runtime?.next_run ?? full?.next_run ?? '',
        status: runtime?.status ?? full?.status ?? 'idle',
        last_run: runtime?.last_run ?? full?.last_run ?? '',
        last_elapsed: runtime?.last_elapsed ?? full?.last_elapsed ?? '',
        enabled: full?.enabled ?? true,
      }
    })
})

function statusBucket(row: TaskRow): StatusFilter {
  const tone = statusInfo(row.status).tone
  // 运行中/排队的任务即使被禁用，也应出现在“运行中/排队”筛选里。
  if (tone === 'running' || tone === 'warn') return tone
  if (!row.enabled) return 'disabled'
  if (tone === 'ok' || tone === 'err') return tone
  return 'idle'
}

const filteredRows = computed(() => {
  const query = search.value.trim().toLowerCase()
  return rows.value.filter((row) => {
    if (typeFilter.value !== 'all' && row.type !== typeFilter.value) return false
    if (statusFilter.value !== 'all' && statusBucket(row) !== statusFilter.value) return false
    if (query === '') return true
    const haystack = `${row.name}\n${row.id}\n${row.source}\n${row.target_path}`.toLowerCase()
    return haystack.includes(query)
  })
})

const activeRows = computed(() => store.snapshot.active)
const recentLogs = computed(() => store.snapshot.logs.slice(-200))
const warnings = computed(() => store.snapshot.warnings)

const taskCount = computed(() => {
  if (store.tasksError === '' && store.tasks.length > 0) return store.tasks.length
  return store.snapshot.tasks.length || store.tasks.length
})
const footerMessage = computed(() => store.snapshot.message || '就绪')

const logPanelRef = ref<InstanceType<typeof LogPanel> | null>(null)
const logPaused = ref(false)

function toggleLogPause(): void {
  const panel = logPanelRef.value
  if (panel === null) return
  panel.togglePause()
  logPaused.value = panel.isPaused()
}

const filteredIds = computed(() => filteredRows.value.map((row) => row.id))
const allSelected = computed(
  () =>
    filteredIds.value.length > 0 &&
    filteredIds.value.every((id) => selected.value.includes(id)),
)
const someSelected = computed(
  () => filteredIds.value.some((id) => selected.value.includes(id)) && !allSelected.value,
)
const hasFilters = computed(
  () => search.value.trim() !== '' || typeFilter.value !== 'all' || statusFilter.value !== 'all',
)

const statusOptions: { value: StatusFilter; label: string }[] = [
  { value: 'all', label: '全部状态' },
  { value: 'running', label: '运行中' },
  { value: 'warn', label: '排队 / 已取消' },
  { value: 'ok', label: '已完成' },
  { value: 'err', label: '失败' },
  { value: 'idle', label: '空闲' },
  { value: 'disabled', label: '已禁用' },
]

const typeOptions: { value: TypeFilter; label: string }[] = [
  { value: 'all', label: '全部' },
  { value: 'full', label: '全量' },
  { value: 'incremental', label: '增量' },
]

watch(
  () => rows.value.map((row) => row.id).join('|'),
  () => {
    const existing = new Set(rows.value.map((row) => row.id))
    selected.value = selected.value.filter((id) => existing.has(id))
  },
)

onMounted(() => {
  if (!store.tasksLoading) void refreshTasks()
})

function nameOf(id: string): string {
  return rows.value.find((row) => row.id === id)?.name ?? id
}

function openNew(): void {
  void router.push('/tasks/new')
}

function openEdit(id: string): void {
  void router.push({ name: 'task-edit', params: { id } })
}

function openRestore(id: string): void {
  void router.push({ path: '/restore', query: { task: id } })
}

function openLogs(id: string): void {
  void router.push({ path: '/logs', query: { task: id } })
}

function toggleAll(event: Event): void {
  const checked = (event.target as HTMLInputElement).checked
  if (!checked) {
    const visible = new Set(filteredIds.value)
    selected.value = selected.value.filter((id) => !visible.has(id))
    return
  }
  selected.value = [...new Set([...selected.value, ...filteredIds.value])]
}

function clearFilters(): void {
  search.value = ''
  typeFilter.value = 'all'
  statusFilter.value = 'all'
}

function refreshAll(): void {
  void Promise.allSettled([refreshState(), refreshTasks()])
}

async function withBusy(action: () => Promise<void>): Promise<void> {
  if (busy.value) return
  busy.value = true
  try {
    await action()
  } finally {
    busy.value = false
  }
}

async function handleRun(id: string): Promise<void> {
  await withBusy(async () => {
    try {
      await apiRunTask(id)
      setBanner('success', `任务「${nameOf(id)}」已开始运行`)
    } catch (err) {
      setBanner('error', `运行任务失败：${messageOf(err)}`)
    }
    await Promise.allSettled([refreshState(), refreshTasks()])
  })
}

async function handleCancel(id: string): Promise<void> {
  await withBusy(async () => {
    try {
      await apiCancelTask(id)
      setBanner('warning', `任务「${nameOf(id)}」已请求取消`)
    } catch (err) {
      setBanner('error', `取消任务失败：${messageOf(err)}`)
    }
    await Promise.allSettled([refreshState(), refreshTasks()])
  })
}

function failedDetails(results: BatchResult[]): string[] {
  return results
    .filter((result) => !result.ok)
    .map((result) => `${result.id}：${result.error ?? '未知错误'}`)
}

function showBatchResult(action: string, results: BatchResult[]): void {
  const total = results.length
  const failed = results.filter((result) => !result.ok)
  if (failed.length === 0) {
    setBanner('success', `${action}成功：${total} 个任务`)
    return
  }
  const kind = failed.length === total ? 'error' : 'warning'
  setBanner(
    kind,
    `${action}完成：成功 ${total - failed.length} 个，失败 ${failed.length} 个`,
    failedDetails(results),
  )
}

async function handleBatchRun(): Promise<void> {
  const ids = [...selected.value]
  if (ids.length === 0) return
  await withBusy(async () => {
    try {
      showBatchResult('批量运行', await apiRunTasks(ids))
    } catch (err) {
      setBanner('error', `批量运行失败：${messageOf(err)}`)
    }
    await Promise.allSettled([refreshState(), refreshTasks()])
  })
}

async function handleBatchCancel(): Promise<void> {
  const ids = [...selected.value]
  if (ids.length === 0) return
  await withBusy(async () => {
    try {
      showBatchResult('批量取消', await apiCancelTasks(ids))
    } catch (err) {
      setBanner('error', `批量取消失败：${messageOf(err)}`)
    }
    await Promise.allSettled([refreshState(), refreshTasks()])
  })
}

function requestDelete(row: TaskRow): void {
  pendingDelete.value = row
}

async function confirmDelete(): Promise<void> {
  const row = pendingDelete.value
  if (row === null) return
  await withBusy(async () => {
    try {
      await apiDeleteTask(row.id)
      selected.value = selected.value.filter((id) => id !== row.id)
      pendingDelete.value = null
      setBanner('success', `任务「${row.name}」已删除`)
    } catch (err) {
      pendingDelete.value = null
      setBanner('error', `删除任务失败：${messageOf(err)}`)
    }
    await refreshTasks()
  })
}
</script>

<template>
  <div class="dashboard">
    <section class="card dash-toolbar" aria-label="任务筛选与操作">
      <div class="dash-search">
        <AppIcon name="search" :size="15" class="dash-search-icon" />
        <input
          v-model="search"
          type="search"
          class="text-input dash-search-input"
          placeholder="搜索名称、ID、源目录或目标…"
          aria-label="搜索备份任务"
        />
        <button
          v-if="search !== ''"
          type="button"
          class="dash-search-clear"
          aria-label="清空搜索"
          @click="search = ''"
        >
          <AppIcon name="close" :size="13" />
        </button>
      </div>

      <div class="segmented" role="group" aria-label="任务类型筛选">
        <button
          v-for="option in typeOptions"
          :key="option.value"
          type="button"
          :class="{ active: typeFilter === option.value }"
          :aria-pressed="typeFilter === option.value"
          @click="typeFilter = option.value"
        >
          {{ option.label }}
        </button>
      </div>

      <label class="dash-status">
        <span class="dash-status-label">状态</span>
        <select v-model="statusFilter" class="text-input dash-status-select" aria-label="状态筛选">
          <option v-for="option in statusOptions" :key="option.value" :value="option.value">
            {{ option.label }}
          </option>
        </select>
      </label>

      <span class="spacer"></span>

      <span class="hint dash-count">
        共 {{ filteredRows.length }} 个<template v-if="filteredRows.length !== rows.length">
          / {{ rows.length }}</template
        >
      </span>
      <button
        type="button"
        class="btn btn-ghost btn-icon"
        :disabled="store.tasksLoading"
        aria-label="刷新任务列表"
        title="刷新任务列表"
        @click="refreshAll"
      >
        <AppIcon name="refresh" :size="15" :class="{ 'icon-busy': store.tasksLoading }" />
      </button>
      <button type="button" class="btn btn-primary" @click="openNew">
        <AppIcon name="plus" :size="14" />
        新建备份
      </button>
    </section>

    <div v-if="store.tasksError" class="inline-banner" role="alert">
      任务列表加载失败：{{ store.tasksError }}
      <button type="button" class="link-btn" @click="refreshTasks">重试</button>
    </div>

    <section class="card task-card" aria-label="任务列表">
      <div class="task-card-bar">
        <label class="select-all">
          <input
            type="checkbox"
            :checked="allSelected"
            :indeterminate="someSelected"
            :disabled="filteredRows.length === 0"
            aria-label="全选当前筛选结果"
            @change="toggleAll"
          />
          全选
        </label>

        <span v-if="selected.length" class="selection-note">已选 {{ selected.length }} 项</span>
        <span v-else class="selection-note muted">未选择任务</span>

        <div class="toolbar">
          <button
            type="button"
            class="btn btn-sm btn-ghost"
            :disabled="busy || selected.length === 0"
            @click="handleBatchRun"
          >
            <AppIcon name="play" :size="12" />
            批量运行
          </button>
          <button
            type="button"
            class="btn btn-sm btn-ghost"
            :disabled="busy || selected.length === 0"
            @click="handleBatchCancel"
          >
            <AppIcon name="stop" :size="12" />
            批量取消
          </button>
          <button
            v-if="selected.length"
            type="button"
            class="link-btn"
            @click="selected = []"
          >
            清除选择
          </button>
        </div>

        <span class="spacer"></span>
      </div>

      <div class="task-card-body">
        <div v-if="rows.length === 0 && store.tasksLoading" class="empty-state">
          <span class="empty-icon"><AppIcon name="loader" :size="26" /></span>
          <h3>正在加载任务…</h3>
        </div>

        <div v-else-if="rows.length === 0" class="empty-state">
          <span class="empty-icon"><AppIcon name="archive" :size="26" /></span>
          <h3>还没有备份任务</h3>
          <p>创建第一个任务，把重要目录完整打包或按块增量备份到本地磁盘。</p>
          <button type="button" class="btn btn-primary" @click="openNew">
            <AppIcon name="plus" :size="14" />
            新建备份
          </button>
        </div>

        <div v-else-if="filteredRows.length === 0" class="empty-state">
          <span class="empty-icon"><AppIcon name="search" :size="26" /></span>
          <h3>没有匹配的任务</h3>
          <p>当前搜索或筛选条件没有结果，尝试放宽类型、状态或关键字。</p>
          <button v-if="hasFilters" type="button" class="btn btn-ghost" @click="clearFilters">
            清除筛选
          </button>
        </div>

        <TaskList
          v-else
          v-model:selected="selected"
          :rows="filteredRows"
          :active="activeRows"
          :busy="busy"
          @run="handleRun"
          @cancel="handleCancel"
          @edit="openEdit"
          @delete="requestDelete"
          @restore="openRestore"
          @logs="openLogs"
        />
      </div>
    </section>

    <section class="card fold-card" aria-labelledby="warnings-title">
      <button
        type="button"
        class="fold-head"
        :aria-expanded="warningsOpen"
        aria-controls="warnings-body"
        @click="warningsOpen = !warningsOpen"
      >
        <span class="fold-title">
          <AppIcon name="alert" :size="15" />
          <span id="warnings-title">警告</span>
        </span>
        <span class="counts">
          <span class="count count-err">错误 {{ store.snapshot.error_count }}</span>
          <span class="count count-warn">警告 {{ store.snapshot.warning_count }}</span>
        </span>
        <span class="spacer"></span>
        <span class="fold-hint">{{ warnings.length ? `${warnings.length} 条待查看` : '暂无警告' }}</span>
        <AppIcon
          name="chevron-down"
          :size="16"
          class="fold-chevron"
          :class="{ open: warningsOpen }"
        />
      </button>

      <div v-if="warningsOpen" id="warnings-body" class="fold-body">
        <ul v-if="warnings.length" class="warning-list">
          <li v-for="(warning, index) in warnings" :key="index">{{ warning }}</li>
        </ul>
        <div v-else class="empty">暂无警告。被占用或跳过的文件会汇总在这里。</div>
      </div>
    </section>

    <section class="card log-card" aria-labelledby="logs-title">
      <div class="card-h">
        <div class="card-title-group">
          <h2 id="logs-title">最近日志</h2>
          <div class="log-status-line">
            <span class="status-dot" :class="`status-${store.connection}`"></span>
            <span class="log-status-item">任务 {{ taskCount }}</span>
            <span class="log-status-sep">·</span>
            <span class="log-status-item">{{ footerMessage }}</span>
            <template v-if="store.snapshot.error_count > 0">
              <span class="log-status-sep">·</span>
              <span class="log-status-item log-status-err">错误 {{ store.snapshot.error_count }}</span>
            </template>
            <template v-if="store.snapshot.warning_count > 0">
              <span class="log-status-sep">·</span>
              <span class="log-status-item log-status-warn">警告 {{ store.snapshot.warning_count }}</span>
            </template>
            <span class="log-status-sep">·</span>
            <span class="log-status-item log-status-version">{{ store.version || '版本未知' }}</span>
          </div>
        </div>
        <div class="log-card-actions">
          <button
            type="button"
            class="btn btn-sm btn-ghost"
            :class="{ active: logPaused }"
            :aria-pressed="logPaused"
            @click="toggleLogPause"
          >
            {{ logPaused ? '继续滚动' : '暂停滚动' }}
          </button>
          <RouterLink to="/logs" class="btn btn-sm btn-ghost">
            <AppIcon name="logs" :size="12" />
            查看全部
          </RouterLink>
        </div>
      </div>
      <LogPanel
        ref="logPanelRef"
        :entries="recentLogs"
        :limit="50"
        empty-text="暂无日志"
        :show-pause="false"
      />
    </section>

    <ConfirmDialog
      :open="pendingDelete !== null"
      title="删除任务"
      :message="`确定删除任务「${pendingDelete?.name ?? ''}」吗？任务配置会从数据库中移除，已生成的备份文件不会被删除。`"
      confirm-text="删除"
      danger
      :busy="busy"
      @cancel="pendingDelete = null"
      @confirm="confirmDelete"
    />
  </div>
</template>

<style scoped>
.dash-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 9px 12px;
  padding: 10px 12px;
}

.dash-search {
  position: relative;
  display: flex;
  align-items: center;
  flex: 1 1 260px;
  max-width: 360px;
  min-width: 200px;
}

.dash-search-icon {
  position: absolute;
  left: 9px;
  color: var(--muted);
  pointer-events: none;
}

.dash-search-input {
  padding-left: 30px;
  padding-right: 28px;
  min-height: 32px;
}

.dash-search-input::-webkit-search-cancel-button {
  display: none;
}

.dash-search-clear {
  position: absolute;
  right: 5px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 22px;
  height: 22px;
  padding: 0;
  border: 0;
  border-radius: 2px;
  background: transparent;
  color: var(--muted);
  cursor: pointer;
}

.dash-search-clear:hover {
  background: var(--panel-3);
  color: var(--text);
}

.segmented {
  display: inline-flex;
  overflow: hidden;
  border: 1px solid var(--border);
  border-radius: 3px;
  background: #1b1b1d;
}

.segmented button {
  padding: 5px 11px;
  border: 0;
  border-right: 1px solid var(--border);
  background: transparent;
  color: var(--muted);
  font-size: 11.5px;
  cursor: pointer;
}

.segmented button:last-child {
  border-right: 0;
}

.segmented button:hover {
  background: var(--panel-2);
  color: var(--text);
}

.segmented button.active {
  background: var(--accent-soft);
  color: var(--accent-2);
}

.dash-status {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.dash-status-label {
  color: var(--muted);
  font-size: 11px;
}

.dash-status-select {
  width: auto;
  min-height: 32px;
  padding: 5px 8px;
  font-size: 11.5px;
}

.dash-count {
  white-space: nowrap;
}

.btn-icon {
  width: 32px;
  height: 32px;
  padding: 0;
}

.icon-busy {
  animation: dash-spin 1.1s linear infinite;
}

@keyframes dash-spin {
  to {
    transform: rotate(360deg);
  }
}

.task-card {
  display: flex;
  flex-direction: column;
  min-height: 0;
  overflow: hidden;
  padding: 0;
}

.task-card-bar {
  flex-shrink: 0;
}

.task-card-body {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
}

.task-card-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 7px 12px;
  padding: 8px 12px;
  border-bottom: 1px solid var(--border-soft);
  background: #272729;
  border-radius: 5px 5px 0 0;
}

.select-all {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: var(--muted);
  font-size: 11.5px;
  cursor: pointer;
}

.select-all input {
  width: 14px;
  height: 14px;
  margin: 0;
  accent-color: var(--accent-strong);
}

.selection-note {
  color: var(--accent-2);
  font-size: 11.5px;
}

.selection-note.muted {
  color: var(--muted);
}

.empty-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 8px;
  padding: 44px 20px;
  text-align: center;
}

.empty-icon {
  display: grid;
  place-items: center;
  width: 54px;
  height: 54px;
  border: 1px solid var(--border);
  border-radius: 50%;
  background: var(--panel-2);
  color: var(--accent-2);
}

.empty-state h3 {
  margin: 2px 0 0;
  color: var(--text);
  font-size: 15px;
  font-weight: 600;
}

.empty-state p {
  max-width: 430px;
  margin: 0 0 6px;
  color: var(--muted);
  font-size: 12px;
}

.fold-card {
  padding: 0;
}

.log-card {
  display: flex;
  flex-direction: column;
  min-height: 0;
}

.log-card .card-title-group {
  align-items: flex-start;
  flex-direction: column;
  gap: 3px;
}

.log-card-actions {
  display: flex;
  align-items: center;
  flex-shrink: 0;
  gap: 8px;
}

.log-status-line {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 2px 6px;
  color: var(--muted);
  font-size: 11px;
}

.log-status-sep {
  color: #66666d;
}

.log-status-version {
  font-family: var(--mono);
  font-size: 10.5px;
}

.log-status-err {
  color: var(--err);
}

.log-status-warn {
  color: var(--warn);
}

.fold-head {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
  padding: 11px 14px;
  border: 0;
  background: transparent;
  color: inherit;
  text-align: left;
  cursor: pointer;
}

.fold-head:hover {
  background: #29292c;
}

.fold-title {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  color: #c9c9c9;
  font-size: 12px;
  font-weight: 600;
  letter-spacing: 0.7px;
  text-transform: uppercase;
}

.fold-hint {
  color: var(--muted);
  font-size: 11px;
}

.fold-chevron {
  color: var(--muted);
  transition: transform 0.16s ease;
}

.fold-chevron.open {
  transform: rotate(180deg);
}

.fold-body {
  padding: 0 14px 13px;
}

@media (max-width: 900px) {
  .dash-toolbar {
    align-items: stretch;
  }

  .dash-search {
    max-width: none;
    flex-basis: 100%;
  }

  .segmented {
    flex: 1 1 auto;
  }

  .dash-count {
    margin-left: auto;
  }

  .task-card-bar {
    gap: 7px;
  }
}

@media (max-width: 560px) {
  .dash-toolbar > .spacer {
    display: none;
  }

  .dash-status {
    flex: 1;
  }

  .dash-status-select {
    flex: 1;
    min-width: 0;
  }

  .segmented button {
    flex: 1;
    padding: 5px 7px;
  }

  .dash-count {
    margin-left: auto;
  }

  .dash-toolbar > .btn-icon {
    flex: 0 0 32px;
    margin-left: auto;
  }

  .dash-toolbar > .btn-primary {
    flex: 0 0 auto;
  }

  .task-card-bar > .spacer {
    display: none;
  }
}
</style>
