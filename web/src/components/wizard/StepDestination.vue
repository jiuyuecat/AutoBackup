<script setup lang="ts">
import { ref } from 'vue'
import FsPicker from '../FsPicker.vue'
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

const compressionOptions = [
  { value: 1, label: '1 · 最快，压缩率最低' },
  { value: 2, label: '2' },
  { value: 3, label: '3' },
  { value: 4, label: '4' },
  { value: 5, label: '5' },
  { value: 6, label: '6 · 默认' },
  { value: 7, label: '7' },
  { value: 8, label: '8' },
  { value: 9, label: '9 · 最慢，压缩率最高' },
]
</script>

<template>
  <div class="step-body">
    <div class="field" :class="{ invalid: errors.target_path }">
      <label class="field-label" for="field-target_path">备份目标目录</label>
      <div class="path-input">
        <input
          id="field-target_path"
          v-model="form.target_path"
          type="text"
          class="text-input"
          placeholder="例如：D:\backup 或 /var/backups/autobackup"
          :aria-invalid="Boolean(errors.target_path)"
        />
        <button type="button" class="btn btn-ghost" @click="pickerOpen = true">浏览…</button>
      </div>
      <div v-if="errors.target_path" class="field-error">{{ errors.target_path }}</div>
      <div v-else class="hint">备份文件写入此目录，必须是绝对路径；不存在时任务运行时自动创建。</div>
    </div>

    <div class="form-grid">
      <div class="field" :class="{ invalid: errors.compression_level }">
        <label class="field-label" for="field-compression_level">压缩级别</label>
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
        <div v-else class="hint">越高越省空间，但 CPU 与耗时也越高。</div>
      </div>
    </div>

    <div v-if="form.type === 'incremental'" class="form-grid">
      <div class="field" :class="{ invalid: errors.blocksize }">
        <label class="field-label" for="field-blocksize">块大小（MiB）</label>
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
        <div v-else class="hint">默认 1 MiB；只在增量任务中生效。</div>
      </div>

      <div class="field" :class="{ invalid: errors.dblock_size }">
        <label class="field-label" for="field-dblock_size">数据卷大小（MiB）</label>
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
        <div v-else class="hint">默认 50 MiB；写满一个 dblock 后封卷。</div>
      </div>
    </div>

    <div v-else class="hint panel-note">
      全量任务不使用块大小与数据卷参数；当前表单会保留默认值并在保存时一并提交。
    </div>

    <FsPicker
      :open="pickerOpen"
      title="选择备份目标目录"
      :initial-path="form.target_path"
      @select="applyTarget"
      @close="pickerOpen = false"
    />
  </div>
</template>
