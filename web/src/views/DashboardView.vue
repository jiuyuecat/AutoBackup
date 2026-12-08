<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import {
  cancelTask as apiCancelTask,
  cancelTasks as apiCancelTasks,
  deleteTask as apiDeleteTask,
  runTask as apiRunTask,
  runTasks as apiRunTasks,
} from '../api/client'
import type { BatchResult, TaskRow } from '../api/types'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import LogPanel from '../components/LogPanel.vue'
import ProgressCard from '../components/ProgressCard.vue'
import TaskTable from '../components/TaskTable.vue'
import {
  messageOf,
  refreshState,
  refreshTasks,
  setBanner,
  useAppStore,
} from '../stores/app'

const store = useAppStore()
const router = useRouter()

const selected = ref<string[]>([])
const busy = ref(false)
const pendingDelete = ref<TaskRow | null>(null)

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
        next_run: runtime?.next_run ?? full?.next_run ?? '',
        status: runtime?.status ?? full?.status ?? 'idle',
        last_run: runtime?.last_run ?? full?.last_run ?? '',
        last_elapsed: runtime?.last_elapsed ?? full?.last_elapsed ?? '',
        enabled: full?.enabled ?? true,
      }
    })
})

const recentLogs = computed(() => store.snapshot.logs.slice(-200))
const warnings = computed(() => store.snapshot.warnings)
const active = computed(() => store.snapshot.active)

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
    <ProgressCard :active="active" />

    <section class="card" aria-labelledby="tasks-title">
      <div class="card-h">
        <div class="card-title-group">
          <h2 id="tasks-title">任务</h2>
          <span class="hint">共 {{ rows.length }} 个</span>
          <span v-if="selected.length" class="hint">已选 {{ selected.length }} 个</span>
        </div>
        <div class="toolbar">
          <button
            type="button"
            class="btn btn-sm btn-ghost"
            :disabled="busy || selected.length === 0"
            @click="handleBatchRun"
          >
            批量运行
          </button>
          <button
            type="button"
            class="btn btn-sm btn-ghost"
            :disabled="busy || selected.length === 0"
            @click="handleBatchCancel"
          >
            批量取消
          </button>
          <button type="button" class="btn btn-sm btn-primary" :disabled="busy" @click="openNew">
            新建任务
          </button>
        </div>
      </div>

      <div v-if="store.tasksError" class="inline-banner" role="alert">
        任务列表加载失败：{{ store.tasksError }}
        <button type="button" class="link-btn" @click="refreshTasks">重试</button>
      </div>

      <TaskTable
        v-model:selected="selected"
        :rows="rows"
        :busy="busy"
        @run="handleRun"
        @cancel="handleCancel"
        @edit="openEdit"
        @delete="requestDelete"
      />
    </section>

    <section class="card" aria-labelledby="warnings-title">
      <div class="card-h">
        <h2 id="warnings-title">警告</h2>
        <div class="counts">
          <span class="count count-err">错误 {{ store.snapshot.error_count }}</span>
          <span class="count count-warn">警告 {{ store.snapshot.warning_count }}</span>
        </div>
      </div>
      <ul v-if="warnings.length" class="warning-list">
        <li v-for="(warning, index) in warnings" :key="index">{{ warning }}</li>
      </ul>
      <div v-else class="empty">暂无警告</div>
    </section>

    <section class="card" aria-labelledby="logs-title">
      <div class="card-h">
        <h2 id="logs-title">日志</h2>
        <span class="hint">SSE 实时追加 · 最近 200 条</span>
      </div>
      <LogPanel :entries="recentLogs" :limit="200" empty-text="暂无日志" />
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
