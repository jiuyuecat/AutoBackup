<script setup lang="ts">
import { computed } from 'vue'
import type { RestoreConflict, RestoreJob, RestoreVersion, TaskDTO } from '../../api/types'
import { t } from '../../i18n'
import { typeLabel } from '../../utils/format'
import { conflictLabel, versionMeta, versionTitle } from '../../utils/restore'
import RestoreJobPanel from './RestoreJobPanel.vue'

const props = defineProps<{
  task: TaskDTO | null
  version: RestoreVersion | null
  scope: 'all' | 'selected'
  paths: string[]
  targetDir: string
  conflict: RestoreConflict
  job: RestoreJob | null
  jobError: string
  pending: boolean
  exportZip: boolean
  browserDownload: boolean
  backupBusy: boolean
}>()

const emit = defineEmits<{
  (event: 'update:exportZip', value: boolean): void
  (event: 'update:browserDownload', value: boolean): void
}>()

function toggleExportZip(event: Event): void {
  const checked = (event.target as HTMLInputElement).checked
  emit('update:exportZip', checked)
  if (checked) emit('update:browserDownload', false)
}

function toggleBrowserDownload(event: Event): void {
  const checked = (event.target as HTMLInputElement).checked
  emit('update:browserDownload', checked)
  if (checked) emit('update:exportZip', false)
}

const scopeLabel = computed(() => {
  const version = props.version
  if (version === null) return '—'
  if (version.kind === 'full') return t('restore.confirm.fullZip')
  if (props.paths.length > 0) return t('restore.confirm.pathsCount', { count: props.paths.length })
  return t('restore.confirm.wholeVersion')
})

const conflictText = computed(() => conflictLabel(props.conflict))
</script>

<template>
  <div class="step-body">
    <div class="restore-summary">
      <div class="summary-item">
        <div class="summary-label">{{ t('restore.confirm.task') }}</div>
        <div class="summary-value">
          {{ task?.name ?? '—' }}
          <span v-if="task" class="type-pill" :class="`type-${task.type}`">
            {{ typeLabel(task.type) }}
          </span>
        </div>
      </div>
      <div class="summary-item">
        <div class="summary-label">{{ t('restore.confirm.version') }}</div>
        <div class="summary-value">{{ version ? versionTitle(version) : '—' }}</div>
        <div v-if="version" class="hint">{{ versionMeta(version) }}</div>
      </div>
      <div class="summary-item">
        <div class="summary-label">{{ t('restore.confirm.scope') }}</div>
        <div class="summary-value">{{ scopeLabel }}</div>
        <div v-if="version?.kind === 'incremental' && scope === 'selected'" class="hint">
          {{ paths.length > 0 ? t('restore.confirm.selectedNote') : t('restore.confirm.emptyPathsNote') }}
        </div>
      </div>
      <div class="summary-target-row">
        <div class="summary-item">
          <div class="summary-label">{{ t('restore.confirm.target') }}</div>
          <div class="summary-value summary-mono">{{ targetDir || '—' }}</div>
        </div>
        <div class="summary-item">
          <div class="summary-label">{{ t('restore.confirm.conflict') }}</div>
          <div class="summary-value">{{ conflictText }}</div>
        </div>
      </div>
    </div>

    <div v-if="paths.length > 0" class="restore-summary-paths">
      <div class="chips">
        <span v-for="path in paths.slice(0, 8)" :key="path" class="chip">
          <span class="chip-text" :title="path">{{ path }}</span>
        </span>
        <span v-if="paths.length > 8" class="hint">{{ t('restore.confirm.morePaths', { count: paths.length }) }}</span>
      </div>
    </div>

    <div class="restore-export-options">
      <label class="check-row">
        <input
          type="checkbox"
          :checked="exportZip"
          @change="toggleExportZip"
        />
        <span>{{ t('restore.confirm.exportZip') }}</span>
      </label>
      <label class="check-row">
        <input
          type="checkbox"
          :checked="browserDownload"
          @change="toggleBrowserDownload"
        />
        <span>{{ t('restore.confirm.browserDownload') }}</span>
      </label>
    </div>

    <p v-if="backupBusy && !browserDownload" class="inline-banner" role="alert">
      {{ t('restore.busy') }}
    </p>

    <RestoreJobPanel
      :job="job"
      :error="jobError"
      :pending="pending"
    />
  </div>
</template>

<style scoped>
.restore-summary {
  grid-template-columns: repeat(3, minmax(0, 1fr));
}

.summary-target-row {
  display: contents;
}

.summary-target-row > .summary-item:first-child {
  grid-column: span 2;
}

@media (max-width: 900px) {
  .restore-summary {
    grid-template-columns: 1fr;
  }

  .summary-target-row > .summary-item:first-child {
    grid-column: auto;
  }
}
</style>

<style scoped>
.restore-export-options {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px 24px;
  margin: 4px 0 12px;
}
</style>
