<script setup lang="ts">
import type { FieldErrors, TaskForm } from './form'
import StepOptions from './StepOptions.vue'
import StepSchedule from './StepSchedule.vue'

defineProps<{
  form: TaskForm
  errors: FieldErrors
}>()
</script>

<template>
  <div class="step-body">
    <StepSchedule :form="form" :errors="errors" />
    <hr class="section-divider" />
    <StepOptions :form="form" :errors="errors" />
  </div>
</template>

<style scoped>
.section-divider {
  margin: 0 0 16px;
  border: 0;
  border-top: 1px solid var(--border-soft);
}
</style>
