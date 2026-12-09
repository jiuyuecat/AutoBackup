<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import AppIcon from './AppIcon.vue'
import { useAppStore } from '../stores/app'

const store = useAppStore()

const open = ref(false)
// 已读水位线：记录最近一次展开时看到的警告数量，角标只显示之后新增的部分。
const readCount = ref(0)

const warnings = computed(() => store.snapshot.warnings)
const warningCount = computed(() => warnings.value.length)
const unread = computed(() => Math.max(0, warningCount.value - readCount.value))
const errorCount = computed(() => store.snapshot.error_count)
const warnCount = computed(() => store.snapshot.warning_count)
const badgeText = computed(() => (unread.value > 99 ? '99+' : String(unread.value)))

function markRead(): void {
  readCount.value = warningCount.value
}

function toggle(): void {
  open.value = !open.value
  if (open.value) markRead()
}

function close(): void {
  open.value = false
  markRead()
}

watch(warningCount, (next, prev) => {
  if (next > prev) {
    // 新警告到达时自动展开，并把当前数量记为已读。
    open.value = true
  }
  if (open.value) {
    readCount.value = next
  } else if (readCount.value > next) {
    // 警告被服务端清空或减少时同步水位线，避免后续新增无法计入未读。
    readCount.value = next
  }
})

onMounted(() => {
  if (warningCount.value > 0) {
    open.value = true
    markRead()
  }
})
</script>

<template>
  <div class="notification-center">
    <section
      v-if="open"
      id="notification-panel"
      class="notification-panel"
      role="dialog"
      aria-label="Notifications"
    >
      <header class="notification-head">
        <div class="notification-title">
          <AppIcon name="bell" :size="15" />
          <span>Notifications</span>
        </div>
        <div class="notification-head-right">
          <span class="notification-count count-error">错误 {{ errorCount }}</span>
          <span class="notification-count count-warning">警告 {{ warnCount }}</span>
          <button
            type="button"
            class="notification-close"
            title="关闭"
            aria-label="关闭通知"
            @click="close"
          >
            <AppIcon name="close" :size="14" />
          </button>
        </div>
      </header>

      <ul class="notification-list">
        <li v-for="(warning, index) in warnings" :key="`${index}-${warning}`">{{ warning }}</li>
        <li v-if="warnings.length === 0" class="notification-empty">没有更多的通知</li>
      </ul>

      <footer v-if="warnings.length > 0" class="notification-foot">
        <button type="button" class="notification-dismiss" @click="close">全部关闭</button>
      </footer>
    </section>

    <div class="notification-buttons">
      <RouterLink
        to="/system"
        class="notification-button"
        title="System status"
        aria-label="System status"
      >
        <AppIcon name="pulse" :size="18" />
      </RouterLink>

      <button
        type="button"
        class="notification-button notification-bell"
        :class="{ active: open }"
        title="Notifications"
        aria-label="Notifications"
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
  right: 20px;
  bottom: 20px;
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

.notification-close {
  display: grid;
  place-items: center;
  width: 24px;
  height: 24px;
  padding: 0;
  border: 1px solid transparent;
  border-radius: 4px;
  background: transparent;
  color: var(--muted);
  cursor: pointer;
}

.notification-close:hover {
  border-color: var(--border);
  background: var(--panel-2);
  color: var(--text);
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

.notification-list li.notification-empty {
  padding: 14px 10px;
  border-left: 0;
  background: transparent;
  color: var(--muted);
  text-align: center;
}

.notification-foot {
  display: flex;
  justify-content: flex-end;
  padding: 8px 12px;
  border-top: 1px solid var(--border-soft);
}

.notification-dismiss {
  padding: 4px 10px;
  border: 1px solid var(--border);
  border-radius: 4px;
  background: transparent;
  color: var(--muted);
  font-size: 11.5px;
  cursor: pointer;
}

.notification-dismiss:hover {
  border-color: var(--accent);
  background: var(--accent-soft);
  color: var(--accent-2);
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
}
</style>
