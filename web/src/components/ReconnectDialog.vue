<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { refreshState, refreshTasks, useAppStore } from '../stores/app'

const RETRY_SECONDS = 5

const store = useAppStore()
const remaining = ref(RETRY_SECONDS)
let timer: number | undefined

const visible = computed(() => store.connection === 'offline')
const countdown = computed(() => `0:${String(remaining.value).padStart(2, '0')}`)

function stopTimer(): void {
  if (timer !== undefined) {
    window.clearInterval(timer)
    timer = undefined
  }
}

function startTimer(): void {
  stopTimer()
  remaining.value = RETRY_SECONDS
  timer = window.setInterval(() => {
    if (!visible.value) return
    if (remaining.value <= 1) {
      remaining.value = RETRY_SECONDS
      void refreshState()
      void refreshTasks()
      return
    }
    remaining.value -= 1
  }, 1000)
}

watch(
  visible,
  (isVisible) => {
    if (isVisible) startTimer()
    else stopTimer()
  },
  { immediate: true },
)

onBeforeUnmount(stopTimer)
</script>

<template>
  <div v-if="visible" class="reconnect-overlay">
    <section
      class="reconnect-dialog"
      role="alertdialog"
      aria-modal="true"
      aria-labelledby="reconnect-title"
    >
      <h2 id="reconnect-title">重新连接中...</h2>
      <p>
        与服务器的连接已丢失，将于 <strong>{{ countdown }}</strong> 之后重试
      </p>
    </section>
  </div>
</template>

<style scoped>
.reconnect-overlay {
  position: fixed;
  inset: 0;
  z-index: 100;
  display: grid;
  place-items: center;
  padding: 20px;
  background: rgba(0, 0, 0, 0.28);
  animation: reconnect-fade 0.18s ease-out;
}

.reconnect-dialog {
  width: min(360px, 100%);
  padding: 18px 20px;
  border: 1px solid var(--border);
  border-radius: 10px;
  background: var(--panel);
  color: var(--text);
  box-shadow: 0 20px 60px rgba(0, 0, 0, 0.45);
}

.reconnect-dialog h2 {
  margin: 0 0 8px;
  color: var(--text);
  font-size: 14px;
  font-weight: 600;
}

.reconnect-dialog p {
  margin: 0;
  color: var(--muted);
  font-size: 12.5px;
  line-height: 1.6;
}

.reconnect-dialog strong {
  color: var(--text);
  font-variant-numeric: tabular-nums;
}

:global(html[data-theme='light']) .reconnect-overlay {
  background: rgba(15, 23, 42, 0.18);
}

@keyframes reconnect-fade {
  from {
    opacity: 0;
  }
  to {
    opacity: 1;
  }
}
</style>
