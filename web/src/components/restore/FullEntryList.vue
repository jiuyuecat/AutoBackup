<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { listFiles } from '../../api/client'
import type { RestoreFileEntry } from '../../api/types'
import { messageOf } from '../../stores/app'
import AppIcon from '../AppIcon.vue'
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
const expandedDirs = ref<Set<string>>(new Set())
let offset = 0
let requestId = 0

interface EntryTreeNode {
  key: string
  name: string
  path: string
  isDir: boolean
  entry: RestoreFileEntry | null
  children: EntryTreeNode[]
}

interface VisibleEntryRow {
  node: EntryTreeNode
  depth: number
}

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

function buildEntryTree(items: RestoreFileEntry[]): EntryTreeNode[] {
  const root: EntryTreeNode = {
    key: '',
    name: '',
    path: '',
    isDir: true,
    entry: null,
    children: [],
  }
  for (const entry of items) {
    const parts = entry.path.split('/').filter(Boolean)
    let current = root
    let currentPath = ''
    parts.forEach((part, index) => {
      currentPath = currentPath === '' ? part : `${currentPath}/${part}`
      const last = index === parts.length - 1
      const isDir = last ? entry.type === 'dir' : true
      let node = current.children.find(
        (child) => child.name === part && child.isDir === isDir,
      )
      if (node === undefined) {
        node = {
          key: `${isDir ? 'd' : 'f'}:${currentPath}`,
          name: part,
          path: currentPath,
          isDir,
          entry: last ? entry : null,
          children: [],
        }
        current.children.push(node)
      } else if (last) {
        node.entry = entry
      }
      current = node
    })
  }

  const sortTree = (node: EntryTreeNode): void => {
    node.children.sort((a, b) => {
      if (a.isDir !== b.isDir) return a.isDir ? -1 : 1
      return a.name.localeCompare(b.name, 'zh-CN')
    })
    for (const child of node.children) sortTree(child)
  }
  sortTree(root)
  return root.children
}

const entryTree = computed(() => buildEntryTree(filtered.value))
const visibleRows = computed<VisibleEntryRow[]>(() => {
  const out: VisibleEntryRow[] = []
  const searching = search.value.trim() !== ''
  const walk = (nodes: EntryTreeNode[], depth: number): void => {
    for (const node of nodes) {
      out.push({ node, depth })
      if (node.isDir && (searching || expandedDirs.value.has(node.path))) {
        walk(node.children, depth + 1)
      }
    }
  }
  walk(entryTree.value, 0)
  return out
})

function toggleDir(path: string): void {
  const next = new Set(expandedDirs.value)
  if (next.has(path)) next.delete(path)
  else next.add(path)
  expandedDirs.value = next
}

function isDirOpen(node: EntryTreeNode): boolean {
  if (node.isDir === false) return false
  return search.value.trim() !== '' || expandedDirs.value.has(node.path)
}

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
      expandedDirs.value = new Set()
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
          <tr
            v-for="row in visibleRows"
            :key="row.node.key"
            :class="{ 'entry-dir-row': row.node.isDir }"
          >
            <td class="col-check">
              <input
                type="checkbox"
                :checked="selectedSet.has(row.node.path)"
                :aria-label="`选择 ${row.node.path}`"
                @change="toggleSelected(row.node.path)"
              />
            </td>
            <td class="cell-nowrap">{{ row.node.isDir ? '目录' : entryTypeLabel(row.node.entry?.type ?? 'file') }}</td>
            <td class="entry-path">
              <span class="entry-indent" :style="{ paddingLeft: `${row.depth * 16}px` }">
                <button
                  v-if="row.node.isDir"
                  type="button"
                  class="entry-toggle"
                  :aria-expanded="isDirOpen(row.node)"
                  :title="row.node.path"
                  @click="toggleDir(row.node.path)"
                >
                  <AppIcon
                    name="chevron-down"
                    :size="12"
                    class="entry-chevron"
                    :class="{ open: isDirOpen(row.node) }"
                  />
                  <AppIcon name="folder" :size="13" class="entry-icon" />
                  <span class="entry-name">{{ row.node.name }}</span>
                </button>
                <span v-else class="entry-file" :title="row.node.path">
                  <span class="entry-file-spacer" aria-hidden="true"></span>
                  <AppIcon name="file" :size="12" class="entry-icon" />
                  <span class="entry-name">{{ row.node.name }}</span>
                </span>
              </span>
            </td>
            <td class="cell-nowrap">
              {{ row.node.isDir ? '—' : formatBytes(row.node.entry?.size ?? 0) }}
            </td>
            <td class="cell-nowrap">
              {{ row.node.entry ? formatTimeNs(row.node.entry.mtime_ns) : '—' }}
            </td>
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

<style scoped>
.entry-indent {
  display: inline-flex;
  align-items: center;
  min-width: 0;
}

.entry-toggle,
.entry-file {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  padding: 2px 4px;
  border: 0;
  border-radius: 3px;
  background: transparent;
  color: var(--text);
  font: inherit;
  text-align: left;
}

.entry-toggle {
  cursor: pointer;
}

.entry-toggle:hover {
  background: var(--accent-soft);
  color: var(--accent-2);
}

.entry-chevron {
  flex-shrink: 0;
  color: var(--muted);
  transform: rotate(-90deg);
  transition: transform 0.15s ease;
}

.entry-chevron.open {
  transform: rotate(0);
}

.entry-icon {
  flex-shrink: 0;
  color: var(--muted);
}

.entry-toggle .entry-icon {
  color: var(--accent-2);
}

.entry-name {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.entry-file-spacer {
  width: 12px;
  flex-shrink: 0;
}

.entry-dir-row td {
  background: rgba(255, 255, 255, 0.018);
}
</style>
