<script setup lang="ts">
import type { FieldErrors, TaskForm } from './form'
import { typeDescription } from '../../utils/format'

defineProps<{
  form: TaskForm
  errors: FieldErrors
  isEdit: boolean
}>()
</script>

<template>
  <div class="step-body">
    <h3 class="form-section-title">常规设置</h3>

    <div class="field" :class="{ invalid: errors.name }">
      <label class="field-label" for="field-name">备份名称 <span class="required-mark">*</span></label>
      <input
        id="field-name"
        v-model="form.name"
        type="text"
        class="text-input"
        maxlength="100"
        placeholder="你的备份名称"
        :aria-invalid="Boolean(errors.name)"
      />
      <div v-if="errors.name" class="field-error">{{ errors.name }}</div>
      <div v-else class="hint">显示在任务列表中的名称，可随时修改。</div>
    </div>

    <div class="field" :class="{ invalid: errors.id }">
      <label class="field-label" for="field-id">任务 ID <span class="required-mark">*</span></label>
      <input
        id="field-id"
        v-model="form.id"
        type="text"
        class="text-input"
        :disabled="isEdit"
        maxlength="64"
        placeholder="例如：dfk"
        :aria-invalid="Boolean(errors.id)"
      />
      <div v-if="errors.id" class="field-error">{{ errors.id }}</div>
      <div v-else class="hint">
        {{ isEdit ? '任务 ID 创建后不可修改。' : '字母、数字、下划线、点和短横线，1-64 位。' }}
      </div>
    </div>

    <div class="field">
      <span class="field-label">备份类型</span>
      <div class="radio-cards radio-cards-task-type">
        <label class="radio-card" :class="{ active: form.type === 'full' }">
          <input v-model="form.type" type="radio" value="full" name="task-type" />
          <span class="radio-title">全量备份</span>
          <span class="radio-desc">{{ typeDescription('full') }}</span>
        </label>
        <label class="radio-card" :class="{ active: form.type === 'incremental' }">
          <input v-model="form.type" type="radio" value="incremental" name="task-type" />
          <span class="radio-title">增量备份</span>
          <span class="radio-desc">{{ typeDescription('incremental') }}</span>
        </label>
      </div>
      <div v-if="errors.type" class="field-error">{{ errors.type }}</div>
    </div>

    <div class="field">
      <label class="check-row" for="field-enabled">
        <input id="field-enabled" v-model="form.enabled" type="checkbox" />
        <span>启用任务</span>
      </label>
      <div class="hint">禁用后调度器不会再自动触发该任务，但仍可手动运行。</div>
    </div>
  </div>
</template>
