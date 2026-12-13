<script setup lang="ts">
import { computed } from 'vue'
import type { IncrementalVersion, RestoreVersion } from '../../api/types'
import { t } from '../../i18n'
import { formatBytes } from '../../utils/format'
import { versionKeyOf, versionTitle } from '../../utils/restore'

const props = withDefaults(
  defineProps<{
    versions: RestoreVersion[]
    selectedKey: string
    loading: boolean
    error: string
    actionError: string
    deletingId: number | null
    /** 自定义扫描来源是只读的，不显示删除入口。 */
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
}>()

const isFull = computed(() => props.versions[0]?.kind === 'full')
const hasVersions = computed(() => props.versions.length > 0)
const deleteBusy = computed(() => props.deletingId !== null)

function select(version: RestoreVersion): void {
  emit('update:selectedKey', versionKeyOf(version))
}

function onRadio(version: RestoreVersion): void {
  select(version)
}

function requestDelete(version: RestoreVersion): void {
  if (!props.deletable || version.kind !== 'incremental' || deleteBusy.value) return
  emit('delete', version)
}

function isDeleting(version: RestoreVersion): boolean {
  return version.kind === 'incremental' && props.deletingId === version.id
}
</script>

<template>
  <div class="step-body">
    <div v-if="error" class="inline-banner" role="alert">
      {{ t('restore.versions.loadFailed', { message: error }) }}
      <button type="button" class="link-btn" @click="emit('retry')">{{ t('restore.retry') }}</button>
    </div>
    <div v-if="actionError" class="inline-banner" role="alert">{{ actionError }}</div>

    <div v-if="loading" class="empty">{{ t('restore.versions.loading') }}</div>
    <div v-else-if="!hasVersions" class="empty">
      {{ isFull ? t('restore.versions.emptyFull') : t('restore.versions.emptyIncremental') }}
    </div>

    <div v-else class="table-wrap">
      <table class="tbl version-table">
        <thead>
          <tr v-if="isFull">
            <th class="col-check" scope="col">{{ t('restore.table.select') }}</th>
            <th scope="col">{{ t('restore.table.zipFile') }}</th>
            <th scope="col">{{ t('restore.table.size') }}</th>
            <th scope="col">{{ t('restore.table.mtime') }}</th>
          </tr>
          <tr v-else>
            <th class="col-check" scope="col">{{ t('restore.table.select') }}</th>
            <th scope="col">{{ t('restore.table.versionTime') }}</th>
            <th scope="col">{{ t('restore.table.fileCount') }}</th>
            <th scope="col">{{ t('restore.table.totalSize') }}</th>
            <th scope="col">{{ t('restore.table.sourceOs') }}</th>
            <th v-if="deletable" class="col-action" scope="col">{{ t('restore.table.action') }}</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="(version, index) in versions"
            :key="versionKeyOf(version)"
            class="version-row"
            :class="{ selected: versionKeyOf(version) === selectedKey }"
            @click="select(version)"
          >
            <td class="col-check">
              <input
                type="radio"
                name="restore-version"
                :checked="versionKeyOf(version) === selectedKey"
                @click.stop
                @change="onRadio(version)"
              />
            </td>
            <template v-if="version.kind === 'full'">
              <td>
                <span class="version-name">{{ version.name }}</span>
                <span v-if="index === 0" class="tag tag-latest">{{ t('restore.tag.latest') }}</span>
              </td>
              <td class="cell-nowrap">{{ formatBytes(version.size) }}</td>
              <td class="cell-nowrap">{{ version.mtime || '—' }}</td>
            </template>
            <template v-else>
              <td>
                <span class="version-name">{{ versionTitle(version) }}</span>
                <span v-if="index === 0" class="tag tag-latest">{{ t('restore.tag.latest') }}</span>
              </td>
              <td class="cell-nowrap">{{ t('restore.versions.fileCount', { count: version.file_count }) }}</td>
              <td class="cell-nowrap">{{ formatBytes(version.total_size) }}</td>
              <td class="cell-nowrap">{{ version.source_os || '—' }}</td>
              <td v-if="deletable" class="col-action">
                <span v-if="index === 0" :title="t('restore.versions.deleteLatestTitle')">
                  <button type="button" class="btn btn-ghost btn-sm" disabled>{{ t('restore.versions.delete') }}</button>
                </span>
                <button
                  v-else
                  type="button"
                  class="btn btn-danger btn-sm"
                  :disabled="deleteBusy"
                  :title="deleteBusy ? t('restore.versions.deleteBusyTitle') : t('restore.versions.deleteThisTitle')"
                  @click.stop="requestDelete(version)"
                >
                  {{ isDeleting(version) ? t('restore.versions.deleting') : t('restore.versions.delete') }}
                </button>
              </td>
            </template>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</template>
