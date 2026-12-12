import { describe, expect, it } from 'vitest'
import { createEtaCache } from './useETA'
import type { ActiveProgress } from '../api/types'

const START = '2026-12-12T00:00:00Z'
const START_MS = Date.parse(START)

function active(overrides: Partial<ActiveProgress> = {}): ActiveProgress {
  return {
    task_id: 'photos',
    phase: 'compressing',
    files_total: 0,
    files_done: 0,
    bytes_total: 0,
    bytes_done: 0,
    current_file: '',
    read_speed: 0,
    write_speed: 0,
    output_path: '',
    started_at: START,
    paused: false,
    ...overrides,
  }
}

describe('useETA 缓存', () => {
  it('elapsed 不足观察窗口时显示“计算中”', () => {
    const cache = createEtaCache(() => START_MS + 1000)
    expect(cache.etaOf(active({ bytes_total: 100, bytes_done: 10 }))).toBe('计算中')
  })

  it('有有效样本后按累积平均估算并粗粒度展示', () => {
    const cache = createEtaCache(() => START_MS + 10_000)
    // 10 秒完成 50/100 字节：剩余 50 字节，速率 5 B/s，ETA 10 秒。
    expect(cache.etaOf(active({ bytes_total: 100, bytes_done: 50 }))).toBe('大约 10 秒')
  })

  it('暂停时冻结为“已暂停”，且不污染缓存', () => {
    const cache = createEtaCache(() => START_MS + 10_000)
    expect(cache.etaOf(active({ bytes_total: 100, bytes_done: 50 }))).toBe('大约 10 秒')
    // 暂停期间 elapsed 继续增长，但不应重算；恢复后沿用同一 started_at。
    expect(
      cache.etaOf(active({ bytes_total: 100, bytes_done: 50, paused: true })),
    ).toBe('已暂停')
    expect(cache.etaOf(active({ bytes_total: 100, bytes_done: 50 }))).toBe('大约 10 秒')
  })

  it('瞬时样本无效时沿用上一次有效值', () => {
    const cache = createEtaCache(() => START_MS + 10_000)
    expect(cache.etaOf(active({ bytes_total: 100, bytes_done: 50 }))).toBe('大约 10 秒')
    // 总量未知（扫描阶段）不产生新样本，沿用缓存。
    expect(cache.etaOf(active({ bytes_total: 0, bytes_done: 0 }))).toBe('大约 10 秒')
  })

  it('started_at 变化视为任务重启，丢弃旧值', () => {
    const cache = createEtaCache(() => START_MS + 10_000)
    expect(cache.etaOf(active({ bytes_total: 100, bytes_done: 50 }))).toBe('大约 10 秒')
    const restarted = active({
      started_at: new Date(START_MS + 9_000).toISOString(),
      bytes_total: 100,
      bytes_done: 0,
    })
    expect(cache.etaOf(restarted)).toBe('计算中')
  })

  it('prune 清理已结束任务，reset 清空全部缓存', () => {
    const cache = createEtaCache(() => START_MS + 10_000)
    expect(cache.etaOf(active({ bytes_total: 100, bytes_done: 50 }))).toBe('大约 10 秒')
    cache.prune(['other'])
    expect(cache.etaOf(active({ bytes_total: 0, bytes_done: 0 }))).toBe('计算中')

    expect(cache.etaOf(active({ bytes_total: 100, bytes_done: 50 }))).toBe('大约 10 秒')
    cache.reset()
    expect(cache.etaOf(active({ bytes_total: 0, bytes_done: 0 }))).toBe('计算中')
  })

  it('started_at 缺失时始终“计算中”，不写入缓存', () => {
    const cache = createEtaCache(() => START_MS + 10_000)
    expect(cache.etaOf(active({ started_at: '', bytes_total: 100, bytes_done: 50 }))).toBe(
      '计算中',
    )
    expect(cache.etaOf(active({ started_at: '', bytes_total: 100, bytes_done: 50 }))).toBe(
      '计算中',
    )
  })

  it('已完成时返回“即将完成”', () => {
    const cache = createEtaCache(() => START_MS + 10_000)
    expect(cache.etaOf(active({ bytes_total: 100, bytes_done: 100 }))).toBe('即将完成')
  })
})
