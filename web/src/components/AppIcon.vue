<script setup lang="ts">
import { computed } from 'vue'
import { ICON_PATHS } from './icons'
import type { IconName } from './icons'

const props = withDefaults(
  defineProps<{
    name: IconName
    size?: number
    strokeWidth?: number
    title?: string
  }>(),
  {
    size: 18,
    strokeWidth: 1.8,
    title: '',
  },
)

const paths = computed(() => ICON_PATHS[props.name] ?? [])
const spinning = computed(() => props.name === 'loader')
</script>

<template>
  <svg
    class="app-icon"
    :class="{ 'icon-spin': spinning }"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    fill="none"
    stroke="currentColor"
    :stroke-width="strokeWidth"
    stroke-linecap="round"
    stroke-linejoin="round"
    :role="title ? 'img' : undefined"
    :aria-label="title || undefined"
    :aria-hidden="title ? undefined : 'true'"
  >
    <path v-for="(d, index) in paths" :key="index" :d="d" />
  </svg>
</template>

<style scoped>
.app-icon {
  display: inline-block;
  flex-shrink: 0;
  vertical-align: -0.15em;
}

.icon-spin {
  animation: icon-spin 1.2s linear infinite;
}

@keyframes icon-spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
