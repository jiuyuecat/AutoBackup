<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { scanRestoreSource } from '../../api/client'
import type { CustomSourceInfo, TaskDTO } from '../../api/types'
import { t } from '../../i18n'
import { messageOf } from '../../stores/app'
import { statusInfo, typeLabel } from '../../utils/format'
import FsPicker from '../FsPicker.vue'

type RestoreMode = 'registered' | 'custom'

const props = withDefaults(
  defineProps<{
    tasks: TaskDTO[]
    modelValue: string
    loading: boolean
    /** 父组件保存的扫描结果；从版本步返回时用于恢复自定义模式。 */
    customSource?: CustomSourceInfo | null
    /** 父组件已加载的版本数，用于扫描成功后的摘要。 */
    versionCount?: number
    versionsLoading?: boolean
  }>(),
  {
    customSource: null,
    versionCount: 0,
    versionsLoading: false,
  },
)

const emit = defineEmits<{
  (event: 'update:modelValue', value: string): void
  (event: 'custom-source', source: CustomSourceInfo): void
}>()

const initialSource = props.customSource ?? null
const restoredCustom =
  initialSource !== null && props.modelValue === `custom:${initialSource.id}`
const mode = ref<RestoreMode>(restoredCustom ? 'custom' : 'registered')
const source = ref<CustomSourceInfo | null>(restoredCustom ? initialSource : null)
const pathInput = ref(
  restoredCustom && initialSource !== null ? initialSource.path : '',
)
const scanning = ref(false)
const scanError = ref('')
const pickerOpen = ref(false)

let scanSeq = 0
let scanController: AbortController | null = null

const selected = computed(() => props.tasks.find((task) => task.id === props.modelValue) ?? null)
const selectedStatus = computed(() => statusInfo(selected.value?.status))
const sourceKindLabel = computed(() =>
  source.value?.kind === 'incremental'
    ? t('restore.source.kind.incremental')
    : t('restore.source.kind.full'),
)
const showVersionCount = computed(
  () => !props.versionsLoading && props.versionCount > 0,
)

function onChange(event: Event): void {
  const target = event.target
  emit('update:modelValue', target instanceof HTMLSelectElement ? target.value : '')
}

function abortScan(): void {
  scanSeq += 1
  if (scanController !== null) {
    scanController.abort()
    scanController = null
  }
  scanning.value = false
}

function setMode(next: RestoreMode): void {
  if (next === mode.value) return
  abortScan()
  pickerOpen.value = false
  source.value = null
  scanError.value = ''
  if (next === 'registered') pathInput.value = ''
  if (props.modelValue !== '') emit('update:modelValue', '')
  mode.value = next
}

function onPathInput(event: Event): void {
  const target = event.target
  pathInput.value = target instanceof HTMLInputElement ? target.value : ''
  abortScan()
  scanError.value = ''
  if (source.value !== null || props.modelValue !== '') {
    source.value = null
    if (props.modelValue !== '') emit('update:modelValue', '')
  }
}

async function runScan(rawPath: string): Promise<void> {
  const path = rawPath.trim()
  if (path === '' || scanning.value) return

  abortScan()
  const seq = scanSeq
  const controller = new AbortController()
  scanController = controller
  scanning.value = true
  scanError.value = ''
  source.value = null
  if (props.modelValue !== '') {
    emit('update:modelValue', '')
    // 等父组件处理清空后再继续，避免极快的扫描把两次变更合并成同一值。
    await nextTick()
    if (seq !== scanSeq) return
  }

  try {
    const info = await scanRestoreSource(path, controller.signal)
    if (seq !== scanSeq) return
    source.value = info
    pathInput.value = info.path || path
    emit('custom-source', info)
    emit('update:modelValue', `custom:${info.id}`)
  } catch (err) {
    if (seq !== scanSeq) return
    if (!(err instanceof DOMException && err.name === 'AbortError')) {
      scanError.value = messageOf(err)
    }
  } finally {
    if (seq === scanSeq) {
      scanning.value = false
      scanController = null
    }
  }
}

function onPick(path: string): void {
  pickerOpen.value = false
  pathInput.value = path
  abortScan()
  void runScan(path)
}

watch(
  () => props.modelValue,
  (value) => {
    // 父组件切到已注册任务（如路由 ?task=）时退出自定义模式。
    if (mode.value !== 'custom') return
    if (value === '' || value.startsWith('custom:')) return
    abortScan()
    source.value = null
    scanError.value = ''
    pathInput.value = ''
    mode.value = 'registered'
  },
)

onBeforeUnmount(() => {
  scanSeq += 1
  scanController?.abort()
})
</script>

<template>
  <div class="step-body">
    <div
      class="radio-cards radio-cards-task-type"
      :class="{ 'is-incremental': mode === 'custom' }"
      role="radiogroup"
      :aria-label="t('restore.source.aria')"
    >
      <span class="task-type-thumb" aria-hidden="true"></span>
      <label class="radio-card" :class="{ active: mode === 'registered' }">
        <input
          type="radio"
          name="restore-source-mode"
          value="registered"
          :checked="mode === 'registered'"
          @change="setMode('registered')"
        />
        <span class="radio-title">{{ t('restore.source.registered') }}</span>
      </label>
      <label class="radio-card" :class="{ active: mode === 'custom' }">
        <input
          type="radio"
          name="restore-source-mode"
          value="custom"
          :checked="mode === 'custom'"
          @change="setMode('custom')"
        />
        <span class="radio-title">{{ t('restore.source.custom') }}</span>
      </label>
    </div>

    <div v-if="mode === 'registered'" class="field">
      <label class="field-label" for="field-restore-task">{{ t('restore.task.selectLabel') }}</label>
      <select
        id="field-restore-task"
        class="text-input"
        :value="modelValue"
        :disabled="loading && tasks.length === 0"
        @change="onChange"
      >
        <option value="">{{ t('restore.task.selectPlaceholder') }}</option>
        <option v-for="task in tasks" :key="task.id" :value="task.id">
          {{ task.name }} · {{ typeLabel(task.type) }} · {{ statusInfo(task.status).label }}
        </option>
      </select>
    </div>

    <div v-else class="field">
      <label class="field-label" for="field-restore-source">{{ t('restore.source.pathLabel') }}</label>
      <div class="restore-source-row">
        <input
          id="field-restore-source"
          type="text"
          class="text-input"
          :value="pathInput"
          :placeholder="t('restore.source.pathPlaceholder')"
          spellcheck="false"
          @input="onPathInput"
          @keydown.enter.prevent="runScan(pathInput)"
        />
        <button type="button" class="btn btn-ghost" @click="pickerOpen = true">
          {{ t('restore.source.pick') }}
        </button>
        <button
          type="button"
          class="btn btn-primary"
          :disabled="scanning || pathInput.trim() === ''"
          @click="runScan(pathInput)"
        >
          {{ scanning ? t('restore.source.scanning') : t('restore.source.scan') }}
        </button>
      </div>
      <div v-if="scanError" class="inline-banner restore-scan-error" role="alert">
        {{ scanError }}
      </div>
    </div>

    <Transition name="task-summary" mode="out-in">
      <div v-if="mode === 'registered' && selected" :key="selected.id" class="panel-note">
        <strong>{{ selected.name }}</strong>
        <span class="type-pill" :class="`type-${selected.type}`">{{ typeLabel(selected.type) }}</span>
        <span class="status-pill" :class="`tone-${selectedStatus.tone}`">
          <span class="status-dot"></span>{{ selectedStatus.label }}
        </span>
        <p>{{ t('restore.source.originLabel', { path: selected.source_path || '—' }) }}</p>
        <p>{{ t('restore.source.targetLabel', { path: selected.target_path || '—' }) }}</p>
      </div>
      <div
        v-else-if="mode === 'custom' && source !== null"
        key="custom-source"
        class="panel-note"
      >
        <strong>{{ sourceKindLabel }}</strong>
        <span v-if="showVersionCount" class="restore-source-count">
          {{ t('restore.source.versionCount', { count: versionCount }) }}
        </span>
      </div>
    </Transition>

    <FsPicker
      :open="pickerOpen"
      :title="t('restore.source.pickTitle')"
      :initial-path="pathInput"
      @select="onPick"
      @close="pickerOpen = false"
    />
  </div>
</template>

<style scoped>
.restore-source-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.restore-source-row .text-input {
  flex: 1;
  min-width: 0;
}

.restore-scan-error {
  margin: 10px 0 0;
}

.restore-source-count {
  color: var(--muted);
}

@media (max-width: 640px) {
  .restore-source-row {
    flex-wrap: wrap;
  }
}

.task-summary-enter-active,
.task-summary-leave-active {
  transition:
    opacity 0.18s ease,
    transform 0.22s cubic-bezier(0.2, 0.8, 0.2, 1);
}

.task-summary-enter-from {
  opacity: 0;
  transform: translateY(-4px);
}

.task-summary-leave-to {
  opacity: 0;
  transform: translateY(4px);
}
</style>
