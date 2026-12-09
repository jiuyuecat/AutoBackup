<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import type { IconName } from '../components/icons'
import { fetchSystemStatus } from '../api/client'
import type { ActiveProgress, SystemStatus } from '../api/types'
import { messageOf, useAppStore } from '../stores/app'
import {
  formatBytes,
  formatSpeed,
  phaseLabel,
  progressPercent,
  statusInfo,
  typeLabel,
} from '../utils/format'

const REFRESH_MS = 3000
const LOG_LIMIT = 12

const store = useAppStore()

const status = ref<SystemStatus | null>(null)
const loading = ref(true)
const loadError = ref('')

let timer: number | undefined
let disposed = false
let inFlight = false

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

const taskNames = computed(() => {
  const names = new Map<string, string>()
  for (const task of store.snapshot.tasks) {
    names.set(task.id, task.name || task.id)
  }
  return names
})

const activeTasks = computed(() => store.snapshot.active)
const queue = computed(() => store.snapshot.tasks)
const latestLogs = computed(() => store.snapshot.logs.slice(-LOG_LIMIT))

const stats = computed<StatCard[]>(() => {
  const current = status.value
  return [
    {
      key: 'active',
      label: '运行中任务',
      value: current?.active_tasks ?? store.snapshot.active.length,
      icon: 'play',
      tone: 'running',
    },
    {
      key: 'total',
      label: '任务总数',
      value: current?.tasks_total ?? store.snapshot.tasks.length,
      icon: 'archive',
      tone: 'idle',
    },
    {
      key: 'warnings',
      label: '警告',
      value: current?.warnings ?? store.snapshot.warning_count,
      icon: 'alert',
      tone: 'warn',
    },
    {
      key: 'errors',
      label: '错误',
      value: current?.errors ?? store.snapshot.error_count,
      icon: 'x-circle',
      tone: 'err',
    },
  ]
})

const serverRows = computed<ServerRow[]>(() => {
  const current = status.value
  return [
    { label: '版本', value: current?.version || '—' },
    {
      label: '启动时间',
      value: current ? formatStartedAt(current.started_at) : '—',
    },
    {
      label: '运行时长',
      value: current ? formatUptime(current.uptime_seconds) : '—',
    },
    { label: '数据目录', value: current?.data_dir || '—', mono: true },
    { label: '监听地址', value: current?.listen || '—', mono: true },
    { label: 'Go 版本', value: current?.go_version || '—', mono: true },
    {
      label: '平台',
      value: current ? `${current.os || '—'} / ${current.arch || '—'}` : '—',
    },
    {
      label: 'CPU 核心数',
      value: current ? String(current.num_cpu) : '—',
    },
    {
      label: 'Goroutine',
      value: current ? String(current.goroutines) : '—',
    },
    {
      label: '堆内存',
      value: current
        ? `${formatBytes(current.heap_alloc)} / ${formatBytes(current.heap_sys)}`
        : '—',
    },
    {
      label: '系统内存',
      value: current ? formatBytes(current.sys) : '—',
    },
  ]
})

function nameOf(taskId: string): string {
  return taskNames.value.get(taskId) ?? (taskId || '未知任务')
}

function percentOf(item: ActiveProgress): number {
  return progressPercent(item.bytes_done, item.bytes_total)
}

function filesDone(item: ActiveProgress): number {
  return Number(item.files_done) || 0
}

function filesTotal(item: ActiveProgress): number {
  return Number(item.files_total) || 0
}

/** 日志级别归一化，未知级别按 info 着色。 */
function levelKey(level: string | null | undefined): string {
  const key = String(level ?? 'info').toLowerCase()
  if (key === 'warning') return 'warn'
  if (key === 'fatal' || key === 'critical') return 'error'
  if (['trace', 'debug', 'info', 'warn', 'error'].includes(key)) return key
  return 'info'
}

function formatUptime(seconds: number): string {
  const total = Number.isFinite(seconds) && seconds > 0 ? Math.floor(seconds) : 0
  const days = Math.floor(total / 86400)
  const hours = Math.floor((total % 86400) / 3600)
  const minutes = Math.floor((total % 3600) / 60)
  const rest = total % 60
  const parts: string[] = []
  if (days > 0) parts.push(`${days} 天`)
  if (days > 0 || hours > 0) parts.push(`${hours} 小时`)
  if (days > 0 || hours > 0 || minutes > 0) parts.push(`${minutes} 分`)
  parts.push(`${rest} 秒`)
  return parts.join(' ')
}

function formatStartedAt(value: string): string {
  if (value === '') return '—'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleString('zh-CN', { hour12: false })
}

async function loadStatus(): Promise<void> {
  if (inFlight) return
  inFlight = true
  try {
    const data = await fetchSystemStatus()
    if (disposed) return
    status.value = data
    loadError.value = ''
  } catch (err) {
    if (disposed) return
    loadError.value = messageOf(err)
  } finally {
    inFlight = false
    if (!disposed) loading.value = false
  }
}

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
    <section class="page-head">
      <div>
        <h1 class="page-title">系统概览</h1>
        <p class="sys-sub">服务器运行状态、任务队列与最近日志，每 3 秒自动刷新。</p>
      </div>
      <span class="hint">数据来自 /api/system 与实时推送</span>
    </section>

    <div v-if="loading && status === null" class="card sys-loading" role="status">
      <AppIcon name="loader" :size="15" />
      <span>正在读取系统状态…</span>
    </div>

    <div v-if="loadError !== ''" class="sys-alert" role="alert">
      <AppIcon name="alert" :size="15" />
      <span>无法读取系统状态：{{ loadError }}（页面继续显示实时推送数据）</span>
    </div>

    <section class="sys-stats" aria-label="系统状态概览">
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
          <h2 id="sys-active-title">运行中的任务</h2>
          <span class="hint">{{ activeTasks.length }} 个任务执行中</span>
        </div>
        <div v-if="activeTasks.length === 0" class="empty">当前没有运行中的任务</div>
        <div v-else class="sys-active-list">
          <article v-for="item in activeTasks" :key="item.task_id" class="sys-active">
            <div class="sys-active-head">
              <span class="sys-active-name">{{ nameOf(item.task_id) }}</span>
              <span class="sys-active-phase">{{ phaseLabel(item.phase) }}</span>
            </div>
            <div class="sys-active-stats">
              <span>文件 {{ filesDone(item) }} / {{ filesTotal(item) }}</span>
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
              读 {{ formatSpeed(item.read_speed) }} · 写 {{ formatSpeed(item.write_speed) }}
            </div>
            <div class="sys-active-file">当前文件：{{ item.current_file || '—' }}</div>
          </article>
        </div>
      </section>

      <section class="card" aria-labelledby="sys-queue-title">
        <div class="card-h">
          <h2 id="sys-queue-title">任务队列</h2>
          <span class="hint">{{ queue.length }} 个任务</span>
        </div>
        <div v-if="queue.length === 0" class="empty">任务队列为空</div>
        <ul v-else class="sys-queue">
          <li v-for="task in queue" :key="task.id" class="sys-queue-row">
            <span class="sys-queue-main">
              <span class="sys-queue-name">{{ task.name || task.id }}</span>
              <span class="sys-queue-type">{{ typeLabel(task.type) }}</span>
            </span>
            <span class="sys-status" :class="`tone-${statusInfo(task.status).tone}`">
              {{ statusInfo(task.status).label }}
            </span>
            <span class="sys-queue-next">下次运行：{{ task.next_run || '—' }}</span>
          </li>
        </ul>
      </section>

      <section class="card" aria-labelledby="sys-server-title">
        <div class="card-h">
          <h2 id="sys-server-title">服务器</h2>
          <span class="hint">运行时信息</span>
        </div>
        <dl class="sys-server">
          <div v-for="row in serverRows" :key="row.label" class="sys-server-row">
            <dt>{{ row.label }}</dt>
            <dd :class="{ mono: row.mono }">{{ row.value }}</dd>
          </div>
        </dl>
      </section>

      <section class="card sys-logs-card" aria-labelledby="sys-logs-title">
        <div class="card-h">
          <h2 id="sys-logs-title">最新日志</h2>
          <span class="hint">最近 {{ latestLogs.length }} 条</span>
        </div>
        <div v-if="latestLogs.length === 0" class="empty">暂无日志</div>
        <ul v-else class="sys-log-list">
          <li
            v-for="(entry, index) in latestLogs"
            :key="index"
            class="sys-log-line"
            :class="`lvl-${levelKey(entry.level)}`"
          >
            <span class="sys-log-time">{{ entry.time }}</span>
            <span class="sys-log-level" :class="`lvl-${levelKey(entry.level)}`">
              {{ String(entry.level || 'info').toUpperCase() }}
            </span>
            <span class="sys-log-msg">{{ entry.msg }}</span>
          </li>
        </ul>
      </section>
    </div>
  </div>
</template>

<style scoped>
.system-page {
  display: flex;
  flex-direction: column;
  gap: 14px;
  width: 100%;
  max-width: 1120px;
  margin: 0 auto;
}

.sys-sub {
  margin: 0;
  color: var(--muted);
  font-size: 12px;
}

.sys-loading {
  display: flex;
  align-items: center;
  gap: 8px;
  color: var(--muted);
  font-size: 12px;
}

.sys-alert {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  padding: 9px 12px;
  border: 1px solid var(--warn);
  border-radius: 4px;
  background: var(--panel-2);
  color: var(--warn);
  font-size: 12px;
}

.sys-stats {
  display: grid;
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
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 14px;
  align-items: start;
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

.sys-active-file {
  margin-top: 3px;
  color: var(--muted);
  font-size: 10.5px;
  word-break: break-all;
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

.sys-server {
  display: flex;
  flex-direction: column;
  margin: 0;
}

.sys-server-row {
  display: grid;
  grid-template-columns: 92px minmax(0, 1fr);
  gap: 10px;
  padding: 7px 0;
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

.sys-logs-card {
  grid-column: 1 / -1;
}

.sys-log-list {
  display: flex;
  flex-direction: column;
  gap: 3px;
  margin: 0;
  padding: 0;
  list-style: none;
}

.sys-log-line {
  display: grid;
  grid-template-columns: 64px 52px minmax(0, 1fr);
  gap: 8px;
  padding: 3px 6px;
  border-left: 2px solid transparent;
  font-family: var(--mono);
  font-size: 11px;
  line-height: 1.5;
}

.sys-log-line.lvl-warn {
  border-left-color: var(--warn);
}

.sys-log-line.lvl-error {
  border-left-color: var(--err);
}

.sys-log-time {
  color: var(--muted);
  white-space: nowrap;
}

.sys-log-level {
  font-size: 10px;
  font-weight: 600;
}

.sys-log-level.lvl-info {
  color: var(--accent-2);
}

.sys-log-level.lvl-warn {
  color: var(--warn);
}

.sys-log-level.lvl-error {
  color: var(--err);
}

.sys-log-level.lvl-debug,
.sys-log-level.lvl-trace {
  color: var(--idle);
}

.sys-log-msg {
  min-width: 0;
  color: var(--text);
  word-break: break-word;
}

.sys-log-line.lvl-warn .sys-log-msg {
  color: var(--warn);
}

.sys-log-line.lvl-error .sys-log-msg {
  color: var(--err);
}

.sys-log-line.lvl-debug .sys-log-msg,
.sys-log-line.lvl-trace .sys-log-msg {
  color: var(--muted);
}

@media (max-width: 900px) {
  .sys-stats {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .sys-grid {
    grid-template-columns: minmax(0, 1fr);
  }

  .sys-logs-card {
    grid-column: auto;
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

  .sys-log-line {
    grid-template-columns: 54px 46px minmax(0, 1fr);
    gap: 6px;
  }
}
</style>
