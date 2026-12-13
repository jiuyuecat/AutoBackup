<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterView, useRoute } from 'vue-router'
import AppIcon from './components/AppIcon.vue'
import AppSidebar from './components/AppSidebar.vue'
import BannerView from './components/Banner.vue'
import NotificationCenter from './components/NotificationCenter.vue'
import ReconnectDialog from './components/ReconnectDialog.vue'
import { fetchVersion } from './api/client'
import { t } from './i18n'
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
  if (path === '/') return { title: t('common.pageTasks') }
  if (path === '/tasks/new') return { title: t('common.pageNewTask') }
  if (/^\/tasks\/[^/]+\/edit$/.test(path)) {
    const id = typeof route.params.id === 'string' ? route.params.id : ''
    return {
      title: id === '' ? t('common.pageEditTask') : t('common.pageEditTaskWithId', { id }),
    }
  }
  if (path.startsWith('/restore')) return { title: t('common.pageRestore') }
  if (path.startsWith('/logs')) return { title: t('common.pageLogs') }
  if (path.startsWith('/settings')) return { title: t('common.pageSettings') }
  if (path.startsWith('/system')) return { title: t('common.pageSystem') }
  return { title: 'AutoBackup' }
})

const isViewportPage = computed(
  () => route.path === '/' || route.path.startsWith('/logs'),
)

const connection = computed(() => {
  switch (store.connection) {
    case 'sse':
      return { label: t('common.connSse'), cls: 'badge-ok' }
    case 'poll':
      return { label: t('common.connPoll'), cls: 'badge-warn' }
    case 'offline':
      return { label: t('common.connReconnecting'), cls: 'badge-bad' }
    default:
      return { label: t('common.connConnecting'), cls: 'badge-idle' }
  }
})

const running = computed(() => store.snapshot.active)
const runningNames = computed(() =>
  running.value.map((item) => item.task_id).join(t('common.listSeparator')),
)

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
    store.version = value || t('common.unknown')
  } catch {
    store.version = t('common.unknown')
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
          :aria-label="t('common.openNav')"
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
          :title="t('common.runningTitle', { names: runningNames })"
          role="status"
        >
          <AppIcon name="loader" :size="15" />
          <span><strong>{{ running.length }}</strong> {{ t('common.tasksRunning') }}</span>
        </div>

        <div id="app-header-actions" class="header-actions"></div>

        <span
          class="badge header-connection"
          :class="connection.cls"
          role="status"
          aria-live="polite"
          :title="t('common.liveStatus')"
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
