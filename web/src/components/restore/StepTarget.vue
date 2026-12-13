<script setup lang="ts">
import { computed, ref } from 'vue'
import type { RestoreConflict } from '../../api/types'
import { t } from '../../i18n'
import AppIcon from '../AppIcon.vue'
import FsPicker from '../FsPicker.vue'

const props = defineProps<{
  modelValue: string
  conflict: RestoreConflict
  sourcePath: string
  originalPath: string
  error: string
}>()

const emit = defineEmits<{
  (event: 'update:modelValue', value: string): void
  (event: 'update:conflict', value: RestoreConflict): void
}>()

const pickerOpen = ref(false)

function applyTarget(path: string): void {
  emit('update:modelValue', path)
  pickerOpen.value = false
}

function useOriginalPath(): void {
  const source = props.originalPath.trim()
  if (source === '') return
  emit('update:modelValue', source)
}

const conflictOptions = computed<{ value: RestoreConflict; title: string; desc: string }[]>(() => [
  {
    value: 'overwrite',
    title: t('restore.conflict.overwriteTitle'),
    desc: t('restore.conflict.overwriteDesc'),
  },
  {
    value: 'skip',
    title: t('restore.conflict.skipTitle'),
    desc: t('restore.conflict.skipDesc'),
  },
  {
    value: 'rename',
    title: t('restore.conflict.renameTitle'),
    desc: t('restore.conflict.renameDesc'),
  },
])

function onInput(event: Event): void {
  const target = event.target
  emit('update:modelValue', target instanceof HTMLInputElement ? target.value : '')
}
</script>

<template>
  <div class="step-body">
    <div class="field" :class="{ invalid: error }">
      <span class="field-label">{{ t('restore.target.mapLabel') }}</span>
      <div class="path-map">
        <div class="path-map-side">
          <span class="path-map-label">{{ t('restore.target.backupPath') }}</span>
          <div class="path-map-source" :title="sourcePath.trim()">
            <span class="path-map-source-text">{{ sourcePath.trim() || '—' }}</span>
          </div>
        </div>
        <AppIcon class="path-map-arrow" name="arrow-left" :size="18" />
        <div class="path-map-side">
          <div class="path-map-head">
            <label class="path-map-label" for="field-restore-target">{{ t('restore.target.newPath') }}</label>
            <button
              type="button"
              class="link-btn"
              :disabled="originalPath.trim() === ''"
              :title="t('restore.target.useOriginalTitle')"
              @click="useOriginalPath"
            >
              {{ t('restore.target.useOriginal') }}
            </button>
          </div>
          <div class="path-input">
            <input
              id="field-restore-target"
              type="text"
              class="text-input"
              :value="modelValue"
              :placeholder="t('restore.target.placeholder')"
              :aria-invalid="Boolean(error)"
              @input="onInput"
            />
            <button type="button" class="btn btn-ghost" @click="pickerOpen = true">{{ t('restore.target.browse') }}</button>
          </div>
        </div>
      </div>
      <div v-if="error" class="field-error">{{ error }}</div>
    </div>

    <div class="field">
      <span class="field-label">{{ t('restore.target.conflictLabel') }}</span>
      <div class="radio-cards radio-cards-3" role="radiogroup" :aria-label="t('restore.target.conflictLabel')">
        <label
          v-for="option in conflictOptions"
          :key="option.value"
          class="radio-card"
          :class="{ active: conflict === option.value }"
        >
          <input
            type="radio"
            name="restore-conflict"
            :value="option.value"
            :checked="conflict === option.value"
            @change="emit('update:conflict', option.value)"
          />
          <span class="radio-title">{{ option.title }}</span>
          <span class="radio-desc">{{ option.desc }}</span>
        </label>
      </div>
    </div>

    <FsPicker
      :open="pickerOpen"
      :title="t('restore.target.pickTitle')"
      :initial-path="modelValue"
      @select="applyTarget"
      @close="pickerOpen = false"
    />
  </div>
</template>

<style scoped>
.path-map {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto minmax(0, 1.1fr);
  gap: 10px;
  align-items: end;
}

.path-map-side {
  display: flex;
  flex-direction: column;
  gap: 5px;
  min-width: 0;
}

.path-map-head {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
  min-width: 0;
}

.path-map-label {
  color: var(--muted);
  font-size: 11px;
  letter-spacing: 0.4px;
}

.path-map-source {
  display: flex;
  align-items: center;
  min-height: 39px;
  padding: 8px 12px;
  border: 1px solid var(--border-soft);
  border-radius: 8px;
  background: rgba(0, 0, 0, 0.18);
  color: var(--muted);
  font-family: var(--mono);
  font-size: 12px;
}

.path-map-source-text {
  min-width: 0;
  overflow-wrap: anywhere;
}

:global(html[data-theme="light"] .path-map-source) {
  background: #f7f8fa;
  color: var(--text);
}

.path-map-arrow {
  align-self: end;
  margin-bottom: 10px;
  color: var(--muted);
  transform: rotate(180deg);
}

@media (max-width: 900px) {
  .path-map {
    grid-template-columns: minmax(0, 1fr);
  }

  .path-map-arrow {
    justify-self: center;
    margin: 0;
    transform: rotate(-90deg);
  }
}
</style>
