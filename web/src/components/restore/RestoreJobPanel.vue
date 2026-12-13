<script setup lang="ts">
import { computed } from 'vue'
import type { RestoreJob } from '../../api/types'
import { locale, t } from '../../i18n'
import { formatBytes, progressPercent, statusInfo } from '../../utils/format'

const props = defineProps<{
  job: RestoreJob | null
  error: string
  pending: boolean
}>()

const status = computed(() => statusInfo(props.job?.status))
const percent = computed(() => {
  const job = props.job
  if (job === null) return 0
  if (job.bytes_total > 0) return progressPercent(job.bytes_done, job.bytes_total)
  return progressPercent(job.files_done, job.files_total)
})
const warningCount = computed(() => {
  const job = props.job
  if (job === null) return 0
  return Math.max(job.warning_count, job.warnings.length)
})

function timeLabel(value: string): string {
  if (value === '') return '—'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleString(locale.value === 'zh-CN' ? 'zh-CN' : 'en-US', { hour12: false })
}
</script>

<template>
  <section class="restore-job-card" aria-labelledby="restore-job-title">
    <div class="card-h">
      <div class="card-title-group">
        <h2 id="restore-job-title">{{ job?.export_zip ? t('restore.job.exportProgress') : t('restore.job.restoreProgress') }}</h2>
      </div>
      <span v-if="job" class="status-pill" :class="`tone-${status.tone}`">
        <span class="status-dot"></span>{{ t('restore.job.phase', { label: status.label }) }}
      </span>
    </div>

    <div v-if="error" class="inline-banner" role="alert">{{ error }}</div>

    <div v-if="job === null && pending" class="empty">
      {{ t('restore.job.pending') }}
    </div>
    <div v-else-if="job === null" class="empty">{{ t('restore.job.idle') }}</div>

    <template v-else>
      <div class="active-stats">
        <span>{{ t('restore.job.files', { done: job.files_done, total: job.files_total }) }}</span>
        <span>
          {{ formatBytes(job.bytes_done) }} / {{ formatBytes(job.bytes_total) }} ·
          {{ percent.toFixed(1) }}%
        </span>
      </div>
      <div
        class="progress-track"
        role="progressbar"
        aria-valuemin="0"
        aria-valuemax="100"
        :aria-valuenow="Math.round(percent)"
      >
        <div class="progress-fill" :style="{ width: `${percent}%` }"></div>
      </div>

      <div v-if="job.export_zip" class="active-file">
        {{ t('restore.job.outputFile', { path: job.output_path || '—' }) }}
      </div>
      <div v-else class="active-file">{{ t('restore.job.currentFile', { path: job.current_file || '—' }) }}</div>

      <div class="restore-result">
        <div class="result-item">
          <div class="result-num">{{ job.export_zip ? job.exported : job.restored }}</div>
          <div class="result-label">{{ job.export_zip ? t('restore.job.exportedFiles') : t('restore.job.restoredFiles') }}</div>
        </div>
        <div v-if="!job.export_zip" class="result-item">
          <div class="result-num">{{ job.skipped }}</div>
          <div class="result-label">{{ t('restore.job.skipped') }}</div>
        </div>
        <div class="result-item">
          <div class="result-num" :class="{ 'result-warn': warningCount > 0 }">
            {{ warningCount }}
          </div>
          <div class="result-label">{{ t('restore.job.warnings') }}</div>
        </div>
      </div>

      <div
        v-if="job.error && job.status !== 'cancelled'"
        class="inline-banner restore-error"
        role="alert"
      >
        {{
          t('restore.job.failed', {
            kind: job.export_zip ? t('restore.job.exportFailed') : t('restore.job.restoreFailed'),
            message: job.error,
          })
        }}
      </div>
      <p v-else-if="job.error" class="hint restore-times">{{ job.error }}</p>

      <div v-if="job.warnings.length > 0" class="restore-warnings">
        <h3 class="restore-warnings-title">{{ t('restore.job.warningDetails') }}</h3>
        <ul class="warning-list">
          <li v-for="(warning, index) in job.warnings" :key="index">{{ warning }}</li>
        </ul>
        <p v-if="warningCount > job.warnings.length" class="hint">
          {{ t('restore.job.moreWarnings', { count: warningCount - job.warnings.length }) }}
        </p>
      </div>
      <p v-else-if="warningCount > 0" class="hint">
        {{ t('restore.job.warningsNoDetails', { count: warningCount }) }}
      </p>

      <p class="hint restore-times">
        {{ t('restore.job.times', { start: timeLabel(job.started_at), end: timeLabel(job.finished_at) }) }}
      </p>
    </template>
  </section>
</template>
