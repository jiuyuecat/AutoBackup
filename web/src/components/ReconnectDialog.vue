<script setup lang="ts">
import { computed } from 'vue'
import { useAppStore } from '../stores/app'
import { t } from '../i18n'

const store = useAppStore()
const visible = computed(() => store.connection === 'offline')
</script>

<template>
  <!-- 断线只做顶部横幅提示：不阻塞页面操作，也不遮挡通知区。 -->
  <div v-if="visible" class="reconnect-banner" role="status" aria-live="polite">
    <strong>{{ t('common.reconnecting') }}</strong>
    <span>{{ t('common.reconnectLost') }}</span>
  </div>
</template>

<style scoped>
.reconnect-banner {
  position: fixed;
  top: 10px;
  left: 50%;
  z-index: 80;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 10px;
  width: max-content;
  max-width: min(560px, calc(100% - 32px));
  padding: 8px 14px;
  transform: translateX(-50%);
  border: 1px solid rgba(226, 106, 106, 0.55);
  border-radius: 8px;
  background: var(--panel);
  color: var(--text);
  box-shadow: 0 8px 24px rgba(0, 0, 0, 0.28);
  pointer-events: none;
  animation: reconnect-fade 0.18s ease-out;
}

.reconnect-banner strong {
  color: var(--err);
  font-size: 12.5px;
  font-weight: 600;
}

.reconnect-banner span {
  color: var(--muted);
  font-size: 12px;
  line-height: 1.5;
}

:global(html[data-theme='light']) .reconnect-banner {
  box-shadow: 0 8px 24px rgba(15, 23, 42, 0.16);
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
