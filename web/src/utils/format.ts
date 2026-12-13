// 展示层的纯函数：状态、类型、阶段的展示映射与字节格式化。
// 文案全部走 i18n，且必须在调用时取 t()，否则模块加载时求值一次、切换语言不生效。

import { t } from '../i18n'

export type StatusTone = 'ok' | 'warn' | 'err' | 'running' | 'idle'

export interface StatusInfo {
  label: string
  tone: StatusTone
}

// 只收录服务端实际输出的状态；未知值按错误展示，不再静默当作空闲或运行中。
// 这里只保留语气（与语言无关），label 在调用时翻译。
const STATUS_TONES: Record<string, StatusTone> = {
  idle: 'idle',
  queued: 'warn',
  running: 'running',
  done: 'ok',
  no_changes: 'idle',
  cancelled: 'warn',
  error: 'err',
}

const ACTIVE_STATUS = new Set(['queued', 'running'])

export function statusInfo(status: string | null | undefined): StatusInfo {
  const key = String(status ?? '').toLowerCase()
  const tone = STATUS_TONES[key]
  if (tone === undefined) return { label: t('fmt.status.error'), tone: 'err' }
  return { label: t(`fmt.status.${key}`), tone }
}

export function isActiveStatus(status: string | null | undefined): boolean {
  return ACTIVE_STATUS.has(String(status ?? '').toLowerCase())
}

export function typeLabel(type: string | null | undefined): string {
  if (type === 'full') return t('fmt.type.full')
  if (type === 'incremental') return t('fmt.type.incremental')
  return type ? String(type) : '—'
}

// 备份进度、恢复作业与校验作业实际输出的阶段；其他值原样展示。
const PHASES = new Set([
  'scanning',
  'compressing',
  'processing',
  'finalizing',
  'queued',
  'waiting',
  'restoring',
  'exporting',
  'verify',
  'repair',
  'rebuild',
  'cleanup',
  'done',
  'cancelled',
  'error',
])

export function phaseLabel(phase: string | null | undefined): string {
  const key = String(phase ?? '').toLowerCase()
  if (PHASES.has(key)) return t(`fmt.phase.${key}`)
  return phase ? String(phase) : '—'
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
 * 把秒数格式化为时长：不足 1 分钟显示秒，否则显示“分秒”，
 * 超过 1 小时显示“小时分”。向上取整避免剩余时间被低估到 0。
 */
export function formatDuration(value: number | null | undefined): string {
  let seconds = Number(value)
  if (!Number.isFinite(seconds) || seconds <= 0) return '—'
  seconds = Math.ceil(seconds)
  const hours = Math.floor(seconds / 3600)
  const minutes = Math.floor((seconds % 3600) / 60)
  const secs = seconds % 60
  if (hours > 0) {
    return minutes > 0
      ? t('fmt.duration.hoursMinutes', { hours, minutes })
      : t('fmt.duration.hours', { hours })
  }
  if (minutes > 0) return t('fmt.duration.minutesSeconds', { minutes, seconds: secs })
  return t('fmt.duration.seconds', { seconds: secs })
}

/**
 * ETA 的粗粒度展示：统一按 5 秒量化避免逐秒跳，但仍保留秒数；
 * 不足 1 分钟显示“大约 X 秒”（类似 Windows 资源管理器），
 * 1 分钟以上显示“剩余 X分Y秒”，超过 1 小时只显示到分钟。
 */
export function formatCoarseETA(seconds: number | null | undefined): string {
  const value = Number(seconds)
  if (!Number.isFinite(value) || value <= 0) return t('fmt.eta.soon')
  const rounded = Math.ceil(value / 5) * 5
  if (rounded < 60) return t('fmt.eta.aboutSeconds', { seconds: rounded })
  const hours = Math.floor(rounded / 3600)
  const minutes = Math.floor((rounded % 3600) / 60)
  const secs = rounded % 60
  if (hours > 0) {
    return minutes > 0
      ? t('fmt.eta.remainingHoursMinutes', { hours, minutes })
      : t('fmt.eta.remainingHours', { hours })
  }
  return t('fmt.eta.remainingMinutesSeconds', { minutes, seconds: secs })
}

/** ETA 的最短观察窗口：不足 3 秒的累计平均样本太少，刚启动时给出一个离谱数字。 */
export const ETA_MIN_ELAPSED_SECONDS = 3

/**
 * 用“累积平均速率”估算剩余秒数（Windows 资源管理器式），供主页任务列表与
 * 系统状态页共用。速率 = 自任务开始以来的 done / elapsed，不使用瞬时速度，
 * 因此机械盘忽快忽慢时数字不会剧烈跳动。
 *
 * 字节与文件两个维度分别估算后取较小值：很多小文件时 MB/s 偏低但实际推进很快，
 * 取 min 可避免文件维度已接近完成、字节维度却高估剩余时间。
 *
 * @returns 剩余秒数（0 表示已完成）；数据不足或非法时返回 null，调用方显示“计算中”。
 */
export function estimateETA(
  startedAt: string | null | undefined,
  bytesDone: number | null | undefined,
  bytesTotal: number | null | undefined,
  filesDone: number | null | undefined,
  filesTotal: number | null | undefined,
  nowMs: number,
): number | null {
  const start = Date.parse(String(startedAt ?? ''))
  if (!Number.isFinite(start) || !Number.isFinite(nowMs)) return null
  const elapsed = (nowMs - start) / 1000
  if (!Number.isFinite(elapsed) || elapsed < ETA_MIN_ELAPSED_SECONDS) return null

  const done = Number(bytesDone)
  const total = Number(bytesTotal)
  const fDone = Number(filesDone)
  const fTotal = Number(filesTotal)
  if (![done, total, fDone, fTotal].every((value) => Number.isFinite(value))) return null

  // total<=0 表示总量未知（例如扫描阶段），该维度不参与估算。
  // 某维度已完成时不产生 0 候选，否则 min 会被 0 拉低、把只完成一半的任务误报为“即将完成”。
  const byteEta = total > 0 && done > 0 && done < total ? (total - done) / (done / elapsed) : null
  const fileEta =
    fTotal > 0 && fDone > 0 && fDone < fTotal ? (fTotal - fDone) / (fDone / elapsed) : null
  // 取 max 而非 min：文件维度在"小文件先处理完、剩大文件"时会远超字节进度，
  // min 会系统性低估 ETA（实测文件完成 81% 而字节仅 60% 时，min 报 3 分钟、
  // 真实超过 10 分钟）。宁可高估也不要低估——用户看到提前完成会开心，
  // 看到"还剩3分钟却跑了10分钟"则会失去信任。
  if (byteEta !== null && fileEta !== null) return Math.max(byteEta, fileEta)
  if (byteEta !== null) return byteEta
  if (fileEta !== null) return fileEta

  // 没有任何有效样本：只有“已知总量且所有已知维度都已完成”才算真正完成。
  const byteKnown = total > 0
  const fileKnown = fTotal > 0
  const complete =
    (byteKnown || fileKnown) &&
    (!byteKnown || done >= total) &&
    (!fileKnown || fDone >= fTotal)
  return complete ? 0 : null
}

/**
 * 用已处理字节速度估算剩余时间。总量未知、速度未稳定（<=0）或已完成时返回占位文案。
 * 展示粒度由 formatCoarseETA 统一控制；新代码优先使用 estimateETA（累积平均 + 文件融合）。
 */
export function formatETA(
  bytesDone: number | null | undefined,
  bytesTotal: number | null | undefined,
  speed: number | null | undefined,
): string {
  const done = Number(bytesDone)
  const total = Number(bytesTotal)
  const rate = Number(speed)
  if (!Number.isFinite(done) || !Number.isFinite(total) || !Number.isFinite(rate)) {
    return t('fmt.eta.calculating')
  }
  if (total <= 0 || rate <= 0) return t('fmt.eta.calculating')
  const remaining = total - done
  if (remaining <= 0) return t('fmt.eta.soon')
  return formatCoarseETA(remaining / rate)
}

// ---- 校验/修复警告的短因（语义对齐 internal/fsutil.SkipCauseText） ----
// 原始 warning 由后端输出中文（“读取源文件 ... 失败”等），解析规则保持中文匹配；
// 只把最终展示的短因与“跳过”格式走 i18n。

export interface WarningDisplay {
  /** 展示文本：能识别为 IO 错误时为“相对文件名：短因”，否则保持原文。 */
  text: string
  /** 完整原文，保留在 hover title 里便于排障。 */
  original: string
  simplified: boolean
}

const IO_CAUSES: Array<{ pattern: RegExp; causeKey: string }> = [
  {
    pattern:
      /The process cannot access the file because another process has locked a portion of the file|ERROR_SHARING_VIOLATION|ERROR_LOCK_VIOLATION/i,
    causeKey: 'fmt.cause.locked',
  },
  {
    pattern: /Access is denied|ERROR_ACCESS_DENIED|permission denied/i,
    causeKey: 'fmt.cause.denied',
  },
  {
    pattern:
      /The system cannot find the file specified|ERROR_FILE_NOT_FOUND|no such file or directory/i,
    causeKey: 'fmt.cause.notFound',
  },
]

const IO_ACTION = /(?:open|read|write|stat|lstat|close|chmod|chown)\s+/i
const SKIP_PREFIXES = ['跳过特殊文件 ', '跳过文件 ', '跳过目录 ']
const ZH_CAUSES = ['文件被其他程序占用', '没有读取权限', '文件不存在', '读取失败']

function skipCauseOf(text: string): string {
  for (const item of IO_CAUSES) {
    if (item.pattern.test(text)) return t(item.causeKey)
  }
  return t('fmt.cause.readFailed')
}

/** 业务警告（例如“仅校验模式：没有修改任何卷或索引库”）不含 IO 特征，保持原文。 */
function isLikelyIO(text: string, skipText: boolean): boolean {
  if (IO_ACTION.test(text)) return true
  if (IO_CAUSES.some((item) => item.pattern.test(text))) return true
  return skipText && ZH_CAUSES.some((cause) => text.includes(cause))
}

function shortPath(raw: string): string {
  let path = raw.trim()
  path = path.replace(/^读取(?:源)?文件\s+/, '')
  path = path.replace(/^(?:open|read|write)\s+/i, '')
  path = path.replace(/\s*失败$/, '').replace(/[:：]$/, '')
  // 绝对路径只留文件名；相对路径（如 world/session.lock）保留目录便于定位。
  if (/^[A-Za-z]:[\\/]/.test(path)) {
    const parts = path.split(/[\\/]/).filter(Boolean)
    return parts[parts.length - 1] ?? ''
  }
  path = path.replace(/\\/g, '/')
  if (path.startsWith('/')) {
    const parts = path.split('/').filter(Boolean)
    return parts[parts.length - 1] ?? ''
  }
  return path.trim()
}

/** 把一条原始 warning 简化为“相对文件名：中文短因”；无法识别的警告原样返回。 */
export function simplifyWarning(raw: string | null | undefined): WarningDisplay {
  const original = String(raw ?? '').trim()
  const fallback: WarningDisplay = { text: original, original, simplified: false }
  if (original === '') return fallback

  let rest = original
  let path = ''
  let errPart = ''
  for (const prefix of SKIP_PREFIXES) {
    if (rest.startsWith(prefix)) {
      rest = rest.slice(prefix.length)
      break
    }
  }

  const sourceMatch = rest.match(/^读取源文件\s+(.+?)\s+失败[:：]\s*([\s\S]*)$/)
  const actionMatch = rest.match(/[:：]\s*(?:open|read|write|stat|lstat|close|chmod|chown)\s+/i)
  if (sourceMatch !== null) {
    path = sourceMatch[1]
    errPart = sourceMatch[2]
  } else if (actionMatch !== null && actionMatch.index !== undefined) {
    path = rest.slice(0, actionMatch.index)
    errPart = rest.slice(actionMatch.index).replace(/^[:：]\s*/, '')
  } else {
    // 用“: ”/“：”作分隔符，避免把 Windows 盘符 C: 误当成路径与错误的分界。
    let sep = rest.indexOf(': ')
    let sepLen = 2
    if (sep < 0) {
      sep = rest.indexOf('：')
      sepLen = 1
    }
    if (sep < 0) return fallback
    path = rest.slice(0, sep)
    errPart = rest.slice(sep + sepLen)
  }

  const skipText =
    SKIP_PREFIXES.some((prefix) => original.startsWith(prefix)) || sourceMatch !== null
  if (!isLikelyIO(errPart, skipText) && !isLikelyIO(original, skipText)) return fallback

  const name = shortPath(path)
  const cause = skipCauseOf(errPart)
  // 与后端 fsutil.WarningText 语义一致：跳过类警告保留“跳过”前缀，
  // 用户能一眼看出这是一个被跳过的文件而不是普通说明。
  const text = name === '' ? cause : t('fmt.warning.skip', { name, cause })
  return { text, original, simplified: text !== original }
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
