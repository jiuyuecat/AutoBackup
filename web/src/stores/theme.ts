import { ref } from 'vue'

export type Theme = 'light' | 'dark'

const STORAGE_KEY = 'autobackup-theme'

function readInitialTheme(): Theme {
  const current = document.documentElement.dataset.theme
  if (current === 'light' || current === 'dark') return current

  let saved: string | null = null
  try {
    saved = window.localStorage.getItem(STORAGE_KEY)
  } catch {
    saved = null
  }
  if (saved === 'light' || saved === 'dark') return saved

  return window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light'
}

function applyTheme(value: Theme, persist: boolean): void {
  const root = document.documentElement
  root.dataset.theme = value
  root.classList.toggle('light', value === 'light')
  root.classList.toggle('dark', value === 'dark')
  root.style.colorScheme = value
  if (persist) {
    try {
      window.localStorage.setItem(STORAGE_KEY, value)
    } catch {
      // 本地存储不可用时只应用当前会话。
    }
  }
}

const theme = ref<Theme>('dark')

export function initTheme(): void {
  theme.value = readInitialTheme()
  applyTheme(theme.value, false)
}

export function useTheme(): {
  theme: typeof theme
  toggleTheme: () => void
} {
  function toggleTheme(): void {
    theme.value = theme.value === 'dark' ? 'light' : 'dark'
    applyTheme(theme.value, true)
  }
  return { theme, toggleTheme }
}
