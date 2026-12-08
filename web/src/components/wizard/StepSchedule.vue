<script setup lang="ts">
import type { FieldErrors, TaskForm } from './form'
import { ALL_DAYS } from './form'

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
          <span class="radio-desc">每天（或指定星期）在某个时刻运行。</span>
        </label>
        <label class="radio-card" :class="{ active: form.schedule_mode === 'interval' }">
          <input v-model="form.schedule_mode" type="radio" value="interval" name="schedule-mode" />
          <span class="radio-title">间隔运行</span>
          <span class="radio-desc">按上次运行时间起算的间隔触发。</span>
        </label>
      </div>
    </div>

    <div v-if="form.schedule_mode === 'fixed'" class="form-grid">
      <div class="field" :class="{ invalid: errors.schedule }">
        <label class="field-label" for="field-schedule">运行时间</label>
        <input
          id="field-schedule"
          v-model="form.schedule_time"
          type="time"
          class="text-input"
          :aria-invalid="Boolean(errors.schedule)"
        />
        <div v-if="errors.schedule" class="field-error">{{ errors.schedule }}</div>
        <div v-else class="hint">本地时间，格式 HH:MM。</div>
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
        <div v-else class="hint">从上次运行结束时间起算。例如 6h 表示每 6 小时。</div>
      </div>
    </div>

    <div class="field" :class="{ invalid: errors.schedule_days }">
      <span class="field-label">星期过滤</span>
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
      <div class="day-shortcuts">
        <button type="button" class="link-btn" @click="selectAll(form)">每天</button>
        <button type="button" class="link-btn" @click="selectWorkdays(form)">工作日</button>
      </div>
      <div v-if="errors.schedule_days" class="field-error">{{ errors.schedule_days }}</div>
      <div v-else-if="form.schedule_mode === 'interval'" class="hint">
        间隔计划按上次运行时间计算，不使用星期过滤（保存为 all）。
      </div>
      <div v-else class="hint">仅在选中的星期触发固定时间计划。</div>
    </div>

    <div class="field">
      <label class="check-row">
        <input type="checkbox" checked disabled />
        <span>启用计划</span>
      </label>
      <div class="hint">P1 任务计划始终启用；如需停用，请在任务列表使用“禁用”。</div>
    </div>
  </div>
</template>
