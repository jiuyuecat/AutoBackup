<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import type { LogEntry } from '../api/types'

const props = withDefaults(
  defineProps<{
    entries: LogEntry[]
    limit?: number
    emptyText?: string
    tall?: boolean
    fill?: boolean
    showPause?: boolean
  }>(),
  {
    limit: 200,
    emptyText: '暂无日志',
    tall: false,
    fill: false,
    showPause: true,
  },
)

const PAUSE_STORAGE_KEY = 'autobackup.logs.paused'

function readPaused(): boolean {
  try {
    return sessionStorage.getItem(PAUSE_STORAGE_KEY) === '1'
  } catch {
    return false
  }
}

function writePaused(value: boolean): void {
  try {
    if (value) sessionStorage.setItem(PAUSE_STORAGE_KEY, '1')
    else sessionStorage.removeItem(PAUSE_STORAGE_KEY)
  } catch {
    // 隐私模式或存储不可用时只保留内存状态。
  }
}

const paused = ref(readPaused())
const bodyRef = ref<HTMLElement | null>(null)

const visibleEntries = computed(() => {
  if (props.limit > 0) return props.entries.slice(-props.limit)
  return props.entries
})

const hasDate = computed(() =>
  visibleEntries.value.some((entry) => typeof entry.date === 'string' && entry.date !== ''),
)

const tailKey = computed(() => {
  const list = visibleEntries.value
  if (list.length === 0) return ''
  const last = list[list.length - 1]
  return `${last.time}|${last.level}|${last.msg}`
})

function normalizeLevel(level: string | null | undefined): string {
  const key = String(level ?? 'info').toLowerCase()
  if (['trace', 'debug', 'info', 'warn', 'error'].includes(key)) return key
  return 'info'
}

function scrollToBottom(): void {
  const el = bodyRef.value
  if (el === null) return
  el.scrollTop = el.scrollHeight
}

function togglePause(): void {
  paused.value = !paused.value
  if (!paused.value) {
    void nextTick(scrollToBottom)
  }
}

watch(paused, (value) => writePaused(value))

watch(tailKey, () => {
  if (!paused.value) void nextTick(scrollToBottom)
})

onMounted(() => {
  if (paused.value) return
  // 首次进入时日志可能来自 SSE 快照，等布局完成后再贴到底部。
  void nextTick(() => {
    scrollToBottom()
    requestAnimationFrame(() => {
      scrollToBottom()
      requestAnimationFrame(scrollToBottom)
    })
  })
})

interface ScrollAnchor {
  scrollTop: number
  scrollHeight: number
}

/** 记录当前滚动位置，供插入更早日志后恢复视口。 */
function captureScroll(): ScrollAnchor | null {
  const el = bodyRef.value
  if (el === null) return null
  return { scrollTop: el.scrollTop, scrollHeight: el.scrollHeight }
}

function restoreScroll(anchor: ScrollAnchor | null): void {
  const el = bodyRef.value
  if (el === null || anchor === null) return
  el.scrollTop = anchor.scrollTop + (el.scrollHeight - anchor.scrollHeight)
}

function isPaused(): boolean {
  return paused.value
}

defineExpose({ captureScroll, restoreScroll, togglePause, isPaused, scrollToBottom })
</script>

<template>
  <div class="log-panel" :class="{ 'log-panel-fill': fill }">
    <div v-if="showPause || $slots.filters || $slots.actions" class="log-toolbar">
      <div class="log-toolbar-left">
        <slot name="filters"></slot>
      </div>
      <button
        v-if="showPause"
        type="button"
        class="btn btn-sm btn-ghost"
        :class="{ active: paused }"
        :aria-pressed="paused"
        @click="togglePause"
      >
        {{ paused ? '继续滚动' : '暂停滚动' }}
      </button>
      <slot name="actions"></slot>
    </div>
    <div
      ref="bodyRef"
      class="log-body"
      :class="{ 'log-body-tall': tall, 'log-body-fill': fill }"
      role="log"
      aria-live="off"
    >
      <div
        v-for="(entry, index) in visibleEntries"
        :key="index"
        class="log-line"
        :class="[
          { 'log-line-dated': hasDate },
          `lvl-${normalizeLevel(entry.level)}`,
        ]"
      >
        <span v-if="hasDate" class="log-date">{{ entry.date ?? '' }}</span>
        <span class="log-time">{{ entry.time }}</span>
        <span class="log-level" :class="`lvl-${normalizeLevel(entry.level)}`">
          {{ String(entry.level || 'INFO').toUpperCase() }}
        </span>
        <span class="log-msg">{{ entry.msg }}</span>
      </div>
    </div>
    <div v-if="visibleEntries.length === 0" class="empty log-empty">{{ emptyText }}</div>
  </div>
</template>
