// 恢复页面的纯函数：路径校验、版本展示、状态文案。组件只负责渲染。
import type { RestoreConflict, RestoreEntryType, RestoreVersion } from '../api/types'
import { locale, t } from '../i18n'
import { formatBytes, formatDateTime } from './format'

/**
 * 恢复目标的绝对路径判定，与备份向导的 ABSOLUTE_PATH_PATTERN 保持一致：
 * - Windows：盘符（C:\ / C:/）、UNC（\\server\share）、\\?\ 长路径/设备路径；
 *   UNC 分支会同时覆盖 \\?\C:\... 与 \\?\UNC\server\share\...
 * - Unix：只认 / 开头，不接受任何反斜杠形式。
 */
const RESTORE_ABSOLUTE_PATH_PATTERN =
  /^(?:[A-Za-z]:[\\/]|\\\\[^\\/]+[\\/][^\\/]+|\/)/

export function isAbsoluteRestorePath(value: string): boolean {
  return RESTORE_ABSOLUTE_PATH_PATTERN.test(value.trim())
}

export function versionKeyOf(version: RestoreVersion): string {
  return version.kind === 'full' ? `full:${version.name}` : `incremental:${version.id}`
}

export function versionTitle(version: RestoreVersion): string {
  if (version.kind === 'full') return version.name
  return version.display || version.timestamp || t('restore.versionFallback', { id: version.id })
}

export function versionMeta(version: RestoreVersion): string {
  if (version.kind === 'full') {
    return `${formatBytes(version.size)} · ${formatDateTime(version.mtime)}`
  }
  const parts = [
    t('restore.versionMeta.files', { count: version.file_count }),
    formatBytes(version.total_size),
  ]
  if (version.source_os !== '') {
    parts.push(t('restore.versionMeta.source', { os: version.source_os }))
  }
  return parts.join(' · ')
}

const CONFLICT_KEYS: Record<RestoreConflict, string> = {
  overwrite: 'restore.conflict.overwrite',
  skip: 'restore.conflict.skip',
  rename: 'restore.conflict.rename',
}

export function conflictLabel(conflict: RestoreConflict): string {
  const key = CONFLICT_KEYS[conflict]
  return key === undefined ? conflict : t(key)
}

const ENTRY_TYPE_KEYS: Record<RestoreEntryType, string> = {
  file: 'restore.entryType.file',
  dir: 'restore.entryType.dir',
  symlink: 'restore.entryType.symlink',
}

export function entryTypeLabel(type: RestoreEntryType | string): string {
  const key = ENTRY_TYPE_KEYS[type as RestoreEntryType]
  return key === undefined ? String(type) : t(key)
}

/** 索引库/zip 条目使用纳秒时间戳；无效值显示占位符。 */
export function formatTimeNs(value: number | null | undefined): string {
  const ns = Number(value)
  if (!Number.isFinite(ns) || ns <= 0) return '—'
  const date = new Date(ns / 1e6)
  if (Number.isNaN(date.getTime())) return '—'
  return date.toLocaleString(locale.value === 'zh-CN' ? 'zh-CN' : 'en-US', { hour12: false })
}

export function isTerminalJobStatus(status: string): boolean {
  return status === 'done' || status === 'error' || status === 'cancelled'
}
