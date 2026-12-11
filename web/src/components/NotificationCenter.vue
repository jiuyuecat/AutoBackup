<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import AppIcon from './AppIcon.vue'
import { useAppStore } from '../stores/app'

const store = useAppStore()
const route = useRoute()
const root = ref<HTMLElement | null>(null)

const open = ref(false)
// 已读水位线：记录最近一次展开时看到的警告数量，角标只显示之后新增的部分。
const readCount = ref(0)
// 任务结束摘要：收到新 message 后短暂展示，几秒后自动收起。
const summary = ref('')
const SUMMARY_MS = 8000
let summaryTimer: number | undefined

const warnings = computed(() => store.snapshot.warnings)
const warningCount = computed(() => warnings.value.length)
// 每条通知单独关闭：警告列表按时间追加、旧项从头部淘汰，因此用“倒数序号”作
// 稳定标识，新增通知不会让已关闭的项重新出现。
const dismissed = ref<Set<number>>(new Set())
const visibleWarnings = computed(() =>
  warnings.value
    .map((text, index) => ({ text, key: warnings.value.length - 1 - index }))
    .filter((item) => !dismissed.value.has(item.key)),
)
const unread = computed(() => Math.max(0, visibleWarnings.value.length - readCount.value))
const errorCount = computed(() => store.snapshot.error_count)
// 头部计数按当前仍可见的通知显示，逐条关闭后同步减少（服务端总数只用于列表数据来源）。
const warnCount = computed(() => visibleWarnings.value.length)
const badgeText = computed(() => (unread.value > 99 ? '99+' : String(unread.value)))
const clearing = ref(false)

async function clearAll(): Promise<void> {
  if (clearing.value) return
  clearing.value = true
  try {
    const res = await fetch('/api/notifications/clear', {
      method: 'POST',
      headers: { Accept: 'application/json' },
      cache: 'no-store',
    })
    if (!res.ok) return
    dismissed.value.clear()
    readCount.value = 0
    summary.value = ''
    if (summaryTimer !== undefined) {
      window.clearTimeout(summaryTimer)
      summaryTimer = undefined
    }
    // 服务端清空后下一次状态推送会带来空列表；这里立即本地清空避免等待一帧。
    store.snapshot.warnings = []
    store.snapshot.warning_count = 0
    store.snapshot.error_count = 0
  } catch {
    // 清除失败时保留现有通知，用户可重试。
  } finally {
    clearing.value = false
  }
}

function dismissWarning(key: number): void {
  dismissed.value.add(key)
  readCount.value = Math.min(readCount.value, visibleWarnings.value.length)
}

function markRead(): void {
  readCount.value = visibleWarnings.value.length
}

// 点击通知区域以外的任何地方都收起面板；面板内部的逐条关闭与铃铛按钮不受影响。
function onOutsidePointerDown(event: PointerEvent): void {
  if (!open.value) return
  if (event.target instanceof Node && root.value?.contains(event.target)) return
  open.value = false
}

function toggle(): void {
  open.value = !open.value
  if (open.value) markRead()
}

watch(warningCount, (next, prev) => {
  if (next > prev) {
    // 新警告到达时自动展开，并把当前数量记为已读。
    open.value = true
  }
  // 服务端淘汰旧警告后，移除对应的关闭标记。
  for (const key of dismissed.value) {
    if (key >= next) dismissed.value.delete(key)
  }
  if (open.value) {
    readCount.value = visibleWarnings.value.length
  } else if (readCount.value > visibleWarnings.value.length) {
    // 警告被服务端清空或减少时同步水位线，避免后续新增无法计入未读。
    readCount.value = visibleWarnings.value.length
  }
})

// 键盘触发的导航没有 pointerdown，路由变化时也收起。
watch(() => route.fullPath, () => {
  open.value = false
})

watch(
  () => store.snapshot.message,
  (value) => {
    if (summaryTimer !== undefined) {
      window.clearTimeout(summaryTimer)
      summaryTimer = undefined
    }
    summary.value = value
    if (value !== '') {
      summaryTimer = window.setTimeout(() => {
        summary.value = ''
        summaryTimer = undefined
      }, SUMMARY_MS)
    }
  },
  { immediate: true },
)

onMounted(() => {
  document.addEventListener('pointerdown', onOutsidePointerDown)
  if (warningCount.value > 0) {
    open.value = true
    markRead()
  }
})

onBeforeUnmount(() => {
  document.removeEventListener('pointerdown', onOutsidePointerDown)
  if (summaryTimer !== undefined) window.clearTimeout(summaryTimer)
})
</script>

<template>
  <div ref="root" class="notification-center">
    <Transition name="notification-panel">
      <section
        v-if="open"
        id="notification-panel"
        class="notification-panel"
        role="dialog"
        aria-label="通知"
      >
      <header class="notification-head">
        <div class="notification-title">
          <AppIcon name="bell" :size="15" />
          <span>通知</span>
        </div>
        <div class="notification-head-right">
          <button
            type="button"
            class="notification-clear"
            title="清除所有通知"
            aria-label="清除所有通知"
            :disabled="clearing || visibleWarnings.length === 0"
            @click="clearAll"
          >清除</button>
          <span class="notification-count count-error">错误 {{ errorCount }}</span>
          <span class="notification-count count-warning">警告 {{ warnCount }}</span>
        </div>
      </header>

      <ul class="notification-list">
        <li v-for="item in visibleWarnings" :key="item.key" class="notification-item">
          <span class="notification-text">{{ item.text }}</span>
          <button
            type="button"
            class="notification-item-close"
            title="关闭此通知"
            aria-label="关闭此通知"
            @click="dismissWarning(item.key)"
          >
            <AppIcon name="close" :size="12" />
          </button>
        </li>
        <li v-if="visibleWarnings.length === 0" class="notification-empty">没有更多的通知</li>
      </ul>
      </section>
    </Transition>

    <Transition name="notification-toast">
      <p v-if="summary" class="notification-summary" role="status" aria-live="polite">
        {{ summary }}
      </p>
    </Transition>

    <div class="notification-buttons">
      <RouterLink
        to="/system"
        class="notification-button"
        title="系统状态"
        aria-label="系统状态"
      >
        <AppIcon name="pulse" :size="18" />
      </RouterLink>

      <button
        type="button"
        class="notification-button notification-bell"
        :class="{ active: open }"
        title="通知"
        aria-label="通知"
        :aria-expanded="open"
        aria-controls="notification-panel"
        @click="toggle"
      >
        <AppIcon name="bell" :size="18" />
        <span v-if="unread > 0" class="notification-badge">{{ badgeText }}</span>
      </button>
    </div>
  </div>
</template>

<style scoped>
.notification-center {
  position: fixed;
  right: 40px;
  bottom: 40px;
  z-index: 90;
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  gap: 12px;
  pointer-events: none;
}

.notification-buttons,
.notification-panel {
  pointer-events: auto;
}

.notification-buttons {
  display: flex;
  align-items: center;
  gap: 10px;
}

.notification-button {
  position: relative;
  display: grid;
  place-items: center;
  width: 42px;
  height: 42px;
  padding: 0;
  border: 1px solid var(--border);
  border-radius: 50%;
  background: var(--panel);
  color: var(--text);
  cursor: pointer;
  box-shadow: 0 6px 18px rgba(0, 0, 0, 0.35);
  transition: border-color 0.12s ease, background 0.12s ease, color 0.12s ease;
}

.notification-button:hover,
.notification-button.active {
  border-color: var(--accent);
  background: var(--panel-2);
  color: var(--accent-2);
}

.notification-badge {
  position: absolute;
  top: -4px;
  right: -4px;
  display: grid;
  place-items: center;
  min-width: 18px;
  height: 18px;
  padding: 0 5px;
  border-radius: 999px;
  background: var(--err);
  color: #ffffff;
  font-size: 10.5px;
  font-weight: 600;
  line-height: 1;
}

.notification-panel {
  display: flex;
  flex-direction: column;
  width: 340px;
  max-width: calc(100vw - 40px);
  max-height: min(420px, 60vh);
  overflow: hidden;
  border: 1px solid var(--border);
  border-radius: 10px;
  background: var(--panel);
  color: var(--text);
  box-shadow: 0 18px 50px rgba(0, 0, 0, 0.5);
  transform-origin: bottom right;
}

.notification-panel-enter-active,
.notification-panel-leave-active {
  transition:
    opacity 0.18s ease,
    transform 0.22s cubic-bezier(0.2, 0.8, 0.2, 1);
}

.notification-panel-enter-from,
.notification-panel-leave-to {
  opacity: 0;
  transform: translateY(8px) scale(0.98);
}

.notification-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 11px 12px;
  border-bottom: 1px solid var(--border-soft);
}

.notification-title {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
  color: var(--text);
  font-size: 13px;
  font-weight: 600;
}

.notification-head-right {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-shrink: 0;
}

.notification-count {
  padding: 1px 6px;
  border: 1px solid var(--border);
  border-radius: 3px;
  font-size: 10.5px;
  white-space: nowrap;
}

.count-error {
  color: var(--err);
}

.count-warning {
  color: var(--warn);
}

.notification-clear {
  padding: 2px 7px;
  border: 1px solid var(--border);
  border-radius: 3px;
  background: transparent;
  color: var(--muted);
  font-size: 10.5px;
  cursor: pointer;
}

.notification-clear:hover:not(:disabled) {
  border-color: var(--accent);
  color: var(--accent-2);
}

.notification-clear:disabled {
  cursor: default;
  opacity: 0.45;
}

.notification-list {
  display: grid;
  gap: 6px;
  min-height: 0;
  margin: 0;
  padding: 10px 12px;
  overflow-y: auto;
  list-style: none;
}

.notification-list li {
  padding: 7px 10px;
  border-left: 3px solid var(--warn);
  border-radius: 0 4px 4px 0;
  background: rgba(217, 164, 65, 0.08);
  font-size: 11.5px;
  line-height: 1.5;
  word-break: break-word;
}

.notification-item {
  display: flex;
  align-items: flex-start;
  gap: 8px;
}

.notification-text {
  flex: 1;
  min-width: 0;
}

.notification-item-close {
  display: grid;
  place-items: center;
  flex: 0 0 auto;
  width: 18px;
  height: 18px;
  padding: 0;
  border: 1px solid transparent;
  border-radius: 3px;
  background: transparent;
  color: var(--muted);
  cursor: pointer;
}

.notification-item-close:hover {
  border-color: var(--border);
  background: var(--panel-2);
  color: var(--text);
}

.notification-list li.notification-empty {
  padding: 14px 10px;
  border-left: 0;
  background: transparent;
  color: var(--muted);
  text-align: center;
}

.notification-summary {
  position: fixed;
  right: 40px;
  bottom: 96px;
  z-index: 91;
  max-width: min(360px, calc(100vw - 80px));
  margin: 0;
  padding: 8px 12px;
  border: 1px solid var(--border);
  border-radius: 6px;
  background: var(--panel);
  color: var(--text);
  box-shadow: 0 8px 24px rgba(0, 0, 0, 0.3);
  font-size: 11.5px;
  line-height: 1.5;
  pointer-events: none;
}

.notification-toast-enter-active,
.notification-toast-leave-active {
  transition:
    opacity 0.18s ease,
    transform 0.18s ease;
}

.notification-toast-enter-from,
.notification-toast-leave-to {
  opacity: 0;
  transform: translateY(6px);
}

:global(html[data-theme='light']) .notification-button {
  border-color: var(--border);
  background: #ffffff;
  color: #4b5563;
  box-shadow: 0 6px 18px rgba(16, 24, 40, 0.14);
}

:global(html[data-theme='light']) .notification-button:hover,
:global(html[data-theme='light']) .notification-button.active {
  border-color: var(--accent);
  background: var(--panel-2);
  color: var(--accent-2);
}

:global(html[data-theme='light']) .notification-panel {
  border-color: var(--border);
  background: #ffffff;
  box-shadow: 0 18px 45px rgba(16, 24, 40, 0.18);
}

:global(html[data-theme='light']) .notification-list li {
  background: rgba(180, 83, 9, 0.08);
}

:global(html[data-theme='light']) .notification-list li.notification-empty {
  background: transparent;
}

@media (max-width: 560px) {
  .notification-center {
    right: 14px;
    bottom: 14px;
  }

  .notification-panel {
    max-width: calc(100vw - 28px);
  }

  .notification-summary {
    right: 14px;
    bottom: 70px;
    max-width: calc(100vw - 28px);
  }
}
</style>
