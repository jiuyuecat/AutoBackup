<script setup lang="ts">
import { computed } from 'vue'
import { useRoute } from 'vue-router'
import { useTheme } from '../stores/theme'
import { t } from '../i18n'
import AppIcon from './AppIcon.vue'

defineProps<{
  open: boolean
  version: string
}>()

const emit = defineEmits<{ (event: 'close'): void }>()

const route = useRoute()
const { theme, toggleTheme } = useTheme()

interface NavItem {
  key: string
  to: string
  label: string
  icon: 'home' | 'plus' | 'restore' | 'pulse' | 'logs' | 'settings'
  match: (path: string) => boolean
}

// 语言切换后需要重新渲染标签，因此用 computed 而不是静态数组。
const navItems = computed<NavItem[]>(() => [
  {
    key: 'tasks',
    to: '/',
    label: t('nav.dashboard'),
    icon: 'home',
    match: (path) => path === '/',
  },
  {
    key: 'new',
    to: '/tasks/new',
    label: t('nav.addBackup'),
    icon: 'plus',
    match: (path) => path === '/tasks/new' || /^\/tasks\/[^/]+\/edit$/.test(path),
  },
  {
    key: 'restore',
    to: '/restore',
    label: t('nav.restore'),
    icon: 'restore',
    match: (path) => path.startsWith('/restore'),
  },
  {
    key: 'system',
    to: '/system',
    label: t('nav.system'),
    icon: 'pulse',
    match: (path) => path.startsWith('/system'),
  },
  {
    key: 'logs',
    to: '/logs',
    label: t('nav.logs'),
    icon: 'logs',
    match: (path) => path.startsWith('/logs'),
  },
  {
    key: 'settings',
    to: '/settings',
    label: t('nav.settings'),
    icon: 'settings',
    match: (path) => path.startsWith('/settings'),
  },
])

const themeToggleLabel = computed(() =>
  theme.value === 'dark' ? t('common.themeToLight') : t('common.themeToDark'),
)
</script>

<template>
  <aside id="app-sidebar" class="app-sidebar" :class="{ open }" :aria-label="t('common.globalNav')">
    <div class="sidebar-top">
      <RouterLink to="/" class="sidebar-brand" @click="emit('close')">
        <span class="sidebar-logo" aria-hidden="true">
          <AppIcon name="shield" :size="20" />
        </span>
        <span class="sidebar-brand-copy">
          <span class="sidebar-title">AutoBackup</span>
        </span>
      </RouterLink>
      <button
        type="button"
        class="sidebar-theme"
        :aria-label="themeToggleLabel"
        :title="themeToggleLabel"
        @click="toggleTheme"
      >
        <AppIcon :name="theme === 'dark' ? 'moon' : 'sun'" :size="18" />
      </button>
      <button type="button" class="sidebar-close" :aria-label="t('common.closeNav')" @click="emit('close')">
        <AppIcon name="close" :size="18" />
      </button>
    </div>

    <nav class="sidebar-nav" :aria-label="t('common.mainMenu')">
      <RouterLink
        v-for="item in navItems"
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
      <div class="sidebar-build">
        <span class="build-label">{{ t('common.version') }}</span>
        <span class="build-value">{{ version || t('common.reading') }}</span>
      </div>
    </div>
  </aside>
</template>
