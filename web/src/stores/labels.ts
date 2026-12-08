import { reactive } from 'vue'
import { getSettings } from '../api/client'

/**
 * 界面文本覆盖：存于 settings 的 ui.labels（JSON 对象字符串）。未配置或
 * 非法时使用默认中文；只接受字符串值，空字符串视为未设置。
 */
export const DEFAULT_LABELS: Record<string, string> = {
  brand_title: 'AutoBackup',
  brand_sub: '自动备份 · Windows / Linux · 本地存储',
  nav_tasks: '任务',
  nav_new: '新建备份',
  nav_restore: '恢复',
  nav_logs: '日志',
  nav_settings: '设置',
  nav_about: '关于',
}

const state = reactive<Record<string, string>>({ ...DEFAULT_LABELS })

export function useLabels(): Record<string, string> {
  return state
}

/** 解析 ui.labels 字符串，忽略非对象、非字符串与空值。 */
export function parseLabelMap(raw: string | undefined): Record<string, string> {
  const out: Record<string, string> = {}
  if (raw === undefined || raw.trim() === '') return out
  let parsed: unknown
  try {
    parsed = JSON.parse(raw)
  } catch {
    return out
  }
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) return out
  for (const [key, value] of Object.entries(parsed as Record<string, unknown>)) {
    if (typeof value === 'string' && value.trim() !== '') out[key] = value
  }
  return out
}

/** 应用覆盖文本；缺省键回退为默认中文。 */
export function applyLabels(raw: string | undefined): void {
  const next: Record<string, string> = { ...DEFAULT_LABELS, ...parseLabelMap(raw) }
  for (const key of Object.keys(state)) delete state[key]
  Object.assign(state, next)
}

/** 从设置 API 拉取界面文本；失败时保留当前文本。 */
export async function refreshLabels(): Promise<void> {
  try {
    const settings = await getSettings()
    applyLabels(settings['ui.labels'])
  } catch {
    // 设置不可用时继续使用默认文本，不阻塞页面。
  }
}
