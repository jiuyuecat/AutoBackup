<script setup lang="ts">
import { ref } from 'vue'
import { t } from '../i18n'

const props = withDefaults(
  defineProps<{
    modelValue: string[]
    label: string
    inputId?: string
    placeholder?: string
    errors?: Record<number, string>
  }>(),
  {
    inputId: 'pattern-input',
    placeholder: '',
    errors: () => ({}),
  },
)

const emit = defineEmits<{ (e: 'update:modelValue', value: string[]): void }>()
const draft = ref('')

function add(): void {
  const value = draft.value.trim()
  if (value === '') return
  if (!props.modelValue.includes(value)) {
    emit('update:modelValue', [...props.modelValue, value])
  }
  draft.value = ''
}

function remove(index: number): void {
  const next = [...props.modelValue]
  next.splice(index, 1)
  emit('update:modelValue', next)
}

function onKeydown(event: KeyboardEvent): void {
  if (event.key === 'Enter') {
    event.preventDefault()
    add()
  }
}
</script>

<template>
  <div class="pattern-field">
    <label class="field-label" :for="inputId">{{ label }}</label>
    <div class="chip-input">
      <input
        :id="inputId"
        v-model="draft"
        type="text"
        class="text-input"
        :placeholder="placeholder || t('common.patternPlaceholder')"
        @keydown="onKeydown"
      />
      <slot name="actions" />
      <button
        type="button"
        class="btn btn-ghost"
        :aria-label="t('common.addRule', { label })"
        @click="add"
      >
        {{ t('common.add') }}
      </button>
    </div>
    <div v-if="modelValue.length" class="chips">
      <span v-for="(pattern, index) in modelValue" :key="`${pattern}-${index}`" class="chip">
        <code class="chip-text">{{ pattern }}</code>
        <button
          type="button"
          class="chip-remove"
          :aria-label="t('common.removeRule', { pattern })"
          @click="remove(index)"
        >
          ×
        </button>
      </span>
    </div>
    <div v-for="(message, index) in errors" :key="index" class="field-error">
      {{ t('common.errorItem', { index: Number(index) + 1, message }) }}
    </div>
  </div>
</template>
