<script setup lang="ts">
import { computed, ref } from 'vue'
import FsPicker from '../FsPicker.vue'
import PatternChips from '../PatternChips.vue'
import type { FieldErrors, TaskForm } from './form'

const props = defineProps<{
  form: TaskForm
  errors: FieldErrors
}>()

const pickerOpen = ref(false)

function applySource(path: string): void {
  props.form.source_path = path
  pickerOpen.value = false
}

const includeErrors = computed(() => collectErrors('include'))
const excludeErrors = computed(() => collectErrors('exclude'))

function collectErrors(kind: 'include' | 'exclude'): Record<number, string> {
  const result: Record<number, string> = {}
  const prefix = `filter_${kind}_`
  for (const [field, message] of Object.entries(props.errors)) {
    if (!field.startsWith(prefix)) continue
    const index = Number(field.slice(prefix.length))
    if (Number.isInteger(index)) result[index] = message
  }
  return result
}

function setInclude(value: string[]): void {
  props.form.include = value
}

function setExclude(value: string[]): void {
  props.form.exclude = value
}
</script>

<template>
  <div class="step-body">
    <div class="field" :class="{ invalid: errors.source_path }">
      <label class="field-label" for="field-source_path">源目录</label>
      <div class="path-input">
        <input
          id="field-source_path"
          v-model="form.source_path"
          type="text"
          class="text-input"
          placeholder="例如：L:\mc\dfk 或 /srv/data"
          :aria-invalid="Boolean(errors.source_path)"
        />
        <button type="button" class="btn btn-ghost" @click="pickerOpen = true">浏览…</button>
      </div>
      <div v-if="errors.source_path" class="field-error">{{ errors.source_path }}</div>
      <div v-else class="hint">要备份的目录，必须是绝对路径。</div>
    </div>

    <div class="form-grid">
      <div class="field" :class="{ invalid: errors.depth }">
        <label class="field-label" for="field-depth">目录深度</label>
        <input
          id="field-depth"
          v-model.number="form.depth"
          type="number"
          class="text-input"
          min="0"
          step="1"
          :aria-invalid="Boolean(errors.depth)"
        />
        <div v-if="errors.depth" class="field-error">{{ errors.depth }}</div>
        <div v-else class="hint">0 表示不限深度。</div>
      </div>
    </div>

    <div id="field-filters" class="filters-section" tabindex="-1">
      <div v-if="errors.filters" class="field-error">{{ errors.filters }}</div>

      <PatternChips
        :model-value="form.include"
        input-id="field-filter-include"
        label="包含规则（include）"
        placeholder="正则表达式，例如 (?i)\.minecraft$"
        hint="只备份匹配任一包含规则的文件；留空表示不过滤。"
        :errors="includeErrors"
        @update:model-value="setInclude"
      />

      <PatternChips
        :model-value="form.exclude"
        input-id="field-filter-exclude"
        label="排除规则（exclude）"
        placeholder="正则表达式，例如 (?i)\.tmp$"
        hint="匹配任一排除规则的文件会被跳过；排除优先于包含。"
        :errors="excludeErrors"
        @update:model-value="setExclude"
      />
    </div>

    <FsPicker
      :open="pickerOpen"
      title="选择源目录"
      :initial-path="form.source_path"
      @select="applySource"
      @close="pickerOpen = false"
    />
  </div>
</template>
