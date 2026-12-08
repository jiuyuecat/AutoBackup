<script setup lang="ts">
import { computed } from 'vue'
import type { TaskRow } from '../api/types'
import { isActiveStatus, statusInfo, typeLabel } from '../utils/format'

const props = withDefaults(
  defineProps<{
    rows: TaskRow[]
    selected: string[]
    busy?: boolean
  }>(),
  { busy: false },
)

const emit = defineEmits<{
  (e: 'update:selected', ids: string[]): void
  (e: 'run', id: string): void
  (e: 'cancel', id: string): void
  (e: 'edit', id: string): void
  (e: 'delete', row: TaskRow): void
}>()

const allSelected = computed(
  () => props.rows.length > 0 && props.rows.every((row) => props.selected.includes(row.id)),
)
const someSelected = computed(
  () => props.rows.some((row) => props.selected.includes(row.id)) && !allSelected.value,
)

function toggleAll(event: Event): void {
  const checked = (event.target as HTMLInputElement).checked
  emit('update:selected', checked ? props.rows.map((row) => row.id) : [])
}

function toggleOne(id: string, event: Event): void {
  const checked = (event.target as HTMLInputElement).checked
  const next = new Set(props.selected)
  if (checked) next.add(id)
  else next.delete(id)
  emit('update:selected', [...next])
}

function canRun(row: TaskRow): boolean {
  return !isActiveStatus(row.status)
}

function canCancel(row: TaskRow): boolean {
  return isActiveStatus(row.status)
}
</script>

<template>
  <div class="table-wrap">
    <table class="tbl task-table">
      <thead>
        <tr>
          <th class="col-check">
            <input
              type="checkbox"
              :checked="allSelected"
              :indeterminate="someSelected"
              aria-label="全选任务"
              @change="toggleAll"
            />
          </th>
          <th>名称 / ID</th>
          <th>类型</th>
          <th>计划</th>
          <th>源目录</th>
          <th>下次运行</th>
          <th>状态</th>
          <th>最近运行</th>
          <th class="col-actions">操作</th>
        </tr>
      </thead>
      <tbody>
        <tr v-if="rows.length === 0">
          <td colspan="9" class="empty-cell">
            暂无任务。点击“新建任务”创建第一个备份任务。
          </td>
        </tr>
        <tr v-for="row in rows" :key="row.id">
          <td class="col-check">
            <input
              type="checkbox"
              :checked="selected.includes(row.id)"
              :aria-label="`选择任务 ${row.name}`"
              @change="toggleOne(row.id, $event)"
            />
          </td>
          <td>
            <div class="task-name">{{ row.name }}</div>
            <div class="task-id">{{ row.id }}</div>
            <span v-if="!row.enabled" class="tag tag-muted">已禁用</span>
          </td>
          <td>
            <span class="type-pill" :class="`type-${row.type}`">{{ typeLabel(row.type) }}</span>
          </td>
          <td class="cell-mono">{{ row.schedule || '—' }}</td>
          <td class="src-cell" :title="row.source">{{ row.source || '—' }}</td>
          <td class="cell-nowrap">{{ row.next_run || '—' }}</td>
          <td>
            <span class="status-pill" :class="`tone-${statusInfo(row.status).tone}`">
              <span class="status-dot"></span>{{ statusInfo(row.status).label }}
            </span>
          </td>
          <td>
            <div class="cell-nowrap">{{ row.last_run || '—' }}</div>
            <div v-if="row.last_elapsed" class="hint">耗时 {{ row.last_elapsed }}</div>
          </td>
          <td class="col-actions">
            <div class="row-actions">
              <button
                type="button"
                class="btn btn-sm"
                :disabled="busy || !canRun(row)"
                @click="emit('run', row.id)"
              >
                运行
              </button>
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                :disabled="busy || !canCancel(row)"
                @click="emit('cancel', row.id)"
              >
                取消
              </button>
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                :disabled="busy"
                @click="emit('edit', row.id)"
              >
                编辑
              </button>
              <button
                type="button"
                class="btn btn-sm btn-danger"
                :disabled="busy"
                @click="emit('delete', row)"
              >
                删除
              </button>
            </div>
          </td>
        </tr>
      </tbody>
    </table>
  </div>
</template>
