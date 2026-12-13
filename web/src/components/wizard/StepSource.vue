<script setup lang="ts">
import { computed, ref } from 'vue'
import FsPicker from '../FsPicker.vue'
import PatternChips from '../PatternChips.vue'
import { t } from '../../i18n'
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
    excludeError.value = t('wizard.sourceRequired')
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
    excludeError.value = t('wizard.sourceAndDirRequired')
    return
  }
  const windowsPath = /^[A-Za-z]:\//.test(source)
  const sourceCompare = windowsPath ? source.toLowerCase() : source
  const selectedCompare = windowsPath ? selected.toLowerCase() : selected
  if (selectedCompare === sourceCompare) {
    excludeError.value = t('wizard.cannotExcludeSource')
    return
  }
  const prefix = source.endsWith('/') ? sourceCompare : `${sourceCompare}/`
  if (!selectedCompare.startsWith(prefix)) {
    excludeError.value = t('wizard.excludeInsideOnly')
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
      <label class="field-label" for="field-source_path">{{ t('wizard.sourceDir') }}</label>
      <div class="path-input">
        <input
          id="field-source_path"
          v-model="form.source_path"
          type="text"
          class="text-input"
          :placeholder="t('wizard.sourcePlaceholder')"
          :aria-invalid="Boolean(errors.source_path)"
        />
        <button type="button" class="btn btn-ghost" @click="pickerOpen = true">{{ t('wizard.browse') }}</button>
      </div>
      <div v-if="errors.source_path" class="field-error">{{ errors.source_path }}</div>
    </div>

    <div class="form-grid">
      <div class="field" :class="{ invalid: errors.depth }">
        <label class="field-label" for="field-depth">{{ t('wizard.depth') }}</label>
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
      </div>
    </div>

    <div id="field-filters" class="filters-section" tabindex="-1">
      <div v-if="errors.filters" class="field-error">{{ errors.filters }}</div>

      <PatternChips
        :model-value="form.include"
        input-id="field-filter-include"
        :label="t('wizard.includeRules')"
        :placeholder="t('wizard.includePlaceholder')"
        :errors="includeErrors"
        @update:model-value="setInclude"
      />

      <PatternChips
        :model-value="form.exclude"
        input-id="field-filter-exclude"
        :label="t('wizard.excludeRules')"
        :placeholder="t('wizard.excludePlaceholder')"
        :errors="excludeErrors"
        @update:model-value="setExclude"
      />

      <PatternChips
        :model-value="form.exclude_dirs"
        input-id="field-filter-exclude_dir"
        :label="t('wizard.excludeDirs')"
        :placeholder="t('wizard.excludeDirPlaceholder')"
        :errors="excludeDirErrors"
        @update:model-value="setExcludeDirs"
      >
        <template #actions>
          <button
            type="button"
            class="btn btn-ghost"
            :disabled="form.source_path.trim() === ''"
            @click="openExcludePicker"
          >
            {{ t('wizard.pickExcludeDir') }}
          </button>
        </template>
      </PatternChips>
      <div v-if="excludeError" class="field-error">{{ excludeError }}</div>
    </div>

    <FsPicker
      :open="pickerOpen"
      :title="t('wizard.pickSourceTitle')"
      :initial-path="form.source_path"
      @select="applySource"
      @close="pickerOpen = false"
    />
    <FsPicker
      :open="excludePickerOpen"
      :title="t('wizard.pickExcludeTitle')"
      :initial-path="form.source_path"
      @select="applyExcludeDir"
      @close="excludePickerOpen = false"
    />
  </div>
</template>
