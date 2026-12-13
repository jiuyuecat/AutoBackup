<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { ApiError, createTask, getTask, updateTask } from '../api/client'
import type { TaskDTO } from '../api/types'
import { messageOf, refreshTasks, setBanner } from '../stores/app'
import { t } from '../i18n'
import StepIndicator from './StepIndicator.vue'
import StepDestination from './wizard/StepDestination.vue'
import StepGeneral from './wizard/StepGeneral.vue'
import StepScheduleOptions from './wizard/StepScheduleOptions.vue'
import StepSource from './wizard/StepSource.vue'
import {
  emptyForm,
  errorsForStep,
  focusTargetForField,
  formFromTask,
  formToCreatePayload,
  formToPayload,
  hiddenFieldsForType,
  liveErrorsFor,
  normalizeServerField,
  sanitizeTypeSpecificFields,
  stepForField,
  validateForm,
} from './wizard/form'
import type { FieldErrors, TaskForm } from './wizard/form'

const props = defineProps<{
  mode: 'create' | 'edit'
  taskId?: string
}>()

const router = useRouter()
const form = reactive<TaskForm>(emptyForm())
const errors = ref<FieldErrors>({})
const step = ref(0)
const loading = ref(false)
const loadError = ref('')
const saving = ref(false)
const errorText = ref('')
let disposed = false

const isEdit = computed(() => props.mode === 'edit')

// 步骤标题随语言切换重算。
const steps = computed(() => [
  { key: 'general', label: t('wizard.stepGeneral') },
  { key: 'source', label: t('wizard.stepSource') },
  { key: 'destination', label: t('wizard.stepDestination') },
  { key: 'schedule_options', label: t('wizard.stepScheduleOptions') },
])

const visitedSteps = ref<number[]>([])

// 每次 form 变化只跑一次全量校验，实时错误与步骤状态都从同一份结果派生。
const allErrors = computed<FieldErrors>(() => validateForm(form).errors)

// 实时校验只报告“已填写但格式不合法”的错误；空字段留给下一步/保存提示。
const liveErrors = computed<FieldErrors>(() => liveErrorsFor(form, allErrors.value))

// 服务端错误与实时错误合并展示，保证改错后红框能立即消失。
const displayErrors = computed<FieldErrors>(() => ({ ...errors.value, ...liveErrors.value }))

const stepStates = computed<('idle' | 'done' | 'error')[]>(() => {
  return steps.value.map((_, index) => {
    if (Object.keys(errorsForStep(liveErrors.value, index)).length > 0) return 'error'
    if (Object.keys(errorsForStep(allErrors.value, index)).length > 0) return 'idle'
    if (!visitedSteps.value.includes(index)) return 'idle'
    if (index === step.value) return 'idle'
    return 'done'
  })
})

function markVisited(index: number): void {
  if (!visitedSteps.value.includes(index)) {
    visitedSteps.value = [...visitedSteps.value, index]
  }
}

function focusField(field: string): void {
  const id = focusTargetForField(field)
  const el = document.getElementById(id)
  if (!(el instanceof HTMLElement)) return
  el.scrollIntoView({ block: 'center', behavior: 'smooth' })
  el.focus()
}

function focusFirst(issues: FieldErrors): void {
  const first = Object.keys(issues)[0]
  if (first !== undefined) focusField(first)
}

function validateCurrentStep(): boolean {
  markVisited(step.value)
  const result = validateForm(form)
  const current = errorsForStep(result.errors, step.value)
  errors.value = current
  if (Object.keys(current).length > 0) {
    errorText.value = ''
    void nextTick(() => focusFirst(current))
    return false
  }
  errorText.value = ''
  return true
}

function next(): void {
  if (saving.value) return
  if (!validateCurrentStep()) return
  if (step.value < steps.value.length - 1) {
    step.value += 1
    window.scrollTo({ top: 0, behavior: 'smooth' })
  }
}

function prev(): void {
  if (saving.value) return
  markVisited(step.value)
  if (step.value > 0) step.value -= 1
  errors.value = {}
  errorText.value = ''
  window.scrollTo({ top: 0, behavior: 'smooth' })
}

function goStep(index: number): void {
  if (saving.value || loading.value) return
  if (index < 0 || index >= steps.value.length) return
  markVisited(step.value)
  step.value = index
  errors.value = {}
  errorText.value = ''
}

// 用户修改表单后清除旧校验提示，避免已经填好的字段仍显示上一次的错误。
watch(
  form,
  () => {
    if (loading.value) return
    if (Object.keys(errors.value).length === 0 && errorText.value === '') return
    errors.value = {}
    errorText.value = ''
  },
  { deep: true },
)

// 切换 full/incremental 后修正隐藏字段，并丢弃这些字段的旧错误，
// 避免保存时被一个根本不可见的字段卡住。
watch(
  () => form.type,
  () => {
    sanitizeTypeSpecificFields(form)
    const hidden = new Set(hiddenFieldsForType(form.type))
    const next: FieldErrors = {}
    for (const [field, message] of Object.entries(errors.value)) {
      if (!hidden.has(field)) next[field] = message
    }
    errors.value = next
    errorText.value = ''
  },
)

function cancel(): void {
  if (saving.value) return
  void router.push('/')
}

async function load(): Promise<void> {
  if (!isEdit.value) return
  loading.value = true
  loadError.value = ''
  try {
    const task: TaskDTO = await getTask(props.taskId ?? '')
    Object.assign(form, formFromTask(task))
    sanitizeTypeSpecificFields(form)
    visitedSteps.value = steps.value.map((_, index) => index)
  } catch (err) {
    loadError.value = messageOf(err)
  } finally {
    loading.value = false
  }
}

async function handleServerError(err: unknown): Promise<void> {
  errorText.value = t('wizard.saveFailed', { msg: messageOf(err) })
  if (!(err instanceof ApiError)) return
  if (err.field !== undefined && err.field !== '') {
    const field = normalizeServerField(err.field)
    errors.value = { ...errors.value, [field]: err.message }
  }
  // 服务端仍按 5 步返回（计划=4、选项=5），合并后统一映射到最后一步。
  if (err.step !== undefined && err.step >= 1) {
    step.value = Math.min(err.step - 1, steps.value.length - 1)
  } else if (err.field !== undefined && err.field !== '') {
    step.value = stepForField(err.field)
  }
  await nextTick()
  if (err.field !== undefined && err.field !== '') {
    focusField(err.field)
  }
}

async function save(): Promise<void> {
  if (saving.value || loading.value) return
  sanitizeTypeSpecificFields(form)
  const result = validateForm(form)
  visitedSteps.value = steps.value.map((_, index) => index)
  errors.value = result.errors
  if (Object.keys(result.errors).length > 0) {
    step.value = result.firstStep
    errorText.value = ''
    await nextTick()
    focusFirst(result.errors)
    return
  }

  saving.value = true
  errorText.value = ''
  try {
    const task = isEdit.value
      ? await updateTask(props.taskId ?? '', { ...formToPayload(form), id: props.taskId ?? form.id })
      : await createTask(formToCreatePayload(form))
    if (disposed) return
    setBanner('success', t('wizard.saved', { name: task.name }))
    void refreshTasks()
    await router.push('/')
  } catch (err) {
    if (!disposed) await handleServerError(err)
  } finally {
    if (!disposed) saving.value = false
  }
}

onMounted(() => {
  void load()
})

onBeforeUnmount(() => {
  disposed = true
})
</script>

<template>
  <div class="wizard">
    <div v-if="loading" class="card">
      <div class="empty">{{ t('wizard.loadingTask') }}</div>
    </div>

    <div v-else-if="loadError" class="card">
      <div class="inline-banner">{{ t('wizard.loadFailed', { msg: loadError }) }}</div>
      <div class="wizard-actions">
        <button type="button" class="btn btn-ghost" @click="cancel">{{ t('wizard.backToList') }}</button>
        <button type="button" class="btn btn-primary" @click="load">{{ t('common.retry') }}</button>
      </div>
    </div>

    <template v-else>
      <StepIndicator
        :steps="steps"
        :current="step"
        :states="stepStates"
        :disabled="saving"
        :aria-label="t('wizard.stepsAria')"
        @select="goStep"
      />

      <div class="wizard-card">
        <div v-if="errorText" class="inline-banner" role="alert">{{ errorText }}</div>

        <form novalidate class="wizard-form" @submit.prevent="save">
          <StepGeneral v-if="step === 0" :form="form" :errors="displayErrors" :is-edit="isEdit" />
          <StepSource v-else-if="step === 1" :form="form" :errors="displayErrors" />
          <StepDestination v-else-if="step === 2" :form="form" :errors="displayErrors" />
          <StepScheduleOptions v-else :form="form" :errors="displayErrors" />

          <div class="wizard-actions">
            <button type="button" class="btn btn-ghost" :disabled="saving" @click="cancel">
              {{ t('common.cancel') }}
            </button>
            <span class="spacer"></span>
            <button
              type="button"
              class="btn btn-ghost"
              :disabled="step === 0 || saving"
              @click="prev"
            >
              {{ t('wizard.previous') }}
            </button>
            <button
              v-if="step < steps.length - 1"
              type="button"
              class="btn btn-primary"
              :disabled="saving"
              @click="next"
            >
              {{ t('wizard.next') }}
            </button>
            <button v-else type="submit" class="btn btn-primary" :disabled="saving">
              {{ saving ? t('common.saving') : t('common.save') }}
            </button>
          </div>
        </form>
      </div>
    </template>
  </div>
</template>
