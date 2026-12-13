<script setup lang="ts">
import { t } from '../../i18n'
import type { FieldErrors, TaskForm } from './form'

defineProps<{
  form: TaskForm
  errors: FieldErrors
}>()
</script>

<template>
  <div class="step-body">
    <template v-if="form.type === 'full'">
      <div class="field">
        <label class="check-row" for="field-auto_delete">
          <input id="field-auto_delete" v-model="form.auto_delete" type="checkbox" />
          <span>{{ t('wizard.autoDelete') }}</span>
        </label>
      </div>

      <div class="form-grid">
        <div class="field" :class="{ invalid: errors.keep_count }">
          <label class="field-label" for="field-keep_count">{{ t('wizard.keepCount') }}</label>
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
          <div v-else-if="!form.auto_delete" class="hint">
            {{ t('wizard.autoDeleteHint') }}
          </div>
        </div>
      </div>
    </template>

    <template v-else>
      <div class="form-grid">
        <div class="field" :class="{ invalid: errors.keep_versions }">
          <label class="field-label" for="field-keep_versions">{{ t('wizard.keepVersions') }}</label>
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
        </div>

        <div class="field" :class="{ invalid: errors.keep_time }">
          <label class="field-label" for="field-keep_time">{{ t('wizard.keepTime') }}</label>
          <input
            id="field-keep_time"
            v-model="form.keep_time"
            type="text"
            class="text-input"
            :placeholder="t('wizard.keepTimePlaceholder')"
            :aria-invalid="Boolean(errors.keep_time)"
          />
          <div v-if="errors.keep_time" class="field-error">{{ errors.keep_time }}</div>
        </div>
      </div>
    </template>
  </div>
</template>
