<script setup lang="ts">
import type { FieldErrors, TaskForm } from './form'
import { typeDescription } from '../../utils/format'

defineProps<{
  form: TaskForm
  errors: FieldErrors
}>()
</script>

<template>
  <div class="step-body">
    <div class="panel-note">
      <strong>{{ form.type === 'incremental' ? '增量任务' : '全量任务' }}</strong>
      <p>{{ typeDescription(form.type) }}</p>
    </div>

    <template v-if="form.type === 'full'">
      <div class="field">
        <label class="check-row" for="field-auto_delete">
          <input id="field-auto_delete" v-model="form.auto_delete" type="checkbox" />
          <span>自动删除旧备份</span>
        </label>
        <div class="hint">按修改时间保留最新的若干份备份文件。</div>
      </div>

      <div class="form-grid">
        <div class="field" :class="{ invalid: errors.keep_count }">
          <label class="field-label" for="field-keep_count">保留份数</label>
          <input
            id="field-keep_count"
            v-model.number="form.keep_count"
            type="number"
            class="text-input"
            min="0"
            step="1"
            :disabled="!form.auto_delete"
            :aria-invalid="Boolean(errors.keep_count)"
          />
          <div v-if="errors.keep_count" class="field-error">{{ errors.keep_count }}</div>
          <div v-else class="hint">
            {{ form.auto_delete ? '每次成功后清理，只保留最新 N 份。' : '启用“自动删除旧备份”后生效。' }}
          </div>
        </div>
      </div>
    </template>

    <template v-else>
      <div class="form-grid">
        <div class="field" :class="{ invalid: errors.keep_versions }">
          <label class="field-label" for="field-keep_versions">保留版本数</label>
          <input
            id="field-keep_versions"
            v-model.number="form.keep_versions"
            type="number"
            class="text-input"
            min="0"
            step="1"
            :aria-invalid="Boolean(errors.keep_versions)"
          />
          <div v-if="errors.keep_versions" class="field-error">{{ errors.keep_versions }}</div>
          <div v-else class="hint">0 表示不限；最新版本永远保留。</div>
        </div>

        <div class="field" :class="{ invalid: errors.keep_time }">
          <label class="field-label" for="field-keep_time">保留时间</label>
          <input
            id="field-keep_time"
            v-model="form.keep_time"
            type="text"
            class="text-input"
            placeholder="例如 30d、12h、60m"
            :aria-invalid="Boolean(errors.keep_time)"
          />
          <div v-if="errors.keep_time" class="field-error">{{ errors.keep_time }}</div>
          <div v-else class="hint">留空表示不限；支持 Nm、Nh、Nd。</div>
        </div>
      </div>
    </template>
  </div>
</template>
