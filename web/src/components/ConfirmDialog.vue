<script setup lang="ts">
import { computed, ref } from 'vue'
import { useDialogFocus } from '../composables/useDialogFocus'
import { t } from '../i18n'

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
    confirmText: '',
    cancelText: '',
    danger: false,
    busy: false,
  },
)

// 默认按钮文案走字典，且随语言切换实时更新；调用方显式传入时以其为准。
const resolvedConfirmText = computed(() => props.confirmText || t('common.confirm'))
const resolvedCancelText = computed(() => props.cancelText || t('common.cancel'))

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
              {{ resolvedCancelText }}
            </button>
            <button
              type="button"
              class="btn"
              :class="danger ? 'btn-danger' : 'btn-primary'"
              data-autofocus
              :disabled="busy"
              @click="emit('confirm')"
            >
              {{ busy ? t('common.processing') : resolvedConfirmText }}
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
