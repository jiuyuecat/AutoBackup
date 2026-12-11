<script setup lang="ts">
import { computed } from 'vue'
import { useAppStore } from '../stores/app'

const store = useAppStore()
const visible = computed(() => store.connection === 'offline')
</script>

<template>
  <div v-if="visible" class="reconnect-overlay">
    <section
      class="reconnect-dialog"
      role="alertdialog"
      aria-modal="true"
      aria-labelledby="reconnect-title"
    >
      <h2 id="reconnect-title">重新连接中...</h2>
      <p>
        与服务器的连接已丢失，正在自动重连；恢复后页面会自动继续。
      </p>
    </section>
  </div>
</template>

<style scoped>
.reconnect-overlay {
  position: fixed;
  inset: 0;
  z-index: 100;
  display: grid;
  place-items: center;
  padding: 20px;
  background: rgba(0, 0, 0, 0.28);
  animation: reconnect-fade 0.18s ease-out;
}

.reconnect-dialog {
  width: min(360px, 100%);
  padding: 18px 20px;
  border: 1px solid var(--border);
  border-radius: 10px;
  background: var(--panel);
  color: var(--text);
  box-shadow: 0 20px 60px rgba(0, 0, 0, 0.45);
}

.reconnect-dialog h2 {
  margin: 0 0 8px;
  color: var(--text);
  font-size: 14px;
  font-weight: 600;
}

.reconnect-dialog p {
  margin: 0;
  color: var(--muted);
  font-size: 12.5px;
  line-height: 1.6;
}

:global(html[data-theme='light']) .reconnect-overlay {
  background: rgba(15, 23, 42, 0.18);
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
