import { describe, expect, it } from 'vitest'
import { setLocale } from '../i18n'
import {
  activeDisplayName,
  activeKeyOf,
  activeKindOf,
  normalizeActive,
  normalizeImportResult,
  normalizeLogEntry,
  normalizeSnapshot,
  normalizeTask,
  normalizeVersion,
} from './client'
import type { TaskDTO } from './types'

describe('normalizeActive', () => {
  it('完整字段原样保留', () => {
    const raw = {
      task_id: 'photos',
      phase: 'compressing',
      files_total: 120,
      files_done: 30,
      bytes_total: 4096,
      bytes_done: 1024,
      current_file: 'a/b.jpg',
      read_speed: 10,
      write_speed: 5,
      output_path: 'D:\\backup\\x.zip',
      started_at: '2026-12-12T01:02:03Z',
      paused: true,
      kind: 'restore',
      job_id: 'restore-1',
    }
    expect(normalizeActive(raw)).toEqual(raw)
  })

  it('缺失字段按空值/0 处理，paused 只接受严格 true', () => {
    expect(normalizeActive({})).toEqual({
      task_id: '',
      phase: '',
      files_total: 0,
      files_done: 0,
      bytes_total: 0,
      bytes_done: 0,
      current_file: '',
      read_speed: 0,
      write_speed: 0,
      output_path: '',
      started_at: '',
      paused: false,
      kind: '',
      job_id: '',
    })
    expect(normalizeActive({ paused: 'true' }).paused).toBe(false)
    expect(normalizeActive({ paused: 1 }).paused).toBe(false)
  })

  it('kind/job_id 缺失或非字符串时补空串', () => {
    const item = normalizeActive({ task_id: 'a', kind: null, job_id: 12 })
    expect(item.kind).toBe('')
    expect(item.job_id).toBe('')
  })

  it('非对象输入不抛错', () => {
    expect(normalizeActive(null).task_id).toBe('')
    expect(normalizeActive([1, 2]).task_id).toBe('')
    expect(normalizeActive('x').paused).toBe(false)
  })

  it('数字字段接受数字字符串，非法值归零', () => {
    const item = normalizeActive({ bytes_done: '2048', bytes_total: 'abc' })
    expect(item.bytes_done).toBe(2048)
    expect(item.bytes_total).toBe(0)
  })
})

describe('activeKindOf', () => {
  it('空串与未知值按备份处理', () => {
    expect(activeKindOf({})).toBe('backup')
    expect(activeKindOf({ kind: '' })).toBe('backup')
    expect(activeKindOf({ kind: 'weird' })).toBe('backup')
  })

  it('restore/export 原样返回', () => {
    expect(activeKindOf({ kind: 'restore' })).toBe('restore')
    expect(activeKindOf({ kind: 'export' })).toBe('export')
  })
})

describe('activeDisplayName', () => {
  it('备份保持任务名，恢复/导出加中文前缀', () => {
    setLocale('zh-CN')
    expect(activeDisplayName('backup', '照片')).toBe('照片')
    expect(activeDisplayName('restore', '照片')).toBe('恢复 · 照片')
    expect(activeDisplayName('export', '照片')).toBe('导出 · 照片')
  })
})

describe('activeKeyOf', () => {
  it('备份用 task_id，恢复/导出优先用 job_id', () => {
    const active = (raw: Record<string, unknown>) => activeKeyOf(normalizeActive(raw))
    expect(active({ task_id: 'a', kind: '', job_id: '' })).toBe('backup:a')
    expect(active({ task_id: 'a', kind: 'restore', job_id: 'r1' })).toBe('restore:r1')
    expect(active({ task_id: 'a', kind: 'export', job_id: '' })).toBe('export:a')
  })
})

describe('normalizeSnapshot', () => {
  it('完整快照归一化 active 并保留其余字段', () => {
    const snapshot = normalizeSnapshot({
      tasks: [{ id: 'a' }],
      active: [{ task_id: 'a', paused: true }],
      logs: [{ time: '01:00:00', level: 'INFO', msg: 'hi' }],
      warnings: ['w1'],
      notices: [
        { text: 'w1', level: 'warn' },
        { text: 'done', level: 'info' },
      ],
      message: 'done',
      error_count: 2,
      warning_count: 1,
    })
    expect(snapshot.tasks).toHaveLength(1)
    expect(snapshot.active[0].task_id).toBe('a')
    expect(snapshot.active[0].paused).toBe(true)
    expect(snapshot.logs).toHaveLength(1)
    expect(snapshot.warnings).toEqual(['w1'])
    expect(snapshot.notices).toEqual([
      { text: 'w1', level: 'warn' },
      { text: 'done', level: 'info' },
    ])
    expect(snapshot.message).toBe('done')
    expect(snapshot.error_count).toBe(2)
    expect(snapshot.warning_count).toBe(1)
  })

  it('非数组字段退化为空数组，非法计数归零', () => {
    const snapshot = normalizeSnapshot({
      tasks: 'oops',
      active: null,
      logs: {},
      warnings: 5,
      notices: 'nope',
      message: 42,
      error_count: 'x',
      warning_count: Number.NaN,
    })
    expect(snapshot).toEqual({
      tasks: [],
      active: [],
      logs: [],
      warnings: [],
      notices: [],
      message: '',
      error_count: 0,
      warning_count: 0,
    })
  })

  it('通知 Text 为空时丢弃，未知级别按 info 处理', () => {
    const snapshot = normalizeSnapshot({
      notices: [
        { text: '', level: 'warn' },
        { text: 'x', level: 'weird' },
        { text: 'y', level: 'error' },
      ],
    })
    expect(snapshot.notices).toEqual([
      { text: 'x', level: 'info' },
      { text: 'y', level: 'error' },
    ])
  })

  it('显式 info 级别原样保留，供顶部“通知”计数使用', () => {
    const snapshot = normalizeSnapshot({
      notices: [
        { text: '[导出] 作业 a 完成', level: 'info' },
        { text: '磁盘接近满', level: 'warn' },
      ],
    })
    expect(snapshot.notices).toEqual([
      { text: '[导出] 作业 a 完成', level: 'info' },
      { text: '磁盘接近满', level: 'warn' },
    ])
    // 计数口径与组件一致：info 与 warn/error 互斥。
    expect(snapshot.notices.filter((n) => n.level === 'info')).toHaveLength(1)
    expect(snapshot.notices.filter((n) => n.level !== 'info')).toHaveLength(1)
  })

  it('非对象输入返回空快照', () => {
    expect(normalizeSnapshot(null).tasks).toEqual([])
    expect(normalizeSnapshot(undefined).active).toEqual([])
  })
})

describe('normalizeLogEntry', () => {
  it('time/msg 都为空时丢弃', () => {
    expect(normalizeLogEntry({})).toBeNull()
    expect(normalizeLogEntry({ level: 'INFO' })).toBeNull()
    expect(normalizeLogEntry(null)).toBeNull()
  })

  it('级别缺失按 info，空 date 不输出字段', () => {
    const entry = normalizeLogEntry({ time: '01:02:03', msg: 'x' })
    expect(entry).toEqual({ time: '01:02:03', level: 'info', msg: 'x' })
    expect(entry !== null && 'date' in entry).toBe(false)
  })

  it('带 date 时保留', () => {
    expect(normalizeLogEntry({ time: 't', msg: 'm', date: '2026-12-12' })).toEqual({
      time: 't',
      level: 'info',
      msg: 'm',
      date: '2026-12-12',
    })
  })
})

describe('normalizeVersion', () => {
  it('增量版本要求正整数 id', () => {
    expect(normalizeVersion({ kind: 'incremental', id: 0 })).toBeNull()
    expect(normalizeVersion({ kind: 'incremental', id: -1 })).toBeNull()
    expect(normalizeVersion({ kind: 'incremental', id: 3 })).toEqual({
      kind: 'incremental',
      id: 3,
      timestamp: '',
      display: '',
      file_count: 0,
      total_size: 0,
      source_os: '',
    })
  })

  it('全量版本要求非空 name', () => {
    expect(normalizeVersion({ kind: 'full', name: '' })).toBeNull()
    expect(normalizeVersion({ kind: 'full', name: 'a.zip', size: 10 })).toEqual({
      kind: 'full',
      name: 'a.zip',
      size: 10,
      mtime: '',
    })
  })

  it('未知 kind 返回 null', () => {
    expect(normalizeVersion({ kind: 'other', name: 'x' })).toBeNull()
  })
})

describe('normalizeTask', () => {
  it('filters 非数组时补空数组，schedule_days 空值补 all', () => {
    const raw = { id: 'a', filters: null, schedule_days: '' } as unknown as TaskDTO
    const task = normalizeTask(raw)
    expect(task.filters).toEqual([])
    expect(task.schedule_days).toBe('all')
  })

  it('已有 filters 时原样保留', () => {
    const filters = [{ kind: 'exclude' as const, pattern: '\\.tmp$' }]
    const task = normalizeTask({ filters, schedule_days: '1,2' } as unknown as TaskDTO)
    expect(task.filters).toBe(filters)
    expect(task.schedule_days).toBe('1,2')
  })
})

describe('normalizeImportResult', () => {
  it('保留 created/updated，未知 action 归为 created', () => {
    const result = normalizeImportResult({
      imported: [
        { id: 'a', action: 'created' },
        { id: 'b', action: 'updated' },
        { id: 'c', action: 'weird' },
        { id: '', action: 'created' },
      ],
      errors: [{ id: 'd', error: 'bad' }, { id: 'e', error: '' }, { error: 'no-id' }],
    })
    expect(result.imported).toEqual([
      { id: 'a', action: 'created' },
      { id: 'b', action: 'updated' },
      { id: 'c', action: 'created' },
    ])
    expect(result.errors).toEqual([
      { id: 'd', error: 'bad' },
      { id: '', error: 'no-id' },
    ])
  })

  it('非数组输入返回空结果', () => {
    expect(normalizeImportResult({ imported: 'x', errors: null })).toEqual({
      imported: [],
      errors: [],
    })
    expect(normalizeImportResult(null)).toEqual({ imported: [], errors: [] })
  })
})
