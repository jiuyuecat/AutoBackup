<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { ApiError, cancelRepair, getRepairJob, startRepair } from '../api/client'
import type { RepairJob, RepairMode, RepairReport } from '../api/types'
import { messageOf } from '../stores/app'
import { phaseLabel, progressPercent, statusInfo } from '../utils/format'
import AppIcon from './AppIcon.vue'

const props = defineProps<{
  open: boolean
  taskId: string
  taskName: string
}>()

const emit = defineEmits<{
  (e: 'close'): void
}>()

const POLL_INTERVAL_MS = 500
const RETRY_INTERVAL_MS = 1000
const MAX_AFFECTED_FILES = 200
const MAX_UNRECOVERABLE_FILES = 10
const MAX_BAD_VOLUMES = 20
const MAX_REPORT_ITEMS = 50

const job = ref<RepairJob | null>(null)
const jobId = ref('')
const starting = ref(false)
const canceling = ref(false)
const lost = ref(false)
const error = ref('')
const showAffectedFiles = ref(false)

let pollTimer: number | undefined
/** 每次打开/切换任务都递增，用来丢弃已过期的异步响应。 */
let session = 0

const status = computed(() => statusInfo(job.value?.status))
const isActive = computed(() => {
  if (lost.value || job.value === null) return false
  return job.value.status === 'queued' || job.value.status === 'running'
})
const report = computed<RepairReport | null>(() => job.value?.report ?? null)
const modeLabel = computed(() => {
  const mode = report.value?.mode ?? job.value?.mode
  return mode === 'verify' ? '仅校验' : '校验并修复'
})

const percent = computed<number | null>(() => {
  const current = job.value
  if (current === null || current.volumes_total <= 0) return null
  return progressPercent(current.volumes_checked, current.volumes_total)
})
const percentValue = computed(() => Math.round(percent.value ?? 0))
const percentWidth = computed(() => `${percent.value ?? 0}%`)

const summary = computed(() => {
  const current = job.value
  const details = report.value
  return {
    badVolumes: Math.max(current?.bad_volumes ?? 0, details?.bad_volumes.length ?? 0),
    affectedFiles:
      details === null
        ? 0
        : Math.max(details.affected_files_count, details.affected_files.length),
    affectedVersions: details?.affected_versions.length ?? 0,
    recoveredBlocks: Math.max(
      current?.blocks_recovered ?? 0,
      details?.recovered_blocks ?? 0,
    ),
    unrecoveredBlocks: details?.unrecovered_blocks ?? 0,
  }
})

const affectedFiles = computed(() =>
  report.value === null ? [] : report.value.affected_files.slice(0, MAX_AFFECTED_FILES),
)
const affectedFilesTruncated = computed(() => {
  const details = report.value
  if (details === null) return false
  return (
    details.affected_files_truncated ||
    details.affected_files.length > MAX_AFFECTED_FILES ||
    details.affected_files_count > MAX_AFFECTED_FILES
  )
})
const badVolumes = computed(() =>
  report.value === null ? [] : report.value.bad_volumes.slice(0, MAX_BAD_VOLUMES),
)
const badVolumesTruncated = computed(() => {
  const details = report.value
  if (details === null) return false
  return (
    details.bad_volumes.length > MAX_BAD_VOLUMES ||
    summary.value.badVolumes > details.bad_volumes.length
  )
})
const unrecoverableFiles = computed(() =>
  report.value === null
    ? []
    : report.value.unrecoverable_files.slice(0, MAX_UNRECOVERABLE_FILES),
)
const unrecoverableFilesTruncated = computed(() => {
  const details = report.value
  return details !== null && details.unrecoverable_files.length > MAX_UNRECOVERABLE_FILES
})
const reportWarnings = computed(() =>
  report.value === null ? [] : report.value.warnings.slice(0, MAX_REPORT_ITEMS),
)
const reportErrors = computed(() =>
  report.value === null ? [] : report.value.errors.slice(0, MAX_REPORT_ITEMS),
)
const jobWarnings = computed(() =>
  job.value === null ? [] : job.value.warnings.slice(0, MAX_REPORT_ITEMS),
)

function formatCount(value: number): string {
  const n = Number(value)
  if (!Number.isFinite(n) || n <= 0) return '0'
  return n.toLocaleString('zh-CN')
}

function isTerminalStatus(value: string): boolean {
  return value === 'done' || value === 'error' || value === 'cancelled'
}

function stopPolling(): void {
  if (pollTimer !== undefined) {
    window.clearTimeout(pollTimer)
    pollTimer = undefined
  }
}

function resetState(): void {
  session += 1
  stopPolling()
  job.value = null
  jobId.value = ''
  starting.value = false
  canceling.value = false
  lost.value = false
  error.value = ''
  showAffectedFiles.value = false
}

function schedulePoll(delay: number): void {
  stopPolling()
  const mySession = session
  pollTimer = window.setTimeout(() => {
    pollTimer = undefined
    if (mySession !== session || !props.open) return
    void pollJob()
  }, delay)
}

async function pollJob(): Promise<void> {
  const id = jobId.value
  if (id === '' || !props.open) return
  const mySession = session
  try {
    const current = await getRepairJob(id)
    if (mySession !== session || jobId.value !== id || !props.open) return
    job.value = current
    error.value = ''
    if (isTerminalStatus(current.status)) {
      stopPolling()
    } else {
      schedulePoll(POLL_INTERVAL_MS)
    }
  } catch (err) {
    if (mySession !== session || jobId.value !== id || !props.open) return
    if (err instanceof ApiError && err.status === 404) {
      stopPolling()
      lost.value = true
      error.value = `校验作业不存在或已过期：${messageOf(err)}`
      return
    }
    error.value = `获取校验进度失败：${messageOf(err)}`
    schedulePoll(RETRY_INTERVAL_MS)
  }
}

async function begin(mode: RepairMode): Promise<void> {
  if (starting.value || job.value !== null || jobId.value !== '') return
  const mySession = session
  const taskId = props.taskId
  starting.value = true
  error.value = ''
  try {
    const started = await startRepair(taskId, mode)
    if (mySession !== session || !props.open) return
    job.value = started
    jobId.value = started.id
    if (isTerminalStatus(started.status)) {
      stopPolling()
    } else {
      schedulePoll(0)
    }
  } catch (err) {
    if (mySession !== session || !props.open) return
    error.value = `启动校验失败：${messageOf(err)}`
  } finally {
    if (mySession === session) starting.value = false
  }
}

async function cancelJob(): Promise<void> {
  if (!isActive.value || canceling.value) return
  const id = jobId.value
  if (id === '') return
  const mySession = session
  canceling.value = true
  error.value = ''
  try {
    const updated = await cancelRepair(id)
    if (mySession !== session || jobId.value !== id || !props.open) return
    job.value = updated
    if (isTerminalStatus(updated.status)) {
      stopPolling()
    } else {
      schedulePoll(250)
    }
  } catch (err) {
    if (mySession !== session || jobId.value !== id || !props.open) return
    if (err instanceof ApiError && err.status === 404) {
      stopPolling()
      lost.value = true
      error.value = `校验作业不存在或已过期：${messageOf(err)}`
    } else {
      error.value = `取消校验失败：${messageOf(err)}`
    }
  } finally {
    if (mySession === session) canceling.value = false
  }
}

function close(): void {
  stopPolling()
  emit('close')
}

function requestClose(): void {
  if (starting.value || isActive.value) return
  close()
}

function onKeydown(event: KeyboardEvent): void {
  if (!props.open || event.key !== 'Escape') return
  requestClose()
}

watch(
  () => props.open,
  (open) => {
    if (open) resetState()
    else stopPolling()
  },
)

watch(
  () => props.taskId,
  () => {
    if (props.open) resetState()
  },
)

onMounted(() => window.addEventListener('keydown', onKeydown))
onBeforeUnmount(() => {
  // 让仍在途的启动/轮询请求返回后直接丢弃，避免卸载后继续轮询。
  session += 1
  stopPolling()
  window.removeEventListener('keydown', onKeydown)
})
</script>

<template>
  <Teleport to="body">
    <Transition name="dialog">
      <div v-if="open" class="modal-backdrop" @click.self="requestClose">
        <div
          class="modal repair-modal"
          role="dialog"
          aria-modal="true"
          aria-labelledby="repair-dialog-title"
        >
          <div class="repair-head">
            <span class="repair-head-icon">
              <AppIcon name="shield" :size="18" />
            </span>
            <div class="repair-head-copy">
              <h3 id="repair-dialog-title" class="modal-title">校验与修复</h3>
              <p class="repair-task-name">{{ taskName || taskId || '未知任务' }}</p>
            </div>
            <span v-if="job" class="status-pill" :class="`tone-${status.tone}`">
              <span class="status-dot"></span>{{ status.label }}
            </span>
          </div>

          <div v-if="error" class="inline-banner" role="alert">{{ error }}</div>

          <template v-if="job === null">
            <p class="repair-intro">
              校验会检查任务的目标卷与索引是否一致；修复会在此基础上重建损坏的元数据，并尽量恢复可读块。
              操作期间该任务的备份会暂停。
            </p>

            <div class="repair-options">
              <button
                type="button"
                class="repair-option"
                :disabled="starting"
                @click="begin('verify')"
              >
                <span class="repair-option-icon">
                  <AppIcon name="search" :size="20" />
                </span>
                <span class="repair-option-copy">
                  <span class="repair-option-title">仅校验</span>
                  <span class="repair-option-desc">只检查卷与索引，不修改任何备份数据。</span>
                </span>
              </button>

              <button
                type="button"
                class="repair-option repair-option-primary"
                :disabled="starting"
                @click="begin('repair')"
              >
                <span class="repair-option-icon">
                  <AppIcon name="shield" :size="20" />
                </span>
                <span class="repair-option-copy">
                  <span class="repair-option-title">
                    校验并修复
                    <span class="repair-recommend">推荐</span>
                  </span>
                  <span class="repair-option-desc">
                    校验后自动修复可恢复的坏卷，并汇总不可恢复的数据。
                  </span>
                </span>
              </button>
            </div>

            <p v-if="starting" class="hint repair-starting">
              <AppIcon name="loader" :size="13" />
              正在启动校验作业…
            </p>

            <div class="modal-actions">
              <button type="button" class="btn btn-ghost" :disabled="starting" @click="close">
                取消
              </button>
            </div>
          </template>

          <template v-else>
            <div v-if="isActive" class="repair-running">
              <div class="repair-running-head">
                <span class="repair-phase">
                  <AppIcon name="loader" :size="14" />
                  {{ phaseLabel(job.phase) }}
                </span>
                <span class="hint">{{ modeLabel }}</span>
              </div>

              <div
                v-if="percent !== null"
                class="progress-track"
                role="progressbar"
                aria-valuemin="0"
                aria-valuemax="100"
                :aria-valuenow="percentValue"
              >
                <div class="progress-fill" :style="{ width: percentWidth }"></div>
              </div>
              <div
                v-else
                class="progress-track repair-progress-indeterminate"
                role="progressbar"
                aria-valuetext="校验进行中"
              >
                <div class="progress-fill"></div>
              </div>

              <div class="repair-running-stats">
                <span>
                  卷 {{ formatCount(job.volumes_checked) }} /
                  {{ job.volumes_total > 0 ? formatCount(job.volumes_total) : '—' }}
                </span>
                <span>
                  块 {{ formatCount(job.blocks_checked) }} /
                  {{ job.blocks_total > 0 ? formatCount(job.blocks_total) : '—' }}
                </span>
                <span>已恢复块 {{ formatCount(job.blocks_recovered) }}</span>
                <span v-if="job.warnings.length > 0" class="repair-running-warn">
                  警告 {{ formatCount(job.warnings.length) }} 条
                </span>
              </div>

              <div v-if="job.bad_volumes > 0" class="repair-bad-hint">
                <AppIcon name="alert" :size="13" />
                已发现 {{ formatCount(job.bad_volumes) }} 个坏卷
              </div>

              <div class="repair-current">
                当前卷：
                <span class="repair-mono">{{ job.current_volume || '—' }}</span>
              </div>
            </div>

            <div v-else class="repair-result">
              <p
                v-if="job.status === 'done' && summary.badVolumes === 0"
                class="repair-message repair-message-ok"
              >
                <AppIcon name="check-circle" :size="16" />
                校验完成，未发现损坏的卷。
              </p>
              <p
                v-else-if="job.status === 'done'"
                class="repair-message repair-message-warn"
              >
                <AppIcon name="alert" :size="16" />
                校验完成，共发现 {{ formatCount(summary.badVolumes) }} 个坏卷。
              </p>
              <p v-else-if="job.status === 'cancelled'" class="repair-message">
                作业已取消，以下为已完成的检查结果。
              </p>
              <p v-else-if="job.status === 'error'" class="repair-message repair-message-err">
                <AppIcon name="x-circle" :size="16" />
                校验失败，以下为已完成的检查结果。
              </p>

              <div class="repair-summary">
                <div class="repair-stat">
                  <span
                    class="repair-stat-num"
                    :class="{ 'repair-stat-warn': summary.badVolumes > 0 }"
                  >
                    {{ formatCount(summary.badVolumes) }}
                  </span>
                  <span class="repair-stat-label">坏卷</span>
                </div>
                <div class="repair-stat">
                  <span class="repair-stat-num">{{ formatCount(summary.affectedFiles) }}</span>
                  <span class="repair-stat-label">受影响文件</span>
                </div>
                <div class="repair-stat">
                  <span class="repair-stat-num">{{ formatCount(summary.affectedVersions) }}</span>
                  <span class="repair-stat-label">受影响版本</span>
                </div>
                <div class="repair-stat">
                  <span class="repair-stat-num">{{ formatCount(summary.recoveredBlocks) }}</span>
                  <span class="repair-stat-label">已恢复块</span>
                </div>
                <div class="repair-stat">
                  <span
                    class="repair-stat-num"
                    :class="{ 'repair-stat-err': summary.unrecoveredBlocks > 0 }"
                  >
                    {{ formatCount(summary.unrecoveredBlocks) }}
                  </span>
                  <span class="repair-stat-label">未恢复块</span>
                </div>
              </div>

              <p v-if="report" class="hint repair-report-meta">
                本次{{ modeLabel }}检查了 {{ formatCount(report.volumes_checked) }} 个卷。
                <template v-if="report.repaired_metadata.length > 0">
                  · 已修复 {{ formatCount(report.repaired_metadata.length) }} 项
                </template>
              </p>

              <div
                v-if="job.error && job.status !== 'cancelled'"
                class="inline-banner repair-error"
                role="alert"
              >
                校验失败：{{ job.error }}
              </div>
              <p v-else-if="job.error" class="hint repair-error-text">{{ job.error }}</p>

              <template v-if="report">
                <section v-if="report.bad_volumes.length > 0" class="repair-section">
                  <h4 class="repair-section-title">坏卷明细</h4>
                  <ul class="repair-bad-list">
                    <li v-for="(volume, index) in badVolumes" :key="index">
                      <div class="repair-bad-head">
                        <span class="repair-mono">{{ volume.name }}</span>
                        <span v-if="volume.type" class="tag repair-bad-type">
                          {{ volume.type }}
                        </span>
                        <span class="hint">
                          块 {{ formatCount(volume.blocks) }} · 影响文件
                          {{ formatCount(volume.affected_files) }}
                        </span>
                      </div>
                      <p v-if="volume.problem" class="repair-bad-problem">{{ volume.problem }}</p>
                    </li>
                  </ul>
                  <p v-if="badVolumesTruncated" class="hint">
                    仅显示前 {{ MAX_BAD_VOLUMES }} 个坏卷，共
                    {{ formatCount(summary.badVolumes) }} 个。
                  </p>
                </section>

                <section v-if="report.affected_versions.length > 0" class="repair-section">
                  <h4 class="repair-section-title">
                    受影响版本（{{ formatCount(report.affected_versions.length) }}）
                  </h4>
                  <div class="repair-chips">
                    <span
                      v-for="(version, index) in report.affected_versions"
                      :key="index"
                      class="repair-chip"
                    >
                      {{ version }}
                    </span>
                  </div>
                </section>

                <section v-if="report.affected_files.length > 0" class="repair-section">
                  <div class="repair-section-head">
                    <h4 class="repair-section-title">
                      受影响文件（{{ formatCount(summary.affectedFiles) }}）
                    </h4>
                    <button
                      type="button"
                      class="link-btn"
                      @click="showAffectedFiles = !showAffectedFiles"
                    >
                      {{ showAffectedFiles ? '收起' : '展开' }}
                    </button>
                  </div>
                  <ul v-if="showAffectedFiles" class="repair-file-list">
                    <li v-for="(file, index) in affectedFiles" :key="index" class="repair-mono">
                      {{ file }}
                    </li>
                  </ul>
                  <p v-if="showAffectedFiles && affectedFilesTruncated" class="hint">
                    仅显示前 {{ MAX_AFFECTED_FILES }} 条，共
                    {{ formatCount(summary.affectedFiles) }} 条。
                  </p>
                  <p v-else-if="!showAffectedFiles" class="hint">
                    点击展开查看具体文件路径。
                  </p>
                </section>

                <section
                  v-if="report.unrecoverable_files.length > 0"
                  class="repair-section"
                >
                  <h4 class="repair-section-title repair-section-title-err">
                    不可恢复文件（{{ formatCount(report.unrecoverable_files.length) }}）
                  </h4>
                  <ul class="repair-file-list repair-file-list-err">
                    <li
                      v-for="(file, index) in unrecoverableFiles"
                      :key="index"
                      class="repair-mono"
                    >
                      {{ file }}
                    </li>
                  </ul>
                  <p v-if="unrecoverableFilesTruncated" class="hint">
                    仅显示前 {{ MAX_UNRECOVERABLE_FILES }} 条，共
                    {{ formatCount(report.unrecoverable_files.length) }} 条。
                  </p>
                </section>

                <section v-if="report.warnings.length > 0" class="repair-section">
                  <h4 class="repair-section-title repair-section-title-warn">
                    警告（{{ formatCount(report.warnings.length) }}）
                  </h4>
                  <ul class="warning-list">
                    <li v-for="(warning, index) in reportWarnings" :key="index">
                      {{ warning }}
                    </li>
                  </ul>
                  <p v-if="reportWarnings.length < report.warnings.length" class="hint">
                    仅显示前 {{ MAX_REPORT_ITEMS }} 条警告。
                  </p>
                </section>

                <section v-if="report.errors.length > 0" class="repair-section">
                  <h4 class="repair-section-title repair-section-title-err">
                    错误（{{ formatCount(report.errors.length) }}）
                  </h4>
                  <ul class="repair-error-list">
                    <li v-for="(item, index) in reportErrors" :key="index">{{ item }}</li>
                  </ul>
                  <p v-if="reportErrors.length < report.errors.length" class="hint">
                    仅显示前 {{ MAX_REPORT_ITEMS }} 条错误。
                  </p>
                </section>
              </template>
              <template v-else>
                <section v-if="job.warnings.length > 0" class="repair-section">
                  <h4 class="repair-section-title repair-section-title-warn">
                    警告（{{ formatCount(job.warnings.length) }}）
                  </h4>
                  <ul class="warning-list">
                    <li v-for="(warning, index) in jobWarnings" :key="index">
                      {{ warning }}
                    </li>
                  </ul>
                  <p v-if="jobWarnings.length < job.warnings.length" class="hint">
                    仅显示前 {{ MAX_REPORT_ITEMS }} 条警告。
                  </p>
                </section>
                <p v-if="job.status === 'done'" class="hint">
                  服务端未返回详细报告。
                </p>
              </template>
            </div>

            <div class="modal-actions">
              <button
                v-if="isActive"
                type="button"
                class="btn btn-danger"
                :disabled="canceling"
                @click="cancelJob"
              >
                {{ canceling ? '取消中…' : '取消作业' }}
              </button>
              <button v-else type="button" class="btn btn-primary" @click="close">
                关闭
              </button>
            </div>
          </template>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.repair-modal {
  display: flex;
  flex-direction: column;
  width: min(760px, 100%);
  max-height: min(86vh, 900px);
  overflow-y: auto;
}

.repair-head {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-bottom: 12px;
}

.repair-head-icon {
  display: grid;
  place-items: center;
  flex-shrink: 0;
  width: 34px;
  height: 34px;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--accent-soft);
  color: var(--accent-2);
}

.repair-head-copy {
  flex: 1;
  min-width: 0;
}

.repair-head .modal-title {
  margin: 0;
}

.repair-task-name {
  margin: 2px 0 0;
  overflow: hidden;
  color: var(--muted);
  font-family: var(--mono);
  font-size: 11px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.repair-intro {
  margin: 0;
  color: var(--muted);
  font-size: 12.5px;
  line-height: 1.7;
}

.repair-options {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
  margin-top: 14px;
}

.repair-option {
  display: flex;
  align-items: flex-start;
  gap: 11px;
  padding: 13px 14px;
  border: 1px solid var(--border);
  border-radius: 6px;
  background: var(--panel-2);
  color: var(--text);
  text-align: left;
  cursor: pointer;
  transition:
    border-color 0.16s ease,
    background 0.16s ease,
    transform 0.12s ease;
}

.repair-option:hover:not(:disabled) {
  border-color: var(--accent);
  background: var(--panel-3);
  transform: translateY(-1px);
}

.repair-option:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

.repair-option-primary {
  border-color: var(--accent);
  background: var(--accent-soft);
}

.repair-option-icon {
  display: grid;
  place-items: center;
  flex-shrink: 0;
  width: 34px;
  height: 34px;
  border-radius: 7px;
  background: var(--panel);
  color: var(--accent-2);
}

.repair-option-copy {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}

.repair-option-title {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  font-weight: 600;
}

.repair-option-desc {
  color: var(--muted);
  font-size: 11.5px;
  line-height: 1.55;
}

.repair-recommend {
  padding: 0 5px;
  border: 1px solid rgba(108, 192, 112, 0.45);
  border-radius: 3px;
  background: rgba(108, 192, 112, 0.08);
  color: var(--ok);
  font-size: 10px;
  font-weight: 500;
}

.repair-starting {
  display: flex;
  align-items: center;
  gap: 6px;
  margin-top: 12px;
}

.repair-running {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.repair-running-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}

.repair-phase {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: var(--running);
  font-size: 12.5px;
  font-weight: 600;
}

.repair-progress-indeterminate .progress-fill {
  width: 35%;
  animation: repair-indeterminate 1.4s ease-in-out infinite;
}

@keyframes repair-indeterminate {
  from {
    transform: translateX(-110%);
  }
  to {
    transform: translateX(400%);
  }
}

.repair-running-stats {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 18px;
  color: var(--muted);
  font-size: 11.5px;
}

.repair-running-warn {
  color: var(--warn);
}

.repair-bad-hint {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  align-self: flex-start;
  padding: 4px 9px;
  border: 1px solid rgba(226, 106, 106, 0.35);
  border-radius: 3px;
  background: rgba(226, 106, 106, 0.07);
  color: var(--err);
  font-size: 11.5px;
}

.repair-current {
  color: var(--muted);
  font-size: 11px;
}

.repair-mono {
  font-family: var(--mono);
  word-break: break-all;
}

.repair-result {
  display: flex;
  flex-direction: column;
}

.repair-message {
  display: flex;
  align-items: center;
  gap: 7px;
  margin: 0 0 10px;
  color: var(--muted);
  font-size: 12.5px;
}

.repair-message-ok {
  color: var(--ok);
}

.repair-message-warn {
  color: var(--warn);
}

.repair-message-err {
  color: var(--err);
}

.repair-summary {
  display: grid;
  grid-template-columns: repeat(5, minmax(0, 1fr));
  gap: 8px;
}

.repair-stat {
  display: flex;
  flex-direction: column;
  gap: 1px;
  min-width: 0;
  padding: 9px 10px;
  border: 1px solid var(--border-soft);
  border-radius: 4px;
  background: var(--panel-2);
}

.repair-stat-num {
  font-size: 18px;
  font-weight: 600;
  line-height: 1.25;
}

.repair-stat-warn {
  color: var(--warn);
}

.repair-stat-err {
  color: var(--err);
}

.repair-stat-label {
  overflow: hidden;
  color: var(--muted);
  font-size: 10.5px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.repair-report-meta {
  margin: 9px 0 0;
}

.repair-error {
  margin-top: 10px;
  margin-bottom: 0;
}

.repair-error-text {
  margin: 8px 0 0;
}

.repair-section {
  margin-top: 13px;
}

.repair-section-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}

.repair-section-title {
  margin: 0 0 7px;
  color: var(--text);
  font-size: 12px;
  font-weight: 600;
}

.repair-section-head .repair-section-title {
  margin-bottom: 7px;
}

.repair-section-title-warn {
  color: var(--warn);
}

.repair-section-title-err {
  color: var(--err);
}

.repair-bad-list,
.repair-file-list,
.repair-error-list {
  display: grid;
  gap: 6px;
  max-height: 220px;
  margin: 0;
  padding: 0;
  overflow-y: auto;
  list-style: none;
}

.repair-bad-list li {
  padding: 7px 10px;
  border: 1px solid var(--border-soft);
  border-radius: 4px;
  background: var(--panel-2);
}

.repair-bad-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 7px;
  min-width: 0;
  font-size: 11.5px;
}

.repair-bad-type {
  margin-top: 0;
}

.repair-bad-problem {
  margin: 4px 0 0;
  color: var(--err);
  font-size: 11px;
  word-break: break-word;
}

.repair-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 5px;
  max-height: 120px;
  overflow-y: auto;
}

.repair-chip {
  padding: 2px 7px;
  border: 1px solid var(--border);
  border-radius: 3px;
  background: var(--panel-2);
  color: var(--muted);
  font-family: var(--mono);
  font-size: 10.5px;
  word-break: break-all;
}

.repair-file-list {
  padding-left: 0;
}

.repair-file-list li {
  padding: 5px 9px;
  border-left: 3px solid var(--accent);
  border-radius: 0 3px 3px 0;
  background: var(--panel-2);
  color: var(--text);
  font-size: 11px;
}

.repair-file-list-err li {
  border-left-color: var(--err);
  color: var(--err);
}

.repair-error-list li {
  padding: 6px 9px;
  border-left: 3px solid var(--err);
  border-radius: 0 3px 3px 0;
  background: rgba(226, 106, 106, 0.07);
  color: var(--err);
  font-size: 11.5px;
  word-break: break-word;
}

@media (max-width: 720px) {
  .repair-options {
    grid-template-columns: minmax(0, 1fr);
  }

  .repair-summary {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
</style>
