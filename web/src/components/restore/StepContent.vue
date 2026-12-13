<script setup lang="ts">
import { computed } from 'vue'
import type { FullVersion, IncrementalVersion, RestoreVersion } from '../../api/types'
import { t } from '../../i18n'
import { formatBytes } from '../../utils/format'
import FullEntryList from './FullEntryList.vue'
import RestoreFileTree from './RestoreFileTree.vue'

const props = defineProps<{
  taskId: string
  version: RestoreVersion
  scope: 'all' | 'selected'
  paths: string[]
}>()

const emit = defineEmits<{
  (event: 'update:scope', value: 'all' | 'selected'): void
  (event: 'update:paths', value: string[]): void
}>()

const fullVersion = computed<FullVersion | null>(() =>
  props.version.kind === 'full' ? props.version : null,
)
const incrementalVersion = computed<IncrementalVersion | null>(() =>
  props.version.kind === 'incremental' ? props.version : null,
)

function setScope(value: 'all' | 'selected'): void {
  emit('update:scope', value)
}
</script>

<template>
  <div class="step-body">
    <template v-if="fullVersion !== null">
      <FullEntryList
        :key="fullVersion.name"
        :task-id="taskId"
        :version-name="fullVersion.name"
      />
    </template>

    <template v-else-if="incrementalVersion !== null">
      <div class="radio-cards" role="radiogroup" :aria-label="t('restore.scope.aria')">
        <label class="radio-card" :class="{ active: scope === 'all' }">
          <input
            type="radio"
            name="restore-scope"
            value="all"
            :checked="scope === 'all'"
            @change="setScope('all')"
          />
          <span class="radio-title">{{ t('restore.scope.all') }}</span>
        </label>
        <label class="radio-card" :class="{ active: scope === 'selected' }">
          <input
            type="radio"
            name="restore-scope"
            value="selected"
            :checked="scope === 'selected'"
            @change="setScope('selected')"
          />
          <span class="radio-title">{{ t('restore.scope.selected') }}</span>
        </label>
      </div>

      <div v-if="scope === 'all'" class="panel-note restore-all-note">
        {{
          t('restore.scope.allNote', {
            count: incrementalVersion.file_count,
            size: formatBytes(incrementalVersion.total_size),
          })
        }}
      </div>

      <div v-else>
        <RestoreFileTree
          :key="incrementalVersion.id"
          :task-id="taskId"
          :version-id="incrementalVersion.id"
          :selected-paths="paths"
          @update:selected-paths="emit('update:paths', $event)"
        />
        <div v-if="paths.length === 0" class="panel-note tree-empty-note">
          {{ t('restore.scope.emptyNote') }}
        </div>
      </div>
    </template>
  </div>
</template>

<style scoped>
.restore-all-note {
  margin-top: 12px;
}
</style>
