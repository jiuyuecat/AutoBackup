<script setup lang="ts">
import type { FieldErrors, TaskForm } from './form'
import { ALL_DAYS, addScheduleTime, isValidClockTime, removeScheduleTime } from './form'

defineProps<{
  form: TaskForm
  errors: FieldErrors
}>()

const DAY_LABELS: Record<string, string> = {
  '1': '周一',
  '2': '周二',
  '3': '周三',
  '4': '周四',
  '5': '周五',
  '6': '周六',
  '7': '周日',
}

function canAddTime(form: TaskForm): boolean {
  return isValidClockTime(form.schedule_time) && !form.schedule_times.includes(form.schedule_time.trim())
}

function toggleDay(form: TaskForm, day: string): void {
  if (form.schedule_mode !== 'fixed') return
  const index = form.days.indexOf(day)
  if (index >= 0) form.days.splice(index, 1)
  else form.days.push(day)
}

function selectAll(form: TaskForm): void {
  form.days = [...ALL_DAYS]
}

function selectWorkdays(form: TaskForm): void {
  form.days = ['1', '2', '3', '4', '5']
}
</script>

<template>
  <div class="step-body">
    <div class="field">
      <span class="field-label">计划类型</span>
      <div class="radio-cards">
        <label class="radio-card" :class="{ active: form.schedule_mode === 'fixed' }">
          <input v-model="form.schedule_mode" type="radio" value="fixed" name="schedule-mode" />
          <span class="radio-title">固定时间</span>
        </label>
        <label class="radio-card" :class="{ active: form.schedule_mode === 'interval' }">
          <input v-model="form.schedule_mode" type="radio" value="interval" name="schedule-mode" />
          <span class="radio-title">间隔运行</span>
        </label>
      </div>
    </div>

    <div v-if="form.schedule_mode === 'fixed'" class="form-grid">
      <div class="field" :class="{ invalid: errors.schedule }">
        <label class="field-label" for="field-schedule">运行时间（可添加多个）</label>
        <div class="chip-input">
          <input
            id="field-schedule"
            v-model="form.schedule_time"
            type="time"
            class="text-input"
            :aria-invalid="Boolean(errors.schedule)"
            @keydown.enter.prevent="addScheduleTime(form)"
          />
          <button
            type="button"
            class="btn btn-ghost"
            :disabled="!canAddTime(form)"
            @click="addScheduleTime(form)"
          >
            添加时间
          </button>
        </div>
        <div v-if="form.schedule_times.length" class="chips">
          <span v-for="time in form.schedule_times" :key="time" class="chip">
            <code class="chip-text">{{ time }}</code>
            <button
              type="button"
              class="chip-remove"
              :aria-label="`删除时间 ${time}`"
              @click="removeScheduleTime(form, time)"
            >
              ×
            </button>
          </span>
        </div>
        <div v-if="errors.schedule" class="field-error">{{ errors.schedule }}</div>
      </div>
    </div>

    <div v-else class="form-grid">
      <div class="field" :class="{ invalid: errors.schedule }">
        <label class="field-label" for="field-schedule">运行间隔</label>
        <div class="inline-fields">
          <input
            id="field-schedule"
            v-model.number="form.interval_value"
            type="number"
            class="text-input"
            min="1"
            step="1"
            :aria-invalid="Boolean(errors.schedule)"
          />
          <select v-model="form.interval_unit" class="text-input">
            <option value="m">分钟</option>
            <option value="h">小时</option>
            <option value="d">天</option>
          </select>
        </div>
        <div v-if="errors.schedule" class="field-error">{{ errors.schedule }}</div>
      </div>
    </div>

    <div class="field" :class="{ invalid: errors.schedule_days }">
      <div class="field-head">
        <span class="field-label">星期过滤</span>
        <div class="day-shortcuts">
          <button type="button" class="link-btn" @click="selectAll(form)">每天</button>
          <button type="button" class="link-btn" @click="selectWorkdays(form)">工作日</button>
        </div>
      </div>
      <div class="day-row">
        <button
          v-for="day in ALL_DAYS"
          :key="day"
          type="button"
          class="day-btn"
          :class="{ active: form.days.includes(day) }"
          :disabled="form.schedule_mode !== 'fixed'"
          @click="toggleDay(form, day)"
        >
          {{ DAY_LABELS[day] }}
        </button>
      </div>
      <div v-if="errors.schedule_days" class="field-error">{{ errors.schedule_days }}</div>
    </div>
  </div>
</template>

<style scoped>
.field-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
</style>
