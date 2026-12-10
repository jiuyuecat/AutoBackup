// 展示层的纯函数：状态、类型、阶段的中文映射与字节格式化。

export type StatusTone = 'ok' | 'warn' | 'err' | 'running' | 'idle'

export interface StatusInfo {
  label: string
  tone: StatusTone
}

const STATUS_MAP: Record<string, StatusInfo> = {
  idle: { label: '空闲', tone: 'idle' },
  queued: { label: '排队中', tone: 'warn' },
  pending: { label: '等待中', tone: 'warn' },
  running: { label: '运行中', tone: 'running' },
  scanning: { label: '扫描中', tone: 'running' },
  compressing: { label: '压缩中', tone: 'running' },
  processing: { label: '处理中', tone: 'running' },
  chunking: { label: '切块中', tone: 'running' },
  uploading: { label: '写入中', tone: 'running' },
  finalizing: { label: '收尾中', tone: 'running' },
  done: { label: '完成', tone: 'ok' },
  success: { label: '成功', tone: 'ok' },
  ok: { label: '成功', tone: 'ok' },
  no_changes: { label: '无变化', tone: 'idle' },
  cancelled: { label: '已取消', tone: 'warn' },
  canceled: { label: '已取消', tone: 'warn' },
  error: { label: '错误', tone: 'err' },
  failed: { label: '失败', tone: 'err' },
  failure: { label: '失败', tone: 'err' },
  disabled: { label: '已禁用', tone: 'idle' },
}

const ACTIVE_STATUS = new Set([
  'queued',
  'pending',
  'running',
  'scanning',
  'compressing',
  'processing',
  'chunking',
  'uploading',
  'finalizing',
])

export function statusInfo(status: string | null | undefined): StatusInfo {
  const key = String(status ?? '').toLowerCase()
  return STATUS_MAP[key] ?? { label: status ? String(status) : '未知', tone: 'idle' }
}

export function isActiveStatus(status: string | null | undefined): boolean {
  return ACTIVE_STATUS.has(String(status ?? '').toLowerCase())
}

export function typeLabel(type: string | null | undefined): string {
  if (type === 'full') return '全量'
  if (type === 'incremental') return '增量'
  return type ? String(type) : '—'
}

const PHASE_MAP: Record<string, string> = {
  idle: '空闲',
  queued: '排队',
  scanning: '扫描',
  compressing: '压缩',
  processing: '处理',
  chunking: '切块',
  dedup: '去重',
  uploading: '写入',
  packing: '封卷',
  finalizing: '收尾',
  restoring: '恢复',
  exporting: '导出中',
  waiting: '等待中',
  verify: '校验',
  verifying: '校验中',
  repair: '修复',
  repairing: '修复中',
  done: '完成',
  success: '完成',
  no_changes: '无变化',
  cancelled: '已取消',
  canceled: '已取消',
  error: '错误',
  failed: '失败',
}

export function phaseLabel(phase: string | null | undefined): string {
  const key = String(phase ?? '').toLowerCase()
  return PHASE_MAP[key] ?? (phase ? String(phase) : '—')
}

export function formatBytes(value: number | null | undefined): string {
  const n = Number(value)
  if (!Number.isFinite(n) || n <= 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  let size = n
  let index = 0
  while (size >= 1024 && index < units.length - 1) {
    size /= 1024
    index += 1
  }
  const digits = index === 0 || size >= 100 ? 0 : size >= 10 ? 1 : 2
  return `${size.toFixed(digits)} ${units[index]}`
}

export function formatSpeed(value: number | null | undefined): string {
  return `${formatBytes(value)}/s`
}

/**
 * 展示用日期时间：RFC3339 的 T/Z 去掉，只保留日期和时间，不改变 UTC 时刻；
 * 服务端已经格式化好的本地时间文本原样返回。
 */
export function formatDateTime(value: string | null | undefined): string {
  const text = String(value ?? '').trim()
  if (text === '') return '—'
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}/.test(text)) return text
  return text.replace('T', ' ').replace(/Z$/, '')
}

const LOG_LEVELS = new Set(['trace', 'debug', 'info', 'warn', 'error'])

/** 日志级别归一化：未知或缺失值按 info 处理，供日志面板与筛选共用。 */
export function normalizeLogLevel(level: string | null | undefined): string {
  const key = String(level ?? 'info').toLowerCase()
  return LOG_LEVELS.has(key) ? key : 'info'
}

export function progressPercent(done: number | null | undefined, total: number | null | undefined): number {
  const d = Number(done)
  const t = Number(total)
  if (!Number.isFinite(d) || !Number.isFinite(t) || t <= 0) return 0
  return Math.min(100, Math.max(0, (d / t) * 100))
}
