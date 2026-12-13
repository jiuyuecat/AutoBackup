<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { listFs } from '../api/client'
import type { FsEntry, FsListing } from '../api/types'
import { useDialogFocus } from '../composables/useDialogFocus'
import { messageOf } from '../stores/app'
import { t } from '../i18n'

const props = withDefaults(
  defineProps<{
    open: boolean
    title?: string
    initialPath?: string
  }>(),
  {
    title: '',
    initialPath: '',
  },
)

// 默认标题走字典，调用方显式传入时以其为准。
const resolvedTitle = computed(() => props.title || t('common.selectDir'))

const emit = defineEmits<{
  (event: 'select', path: string): void
  (event: 'close'): void
}>()

const dialogRef = ref<HTMLElement | null>(null)
const roots = ref<string[]>([])
const currentPath = ref('')
const pathInput = ref('')
const parentPath = ref('')
const entries = ref<FsEntry[]>([])
const selectedPath = ref('')
const loading = ref(false)
const error = ref('')

// 丢弃过期响应，避免快速点击时旧目录覆盖新目录。
let requestSeq = 0

const canGoUp = computed(() => !loading.value && parentPath.value !== '')

function applyListing(listing: FsListing): void {
  roots.value = listing.roots
  currentPath.value = listing.path
  pathInput.value = listing.path
  parentPath.value = listing.parent
  entries.value = listing.entries
  selectedPath.value = ''
}

function cleanPath(value: string): string {
  return value.trim().replace(/^"(.*)"$/, '$1').trim()
}

async function navigate(path: string): Promise<void> {
  const target = cleanPath(path)
  const seq = ++requestSeq
  loading.value = true
  error.value = ''
  try {
    const listing = await listFs(target)
    if (seq !== requestSeq) return
    applyListing(listing)
  } catch (err) {
    if (seq !== requestSeq) return
    error.value = messageOf(err)
  } finally {
    if (seq === requestSeq) loading.value = false
  }
}

async function openPicker(): Promise<void> {
  const start = cleanPath(props.initialPath)
  if (start === '') {
    await navigate('')
    return
  }
  const seq = ++requestSeq
  loading.value = true
  error.value = ''
  try {
    const listing = await listFs(start)
    if (seq !== requestSeq) return
    applyListing(listing)
  } catch (err) {
    if (seq !== requestSeq) return
    // 起始路径不可用（不存在、无权限或不是目录）时退回根列表。
    error.value = t('common.openFailed', { path: start, message: messageOf(err) })
    try {
      const listing = await listFs('')
      if (seq !== requestSeq) return
      applyListing(listing)
    } catch {
      // 保留起始路径错误。
    }
  } finally {
    if (seq === requestSeq) loading.value = false
  }
}

function goUp(): void {
  if (!canGoUp.value) return
  void navigate(parentPath.value)
}

function selectEntry(entry: FsEntry): void {
  selectedPath.value = entry.path
  // 单击选中后“选择当前目录”应选中这一项，而不是停留在父目录。
  pathInput.value = entry.path
  error.value = ''
}

function enterEntry(entry: FsEntry): void {
  void navigate(entry.path)
}

function commitPath(): void {
  if (loading.value) return
  const target = cleanPath(pathInput.value)
  if (target === '') return
  void navigate(target)
}

async function selectCurrent(): Promise<void> {
  if (loading.value) return
  const target = cleanPath(pathInput.value)
  if (target === '') return
  if (target === currentPath.value) {
    emit('select', target)
    emit('close')
    return
  }
  const seq = ++requestSeq
  loading.value = true
  error.value = ''
  try {
    const listing = await listFs(target)
    if (seq !== requestSeq) return
    applyListing(listing)
    emit('select', listing.path)
    emit('close')
  } catch (err) {
    if (seq === requestSeq) error.value = messageOf(err)
  } finally {
    if (seq === requestSeq) loading.value = false
  }
}

useDialogFocus({
  open: computed(() => props.open),
  dialog: dialogRef,
  onEscape: () => emit('close'),
  initialFocus: '.fs-path',
})

watch(
  () => props.open,
  (open) => {
    if (open) void openPicker()
  },
  { immediate: true },
)
</script>

<template>
  <Teleport to="body">
    <div v-if="open" class="modal-backdrop" @click.self="emit('close')">
      <div
        ref="dialogRef"
        class="modal fs-picker"
        role="dialog"
        aria-modal="true"
        :aria-label="resolvedTitle"
        tabindex="-1"
      >
        <div class="fs-picker-head">
          <h3 class="modal-title">{{ resolvedTitle }}</h3>
          <button type="button" class="link-btn" @click="emit('close')">{{ t('common.close') }}</button>
        </div>

        <div class="fs-roots" role="group" :aria-label="t('common.rootsLabel')">
          <button
            v-for="root in roots"
            :key="root"
            type="button"
            class="fs-root"
            :class="{ active: currentPath === root }"
            @click="navigate(root)"
          >
            {{ root }}
          </button>
          <span v-if="roots.length === 0" class="hint">{{ t('common.noRoots') }}</span>
        </div>

        <div class="fs-pathbar">
          <button
            type="button"
            class="btn btn-ghost btn-sm"
            :disabled="!canGoUp"
            @click="goUp"
          >
            {{ t('common.parentDir') }}
          </button>
          <input
            v-model="pathInput"
            class="text-input fs-path"
            type="text"
            :placeholder="t('common.pathPlaceholder')"
            :aria-label="t('common.dirPath')"
            spellcheck="false"
            @input="selectedPath = ''"
            @keydown.enter.prevent="commitPath"
          />
        </div>

        <div class="fs-list" role="listbox" :aria-label="t('common.subdirList')">
          <div v-if="loading" class="empty">{{ t('common.loading') }}</div>
          <div v-else-if="entries.length === 0" class="empty">
            {{ currentPath === '' ? t('common.chooseRoot') : t('common.noSubdirs') }}
          </div>
          <template v-else>
            <button
              v-for="entry in entries"
              :key="entry.path"
              type="button"
              class="fs-entry"
              role="option"
              :aria-selected="selectedPath === entry.path"
              :class="{ selected: selectedPath === entry.path }"
              @click="selectEntry(entry)"
              @dblclick="enterEntry(entry)"
              @keydown.enter.prevent="enterEntry(entry)"
            >
              <span class="fs-folder" aria-hidden="true"></span>
              <span class="fs-name">{{ entry.name }}</span>
            </button>
          </template>
        </div>

        <div v-if="error" class="inline-banner" role="alert">{{ error }}</div>

        <div class="modal-actions">
          <button type="button" class="btn btn-ghost" @click="emit('close')">{{ t('common.cancel') }}</button>
          <button
            type="button"
            class="btn btn-primary"
            :disabled="loading || pathInput.trim() === ''"
            @click="selectCurrent"
          >
            {{ t('common.selectCurrentDir') }}
          </button>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.fs-picker {
  width: min(680px, 100%);
  max-height: min(78vh, 760px);
  display: flex;
  flex-direction: column;
  gap: 10px;
}

/* 无按钮可聚焦时焦点落在容器上，保持原视觉不出现描边。 */
.fs-picker:focus {
  outline: none;
}

.fs-picker-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}

.fs-picker-head .modal-title {
  margin: 0;
}

.fs-roots {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.fs-root {
  padding: 4px 10px;
  border: 1px solid var(--border);
  border-radius: 999px;
  background: var(--panel-2);
  color: var(--muted);
  font-family: "Consolas", "Cascadia Code", "Menlo", monospace;
  font-size: 12px;
  cursor: pointer;
}

.fs-root:hover {
  border-color: var(--accent);
  color: var(--accent-2);
}

.fs-root.active {
  border-color: var(--accent);
  background: var(--accent-soft);
  color: var(--accent-2);
}

.fs-pathbar {
  display: flex;
  align-items: center;
  gap: 8px;
}

.fs-path {
  flex: 1;
  font-family: "Consolas", "Cascadia Code", "Menlo", monospace;
  font-size: 12px;
}

.fs-list {
  flex: 1;
  min-height: 180px;
  max-height: 44vh;
  overflow: auto;
  padding: 4px;
  border: 1px solid var(--border);
  border-radius: 4px;
  background: #191919;
}

.fs-entry {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  padding: 6px 8px;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: var(--text);
  font-size: 13px;
  text-align: left;
  cursor: pointer;
}

.fs-entry:hover {
  background: var(--panel-2);
}

.fs-entry.selected {
  background: var(--accent-soft);
  color: var(--accent-2);
}

.fs-folder {
  flex-shrink: 0;
  width: 12px;
  height: 10px;
  border: 1px solid var(--accent);
  border-radius: 2px;
  background: var(--accent-soft);
  box-shadow: -3px -3px 0 -2px var(--accent);
}

.fs-name {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

</style>
