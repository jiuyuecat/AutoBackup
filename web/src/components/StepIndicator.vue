<script setup lang="ts">
import AppIcon from './AppIcon.vue'
import { t } from '../i18n'

const props = withDefaults(
  defineProps<{
    steps: { key: string; label: string }[]
    current: number
    states?: ('idle' | 'done' | 'error')[]
    disabled?: boolean
    ariaLabel?: string
  }>(),
  {
    states: () => [],
    disabled: false,
    ariaLabel: '',
  },
)

const emit = defineEmits<{ (e: 'select', index: number): void }>()

function select(index: number): void {
  if (props.disabled) return
  emit('select', index)
}

function stateFor(index: number): 'idle' | 'done' | 'error' {
  const state = props.states[index]
  if (state !== undefined) return state
  return index < props.current ? 'done' : 'idle'
}

function isDone(index: number): boolean {
  return stateFor(index) === 'done'
}

function isError(index: number): boolean {
  return stateFor(index) === 'error'
}

/** 步骤标签的 aria 文案：基句 + 完成/错误后缀，随语言切换实时更新。 */
function stepAria(index: number, label: string): string {
  const base = t('common.stepAria', { step: index + 1, label })
  if (isDone(index)) return base + t('common.stepDoneSuffix')
  if (isError(index)) return base + t('common.stepErrorSuffix')
  return base
}
</script>

<template>
  <nav class="step-track-wrap" :aria-label="ariaLabel || t('common.stepNav')">
    <ol class="step-track">
      <li
        v-for="(item, index) in steps"
        :key="item.key"
        :class="{ active: current === index, done: isDone(index), error: isError(index) }"
      >
        <button
          type="button"
          class="step-tab"
          :disabled="disabled"
          :aria-current="current === index ? 'step' : undefined"
          :aria-label="stepAria(index, item.label)"
          @click="select(index)"
        >
          <span class="step-circle">
            <AppIcon v-if="isDone(index)" name="check" :size="13" :stroke-width="2.2" />
            <span v-else>{{ index + 1 }}</span>
          </span>
          <span class="step-label">{{ item.label }}</span>
        </button>
      </li>
    </ol>
  </nav>
</template>

<style scoped>
.step-track-wrap {
  display: flex;
  align-items: center;
  min-height: 80px;
  margin: -24px -24px 0;
  padding: 0 24px;
  border: 0;
  border-bottom: 1px solid var(--border-soft);
  border-radius: 0;
  background: transparent;
}

.step-track {
  display: flex;
  align-items: flex-start;
  width: 100%;
  margin: 0;
  padding: 0;
  list-style: none;
}

.step-track li {
  position: relative;
  flex: 1;
  min-width: 0;
}

.step-track li:not(:last-child)::after {
  content: "";
  position: absolute;
  top: 14px;
  left: calc(50% + 19px);
  right: calc(-50% + 19px);
  height: 1px;
  background: var(--border);
}

.step-track li.done:not(:last-child)::after {
  background: rgba(74, 158, 255, 0.55);
}

.step-tab {
  position: relative;
  z-index: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 5px;
  width: 100%;
  padding: 0 4px;
  border: 0;
  background: transparent;
  color: var(--muted);
  text-align: center;
  cursor: pointer;
}

.step-tab:disabled {
  cursor: default;
  opacity: 0.72;
}

.step-tab:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: 2px;
  border-radius: 3px;
}

.step-circle {
  display: grid;
  place-items: center;
  width: 28px;
  height: 28px;
  border: 2px solid var(--border);
  border-radius: 50%;
  background: var(--bg-deep);
  color: var(--muted);
  font-family: var(--mono);
  font-size: 12px;
  font-weight: 600;
  transition: border-color 0.14s ease, background 0.14s ease, color 0.14s ease;
}

.step-tab:hover:not(:disabled) .step-circle {
  border-color: var(--accent-2);
  color: var(--accent-2);
}

.step-track li.active .step-circle {
  border-color: var(--accent);
  background: var(--accent);
  color: #ffffff;
  box-shadow: 0 0 0 4px rgba(74, 158, 255, 0.14);
}

.step-track li.done .step-circle {
  border-color: rgba(108, 192, 112, 0.65);
  background: rgba(108, 192, 112, 0.12);
  color: var(--ok);
}

.step-track li.error .step-circle {
  border-color: var(--err);
  background: rgba(226, 106, 106, 0.12);
  color: var(--err);
}

.step-track li.active.error .step-circle {
  border-color: var(--err);
  background: rgba(226, 106, 106, 0.12);
  color: var(--err);
  box-shadow: 0 0 0 4px rgba(226, 106, 106, 0.14);
}

.step-label {
  max-width: 100%;
  overflow: hidden;
  color: var(--muted);
  font-size: 12px;
  font-weight: 600;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.step-track li.active .step-label {
  color: var(--accent-2);
}

.step-track li.done .step-label {
  color: #b9c9b9;
}

@media (max-width: 900px) {
  .step-track-wrap {
    margin-top: -14px;
    margin-left: -14px;
    margin-right: -14px;
    padding-left: 14px;
    padding-right: 14px;
  }

  .step-label {
    font-size: 11px;
  }
}

@media (max-width: 560px) {
  .step-track-wrap {
    padding-top: 13px;
    padding-bottom: 10px;
  }

  .step-circle {
    width: 25px;
    height: 25px;
    font-size: 11px;
  }

  .step-track li:not(:last-child)::after {
    top: 12px;
    left: calc(50% + 17px);
    right: calc(-50% + 17px);
  }

  .step-label {
    font-size: 10px;
    white-space: normal;
  }
}
</style>
