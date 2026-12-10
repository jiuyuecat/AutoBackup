<script setup lang="ts">
import { computed } from 'vue'
import type { IncrementalVersion, RestoreVersion } from '../../api/types'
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
      版本列表加载失败：{{ error }}
      <button type="button" class="link-btn" @click="emit('retry')">重试</button>
    </div>
    <div v-if="actionError" class="inline-banner" role="alert">{{ actionError }}</div>

    <div v-if="loading" class="empty">正在加载版本列表…</div>
    <div v-else-if="!hasVersions" class="empty">
      该任务还没有可恢复的{{ isFull ? ' zip 备份' : '备份版本' }}。
    </div>

    <div v-else class="table-wrap">
      <table class="tbl version-table">
        <thead>
          <tr v-if="isFull">
            <th class="col-check" scope="col">选择</th>
            <th scope="col">zip 文件</th>
            <th scope="col">大小</th>
            <th scope="col">修改时间</th>
          </tr>
          <tr v-else>
            <th class="col-check" scope="col">选择</th>
            <th scope="col">版本时间</th>
            <th scope="col">文件数</th>
            <th scope="col">总大小</th>
            <th scope="col">来源系统</th>
            <th v-if="deletable" class="col-action" scope="col">操作</th>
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
                <span v-if="index === 0" class="tag tag-latest">最新</span>
              </td>
              <td class="cell-nowrap">{{ formatBytes(version.size) }}</td>
              <td class="cell-nowrap">{{ version.mtime || '—' }}</td>
            </template>
            <template v-else>
              <td>
                <span class="version-name">{{ versionTitle(version) }}</span>
                <span v-if="index === 0" class="tag tag-latest">最新</span>
              </td>
              <td class="cell-nowrap">{{ version.file_count }} 个</td>
              <td class="cell-nowrap">{{ formatBytes(version.total_size) }}</td>
              <td class="cell-nowrap">{{ version.source_os || '—' }}</td>
              <td v-if="deletable" class="col-action">
                <span v-if="index === 0" title="最新版本不能删除">
                  <button type="button" class="btn btn-ghost btn-sm" disabled>删除</button>
                </span>
                <button
                  v-else
                  type="button"
                  class="btn btn-danger btn-sm"
                  :disabled="deleteBusy"
                  :title="deleteBusy ? '正在删除其它版本' : '删除此版本'"
                  @click.stop="requestDelete(version)"
                >
                  {{ isDeleting(version) ? '删除中…' : '删除' }}
                </button>
              </td>
            </template>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</template>
