import { t } from '../../i18n'
import type { TaskDTO, TaskPayload, TaskType } from '../../api/types'
import { patternError } from '../../utils/pattern'

export const MiB = 1024 * 1024

export type ScheduleMode = 'fixed' | 'interval'
export type IntervalUnit = 'm' | 'h' | 'd'
export type FieldErrors = Record<string, string>

export interface TaskForm {
  id: string
  name: string
  type: TaskType
  enabled: boolean
  target_path: string
  compression_level: number
  blocksize_mb: number
  dblock_mb: number
  source_path: string
  depth: number
  include: string[]
  exclude: string[]
  exclude_dirs: string[]
  schedule_mode: ScheduleMode
  /** “添加时间”输入框的当前值；真正提交的是 schedule_times。 */
  schedule_time: string
  /** 固定计划的多个运行时间，存储为升序去重的 HH:MM 数组。 */
  schedule_times: string[]
  interval_value: number
  interval_unit: IntervalUnit
  days: string[]
  auto_delete: boolean
  keep_count: number
  keep_versions: number
  keep_time: string
}

export interface ValidationResult {
  errors: FieldErrors
  firstStep: number
}

export const ALL_DAYS = ['1', '2', '3', '4', '5', '6', '7']

export const TASK_ID_PATTERN = /^[A-Za-z0-9_.-]{1,64}$/
export const ABSOLUTE_PATH_PATTERN = /^(?:[A-Za-z]:[\\/]|\\\\[^\\/]+[\\/][^\\/]+|\/)/
export const KEEP_TIME_PATTERN = /^[1-9]\d*[mhd]$/
export const CLOCK_TIME_PATTERN = /^([01]\d|2[0-3]):[0-5]\d$/

export function isValidClockTime(value: string): boolean {
  return CLOCK_TIME_PATTERN.test(value.trim())
}

/** 把时间数组规范化为升序去重；与服务端一致按 HH:MM 零填充字符串排序。 */
export function normalizeScheduleTimes(values: string[]): string[] {
  return [...new Set(values.map((value) => value.trim()))].sort()
}

/** 把“添加时间”输入框的当前值加入列表；非法或重复返回 false。 */
export function addScheduleTime(form: TaskForm): boolean {
  const value = form.schedule_time.trim()
  if (!isValidClockTime(value) || form.schedule_times.includes(value)) return false
  form.schedule_times = normalizeScheduleTimes([...form.schedule_times, value])
  form.schedule_time = value
  return true
}

export function removeScheduleTime(form: TaskForm, value: string): void {
  form.schedule_times = form.schedule_times.filter((item) => item !== value)
}

export function emptyForm(): TaskForm {
  return {
    id: '',
    name: '',
    type: 'full',
    enabled: true,
    target_path: '',
    compression_level: 6,
    blocksize_mb: 1,
    dblock_mb: 50,
    source_path: '',
    depth: 0,
    include: [],
    exclude: [],
    exclude_dirs: [],
    schedule_mode: 'fixed',
    schedule_time: '',
    schedule_times: [],
    interval_value: 6,
    interval_unit: 'h',
    days: [...ALL_DAYS],
    auto_delete: true,
    keep_count: 5,
    keep_versions: 0,
    keep_time: '',
  }
}

function parseSchedule(schedule: string): {
  mode: ScheduleMode
  times: string[]
  value: number
  unit: IntervalUnit
} {
  const trimmed = schedule.trim()
  const fixedParts = trimmed.split(',').map((part) => part.trim())
  if (fixedParts.every((part) => isValidClockTime(part))) {
    return { mode: 'fixed', times: normalizeScheduleTimes(fixedParts), value: 6, unit: 'h' }
  }
  const interval = /^(\d+)([mhd])$/.exec(trimmed)
  if (interval) {
    return {
      mode: 'interval',
      times: [],
      value: Number(interval[1]),
      unit: interval[2] as IntervalUnit,
    }
  }
  return { mode: 'fixed', times: [], value: 6, unit: 'h' }
}

function parseDays(value: string): string[] {
  const trimmed = value.trim()
  if (trimmed === '' || trimmed.toLowerCase() === 'all') {
    return [...ALL_DAYS]
  }
  const days = trimmed
    .split(',')
    .map((part) => part.trim())
    .filter((part) => /^[1-7]$/.test(part))
  return days.length > 0 ? [...new Set(days)].sort() : [...ALL_DAYS]
}

function bytesToMiB(value: number): number {
  const bytes = Number(value)
  if (!Number.isFinite(bytes) || bytes <= 0) return 0
  return Math.round((bytes / MiB) * 100) / 100
}

export function formFromTask(task: TaskDTO): TaskForm {
  const schedule = parseSchedule(task.schedule || '')
  return {
    id: task.id,
    name: task.name,
    type: task.type === 'incremental' ? 'incremental' : 'full',
    enabled: task.enabled,
    target_path: task.target_path,
    compression_level: task.compression_level,
    blocksize_mb: bytesToMiB(task.blocksize),
    dblock_mb: bytesToMiB(task.dblock_size),
    source_path: task.source_path,
    depth: task.depth,
    include: (task.filters ?? []).filter((f) => f.kind === 'include').map((f) => f.pattern),
    exclude: (task.filters ?? []).filter((f) => f.kind === 'exclude').map((f) => f.pattern),
    exclude_dirs: (task.filters ?? [])
      .filter((f) => f.kind === 'exclude_dir')
      .map((f) => f.pattern),
    schedule_mode: schedule.mode,
    schedule_time: schedule.times[0] ?? '',
    schedule_times: schedule.times,
    interval_value: schedule.value,
    interval_unit: schedule.unit,
    days: parseDays(task.schedule_days || 'all'),
    auto_delete: task.auto_delete,
    keep_count: task.keep_count,
    keep_versions: task.keep_versions,
    keep_time: task.keep_time,
  }
}

function scheduleValue(form: TaskForm): string {
  if (form.schedule_mode === 'interval') {
    return `${form.interval_value}${form.interval_unit}`
  }
  return normalizeScheduleTimes(form.schedule_times).join(',')
}

function scheduleDaysValue(form: TaskForm): string {
  if (form.schedule_mode === 'interval' || form.days.length === ALL_DAYS.length) {
    return 'all'
  }
  return [...form.days].sort().join(',')
}

export function formToPayload(form: TaskForm): TaskPayload {
  const payload: TaskPayload = {
    name: form.name.trim(),
    type: form.type,
    enabled: form.enabled,
    source_path: form.source_path.trim(),
    target_path: form.target_path.trim(),
    depth: Math.trunc(Number(form.depth)),
    schedule: scheduleValue(form),
    schedule_days: scheduleDaysValue(form),
    compression_level: Number(form.compression_level),
    auto_delete: form.auto_delete,
    keep_count: Math.trunc(Number(form.keep_count)),
    keep_versions: Math.trunc(Number(form.keep_versions)),
    keep_time: form.keep_time.trim(),
    blocksize: Math.round(Number(form.blocksize_mb) * MiB),
    dblock_size: Math.round(Number(form.dblock_mb) * MiB),
    filters: [
      ...form.include.map((pattern) => ({ kind: 'include' as const, pattern })),
      ...form.exclude.map((pattern) => ({ kind: 'exclude' as const, pattern })),
      ...form.exclude_dirs.map((pattern) => ({ kind: 'exclude_dir' as const, pattern })),
    ],
  }
  return payload
}

/** 创建任务时 ID 是请求体的一部分；更新任务时 ID 只出现在 URL。 */
export function formToCreatePayload(form: TaskForm): TaskPayload {
  return { ...formToPayload(form), id: form.id.trim() }
}

function errorFieldForIndex(
  kind: 'include' | 'exclude' | 'exclude_dir',
  index: number,
): string {
  return `filter_${kind}_${index}`
}

export function stepForField(field: string): number {
  const key = field.toLowerCase()
  if (key === 'name' || key === 'id' || key === 'type' || key === 'enabled') return 0
  if (key.startsWith('filter') || key === 'source_path' || key === 'depth') return 1
  if (
    key === 'target_path' ||
    key === 'compression_level' ||
    key === 'blocksize' ||
    key === 'dblock_size'
  ) {
    return 2
  }
  if (key.startsWith('schedule')) return 3
  if (key.startsWith('keep') || key === 'auto_delete') return 3
  if (key.includes('source') || key.includes('depth')) return 1
  if (key.includes('target') || key.includes('compression')) return 2
  if (key.includes('schedule') || key.includes('days')) return 3
  if (key.includes('keep') || key.includes('auto_delete')) return 3
  return 0
}

/** 服务端字段名可能带 filters[0].pattern 等形式，归并到表单元字段。 */
export function normalizeServerField(field: string): string {
  const value = field.trim()
  const key = value.toLowerCase()
  if (key.startsWith('filters') || key.startsWith('filter[') || key.startsWith('filter_')) {
    return 'filters'
  }
  if (key === 'blocksize' || key === 'dblock_size') {
    return key
  }
  return value
}

export function focusTargetForField(field: string): string {
  const normalized = normalizeServerField(field)
  if (normalized === 'filters') return 'field-filters'
  return `field-${normalized}`
}

export function errorsForStep(errors: FieldErrors, step: number): FieldErrors {
  const result: FieldErrors = {}
  for (const [field, message] of Object.entries(errors)) {
    if (stepForField(field) === step) result[field] = message
  }
  return result
}

function isAbsolutePath(value: string): boolean {
  return ABSOLUTE_PATH_PATTERN.test(value.trim())
}

function validatePatterns(
  patterns: string[],
  kind: 'include' | 'exclude' | 'exclude_dir',
  errors: FieldErrors,
): void {
  patterns.forEach((pattern, index) => {
    const message = patternError(pattern)
    if (message !== null) {
      errors[errorFieldForIndex(kind, index)] = message
    }
  })
}

/**
 * 客户端基础校验。服务端仍是最终权威；这里只覆盖必填与格式，
 * 过滤器正则的语法校验最终以服务端（Go RE2）为准。
 */
export function validateForm(form: TaskForm): ValidationResult {
  const errors: FieldErrors = {}

  if (form.name.trim() === '') {
    errors.name = t('wizard.errNameRequired')
  }
  if (form.id.trim() === '') {
    errors.id = t('wizard.errIdRequired')
  } else if (!TASK_ID_PATTERN.test(form.id.trim())) {
    errors.id = t('wizard.errIdFormat')
  }
  if (form.type !== 'full' && form.type !== 'incremental') {
    errors.type = t('wizard.errTypeRequired')
  }

  if (form.target_path.trim() === '') {
    errors.target_path = t('wizard.errTargetRequired')
  } else if (!isAbsolutePath(form.target_path)) {
    errors.target_path = t('wizard.errTargetAbsolute')
  }

  const compression = Number(form.compression_level)
  if (!Number.isInteger(compression) || compression < 1 || compression > 9) {
    errors.compression_level = t('wizard.errCompression')
  }

  // 块大小/数据卷只在增量任务的第二步展示，full 任务不生成可见错误。
  if (form.type === 'incremental') {
    const blocksize = Number(form.blocksize_mb)
    if (!Number.isFinite(blocksize) || blocksize <= 0) {
      errors.blocksize = t('wizard.errBlocksize')
    }
    const dblock = Number(form.dblock_mb)
    if (!Number.isFinite(dblock) || dblock <= 0) {
      errors.dblock_size = t('wizard.errDblock')
    }
  }

  if (form.source_path.trim() === '') {
    errors.source_path = t('wizard.errSourceRequired')
  } else if (!isAbsolutePath(form.source_path)) {
    errors.source_path = t('wizard.errSourceAbsolute')
  }

  const depth = Number(form.depth)
  if (!Number.isInteger(depth) || depth < 0) {
    errors.depth = t('wizard.errDepth')
  }

  validatePatterns(form.include, 'include', errors)
  validatePatterns(form.exclude, 'exclude', errors)
  validatePatterns(form.exclude_dirs, 'exclude_dir', errors)

  if (form.schedule_mode === 'fixed') {
    if (form.schedule_times.length === 0) {
      errors.schedule = t('wizard.errScheduleRequired')
    } else if (form.schedule_times.some((time) => !isValidClockTime(time))) {
      errors.schedule = t('wizard.errScheduleFormat')
    }
    if (form.days.length === 0) {
      errors.schedule_days = t('wizard.errDaysRequired')
    }
  } else {
    const interval = Number(form.interval_value)
    if (!Number.isInteger(interval) || interval <= 0) {
      errors.schedule = t('wizard.errInterval')
    }
    if (!['m', 'h', 'd'].includes(form.interval_unit)) {
      errors.schedule = t('wizard.errIntervalUnit')
    }
  }

  // 保留策略同样按任务类型校验，隐藏字段不产生不可见错误。
  if (form.type === 'full') {
    const keepCount = Number(form.keep_count)
    if (!Number.isInteger(keepCount) || keepCount < 0) {
      errors.keep_count = t('wizard.errKeepCount')
    }
  } else {
    const keepVersions = Number(form.keep_versions)
    if (!Number.isInteger(keepVersions) || keepVersions < 0) {
      errors.keep_versions = t('wizard.errKeepVersions')
    }
    const keepTime = form.keep_time.trim()
    if (keepTime !== '' && !KEEP_TIME_PATTERN.test(keepTime)) {
      errors.keep_time = t('wizard.errKeepTime')
    }
  }

  return { errors, firstStep: firstStepOf(errors) }
}

function firstStepOf(errors: FieldErrors): number {
  const fields = Object.keys(errors)
  if (fields.length === 0) return 0
  return fields.reduce((min, field) => Math.min(min, stepForField(field)), 3)
}

function isBlankValue(value: unknown): boolean {
  if (Array.isArray(value)) return value.length === 0
  if (value === null || value === undefined) return true
  return String(value).trim() === ''
}

function isBlankField(form: TaskForm, field: string): boolean {
  switch (field) {
    case 'name':
      return form.name.trim() === ''
    case 'id':
      return form.id.trim() === ''
    case 'target_path':
      return form.target_path.trim() === ''
    case 'source_path':
      return form.source_path.trim() === ''
    case 'compression_level':
      return isBlankValue(form.compression_level)
    case 'blocksize':
      return isBlankValue(form.blocksize_mb)
    case 'dblock_size':
      return isBlankValue(form.dblock_mb)
    case 'depth':
      return isBlankValue(form.depth)
    case 'schedule':
      return form.schedule_mode === 'fixed'
        ? form.schedule_times.length === 0 && form.schedule_time.trim() === ''
        : isBlankValue(form.interval_value)
    case 'schedule_days':
      return form.days.length === 0
    case 'keep_count':
      return isBlankValue(form.keep_count)
    case 'keep_versions':
      return isBlankValue(form.keep_versions)
    case 'keep_time':
      return form.keep_time.trim() === ''
    default:
      return false
  }
}

/** 当前任务类型下不会渲染的字段；切换类型时要清掉它们的旧错误。 */
export function hiddenFieldsForType(type: TaskType): string[] {
  return type === 'full'
    ? ['blocksize', 'dblock_size', 'keep_versions', 'keep_time']
    : ['keep_count']
}

function validPositive(value: number): boolean {
  return Number.isFinite(value) && value > 0
}

function validNonNegativeInteger(value: number): boolean {
  return Number.isInteger(Number(value)) && Number(value) >= 0
}

/**
 * 切换任务类型后把隐藏字段修正为合法默认值，避免 payload 带着旧的非法值
 * 被服务端拒绝，而错误字段在 UI 上又不可见。
 */
export function sanitizeTypeSpecificFields(form: TaskForm): string[] {
  const defaults = emptyForm()
  const fixed: string[] = []
  if (form.type === 'full') {
    const blocksize = Number(form.blocksize_mb)
    if (!validPositive(blocksize)) {
      form.blocksize_mb = defaults.blocksize_mb
      fixed.push('blocksize')
    }
    const dblock = Number(form.dblock_mb)
    if (!validPositive(dblock)) {
      form.dblock_mb = defaults.dblock_mb
      fixed.push('dblock_size')
    }
    if (!validNonNegativeInteger(form.keep_versions)) {
      form.keep_versions = defaults.keep_versions
      fixed.push('keep_versions')
    }
    const keepTime = form.keep_time.trim()
    if (keepTime !== '' && !KEEP_TIME_PATTERN.test(keepTime)) {
      form.keep_time = defaults.keep_time
      fixed.push('keep_time')
    }
  } else if (!validNonNegativeInteger(form.keep_count)) {
    form.keep_count = defaults.keep_count
    fixed.push('keep_count')
  }
  return fixed
}

/**
 * 实时校验：从全量错误中过滤掉“空字段”的必填错误，只保留用户已经填入但
 * 格式不合法的问题。调用方复用同一个 allErrors，避免重复执行 validateForm。
 */
export function liveErrorsFor(form: TaskForm, allErrors: FieldErrors): FieldErrors {
  const errors: FieldErrors = {}
  for (const [field, message] of Object.entries(allErrors)) {
    if (!isBlankField(form, field)) errors[field] = message
  }
  return errors
}
