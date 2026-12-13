// 轻量国际化：不引入第三方依赖，提供 t(key, params) 与语言切换。
// 语言偏好存 localStorage（不进 SQLite，不影响后端契约）。
import { ref } from 'vue'
import { zhCN } from './locales/zh-CN'
import { en } from './locales/en'
import { zhCommon } from './locales/zh-common'
import { enCommon } from './locales/en-common'
import { zhPages } from './locales/zh-pages'
import { enPages } from './locales/en-pages'
import { zhFlows } from './locales/zh-flows'
import { enFlows } from './locales/en-flows'
import { zhFlows2 } from './locales/zh-flows2'
import { enFlows2 } from './locales/en-flows2'

export type Locale = 'zh-CN' | 'en'

const STORAGE_KEY = 'autobackup-locale'

type Dictionary = Record<string, string>

// 各模块字典分片合并为一个完整字典；分片文件由不同开发任务维护，避免写入冲突。
const zhMerged: Dictionary = { ...zhCN, ...zhCommon, ...zhPages, ...zhFlows, ...zhFlows2 }
const enMerged: Dictionary = { ...en, ...enCommon, ...enPages, ...enFlows, ...enFlows2 }

const dictionaries: Record<Locale, Dictionary> = {
  'zh-CN': zhMerged,
  en: enMerged,
}

// 通过 globalThis 间接访问浏览器 API，避免 node 侧类型检查缺少 DOM lib 时报错。
function browserGlobal(): Record<string, any> | undefined {
  return typeof globalThis !== 'undefined' ? (globalThis as Record<string, any>) : undefined
}

function readInitialLocale(): Locale {
  const g = browserGlobal()
  let saved: string | null = null
  try {
    saved = (g?.localStorage as any)?.getItem(STORAGE_KEY) ?? null
  } catch {
    saved = null
  }
  if (saved === 'zh-CN' || saved === 'en') return saved

  // 首次访问跟随浏览器语言：中文环境用简体中文，其余用英文。
  try {
    const nav = String((g?.navigator as any)?.language ?? '').toLowerCase()
    if (nav.startsWith('zh')) return 'zh-CN'
  } catch {
    // 无 navigator 环境（SSR/测试）时用英文。
  }
  return 'en'
}

export const locale = ref<Locale>(readInitialLocale())

export function setLocale(value: Locale): void {
  locale.value = value
  try {
    ;(browserGlobal()?.localStorage as any)?.setItem(STORAGE_KEY, value)
  } catch {
    // 本地存储不可用时只影响当前会话。
  }
}

export function initLocale(): void {
  // 语言状态由 locale ref 驱动，Vue 渲染期自动响应；无需操作 document。
}

/**
 * 取翻译文本。key 采用 `模块.名称`（如 settings.webHost）。
 * 缺失时优先回退中文，再回退 key 本身；`{name}` 占位符用 params 替换。
 */
export function t(key: string, params?: Record<string, string | number>): string {
  const active = dictionaries[locale.value] ?? {}
  let text = active[key]
  if (text === undefined) text = zhMerged[key]
  if (text === undefined) text = key
  if (params) {
    for (const [name, value] of Object.entries(params)) {
      text = text.replaceAll(`{${name}}`, String(value))
    }
  }
  return text
}
