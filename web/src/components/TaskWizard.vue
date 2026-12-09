<script setup lang="ts">
import { computed, nextTick, onMounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { ApiError, createTask, getTask, updateTask } from '../api/client'
import type { TaskDTO } from '../api/types'
import { messageOf, refreshTasks, setBanner } from '../stores/app'
import StepIndicator from './StepIndicator.vue'
import StepDestination from './wizard/StepDestination.vue'
import StepGeneral from './wizard/StepGeneral.vue'
import StepOptions from './wizard/StepOptions.vue'
import StepSchedule from './wizard/StepSchedule.vue'
import StepSource from './wizard/StepSource.vue'
import {
  emptyForm,
  errorsForStep,
  focusTargetForField,
  formFromTask,
  formToCreatePayload,
  formToPayload,
  normalizeServerField,
  stepForField,
  validateForm,
  validateLiveForm,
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

const isEdit = computed(() => props.mode === 'edit')

const steps = [
  { key: 'general', label: '常规', desc: '名称与类型' },
  { key: 'source', label: '数据源', desc: '目录与过滤' },
  { key: 'destination', label: '目标', desc: '备份目录' },
  { key: 'schedule', label: '计划', desc: '触发时间' },
  { key: 'options', label: '选项', desc: '保留策略' },
]

const visitedSteps = ref<number[]>([])

// 实时校验只报告“已填写但格式不合法”的错误；空字段留给下一步/保存提示。
const liveErrors = computed<FieldErrors>(() => validateLiveForm(form).errors)

// 服务端错误与实时错误合并展示，保证改错后红框能立即消失。
const displayErrors = computed<FieldErrors>(() => ({ ...errors.value, ...liveErrors.value }))

const stepStates = computed<('idle' | 'done' | 'error')[]>(() => {
  const allErrors = validateForm(form).errors
  return steps.map((_, index) => {
    if (Object.keys(errorsForStep(liveErrors.value, index)).length > 0) return 'error'
    if (Object.keys(errorsForStep(allErrors, index)).length > 0) return 'idle'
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
    errorText.value = '请先修正当前步骤中的错误。'
    void nextTick(() => focusFirst(current))
    return false
  }
  errorText.value = ''
  return true
}

function next(): void {
  if (saving.value) return
  if (!validateCurrentStep()) return
  if (step.value < steps.length - 1) {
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
  if (index < 0 || index >= steps.length) return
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
    visitedSteps.value = steps.map((_, index) => index)
  } catch (err) {
    loadError.value = messageOf(err)
  } finally {
    loading.value = false
  }
}

async function handleServerError(err: unknown): Promise<void> {
  errorText.value = `保存失败：${messageOf(err)}`
  if (!(err instanceof ApiError)) return
  if (err.field !== undefined && err.field !== '') {
    const field = normalizeServerField(err.field)
    errors.value = { ...errors.value, [field]: err.message }
  }
  if (err.step !== undefined && err.step >= 1 && err.step <= steps.length) {
    step.value = err.step - 1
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
  const result = validateForm(form)
  visitedSteps.value = steps.map((_, index) => index)
  errors.value = result.errors
  if (Object.keys(result.errors).length > 0) {
    step.value = result.firstStep
    errorText.value = '请先修正表单中的错误。'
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
    setBanner('success', `任务「${task.name}」已保存`)
    void refreshTasks()
    await router.push('/')
  } catch (err) {
    await handleServerError(err)
  } finally {
    saving.value = false
  }
}

onMounted(() => {
  void load()
})
</script>

<template>
  <div class="wizard">
    <div v-if="loading" class="card">
      <div class="empty">正在加载任务配置…</div>
    </div>

    <div v-else-if="loadError" class="card">
      <div class="inline-banner">加载任务失败：{{ loadError }}</div>
      <div class="wizard-actions">
        <button type="button" class="btn btn-ghost" @click="cancel">返回任务列表</button>
        <button type="button" class="btn btn-primary" @click="load">重试</button>
      </div>
    </div>

    <template v-else>
      <StepIndicator
        :steps="steps"
        :current="step"
        :states="stepStates"
        :disabled="saving"
        aria-label="任务配置步骤"
        @select="goStep"
      />

      <div class="wizard-card">
        <div v-if="errorText" class="inline-banner" role="alert">{{ errorText }}</div>

        <form novalidate class="wizard-form" @submit.prevent="save">
          <StepGeneral v-if="step === 0" :form="form" :errors="displayErrors" :is-edit="isEdit" />
          <StepSource v-else-if="step === 1" :form="form" :errors="displayErrors" />
          <StepDestination v-else-if="step === 2" :form="form" :errors="displayErrors" />
          <StepSchedule v-else-if="step === 3" :form="form" :errors="displayErrors" />
          <StepOptions v-else :form="form" :errors="displayErrors" />

          <div class="wizard-actions">
            <button type="button" class="btn btn-ghost" :disabled="saving" @click="cancel">
              取消
            </button>
            <span class="spacer"></span>
            <button
              type="button"
              class="btn btn-ghost"
              :disabled="step === 0 || saving"
              @click="prev"
            >
              上一步
            </button>
            <button
              v-if="step < steps.length - 1"
              type="button"
              class="btn btn-primary"
              :disabled="saving"
              @click="next"
            >
              下一步
            </button>
            <button v-else type="submit" class="btn btn-primary" :disabled="saving">
              {{ saving ? '保存中…' : '保存' }}
            </button>
          </div>
        </form>
      </div>
    </template>
  </div>
</template>
