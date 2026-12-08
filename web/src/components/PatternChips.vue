<script setup lang="ts">
import { ref } from 'vue'

const props = withDefaults(
  defineProps<{
    modelValue: string[]
    label: string
    inputId?: string
    placeholder?: string
    hint?: string
    errors?: Record<number, string>
  }>(),
  {
    inputId: 'pattern-input',
    placeholder: '输入正则表达式后按 Enter 添加',
    hint: '',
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
        :placeholder="placeholder"
        @keydown="onKeydown"
      />
      <button
        type="button"
        class="btn btn-ghost"
        :aria-label="`添加${label}规则`"
        @click="add"
      >
        添加
      </button>
    </div>
    <div v-if="modelValue.length" class="chips">
      <span v-for="(pattern, index) in modelValue" :key="`${pattern}-${index}`" class="chip">
        <code class="chip-text">{{ pattern }}</code>
        <button
          type="button"
          class="chip-remove"
          :aria-label="`删除规则 ${pattern}`"
          @click="remove(index)"
        >
          ×
        </button>
      </span>
    </div>
    <div v-else class="hint">尚未添加规则。</div>
    <div v-for="(message, index) in errors" :key="index" class="field-error">
      第 {{ Number(index) + 1 }} 条：{{ message }}
    </div>
    <div v-if="hint" class="hint">{{ hint }}</div>
  </div>
</template>
