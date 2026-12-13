<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import {
  ApiError,
  cancelRestore,
  deleteVersion,
  getRestoreJob,
  listTasks,
  listVersions,
  startRestore,
  versionExportURL,
} from '../api/client'
import type {
  CustomSourceInfo,
  IncrementalVersion,
  RestoreConflict,
  RestoreJob,
  RestoreRequest,
  RestoreVersion,
  TaskDTO,
} from '../api/types'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import StepIndicator from '../components/StepIndicator.vue'
import StepConfirm from '../components/restore/StepConfirm.vue'
import StepTarget from '../components/restore/StepTarget.vue'
import StepTask from '../components/restore/StepTask.vue'
import StepVersionContent from '../components/restore/StepVersionContent.vue'
import { t } from '../i18n'
import { messageOf, setBanner, useAppStore } from '../stores/app'
import { isActiveStatus } from '../utils/format'
import {
  isAbsoluteRestorePath,
  isTerminalJobStatus,
  versionKeyOf,
  versionTitle,
} from '../utils/restore'

const steps = computed(() => [
  { key: 'task', label: t('restore.step.task') },
  { key: 'version', label: t('restore.step.version') },
  { key: 'target', label: t('restore.step.target') },
  { key: 'run', label: t('restore.step.run') },
])

const route = useRoute()
const store = useAppStore()

function queryTaskId(): string {
  return typeof route.query.task === 'string' ? route.query.task : ''
}

const tasks = ref<TaskDTO[]>([])
const tasksLoading = ref(false)
const tasksError = ref('')
const taskId = ref(queryTaskId())
const customSource = ref<CustomSourceInfo | null>(null)

const versions = ref<RestoreVersion[]>([])
const versionsLoading = ref(false)
const versionError = ref('')
const versionKey = ref('')

const deleteTarget = ref<IncrementalVersion | null>(null)
const deleting = ref(false)
const deleteError = ref('')

const step = ref(0)
const stepError = ref('')
const targetDir = ref('')
const conflict = ref<RestoreConflict>('overwrite')
const scope = ref<'all' | 'selected'>('all')
const selectedPaths = ref<string[]>([])
const exportZip = ref(false)
const browserDownload = ref(false)

const submitting = ref(false)
const jobId = ref('')
const job = ref<RestoreJob | null>(null)
const jobError = ref('')
const canceling = ref(false)

let pollTimer: number | undefined
let versionRequest = 0
/** 每次换作业、取消、重置或卸载都递增；响应回来时与当前值不一致即丢弃。 */
let jobGeneration = 0
/** 组件卸载后禁止再启动轮询或写回用户可见状态。 */
let disposed = false

const isCustomSource = computed(() => taskId.value.startsWith('custom:'))
const taskReady = computed(() => {
  if (taskId.value === '') return false
  if (isCustomSource.value) return customSource.value !== null
  return true
})
const selectedTask = computed<TaskDTO | null>(() => {
  const id = taskId.value
  if (id === '') return null
  if (id.startsWith('custom:')) {
    const source = customSource.value
    if (source === null) return null
    // 自定义来源没有任务配置，合成一个只读展示对象供确认页使用。
    return {
      id,
      name: t('restore.customSourceName'),
      type: source.kind,
      enabled: true,
      source_path: '',
      target_path: source.path,
      depth: 0,
      schedule: '',
      schedule_days: 'all',
      compression_level: 0,
      auto_delete: false,
      keep_count: 0,
      keep_versions: 0,
      keep_time: '',
      blocksize: 0,
      dblock_size: 0,
      filters: [],
      created_at: '',
      updated_at: '',
      // 自定义来源不参与主页拖动排序，使用默认值 0。
      sort_order: 0,
      status: 'idle',
      next_run: '',
      last_run: '',
      last_elapsed: '',
    }
  }
  return tasks.value.find((task) => task.id === id) ?? null
})
const selectedVersion = computed(
  () => versions.value.find((version) => versionKeyOf(version) === versionKey.value) ?? null,
)
const exportHref = computed(() => {
  const version = selectedVersion.value
  if (taskId.value === '' || version === null) return ''
  return versionExportURL(taskId.value, version)
})
const jobActive = computed(() => {
  if (jobId.value === '') return false
  if (job.value === null) return true
  return !isTerminalJobStatus(job.value.status)
})
const navigationLocked = computed(
  () => jobId.value !== '' || submitting.value || deleting.value,
)
const pendingJob = computed(() => jobId.value !== '' && job.value === null)

/** 备份阶段；state.active 同时包含恢复/导出进度，不能整体当成“备份忙”。 */
const BACKUP_PHASES = new Set([
  'scanning',
  'compressing',
  'processing',
  'chunking',
  'dedup',
  'uploading',
  'packing',
  'finalizing',
])

const backupBusy = computed(
  () =>
    store.snapshot.tasks.some((task) => isActiveStatus(task.status)) ||
    store.snapshot.active.some((item) => BACKUP_PHASES.has(item.phase)),
)
const startButtonLabel = computed(() => {
  if (submitting.value) {
    return browserDownload.value ? t('restore.btn.downloading') : t('restore.btn.submitting')
  }
  if (browserDownload.value) return t('restore.btn.downloadZip')
  if (exportZip.value) return t('restore.btn.exportZip')
  return t('restore.btn.start')
})
const deletingVersionId = computed(() =>
  deleting.value && deleteTarget.value !== null ? deleteTarget.value.id : null,
)
const deleteMessage = computed(() => {
  const target = deleteTarget.value
  if (target === null) return ''
  return t('restore.delete.message', { title: versionTitle(target) })
})

function scrollTop(): void {
  window.scrollTo({ top: 0, behavior: 'smooth' })
}

async function loadTasks(): Promise<void> {
  if (tasksLoading.value) return
  tasksLoading.value = true
  tasksError.value = ''
  try {
    tasks.value = await listTasks()
    if (taskId.value !== '' && !tasks.value.some((task) => task.id === taskId.value)) {
      taskId.value = ''
    }
    // 从任务列表带 ?task= 进入时，任务加载完成后立即预取版本。
    if (taskId.value !== '' && versions.value.length === 0 && !versionsLoading.value) {
      void loadVersions()
    }
  } catch (err) {
    tasksError.value = messageOf(err)
  } finally {
    tasksLoading.value = false
  }
}

async function loadVersions(): Promise<void> {
  const id = taskId.value
  const token = ++versionRequest
  if (id === '') {
    versions.value = []
    versionKey.value = ''
    versionError.value = ''
    versionsLoading.value = false
    return
  }
  const previousKey = versionKey.value
  versionsLoading.value = true
  versionError.value = ''
  try {
    const list = await listVersions(id)
    if (token !== versionRequest || taskId.value !== id) return
    versions.value = list
    // 保留当前选择（刷新后仍存在时），否则回退到最新版本。
    if (previousKey !== '' && list.some((item) => versionKeyOf(item) === previousKey)) {
      versionKey.value = previousKey
    } else {
      versionKey.value = list.length > 0 ? versionKeyOf(list[0]) : ''
    }
  } catch (err) {
    if (token === versionRequest) versionError.value = messageOf(err)
  } finally {
    if (token === versionRequest) versionsLoading.value = false
  }
}

function requestDelete(version: RestoreVersion): void {
  if (isCustomSource.value || deleting.value || version.kind !== 'incremental') return
  deleteError.value = ''
  deleteTarget.value = version
}

function cancelDelete(): void {
  if (deleting.value) return
  deleteTarget.value = null
}

async function confirmDelete(): Promise<void> {
  const target = deleteTarget.value
  if (target === null || deleting.value) return
  const id = taskId.value
  if (id === '') {
    deleteTarget.value = null
    return
  }
  deleting.value = true
  deleteError.value = ''
  try {
    await deleteVersion(id, target.id)
    // 保持删除目标直到列表刷新完成，期间所有删除按钮保持禁用。
    await loadVersions()
    deleteTarget.value = null
  } catch (err) {
    deleteTarget.value = null
    deleteError.value = t('restore.delete.failed', { message: messageOf(err) })
  } finally {
    deleting.value = false
  }
}

function validateStep(index: number): string {
  if (index === 0) {
    return ''
  }
  if (index === 1) {
    if (selectedVersion.value !== null) return ''
    return versionsLoading.value
      ? t('restore.versions.loadingWait')
      : t('restore.versions.selectRequired')
  }
  if (index === 2) {
    const dir = targetDir.value.trim()
    if (dir === '') return t('restore.target.required')
    if (!isAbsoluteRestorePath(dir)) {
      return t('restore.target.absolute')
    }
    return ''
  }
  return ''
}

function validateAll(): boolean {
  // 执行步只展示进度，不参与提交前校验。
  for (let index = 0; index < steps.value.length - 1; index += 1) {
    const message = validateStep(index)
    if (message !== '') {
      step.value = index
      stepError.value = message
      return false
    }
  }
  return true
}

function next(): void {
  if (navigationLocked.value) return
  if (step.value === 0 && !taskReady.value) return
  const message = validateStep(step.value)
  if (message !== '') {
    stepError.value = message
    return
  }
  stepError.value = ''
  if (step.value < steps.value.length - 1) {
    step.value += 1
    scrollTop()
  }
}

function prev(): void {
  if (navigationLocked.value) return
  if (step.value > 0) step.value -= 1
  stepError.value = ''
  scrollTop()
}

function goStep(index: number): void {
  if (navigationLocked.value) return
  if (index < 0 || index >= steps.value.length || index === step.value) return
  if (index > 0 && !taskReady.value) return
  stepError.value = ''
  if (index < step.value) {
    step.value = index
    scrollTop()
    return
  }
  for (let current = 0; current < index; current += 1) {
    const message = validateStep(current)
    if (message !== '') {
      step.value = current
      stepError.value = message
      return
    }
  }
  step.value = index
  scrollTop()
}

watch(
  () => route.query.task,
  (value) => {
    const id = typeof value === 'string' ? value : ''
    if (id === '' || id === taskId.value) return
    taskId.value = id
    step.value = 0
  },
)

watch(taskId, (value, previous) => {
  if (value === previous) return
  if (!value.startsWith('custom:')) customSource.value = null
  stepError.value = ''
  versions.value = []
  versionKey.value = ''
  versionError.value = ''
  deleteTarget.value = null
  deleteError.value = ''
  scope.value = 'all'
  selectedPaths.value = []
  if (value !== '') void loadVersions()
})

watch(versionKey, () => {
  stepError.value = ''
  scope.value = 'all'
  selectedPaths.value = []
})

watch(
  [scope, selectedPaths, targetDir, conflict],
  () => {
    if (!navigationLocked.value) stepError.value = ''
  },
  { deep: true },
)

function buildPayload(): RestoreRequest | null {
  const version = selectedVersion.value
  if (version === null) return null
  const payload: RestoreRequest = {
    target_dir: targetDir.value.trim(),
    conflict: conflict.value,
    export_zip: exportZip.value,
  }
  if (version.kind === 'full') {
    payload.version = version.name
    return payload
  }
  payload.version_id = version.id
  payload.paths = scope.value === 'selected' ? [...selectedPaths.value] : []
  return payload
}

/** 从 Content-Disposition 中提取服务端文件名；优先 RFC 5987 的 filename*。 */
function filenameFromDisposition(value: string | null): string {
  if (value === null || value === '') return ''
  const encoded = /filename\*\s*=\s*UTF-8''([^;]+)/i.exec(value)
  if (encoded !== null) {
    try {
      return decodeURIComponent(encoded[1].trim().replace(/^"|"$/g, ''))
    } catch {
      // 非法编码时退回普通 filename。
    }
  }
  const plain = /filename\s*=\s*"?([^";]+)"?/i.exec(value)
  return plain === null ? '' : plain[1].trim()
}

/**
 * 下载版本 zip。先 fetch 检查状态，失败时保留在恢复向导内展示错误；
 * 成功再通过 Blob 触发保存，避免错误 JSON 把当前页面导航走。
 */
async function downloadVersionZip(url: string): Promise<void> {
  let response: Response
  try {
    response = await fetch(url, {
      headers: { Accept: 'application/zip' },
      cache: 'no-store',
    })
  } catch {
    throw new ApiError(t('restore.download.connectFailed'), 0)
  }
  if (!response.ok) {
    let message = t('restore.download.httpFailed', { status: response.status })
    try {
      const text = await response.text()
      const parsed = JSON.parse(text) as { error?: unknown }
      if (typeof parsed.error === 'string' && parsed.error !== '') message = parsed.error
    } catch {
      // 保留默认错误文本。
    }
    throw new ApiError(message, response.status)
  }
  const blob = await response.blob()
  const filename =
    filenameFromDisposition(response.headers.get('Content-Disposition')) ||
    'autobackup-export.zip'
  const objectURL = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = objectURL
  link.download = filename
  link.rel = 'noopener'
  document.body.appendChild(link)
  link.click()
  link.remove()
  window.setTimeout(() => URL.revokeObjectURL(objectURL), 1000)
}

function startPolling(delay: number): void {
  stopPolling()
  const id = jobId.value
  const generation = jobGeneration
  if (id === '') return
  pollTimer = window.setTimeout(() => {
    pollTimer = undefined
    if (generation !== jobGeneration || jobId.value !== id) return
    void pollJob(generation)
  }, delay)
}

function stopPolling(): void {
  if (pollTimer !== undefined) {
    window.clearTimeout(pollTimer)
    pollTimer = undefined
  }
}

async function pollJob(generation: number): Promise<void> {
  const id = jobId.value
  if (id === '') return
  if (generation !== jobGeneration) return
  try {
    const current = await getRestoreJob(id)
    if (generation !== jobGeneration || jobId.value !== id) return
    job.value = current
    jobError.value = ''
    if (!isTerminalJobStatus(current.status)) {
      startPolling(500)
    }
  } catch (err) {
    if (generation !== jobGeneration || jobId.value !== id) return
    if (err instanceof ApiError && err.status === 404) {
      jobGeneration += 1
      stopPolling()
      jobId.value = ''
      job.value = null
      jobError.value = t('restore.job.notFoundExpired', { message: messageOf(err) })
      return
    }
    jobError.value = t('restore.job.progressFailed', { message: messageOf(err) })
    startPolling(1000)
  }
}

async function startJob(): Promise<void> {
  if (submitting.value || jobId.value !== '') return
  if (!validateAll()) return
  // 浏览器下载是只读 GET，不参与备份忙检查，也不创建恢复作业。
  if (browserDownload.value) {
    if (exportHref.value === '') {
      stepError.value = t('restore.download.noUrl')
      return
    }
    submitting.value = true
    stepError.value = ''
    try {
      await downloadVersionZip(exportHref.value)
      if (!disposed) setBanner('success', t('restore.download.started'))
    } catch (err) {
      if (!disposed) stepError.value = t('restore.download.failed', { message: messageOf(err) })
    } finally {
      if (!disposed) submitting.value = false
    }
    return
  }
  if (backupBusy.value) {
    stepError.value = t('restore.busy')
    return
  }
  const payload = buildPayload()
  if (payload === null) {
    step.value = 1
    stepError.value = t('restore.versions.selectRequired')
    return
  }
  submitting.value = true
  stepError.value = ''
  jobError.value = ''
  const generation = jobGeneration
  try {
    const id = await startRestore(taskId.value, payload)
    if (disposed || generation !== jobGeneration) return
    jobGeneration += 1
    jobId.value = id
    job.value = null
    step.value = steps.value.length - 1
    scrollTop()
    startPolling(0)
  } catch (err) {
    if (!disposed) stepError.value = t('restore.start.failed', { message: messageOf(err) })
  } finally {
    if (!disposed) submitting.value = false
  }
}

async function cancelJob(): Promise<void> {
  if (!jobActive.value || canceling.value) return
  const id = jobId.value
  if (id === '') return
  canceling.value = true
  jobError.value = ''
  // 取消前发出的轮询响应可能带回 running 快照，必须整批作废。
  jobGeneration += 1
  stopPolling()
  const generation = jobGeneration
  try {
    await cancelRestore(id)
    if (generation !== jobGeneration || jobId.value !== id) return
    startPolling(250)
  } catch (err) {
    if (generation !== jobGeneration || jobId.value !== id) return
    if (err instanceof ApiError && err.status === 404) {
      canceling.value = false
      jobGeneration += 1
      stopPolling()
      jobId.value = ''
      job.value = null
      jobError.value = t('restore.job.notFoundExpired', { message: messageOf(err) })
    } else {
      jobError.value = t('restore.cancel.failed', { message: messageOf(err) })
      // 取消失败后作业仍在运行，恢复进度轮询。
      startPolling(500)
    }
  } finally {
    if (generation === jobGeneration) canceling.value = false
  }
}

function resetWizard(): void {
  jobGeneration += 1
  stopPolling()
  jobId.value = ''
  job.value = null
  jobError.value = ''
  submitting.value = false
  canceling.value = false
  stepError.value = ''
  taskId.value = ''
  customSource.value = null
  versions.value = []
  versionKey.value = ''
  versionError.value = ''
  deleteTarget.value = null
  deleting.value = false
  deleteError.value = ''
  targetDir.value = ''
  conflict.value = 'overwrite'
  scope.value = 'all'
  selectedPaths.value = []
  exportZip.value = false
  browserDownload.value = false
  step.value = 0
  scrollTop()
}

onMounted(() => {
  void loadTasks()
})

onBeforeUnmount(() => {
  disposed = true
  jobGeneration += 1
  stopPolling()
})
</script>

<template>
  <div class="wizard restore-page">
    <StepIndicator
      :steps="steps"
      :current="step"
      :disabled="navigationLocked"
      :aria-label="t('restore.stepsAria')"
      @select="goStep"
    />

    <div class="wizard-card">
      <div v-if="tasksError" class="inline-banner" role="alert">
        {{ t('restore.tasks.loadFailed', { message: tasksError }) }}
        <button
          type="button"
          class="link-btn"
          :disabled="tasksLoading"
          @click="loadTasks"
        >
          {{ tasksLoading ? t('restore.retrying') : t('restore.retry') }}
        </button>
      </div>
      <div v-if="stepError && step !== 2" class="inline-banner" role="alert">
        {{ stepError }}
      </div>

      <StepTask
        v-if="step === 0"
        v-model="taskId"
        :tasks="tasks"
        :loading="tasksLoading"
        :custom-source="customSource"
        :version-count="versions.length"
        :versions-loading="versionsLoading"
        @custom-source="customSource = $event"
      />
      <StepVersionContent
        v-else-if="step === 1"
        v-model:selected-key="versionKey"
        v-model:scope="scope"
        v-model:paths="selectedPaths"
        :versions="versions"
        :loading="versionsLoading"
        :error="versionError"
        :action-error="deleteError"
        :deleting-id="deletingVersionId"
        :task-id="taskId"
        :selected-version="selectedVersion"
        :deletable="!isCustomSource"
        @retry="loadVersions"
        @delete="requestDelete"
      />
      <StepTarget
        v-else-if="step === 2"
        v-model="targetDir"
        v-model:conflict="conflict"
        :source-path="selectedTask?.target_path ?? ''"
        :original-path="selectedTask?.source_path ?? ''"
        :error="stepError"
      />
      <StepConfirm
        v-else
        :task="selectedTask"
        :version="selectedVersion"
        :scope="scope"
        :paths="selectedPaths"
        :target-dir="targetDir.trim()"
        :conflict="conflict"
        :job="job"
        :job-error="jobError"
        :pending="pendingJob"
        v-model:export-zip="exportZip"
        v-model:browser-download="browserDownload"
        :backup-busy="backupBusy"
      />

      <div class="wizard-actions">
        <button
          v-if="step > 0"
          type="button"
          class="btn btn-ghost"
          :disabled="navigationLocked"
          @click="prev"
        >
          {{ t('restore.btn.prev') }}
        </button>
        <span class="spacer"></span>

        <template v-if="step < steps.length - 1">
          <button
            type="button"
            class="btn btn-primary"
            :disabled="navigationLocked || tasksLoading || (step === 0 && !taskReady)"
            @click="next"
          >
            {{ t('restore.btn.next') }}
          </button>
        </template>
        <template v-else>
          <button
            v-if="jobId === ''"
            type="button"
            class="btn btn-primary"
            :disabled="submitting || (backupBusy && !browserDownload)"
            :title="backupBusy && !browserDownload ? t('restore.busyTitle') : ''"
            @click="startJob"
          >
            {{ startButtonLabel }}
          </button>
          <button
            v-else-if="jobActive"
            type="button"
            class="btn btn-danger"
            :disabled="canceling"
            @click="cancelJob"
          >
            {{ canceling ? t('restore.btn.canceling') : t('restore.btn.cancelRestore') }}
          </button>
          <button v-else type="button" class="btn btn-primary" @click="resetWizard">
            {{ t('restore.btn.restart') }}
          </button>
        </template>
      </div>
    </div>

    <ConfirmDialog
      :open="deleteTarget !== null"
      :title="t('restore.delete.title')"
      :message="deleteMessage"
      :confirm-text="t('restore.delete.confirm')"
      danger
      :busy="deleting"
      @confirm="confirmDelete"
      @cancel="cancelDelete"
    />
  </div>
</template>
