<script setup lang="ts">
import { computed, ref } from 'vue'
import { useDialogFocus } from '../composables/useDialogFocus'

const props = withDefaults(
  defineProps<{
    open: boolean
    title: string
    message: string
    confirmText?: string
    cancelText?: string
    danger?: boolean
    busy?: boolean
  }>(),
  {
    confirmText: '确定',
    cancelText: '取消',
    danger: false,
    busy: false,
  },
)

const emit = defineEmits<{
  (e: 'confirm'): void
  (e: 'cancel'): void
}>()

const dialogRef = ref<HTMLElement | null>(null)

/** busy 时按钮已禁用，Esc 与遮罩点击也必须忽略，避免请求进行中被关闭。 */
function requestCancel(): void {
  if (props.busy) return
  emit('cancel')
}

useDialogFocus({
  open: computed(() => props.open),
  dialog: dialogRef,
  onEscape: requestCancel,
  initialFocus: '[data-autofocus]',
})
</script>

<template>
  <Teleport to="body">
    <Transition name="dialog">
      <div v-if="open" class="modal-backdrop" @click.self="requestCancel">
        <div
          ref="dialogRef"
          class="modal"
          role="dialog"
          aria-modal="true"
          :aria-label="title"
          :aria-busy="busy"
          tabindex="-1"
        >
          <h3 class="modal-title">{{ title }}</h3>
          <p class="modal-message">{{ message }}</p>
          <slot></slot>
          <div class="modal-actions">
            <button type="button" class="btn btn-ghost" :disabled="busy" @click="requestCancel">
              {{ cancelText }}
            </button>
            <button
              type="button"
              class="btn"
              :class="danger ? 'btn-danger' : 'btn-primary'"
              data-autofocus
              :disabled="busy"
              @click="emit('confirm')"
            >
              {{ busy ? '处理中…' : confirmText }}
            </button>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
/* 无按钮可聚焦时焦点落在容器上，保持原视觉不出现描边。 */
.modal:focus {
  outline: none;
}
</style>
