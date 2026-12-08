<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { listFiles } from '../../api/client'
import type { RestoreFileEntry } from '../../api/types'
import { messageOf } from '../../stores/app'
import { formatBytes } from '../../utils/format'
import { entryTypeLabel, formatTimeNs } from '../../utils/restore'

const props = defineProps<{
  taskId: string
  versionName: string
}>()

const PAGE_SIZE = 200

const entries = ref<RestoreFileEntry[]>([])
const total = ref(0)
const loadedCount = ref(0)
const loading = ref(false)
const error = ref('')
const search = ref('')
const selected = ref<string[]>([])
let offset = 0
let requestId = 0

const selectedSet = computed(() => new Set(selected.value))
const filtered = computed(() => {
  const query = search.value.trim().toLowerCase()
  if (query === '') return entries.value
  return entries.value.filter((entry) => entry.path.toLowerCase().includes(query))
})
const hasMore = computed(
  () => loadedCount.value > 0 && loadedCount.value < total.value,
)
const allFilteredSelected = computed(
  () => filtered.value.length > 0 && filtered.value.every((entry) => selectedSet.value.has(entry.path)),
)

function mergeEntries(existing: RestoreFileEntry[], incoming: RestoreFileEntry[]): RestoreFileEntry[] {
  const seen = new Set(existing.map((entry) => entry.path))
  const merged = [...existing]
  for (const entry of incoming) {
    if (seen.has(entry.path)) continue
    seen.add(entry.path)
    merged.push(entry)
  }
  return merged
}

async function load(reset: boolean): Promise<void> {
  if (loading.value) return
  if (!reset && !hasMore.value) return
  const token = ++requestId
  loading.value = true
  error.value = ''
  try {
    const page = await listFiles(props.taskId, {
      version: props.versionName,
      offset: reset ? 0 : offset,
      limit: PAGE_SIZE,
    })
    if (token !== requestId) return
    entries.value = reset ? mergeEntries([], page.files) : mergeEntries(entries.value, page.files)
    total.value = page.total
    if (reset) {
      loadedCount.value = 0
      offset = 0
      selected.value = []
    }
    if (page.files.length === 0) {
      loadedCount.value = page.total
      offset = page.total
    } else {
      loadedCount.value += page.files.length
      offset += page.files.length
    }
  } catch (err) {
    if (token === requestId) error.value = messageOf(err)
  } finally {
    if (token === requestId) loading.value = false
  }
}

function retry(): void {
  if (loading.value) return
  offset = 0
  void load(true)
}

function toggleSelected(path: string): void {
  const next = new Set(selected.value)
  if (next.has(path)) next.delete(path)
  else next.add(path)
  selected.value = [...next]
}

function toggleAll(): void {
  const next = new Set(selected.value)
  if (allFilteredSelected.value) {
    for (const entry of filtered.value) next.delete(entry.path)
  } else {
    for (const entry of filtered.value) next.add(entry.path)
  }
  selected.value = [...next]
}

onMounted(() => {
  void load(true)
})
</script>

<template>
  <div class="step-body">
    <div class="panel-note">
      全量恢复会解压整个 zip 到目标目录；下方条目列表用于确认内容，勾选不会改变恢复范围。
    </div>

    <div v-if="error" class="inline-banner" role="alert">
      条目列表加载失败：{{ error }}
      <button type="button" class="link-btn" @click="retry">重试</button>
    </div>

    <div class="search-row">
      <input
        v-model="search"
        type="text"
        class="text-input"
        placeholder="按路径过滤已加载条目…"
        aria-label="搜索 zip 条目"
      />
      <label class="check-row">
        <input type="checkbox" :checked="allFilteredSelected" @change="toggleAll" />
        全选当前结果
      </label>
      <span class="hint">
        已加载 {{ entries.length }} / {{ total }} 条
        <template v-if="selected.length"> · 已勾选 {{ selected.length }} 条</template>
      </span>
    </div>

    <div v-if="entries.length === 0 && loading" class="empty">正在读取 zip 条目…</div>
    <div v-else-if="entries.length === 0 && error === ''" class="empty">
      zip 中没有可展示的条目。
    </div>
    <div v-else-if="filtered.length === 0 && entries.length > 0" class="empty">
      没有匹配“{{ search }}”的条目。
    </div>

    <div v-if="filtered.length > 0" class="table-wrap restore-entry-wrap">
      <table class="tbl restore-entry-table">
        <thead>
          <tr>
            <th class="col-check" scope="col">选择</th>
            <th scope="col">类型</th>
            <th scope="col">路径</th>
            <th scope="col">大小</th>
            <th scope="col">修改时间</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="entry in filtered" :key="entry.path">
            <td class="col-check">
              <input
                type="checkbox"
                :checked="selectedSet.has(entry.path)"
                @change="toggleSelected(entry.path)"
              />
            </td>
            <td class="cell-nowrap">{{ entryTypeLabel(entry.type) }}</td>
            <td class="entry-path">{{ entry.path }}</td>
            <td class="cell-nowrap">{{ entry.type === 'dir' ? '—' : formatBytes(entry.size) }}</td>
            <td class="cell-nowrap">{{ formatTimeNs(entry.mtime_ns) }}</td>
          </tr>
        </tbody>
      </table>
    </div>

    <div class="tree-more-row">
      <button
        type="button"
        class="btn btn-sm btn-ghost"
        :disabled="loading"
        @click="load(false)"
      >
        {{ loading ? '加载中…' : hasMore ? '加载更多条目' : '已全部加载' }}
      </button>
    </div>
  </div>
</template>
