<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { listFiles } from '../../api/client'
import type { RestoreFileEntry } from '../../api/types'
import { t } from '../../i18n'
import { messageOf } from '../../stores/app'
import AppIcon from '../AppIcon.vue'
import { formatBytes } from '../../utils/format'
import { entryTypeLabel, formatTimeNs } from '../../utils/restore'

const props = defineProps<{
  taskId: string
  versionName: string
}>()

const PAGE_SIZE = 200

/** 已加载的扁平记录；根目录与展开过的子目录分页结果都合并到这里。 */
const entries = ref<RestoreFileEntry[]>([])
const search = ref('')
const expandedDirs = ref<Set<string>>(new Set())

interface DirState {
  loaded: boolean
  loading: boolean
  error: string
  fetched: number
  total: number
}

/**
 * 每个目录独立维护分页状态。key 是相对路径，根目录用空串。
 * 目录展开时按 path 参数单独请求，避免把整棵树一次性拉下来。
 */
const dirStates = reactive<Record<string, DirState>>({})

function emptyDirState(): DirState {
  return { loaded: false, loading: false, error: '', fetched: 0, total: 0 }
}

function stateOf(path: string): DirState {
  let state = dirStates[path]
  if (state === undefined) {
    dirStates[path] = emptyDirState()
    // 必须返回 reactive 代理，否则后续 loading/error 赋值不会触发视图更新。
    state = dirStates[path]
  }
  return state
}

interface EntryTreeNode {
  key: string
  name: string
  path: string
  isDir: boolean
  entry: RestoreFileEntry | null
  /** 渲染顺序的排序结果；构建期间用 childIndex 做 O(1) 子节点查找。 */
  children: EntryTreeNode[]
  childIndex: Map<string, EntryTreeNode>
}

type VisibleEntryRow =
  | { kind: 'node'; node: EntryTreeNode; depth: number }
  | {
      kind: 'status'
      path: string
      depth: number
      text: string
      action: 'retry' | 'more' | null
    }

const filtered = computed(() => {
  const query = search.value.trim().toLowerCase()
  if (query === '') return entries.value
  return entries.value.filter((entry) => entry.path.toLowerCase().includes(query))
})

const rootState = computed(() => dirStates[''] ?? emptyDirState())
const rootError = computed(() => rootState.value.error)
const rootLoading = computed(() => rootState.value.loading)
const hasMore = computed(
  () => rootState.value.loaded && rootState.value.fetched < rootState.value.total,
)

function emptyNode(path: string, name: string, isDir: boolean): EntryTreeNode {
  return {
    key: `${isDir ? 'd' : 'f'}:${path}`,
    name,
    path,
    isDir,
    entry: null,
    children: [],
    childIndex: new Map(),
  }
}

function buildEntryTree(items: RestoreFileEntry[]): EntryTreeNode[] {
  const root = emptyNode('', '', true)
  for (const entry of items) {
    const parts = entry.path.split('/').filter(Boolean)
    let current = root
    let currentPath = ''
    parts.forEach((part, index) => {
      currentPath = currentPath === '' ? part : `${currentPath}/${part}`
      const last = index === parts.length - 1
      const isDir = last ? entry.type === 'dir' : true
      const slot = `${isDir ? 'd' : 'f'}:${part}`
      let node = current.childIndex.get(slot)
      if (node === undefined) {
        node = emptyNode(currentPath, part, isDir)
        current.childIndex.set(slot, node)
      }
      if (last) {
        node.entry = entry
        node.isDir = isDir
      }
      current = node
    })
  }

  // 只对已经建好的 Map 结果排序，构建阶段不再扫描 children 数组。
  const sortTree = (node: EntryTreeNode): void => {
    node.children = [...node.childIndex.values()]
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
      out.push({ kind: 'node', node, depth })
      if (!node.isDir || !(searching || expandedDirs.value.has(node.path))) continue
      if (searching) {
        if (node.children.length > 0) walk(node.children, depth + 1)
        continue
      }
      const state = dirStates[node.path]
      if (state === undefined) continue
      if (state.error !== '') {
        if (node.children.length > 0) walk(node.children, depth + 1)
        out.push({
          kind: 'status',
          path: node.path,
          depth: depth + 1,
          text: t('restore.status.loadFailed', { message: state.error }),
          action: 'retry',
        })
        continue
      }
      if (node.children.length > 0) walk(node.children, depth + 1)
      if (state.loading) {
        out.push({
          kind: 'status',
          path: node.path,
          depth: depth + 1,
          text: t('restore.status.loading'),
          action: null,
        })
      } else if (state.loaded && state.fetched < state.total) {
        out.push({
          kind: 'status',
          path: node.path,
          depth: depth + 1,
          text: '',
          action: 'more',
        })
      } else if (state.loaded && node.children.length === 0) {
        out.push({
          kind: 'status',
          path: node.path,
          depth: depth + 1,
          text: t('restore.status.emptyDir'),
          action: null,
        })
      }
    }
  }
  walk(entryTree.value, 0)
  return out
})

function toggleDir(node: EntryTreeNode): void {
  if (!node.isDir) return
  const next = new Set(expandedDirs.value)
  if (next.has(node.path)) {
    next.delete(node.path)
  } else {
    next.add(node.path)
    const state = stateOf(node.path)
    if (!state.loaded && !state.loading && state.error === '') {
      void loadDir(node.path, false)
    }
  }
  expandedDirs.value = next
}

function isDirOpen(node: EntryTreeNode): boolean {
  if (node.isDir === false) return false
  return search.value.trim() !== '' || expandedDirs.value.has(node.path)
}

function mergeEntries(
  existing: RestoreFileEntry[],
  incoming: RestoreFileEntry[],
): RestoreFileEntry[] {
  const seen = new Set(existing.map((entry) => entry.path))
  const merged = [...existing]
  for (const entry of incoming) {
    if (seen.has(entry.path)) continue
    seen.add(entry.path)
    merged.push(entry)
  }
  return merged
}

async function loadDir(path: string, reset: boolean): Promise<void> {
  const state = stateOf(path)
  if (state.loading) return
  if (!reset && state.loaded && state.fetched >= state.total) return
  const offset = reset ? 0 : state.fetched
  state.loading = true
  state.error = ''
  try {
    const page = await listFiles(props.taskId, {
      version: props.versionName,
      path: path === '' ? undefined : path,
      offset,
      limit: PAGE_SIZE,
    })
    if (reset) {
      if (path === '') {
        entries.value = []
        expandedDirs.value = new Set()
        for (const key of Object.keys(dirStates)) {
          if (key !== '') delete dirStates[key]
        }
      }
      state.fetched = 0
      state.total = 0
    }
    entries.value = mergeEntries(entries.value, page.files)
    state.loaded = true
    state.total = page.total
    state.fetched =
      page.files.length === 0 ? page.total : Math.min(page.total, offset + page.files.length)
  } catch (err) {
    state.error = messageOf(err)
  } finally {
    state.loading = false
  }
}

function retryRoot(): void {
  if (rootLoading.value) return
  void loadDir('', true)
}

function retryDir(path: string): void {
  void loadDir(path, false)
}

function loadMoreRoot(): void {
  if (rootLoading.value || !hasMore.value) return
  void loadDir('', false)
}

onMounted(() => {
  void loadDir('', true)
})
</script>

<template>
  <div class="step-body">
    <div v-if="rootError" class="inline-banner" role="alert">
      {{ t('restore.entries.loadFailed', { message: rootError }) }}
      <button type="button" class="link-btn" @click="retryRoot">{{ t('restore.retry') }}</button>
    </div>

    <div class="search-row">
      <input
        v-model="search"
        type="text"
        class="text-input"
        :placeholder="t('restore.entries.searchPlaceholder')"
        :aria-label="t('restore.entries.searchAria')"
      />
      <span class="hint">
        {{ t('restore.entries.loadedCount', { count: entries.length }) }}
        <template v-if="rootState.total > 0">
          {{ t('restore.entries.rootProgress', { fetched: rootState.fetched, total: rootState.total }) }}
        </template>
      </span>
    </div>

    <div v-if="entries.length === 0 && rootLoading" class="empty">{{ t('restore.entries.loading') }}</div>
    <div v-else-if="entries.length === 0 && rootError === ''" class="empty">
      {{ t('restore.entries.empty') }}
    </div>
    <div v-else-if="filtered.length === 0 && entries.length > 0" class="empty">
      {{ t('restore.entries.noMatch', { query: search }) }}
    </div>

    <div v-if="filtered.length > 0" class="table-wrap restore-entry-wrap">
      <table class="tbl restore-entry-table">
        <thead>
          <tr>
            <th scope="col">{{ t('restore.table.type') }}</th>
            <th scope="col">{{ t('restore.table.path') }}</th>
            <th scope="col">{{ t('restore.table.size') }}</th>
            <th scope="col">{{ t('restore.table.mtime') }}</th>
          </tr>
        </thead>
        <tbody>
          <template v-for="row in visibleRows" :key="row.kind === 'node' ? row.node.key : `status:${row.path}:${row.action ?? row.text}`">
            <tr
              v-if="row.kind === 'node'"
              :class="{ 'entry-dir-row': row.node.isDir }"
            >
              <td class="cell-nowrap">{{ row.node.isDir ? t('restore.entries.dir') : entryTypeLabel(row.node.entry?.type ?? 'file') }}</td>
              <td class="entry-path">
                <span class="entry-indent" :style="{ paddingLeft: `${row.depth * 16}px` }">
                  <button
                    v-if="row.node.isDir"
                    type="button"
                    class="entry-toggle"
                    :aria-expanded="isDirOpen(row.node)"
                    :title="row.node.path"
                    @click="toggleDir(row.node)"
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
            <tr v-else>
              <td
                colspan="4"
                class="tree-status"
                :class="{ 'tree-status-error': row.action === 'retry' }"
                :style="{ paddingLeft: `${34 + row.depth * 16}px` }"
              >
                <span v-if="row.text">{{ row.text }}</span>
                <button
                  v-if="row.action === 'retry'"
                  type="button"
                  class="link-btn"
                  @click="retryDir(row.path)"
                >
                  {{ t('restore.retry') }}
                </button>
                <button
                  v-else-if="row.action === 'more'"
                  type="button"
                  class="link-btn"
                  :disabled="dirStates[row.path]?.loading"
                  @click="loadDir(row.path, false)"
                >
                  {{
                    t('restore.tree.loadMore', {
                      fetched: dirStates[row.path]?.fetched ?? 0,
                      total: dirStates[row.path]?.total ?? 0,
                    })
                  }}
                </button>
              </td>
            </tr>
          </template>
        </tbody>
      </table>
    </div>

    <div class="tree-more-row">
      <button
        type="button"
        class="btn btn-sm btn-ghost"
        :disabled="rootLoading"
        @click="loadMoreRoot"
      >
        {{
          rootLoading
            ? t('restore.entries.loadingBtn')
            : rootError
              ? t('restore.entries.loadFailedBtn')
              : hasMore
                ? t('restore.entries.loadMore', {
                    fetched: rootState.fetched,
                    total: rootState.total,
                  })
                : t('restore.entries.allLoaded')
        }}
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
