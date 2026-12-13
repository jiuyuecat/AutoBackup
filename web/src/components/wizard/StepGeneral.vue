<script setup lang="ts">
import AppIcon from '../AppIcon.vue'
import { t } from '../../i18n'
import type { FieldErrors, TaskForm } from './form'

defineProps<{
  form: TaskForm
  errors: FieldErrors
  isEdit: boolean
}>()
</script>

<template>
  <div class="step-body">
    <div class="field" :class="{ invalid: errors.name }">
      <label class="field-label field-label-strong" for="field-name">
        {{ t('wizard.nameLabel') }} <span class="required-mark">*</span>
      </label>
      <input
        id="field-name"
        v-model="form.name"
        type="text"
        class="text-input"
        maxlength="100"
        :placeholder="t('wizard.namePlaceholder')"
        :aria-invalid="Boolean(errors.name)"
      />
      <div v-if="errors.name" class="field-error">{{ errors.name }}</div>
    </div>

    <div class="field" :class="{ invalid: errors.id }">
      <label class="field-label field-label-strong" for="field-id">
        {{ t('wizard.idLabel') }} <span class="required-mark">*</span>
      </label>
      <input
        id="field-id"
        v-model="form.id"
        type="text"
        class="text-input"
        :disabled="isEdit"
        maxlength="64"
        :placeholder="t('wizard.idPlaceholder')"
        :aria-invalid="Boolean(errors.id)"
      />
      <div v-if="errors.id" class="field-error">{{ errors.id }}</div>
    </div>

    <div class="field">
      <span class="field-label field-label-strong">{{ t('wizard.backupType') }}</span>
      <div
        class="radio-cards radio-cards-task-type"
        :class="{ 'is-incremental': form.type === 'incremental' }"
        role="radiogroup"
        :aria-label="t('wizard.backupType')"
      >
        <span class="task-type-thumb" aria-hidden="true"></span>
        <label class="radio-card" :class="{ active: form.type === 'full' }">
          <input v-model="form.type" type="radio" value="full" name="task-type" />
          <span class="radio-title">{{ t('wizard.typeFull') }}</span>
          <span class="radio-info" :title="t('wizard.typeFullHint')">
            <AppIcon name="info" :size="15" />
          </span>
        </label>
        <label class="radio-card" :class="{ active: form.type === 'incremental' }">
          <input v-model="form.type" type="radio" value="incremental" name="task-type" />
          <span class="radio-title">{{ t('wizard.typeIncremental') }}</span>
          <span class="radio-info" :title="t('wizard.typeIncrementalHint')">
            <AppIcon name="info" :size="15" />
          </span>
        </label>
      </div>
      <div v-if="errors.type" class="field-error">{{ errors.type }}</div>
    </div>

    <div class="field">
      <label class="check-row" for="field-enabled">
        <input id="field-enabled" v-model="form.enabled" type="checkbox" />
        <span>{{ t('wizard.enableTask') }}</span>
      </label>
    </div>
  </div>
</template>
