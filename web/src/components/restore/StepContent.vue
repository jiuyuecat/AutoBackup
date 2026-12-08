<script setup lang="ts">
import { computed } from 'vue'
import type { FullVersion, IncrementalVersion, RestoreVersion } from '../../api/types'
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
      <div class="radio-cards" role="radiogroup" aria-label="恢复范围">
        <label class="radio-card" :class="{ active: scope === 'all' }">
          <input
            type="radio"
            name="restore-scope"
            value="all"
            :checked="scope === 'all'"
            @change="setScope('all')"
          />
          <span class="radio-title">整版本</span>
          <span class="radio-desc">恢复该版本内的全部文件与目录（paths 为空）。</span>
        </label>
        <label class="radio-card" :class="{ active: scope === 'selected' }">
          <input
            type="radio"
            name="restore-scope"
            value="selected"
            :checked="scope === 'selected'"
            @change="setScope('selected')"
          />
          <span class="radio-title">选择内容</span>
          <span class="radio-desc">按文件树勾选单个文件或整个目录。</span>
        </label>
      </div>

      <div v-if="scope === 'all'" class="panel-note">
        将恢复整个版本：{{ incrementalVersion.file_count }} 个文件，
        共 {{ formatBytes(incrementalVersion.total_size) }}。
        <p>无需在文件树中勾选；提交时使用空的 paths。</p>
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
          尚未选择任何文件或目录；继续时将按“整版本”恢复。
        </div>
      </div>
    </template>
  </div>
</template>
