<script setup lang="ts">
import { computed } from 'vue'
import type { TaskDTO } from '../../api/types'
import { statusInfo, typeLabel } from '../../utils/format'

const props = defineProps<{
  tasks: TaskDTO[]
  modelValue: string
  loading: boolean
  error: string
}>()

const emit = defineEmits<{
  (event: 'update:modelValue', value: string): void
  (event: 'retry'): void
}>()

const selected = computed(() => props.tasks.find((task) => task.id === props.modelValue) ?? null)
const selectedStatus = computed(() => statusInfo(selected.value?.status))

function onChange(event: Event): void {
  const target = event.target
  emit('update:modelValue', target instanceof HTMLSelectElement ? target.value : '')
}
</script>

<template>
  <div class="step-body">
    <div v-if="error" class="inline-banner" role="alert">
      任务列表加载失败：{{ error }}
      <button type="button" class="link-btn" @click="emit('retry')">重试</button>
    </div>

    <div class="field">
      <label class="field-label" for="field-restore-task">选择要恢复的任务</label>
      <select
        id="field-restore-task"
        class="text-input"
        :value="modelValue"
        :disabled="loading && tasks.length === 0"
        @change="onChange"
      >
        <option value="">— 请选择任务 —</option>
        <option v-for="task in tasks" :key="task.id" :value="task.id">
          {{ task.name }} · {{ typeLabel(task.type) }} · {{ statusInfo(task.status).label }}
        </option>
      </select>
      <div v-if="loading" class="hint">正在加载任务列表…</div>
      <div v-else-if="tasks.length === 0" class="hint">
        还没有任务。请先在“任务”页面创建备份任务。
      </div>
      <div v-else class="hint">任务类型决定后续可恢复的版本形式。</div>
    </div>

    <div v-if="selected" class="panel-note">
      <strong>{{ selected.name }}</strong>
      <span class="type-pill" :class="`type-${selected.type}`">{{ typeLabel(selected.type) }}</span>
      <span class="status-pill" :class="`tone-${selectedStatus.tone}`">
        <span class="status-dot"></span>{{ selectedStatus.label }}
      </span>
      <p>源目录：{{ selected.source_path || '—' }}</p>
      <p>备份目标：{{ selected.target_path || '—' }}</p>
    </div>
  </div>
</template>
