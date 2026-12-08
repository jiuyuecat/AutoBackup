<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted } from 'vue'
import { RouterLink, RouterView, useRoute } from 'vue-router'
import BannerView from './components/Banner.vue'
import {
  clearBanner,
  startLiveUpdates,
  stopLiveUpdates,
  useAppStore,
} from './stores/app'

const store = useAppStore()
const route = useRoute()

const isTasks = computed(() => route.path === '/' || route.path.startsWith('/tasks'))
const isRestore = computed(() => route.path.startsWith('/restore'))
const isLogs = computed(() => route.path.startsWith('/logs'))

const taskCount = computed(() => {
  if (store.tasksError === '' && store.tasks.length > 0) return store.tasks.length
  return store.snapshot.tasks.length || store.tasks.length
})

const connection = computed(() => {
  switch (store.connection) {
    case 'sse':
      return { label: 'SSE 已连接', cls: 'badge-ok' }
    case 'poll':
      return { label: '轮询模式', cls: 'badge-warn' }
    case 'offline':
      return { label: '正在重连', cls: 'badge-bad' }
    default:
      return { label: '连接中…', cls: 'badge-idle' }
  }
})

const footerMessage = computed(() => store.snapshot.message || '就绪')

onMounted(() => {
  startLiveUpdates()
})

onBeforeUnmount(() => {
  stopLiveUpdates()
})
</script>

<template>
  <header class="topbar">
    <RouterLink to="/" class="brand">
      <span class="brand-title">AutoBackup</span>
      <span class="brand-sub">自动备份 · Windows / Linux · 本地存储</span>
    </RouterLink>

    <nav class="nav" aria-label="主导航">
      <RouterLink to="/" class="nav-link" :class="{ active: isTasks }">任务</RouterLink>
      <RouterLink to="/restore" class="nav-link" :class="{ active: isRestore }">恢复</RouterLink>
      <RouterLink to="/logs" class="nav-link" :class="{ active: isLogs }">日志</RouterLink>
    </nav>

    <div class="meta">
      <span class="badge badge-count">{{ taskCount }} 个任务</span>
      <span
        class="badge"
        :class="connection.cls"
        role="status"
        aria-live="polite"
        title="实时状态连接"
      >
        {{ connection.label }}
      </span>
    </div>
  </header>

  <main class="app-main">
    <BannerView v-if="store.banner" :banner="store.banner" @close="clearBanner" />
    <RouterView />
  </main>

  <footer class="footer">
    <span class="footer-msg">{{ footerMessage }}</span>
  </footer>
</template>
