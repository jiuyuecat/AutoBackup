<script setup lang="ts">
import AppIcon from '../AppIcon.vue'
import type { FieldErrors, TaskForm } from './form'

defineProps<{
  form: TaskForm
  errors: FieldErrors
  isEdit: boolean
}>()
</script>

<template>
  <div class="step-body">
    <div class="field" :class="{ invalid: errors.name }">
      <label class="field-label field-label-strong" for="field-name">
        备份名称（可随时修改） <span class="required-mark">*</span>
      </label>
      <input
        id="field-name"
        v-model="form.name"
        type="text"
        class="text-input"
        maxlength="100"
        placeholder="你的任务名称，例如：任务1"
        :aria-invalid="Boolean(errors.name)"
      />
      <div v-if="errors.name" class="field-error">{{ errors.name }}</div>
    </div>

    <div class="field" :class="{ invalid: errors.id }">
      <label class="field-label field-label-strong" for="field-id">
        任务ID（字母、数字、下划线、点和短横线，1-64 位） <span class="required-mark">*</span>
      </label>
      <input
        id="field-id"
        v-model="form.id"
        type="text"
        class="text-input"
        :disabled="isEdit"
        maxlength="64"
        placeholder="你的任务ID，例如：server"
        :aria-invalid="Boolean(errors.id)"
      />
      <div v-if="errors.id" class="field-error">{{ errors.id }}</div>
    </div>

    <div class="field">
      <span class="field-label field-label-strong">备份类型</span>
      <div
        class="radio-cards radio-cards-task-type"
        :class="{ 'is-incremental': form.type === 'incremental' }"
        role="radiogroup"
        aria-label="备份类型"
      >
        <span class="task-type-thumb" aria-hidden="true"></span>
        <label class="radio-card" :class="{ active: form.type === 'full' }">
          <input v-model="form.type" type="radio" value="full" name="task-type" />
          <span class="radio-title">全量备份</span>
          <span class="radio-info" title="每次运行都完整打包源目录">
            <AppIcon name="info" :size="15" />
          </span>
        </label>
        <label class="radio-card" :class="{ active: form.type === 'incremental' }">
          <input v-model="form.type" type="radio" value="incremental" name="task-type" />
          <span class="radio-title">增量备份</span>
          <span class="radio-info" title="首次全量，之后只备份变化的块">
            <AppIcon name="info" :size="15" />
          </span>
        </label>
      </div>
      <div v-if="errors.type" class="field-error">{{ errors.type }}</div>
    </div>

    <div class="field">
      <label class="check-row" for="field-enabled">
        <input id="field-enabled" v-model="form.enabled" type="checkbox" />
        <span>启用任务</span>
      </label>
    </div>
  </div>
</template>
