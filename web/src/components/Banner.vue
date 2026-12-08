<script setup lang="ts">
import type { Banner } from '../stores/app'

defineProps<{ banner: Banner }>()
const emit = defineEmits<{ (e: 'close'): void }>()
</script>

<template>
  <div class="banner" :class="`banner-${banner.kind}`" role="status">
    <div class="banner-main">
      <strong class="banner-text">{{ banner.text }}</strong>
      <ul v-if="banner.details && banner.details.length" class="banner-details">
        <li v-for="(detail, index) in banner.details" :key="index">{{ detail }}</li>
      </ul>
    </div>
    <button type="button" class="banner-close" aria-label="关闭提示" @click="emit('close')">
      关闭
    </button>
  </div>
</template>
