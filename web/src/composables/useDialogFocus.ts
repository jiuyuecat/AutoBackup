import { nextTick, onBeforeUnmount, onMounted, watch, type Ref } from 'vue'

/**
 * 对话框焦点管理：打开时把焦点移入对话框，Tab/Shift+Tab 在对话框内循环，
 * 关闭后把焦点还给触发元素。Escape 只交给最上层对话框处理，避免嵌套弹窗
 * 同时响应。
 */
export interface DialogFocusOptions {
  /** 对话框是否可见；关闭时恢复焦点。 */
  open: Ref<boolean>
  /** 对话框根元素；建议设置 tabindex="-1" 以便没有可聚焦控件时仍能接住键盘。 */
  dialog: Ref<HTMLElement | null>
  /** Escape 回调；调用方可以据此实现 busy 时的关闭守卫。 */
  onEscape?: () => void
  /** 打开时优先聚焦的选择器，找不到时回退到首个可聚焦元素。 */
  initialFocus?: string
}

const FOCUSABLE_SELECTOR = [
  'a[href]',
  'area[href]',
  'button:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  'iframe',
  'object',
  'embed',
  '[contenteditable="true"]',
  '[tabindex]:not([tabindex="-1"])',
].join(',')

/** 当前打开的对话框栈；只有栈顶实例响应 Escape。 */
const dialogStack: symbol[] = []

function isVisible(element: HTMLElement): boolean {
  if (element.hidden) return false
  if (element.getAttribute('aria-hidden') === 'true') return false
  const style = window.getComputedStyle(element)
  if (style.display === 'none' || style.visibility === 'hidden') return false
  return element.getClientRects().length > 0
}

function isFocusable(element: HTMLElement): boolean {
  if (element.hasAttribute('disabled')) return false
  if (element.getAttribute('tabindex') === '-1') return false
  return isVisible(element)
}

function focusableElements(root: HTMLElement): HTMLElement[] {
  return Array.from(root.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)).filter(
    isFocusable,
  )
}

function focusElement(element: HTMLElement | null): void {
  if (element === null) return
  element.focus({ preventScroll: true })
}

/** 在 setup 中调用；键盘监听挂在 document 上，焦点被点到 body 时 Tab 仍不会逃出。 */
export function useDialogFocus(options: DialogFocusOptions): void {
  const token = Symbol('dialog-focus')
  let previousFocus: HTMLElement | null = null
  let wasOpen = false
  let generation = 0

  function pushStack(): void {
    if (!dialogStack.includes(token)) dialogStack.push(token)
  }

  function popStack(): void {
    const index = dialogStack.indexOf(token)
    if (index >= 0) dialogStack.splice(index, 1)
  }

  function initialTarget(): HTMLElement | null {
    const root = options.dialog.value
    if (root === null) return null
    if (options.initialFocus !== undefined) {
      const preferred = root.querySelector<HTMLElement>(options.initialFocus)
      if (preferred !== null && isFocusable(preferred)) return preferred
    }
    return focusableElements(root)[0] ?? root
  }

  watch(
    options.open,
    (open) => {
      const current = ++generation
      if (!open) {
        wasOpen = false
        popStack()
        const target = previousFocus
        previousFocus = null
        void nextTick(() => {
          if (current !== generation) return
          if (target !== null && target.isConnected) focusElement(target)
        })
        return
      }

      if (!wasOpen) {
        const active = document.activeElement
        previousFocus =
          active instanceof HTMLElement && active !== document.body ? active : null
      }
      wasOpen = true
      pushStack()
      // 等 Teleport 内容渲染完成后再聚焦；元素可能因 Transition 推迟一帧出现。
      void nextTick(() => {
        if (current !== generation || !options.open.value) return
        focusElement(initialTarget())
      })
    },
    { immediate: true, flush: 'post' },
  )

  function trapTab(event: KeyboardEvent): void {
    const root = options.dialog.value
    if (root === null) return
    const items = focusableElements(root)
    if (items.length === 0) {
      event.preventDefault()
      focusElement(root)
      return
    }
    const active = document.activeElement
    const index = active instanceof HTMLElement ? items.indexOf(active) : -1
    if (event.shiftKey) {
      if (index <= 0) {
        event.preventDefault()
        focusElement(items[items.length - 1])
      }
      return
    }
    if (index === -1 || index === items.length - 1) {
      event.preventDefault()
      focusElement(items[0])
    }
  }

  function onDocumentKeydown(event: KeyboardEvent): void {
    if (!options.open.value) return
    if (dialogStack[dialogStack.length - 1] !== token) return
    if (event.key === 'Escape') {
      if (event.defaultPrevented) return
      options.onEscape?.()
      return
    }
    if (event.key === 'Tab') trapTab(event)
  }

  onMounted(() => document.addEventListener('keydown', onDocumentKeydown))
  onBeforeUnmount(() => {
    generation += 1
    popStack()
    document.removeEventListener('keydown', onDocumentKeydown)
  })
}
