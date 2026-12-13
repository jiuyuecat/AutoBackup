<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import {
  ApiError,
  cancelRepair,
  fetchOrphans,
  getRepairJob,
  startCleanup,
  startRebuild,
  startRepair,
} from '../api/client'
import type { CleanupMode } from '../api/client'
import type {
  OrphanReport,
  RepairJob,
  RepairMode,
  RepairReport,
} from '../api/types'
import { useDialogFocus } from '../composables/useDialogFocus'
import { messageOf } from '../stores/app'
import {
  formatBytes,
  formatDateTime,
  phaseLabel,
  progressPercent,
  simplifyWarning,
  statusInfo,
} from '../utils/format'
import { isTerminalJobStatus } from '../utils/restore'
import { t } from '../i18n'
import AppIcon from './AppIcon.vue'

const props = defineProps<{
  open: boolean
  taskId: string
}>()

const emit = defineEmits<{
  (e: 'close'): void
}>()

const POLL_INTERVAL_MS = 500
const RETRY_INTERVAL_MS = 1000
const DELETE_CONFIRM_MS = 2000
const OTHERS_DELETE_CONFIRM_MS = 4000
const MAX_AFFECTED_FILES = 200
const MAX_UNRECOVERABLE_FILES = 10
const MAX_BAD_VOLUMES = 20
const MAX_REPORT_ITEMS = 50
const ORPHAN_DISPLAY_LIMIT = 200

type VerifyMode = 'verify' | 'repair'

const job = ref<RepairJob | null>(null)
const jobId = ref('')
const starting = ref(false)
const canceling = ref(false)
const lost = ref(false)
const error = ref('')
const expandedDirs = ref<Set<string>>(new Set())
const orphans = ref<OrphanReport | null>(null)
const orphansLoading = ref(false)
const orphansError = ref('')
/** 未记录卷/其他文件列表默认只渲染前 200 条，避免误选大目录时卡死。 */
const showAllOrphans = ref(false)
/** 两组文件的删除确认各自独立，避免点错组时误删。 */
type DeleteConfirmGroup = 'items' | 'others'
const deleteConfirmGroup = ref<DeleteConfirmGroup | null>(null)
const lastCleanupMode = ref<CleanupMode | null>(null)
const dialogRef = ref<HTMLElement | null>(null)

let pollTimer: number | undefined
let deleteConfirmTimer: number | undefined
/** 每次打开/切换任务都递增，用来丢弃已过期的异步响应。 */
let session = 0
/** 同一作业内每次启动/取消轮询都递增，丢弃取消前发出的在途响应。 */
let jobGeneration = 0

const status = computed(() => statusInfo(job.value?.status))
const isActive = computed(() => {
  if (lost.value || job.value === null) return false
  return job.value.status === 'queued' || job.value.status === 'running'
})
const report = computed<RepairReport | null>(() => job.value?.report ?? null)
const MODE_KEYS: Record<RepairMode, string> = {
  verify: 'repair.verifyOnly',
  repair: 'repair.verifyAndRepair',
  rebuild: 'repair.rebuildIndex',
  cleanup: 'repair.modeCleanup',
}
const currentMode = computed<RepairMode>(
  () => report.value?.mode ?? job.value?.mode ?? 'repair',
)
const modeLabel = computed(() => t(MODE_KEYS[currentMode.value]))
const isOrphanJob = computed(
  () => job.value?.mode === 'rebuild' || job.value?.mode === 'cleanup',
)
const jobPhaseText = computed(() => {
  if (job.value?.mode === 'rebuild') return t('repair.rebuildIndex')
  if (job.value?.mode === 'cleanup') return t('repair.modeCleanup')
  return phaseLabel(job.value?.phase)
})
const rebuildReport = computed(() => job.value?.rebuild ?? null)
const cleanupReport = computed(() => job.value?.cleanup ?? null)
const cleanupTotal = computed(() => {
  const details = cleanupReport.value
  if (details === null) return 0
  return details.quarantined + details.deleted + details.skipped.length
})
const cleanupIsDelete = computed(() => {
  const details = cleanupReport.value
  if (details === null) return lastCleanupMode.value === 'delete'
  return (
    details.deleted > 0 ||
    (lastCleanupMode.value === 'delete' && details.quarantined === 0)
  )
})
/** 存在未记录 dlist 时服务端要求清理请求显式带上 allow_dlist。 */
const orphanHasDlist = computed(() => (orphans.value?.recoverable ?? 0) > 0)
/** 目标目录中不属于本任务有效卷的其他文件。 */
const orphanItems = computed(() => orphans.value?.items ?? [])
const otherFiles = computed(() => orphans.value?.others ?? [])
const visibleOrphanItems = computed(() =>
  showAllOrphans.value
    ? orphanItems.value
    : orphanItems.value.slice(0, ORPHAN_DISPLAY_LIMIT),
)
const visibleOtherFiles = computed(() =>
  showAllOrphans.value
    ? otherFiles.value
    : otherFiles.value.slice(0, ORPHAN_DISPLAY_LIMIT),
)
const orphanJobWarnings = computed(() => {
  const current = job.value
  if (current === null) return []
  const out = [...current.warnings]
  for (const warning of current.rebuild?.warnings ?? []) {
    if (!out.includes(warning)) out.push(warning)
  }
  return out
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

const summaryLine = computed(() => {
  const current = job.value
  if (current === null) return ''
  const checked = report.value?.volumes_checked ?? current.volumes_checked
  const repaired = report.value?.repaired_metadata.length ?? 0
  const params = {
    checked: formatCount(checked),
    bad: formatCount(summary.value.badVolumes),
  }
  if (repaired > 0) {
    return t('repair.summaryLineRepaired', { ...params, repaired: formatCount(repaired) })
  }
  return t('repair.summaryLine', params)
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

interface AffectedTreeNode {
  key: string
  name: string
  path: string
  isDir: boolean
  children: AffectedTreeNode[]
  fileCount: number
}

interface VisibleAffectedNode {
  node: AffectedTreeNode
  depth: number
}

function buildAffectedTree(paths: string[]): AffectedTreeNode[] {
  const root: AffectedTreeNode = {
    key: '',
    name: '',
    path: '',
    isDir: true,
    children: [],
    fileCount: 0,
  }
  for (const item of paths) {
    const parts = item.split(/[\\/]+/).filter(Boolean)
    let current = root
    let currentPath = ''
    parts.forEach((part, index) => {
      currentPath = currentPath === '' ? part : `${currentPath}/${part}`
      const isDir = index < parts.length - 1
      let node = current.children.find(
        (child) => child.name === part && child.isDir === isDir,
      )
      if (node === undefined) {
        node = {
          key: `${isDir ? 'd' : 'f'}:${currentPath}`,
          name: part,
          path: currentPath,
          isDir,
          children: [],
          fileCount: 0,
        }
        current.children.push(node)
      }
      current = node
    })
  }

  const finalize = (node: AffectedTreeNode): number => {
    node.children.sort((a, b) => {
      if (a.isDir !== b.isDir) return a.isDir ? -1 : 1
      return a.name.localeCompare(b.name, 'zh-CN')
    })
    if (!node.isDir) {
      node.fileCount = 1
      return 1
    }
    let total = 0
    for (const child of node.children) total += finalize(child)
    node.fileCount = total
    return total
  }
  finalize(root)
  return root.children
}

const affectedTree = computed(() => buildAffectedTree(affectedFiles.value))
const visibleAffectedNodes = computed<VisibleAffectedNode[]>(() => {
  const out: VisibleAffectedNode[] = []
  const walk = (nodes: AffectedTreeNode[], depth: number): void => {
    for (const node of nodes) {
      out.push({ node, depth })
      if (node.isDir && expandedDirs.value.has(node.path)) {
        walk(node.children, depth + 1)
      }
    }
  }
  walk(affectedTree.value, 0)
  return out
})

function toggleDir(path: string): void {
  const next = new Set(expandedDirs.value)
  if (next.has(path)) next.delete(path)
  else next.add(path)
  expandedDirs.value = next
}

function isDirOpen(path: string): boolean {
  return expandedDirs.value.has(path)
}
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

/** 警告展示：IO 类错误简化为“文件名：中文短因”，原文保留在 title 里。 */
const simplifiedReportWarnings = computed(() => reportWarnings.value.map(simplifyWarning))
const simplifiedJobWarnings = computed(() => jobWarnings.value.map(simplifyWarning))
const simplifiedOrphanJobWarnings = computed(() =>
  orphanJobWarnings.value.slice(0, MAX_REPORT_ITEMS).map(simplifyWarning),
)

/**
 * “仅校验”跑完（done）后允许直接在本弹窗启动修复。
 * 修复/重建/清理模式，或作业未到终态时不显示该按钮。
 */
const canRepairAfterVerify = computed(() => {
  const current = job.value
  return (
    current !== null &&
    current.status === 'done' &&
    current.mode === 'verify' &&
    !isActive.value &&
    !starting.value
  )
})

async function repairAfterVerify(): Promise<void> {
  if (!canRepairAfterVerify.value) return
  const mySession = session
  const taskId = props.taskId
  starting.value = true
  error.value = ''
  try {
    // 校验完成后直接修复：带上复用意图，后端会校验签名/TTL 后决定是否跳过
    // 整轮重扫；签名不匹配会自动回退到完整校验，行为对旧后端无影响。
    const started = await startRepair(taskId, 'repair', true)
    if (mySession !== session || !props.open) return
    applyStartedJob(started)
  } catch (err) {
    if (mySession !== session || !props.open) return
    error.value = t('repair.startRepairFailed', { msg: messageOf(err) })
  } finally {
    if (mySession === session) starting.value = false
  }
}

function formatCount(value: number): string {
  const n = Number(value)
  if (!Number.isFinite(n) || n <= 0) return '0'
  return n.toLocaleString('zh-CN')
}

function stopPolling(): void {
  if (pollTimer !== undefined) {
    window.clearTimeout(pollTimer)
    pollTimer = undefined
  }
}

function stopDeleteConfirm(): void {
  if (deleteConfirmTimer !== undefined) {
    window.clearTimeout(deleteConfirmTimer)
    deleteConfirmTimer = undefined
  }
  deleteConfirmGroup.value = null
}

function resetState(): void {
  session += 1
  jobGeneration += 1
  stopPolling()
  stopDeleteConfirm()
  job.value = null
  jobId.value = ''
  starting.value = false
  canceling.value = false
  lost.value = false
  error.value = ''
  expandedDirs.value = new Set()
  orphans.value = null
  orphansLoading.value = false
  orphansError.value = ''
  showAllOrphans.value = false
  lastCleanupMode.value = null
}

async function loadOrphans(): Promise<void> {
  const taskId = props.taskId
  if (taskId === '' || !props.open) return
  const mySession = session
  orphansLoading.value = true
  orphansError.value = ''
  try {
    const result = await fetchOrphans(taskId)
    if (mySession !== session || !props.open || props.taskId !== taskId) return
    orphans.value = result
  } catch (err) {
    if (mySession !== session || !props.open || props.taskId !== taskId) return
    orphans.value = null
    orphansError.value = t('repair.orphansFailed', { msg: messageOf(err) })
  } finally {
    if (mySession === session) orphansLoading.value = false
  }
}

function applyStartedJob(started: RepairJob): void {
  jobGeneration += 1
  job.value = started
  jobId.value = started.id
  if (isTerminalJobStatus(started.status)) {
    stopPolling()
  } else {
    schedulePoll(0)
  }
}

function schedulePoll(delay: number): void {
  stopPolling()
  const id = jobId.value
  const mySession = session
  const generation = jobGeneration
  if (id === '') return
  pollTimer = window.setTimeout(() => {
    pollTimer = undefined
    if (
      mySession !== session ||
      generation !== jobGeneration ||
      jobId.value !== id ||
      !props.open
    ) {
      return
    }
    void pollJob(mySession, generation)
  }, delay)
}

async function pollJob(mySession: number, generation: number): Promise<void> {
  const id = jobId.value
  if (id === '' || !props.open) return
  if (mySession !== session || generation !== jobGeneration) return
  try {
    const current = await getRepairJob(id)
    if (
      mySession !== session ||
      generation !== jobGeneration ||
      jobId.value !== id ||
      !props.open
    ) {
      return
    }
    job.value = current
    error.value = ''
    if (isTerminalJobStatus(current.status)) {
      stopPolling()
    } else {
      schedulePoll(POLL_INTERVAL_MS)
    }
  } catch (err) {
    if (
      mySession !== session ||
      generation !== jobGeneration ||
      jobId.value !== id ||
      !props.open
    ) {
      return
    }
    if (err instanceof ApiError && err.status === 404) {
      stopPolling()
      lost.value = true
      error.value = t('repair.jobGone', { msg: messageOf(err) })
      return
    }
    error.value = t('repair.pollFailed', { msg: messageOf(err) })
    schedulePoll(RETRY_INTERVAL_MS)
  }
}

async function begin(mode: VerifyMode): Promise<void> {
  if (starting.value || job.value !== null || jobId.value !== '') return
  stopDeleteConfirm()
  const mySession = session
  const taskId = props.taskId
  starting.value = true
  error.value = ''
  try {
    const started = await startRepair(taskId, mode)
    if (mySession !== session || !props.open) return
    applyStartedJob(started)
  } catch (err) {
    if (mySession !== session || !props.open) return
    error.value = t('repair.startVerifyFailed', { msg: messageOf(err) })
  } finally {
    if (mySession === session) starting.value = false
  }
}

async function beginRebuild(): Promise<void> {
  if (starting.value || job.value !== null || jobId.value !== '') return
  stopDeleteConfirm()
  const mySession = session
  const taskId = props.taskId
  starting.value = true
  error.value = ''
  try {
    const started = await startRebuild(taskId)
    if (mySession !== session || !props.open) return
    applyStartedJob(started)
  } catch (err) {
    if (mySession !== session || !props.open) return
    error.value = t('repair.startRebuildFailed', { msg: messageOf(err) })
  } finally {
    if (mySession === session) starting.value = false
  }
}

function requestDeleteGroup(group: DeleteConfirmGroup): void {
  if (starting.value || orphans.value === null) return
  if (deleteConfirmGroup.value === group) {
    void beginCleanup('delete', group)
    return
  }
  stopDeleteConfirm()
  deleteConfirmGroup.value = group
  deleteConfirmTimer = window.setTimeout(() => {
    deleteConfirmTimer = undefined
    deleteConfirmGroup.value = null
  }, group === 'others' ? OTHERS_DELETE_CONFIRM_MS : DELETE_CONFIRM_MS)
}

async function beginCleanup(
  mode: CleanupMode,
  group: DeleteConfirmGroup = 'items',
): Promise<void> {
  if (starting.value || job.value !== null || jobId.value !== '') return
  // 两组文件必须分开传参：只传 names 时服务端会清理全部未记录卷。
  const names =
    group === 'items' ? (orphans.value?.items.map((item) => item.name) ?? []) : []
  const others =
    group === 'others' ? (orphans.value?.others.map((item) => item.rel) ?? []) : []
  const targets = group === 'items' ? names : others
  if (targets.length === 0) return
  stopDeleteConfirm()
  lastCleanupMode.value = mode
  const mySession = session
  const taskId = props.taskId
  const allowDlist = group === 'items' && orphanHasDlist.value
  starting.value = true
  error.value = ''
  try {
    const started = await startCleanup(taskId, mode, names, others, allowDlist)
    if (mySession !== session || !props.open) return
    applyStartedJob(started)
  } catch (err) {
    if (mySession !== session || !props.open) return
    lastCleanupMode.value = null
    error.value = t('repair.startCleanupFailed', { msg: messageOf(err) })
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
  // 取消前的在途轮询可能带回过期的 running 快照，统一作废。
  jobGeneration += 1
  stopPolling()
  const generation = jobGeneration
  try {
    const updated = await cancelRepair(id)
    if (
      mySession !== session ||
      generation !== jobGeneration ||
      jobId.value !== id ||
      !props.open
    ) {
      return
    }
    job.value = updated
    if (isTerminalJobStatus(updated.status)) {
      stopPolling()
    } else {
      schedulePoll(250)
    }
  } catch (err) {
    if (
      mySession !== session ||
      generation !== jobGeneration ||
      jobId.value !== id ||
      !props.open
    ) {
      return
    }
    if (err instanceof ApiError && err.status === 404) {
      stopPolling()
      lost.value = true
      error.value = t('repair.jobGone', { msg: messageOf(err) })
    } else {
      error.value = t('repair.cancelFailed', { msg: messageOf(err) })
      // 取消失败后作业仍在运行，恢复进度轮询。
      schedulePoll(POLL_INTERVAL_MS)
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

// Escape 只在运行时被 requestClose 拦截；对话框打开时焦点落在“仅校验”上。
useDialogFocus({
  open: computed(() => props.open),
  dialog: dialogRef,
  onEscape: requestClose,
  initialFocus: '[data-autofocus]',
})

watch(
  [() => props.open, () => props.taskId],
  ([open, taskId], [wasOpen, previousTaskId]) => {
    if (!open) {
      jobGeneration += 1
      stopPolling()
      stopDeleteConfirm()
      return
    }
    if (!wasOpen || taskId !== previousTaskId) {
      resetState()
      void loadOrphans()
    }
  },
)

onMounted(() => {
  if (props.open) {
    resetState()
    void loadOrphans()
  }
})
onBeforeUnmount(() => {
  // 让仍在途的启动/轮询请求返回后直接丢弃，避免卸载后继续轮询。
  session += 1
  jobGeneration += 1
  stopPolling()
  stopDeleteConfirm()
})
</script>

<template>
  <Teleport to="body">
    <Transition name="dialog">
      <div v-if="open" class="modal-backdrop" @click.self="requestClose">
        <div
          ref="dialogRef"
          class="modal repair-modal"
          role="dialog"
          aria-modal="true"
          aria-labelledby="repair-dialog-title"
          tabindex="-1"
        >
          <div class="repair-head">
            <span class="repair-head-icon">
              <AppIcon name="shield" :size="18" />
            </span>
            <div class="repair-head-copy">
              <h3 id="repair-dialog-title" class="modal-title">{{ t('repair.title') }}</h3>
            </div>
            <span v-if="job" class="status-pill" :class="`tone-${status.tone}`">
              <span class="status-dot"></span>{{ status.label }}
            </span>
          </div>

          <div v-if="error" class="inline-banner" role="alert">{{ error }}</div>

          <template v-if="job === null">
            <div v-if="orphansError" class="inline-banner" role="alert">
              {{ orphansError }}
            </div>
            <div v-if="orphansError" class="repair-orphan-actions">
              <button
                type="button"
                class="btn btn-ghost btn-sm"
                :disabled="starting || orphansLoading"
                @click="loadOrphans"
              >
                {{ orphansLoading ? t('repair.analyzing') : t('repair.retryAnalyze') }}
              </button>
              <button
                type="button"
                class="btn btn-ghost btn-sm"
                :disabled="starting"
                @click="beginRebuild"
              >
                {{ t('repair.rebuildIndex') }}
              </button>
            </div>

            <div class="repair-options">
              <button
                type="button"
                class="repair-option"
                data-autofocus
                :disabled="starting"
                @click="begin('verify')"
              >
                <span class="repair-option-icon">
                  <AppIcon name="search" :size="20" />
                </span>
                <span class="repair-option-copy">
                  <span class="repair-option-title">{{ t('repair.verifyOnly') }}</span>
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
                    {{ t('repair.verifyAndRepair') }}
                    <span class="repair-recommend">{{ t('repair.recommended') }}</span>
                  </span>
                </span>
              </button>
            </div>

            <p v-if="starting" class="hint repair-starting">
              <AppIcon name="loader" :size="13" />
              {{ t('repair.startingVerify') }}
            </p>

            <p v-if="orphansLoading" class="hint repair-orphans-loading">
              {{ t('repair.analyzingOrphans') }}
            </p>

            <section
              v-if="orphanItems.length > 0"
              class="repair-orphans"
            >
              <h4 class="repair-orphans-title">
                {{ t('repair.orphanVolumes', { count: formatCount(orphanItems.length) }) }}
              </h4>
              <ul class="repair-orphan-list">
                <li
                  v-for="(item, index) in visibleOrphanItems"
                  :key="`${item.name}:${index}`"
                  class="repair-orphan-item"
                >
                  <span
                    class="tag repair-orphan-type"
                    :class="`repair-orphan-type-${item.type}`"
                  >
                    {{ item.type }}
                  </span>
                  <span class="repair-orphan-name" :title="item.name">{{ item.name }}</span>
                  <span class="repair-orphan-size">{{ formatBytes(item.size) }}</span>
                </li>
              </ul>

              <p
                v-if="orphanItems.length > ORPHAN_DISPLAY_LIMIT"
                class="hint repair-orphans-hint"
              >
                {{
                  t('repair.showingFirstItems', {
                    limit: ORPHAN_DISPLAY_LIMIT,
                    total: formatCount(orphanItems.length),
                  })
                }}
                <button type="button" class="link-btn" @click="showAllOrphans = !showAllOrphans">
                  {{ showAllOrphans ? t('repair.collapse') : t('repair.showAll') }}
                </button>
              </p>

              <p v-if="orphanHasDlist" class="hint repair-orphans-hint">
                {{ t('repair.orphanDlistHint') }}
              </p>

              <div class="repair-orphan-actions">
                <button
                  v-if="orphanHasDlist"
                  type="button"
                  class="btn btn-primary btn-sm"
                  :disabled="starting"
                  @click="beginRebuild"
                >
                  {{ t('repair.tryRebuild') }}
                </button>
                <button
                  type="button"
                  class="btn btn-ghost btn-sm"
                  :disabled="starting"
                  @click="beginCleanup('quarantine', 'items')"
                >
                  {{ t('repair.moveToQuarantine') }}
                </button>
                <button
                  type="button"
                  class="btn btn-danger btn-sm"
                  :disabled="starting"
                  @click="requestDeleteGroup('items')"
                >
                  {{ deleteConfirmGroup === 'items' ? t('repair.confirmDelete') : t('common.delete') }}
                </button>
              </div>
            </section>

            <section v-if="otherFiles.length > 0" class="repair-orphans">
              <h4 class="repair-orphans-title">
                {{ t('repair.otherFiles', { count: formatCount(otherFiles.length) }) }}
              </h4>
              <ul class="repair-orphan-list">
                <li
                  v-for="(item, index) in visibleOtherFiles"
                  :key="`${item.rel}:${index}`"
                  class="repair-orphan-item"
                >
                  <span
                    class="tag repair-orphan-type"
                    :class="`repair-orphan-type-${item.type}`"
                  >
                    {{ item.type }}
                  </span>
                  <span class="repair-orphan-name" :title="item.rel || item.name">
                    {{ item.rel || item.name }}
                  </span>
                  <span class="repair-orphan-size">{{ formatBytes(item.size) }}</span>
                </li>
              </ul>

              <p v-if="otherFiles.length > ORPHAN_DISPLAY_LIMIT" class="hint repair-orphans-hint">
                {{
                  t('repair.showingFirstItems', {
                    limit: ORPHAN_DISPLAY_LIMIT,
                    total: formatCount(otherFiles.length),
                  })
                }}
                <button type="button" class="link-btn" @click="showAllOrphans = !showAllOrphans">
                  {{ showAllOrphans ? t('repair.collapse') : t('repair.showAll') }}
                </button>
              </p>

              <p class="hint repair-orphans-hint">
                {{ t('repair.otherFilesHint') }}
              </p>

              <div class="repair-orphan-actions">
                <button
                  type="button"
                  class="btn btn-ghost btn-sm"
                  :disabled="starting"
                  @click="beginCleanup('quarantine', 'others')"
                >
                  {{ t('repair.moveToQuarantine') }}
                </button>
                <button
                  type="button"
                  class="btn btn-danger btn-sm"
                  :disabled="starting"
                  @click="requestDeleteGroup('others')"
                >
                  {{ deleteConfirmGroup === 'others' ? t('repair.confirmDelete') : t('common.delete') }}
                </button>
              </div>
            </section>

            <div class="modal-actions">
              <button type="button" class="btn btn-ghost" :disabled="starting" @click="close">
                {{ t('common.cancel') }}
              </button>
            </div>
          </template>

          <template v-else>
            <div v-if="isActive" class="repair-running">
              <div class="repair-running-head">
                <span class="repair-phase">
                  <AppIcon name="loader" :size="14" />
                  {{ jobPhaseText }}
                </span>
                <span v-if="!isOrphanJob" class="hint">{{ modeLabel }}</span>
              </div>

              <div
                v-if="!isOrphanJob && percent !== null"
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
                :aria-valuetext="isOrphanJob ? t('repair.progressJob') : t('repair.progressVerify')"
              >
                <div class="progress-fill"></div>
              </div>

              <div v-if="!isOrphanJob" class="repair-running-stats">
                <span>
                  {{
                    t('repair.volumes', {
                      done: formatCount(job.volumes_checked),
                      total: job.volumes_total > 0 ? formatCount(job.volumes_total) : '—',
                    })
                  }}
                </span>
                <span>
                  {{
                    t('repair.blocks', {
                      done: formatCount(job.blocks_checked),
                      total: job.blocks_total > 0 ? formatCount(job.blocks_total) : '—',
                    })
                  }}
                </span>
                <span>{{ t('repair.recoveredBlocks', { count: formatCount(job.blocks_recovered) }) }}</span>
                <span v-if="job.warnings.length > 0" class="repair-running-warn">
                  {{ t('repair.warningsCount', { count: formatCount(job.warnings.length) }) }}
                </span>
              </div>

              <div v-if="!isOrphanJob && job.bad_volumes > 0" class="repair-bad-hint">
                <AppIcon name="alert" :size="13" />
                {{ t('repair.badVolumesFound', { count: formatCount(job.bad_volumes) }) }}
              </div>

              <div v-if="!isOrphanJob" class="repair-current">
                {{ t('repair.currentVolume') }}
                <span class="repair-mono">{{ job.current_volume || '—' }}</span>
              </div>
            </div>

            <div v-else class="repair-result">
              <template v-if="isOrphanJob">
                <p v-if="job.status === 'error'" class="repair-message repair-message-err">
                  <AppIcon name="x-circle" :size="16" />
                  {{ job.error || t('repair.jobFailed') }}
                </p>
                <p v-else-if="job.status === 'cancelled'" class="repair-message">
                  {{ t('repair.jobCancelled') }}
                </p>
                <template v-else-if="job.status === 'done'">
                  <template v-if="job.mode === 'rebuild'">
                    <p v-if="rebuildReport" class="repair-message repair-message-ok">
                      <AppIcon name="check-circle" :size="16" />
                      {{
                        t('repair.rebuildDone', {
                          versions: formatCount(rebuildReport.versions),
                          files: formatCount(rebuildReport.files),
                        })
                      }}
                    </p>
                    <p v-else class="repair-message repair-message-ok">
                      <AppIcon name="check-circle" :size="16" />
                      {{ t('repair.rebuildDoneSimple') }}
                    </p>
                    <p v-if="rebuildReport?.index_backup" class="hint repair-backup-path">
                      {{ t('repair.oldIndexBackup') }}
                      <span class="repair-mono">{{ rebuildReport.index_backup }}</span>
                    </p>
                  </template>
                  <template v-else>
                    <p v-if="cleanupReport === null" class="repair-message repair-message-ok">
                      <AppIcon name="check-circle" :size="16" />
                      {{ t('repair.cleanupDone') }}
                    </p>
                    <p
                      v-else-if="cleanupIsDelete"
                      class="repair-message repair-message-ok"
                    >
                      <AppIcon name="check-circle" :size="16" />
                      {{
                        t('repair.deletedCount', {
                          deleted: formatCount(cleanupReport.deleted),
                          total: formatCount(cleanupTotal),
                        })
                      }}
                    </p>
                    <p v-else class="repair-message repair-message-ok">
                      <AppIcon name="check-circle" :size="16" />
                      {{
                        t('repair.quarantinedCount', {
                          quarantined: formatCount(cleanupReport.quarantined),
                          total: formatCount(cleanupTotal),
                        })
                      }}
                      <span class="repair-mono">
                        {{ cleanupReport.quarantine_dir || '—' }}
                      </span>
                    </p>

                    <section
                      v-if="cleanupReport !== null && cleanupReport.skipped.length > 0"
                      class="repair-section"
                    >
                      <h4 class="repair-section-title">
                        {{ t('repair.skipped', { count: formatCount(cleanupReport.skipped.length) }) }}
                      </h4>
                      <ul class="repair-file-list">
                        <li
                          v-for="(name, index) in cleanupReport.skipped"
                          :key="index"
                          class="repair-mono"
                        >
                          {{ name }}
                        </li>
                      </ul>
                    </section>
                  </template>

                  <section v-if="orphanJobWarnings.length > 0" class="repair-section">
                    <h4 class="repair-section-title repair-section-title-warn">
                      {{ t('repair.warningsTitle', { count: formatCount(orphanJobWarnings.length) }) }}
                    </h4>
                    <ul class="warning-list">
                      <li
                        v-for="(warning, index) in simplifiedOrphanJobWarnings"
                        :key="index"
                        :title="warning.original"
                      >
                        {{ warning.text }}
                      </li>
                    </ul>
                    <p v-if="orphanJobWarnings.length > MAX_REPORT_ITEMS" class="hint">
                      {{ t('repair.showingFirstWarnings', { limit: MAX_REPORT_ITEMS }) }}
                    </p>
                  </section>
                </template>
              </template>

              <template v-else>
                <p v-if="job.status === 'cancelled'" class="repair-message">
                  {{ t('repair.cancelledPartial') }}
                </p>
                <p
                  v-if="job.status !== 'error'"
                  class="repair-message"
                  :class="summary.badVolumes > 0 ? 'repair-message-warn' : 'repair-message-ok'"
                >
                  <AppIcon
                    :name="summary.badVolumes > 0 ? 'alert' : 'check-circle'"
                    :size="16"
                  />
                  {{ summaryLine }}
                </p>
                <div class="repair-summary">
                  <div class="repair-stat">
                    <span
                      class="repair-stat-num"
                      :class="{ 'repair-stat-warn': summary.badVolumes > 0 }"
                    >
                      {{ formatCount(summary.badVolumes) }}
                    </span>
                    <span class="repair-stat-label">{{ t('repair.statBadVolumes') }}</span>
                  </div>
                  <div class="repair-stat">
                    <span class="repair-stat-num">
                      {{ formatCount(summary.affectedFiles) }}
                    </span>
                    <span class="repair-stat-label">{{ t('repair.statAffectedFiles') }}</span>
                  </div>
                  <div class="repair-stat">
                    <span class="repair-stat-num">
                      {{ formatCount(summary.affectedVersions) }}
                    </span>
                    <span class="repair-stat-label">{{ t('repair.statAffectedVersions') }}</span>
                  </div>
                  <div class="repair-stat">
                    <span class="repair-stat-num">
                      {{ formatCount(summary.recoveredBlocks) }}
                    </span>
                    <span class="repair-stat-label">{{ t('repair.statRecoveredBlocks') }}</span>
                  </div>
                  <div class="repair-stat">
                    <span
                      class="repair-stat-num"
                      :class="{ 'repair-stat-err': summary.unrecoveredBlocks > 0 }"
                    >
                      {{ formatCount(summary.unrecoveredBlocks) }}
                    </span>
                    <span class="repair-stat-label">{{ t('repair.statUnrecoveredBlocks') }}</span>
                  </div>
                </div>

              <template v-if="report">
                <section v-if="report.bad_volumes.length > 0" class="repair-section">
                  <h4 class="repair-section-title">{{ t('repair.badVolumeDetail') }}</h4>
                  <ul class="repair-bad-list">
                    <li v-for="(volume, index) in badVolumes" :key="index">
                      <div class="repair-bad-head">
                        <span v-if="volume.problem" class="repair-bad-problem">
                          {{ volume.problem }}
                        </span>
                        <span class="repair-mono">{{ volume.name }}</span>
                        <span v-if="volume.type" class="tag repair-bad-type">
                          {{ volume.type }}
                        </span>
                        <span class="hint">
                          {{
                            t('repair.volumeBlocks', {
                              blocks: formatCount(volume.blocks),
                              files: formatCount(volume.affected_files),
                            })
                          }}
                        </span>
                      </div>
                    </li>
                  </ul>
                  <p v-if="badVolumesTruncated" class="hint">
                    {{
                      t('repair.showingFirstBadVolumes', {
                        limit: MAX_BAD_VOLUMES,
                        total: formatCount(summary.badVolumes),
                      })
                    }}
                  </p>
                </section>

                <section v-if="report.affected_versions.length > 0" class="repair-section">
                  <h4 class="repair-section-title">
                    {{ t('repair.affectedVersions', { count: formatCount(report.affected_versions.length) }) }}
                  </h4>
                  <div class="repair-chips">
                    <span
                      v-for="(version, index) in report.affected_versions"
                      :key="index"
                      class="repair-chip"
                    >
                      {{ formatDateTime(version) }}
                    </span>
                  </div>
                </section>

                <section v-if="report.affected_files.length > 0" class="repair-section">
                  <h4 class="repair-section-title">
                    {{ t('repair.affectedFiles', { count: formatCount(summary.affectedFiles) }) }}
                  </h4>
                  <ul class="repair-file-tree">
                    <li
                      v-for="item in visibleAffectedNodes"
                      :key="item.node.key"
                      class="repair-tree-item"
                    >
                      <button
                        v-if="item.node.isDir"
                        type="button"
                        class="repair-tree-row repair-tree-dir"
                        :style="{ paddingLeft: `${6 + item.depth * 16}px` }"
                        :aria-expanded="isDirOpen(item.node.path)"
                        :title="item.node.path"
                        @click="toggleDir(item.node.path)"
                      >
                        <AppIcon
                          name="chevron-down"
                          :size="12"
                          class="repair-tree-chevron"
                          :class="{ open: isDirOpen(item.node.path) }"
                        />
                        <AppIcon name="folder" :size="13" class="repair-tree-icon" />
                        <span class="repair-tree-name">{{ item.node.name }}</span>
                        <span class="repair-tree-count">{{ item.node.fileCount }}</span>
                      </button>
                      <div
                        v-else
                        class="repair-tree-row repair-tree-file"
                        :style="{ paddingLeft: `${24 + item.depth * 16}px` }"
                        :title="item.node.path"
                      >
                        <AppIcon name="file" :size="12" class="repair-tree-icon" />
                        <span class="repair-tree-name">{{ item.node.name }}</span>
                      </div>
                    </li>
                  </ul>
                  <p v-if="affectedFilesTruncated" class="hint">
                    {{
                      t('repair.showingFirstItems', {
                        limit: MAX_AFFECTED_FILES,
                        total: formatCount(summary.affectedFiles),
                      })
                    }}
                  </p>
                </section>

                <section
                  v-if="report.unrecoverable_files.length > 0"
                  class="repair-section"
                >
                  <h4 class="repair-section-title repair-section-title-err">
                    {{ t('repair.unrecoverableFiles', { count: formatCount(report.unrecoverable_files.length) }) }}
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
                    {{
                      t('repair.showingFirstItems', {
                        limit: MAX_UNRECOVERABLE_FILES,
                        total: formatCount(report.unrecoverable_files.length),
                      })
                    }}
                  </p>
                </section>

                <section v-if="report.warnings.length > 0" class="repair-section">
                  <h4 class="repair-section-title repair-section-title-warn">
                    {{ t('repair.warningsTitle', { count: formatCount(report.warnings.length) }) }}
                  </h4>
                  <ul class="warning-list">
                    <li
                      v-for="(warning, index) in simplifiedReportWarnings"
                      :key="index"
                      :title="warning.original"
                    >
                      {{ warning.text }}
                    </li>
                  </ul>
                  <p v-if="reportWarnings.length < report.warnings.length" class="hint">
                    {{ t('repair.showingFirstWarnings', { limit: MAX_REPORT_ITEMS }) }}
                  </p>
                </section>

                <section v-if="report.errors.length > 0" class="repair-section">
                  <h4 class="repair-section-title repair-section-title-err">
                    {{ t('repair.errorsTitle', { count: formatCount(report.errors.length) }) }}
                  </h4>
                  <ul class="repair-error-list">
                    <li v-for="(item, index) in reportErrors" :key="index">{{ item }}</li>
                  </ul>
                  <p v-if="reportErrors.length < report.errors.length" class="hint">
                    {{ t('repair.showingFirstErrors', { limit: MAX_REPORT_ITEMS }) }}
                  </p>
                </section>
              </template>
              <template v-else>
                <section v-if="job.warnings.length > 0" class="repair-section">
                  <h4 class="repair-section-title repair-section-title-warn">
                    {{ t('repair.warningsTitle', { count: formatCount(job.warnings.length) }) }}
                  </h4>
                  <ul class="warning-list">
                    <li
                      v-for="(warning, index) in simplifiedJobWarnings"
                      :key="index"
                      :title="warning.original"
                    >
                      {{ warning.text }}
                    </li>
                  </ul>
                  <p v-if="jobWarnings.length < job.warnings.length" class="hint">
                    {{ t('repair.showingFirstWarnings', { limit: MAX_REPORT_ITEMS }) }}
                  </p>
                </section>
                <p v-if="job.status === 'done'" class="hint">
                  {{ t('repair.noReport') }}
                </p>
              </template>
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
                {{ canceling ? t('repair.canceling') : t('repair.cancelJob') }}
              </button>
              <button
                type="button"
                class="btn"
                :class="canRepairAfterVerify ? 'btn-ghost' : 'btn-primary'"
                @click="close"
              >
                {{ t('common.close') }}
              </button>
              <button
                v-if="canRepairAfterVerify"
                type="button"
                class="btn btn-primary"
                :disabled="starting"
                @click="repairAfterVerify"
              >
                {{ starting ? t('repair.starting') : t('repair.repair') }}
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

/* 无按钮可聚焦时焦点落在容器上，保持原视觉不出现描边。 */
.repair-modal:focus {
  outline: none;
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

.repair-options {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
  margin-top: 14px;
}

.repair-option {
  display: flex;
  align-items: center;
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

.repair-orphans-loading {
  margin-top: 12px;
}

.repair-orphans {
  margin-top: 16px;
  padding-top: 13px;
  border-top: 1px solid var(--border-soft);
}

.repair-orphans-title {
  margin: 0 0 8px;
  color: var(--text);
  font-size: 12px;
  font-weight: 600;
}

.repair-orphan-list {
  display: flex;
  flex-direction: column;
  gap: 5px;
  max-height: 180px;
  margin: 0;
  padding: 0;
  overflow-y: auto;
  list-style: none;
}

.repair-orphan-item {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
  padding: 5px 9px;
  border: 1px solid var(--border-soft);
  border-left: 3px solid var(--warn);
  border-radius: 0 4px 4px 0;
  background: var(--panel-2);
  font-size: 11.5px;
}

.repair-orphan-type {
  flex-shrink: 0;
  margin-top: 0;
  font-family: var(--mono);
}

.repair-orphan-type-dlist {
  border-color: rgba(226, 106, 106, 0.45);
  color: var(--err);
}

.repair-orphan-type-dblock {
  border-color: rgba(74, 158, 255, 0.45);
  color: var(--accent-2);
}

.repair-orphan-type-dindex {
  background: var(--panel);
  color: var(--muted);
}

.repair-orphan-type-other {
  background: var(--panel);
  border-color: var(--border);
  color: var(--muted);
}

.repair-orphan-name {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  font-family: var(--mono);
  text-overflow: ellipsis;
  white-space: nowrap;
}

.repair-orphan-size {
  flex-shrink: 0;
  color: var(--muted);
  font-size: 10.5px;
}

.repair-orphans-hint {
  margin: 8px 0 0;
}

.repair-orphan-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 7px;
  margin-top: 9px;
}

.repair-backup-path {
  margin: 0 0 8px;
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

.repair-section {
  margin-top: 13px;
}

.repair-section-title {
  margin: 0 0 7px;
  color: var(--text);
  font-size: 12px;
  font-weight: 600;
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
  flex-shrink: 0;
  color: var(--err);
  font-size: 11px;
  white-space: nowrap;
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

.repair-file-tree {
  display: flex;
  flex-direction: column;
  gap: 4px;
  max-height: 220px;
  margin: 0;
  padding: 0;
  overflow-y: auto;
  list-style: none;
}

.repair-tree-item {
  min-width: 0;
}

.repair-tree-row {
  display: flex;
  align-items: center;
  gap: 6px;
  width: 100%;
  min-height: 28px;
  padding: 4px 8px;
  border: 0;
  border-left: 3px solid var(--accent);
  border-radius: 0 3px 3px 0;
  background: var(--panel-2);
  color: var(--text);
  font-size: 11.5px;
  text-align: left;
}

.repair-tree-dir {
  cursor: pointer;
}

.repair-tree-dir:hover {
  background: var(--panel-3, #2b2b2f);
}

.repair-tree-chevron {
  flex-shrink: 0;
  color: var(--muted);
  transform: rotate(-90deg);
  transition: transform 0.15s ease;
}

.repair-tree-chevron.open {
  transform: rotate(0);
}

.repair-tree-icon {
  flex-shrink: 0;
  color: var(--muted);
}

.repair-tree-dir .repair-tree-icon {
  color: var(--accent-2);
}

.repair-tree-name {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.repair-tree-count {
  flex-shrink: 0;
  margin-left: auto;
  color: var(--muted);
  font-size: 10.5px;
}

.repair-tree-file {
  color: var(--text);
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
