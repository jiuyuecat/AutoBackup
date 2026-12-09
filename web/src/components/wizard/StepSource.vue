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
const excludePickerOpen = ref(false)
const excludeError = ref('')

function applySource(path: string): void {
  props.form.source_path = path
  pickerOpen.value = false
}

const includeErrors = computed(() => collectErrors('include'))
const excludeErrors = computed(() => collectErrors('exclude'))
const excludeDirErrors = computed(() => collectErrors('exclude_dir'))

function collectErrors(
  kind: 'include' | 'exclude' | 'exclude_dir',
): Record<number, string> {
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

function setExcludeDirs(value: string[]): void {
  props.form.exclude_dirs = value
}

function openExcludePicker(): void {
  excludeError.value = ''
  if (props.form.source_path.trim() === '') {
    excludeError.value = '请先填写源目录。'
    return
  }
  excludePickerOpen.value = true
}

function escapeRegex(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

function normalizeFolderPath(value: string): string {
  const path = value.trim().replace(/\\/g, '/')
  if (path.length <= 1 || /^[A-Za-z]:\/$/.test(path)) return path
  return path.replace(/\/+$/, '')
}

function applyExcludeDir(path: string): void {
  excludePickerOpen.value = false
  const source = normalizeFolderPath(props.form.source_path)
  const selected = normalizeFolderPath(path)
  if (source === '' || selected === '') {
    excludeError.value = '请先填写源目录并选择要排除的文件夹。'
    return
  }
  const windowsPath = /^[A-Za-z]:\//.test(source)
  const sourceCompare = windowsPath ? source.toLowerCase() : source
  const selectedCompare = windowsPath ? selected.toLowerCase() : selected
  if (selectedCompare === sourceCompare) {
    excludeError.value = '不能排除源目录本身。'
    return
  }
  const prefix = source.endsWith('/') ? sourceCompare : `${sourceCompare}/`
  if (!selectedCompare.startsWith(prefix)) {
    excludeError.value = '只能选择源目录内部的文件夹。'
    return
  }
  const relative = selected.slice(source.endsWith('/') ? source.length : source.length + 1)
  const pattern = `^${escapeRegex(relative)}$`
  if (!props.form.exclude_dirs.includes(pattern)) {
    props.form.exclude_dirs = [...props.form.exclude_dirs, pattern]
  }
  excludeError.value = ''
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

      <PatternChips
        :model-value="form.exclude_dirs"
        input-id="field-filter-exclude_dir"
        label="排除文件夹（exclude_dir）"
        placeholder="正则表达式，例如 ^map$"
        hint="匹配相对源目录的文件夹路径；整个文件夹（含子目录和文件）都不备份。^map$ 只排除根层 map，(^|/)map$ 排除任意层级。"
        :errors="excludeDirErrors"
        @update:model-value="setExcludeDirs"
      />
      <div class="filter-actions">
        <button
          type="button"
          class="btn btn-ghost btn-sm"
          :disabled="form.source_path.trim() === ''"
          @click="openExcludePicker"
        >
          从源目录选择文件夹…
        </button>
        <span class="hint">选择后自动生成精确的排除规则。</span>
      </div>
      <div v-if="excludeError" class="field-error">{{ excludeError }}</div>
    </div>

    <FsPicker
      :open="pickerOpen"
      title="选择源目录"
      :initial-path="form.source_path"
      @select="applySource"
      @close="pickerOpen = false"
    />
    <FsPicker
      :open="excludePickerOpen"
      title="选择要排除的文件夹"
      :initial-path="form.source_path"
      @select="applyExcludeDir"
      @close="excludePickerOpen = false"
    />
  </div>
</template>

<style scoped>
.filter-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin: -2px 0 10px;
}
</style>
