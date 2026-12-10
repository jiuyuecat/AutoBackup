<script setup lang="ts">
import { computed } from 'vue'
import type { TaskDTO } from '../../api/types'
import { statusInfo, typeLabel } from '../../utils/format'

const props = defineProps<{
  tasks: TaskDTO[]
  modelValue: string
  loading: boolean
}>()

const emit = defineEmits<{
  (event: 'update:modelValue', value: string): void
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
    </div>

    <Transition name="task-summary" mode="out-in">
      <div v-if="selected" :key="selected.id" class="panel-note">
        <strong>{{ selected.name }}</strong>
        <span class="type-pill" :class="`type-${selected.type}`">{{ typeLabel(selected.type) }}</span>
        <span class="status-pill" :class="`tone-${selectedStatus.tone}`">
          <span class="status-dot"></span>{{ selectedStatus.label }}
        </span>
        <p>源目录：{{ selected.source_path || '—' }}</p>
        <p>备份目标：{{ selected.target_path || '—' }}</p>
      </div>
    </Transition>
  </div>
</template>

<style scoped>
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
