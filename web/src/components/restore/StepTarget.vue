<script setup lang="ts">
import { ref } from 'vue'
import type { RestoreConflict } from '../../api/types'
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
      <label class="field-label" for="field-restore-target">恢复目标目录</label>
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
        <button
          type="button"
          class="btn btn-ghost"
          :disabled="sourcePath.trim() === ''"
          title="把恢复目标设为任务的源目录"
          @click="useOriginalPath"
        >
          使用原路径
        </button>
        <button type="button" class="btn btn-ghost" @click="pickerOpen = true">浏览…</button>
      </div>
      <div v-if="error" class="field-error">{{ error }}</div>
      <div v-else class="hint">
        必须是绝对路径：Windows 盘符（如 D:\restore）或 / 开头（如 /srv/restore）。
        <template v-if="sourcePath">
          “使用原路径”会把恢复目标设为任务源目录 {{ sourcePath }}，请确认冲突策略。
        </template>
      </div>
    </div>

    <div v-if="exportHref" class="target-export">
      <a class="btn btn-ghost" :href="exportHref" target="_blank" rel="noopener">
        导出此版本为 zip
      </a>
      <span class="hint">将当前版本全部文件打包成一个 zip 下载，不需要填写恢复目标。</span>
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
      <div class="hint">策略只作用于恢复目标目录内已存在的文件。</div>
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
</style>
