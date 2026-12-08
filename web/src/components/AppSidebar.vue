<script setup lang="ts">
import { computed } from 'vue'
import { useRoute } from 'vue-router'
import AppIcon from './AppIcon.vue'

const props = defineProps<{
  open: boolean
  version: string
  connection: 'connecting' | 'sse' | 'poll' | 'offline'
}>()

const emit = defineEmits<{ (event: 'close'): void }>()

const route = useRoute()

interface NavItem {
  key: string
  to: string
  label: string
  icon: 'home' | 'plus' | 'restore' | 'logs' | 'settings' | 'info'
  match: (path: string) => boolean
}

const allNavItems = computed<NavItem[]>(() => [
  {
    key: 'tasks',
    to: '/',
    label: '任务',
    icon: 'home',
    match: (path) => path === '/',
  },
  {
    key: 'new',
    to: '/tasks/new',
    label: '新建备份',
    icon: 'plus',
    match: (path) => path === '/tasks/new' || /^\/tasks\/[^/]+\/edit$/.test(path),
  },
  {
    key: 'restore',
    to: '/restore',
    label: '恢复',
    icon: 'restore',
    match: (path) => path.startsWith('/restore'),
  },
  {
    key: 'logs',
    to: '/logs',
    label: '日志',
    icon: 'logs',
    match: (path) => path.startsWith('/logs'),
  },
  {
    key: 'settings',
    to: '/settings',
    label: '设置',
    icon: 'settings',
    match: (path) => path.startsWith('/settings'),
  },
  {
    key: 'about',
    to: '/about',
    label: '关于',
    icon: 'info',
    match: (path) => path.startsWith('/about'),
  },
])

const primaryNav = computed(() =>
  allNavItems.value.filter((item) => item.key === 'tasks' || item.key === 'new' || item.key === 'restore'),
)
const systemNav = computed(() =>
  allNavItems.value.filter((item) => item.key === 'logs' || item.key === 'settings' || item.key === 'about'),
)

const connectionLabel = computed(() => {
  switch (props.connection) {
    case 'sse':
      return '实时连接已建立'
    case 'poll':
      return '轮询模式'
    case 'offline':
      return '连接中断，正在重试'
    default:
      return '正在连接服务…'
  }
})

const connectionTone = computed(() => {
  switch (props.connection) {
    case 'sse':
      return 'ok'
    case 'poll':
      return 'warn'
    case 'offline':
      return 'err'
    default:
      return 'idle'
  }
})
</script>

<template>
  <aside id="app-sidebar" class="app-sidebar" :class="{ open }" aria-label="全局导航">
    <div class="sidebar-top">
      <RouterLink to="/" class="sidebar-brand" @click="emit('close')">
        <span class="sidebar-logo" aria-hidden="true">
          <AppIcon name="shield" :size="20" />
        </span>
        <span class="sidebar-brand-copy">
          <span class="sidebar-title">AutoBackup</span>
        </span>
      </RouterLink>
      <button type="button" class="sidebar-close" aria-label="关闭导航" @click="emit('close')">
        <AppIcon name="close" :size="18" />
      </button>
    </div>

    <nav class="sidebar-nav" aria-label="主菜单">
      <div class="sidebar-group-label">备份</div>
      <RouterLink
        v-for="item in primaryNav"
        :key="item.key"
        :to="item.to"
        class="nav-item"
        :class="{ active: item.match(route.path) }"
        :aria-current="item.match(route.path) ? 'page' : undefined"
        @click="emit('close')"
      >
        <AppIcon :name="item.icon" :size="17" />
        <span class="nav-label">{{ item.label }}</span>
      </RouterLink>

      <div class="sidebar-group-label">系统</div>
      <RouterLink
        v-for="item in systemNav"
        :key="item.key"
        :to="item.to"
        class="nav-item"
        :class="{ active: item.match(route.path) }"
        :aria-current="item.match(route.path) ? 'page' : undefined"
        @click="emit('close')"
      >
        <AppIcon :name="item.icon" :size="17" />
        <span class="nav-label">{{ item.label }}</span>
      </RouterLink>
    </nav>

    <div class="sidebar-foot">
      <div class="sidebar-connection" :class="`tone-${connectionTone}`" role="status" aria-live="polite">
        <span class="connection-dot"></span>
        <span class="connection-text">{{ connectionLabel }}</span>
      </div>
      <div class="sidebar-build">
        <span class="build-label">版本</span>
        <span class="build-value">{{ version || '读取中…' }}</span>
      </div>
      <div class="sidebar-build">
        <span class="build-label">构建</span>
        <span class="build-value">Go · Vue 3 · SQLite</span>
      </div>
    </div>
  </aside>
</template>
