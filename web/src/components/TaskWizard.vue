<script setup lang="ts">
import { computed, nextTick, onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { ApiError, createTask, getTask, updateTask } from '../api/client'
import type { TaskDTO } from '../api/types'
import { messageOf, refreshTasks, setBanner } from '../stores/app'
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
const title = computed(() => (isEdit.value ? '编辑任务' : '新建任务'))

const steps = [
  { key: 'general', label: '常规', desc: '名称与类型' },
  { key: 'destination', label: '目标', desc: '备份目录' },
  { key: 'source', label: '源数据', desc: '目录与过滤' },
  { key: 'schedule', label: '计划', desc: '触发时间' },
  { key: 'options', label: '选项', desc: '保留策略' },
]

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
  if (step.value > 0) step.value -= 1
  errors.value = {}
  errorText.value = ''
  window.scrollTo({ top: 0, behavior: 'smooth' })
}

function goStep(index: number): void {
  if (saving.value || loading.value) return
  if (index < 0 || index >= steps.length) return
  step.value = index
  errors.value = {}
  errorText.value = ''
}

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
    <div class="page-head">
      <div>
        <h1 class="page-title">{{ title }}</h1>
        <p class="hint">
          {{ isEdit ? `正在编辑任务 ${taskId ?? ''}` : '按 5 个步骤配置一个新的备份任务。' }}
        </p>
      </div>
      <button type="button" class="btn btn-ghost" @click="cancel">返回任务列表</button>
    </div>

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
      <ol class="steps" aria-label="任务配置步骤">
        <li v-for="(item, index) in steps" :key="item.key">
          <button
            type="button"
            class="step-btn"
            :class="{ active: step === index, done: index < step }"
            :aria-current="step === index ? 'step' : undefined"
            @click="goStep(index)"
          >
            <span class="step-no">{{ index + 1 }}</span>
            <span class="step-copy">
              <span class="step-label">{{ item.label }}</span>
              <span class="step-desc">{{ item.desc }}</span>
            </span>
          </button>
        </li>
      </ol>

      <div class="card wizard-card">
        <div class="card-h">
          <h2>第 {{ step + 1 }} 步 · {{ steps[step].label }}</h2>
          <span class="hint">{{ step + 1 }} / {{ steps.length }}</span>
        </div>

        <div v-if="errorText" class="inline-banner" role="alert">{{ errorText }}</div>

        <form novalidate @submit.prevent="save">
          <StepGeneral v-if="step === 0" :form="form" :errors="errors" :is-edit="isEdit" />
          <StepDestination v-else-if="step === 1" :form="form" :errors="errors" />
          <StepSource v-else-if="step === 2" :form="form" :errors="errors" />
          <StepSchedule v-else-if="step === 3" :form="form" :errors="errors" />
          <StepOptions v-else :form="form" :errors="errors" />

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
