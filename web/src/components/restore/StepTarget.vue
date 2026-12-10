<script setup lang="ts">
import { ref } from 'vue'
import type { RestoreConflict } from '../../api/types'
import AppIcon from '../AppIcon.vue'
import FsPicker from '../FsPicker.vue'

const props = defineProps<{
  modelValue: string
  conflict: RestoreConflict
  backupTarget: string
  sourcePath: string
  exportHref: string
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
  const source = props.sourcePath.trim()
  if (source === '') return
  emit('update:modelValue', source)
}

const conflictOptions: { value: RestoreConflict; title: string; desc: string }[] = [
  { value: 'overwrite', title: '覆盖', desc: '目标目录已有同名文件时直接替换。' },
  { value: 'skip', title: '跳过', desc: '保留已有文件，同名项跳过并计入报告。' },
  { value: 'rename', title: '重命名', desc: '为新恢复的文件生成不冲突的名称。' },
]

function onInput(event: Event): void {
  const target = event.target
  emit('update:modelValue', target instanceof HTMLInputElement ? target.value : '')
}
</script>

<template>
  <div class="step-body">
    <div class="field" :class="{ invalid: error }">
      <span class="field-label">恢复路径映射</span>
      <div class="path-map">
        <div class="path-map-side">
          <span class="path-map-label">原路径</span>
          <div class="path-map-source" :title="sourcePath.trim()">
            <span class="path-map-source-text">{{ sourcePath.trim() || '—' }}</span>
          </div>
        </div>
        <AppIcon class="path-map-arrow" name="arrow-left" :size="18" />
        <div class="path-map-side">
          <div class="path-map-head">
            <label class="path-map-label" for="field-restore-target">新路径</label>
            <button
              type="button"
              class="link-btn"
              :disabled="sourcePath.trim() === ''"
              title="把恢复目标设为任务的源目录"
              @click="useOriginalPath"
            >
              使用原路径
            </button>
          </div>
          <div class="path-input">
            <input
              id="field-restore-target"
              type="text"
              class="text-input"
              :value="modelValue"
              placeholder="例如：D:\restore 或 /srv/restore"
              :aria-invalid="Boolean(error)"
              @input="onInput"
            />
            <button type="button" class="btn btn-ghost" @click="pickerOpen = true">浏览…</button>
          </div>
        </div>
      </div>
      <div v-if="error" class="field-error">{{ error }}</div>
    </div>

    <div v-if="exportHref" class="target-export">
      <a class="btn btn-ghost" :href="exportHref" target="_blank" rel="noopener">
        导出此版本为 zip
      </a>
    </div>

    <div v-if="backupTarget" class="panel-note">
      任务备份目标：{{ backupTarget }}
      <p>
        这是备份卷所在位置，仅作提示，不会自动填入恢复目标；请不要把恢复目录与备份目录混用。
      </p>
    </div>

    <div class="field">
      <span class="field-label">冲突处理策略</span>
      <div class="radio-cards radio-cards-3" role="radiogroup" aria-label="冲突处理策略">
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
      title="选择恢复目标目录"
      :initial-path="modelValue"
      @select="applyTarget"
      @close="pickerOpen = false"
    />
  </div>
</template>

<style scoped>
.target-export {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
  margin: -2px 0 14px;
}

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
