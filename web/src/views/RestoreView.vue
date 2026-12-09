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
import StepContent from '../components/restore/StepContent.vue'
import StepTarget from '../components/restore/StepTarget.vue'
import StepTask from '../components/restore/StepTask.vue'
import StepVersion from '../components/restore/StepVersion.vue'
import { messageOf } from '../stores/app'
import {
  isAbsoluteRestorePath,
  isTerminalJobStatus,
  versionKeyOf,
  versionTitle,
} from '../utils/restore'

const steps = [
  { key: 'task', label: '任务', desc: '选择备份任务' },
  { key: 'version', label: '版本', desc: '选择恢复点' },
  { key: 'content', label: '内容', desc: '整版本或选择' },
  { key: 'target', label: '目标', desc: '目录与冲突' },
  { key: 'run', label: '执行', desc: '确认与进度' },
]

const route = useRoute()

function queryTaskId(): string {
  return typeof route.query.task === 'string' ? route.query.task : ''
}

const tasks = ref<TaskDTO[]>([])
const tasksLoading = ref(false)
const tasksError = ref('')
const taskId = ref(queryTaskId())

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

const submitting = ref(false)
const jobId = ref('')
const job = ref<RestoreJob | null>(null)
const jobError = ref('')
const canceling = ref(false)

let pollTimer: number | undefined
let versionRequest = 0

const selectedTask = computed(
  () => tasks.value.find((task) => task.id === taskId.value) ?? null,
)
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
const deletingVersionId = computed(() =>
  deleting.value && deleteTarget.value !== null ? deleteTarget.value.id : null,
)
const deleteMessage = computed(() => {
  const target = deleteTarget.value
  if (target === null) return ''
  return `确定删除版本 ${versionTitle(target)}？该版本独占且不再被其它版本引用的数据块会被清理，操作不可撤销。`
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
  if (deleting.value || version.kind !== 'incremental') return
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
    deleteError.value = `删除版本失败：${messageOf(err)}`
  } finally {
    deleting.value = false
  }
}

function validateStep(index: number): string {
  if (index === 0) {
    return taskId.value === '' ? '请选择要恢复的任务。' : ''
  }
  if (index === 1) {
    if (selectedVersion.value !== null) return ''
    return versionsLoading.value ? '版本列表仍在加载，请稍候。' : '请选择要恢复的版本。'
  }
  if (index === 2) {
    // incremental 未勾选路径时服务端按整版本处理，界面已给出提示。
    return ''
  }
  if (index === 3) {
    const dir = targetDir.value.trim()
    if (dir === '') return '请输入恢复目标目录。'
    if (!isAbsoluteRestorePath(dir)) {
      return '恢复目标必须是绝对路径：Windows 盘符（如 D:\\restore）或 / 开头。'
    }
    return ''
  }
  return ''
}

function validateAll(): boolean {
  for (let index = 0; index < 4; index += 1) {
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
  const message = validateStep(step.value)
  if (message !== '') {
    stepError.value = message
    return
  }
  stepError.value = ''
  if (step.value < steps.length - 1) {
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
  if (index < 0 || index >= steps.length || index === step.value) return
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
  }
  if (version.kind === 'full') {
    payload.version = version.name
    return payload
  }
  payload.version_id = version.id
  payload.paths = scope.value === 'selected' ? [...selectedPaths.value] : []
  return payload
}

function startPolling(delay: number): void {
  stopPolling()
  pollTimer = window.setTimeout(() => {
    pollTimer = undefined
    void pollJob()
  }, delay)
}

function stopPolling(): void {
  if (pollTimer !== undefined) {
    window.clearTimeout(pollTimer)
    pollTimer = undefined
  }
}

async function pollJob(): Promise<void> {
  const id = jobId.value
  if (id === '') return
  try {
    const current = await getRestoreJob(id)
    if (jobId.value !== id) return
    job.value = current
    jobError.value = ''
    if (!isTerminalJobStatus(current.status)) {
      startPolling(500)
    }
  } catch (err) {
    if (jobId.value !== id) return
    if (err instanceof ApiError && err.status === 404) {
      stopPolling()
      jobId.value = ''
      job.value = null
      jobError.value = `恢复任务不存在或已过期：${messageOf(err)}`
      return
    }
    jobError.value = `获取恢复进度失败：${messageOf(err)}`
    startPolling(1000)
  }
}

async function startJob(): Promise<void> {
  if (submitting.value || jobId.value !== '') return
  if (!validateAll()) return
  const payload = buildPayload()
  if (payload === null) {
    step.value = 1
    stepError.value = '请选择要恢复的版本。'
    return
  }
  submitting.value = true
  stepError.value = ''
  jobError.value = ''
  try {
    const id = await startRestore(taskId.value, payload)
    jobId.value = id
    job.value = null
    step.value = steps.length - 1
    scrollTop()
    startPolling(0)
  } catch (err) {
    stepError.value = `启动恢复失败：${messageOf(err)}`
  } finally {
    submitting.value = false
  }
}

async function cancelJob(): Promise<void> {
  if (!jobActive.value || canceling.value) return
  canceling.value = true
  jobError.value = ''
  try {
    await cancelRestore(jobId.value)
    startPolling(250)
  } catch (err) {
    if (err instanceof ApiError && err.status === 404) {
      stopPolling()
      jobId.value = ''
      job.value = null
      jobError.value = `恢复任务不存在或已过期：${messageOf(err)}`
    } else {
      jobError.value = `取消恢复失败：${messageOf(err)}`
    }
  } finally {
    canceling.value = false
  }
}

function resetWizard(): void {
  stopPolling()
  jobId.value = ''
  job.value = null
  jobError.value = ''
  submitting.value = false
  canceling.value = false
  stepError.value = ''
  taskId.value = ''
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
  step.value = 0
  scrollTop()
}

onMounted(() => {
  void loadTasks()
})

onBeforeUnmount(() => {
  stopPolling()
})
</script>

<template>
  <div class="wizard restore-page">
    <StepIndicator
      :steps="steps"
      :current="step"
      :disabled="navigationLocked"
      aria-label="恢复步骤"
      @select="goStep"
    />

    <div class="card wizard-card">
      <div class="card-h">
        <div class="card-title-group">
          <h2>恢复向导</h2>
          <span class="hint">第 {{ step + 1 }} 步 · {{ steps[step].label }}</span>
        </div>
        <span class="hint">{{ step + 1 }} / {{ steps.length }}</span>
      </div>

      <div v-if="stepError && step !== 3" class="inline-banner" role="alert">
        {{ stepError }}
      </div>

      <StepTask
        v-if="step === 0"
        v-model="taskId"
        :tasks="tasks"
        :loading="tasksLoading"
        :error="tasksError"
        @retry="loadTasks"
      />
      <StepVersion
        v-else-if="step === 1"
        v-model:selected-key="versionKey"
        :versions="versions"
        :loading="versionsLoading"
        :error="versionError"
        :action-error="deleteError"
        :deleting-id="deletingVersionId"
        @retry="loadVersions"
        @delete="requestDelete"
      />
      <StepContent
        v-else-if="step === 2 && selectedVersion"
        v-model:scope="scope"
        v-model:paths="selectedPaths"
        :task-id="taskId"
        :version="selectedVersion"
      />
      <div v-else-if="step === 2" class="empty">请先在“版本”步骤选择要恢复的版本。</div>
      <StepTarget
        v-else-if="step === 3"
        v-model="targetDir"
        v-model:conflict="conflict"
        :backup-target="selectedTask?.target_path ?? ''"
        :source-path="selectedTask?.source_path ?? ''"
        :export-href="exportHref"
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
      />

      <div class="wizard-actions">
        <button
          v-if="step > 0"
          type="button"
          class="btn btn-ghost"
          :disabled="navigationLocked"
          @click="prev"
        >
          上一步
        </button>
        <span class="spacer"></span>

        <template v-if="step < steps.length - 1">
          <button
            type="button"
            class="btn btn-primary"
            :disabled="navigationLocked || tasksLoading"
            @click="next"
          >
            下一步
          </button>
        </template>
        <template v-else>
          <button
            v-if="jobId === ''"
            type="button"
            class="btn btn-primary"
            :disabled="submitting"
            @click="startJob"
          >
            {{ submitting ? '提交中…' : '开始恢复' }}
          </button>
          <button
            v-else-if="jobActive"
            type="button"
            class="btn btn-danger"
            :disabled="canceling"
            @click="cancelJob"
          >
            {{ canceling ? '正在取消…' : '取消恢复' }}
          </button>
          <button v-else type="button" class="btn btn-primary" @click="resetWizard">
            重新开始
          </button>
        </template>
      </div>
    </div>

    <ConfirmDialog
      :open="deleteTarget !== null"
      title="删除版本"
      :message="deleteMessage"
      confirm-text="删除"
      danger
      :busy="deleting"
      @confirm="confirmDelete"
      @cancel="cancelDelete"
    />
  </div>
</template>
