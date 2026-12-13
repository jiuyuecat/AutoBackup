<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import type { LogEntry } from '../api/types'
import { normalizeLogLevel } from '../utils/format'
import { t } from '../i18n'

const props = withDefaults(
  defineProps<{
    entries: LogEntry[]
    emptyText?: string
    fill?: boolean
    showPause?: boolean
  }>(),
  {
    emptyText: '',
    fill: false,
    showPause: true,
  },
)

// 空态文案：调用方未显式传入时用字典兜底，随语言切换即时更新。
const resolvedEmptyText = computed(() => props.emptyText !== '' ? props.emptyText : t('log.empty'))
const pauseText = computed(() => paused.value ? t('log.resumeScroll') : t('log.pauseScroll'))

const PAUSE_STORAGE_KEY = 'autobackup.logs.paused'
const SCROLL_STORAGE_KEY = 'autobackup.logs.scrollTop'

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

function readScrollTop(): number {
  try {
    const value = Number(sessionStorage.getItem(SCROLL_STORAGE_KEY))
    return Number.isFinite(value) && value >= 0 ? value : 0
  } catch {
    return 0
  }
}

function writeScrollTop(value: number): void {
  try {
    sessionStorage.setItem(SCROLL_STORAGE_KEY, String(Math.max(0, Math.round(value))))
  } catch {
    // 存储不可用时忽略。
  }
}

const paused = ref(readPaused())
const bodyRef = ref<HTMLElement | null>(null)

const visibleEntries = computed(() => props.entries)

interface KeyedLogEntry {
  entry: LogEntry
  key: string
}

/** 实时日志（SSE 快照）不带 date；按本地当天补齐，与 LogsView 的去重键一致。 */
function localDateKey(now = new Date()): string {
  const month = String(now.getMonth() + 1).padStart(2, '0')
  const day = String(now.getDate()).padStart(2, '0')
  return `${now.getFullYear()}-${month}-${day}`
}

/**
 * 用“日期 + 时间 + 级别 + 消息 + 同内容序号”生成稳定 key。
 * 加载更早日志是在数组头部插入，index key 会让所有行重新渲染并丢失滚动锚点。
 *
 * date 缺失时补本地当天：LogsView 合并历史与实时日志时也按同一规则去重，
 * 若这里用空串而那边补日期，同一条日志会得到两个 key、重复渲染。
 */
const keyedEntries = computed<KeyedLogEntry[]>(() => {
  const seen = new Map<string, number>()
  const today = localDateKey()
  return visibleEntries.value.map((entry) => {
    const date = typeof entry.date === 'string' && entry.date !== '' ? entry.date : today
    const base = `${date}\u0000${entry.time}\u0000${entry.level}\u0000${entry.msg}`
    const occurrence = seen.get(base) ?? 0
    seen.set(base, occurrence + 1)
    return { entry, key: `${base}\u0000${occurrence}` }
  })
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

function scrollToBottom(): void {
  const el = bodyRef.value
  if (el === null) return
  el.scrollTop = el.scrollHeight
}

function saveCurrentScroll(): void {
  if (!paused.value) return
  const el = bodyRef.value
  if (el !== null) writeScrollTop(el.scrollTop)
}

function restoreScrollPosition(): void {
  if (!paused.value) return
  const saved = readScrollTop()
  void nextTick(() => {
    requestAnimationFrame(() => {
      const el = bodyRef.value
      if (el === null) return
      el.scrollTop = saved
    })
  })
}

function onBodyScroll(): void {
  saveCurrentScroll()
}

function togglePause(): void {
  paused.value = !paused.value
  if (paused.value) {
    void nextTick(saveCurrentScroll)
  } else {
    void nextTick(scrollToBottom)
  }
}

watch(paused, (value) => writePaused(value))

watch(tailKey, () => {
  if (!paused.value) void nextTick(scrollToBottom)
})

onMounted(() => {
  if (paused.value) {
    restoreScrollPosition()
    return
  }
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

defineExpose({
  captureScroll,
  restoreScroll,
  togglePause,
  isPaused,
  scrollToBottom,
  restoreScrollPosition,
})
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
        {{ pauseText }}
      </button>
      <slot name="actions"></slot>
    </div>
    <div
      ref="bodyRef"
      class="log-body"
      :class="{ 'log-body-fill': fill }"
      role="log"
      aria-live="off"
      @scroll="onBodyScroll"
    >
      <div
        v-for="item in keyedEntries"
        :key="item.key"
        class="log-line"
        :class="[
          { 'log-line-dated': hasDate },
          `lvl-${normalizeLogLevel(item.entry.level)}`,
        ]"
      >
        <span v-if="hasDate" class="log-date">{{ item.entry.date ?? '' }}</span>
        <span class="log-time">{{ item.entry.time }}</span>
        <span class="log-level" :class="`lvl-${normalizeLogLevel(item.entry.level)}`">
          {{ String(item.entry.level || 'INFO').toUpperCase() }}
        </span>
        <span class="log-msg">{{ item.entry.msg }}</span>
      </div>
    </div>
    <div v-if="visibleEntries.length === 0" class="empty log-empty">{{ resolvedEmptyText }}</div>
  </div>
</template>
