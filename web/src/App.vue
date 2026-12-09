<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterView, useRoute } from 'vue-router'
import AppIcon from './components/AppIcon.vue'
import AppSidebar from './components/AppSidebar.vue'
import BannerView from './components/Banner.vue'
import NotificationCenter from './components/NotificationCenter.vue'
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
  if (path.startsWith('/system')) return { title: 'System status' }
  if (path.startsWith('/about')) return { title: '关于' }
  return { title: 'AutoBackup' }
})

const isTaskEditor = computed(
  () => route.path === '/tasks/new' || /^\/tasks\/[^/]+\/edit$/.test(route.path),
)

const isViewportPage = computed(
  () => route.path === '/' || route.path.startsWith('/logs'),
)

// 向导页取消内容区最大宽度，让步骤条分隔线真正贴到内容卡片两侧。
const isWizardPage = computed(
  () => isTaskEditor.value || route.path.startsWith('/restore'),
)

const connection = computed(() => {
  switch (store.connection) {
    case 'sse':
      return { label: 'SSE 已连接', cls: 'badge-ok', detail: store.tasksError }
    case 'poll':
      return { label: '轮询模式', cls: 'badge-warn', detail: store.tasksError }
    case 'offline':
      return { label: '正在重连', cls: 'badge-bad', detail: store.tasksError }
    default:
      return { label: '连接中…', cls: 'badge-idle', detail: store.tasksError }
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
    <AppSidebar
      :open="menuOpen"
      :version="store.version"
      :connection="store.connection"
      @close="closeMenu"
    />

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

        <span
          v-if="connection.detail"
          class="header-connection-error"
          :title="`任务列表加载失败：${connection.detail}`"
          role="alert"
        >
          任务列表加载失败：{{ connection.detail }}
        </span>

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

      <main
        class="app-main"
        :class="{ 'app-main-fixed': isViewportPage, 'app-main-fluid': isWizardPage }"
      >
        <BannerView v-if="store.banner" :banner="store.banner" @close="clearBanner" />
        <RouterView />
      </main>
    </div>

    <NotificationCenter />
  </div>
</template>
