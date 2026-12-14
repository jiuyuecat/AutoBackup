<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import StatusChart from '../components/StatusChart.vue'
import type { IconName } from '../components/icons'
import {
  activeDisplayName,
  activeKeyOf,
  activeKindOf,
  cancelRestore,
  cancelTask,
  fetchSystemStatus,
  pauseRestore,
  pauseTask,
  resumeRestore,
  resumeTask,
} from '../api/client'
import type { ActiveProgress, SystemHistoryPoint, SystemStatus } from '../api/types'
import { locale, t } from '../i18n'
import { useETA } from '../composables/useETA'
import {
  messageOf,
  refreshState,
  setBanner,
  useAppStore,
} from '../stores/app'
import {
  formatBytes,
  formatSpeed,
  phaseLabel,
  progressPercent,
  statusInfo,
  typeLabel,
} from '../utils/format'

const REFRESH_MS = 1000
const DISPLAY_WINDOW_MS = 5 * 60 * 1000
const historyWindowMs = DISPLAY_WINDOW_MS

const store = useAppStore()

interface HistorySample {
  time: number
  machineCpu: number | null
  processCpu: number | null
  processMemory: number | null
  heapAlloc: number | null
  readSpeed: number | null
  writeSpeed: number | null
  networkRx: number | null
  networkTx: number | null
}

interface StatCard {
  key: string
  label: string
  value: number
  icon: IconName
  tone: 'running' | 'idle' | 'warn' | 'err'
}

interface ServerRow {
  label: string
  value: string
  mono?: boolean
}

interface ServerGroup {
  title: string
  rows: ServerRow[]
}

interface ChartPoint {
  time: number
  value: number | null
}

interface ChartSeries {
  label: string
  color: string
  fill?: boolean
  points: ChartPoint[]
}

const status = ref<SystemStatus | null>(null)
const history = ref<HistorySample[]>([])
const loadError = ref('')
/** 单飞：任一卡片操作提交期间禁用所有按钮，避免连点造成重复请求。 */
const busy = ref(false)

let timer: number | undefined
let disposed = false
let inFlight = false
/**
 * 历史回填策略：服务端保留最近 5 分钟采样，但每秒都用响应整体覆盖会让 4 张
 * 图表的 paths computed 每帧全量重算。因此只在首帧与断线重连后用服务端历史
 * 回填，其余时间保留本地增量采样（每秒追加一个点）。
 */
let historyNeedsReset = true

const maxGapMs = REFRESH_MS * 5

const taskNames = computed(() => {
  const names = new Map<string, string>()
  for (const task of store.snapshot.tasks) {
    names.set(task.id, task.name || task.id)
  }
  return names
})

const activeTasks = computed(() => store.snapshot.active)
const queue = computed(() => store.snapshot.tasks)

const currentReadSpeed = computed(() =>
  activeTasks.value.reduce((sum, item) => sum + (Number(item.read_speed) || 0), 0),
)

const currentWriteSpeed = computed(() =>
  activeTasks.value.reduce((sum, item) => sum + (Number(item.write_speed) || 0), 0),
)

const latestSample = computed<HistorySample | null>(() => {
  const list = history.value
  return list.length > 0 ? list[list.length - 1] : null
})

const visibleHistory = computed(() => {
  const list = history.value
  if (list.length === 0) return list
  const start = list[list.length - 1].time - historyWindowMs
  return list.filter((item) => item.time >= start)
})

function averageOf(pick: (sample: HistorySample) => number | null): number {
  const values = visibleHistory.value
    .map(pick)
    .filter((value): value is number => value !== null)
  if (values.length === 0) return 0
  return values.reduce((sum, value) => sum + value, 0) / values.length
}

const averageRead = computed(() => averageOf((sample) => sample.readSpeed))
const averageWrite = computed(() => averageOf((sample) => sample.writeSpeed))

function pointsOf(pick: (sample: HistorySample) => number | null): ChartPoint[] {
  return visibleHistory.value.map((sample) => ({ time: sample.time, value: pick(sample) }))
}

const cpuSeries = computed<ChartSeries[]>(() => [
  {
    label: t('system.systemTotal'),
    color: 'var(--muted)',
    points: pointsOf((sample) => sample.machineCpu),
  },
  {
    label: t('system.process'),
    color: 'var(--accent)',
    fill: true,
    points: pointsOf((sample) => sample.processCpu),
  },
])

const memorySeries = computed<ChartSeries[]>(() => [
  {
    label: t('system.processMemory'),
    color: 'var(--ok)',
    fill: true,
    points: pointsOf((sample) => sample.processMemory),
  },
  {
    label: t('system.goHeap'),
    color: 'var(--muted)',
    points: pointsOf((sample) => sample.heapAlloc),
  },
])

const diskSeries = computed<ChartSeries[]>(() => [
  {
    label: t('system.read'),
    color: 'var(--warn)',
    fill: false,
    points: pointsOf((sample) => sample.readSpeed),
  },
  {
    label: t('system.write'),
    color: 'var(--accent)',
    fill: false,
    points: pointsOf((sample) => sample.writeSpeed),
  },
])

const networkSeries = computed<ChartSeries[]>(() => [
  {
    label: t('system.download'),
    color: 'var(--accent)',
    fill: true,
    points: pointsOf((sample) => sample.networkRx),
  },
  {
    label: t('system.upload'),
    color: 'var(--warn)',
    fill: true,
    points: pointsOf((sample) => sample.networkTx),
  },
])

const stats = computed<StatCard[]>(() => {
  const current = status.value
  return [
    {
      key: 'active',
      label: t('system.statActive'),
      value: current?.active_tasks ?? store.snapshot.active.length,
      icon: 'play',
      tone: 'running',
    },
    {
      key: 'total',
      label: t('system.statTotal'),
      value: current?.tasks_total ?? store.snapshot.tasks.length,
      icon: 'archive',
      tone: 'idle',
    },
    {
      key: 'warnings',
      label: t('common.warning'),
      value: current?.warnings ?? store.snapshot.warning_count,
      icon: 'alert',
      tone: 'warn',
    },
    {
      key: 'errors',
      label: t('common.error'),
      value: current?.errors ?? store.snapshot.error_count,
      icon: 'x-circle',
      tone: 'err',
    },
  ]
})

const serverGroups = computed<ServerGroup[]>(() => {
  const current = status.value
  return [
    {
      title: t('system.program'),
      rows: [
        { label: t('system.version'), value: current?.version || '—' },
        { label: t('system.startedAt'), value: current ? formatStartedAt(current.started_at) : '—' },
        { label: t('system.uptime'), value: current ? formatUptime(current.uptime_seconds) : '—' },
        { label: t('system.dataDir'), value: current?.data_dir || '—', mono: true },
        { label: t('system.listen'), value: current?.listen || '—', mono: true },
        { label: t('system.build'), value: 'Go · Vue 3 · SQLite' },
      ],
    },
    {
      title: t('system.runtime'),
      rows: [
        { label: t('system.goVersion'), value: current?.go_version || '—', mono: true },
        {
          label: t('system.platform'),
          value: current ? `${current.os || '—'} / ${current.arch || '—'}` : '—',
        },
        { label: t('system.cpuCores'), value: current ? String(current.num_cpu) : '—' },
        { label: 'Goroutine', value: current ? String(current.goroutines) : '—' },
        {
          label: t('system.heapMemory'),
          value: current
            ? `${formatBytes(current.heap_alloc)} / ${formatBytes(current.heap_sys)}`
            : '—',
        },
        { label: t('system.sysMemory'), value: current ? formatBytes(current.sys) : '—' },
      ],
    },
  ]
})

function nameOf(taskId: string): string {
  return taskNames.value.get(taskId) ?? (taskId || t('system.unknownTask'))
}

function percentOf(item: ActiveProgress): number {
  return progressPercent(item.bytes_done, item.bytes_total)
}

/** 与主页任务列表共用同一个 ETA 缓存：暂停时统一显示“已暂停”。 */
const etaCache = useETA()

function etaOf(item: ActiveProgress): string {
  return etaCache.etaOf(item)
}

/**
 * ETA 文案：备份/恢复/导出统一展示。缓存按 kind+job_id+task_id 复合键区分，
 * 同一任务的多类作业互不覆盖，因此不再需要对非备份作业显示占位符。
 */
function etaText(item: ActiveProgress): string {
  // etaOf 返回的文案已含“剩余”前缀（如“剩余 3分50秒”），不要再套一层 system.remaining。
  return item.paused ? t('system.paused') : etaOf(item)
}

// 任务结束后清掉共享缓存中的旧值，下次启动从零开始。
// 复合键内部记录原始 task_id，prune 按 task_id 清理，传入全部运行中条目即可。
watch(
  () => activeTasks.value.map((item) => item.task_id),
  (ids) => etaCache.prune(ids),
  { immediate: true },
)

function filesDone(item: ActiveProgress): number {
  return Number(item.files_done) || 0
}

function filesTotal(item: ActiveProgress): number {
  return Number(item.files_total) || 0
}

/** 卡片标题：备份保持任务名，恢复/导出带前缀，避免同任务多作业时混淆。 */
function titleOf(item: ActiveProgress): string {
  return activeDisplayName(activeKindOf(item), nameOf(item.task_id))
}

function isBackup(item: ActiveProgress): boolean {
  return activeKindOf(item) === 'backup'
}

/**
 * 暂停/继续运行中的作业：备份走任务接口（task_id），恢复/导出走作业接口
 * （job_id）。暂停状态以快照 item.paused 为准，操作后刷新快照与系统状态。
 */
async function togglePause(item: ActiveProgress): Promise<void> {
  if (busy.value) return
  const kind = activeKindOf(item)
  if (kind !== 'backup' && item.job_id === '') {
    setBanner('error', t('system.missingJobPause'))
    return
  }
  busy.value = true
  const label = titleOf(item)
  try {
    if (kind === 'backup') {
      if (item.paused) {
        await resumeTask(item.task_id)
      } else {
        await pauseTask(item.task_id)
      }
    } else if (item.paused) {
      await resumeRestore(item.job_id ?? '')
    } else {
      await pauseRestore(item.job_id ?? '')
    }
    setBanner(
      item.paused ? 'success' : 'warning',
      item.paused
        ? t('system.actionResumed', { name: label })
        : t('system.actionPaused', { name: label }),
    )
  } catch (err) {
    setBanner(
      'error',
      item.paused
        ? t('system.resumeFailed', { error: messageOf(err) })
        : t('system.pauseFailed', { error: messageOf(err) }),
    )
  } finally {
    busy.value = false
  }
  await Promise.allSettled([refreshState(), loadStatus()])
}

/** 备份走任务取消接口，恢复/导出走作业取消接口；都用 job_id 唯一定位。 */
async function cancelActive(item: ActiveProgress): Promise<void> {
  if (busy.value) return
  const kind = activeKindOf(item)
  if (kind !== 'backup' && item.job_id === '') {
    setBanner('error', t('system.missingJobStop'))
    return
  }
  busy.value = true
  try {
    if (kind === 'backup') {
      await cancelTask(item.task_id)
    } else {
      await cancelRestore(item.job_id ?? '')
    }
    setBanner('warning', t('system.stopRequested', { name: titleOf(item) }))
  } catch (err) {
    setBanner('error', t('system.stopFailed', { error: messageOf(err) }))
  } finally {
    busy.value = false
  }
  await Promise.allSettled([refreshState(), loadStatus()])
}

function clamp01(value: number): number {
  if (!Number.isFinite(value) || value < 0) return 0
  if (value > 1) return 1
  return value
}

function formatPercent(value: number): string {
  return `${Math.round(clamp01(value) * 100)}%`
}

function formatUptime(seconds: number): string {
  const total = Number.isFinite(seconds) && seconds > 0 ? Math.floor(seconds) : 0
  const days = Math.floor(total / 86400)
  const hours = Math.floor((total % 86400) / 3600)
  const minutes = Math.floor((total % 3600) / 60)
  const rest = total % 60
  const parts: string[] = []
  if (days > 0) parts.push(t('system.uptimeDays', { count: days }))
  if (days > 0 || hours > 0) parts.push(t('system.uptimeHours', { count: hours }))
  if (days > 0 || hours > 0 || minutes > 0) parts.push(t('system.uptimeMinutes', { count: minutes }))
  parts.push(t('system.uptimeSeconds', { count: rest }))
  return parts.join(' ')
}

function formatStartedAt(value: string): string {
  if (value === '') return '—'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleString(locale.value, { hour12: false })
}

function historyPointOf(point: SystemHistoryPoint): HistorySample {
  return {
    time: point.time,
    machineCpu: clamp01(point.cpu_usage),
    processCpu: clamp01(point.process_cpu_usage),
    processMemory: point.process_memory > 0 ? point.process_memory : null,
    heapAlloc: point.heap_alloc > 0 ? point.heap_alloc : null,
    readSpeed: Number.isFinite(point.read_speed) ? point.read_speed : null,
    writeSpeed: Number.isFinite(point.write_speed) ? point.write_speed : null,
    networkRx: Number.isFinite(point.network_rx_speed) ? point.network_rx_speed : null,
    networkTx: Number.isFinite(point.network_tx_speed) ? point.network_tx_speed : null,
  }
}

/**
 * 用当前 /api/system 响应生成一个本地采样点。
 * 磁盘读写速度不在 SystemStatus 里，取 SSE 快照中运行任务的速度合计，
 * 与下方“当前”指标同源。
 */
function localSampleOf(data: SystemStatus): HistorySample {
  return {
    time: Date.now(),
    machineCpu: clamp01(data.cpu_usage),
    processCpu: clamp01(data.process_cpu_usage),
    processMemory: data.process_memory > 0 ? data.process_memory : null,
    heapAlloc: data.heap_alloc > 0 ? data.heap_alloc : null,
    readSpeed: currentReadSpeed.value,
    writeSpeed: currentWriteSpeed.value,
    networkRx: Number.isFinite(data.network_rx_speed) ? data.network_rx_speed : null,
    networkTx: Number.isFinite(data.network_tx_speed) ? data.network_tx_speed : null,
  }
}

/** 保留 5 分钟窗口 + 一点余量，避免数组无限增长。 */
function appendHistory(sample: HistorySample): void {
  const list = history.value
  const last = list.length > 0 ? list[list.length - 1] : null
  // 服务端回填的最后一点与浏览器时钟可能有偏差；保证时间单调递增，
  // 否则同一时刻的样本会被图表当成重复点或被后续逻辑丢弃。
  const time = last !== null ? Math.max(sample.time, last.time + 1) : sample.time
  list.push({ ...sample, time })
  const cutoff = time - historyWindowMs - REFRESH_MS * 10
  let drop = 0
  while (drop < list.length && list[drop].time < cutoff) drop += 1
  if (drop > 0) list.splice(0, drop)
}

async function loadStatus(): Promise<void> {
  if (inFlight) return
  inFlight = true
  try {
    const data = await fetchSystemStatus()
    if (disposed) return
    status.value = data
    loadError.value = ''
    if (historyNeedsReset) {
      // 首帧、重新挂载或断线重连：用服务端完整历史回填，立刻出图。
      history.value = data.history.map(historyPointOf)
      historyNeedsReset = false
    } else {
      // 平时只追加本地采样，不整体覆盖；图表 computed 只随数组增长重算。
      appendHistory(localSampleOf(data))
    }
  } catch (err) {
    if (!disposed) {
      // 保留上一次采样，同时明确提示数据已停止更新；下次成功时重新回填历史。
      loadError.value = messageOf(err)
      historyNeedsReset = true
    }
  } finally {
    inFlight = false
  }
}

// SSE 断线后恢复时服务端历史更完整，标记为需要重新回填；首次 connecting→sse
// 不算重连（挂载时的首帧已经回填过）。
watch(
  () => store.connection,
  (next, prev) => {
    if (next === 'sse' && (prev === 'offline' || prev === 'poll')) historyNeedsReset = true
  },
)

onMounted(() => {
  void loadStatus()
  timer = window.setInterval(() => {
    void loadStatus()
  }, REFRESH_MS)
})

onBeforeUnmount(() => {
  disposed = true
  if (timer !== undefined) {
    window.clearInterval(timer)
    timer = undefined
  }
})
</script>

<template>
  <div class="system-page">
    <section class="sys-stats" :aria-label="t('system.overview')">
      <article
        v-for="stat in stats"
        :key="stat.key"
        class="sys-stat"
        :class="[
          `sys-tone-${stat.tone}`,
          { 'has-alert': stat.value > 0 && (stat.tone === 'warn' || stat.tone === 'err') },
        ]"
      >
        <span class="sys-stat-icon" aria-hidden="true">
          <AppIcon :name="stat.icon" :size="18" />
        </span>
        <span class="sys-stat-copy">
          <span class="sys-stat-value">{{ stat.value }}</span>
          <span class="sys-stat-label">{{ stat.label }}</span>
        </span>
      </article>
    </section>

    <div class="sys-grid">
      <section class="card" aria-labelledby="sys-active-title">
        <div class="card-h">
          <h2 id="sys-active-title">{{ t('system.activeTasksTitle') }}</h2>
          <span class="hint">{{ t('system.activeCount', { count: activeTasks.length }) }}</span>
        </div>
        <div v-if="activeTasks.length === 0" class="empty">{{ t('system.noActiveTasks') }}</div>
        <div v-else class="sys-active-list">
          <article
            v-for="item in activeTasks"
            :key="activeKeyOf(item)"
            class="sys-active"
          >
            <div class="sys-active-head">
              <span class="sys-active-name">{{ titleOf(item) }}</span>
              <div class="sys-active-head-right">
                <span class="sys-active-phase">{{ phaseLabel(item.phase) }}</span>
                <div
                  class="sys-active-actions"
                  role="group"
                  :aria-label="t('system.actionsLabel', { name: titleOf(item) })"
                >
                  <button
                    type="button"
                    class="task-action"
                    :disabled="busy || (!isBackup(item) && item.job_id === '')"
                    :aria-label="`${item.paused ? t('system.resume') : t('system.pause')} ${titleOf(item)}`"
                    :title="item.paused ? t('system.resume') : t('system.pause')"
                    @click.stop="togglePause(item)"
                  >
                    <AppIcon :name="item.paused ? 'play' : 'clock'" :size="13" />
                    <span>{{ item.paused ? t('system.resume') : t('system.pause') }}</span>
                  </button>
                  <button
                    v-if="isBackup(item)"
                    type="button"
                    class="task-action"
                    :disabled="busy"
                    :aria-label="t('system.stopTaskLabel', { name: nameOf(item.task_id) })"
                    :title="t('system.stopTask')"
                    @click.stop="cancelActive(item)"
                  >
                    <AppIcon name="stop" :size="13" />
                    <span>{{ t('system.stopTask') }}</span>
                  </button>
                  <button
                    v-else
                    type="button"
                    class="task-action"
                    :disabled="busy || item.job_id === ''"
                    :aria-label="
                      activeKindOf(item) === 'restore'
                        ? t('system.stopRestoreJob', { name: titleOf(item) })
                        : t('system.stopExportJob', { name: titleOf(item) })
                    "
                    :title="item.job_id === '' ? t('system.missingJobTitle') : t('system.stopTask')"
                    @click.stop="cancelActive(item)"
                  >
                    <AppIcon name="stop" :size="13" />
                    <span>{{ t('system.stopTask') }}</span>
                  </button>
                </div>
              </div>
            </div>
            <div class="sys-active-stats">
              <span>{{ t('system.files') }} {{ filesDone(item) }} / {{ filesTotal(item) }}</span>
              <span>
                {{ formatBytes(item.bytes_done) }} / {{ formatBytes(item.bytes_total) }} ·
                {{ percentOf(item).toFixed(1) }}%
              </span>
            </div>
            <div
              class="sys-progress"
              role="progressbar"
              aria-valuemin="0"
              aria-valuemax="100"
              :aria-valuenow="Math.round(percentOf(item))"
            >
              <div class="sys-progress-fill" :style="{ width: `${percentOf(item)}%` }"></div>
            </div>
            <div class="sys-active-speed">
              {{
                t('system.readWrite', {
                  read: formatSpeed(item.read_speed),
                  write: formatSpeed(item.write_speed),
                })
              }}
              <span class="sys-active-eta">· {{ etaText(item) }}</span>
            </div>
            <div v-if="item.kind !== 'export'" class="sys-active-file">
              {{ t('system.currentFile', { file: item.current_file || '—' }) }}
            </div>
          </article>
        </div>
      </section>

      <section class="card" aria-labelledby="sys-queue-title">
        <div class="card-h">
          <h2 id="sys-queue-title">{{ t('system.queueTitle') }}</h2>
          <span class="hint">{{ t('system.queueCount', { count: queue.length }) }}</span>
        </div>
        <div v-if="queue.length === 0" class="empty">{{ t('system.queueEmpty') }}</div>
        <ul v-else class="sys-queue">
          <li v-for="task in queue" :key="task.id" class="sys-queue-row">
            <span class="sys-queue-main">
              <span class="sys-queue-name">{{ task.name || task.id }}</span>
              <span class="sys-queue-type">{{ typeLabel(task.type) }}</span>
            </span>
            <span class="sys-status" :class="`tone-${statusInfo(task.status).tone}`">
              {{ statusInfo(task.status).label }}
            </span>
            <span class="sys-queue-next">{{
              t('system.nextRun', { time: task.next_run || '—' })
            }}</span>
          </li>
        </ul>
      </section>
    </div>

    <section class="sys-hw-grid" :aria-label="t('system.hardwareUsage')">
      <article class="card sys-hw-card">
        <div class="sys-hw-head">
          <h2><AppIcon name="pulse" :size="15" /> CPU</h2>
          <span class="hint">{{ t('system.cores', { count: status?.num_cpu ?? 0 }) }}</span>
        </div>
        <div class="sys-hw-metrics">
          <span class="sys-metric">
            <span class="sys-dot dot-accent"></span>
            <span>{{ t('system.process') }}</span>
            <strong>{{ formatPercent(status?.process_cpu_usage ?? 0) }}</strong>
          </span>
          <span class="sys-metric">
            <span class="sys-dot dot-muted"></span>
            <span>{{ t('system.systemTotal') }}</span>
            <strong>{{ formatPercent(status?.cpu_usage ?? 0) }}</strong>
          </span>
        </div>
        <StatusChart
          :series="cpuSeries"
          :window-ms="historyWindowMs"
          :max="1"
          :format-value="formatPercent"
          :max-gap-ms="maxGapMs"
        />
      </article>

      <article class="card sys-hw-card">
        <div class="sys-hw-head">
          <h2><AppIcon name="database" :size="15" /> {{ t('system.memory') }}</h2>
          <span class="hint">
            {{
              status && status.memory_total > 0
                ? t('system.installed', { size: formatBytes(status.memory_total) })
                : '—'
            }}
          </span>
        </div>
        <div class="sys-hw-metrics">
          <span class="sys-metric">
            <span class="sys-dot dot-success"></span>
            <span>{{ t('system.processMemory') }}</span>
            <strong>{{ formatBytes(status?.process_memory ?? 0) }}</strong>
          </span>
          <span class="sys-metric">
            <span class="sys-dot dot-muted"></span>
            <span>{{ t('system.available') }}</span>
            <strong>{{ status && status.memory_available > 0 ? formatBytes(status.memory_available) : '—' }}</strong>
          </span>
        </div>
        <StatusChart
          :series="memorySeries"
          :window-ms="historyWindowMs"
          :min-max="64 * 1024 * 1024"
          :format-value="formatBytes"
          :max-gap-ms="maxGapMs"
        />
      </article>

      <article class="card sys-hw-card">
        <div class="sys-hw-head">
          <h2><AppIcon name="server" :size="15" /> {{ t('system.network') }}</h2>
          <span class="hint">{{ t('system.allNics') }}</span>
        </div>
        <div class="sys-hw-metrics">
          <span class="sys-metric">
            <span class="sys-dot dot-accent"></span>
            <span>{{ t('system.download') }}</span>
            <strong>{{ formatSpeed(status?.network_rx_speed ?? 0) }}</strong>
          </span>
          <span class="sys-metric">
            <span class="sys-dot dot-warn"></span>
            <span>{{ t('system.upload') }}</span>
            <strong>{{ formatSpeed(status?.network_tx_speed ?? 0) }}</strong>
          </span>
        </div>
        <StatusChart
          :series="networkSeries"
          :window-ms="historyWindowMs"
          :min-max="1024"
          :format-value="formatSpeed"
          :max-gap-ms="maxGapMs"
        />
      </article>
    </section>

    <div class="sys-server-grid">
      <section class="card sys-server-card" aria-labelledby="sys-server-title">
      <div class="card-h">
        <h2 id="sys-server-title">{{ t('system.serverInfo') }}</h2>
        <span class="hint">{{ t('system.serverInfoHint') }}</span>
      </div>
      <div class="sys-server-groups">
        <section v-for="group in serverGroups" :key="group.title" class="sys-server-group">
          <h3>{{ group.title }}</h3>
          <dl class="sys-server">
            <div v-for="row in group.rows" :key="row.label" class="sys-server-row">
              <dt>{{ row.label }}</dt>
              <dd :class="{ mono: row.mono }">{{ row.value }}</dd>
            </div>
          </dl>
        </section>
      </div>
    </section>

      <article class="card sys-hw-card sys-read-card">
        <div class="sys-hw-head">
          <h2><AppIcon name="pulse" :size="15" /> {{ t('system.diskSpeed') }}</h2>
          <span class="hint">{{ t('system.currentBackupTasks') }}</span>
        </div>
        <div class="sys-hw-metrics">
          <span class="sys-metric">
            <span class="sys-dot dot-warn"></span>
            <span>{{ t('system.read') }}</span>
            <strong>
              {{
                t('system.currentAverage', {
                  current: formatSpeed(latestSample?.readSpeed ?? currentReadSpeed),
                  average: formatSpeed(averageRead),
                })
              }}
            </strong>
          </span>
          <span class="sys-metric">
            <span class="sys-dot dot-accent"></span>
            <span>{{ t('system.write') }}</span>
            <strong>
              {{
                t('system.currentAverage', {
                  current: formatSpeed(latestSample?.writeSpeed ?? currentWriteSpeed),
                  average: formatSpeed(averageWrite),
                })
              }}
            </strong>
          </span>
        </div>
        <StatusChart
          :series="diskSeries"
          :window-ms="historyWindowMs"
          :min-max="1024"
          :format-value="formatSpeed"
          :max-gap-ms="maxGapMs"
        />
      </article>
    </div>
  </div>
</template>

<style scoped>
.system-page {
  display: flex;
  flex-direction: column;
  gap: 14px;
  width: 100%;
}

.sys-stats {
  display: grid;
  order: 1;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 12px;
}

.sys-stat {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
  padding: 13px 15px;
  border: 1px solid var(--border-soft);
  border-radius: 5px;
  background: var(--panel);
}

.sys-stat-icon {
  display: grid;
  place-items: center;
  flex-shrink: 0;
  width: 38px;
  height: 38px;
  border: 1px solid var(--border);
  border-radius: 5px;
  background: var(--panel-2);
  color: var(--accent-2);
}

.sys-stat-copy {
  display: flex;
  flex-direction: column;
  min-width: 0;
}

.sys-stat-value {
  color: var(--text);
  font-size: 22px;
  font-weight: 600;
  line-height: 1.15;
}

.sys-stat-label {
  color: var(--muted);
  font-size: 11px;
}

.sys-stat.sys-tone-running .sys-stat-icon {
  color: var(--running);
}

.sys-stat.sys-tone-idle .sys-stat-icon {
  color: var(--muted);
}

.sys-stat.sys-tone-warn .sys-stat-icon {
  color: var(--warn);
}

.sys-stat.sys-tone-err .sys-stat-icon {
  color: var(--err);
}

.sys-stat.sys-tone-warn.has-alert .sys-stat-value {
  color: var(--warn);
}

.sys-stat.sys-tone-err.has-alert .sys-stat-value {
  color: var(--err);
}

.sys-grid {
  display: grid;
  order: 4;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 14px;
}

.sys-grid > section {
  display: flex;
  flex-direction: column;
}

.sys-grid > section:first-child {
  order: 2;
}

.sys-grid > section:last-child {
  order: 1;
}

.sys-active-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.sys-active {
  padding: 10px 12px;
  border: 1px solid var(--border-soft);
  border-radius: 4px;
  background: var(--panel-2);
}

.sys-active-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 10px;
  margin-bottom: 6px;
}

.sys-active-name {
  min-width: 0;
  color: var(--accent-2);
  font-size: 12.5px;
  font-weight: 600;
  overflow-wrap: anywhere;
}

.sys-active-phase {
  flex-shrink: 0;
  color: var(--running);
  font-size: 11px;
}

.sys-active-stats {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 2px 12px;
  margin-bottom: 6px;
  color: var(--muted);
  font-size: 11px;
}

.sys-progress {
  width: 100%;
  height: 7px;
  overflow: hidden;
  border: 1px solid var(--border);
  border-radius: 3px;
  background: var(--panel-3);
}

.sys-progress-fill {
  height: 100%;
  background: linear-gradient(90deg, var(--accent-strong), var(--accent));
  transition: width 0.4s ease-out;
}

.sys-active-speed {
  margin-top: 5px;
  color: var(--ok);
  font-size: 10.5px;
}

.sys-active-eta {
  color: var(--accent-2);
  font-weight: 600;
}

.sys-active-file {
  margin-top: 3px;
  color: var(--muted);
  font-size: 10.5px;
  word-break: break-all;
}

/* 操作按钮沿用任务列表的视觉语言（TaskList 的 .task-action），
   因 scoped 样式不能跨组件复用，这里按同一 token 重新声明。 */
.sys-active-head-right {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: flex-end;
  gap: 10px;
  min-width: 0;
}

.sys-active-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px;
}

.task-action {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  min-height: 26px;
  padding: 4px 8px;
  border: 0;
  border-radius: 5px;
  background: transparent;
  color: var(--accent);
  font-size: 12px;
  white-space: nowrap;
  cursor: pointer;
  transition:
    background 0.15s ease,
    color 0.15s ease,
    transform 0.12s ease;
}

.task-action:active:not(:disabled) {
  transform: scale(0.96);
}

.task-action:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: -2px;
}

.task-action:hover:not(:disabled) {
  background: var(--accent-soft);
  color: var(--accent-2);
}

.task-action:disabled {
  color: #67676e;
  cursor: not-allowed;
}

.sys-queue {
  display: flex;
  flex-direction: column;
  margin: 0;
  padding: 0;
  list-style: none;
}

.sys-queue-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  gap: 3px 10px;
  padding: 8px 0;
  border-bottom: 1px solid var(--border-soft);
}

.sys-queue-row:first-child {
  padding-top: 0;
}

.sys-queue-row:last-child {
  padding-bottom: 0;
  border-bottom: 0;
}

.sys-queue-main {
  display: flex;
  align-items: baseline;
  gap: 8px;
  min-width: 0;
}

.sys-queue-name {
  min-width: 0;
  overflow: hidden;
  color: var(--text);
  font-size: 12px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.sys-queue-type {
  flex-shrink: 0;
  color: var(--muted);
  font-size: 10.5px;
}

.sys-queue-next {
  grid-column: 1 / -1;
  color: var(--muted);
  font-size: 10.5px;
}

.sys-status {
  align-self: start;
  padding: 1px 7px;
  border: 1px solid var(--border);
  border-radius: 3px;
  color: var(--muted);
  font-size: 10.5px;
  white-space: nowrap;
}

.sys-status.tone-ok {
  color: var(--ok);
}

.sys-status.tone-warn {
  color: var(--warn);
}

.sys-status.tone-err {
  color: var(--err);
}

.sys-status.tone-running {
  color: var(--running);
}

.sys-status.tone-idle {
  color: var(--idle);
}

.sys-hw-grid {
  display: grid;
  order: 2;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 14px;
}

.sys-hw-card {
  display: flex;
  flex-direction: column;
  gap: 10px;
  min-width: 0;
  min-height: 250px;
}

.sys-hw-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}

.sys-hw-head h2 {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  margin: 0;
  color: var(--text);
  font-size: 13px;
  font-weight: 600;
}

.sys-hw-head .hint {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.sys-hw-metrics {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 18px;
}

.sys-metric {
  display: inline-flex;
  align-items: baseline;
  gap: 6px;
  color: var(--muted);
  font-size: 11px;
}

.sys-metric strong {
  color: var(--text);
  font-size: 12.5px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}

.sys-dot {
  display: inline-block;
  width: 7px;
  height: 7px;
  border-radius: 50%;
}

.dot-accent {
  background: var(--accent);
}

.dot-muted {
  background: var(--muted);
}

.dot-success {
  background: var(--ok);
}

.dot-warn {
  background: var(--warn);
}

.sys-server-grid {
  display: grid;
  order: 3;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 14px;
  /* 沿用 V1.12 队列/运行中任务的等高修法：拉伸两卡，避免磁盘速度指标变长后底部错位。 */
  align-items: stretch;
}

.sys-server-card {
  grid-column: span 2;
}

.sys-read-card {
  grid-column: span 1;
}

.sys-server-groups {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px 32px;
}

.sys-server-group {
  min-width: 0;
}

.sys-server-group h3 {
  margin: 0 0 6px;
  color: var(--muted);
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.4px;
}

.sys-server {
  display: flex;
  flex-direction: column;
  margin: 0;
}

.sys-server-row {
  display: grid;
  grid-template-columns: 104px minmax(0, 1fr);
  gap: 10px;
  padding: 6px 0;
  border-bottom: 1px solid var(--border-soft);
}

.sys-server-row:first-child {
  padding-top: 0;
}

.sys-server-row:last-child {
  padding-bottom: 0;
  border-bottom: 0;
}

.sys-server-row dt {
  color: var(--muted);
  font-size: 11px;
}

.sys-server-row dd {
  margin: 0;
  color: var(--text);
  font-size: 11.5px;
  word-break: break-word;
}

.sys-server-row dd.mono {
  font-family: var(--mono);
  font-size: 10.5px;
}

@media (max-width: 1100px) {
  .sys-hw-grid {
    grid-template-columns: minmax(0, 1fr);
  }

  .sys-server-grid {
    grid-template-columns: minmax(0, 1fr);
  }

  .sys-server-card,
  .sys-read-card {
    grid-column: auto;
  }

  .sys-server-groups {
    grid-template-columns: minmax(0, 1fr);
  }
}

@media (max-width: 900px) {
  .sys-stats {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .sys-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}

@media (max-width: 560px) {
  .sys-stats {
    grid-template-columns: minmax(0, 1fr);
  }

  .sys-server-row {
    grid-template-columns: minmax(0, 1fr);
    gap: 1px;
  }
}
</style>
