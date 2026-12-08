<script setup lang="ts">
import type { ActiveProgress } from '../api/types'
import { formatBytes, formatSpeed, phaseLabel, progressPercent } from '../utils/format'

defineProps<{ active: ActiveProgress[] }>()

function filesDone(item: ActiveProgress): number {
  return Number(item.files_done) || 0
}

function filesTotal(item: ActiveProgress): number {
  return Number(item.files_total) || 0
}

function percent(item: ActiveProgress): number {
  return progressPercent(item.bytes_done, item.bytes_total)
}
</script>

<template>
  <section v-if="active.length" class="card" aria-labelledby="active-title">
    <div class="card-h">
      <h2 id="active-title">运行中</h2>
      <span class="hint">{{ active.length }} 个任务正在执行</span>
    </div>
    <div class="active-list">
      <article v-for="item in active" :key="item.task_id" class="active-item">
        <div class="active-head">
          <span class="active-name">{{ item.task_id }}</span>
          <span class="active-phase">{{ phaseLabel(item.phase) }}</span>
        </div>
        <div class="active-stats">
          <span>文件 {{ filesDone(item) }} / {{ filesTotal(item) }}</span>
          <span>
            {{ formatBytes(item.bytes_done) }} / {{ formatBytes(item.bytes_total) }} ·
            {{ percent(item).toFixed(1) }}%
          </span>
        </div>
        <div
          class="progress-track"
          role="progressbar"
          aria-valuemin="0"
          aria-valuemax="100"
          :aria-valuenow="Math.round(percent(item))"
        >
          <div class="progress-fill" :style="{ width: `${percent(item)}%` }"></div>
        </div>
        <div class="active-speed">
          读 {{ formatSpeed(item.read_speed) }} · 写 {{ formatSpeed(item.write_speed) }}
        </div>
        <div class="active-file">当前文件：{{ item.current_file || '—' }}</div>
        <div class="active-file">输出：{{ item.output_path || '—' }}</div>
      </article>
    </div>
  </section>
</template>
