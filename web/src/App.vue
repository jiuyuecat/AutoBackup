<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterView, useRoute } from 'vue-router'
import AppIcon from './components/AppIcon.vue'
import AppSidebar from './components/AppSidebar.vue'
import BannerView from './components/Banner.vue'
import NotificationCenter from './components/NotificationCenter.vue'
import ReconnectDialog from './components/ReconnectDialog.vue'
import { fetchVersion } from './api/client'
import {
  clearBanner,
  startLiveUpdates,
  stopLiveUpdates,
  useAppStore,
} from './stores/app'

const store = useAppStore()
const route = useRoute()

const menuOpen = ref(false)

interface PageMeta {
  title: string
}

const pageMeta = computed<PageMeta>(() => {
  const path = route.path
  if (path === '/') return { title: '备份任务' }
  if (path === '/tasks/new') return { title: '新建备份' }
  if (/^\/tasks\/[^/]+\/edit$/.test(path)) {
    const id = typeof route.params.id === 'string' ? route.params.id : ''
    return { title: id === '' ? '编辑备份' : `编辑备份 · ${id}` }
  }
  if (path.startsWith('/restore')) return { title: '恢复文件' }
  if (path.startsWith('/logs')) return { title: '日志' }
  if (path.startsWith('/settings')) return { title: '设置' }
  if (path.startsWith('/system')) return { title: '系统状态' }
  if (path.startsWith('/about')) return { title: '关于' }
  return { title: 'AutoBackup' }
})

const isViewportPage = computed(
  () => route.path === '/' || route.path.startsWith('/logs'),
)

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

const running = computed(() => store.snapshot.active)
const runningNames = computed(() => running.value.map((item) => item.task_id).join('、'))

function closeMenu(): void {
  menuOpen.value = false
}

function onKeydown(event: KeyboardEvent): void {
  if (event.key === 'Escape') closeMenu()
}

watch(
  () => route.fullPath,
  () => closeMenu(),
)

onMounted(async () => {
  startLiveUpdates()
  window.addEventListener('keydown', onKeydown)
  try {
    const value = await fetchVersion()
    store.version = value || '未知'
  } catch {
    store.version = '未知'
  }
})

onBeforeUnmount(() => {
  stopLiveUpdates()
  window.removeEventListener('keydown', onKeydown)
})
</script>

<template>
  <div class="app-shell" :class="{ 'sidebar-open': menuOpen }">
    <AppSidebar :open="menuOpen" :version="store.version" @close="closeMenu" />

    <div v-if="menuOpen" class="sidebar-overlay" @click="closeMenu"></div>

    <div class="app-body" :class="{ 'app-body-fixed': isViewportPage }">
      <header class="app-header">
        <button
          type="button"
          class="menu-toggle"
          aria-label="打开导航菜单"
          :aria-expanded="menuOpen"
          aria-controls="app-sidebar"
          @click="menuOpen = true"
        >
          <AppIcon name="menu" :size="20" />
        </button>

        <div class="header-title">
          <h1>{{ pageMeta.title }}</h1>
        </div>

        <span class="header-spacer"></span>

        <div
          v-if="running.length > 0"
          class="header-running"
          :title="`正在运行：${runningNames}`"
          role="status"
        >
          <AppIcon name="loader" :size="15" />
          <span><strong>{{ running.length }}</strong> 个任务运行中</span>
        </div>

        <div id="app-header-actions" class="header-actions"></div>

        <span
          class="badge header-connection"
          :class="connection.cls"
          role="status"
          aria-live="polite"
          title="实时状态连接"
        >
          <span class="connection-dot"></span>
          <span class="connection-label">{{ connection.label }}</span>
        </span>
      </header>

      <main class="app-main" :class="{ 'app-main-fixed': isViewportPage }">
        <BannerView v-if="store.banner" :banner="store.banner" @close="clearBanner" />
        <RouterView v-slot="{ Component }">
          <Transition name="page" appear>
            <component :is="Component" :key="route.path" />
          </Transition>
        </RouterView>
      </main>
    </div>

    <NotificationCenter />
    <ReconnectDialog />
  </div>
</template>

<style scoped>
.header-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-shrink: 0;
}

.header-actions:empty {
  display: none;
}
</style>
