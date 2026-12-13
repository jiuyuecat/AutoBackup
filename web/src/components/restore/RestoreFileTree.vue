<script setup lang="ts">
import { computed, onMounted, reactive } from 'vue'
import { listFiles } from '../../api/client'
import type { RestoreEntryType } from '../../api/types'
import { t } from '../../i18n'
import { messageOf } from '../../stores/app'
import { formatBytes } from '../../utils/format'
import { formatTimeNs } from '../../utils/restore'

const props = defineProps<{
  taskId: string
  versionId: number
  selectedPaths: string[]
}>()

const emit = defineEmits<{
  (event: 'update:selectedPaths', value: string[]): void
}>()

const PAGE_SIZE = 200
/** 服务端单次 limit 上限为 1000；根目录首屏按这个粒度循环拉取全部直接子项。 */
const ROOT_ALL_LIMIT = 1000

interface TreeNode {
  path: string
  name: string
  type: RestoreEntryType
  size: number
  mtime_ns: number
  expanded: boolean
  loaded: boolean
  loading: boolean
  error: string
  fetched: number
  total: number
  /** 当前目录下所有层级的记录总数；只在根节点展示。 */
  recordsTotal: number
  children: TreeNode[]
}

interface TreeRow {
  kind: 'node' | 'status'
  node: TreeNode
  depth: number
  text?: string
  action?: 'more' | 'retry'
}

const root = reactive<TreeNode>({
  path: '',
  name: '',
  type: 'dir',
  size: 0,
  mtime_ns: 0,
  expanded: true,
  loaded: false,
  loading: false,
  error: '',
  fetched: 0,
  total: 0,
  recordsTotal: 0,
  children: [],
})

const selectedSet = computed(() => new Set(props.selectedPaths))

function cleanPath(value: string): string {
  return value.replace(/\\/g, '/').replace(/^\/+/, '').replace(/\/+$/, '')
}

function emptyNode(path: string, name: string, type: RestoreEntryType): TreeNode {
  return {
    path,
    name,
    type,
    size: 0,
    mtime_ns: 0,
    expanded: false,
    loaded: false,
    loading: false,
    error: '',
    fetched: 0,
    total: 0,
    recordsTotal: 0,
    children: [],
  }
}

function sortNodes(nodes: TreeNode[]): TreeNode[] {
  return [...nodes].sort((a, b) => {
    const aDir = a.type === 'dir' ? 0 : 1
    const bDir = b.type === 'dir' ? 0 : 1
    if (aDir !== bDir) return aDir - bDir
    return a.name.localeCompare(b.name, 'zh-CN', { numeric: true, sensitivity: 'base' })
  })
}

function buildChildren(
  parentPath: string,
  entries: { path: string; type: RestoreEntryType; size: number; mtime_ns: number }[],
): TreeNode[] {
  const byPath = new Map<string, TreeNode>()
  for (const entry of entries) {
    const path = cleanPath(entry.path)
    if (path === '') continue
    if (parentPath !== '') {
      if (path === parentPath) continue
      if (!path.startsWith(`${parentPath}/`)) continue
    }
    const relative = parentPath === '' ? path : path.slice(parentPath.length + 1)
    if (relative === '') continue
    const slash = relative.indexOf('/')
    const name = slash === -1 ? relative : relative.slice(0, slash)
    const childPath = parentPath === '' ? name : `${parentPath}/${name}`
    let node = byPath.get(childPath)
    if (node === undefined) {
      node = emptyNode(childPath, name, slash === -1 ? entry.type : 'dir')
      byPath.set(childPath, node)
    }
    // 只有完整路径的条目才携带元数据；由更深路径推断出的目录先占位。
    if (slash === -1) {
      node.type = entry.type
      node.size = Number(entry.size) || 0
      node.mtime_ns = Number(entry.mtime_ns) || 0
    }
  }
  return sortNodes([...byPath.values()])
}

function mergeChildren(existing: TreeNode[], incoming: TreeNode[]): TreeNode[] {
  const byPath = new Map(existing.map((node) => [node.path, node]))
  for (const child of incoming) {
    const current = byPath.get(child.path)
    if (current === undefined) {
      byPath.set(child.path, child)
      continue
    }
    current.type = child.type
    if (child.size > 0) current.size = child.size
    if (child.mtime_ns > 0) current.mtime_ns = child.mtime_ns
  }
  return sortNodes([...byPath.values()])
}

async function loadNode(
  node: TreeNode,
  reset: boolean,
  limit: number = PAGE_SIZE,
): Promise<void> {
  if (node.loading) return
  if (!reset && !(node.fetched < node.total)) return
  node.loading = true
  node.error = ''
  const offset = reset ? 0 : node.fetched
  try {
    const page = await listFiles(props.taskId, {
      version: props.versionId,
      path: node.path,
      offset,
      limit,
    })
    const incoming = buildChildren(node.path, page.files)
    if (reset) {
      node.children = []
      node.fetched = 0
    }
    node.children = mergeChildren(node.children, incoming)
    node.fetched =
      page.files.length === 0 ? page.total : Math.min(page.total, offset + page.files.length)
    node.total = page.total
    node.recordsTotal = page.records_total
    node.loaded = true
  } catch (err) {
    node.error = messageOf(err)
  } finally {
    node.loading = false
  }
}

/** 首屏重置加载根目录，再按服务端上限循环补齐，直到所有直接子项都加载完。 */
async function loadAllRoot(): Promise<void> {
  if (root.loading) return
  await loadNode(root, true, ROOT_ALL_LIMIT)
  for (let guard = 0; guard < ROOT_ALL_LIMIT && root.fetched < root.total; guard += 1) {
    if (root.error !== '') return
    const before = root.fetched
    await loadNode(root, false, ROOT_ALL_LIMIT)
    if (root.error !== '' || root.fetched === before) return
  }
}

function hasMore(node: TreeNode): boolean {
  return node.loaded && node.children.length > 0 && node.fetched < node.total
}

function toggleExpand(node: TreeNode): void {
  if (node.type !== 'dir') return
  node.expanded = !node.expanded
  if (node.expanded && !node.loaded) void loadNode(node, true)
}

function retryNode(node: TreeNode): void {
  if (node === root) {
    void loadAllRoot()
    return
  }
  void loadNode(node, !node.loaded)
}

function isSelected(path: string): boolean {
  return selectedSet.value.has(path)
}

function sortPaths(paths: Iterable<string>): string[] {
  return [...paths].sort((a, b) => a.localeCompare(b))
}

function emitSelection(paths: Set<string>): void {
  emit('update:selectedPaths', sortPaths(paths))
}

function toggleSelect(node: TreeNode): void {
  const next = new Set(props.selectedPaths)
  if (next.has(node.path)) {
    next.delete(node.path)
  } else {
    next.add(node.path)
    // 目录已覆盖子路径，去掉冗余的子项选择。
    for (const path of [...next]) {
      if (path !== node.path && path.startsWith(`${node.path}/`)) next.delete(path)
    }
  }
  emitSelection(next)
}

/** 选择根目录全部直接子项；目录路径已覆盖其子树，无需递归加载。 */
function selectAll(): void {
  if (root.loading || root.children.length === 0) return
  emitSelection(new Set(root.children.map((node) => node.path)))
}

function clearSelection(): void {
  emit('update:selectedPaths', [])
}

const rows = computed<TreeRow[]>(() => {
  const result: TreeRow[] = []
  const walk = (nodes: TreeNode[], depth: number): void => {
    for (const node of nodes) {
      result.push({ kind: 'node', node, depth })
      if (node.type !== 'dir' || !node.expanded) continue
      if (node.children.length > 0) walk(node.children, depth + 1)
      if (node.loading) {
        result.push({ kind: 'status', node, depth: depth + 1, text: t('restore.status.loading') })
      } else if (node.error !== '') {
        result.push({
          kind: 'status',
          node,
          depth: depth + 1,
          text: t('restore.status.loadFailed', { message: node.error }),
          action: 'retry',
        })
      } else if (node.children.length === 0) {
        result.push({ kind: 'status', node, depth: depth + 1, text: t('restore.status.emptyDir') })
      } else if (hasMore(node)) {
        result.push({ kind: 'status', node, depth: depth + 1, action: 'more' })
      }
    }
  }
  walk(root.children, 0)
  return result
})

onMounted(() => {
  void loadAllRoot()
})
</script>

<template>
  <div class="restore-tree-block">
    <div class="tree-toolbar">
      <span class="hint">
        {{ t('restore.tree.summary', { records: root.recordsTotal, selected: selectedPaths.length }) }}
      </span>
      <div class="toolbar">
        <button
          type="button"
          class="link-btn"
          :disabled="root.loading || root.children.length === 0"
          @click="selectAll"
        >
          {{ t('restore.tree.selectAll') }}
        </button>
        <button
          v-if="selectedPaths.length > 0"
          type="button"
          class="link-btn"
          @click="clearSelection"
        >
          {{ t('restore.tree.clear') }}
        </button>
      </div>
    </div>

    <div v-if="root.error" class="inline-banner" role="alert">
      {{ t('restore.tree.loadFailed', { message: root.error }) }}
      <button type="button" class="link-btn" @click="retryNode(root)">{{ t('restore.retry') }}</button>
    </div>

    <div class="restore-tree" role="tree" :aria-label="t('restore.tree.aria')">
      <div v-if="root.loading && root.children.length === 0" class="tree-status">
        {{ t('restore.tree.loading') }}
      </div>
      <div
        v-else-if="!root.loading && root.error === '' && root.children.length === 0"
        class="tree-status"
      >
        {{ t('restore.tree.empty') }}
      </div>

      <template v-for="row in rows" :key="`${row.node.path}:${row.kind}`">
        <div
          v-if="row.kind === 'node'"
          class="tree-row"
          :style="{ paddingLeft: `${10 + row.depth * 20}px` }"
          role="treeitem"
          :aria-expanded="row.node.type === 'dir' ? row.node.expanded : undefined"
        >
          <button
            v-if="row.node.type === 'dir'"
            type="button"
            class="tree-caret"
            :aria-label="row.node.expanded ? t('restore.tree.collapse') : t('restore.tree.expand')"
            @click="toggleExpand(row.node)"
          >
            {{ row.node.expanded ? '▾' : '▸' }}
          </button>
          <span v-else class="tree-caret tree-caret-empty"></span>

          <input
            type="checkbox"
            class="tree-check"
            :checked="isSelected(row.node.path)"
            :aria-label="t('restore.tree.selectPath', { path: row.node.path })"
            @change="toggleSelect(row.node)"
          />

          <button
            v-if="row.node.type === 'dir'"
            type="button"
            class="tree-name tree-name-dir"
            @click="toggleExpand(row.node)"
          >
            {{ row.node.name }}
          </button>
          <span v-else class="tree-name" :title="row.node.path">{{ row.node.name }}</span>

          <span v-if="row.node.type === 'symlink'" class="tag tag-muted">{{ t('restore.tree.linkTag') }}</span>
          <span class="tree-meta" :title="formatTimeNs(row.node.mtime_ns)">
            {{
              row.node.type === 'dir'
                ? ''
                : row.node.type === 'symlink'
                  ? t('restore.tree.symlink')
                  : formatBytes(row.node.size)
            }}
          </span>
        </div>

        <div
          v-else
          class="tree-status"
          :style="{ paddingLeft: `${34 + row.depth * 20}px` }"
          :class="{ 'tree-status-error': row.action === 'retry' }"
        >
          <span v-if="row.text">{{ row.text }}</span>
          <button
            v-if="row.action === 'retry'"
            type="button"
            class="link-btn"
            @click="retryNode(row.node)"
          >
            {{ t('restore.retry') }}
          </button>
          <button
            v-else-if="row.action === 'more'"
            type="button"
            class="link-btn"
            :disabled="row.node.loading"
            @click="loadNode(row.node, false)"
          >
            {{ t('restore.tree.loadMore', { fetched: row.node.fetched, total: row.node.total }) }}
          </button>
        </div>
      </template>
    </div>
  </div>
</template>
