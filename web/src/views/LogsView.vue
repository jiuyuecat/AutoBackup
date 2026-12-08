<script setup lang="ts">
import { computed, ref } from 'vue'
import LogPanel from '../components/LogPanel.vue'
import { useAppStore } from '../stores/app'

const store = useAppStore()
const taskFilter = ref('')
const levelFilter = ref('')

const LEVELS = [
  { value: '', label: '全部级别' },
  { value: 'trace', label: 'TRACE' },
  { value: 'debug', label: 'DEBUG' },
  { value: 'info', label: 'INFO' },
  { value: 'warn', label: 'WARN' },
  { value: 'error', label: 'ERROR' },
]

const taskOptions = computed(() => {
  const byID = new Map<string, { id: string; name: string }>()
  for (const task of store.tasks) {
    byID.set(task.id, { id: task.id, name: task.name })
  }
  for (const task of store.snapshot.tasks) {
    if (!byID.has(task.id)) byID.set(task.id, { id: task.id, name: task.name })
  }
  return [...byID.values()].sort((a, b) => a.id.localeCompare(b.id))
})

const filtered = computed(() => {
  const level = levelFilter.value
  const taskID = taskFilter.value
  const target = taskOptions.value.find((task) => task.id === taskID)
  return store.snapshot.logs.filter((entry) => {
    if (level !== '' && String(entry.level).toLowerCase() !== level) return false
    if (taskID !== '') {
      const message = String(entry.msg)
      const byID = message.includes(taskID)
      const byName = target !== undefined && target.name !== '' && message.includes(target.name)
      if (!byID && !byName) return false
    }
    return true
  })
})

const emptyText = computed(() => {
  if (store.snapshot.logs.length === 0) return '暂无日志'
  return '当前筛选条件下没有日志'
})
</script>

<template>
  <div class="logs-page">
    <div class="page-head">
      <div>
        <h1 class="page-title">日志</h1>
        <p class="hint">SSE 实时日志（内存缓冲最近 500 条），支持按任务与级别筛选。</p>
      </div>
    </div>

    <section class="card" aria-labelledby="logs-title">
      <div class="card-h">
        <h2 id="logs-title">实时日志</h2>
        <span class="hint">显示 {{ filtered.length }} / {{ store.snapshot.logs.length }} 条</span>
      </div>

      <div class="log-filters">
        <label class="filter-field">
          <span>任务</span>
          <select v-model="taskFilter" class="text-input">
            <option value="">全部任务</option>
            <option v-for="task in taskOptions" :key="task.id" :value="task.id">
              {{ task.name }}（{{ task.id }}）
            </option>
          </select>
        </label>
        <label class="filter-field">
          <span>级别</span>
          <select v-model="levelFilter" class="text-input">
            <option v-for="level in LEVELS" :key="level.value" :value="level.value">
              {{ level.label }}
            </option>
          </select>
        </label>
        <div class="hint">任务筛选用日志文本匹配任务 ID 或名称（当前 API 日志条目不含 task_id）。</div>
      </div>

      <LogPanel :entries="filtered" :limit="0" tall :empty-text="emptyText" />
    </section>
  </div>
</template>
