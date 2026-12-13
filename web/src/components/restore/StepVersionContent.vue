<script setup lang="ts">
import type { IncrementalVersion, RestoreVersion } from '../../api/types'
import { t } from '../../i18n'
import StepContent from './StepContent.vue'
import StepVersion from './StepVersion.vue'

withDefaults(
  defineProps<{
    versions: RestoreVersion[]
    selectedKey: string
    loading: boolean
    error: string
    actionError: string
    deletingId: number | null
    taskId: string
    selectedVersion: RestoreVersion | null
    scope: 'all' | 'selected'
    paths: string[]
    /** 自定义扫描来源是只读的，隐藏删除版本入口。 */
    deletable?: boolean
  }>(),
  {
    deletable: true,
  },
)

const emit = defineEmits<{
  (event: 'update:selectedKey', value: string): void
  (event: 'retry'): void
  (event: 'delete', version: IncrementalVersion): void
  (event: 'update:scope', value: 'all' | 'selected'): void
  (event: 'update:paths', value: string[]): void
}>()
</script>

<template>
  <div class="step-body">
    <StepVersion
      :versions="versions"
      :selected-key="selectedKey"
      :loading="loading"
      :error="error"
      :action-error="actionError"
      :deleting-id="deletingId"
      :deletable="deletable"
      @update:selected-key="emit('update:selectedKey', $event)"
      @retry="emit('retry')"
      @delete="emit('delete', $event)"
    />

    <template v-if="selectedVersion !== null">
      <div class="version-content-divider" role="separator" aria-orientation="horizontal"></div>
      <StepContent
        :task-id="taskId"
        :version="selectedVersion"
        :scope="scope"
        :paths="paths"
        @update:scope="emit('update:scope', $event)"
        @update:paths="emit('update:paths', $event)"
      />
    </template>
    <p v-else-if="versions.length > 0" class="hint version-content-empty">
      {{ t('restore.versions.selectFirst') }}
    </p>
  </div>
</template>

<style scoped>
.version-content-divider {
  height: 1px;
  margin: 14px 0;
  border: 0;
  background: var(--border-soft);
}

.version-content-empty {
  margin: 6px 0 0;
}
</style>
