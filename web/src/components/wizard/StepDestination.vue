<script setup lang="ts">
import { computed, ref } from 'vue'
import FsPicker from '../FsPicker.vue'
import { t } from '../../i18n'
import type { FieldErrors, TaskForm } from './form'

const props = defineProps<{
  form: TaskForm
  errors: FieldErrors
}>()

const pickerOpen = ref(false)

function applyTarget(path: string): void {
  props.form.target_path = path
  pickerOpen.value = false
}

const compressionOptions = computed(() => [
  { value: 1, label: t('wizard.compressionFastest') },
  { value: 2, label: '2' },
  { value: 3, label: '3' },
  { value: 4, label: '4' },
  { value: 5, label: '5' },
  { value: 6, label: t('wizard.compressionDefault') },
  { value: 7, label: '7' },
  { value: 8, label: '8' },
  { value: 9, label: t('wizard.compressionSlowest') },
])
</script>

<template>
  <div class="step-body">
    <div class="field" :class="{ invalid: errors.target_path }">
      <label class="field-label" for="field-target_path">{{ t('wizard.targetDir') }}</label>
      <div class="path-input">
        <input
          id="field-target_path"
          v-model="form.target_path"
          type="text"
          class="text-input"
          :placeholder="t('wizard.targetPlaceholder')"
          :aria-invalid="Boolean(errors.target_path)"
        />
        <button type="button" class="btn btn-ghost" @click="pickerOpen = true">{{ t('wizard.browse') }}</button>
      </div>
      <div v-if="errors.target_path" class="field-error">{{ errors.target_path }}</div>
    </div>

    <div class="form-grid">
      <div class="field" :class="{ invalid: errors.compression_level }">
        <label class="field-label" for="field-compression_level">{{ t('wizard.compression') }}</label>
        <select
          id="field-compression_level"
          v-model.number="form.compression_level"
          class="text-input"
          :aria-invalid="Boolean(errors.compression_level)"
        >
          <option v-for="option in compressionOptions" :key="option.value" :value="option.value">
            {{ option.label }}
          </option>
        </select>
        <div v-if="errors.compression_level" class="field-error">
          {{ errors.compression_level }}
        </div>
      </div>
    </div>

    <div v-if="form.type === 'incremental'" class="form-grid">
      <div class="field" :class="{ invalid: errors.blocksize }">
        <label class="field-label" for="field-blocksize">{{ t('wizard.blocksize') }}</label>
        <input
          id="field-blocksize"
          v-model.number="form.blocksize_mb"
          type="number"
          class="text-input"
          min="0.01"
          step="0.25"
          :aria-invalid="Boolean(errors.blocksize)"
        />
        <div v-if="errors.blocksize" class="field-error">{{ errors.blocksize }}</div>
      </div>

      <div class="field" :class="{ invalid: errors.dblock_size }">
        <label class="field-label" for="field-dblock_size">{{ t('wizard.dblockSize') }}</label>
        <input
          id="field-dblock_size"
          v-model.number="form.dblock_mb"
          type="number"
          class="text-input"
          min="1"
          step="10"
          :aria-invalid="Boolean(errors.dblock_size)"
        />
        <div v-if="errors.dblock_size" class="field-error">{{ errors.dblock_size }}</div>
      </div>
    </div>

    <FsPicker
      :open="pickerOpen"
      :title="t('wizard.pickTargetTitle')"
      :initial-path="form.target_path"
      @select="applyTarget"
      @close="pickerOpen = false"
    />
  </div>
</template>
