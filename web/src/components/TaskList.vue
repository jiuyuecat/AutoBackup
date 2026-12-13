<script setup lang="ts">
import { ref, watch } from 'vue'
import type { ActiveProgress, TaskRow } from '../api/types'
import AppIcon from './AppIcon.vue'
import type { IconName } from './icons'
import { t } from '../i18n'
import { useETA } from '../composables/useETA'
import {
  formatBytes,
  formatSpeed,
  isActiveStatus,
  phaseLabel,
  progressPercent,
  statusInfo,
  typeLabel,
} from '../utils/format'

const props = withDefaults(
  defineProps<{
    rows: TaskRow[]
    active: ActiveProgress[]
    busy?: boolean
    /** 任务详情加载完成后才允许排序。 */
    sortable?: boolean
  }>(),
  { busy: false, sortable: false },
)

const emit = defineEmits<{
  (e: 'run', id: string): void
  (e: 'cancel', id: string): void
  (e: 'pause', id: string, paused: boolean): void
  (e: 'edit', id: string): void
  (e: 'delete', row: TaskRow): void
  (e: 'restore', id: string): void
  (e: 'repair', id: string): void
  (e: 'logs', id: string): void
  (e: 'reorder', ids: string[]): void
}>()

const expandedIds = ref<string[]>([])
const dragId = ref<string | null>(null)
const dragOverId = ref<string | null>(null)

function isExpanded(id: string): boolean {
  return expandedIds.value.includes(id)
}

function toggle(id: string): void {
  expandedIds.value = isExpanded(id)
    ? expandedIds.value.filter((item) => item !== id)
    : [...expandedIds.value, id]
}

function canCancel(row: TaskRow): boolean {
  return isActiveStatus(row.status)
}

/** 任务是否处于暂停状态（来自 SSE 快照的 Active 条目；排队中也可能暂停）。 */
function pausedOf(row: TaskRow): boolean {
  return activeOf(row.id)?.paused === true
}

/** 暂停中的任务状态文案覆盖为“已暂停”，色调为 warn。 */
function displayedStatus(row: TaskRow): { label: string; tone: string } {
  if (pausedOf(row)) return { label: t('common.paused'), tone: 'warn' }
  const info = statusInfo(row.status)
  return { label: info.label, tone: info.tone }
}

function statusIcon(row: TaskRow): IconName {
  if (!row.enabled) return 'archive'
  switch (displayedStatus(row).tone) {
    case 'ok':
      return 'check-circle'
    case 'err':
      return 'x-circle'
    case 'warn':
      return 'clock'
    case 'running':
      return 'loader'
    default:
      return 'database'
  }
}

function statusTone(row: TaskRow): string {
  return row.enabled ? `tone-${displayedStatus(row).tone}` : 'tone-idle'
}

function activeOf(id: string): ActiveProgress | undefined {
  return props.active.find((item) => item.task_id === id)
}

function percentOf(id: string): number {
  const item = activeOf(id)
  return item === undefined ? 0 : progressPercent(item.bytes_done, item.bytes_total)
}

/**
 * ETA 用“累积平均速率”计算（见 estimateETA）：done/elapsed 本身已稳定，
 * 不再需要 EMA 二次平滑。缓存与暂停冻结由 useETA 统一实现，系统状态页共用
 * 同一份状态，避免两页对同一任务给出不同文案。
 */
const etaCache = useETA()

function etaOf(id: string): string {
  const item = activeOf(id)
  if (item === undefined) return t('common.calculating')
  return etaCache.etaOf(item)
}

/** 任务不再运行时清掉状态，确保下次启动不沿用旧值。 */
watch(
  () => props.active.map((item) => item.task_id),
  (ids) => etaCache.prune(ids),
  { immediate: true },
)

function orderedIDs(): string[] {
  return props.rows.map((row) => row.id)
}

function canSort(): boolean {
  return props.sortable && !props.busy
}

function onDragStart(event: DragEvent, id: string): void {
  if (!canSort()) {
    event.preventDefault()
    return
  }
  dragId.value = id
  if (event.dataTransfer !== null) {
    event.dataTransfer.effectAllowed = 'move'
    event.dataTransfer.setData('text/plain', id)
  }
}

function onDragOver(event: DragEvent, id: string): void {
  if (!canSort() || dragId.value === null || dragId.value === id) return
  event.preventDefault()
  if (event.dataTransfer !== null) event.dataTransfer.dropEffect = 'move'
  dragOverId.value = id
}

function onDragLeave(id: string): void {
  if (dragOverId.value === id) dragOverId.value = null
}

function onDragEnd(): void {
  dragId.value = null
  dragOverId.value = null
}

function onDrop(event: DragEvent, targetId: string): void {
  event.preventDefault()
  if (!canSort()) return
  const source = dragId.value ?? event.dataTransfer?.getData('text/plain') ?? ''
  onDragEnd()
  if (source === '' || source === targetId) return
  const ids = orderedIDs()
  const from = ids.indexOf(source)
  const to = ids.indexOf(targetId)
  if (from < 0 || to < 0) return
  const [moved] = ids.splice(from, 1)
  ids.splice(to, 0, moved)
  emit('reorder', ids)
}

/** 上移/下移既服务触屏，也服务键盘方向键（HTML5 drag 在触屏不可用）。 */
function move(id: string, delta: number): void {
  if (!canSort()) return
  const ids = orderedIDs()
  const from = ids.indexOf(id)
  const to = from + delta
  if (from < 0 || to < 0 || to >= ids.length) return
  const target = ids[to]
  ids[to] = ids[from]
  ids[from] = target
  emit('reorder', ids)
}
</script>

<template>
  <div class="tasklist">
    <article
      v-for="row in rows"
      :key="row.id"
      class="task-item"
      :class="{
        open: isExpanded(row.id),
        disabled: !row.enabled,
        dragging: dragId === row.id,
        'drag-over': dragOverId === row.id,
      }"
      @dragover="onDragOver($event, row.id)"
      @dragleave="onDragLeave(row.id)"
      @drop="onDrop($event, row.id)"
    >
      <div class="task-head">
        <div class="task-sort" role="group" :aria-label="t('common.adjustOrder', { name: row.name })">
          <button
            type="button"
            class="task-drag-handle"
            :draggable="sortable && !busy"
            :disabled="!sortable || busy"
            :aria-label="t('common.dragSort', { name: row.name })"
            :title="t('common.dragSortHint')"
            @dragstart="onDragStart($event, row.id)"
            @dragend="onDragEnd"
            @keydown.up.prevent="move(row.id, -1)"
            @keydown.down.prevent="move(row.id, 1)"
          >
            <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true" focusable="false">
              <circle cx="5" cy="3" r="1.25" />
              <circle cx="11" cy="3" r="1.25" />
              <circle cx="5" cy="8" r="1.25" />
              <circle cx="11" cy="8" r="1.25" />
              <circle cx="5" cy="13" r="1.25" />
              <circle cx="11" cy="13" r="1.25" />
            </svg>
          </button>
        </div>

        <button
          type="button"
          class="task-toggle"
          :aria-expanded="isExpanded(row.id)"
          :aria-controls="`task-panel-${row.id}`"
          @click="toggle(row.id)"
        >
          <span class="task-status-icon" :class="statusTone(row)">
            <AppIcon :name="statusIcon(row)" :size="17" />
          </span>

          <span class="task-main">
            <span class="task-title-line">
              <span class="task-title">{{ row.name }}</span>
              <span class="task-id-chip">{{ row.id }}</span>
              <span class="type-pill" :class="`type-${row.type}`">{{ typeLabel(row.type) }}</span>
              <span class="status-pill" :class="`tone-${displayedStatus(row).tone}`">
                <span class="status-dot"></span>{{ displayedStatus(row).label }}
              </span>
              <span v-if="!row.enabled" class="tag tag-muted task-disabled-tag">{{ t('common.disabled') }}</span>
            </span>
            <span class="task-meta-line">
              <span class="task-meta-item" :title="row.schedule">
                <AppIcon name="calendar" :size="13" />
                {{ row.schedule || t('common.noSchedule') }}
              </span>
              <span class="task-meta-item" :title="row.next_run">
                <AppIcon name="clock" :size="13" />
                {{ t('common.next') }} {{ row.next_run || '—' }}
              </span>
              <span class="task-meta-item task-meta-last">
                {{ t('common.last') }} {{ row.last_run || t('common.neverRun') }}
              </span>
            </span>
          </span>
        </button>

        <div class="task-actions">
          <div class="task-actions-group" role="group" :aria-label="t('common.taskActions', { name: row.name })">
            <button
              v-if="canCancel(row)"
              type="button"
              class="task-action"
              :disabled="busy"
              :aria-label="pausedOf(row) ? t('common.resumeTask', { name: row.name }) : t('common.pauseTask', { name: row.name })"
              :title="pausedOf(row) ? t('common.resume') : t('common.pause')"
              @click.stop="emit('pause', row.id, pausedOf(row))"
            >
              <AppIcon :name="pausedOf(row) ? 'play' : 'clock'" :size="13" />
              <span>{{ pausedOf(row) ? t('common.resume') : t('common.pause') }}</span>
            </button>
            <button
              v-if="canCancel(row)"
              type="button"
              class="task-action"
              :disabled="busy"
              :aria-label="t('common.cancelRunTask', { name: row.name })"
              :title="t('common.cancelRun')"
              @click.stop="emit('cancel', row.id)"
            >
              <AppIcon name="stop" :size="13" />
              <span>{{ t('common.cancelRun') }}</span>
            </button>
            <button
              v-else
              type="button"
              class="task-action"
              :disabled="busy"
              :aria-label="t('common.runTask', { name: row.name })"
              :title="t('common.run')"
              @click="emit('run', row.id)"
            >
              <AppIcon name="play" :size="13" />
              <span>{{ t('common.run') }}</span>
            </button>
            <button
              type="button"
              class="task-action"
              :disabled="busy"
              :aria-label="t('common.restoreTaskFiles', { name: row.name })"
              :title="t('common.restoreFiles')"
              @click="emit('restore', row.id)"
            >
              <AppIcon name="restore" :size="13" />
              <span>{{ t('common.restoreFiles') }}</span>
            </button>
            <button
              type="button"
              class="task-action"
              :disabled="busy"
              :aria-label="t('common.editTaskNamed', { name: row.name })"
              :title="t('common.editTask')"
              @click="emit('edit', row.id)"
            >
              <AppIcon name="edit" :size="13" />
              <span>{{ t('common.editTask') }}</span>
            </button>
            <button
              type="button"
              class="task-action"
              :aria-label="t('common.viewLogsNamed', { name: row.name })"
              :title="t('common.viewLogs')"
              @click="emit('logs', row.id)"
            >
              <AppIcon name="logs" :size="13" />
              <span>{{ t('common.viewLogs') }}</span>
            </button>
            <button
              v-if="row.type === 'incremental'"
              type="button"
              class="task-action"
              :disabled="busy || isActiveStatus(row.status)"
              :aria-label="t('common.verifyRepairNamed', { name: row.name })"
              :title="isActiveStatus(row.status) ? t('common.repairBusyTitle') : t('common.repairTitle')"
              @click="emit('repair', row.id)"
            >
              <AppIcon name="shield" :size="13" />
              <span>{{ t('common.verifyRepair') }}</span>
            </button>
            <button
              type="button"
              class="task-action task-action-danger"
              :disabled="busy"
              :aria-label="t('common.deleteTaskNamed', { name: row.name })"
              :title="t('common.deleteTask')"
              @click="emit('delete', row)"
            >
              <AppIcon name="trash" :size="13" />
              <span>{{ t('common.deleteTask') }}</span>
            </button>
          </div>

          <button
            type="button"
            class="task-expand"
            :aria-expanded="isExpanded(row.id)"
            :aria-controls="`task-panel-${row.id}`"
            :aria-label="isExpanded(row.id) ? t('common.collapseTask', { name: row.name }) : t('common.expandTask', { name: row.name })"
            @click="toggle(row.id)"
          >
            <AppIcon name="chevron-down" :size="18" class="task-chevron" />
          </button>
        </div>
      </div>

      <div
        class="task-body-shell"
        :class="{ open: isExpanded(row.id) }"
        :aria-hidden="!isExpanded(row.id)"
      >
        <div class="task-body-clip">
          <div
            :id="`task-panel-${row.id}`"
            class="task-body"
            role="region"
            :aria-label="t('common.taskDetailsNamed', { name: row.name })"
          >
        <dl class="task-config">
          <div>
            <dt>{{ t('common.schedule') }}</dt>
            <dd>{{ row.schedule || t('common.notSet') }}</dd>
          </div>
          <div>
            <dt>{{ t('common.nextRun') }}</dt>
            <dd>{{ row.next_run || '—' }}</dd>
          </div>
          <div>
            <dt>{{ t('common.lastRun') }}</dt>
            <dd>
              {{ row.last_run || t('common.neverRun') }}
              <span v-if="row.last_elapsed" class="task-hint">{{ t('common.elapsed', { value: row.last_elapsed }) }}</span>
            </dd>
          </div>
          <div>
            <dt>{{ t('common.status') }}</dt>
            <dd>
              {{ displayedStatus(row).label }}
              <span class="task-hint">· {{ row.enabled ? t('common.enabled') : t('common.disabled') }}</span>
            </dd>
          </div>
          <div class="task-config-wide">
            <dt>{{ t('common.sourceDir') }}</dt>
            <dd class="task-mono">{{ row.source || '—' }}</dd>
          </div>
          <div class="task-config-wide">
            <dt>{{ t('common.targetPath') }}</dt>
            <dd class="task-mono">{{ row.target_path || '—' }}</dd>
          </div>
        </dl>

        <div v-if="activeOf(row.id) !== undefined" class="task-progress">
          <div class="task-progress-head">
            <span class="task-progress-phase">
              <AppIcon name="loader" :size="13" />
              {{ phaseLabel(activeOf(row.id)?.phase) }}
            </span>
            <span class="task-progress-count">
              {{ t('common.filesCount', { done: activeOf(row.id)?.files_done ?? 0, total: activeOf(row.id)?.files_total ?? 0 }) }}
            </span>
          </div>
          <div
            class="progress-track"
            role="progressbar"
            aria-valuemin="0"
            aria-valuemax="100"
            :aria-valuenow="Math.round(percentOf(row.id))"
          >
            <div class="progress-fill" :style="{ width: `${percentOf(row.id)}%` }"></div>
          </div>
          <div class="task-progress-foot">
            <span>{{ percentOf(row.id).toFixed(1) }}%</span>
            <span>
              {{ formatBytes(activeOf(row.id)?.bytes_done) }} /
              {{ formatBytes(activeOf(row.id)?.bytes_total) }}
            </span>
            <span>
              {{ t('common.readWrite', { read: formatSpeed(activeOf(row.id)?.read_speed), write: formatSpeed(activeOf(row.id)?.write_speed) }) }}
            </span>
            <span class="task-progress-eta">{{ etaOf(row.id) }}</span>
          </div>
          <div class="task-progress-file">
            {{ t('common.currentFile', { file: activeOf(row.id)?.current_file || '—' }) }}
          </div>
        </div>
        <div v-else-if="isActiveStatus(row.status)" class="task-progress task-progress-waiting">
          <AppIcon name="loader" :size="13" />
          {{ t('common.queuedWaiting') }}
        </div>
          </div>
        </div>
      </div>
    </article>

    <div v-if="rows.length === 0" class="tasklist-empty empty">{{ t('common.noTasks') }}</div>
  </div>
</template>

<style scoped>
.tasklist {
  display: flex;
  flex-shrink: 0;
  flex-direction: column;
  gap: 12px;
  width: 100%;
}

.task-item {
  display: flex;
  flex-direction: column;
  width: 100%;
  min-width: 0;
  overflow: hidden;
  border: 1px solid var(--border-soft);
  border-radius: 8px;
  background: var(--panel);
  transition:
    border-color 0.18s ease,
    box-shadow 0.18s ease;
}

.task-item:hover {
  border-color: var(--border);
  box-shadow: 0 4px 16px rgba(0, 0, 0, 0.14);
}

.task-head {
  display: flex;
  align-items: center;
  min-width: 0;
}

.task-head:hover {
  background: var(--panel-2);
}

.task-item.open > .task-head {
  background: var(--panel-2);
}

.task-sort {
  display: flex;
  flex: 0 0 auto;
  align-items: center;
  gap: 1px;
  padding-left: 6px;
}

.task-drag-handle {
  display: grid;
  place-items: center;
  flex-shrink: 0;
  width: 24px;
  height: 28px;
  padding: 0;
  border: 0;
  border-radius: 5px;
  background: transparent;
  color: var(--muted);
  cursor: grab;
  transition:
    background 0.15s ease,
    color 0.15s ease;
}

.task-drag-handle:active {
  cursor: grabbing;
}

.task-drag-handle svg {
  fill: currentColor;
}

.task-drag-handle:hover:not(:disabled) {
  background: var(--accent-soft);
  color: var(--accent-2);
}

.task-drag-handle:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: -2px;
}

.task-drag-handle:disabled {
  color: #58585e;
  cursor: not-allowed;
}

.task-item.dragging {
  opacity: 0.55;
}

.task-item.drag-over {
  border-color: var(--accent);
  box-shadow: 0 0 0 1px var(--accent-soft);
}

.task-toggle {
  display: flex;
  align-items: center;
  gap: 12px;
  flex: 1;
  min-width: 0;
  padding: 12px 14px;
  border: 0;
  background: transparent;
  color: inherit;
  text-align: left;
  cursor: pointer;
}

.task-toggle:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: -2px;
}

.task-status-icon {
  display: grid;
  place-items: center;
  flex-shrink: 0;
  width: 32px;
  height: 32px;
  border: 1px solid var(--border);
  border-radius: 6px;
  background: var(--panel-2);
  color: var(--muted);
}

.task-status-icon.tone-running :deep(.app-icon) {
  animation: task-spin 1.2s linear infinite;
}

@keyframes task-spin {
  to {
    transform: rotate(360deg);
  }
}

.task-main {
  display: flex;
  flex: 1;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}

.task-title-line {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 7px;
  min-width: 0;
}

.task-title {
  min-width: 0;
  max-width: 100%;
  overflow: hidden;
  color: var(--text);
  font-size: 16px;
  font-weight: 600;
  line-height: 1.35;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.task-disabled-tag {
  margin-top: 0;
}

.task-meta-line {
  display: flex;
  flex-wrap: wrap;
  gap: 5px 16px;
  min-width: 0;
  color: var(--muted);
  font-size: 12px;
}

.task-meta-item {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.task-meta-item :deep(.app-icon) {
  opacity: 0.75;
}

.task-meta-last {
  color: #85858b;
}

.task-id-chip {
  flex-shrink: 0;
  max-width: 170px;
  margin-left: 4px;
  padding: 2px 7px;
  overflow: hidden;
  border: 1px solid var(--border-soft);
  border-radius: 4px;
  background: #232325;
  color: #8d8d94;
  font-family: var(--mono);
  font-size: 11px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.task-chevron {
  flex-shrink: 0;
  color: var(--muted);
  transition:
    transform 0.16s ease,
    color 0.16s ease;
}

.task-item.open .task-chevron {
  color: var(--accent-2);
  transform: rotate(180deg);
}

.task-body-shell {
  display: grid;
  grid-template-rows: 0fr;
  transition: grid-template-rows 0.32s cubic-bezier(0.4, 0, 0.2, 1);
}

.task-body-shell.open {
  grid-template-rows: 1fr;
}

.task-body-clip {
  min-height: 0;
  overflow: hidden;
}

.task-body {
  display: flex;
  flex-direction: column;
  gap: 14px;
  padding: 12px 14px 14px 58px;
  border-top: 1px solid var(--border-soft);
  background: #222224;
  opacity: 0;
  transform: translateY(-4px);
  transition:
    opacity 0.2s ease,
    transform 0.26s cubic-bezier(0.2, 0.8, 0.2, 1);
}

.task-body-shell.open .task-body {
  opacity: 1;
  transform: none;
}

.task-actions {
  display: flex;
  flex: 0 0 auto;
  align-items: center;
  gap: 4px;
  align-self: center;
  padding: 0 8px 0 0;
  background: transparent;
}

.task-actions-group {
  display: flex;
  flex: 0 1 auto;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px;
  min-width: 0;
}

.task-action {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  min-height: 28px;
  padding: 6px 9px;
  border: 0;
  border-radius: 5px;
  background: transparent;
  color: var(--accent);
  font-size: 12.5px;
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

.task-action :deep(.app-icon) {
  flex-shrink: 0;
  opacity: 0.9;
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

.task-action-danger {
  color: #cf8585;
}

.task-action-danger:hover:not(:disabled) {
  background: rgba(226, 106, 106, 0.12);
  color: var(--err);
}

.task-expand {
  display: grid;
  place-items: center;
  flex-shrink: 0;
  width: 30px;
  height: 30px;
  margin-left: 2px;
  padding: 0;
  border: 0;
  border-radius: 5px;
  background: transparent;
  color: var(--muted);
  cursor: pointer;
}

.task-expand:hover {
  color: var(--text);
}

.task-expand:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: -2px;
}

.task-config {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 10px 18px;
  margin: 0;
}

.task-config > div {
  min-width: 0;
}

.task-config-wide {
  grid-column: span 2;
}

.task-config dt {
  color: #7b7b82;
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.7px;
  text-transform: uppercase;
}

.task-config dd {
  margin: 2px 0 0;
  color: var(--text);
  font-size: 12px;
  word-break: break-word;
}

.task-mono {
  font-family: var(--mono);
  font-size: 11px;
}

.task-hint {
  color: var(--muted);
  font-size: 10.5px;
}

.task-progress {
  padding: 10px 12px;
  border: 1px solid rgba(74, 158, 255, 0.35);
  border-radius: 4px;
  background: rgba(74, 158, 255, 0.06);
}

.task-progress-head,
.task-progress-foot {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 14px;
  color: var(--muted);
  font-size: 11px;
}

.task-progress-head {
  margin-bottom: 6px;
}

.task-progress-phase {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  color: var(--running);
  font-weight: 600;
}

.task-progress-foot {
  margin-top: 5px;
}

.task-progress-eta {
  color: var(--accent-2);
  font-weight: 600;
}

.task-progress-file {
  margin-top: 4px;
  color: var(--muted);
  font-family: var(--mono);
  font-size: 10.5px;
  word-break: break-all;
}

.task-progress-waiting {
  display: flex;
  align-items: center;
  gap: 6px;
  color: var(--warn);
  font-size: 11.5px;
}

.tasklist-empty {
  border-bottom: 0;
  padding: 16px 4px;
}

:global(html[data-theme="light"] .task-item.open > .task-head) {
  background: #f2f5fa;
}

@media (max-width: 1180px) {
  .task-head {
    flex-wrap: wrap;
  }

  .task-toggle {
    flex: 1 1 100%;
    padding-bottom: 8px;
  }

  .task-id-chip {
    margin-left: 0;
  }

  .task-actions {
    flex: 1 1 auto;
    justify-content: flex-end;
    padding: 0 10px 10px 0;
  }

  .task-body {
    padding-left: 14px;
  }

  .task-config {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .task-config-wide {
    grid-column: 1 / -1;
  }
}

@media (max-width: 640px) {
  .task-toggle {
    gap: 10px;
    padding: 10px 12px;
  }

  .task-status-icon {
    width: 30px;
    height: 30px;
  }

  .task-id-chip {
    display: none;
  }

  .task-actions {
    flex: 1 1 100%;
    padding: 0 10px 10px;
  }

  .task-meta-last {
    display: none;
  }

  .task-title {
    white-space: normal;
  }

  .task-body {
    padding: 10px;
  }

  .task-action {
    padding: 6px 7px;
  }

  .task-config {
    grid-template-columns: minmax(0, 1fr);
  }

  .task-config-wide {
    grid-column: auto;
  }
}
</style>
