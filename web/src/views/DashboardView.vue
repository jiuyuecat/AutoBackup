<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import AppIcon from '../components/AppIcon.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import RepairDialog from '../components/RepairDialog.vue'
import TaskList from '../components/TaskList.vue'
import {
  cancelTask as apiCancelTask,
  deleteTask as apiDeleteTask,
  pauseTask as apiPauseTask,
  reorderTasks as apiReorderTasks,
  resumeTask as apiResumeTask,
  runTask as apiRunTask,
} from '../api/client'
import type { TaskRow } from '../api/types'
import { t } from '../i18n'
import {
  messageOf,
  refreshState,
  refreshTasks,
  setBanner,
  useAppStore,
} from '../stores/app'

const store = useAppStore()
const router = useRouter()

const busy = ref(false)
const pendingDelete = ref<TaskRow | null>(null)
const deleteData = ref(false)
const repairTask = ref<{ id: string; name: string } | null>(null)

const rows = computed<TaskRow[]>(() => {
  // 行与顺序只来自任务详情；SSE 快照仅补充实时运行状态。
  const runtimeById = new Map(store.snapshot.tasks.map((task) => [task.id, task]))
  return [...store.tasks]
    .sort((a, b) => a.sort_order - b.sort_order)
    .map((task) => {
      const runtime = runtimeById.get(task.id)
      return {
        id: task.id,
        sort_order: task.sort_order,
        name: task.name,
        type: task.type,
        schedule: task.schedule,
        source: task.source_path,
        target_path: task.target_path,
        next_run: runtime?.next_run ?? task.next_run,
        status: runtime?.status ?? task.status,
        last_run: runtime?.last_run ?? task.last_run,
        last_elapsed: runtime?.last_elapsed ?? task.last_elapsed,
        enabled: task.enabled,
      }
    })
})

/** 任务详情加载完成前不提供排序操作，避免用不完整的顺序写回服务端。 */
const sortable = computed(() => !store.tasksLoading && store.tasks.length > 0)

const activeRows = computed(() => store.snapshot.active)

onMounted(() => {
  if (!store.tasksLoading) void refreshTasks()
})

function nameOf(id: string): string {
  return rows.value.find((row) => row.id === id)?.name ?? id
}

function openNew(): void {
  void router.push('/tasks/new')
}

function openRestorePage(): void {
  void router.push('/restore')
}

function openEdit(id: string): void {
  void router.push({ name: 'task-edit', params: { id } })
}

function openRestore(id: string): void {
  void router.push({ path: '/restore', query: { task: id } })
}

function openRepair(id: string): void {
  repairTask.value = { id, name: nameOf(id) }
}

function openLogs(id: string): void {
  void router.push({ path: '/logs', query: { task: id } })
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
      setBanner('success', t('dashboard.runStarted', { name: nameOf(id) }))
    } catch (err) {
      setBanner('error', t('dashboard.runFailed', { error: messageOf(err) }))
    }
    await Promise.allSettled([refreshState(), refreshTasks()])
  })
}

async function handleCancel(id: string): Promise<void> {
  await withBusy(async () => {
    try {
      await apiCancelTask(id)
      setBanner('warning', t('dashboard.cancelRequested', { name: nameOf(id) }))
    } catch (err) {
      setBanner('error', t('dashboard.cancelFailed', { error: messageOf(err) }))
    }
    await Promise.allSettled([refreshState(), refreshTasks()])
  })
}

async function handlePause(id: string, paused: boolean): Promise<void> {
  const name = nameOf(id)
  await withBusy(async () => {
    try {
      if (paused) {
        await apiResumeTask(id)
        setBanner('success', t('dashboard.resumed', { name }))
      } else {
        await apiPauseTask(id)
        setBanner('warning', t('dashboard.paused', { name }))
      }
    } catch (err) {
      setBanner(
        'error',
        t('dashboard.toggleFailed', {
          action: paused ? t('dashboard.resume') : t('dashboard.pause'),
          error: messageOf(err),
        }),
      )
    }
    await Promise.allSettled([refreshState(), refreshTasks()])
  })
}

async function handleReorder(ids: string[]): Promise<void> {
  await withBusy(async () => {
    try {
      await apiReorderTasks(ids)
      await refreshTasks()
    } catch (err) {
      setBanner('error', t('dashboard.reorderFailed', { error: messageOf(err) }))
    }
  })
}

function requestDelete(row: TaskRow): void {
  deleteData.value = false
  pendingDelete.value = row
}

async function confirmDelete(): Promise<void> {
  const row = pendingDelete.value
  if (row === null) return
  await withBusy(async () => {
    try {
      const result = await apiDeleteTask(row.id, {
        deleteData: deleteData.value,
      })
      pendingDelete.value = null
      if (result.warnings.length > 0) {
        const details = result.warnings.slice(0, 3)
        const extra =
          result.warnings.length > details.length
            ? t('dashboard.warningExtra', {
                total: result.warnings.length,
                shown: details.length,
              })
            : ''
        setBanner(
          'warning',
          t('dashboard.deletedWithWarnings', { name: row.name, extra }),
          details,
        )
      } else {
        setBanner('success', t('dashboard.deleted', { name: row.name }))
      }
    } catch (err) {
      pendingDelete.value = null
      setBanner('error', t('dashboard.deleteFailed', { error: messageOf(err) }))
    }
    await refreshTasks()
  })
}
</script>

<template>
  <div class="dashboard">
    <div class="action-grid">
      <button type="button" class="action-card" @click="openNew">
        <span class="action-icon" aria-hidden="true">
          <AppIcon name="database" :size="24" />
        </span>
        <span class="action-copy">
          <span class="action-title">{{ t('dashboard.backup') }}</span>
          <span class="action-desc">{{ t('dashboard.backupDesc') }}</span>
        </span>
        <span class="action-btn" aria-hidden="true">
          {{ t('dashboard.create') }}
          <AppIcon name="plus" :size="14" />
        </span>
      </button>

      <button type="button" class="action-card" @click="openRestorePage">
        <span class="action-icon" aria-hidden="true">
          <AppIcon name="restore" :size="24" />
        </span>
        <span class="action-copy">
          <span class="action-title">{{ t('dashboard.restore') }}</span>
          <span class="action-desc">{{ t('dashboard.restoreDesc') }}</span>
        </span>
        <span class="action-btn" aria-hidden="true">
          {{ t('dashboard.start') }}
          <AppIcon name="arrow-left" :size="14" class="action-arrow" />
        </span>
      </button>
    </div>

    <div class="backups-head">
      <h2 id="backups-title" class="backups-title">{{ t('dashboard.myBackups') }}</h2>
      <span class="spacer"></span>
      <span class="hint backups-count">{{
        t('dashboard.taskCount', { count: rows.length })
      }}</span>
      <button
        type="button"
        class="btn btn-ghost backups-refresh"
        :disabled="store.tasksLoading"
        :aria-label="t('dashboard.refreshTasks')"
        :title="t('dashboard.refreshTasks')"
        @click="refreshAll"
      >
        <AppIcon name="refresh" :size="15" :class="{ 'icon-busy': store.tasksLoading }" />
      </button>
    </div>

    <section class="backups-list" aria-labelledby="backups-title">
      <div v-if="rows.length === 0 && store.tasksLoading" class="card backups-empty">
        <div class="empty-state">
          <span class="empty-icon"><AppIcon name="loader" :size="26" /></span>
          <h3>{{ t('dashboard.loadingTasks') }}</h3>
        </div>
      </div>

      <div v-else-if="rows.length === 0" class="card backups-empty">
        <div class="empty-state">
          <h3>{{ t('dashboard.emptyTitle') }}</h3>
          <button type="button" class="btn btn-primary empty-create" @click="openNew">
            {{ t('dashboard.emptyCreate') }}
            <AppIcon name="plus" :size="24" />
          </button>
        </div>
      </div>

      <TaskList
        v-else
        :rows="rows"
        :active="activeRows"
        :busy="busy"
        :sortable="sortable"
        @run="handleRun"
        @cancel="handleCancel"
        @pause="handlePause"
        @edit="openEdit"
        @delete="requestDelete"
        @restore="openRestore"
        @repair="openRepair"
        @logs="openLogs"
        @reorder="handleReorder"
      />
    </section>

    <ConfirmDialog
      :open="pendingDelete !== null"
      :title="t('dashboard.deleteTitle')"
      :message="t('dashboard.deleteMessage', { name: pendingDelete?.name ?? '' })"
      :confirm-text="t('common.delete')"
      danger
      :busy="busy"
      @cancel="pendingDelete = null"
      @confirm="confirmDelete"
    >
      <div class="delete-options">
        <label class="check-row">
          <input v-model="deleteData" type="checkbox" />
          <span>{{ t('dashboard.deleteDataLabel') }}</span>
        </label>
      </div>
    </ConfirmDialog>

    <RepairDialog
      :open="repairTask !== null"
      :task-id="repairTask?.id ?? ''"
      @close="repairTask = null"
    />
  </div>
</template>

<style scoped>
.action-grid {
  display: grid;
  flex-shrink: 0;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 14px;
}

.action-card {
  position: relative;
  display: flex;
  align-items: center;
  gap: 16px;
  width: 100%;
  min-width: 0;
  padding: 18px 20px;
  border: 1px solid var(--border-soft);
  border-radius: var(--panel-radius, 12px);
  background: var(--panel);
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
  appearance: none;
  box-shadow: 0 1px 2px rgba(0, 0, 0, 0.18);
  transition:
    background 0.1s linear,
    border-color 0.1s linear,
    box-shadow 0.1s linear;
}

.action-card::after {
  content: "";
  position: absolute;
  inset: 0;
  border-radius: inherit;
  box-shadow: inset 0 0 0 1px transparent;
  pointer-events: none;
  transition: box-shadow 0.1s linear;
}

.action-card:hover {
  border-color: var(--accent);
  background: var(--panel-2);
  box-shadow: 0 4px 16px rgba(0, 0, 0, 0.18);
}

.action-card:hover::after {
  box-shadow: inset 0 0 0 1px var(--accent-soft);
}

.action-card:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: 2px;
}

.action-icon {
  display: grid;
  flex-shrink: 0;
  place-items: center;
  width: 48px;
  height: 48px;
  border-radius: 12px;
  background: #3478f6;
  color: #ffffff;
  box-shadow: 0 2px 8px rgba(52, 120, 246, 0.28);
}

.action-copy {
  display: block;
  flex: 1;
  min-width: 0;
}

.action-title {
  display: block;
  margin: 0;
  color: var(--text);
  font-size: 16px;
  font-weight: 600;
  line-height: 1.3;
}

.action-desc {
  display: block;
  margin: 3px 0 0;
  color: var(--muted);
  font-size: 12.5px;
  line-height: 1.45;
}

.action-btn {
  display: inline-flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  gap: 7px;
  min-height: 36px;
  padding: 0 16px;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: transparent;
  color: var(--text);
  font-size: 13px;
  font-weight: 600;
  white-space: nowrap;
  pointer-events: none;
  transition:
    background 0.15s ease,
    border-color 0.15s ease,
    color 0.15s ease;
}

.action-card:hover .action-btn {
  border-color: var(--accent);
  background: var(--accent-soft);
  color: var(--accent-2);
}

.action-arrow {
  transform: rotate(180deg);
}

.backups-list {
  display: flex;
  flex: 1;
  flex-direction: column;
  gap: 12px;
  min-height: 0;
  overflow-y: auto;
  padding-right: 2px;
}

.backups-head {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  gap: 10px;
  padding: 0 2px;
}

.backups-title {
  margin: 0;
  color: var(--text);
  font-size: 18px;
  font-weight: 600;
}

.backups-count {
  white-space: nowrap;
}

.backups-refresh {
  width: 30px;
  height: 30px;
  padding: 0;
}

.backups-empty {
  display: flex;
  flex: 0 0 auto;
  flex-direction: column;
  min-height: 180px;
  padding: 0;
}

.backups-empty .empty-state {
  flex: 1;
  gap: 18px;
  padding: 24px 20px;
}

.empty-state {
  display: flex;
  flex: 1;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 20px;
  padding: 32px 20px;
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
  margin: 0;
  color: var(--text);
  font-size: 17px;
  font-weight: 600;
}

.empty-create {
  min-height: 54px;
  padding: 0 26px;
  border-radius: 10px;
  gap: 10px;
  font-size: 15px;
  font-weight: 600;
}

.icon-busy {
  animation: dash-spin 1.1s linear infinite;
}

.delete-options {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-top: 14px;
  padding: 10px 12px;
  border: 1px solid var(--border-soft);
  border-radius: 4px;
  background: var(--panel-2);
}

@keyframes dash-spin {
  to {
    transform: rotate(360deg);
  }
}

:global(html[data-theme="light"] .action-card) {
  border-color: var(--border-soft);
  background: var(--panel);
  box-shadow: 0 1px 2px rgba(16, 24, 40, 0.05);
}

:global(html[data-theme="light"] .action-card:hover) {
  border-color: var(--accent);
  background: var(--panel-2);
  box-shadow: 0 4px 14px rgba(16, 24, 40, 0.10);
}

:global(html[data-theme="light"] .action-btn) {
  border-color: #cfd5dd;
  background: #ffffff;
  color: #1f2937;
}

:global(html[data-theme="light"] .action-card:hover .action-btn) {
  border-color: var(--accent);
  background: var(--accent-soft);
  color: var(--accent-2);
}

@media (max-width: 1023px) {
  .action-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}

@media (max-width: 640px) {
  .action-card {
    gap: 12px;
    padding: 14px;
  }

  .action-icon {
    width: 42px;
    height: 42px;
    border-radius: 10px;
  }

  .action-btn {
    padding: 0 13px;
  }

  .backups-head {
    padding: 10px 12px;
  }
}
</style>
