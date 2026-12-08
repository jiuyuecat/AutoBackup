<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, RouterView, useRoute } from 'vue-router'
import AppIcon from './components/AppIcon.vue'
import AppSidebar from './components/AppSidebar.vue'
import BannerView from './components/Banner.vue'
import { fetchVersion } from './api/client'
import {
  clearBanner,
  startLiveUpdates,
  stopLiveUpdates,
  useAppStore,
} from './stores/app'
import { refreshLabels, useLabels } from './stores/labels'

const store = useAppStore()
const labels = useLabels()
const route = useRoute()

const menuOpen = ref(false)
const version = ref('读取中…')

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
  if (path.startsWith('/about')) return { title: '关于' }
  return { title: labels.brand_title }
})

const isTaskEditor = computed(
  () => route.path === '/tasks/new' || /^\/tasks\/[^/]+\/edit$/.test(route.path),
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

const taskCount = computed(() => {
  if (store.tasksError === '' && store.tasks.length > 0) return store.tasks.length
  return store.snapshot.tasks.length || store.tasks.length
})

const footerMessage = computed(() => store.snapshot.message || '就绪')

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
  void refreshLabels()
  window.addEventListener('keydown', onKeydown)
  try {
    const value = await fetchVersion()
    version.value = value || '未知'
  } catch {
    version.value = '未知'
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
      :version="version"
      :connection="store.connection"
      @close="closeMenu"
    />

    <div v-if="menuOpen" class="sidebar-overlay" @click="closeMenu"></div>

    <div class="app-body">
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
          class="badge header-connection"
          :class="connection.cls"
          role="status"
          aria-live="polite"
          title="实时状态连接"
        >
          <span class="connection-dot"></span>
          <span class="connection-label">{{ connection.label }}</span>
        </span>

        <RouterLink
          v-if="!isTaskEditor"
          to="/tasks/new"
          class="btn btn-primary header-new"
          aria-label="新建备份任务"
        >
          <AppIcon name="plus" :size="15" />
          <span class="header-new-label">新建备份</span>
        </RouterLink>
      </header>

      <main class="app-main">
        <BannerView v-if="store.banner" :banner="store.banner" @close="clearBanner" />
        <RouterView />
      </main>

      <footer class="app-statusbar">
        <span class="status-dot" :class="`status-${store.connection}`"></span>
        <span class="status-message">{{ footerMessage }}</span>
        <span class="status-meta">
          <span class="status-count">任务 {{ taskCount }}</span>
          <span v-if="store.snapshot.error_count > 0" class="status-count status-count-err">
            错误 {{ store.snapshot.error_count }}
          </span>
          <span v-if="store.snapshot.warning_count > 0" class="status-count status-count-warn">
            警告 {{ store.snapshot.warning_count }}
          </span>
          <span class="status-count status-count-idle">{{ version || '版本未知' }}</span>
        </span>
      </footer>
    </div>
  </div>
</template>
