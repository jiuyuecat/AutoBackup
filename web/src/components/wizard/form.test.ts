import { describe, expect, it } from 'vitest'
import type { TaskDTO } from '../../api/types'
import {
  addScheduleTime,
  emptyForm,
  formFromTask,
  formToPayload,
  isValidClockTime,
  normalizeScheduleTimes,
  removeScheduleTime,
} from './form'

function taskWithSchedule(schedule: string): TaskDTO {
  return {
    id: 'task-1',
    name: '测试任务',
    type: 'full',
    enabled: true,
    source_path: 'D:\\data',
    target_path: 'D:\\backup',
    depth: 0,
    schedule,
    schedule_days: 'all',
    compression_level: 6,
    auto_delete: true,
    keep_count: 5,
    keep_versions: 0,
    keep_time: '',
    blocksize: 1024 * 1024,
    dblock_size: 50 * 1024 * 1024,
    filters: [],
    created_at: '',
    updated_at: '',
    sort_order: 0,
    status: '',
    next_run: '',
    last_run: '',
    last_elapsed: '',
  }
}

describe('normalizeScheduleTimes', () => {
  it('去空白、去重并按 HH:MM 升序排序', () => {
    const cases: Array<{ input: string[]; expected: string[] }> = [
      { input: [], expected: [] },
      { input: ['08:00'], expected: ['08:00'] },
      { input: ['20:00', '08:00'], expected: ['08:00', '20:00'] },
      { input: [' 20:00 ', '08:00', '20:00'], expected: ['08:00', '20:00'] },
      { input: ['12:00', '00:30', '06:00', '00:30'], expected: ['00:30', '06:00', '12:00'] },
      { input: ['23:59', '00:00'], expected: ['00:00', '23:59'] },
    ]
    for (const { input, expected } of cases) {
      expect(normalizeScheduleTimes(input), JSON.stringify(input)).toEqual(expected)
    }
  })

  it('不修改传入数组', () => {
    const input = ['20:00', '08:00']
    normalizeScheduleTimes(input)
    expect(input).toEqual(['20:00', '08:00'])
  })
})

describe('isValidClockTime', () => {
  it('只接受 00:00-23:59 的 HH:MM 格式（允许首尾空白）', () => {
    const valid = ['00:00', '08:00', '09:05', '12:30', '23:59', ' 07:15 ']
    const invalid = ['', '0:00', '24:00', '23:60', '12:5', '12:005', '12-30', 'noon', '8:00']
    for (const value of valid) {
      expect(isValidClockTime(value), `valid: ${value}`).toBe(true)
    }
    for (const value of invalid) {
      expect(isValidClockTime(value), `invalid: ${value}`).toBe(false)
    }
  })
})

describe('addScheduleTime / removeScheduleTime', () => {
  it('新增合法时间后升序去重，并把输入框归一化为该时间', () => {
    const form = emptyForm()
    form.schedule_times = ['08:00']
    form.schedule_time = '20:00'
    expect(addScheduleTime(form)).toBe(true)
    expect(form.schedule_times).toEqual(['08:00', '20:00'])
    expect(form.schedule_time).toBe('20:00')
  })

  it('非法时间返回 false 且不改动列表', () => {
    const form = emptyForm()
    form.schedule_times = ['08:00']
    form.schedule_time = '25:00'
    expect(addScheduleTime(form)).toBe(false)
    expect(form.schedule_times).toEqual(['08:00'])
  })

  it('重复时间返回 false 且不重复插入', () => {
    const form = emptyForm()
    form.schedule_times = ['08:00']
    form.schedule_time = '08:00'
    expect(addScheduleTime(form)).toBe(false)
    expect(form.schedule_times).toEqual(['08:00'])
  })

  it('带空白的输入按 trim 后比较重复并归一化', () => {
    const form = emptyForm()
    form.schedule_times = ['08:00']
    form.schedule_time = ' 08:00 '
    expect(addScheduleTime(form)).toBe(false)
    form.schedule_time = ' 20:00 '
    expect(addScheduleTime(form)).toBe(true)
    expect(form.schedule_times).toEqual(['08:00', '20:00'])
    expect(form.schedule_time).toBe('20:00')
  })

  it('移除指定时间后其余项保持不变，移除不存在项无副作用', () => {
    const form = emptyForm()
    form.schedule_times = ['08:00', '20:00']
    removeScheduleTime(form, '08:00')
    expect(form.schedule_times).toEqual(['20:00'])
    removeScheduleTime(form, '12:00')
    expect(form.schedule_times).toEqual(['20:00'])
  })
})

describe('parseSchedule 往返（经 formFromTask / formToPayload）', () => {
  it('多时间点逗号串解析后序列化保持一致', () => {
    const cases: Array<{ schedule: string; expected: string }> = [
      { schedule: '08:00,20:00', expected: '08:00,20:00' },
      { schedule: '20:00,08:00', expected: '08:00,20:00' }, // 解析时升序规范化
      { schedule: ' 08:00 , 20:00 ', expected: '08:00,20:00' },
      { schedule: '08:00,08:00', expected: '08:00' }, // 去重
      { schedule: '06:00,12:30,23:59', expected: '06:00,12:30,23:59' },
      { schedule: '00:00', expected: '00:00' },
    ]
    for (const { schedule, expected } of cases) {
      const form = formFromTask(taskWithSchedule(schedule))
      expect(form.schedule_mode).toBe('fixed')
      expect(formToPayload(form).schedule, schedule).toBe(expected)
    }
  })

  it('间隔串解析为 interval 模式并原样序列化', () => {
    const cases: Array<{ schedule: string; value: number; unit: string }> = [
      { schedule: '6h', value: 6, unit: 'h' },
      { schedule: '30m', value: 30, unit: 'm' },
      { schedule: '2d', value: 2, unit: 'd' },
    ]
    for (const { schedule, value, unit } of cases) {
      const form = formFromTask(taskWithSchedule(schedule))
      expect(form.schedule_mode).toBe('interval')
      expect(form.interval_value).toBe(value)
      expect(form.interval_unit).toBe(unit)
      expect(formToPayload(form).schedule).toBe(schedule)
    }
  })

  it('非法/空计划回退为空固定时间列表', () => {
    for (const schedule of ['', '   ', 'not-a-schedule', '25:00,08:00']) {
      const form = formFromTask(taskWithSchedule(schedule))
      expect(form.schedule_mode).toBe('fixed')
      expect(form.schedule_times).toEqual([])
      expect(formToPayload(form).schedule).toBe('')
    }
  })
})
