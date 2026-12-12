import type { ActiveProgress } from '../api/types'
import { estimateETA, formatCoarseETA } from '../utils/format'

/**
 * 单个任务的 ETA 缓存状态。
 *
 * estimateETA 用累积平均速率，本身已足够稳定；缓存只解决两件事：
 * 1. 瞬时样本不足（任务刚启动、elapsed < 3s）时沿用上一次的有效值，避免文案在
 *    “计算中”和“剩余 X”之间来回跳；
 * 2. 任务重启（started_at 变化）时丢弃旧值。
 */
interface EtaState {
  /** 上一次的任务开始时刻；变化时视为任务重启。 */
  startedAt: string
  /** 该任务最近一次算出的有效剩余秒数，供瞬时速度缺失时沿用。 */
  seconds: number | null
}

export interface EtaCache {
  /** 返回可直接展示的 ETA 文案；任务暂停时返回“已暂停”。 */
  etaOf: (item: ActiveProgress, nowMs?: number) => string
  /** 清掉已不在运行的任务状态，确保下次启动不沿用旧值。 */
  prune: (activeTaskIDs: readonly string[]) => void
  /** 清空全部缓存（测试或连接重置时使用）。 */
  reset: () => void
}

/**
 * 创建一份 ETA 缓存。两个页面（主页任务列表与系统状态页）通过 useETA() 共享
 * 同一个实例，因此同一任务的暂停/恢复与“计算中”文案始终一致。
 */
export function createEtaCache(now: () => number = Date.now): EtaCache {
  const states = new Map<string, EtaState>()

  function etaOf(item: ActiveProgress, nowMs?: number): string {
    // 暂停期间后端不再推进 bytes_done，elapsed 继续增长会把 ETA 误算成“即将完成”。
    // 直接冻结文案，且不改动缓存状态，继续后沿用同一 started_at 正常重算。
    if (item.paused) return '已暂停'

    const seconds = estimateETA(
      item.started_at,
      item.bytes_done,
      item.bytes_total,
      item.files_done,
      item.files_total,
      nowMs ?? now(),
    )
    let state = states.get(item.task_id)
    if (state === undefined || state.startedAt !== item.started_at) {
      state = { startedAt: item.started_at, seconds: null }
      states.set(item.task_id, state)
    }
    if (seconds !== null) state.seconds = seconds
    // started_at 缺失（旧后端/mock）或 elapsed 太短时返回“计算中”，不报错。
    if (state.seconds === null) return '计算中'
    return formatCoarseETA(state.seconds)
  }

  function prune(activeTaskIDs: readonly string[]): void {
    const running = new Set(activeTaskIDs)
    for (const id of [...states.keys()]) {
      if (!running.has(id)) states.delete(id)
    }
  }

  function reset(): void {
    states.clear()
  }

  return { etaOf, prune, reset }
}

/** 应用级共享缓存：主页与系统状态页共用同一份状态。 */
const sharedEtaCache = createEtaCache()

export function useETA(): EtaCache {
  return sharedEtaCache
}
