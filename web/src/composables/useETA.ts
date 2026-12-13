import type { ActiveProgress } from '../api/types'
import { t } from '../i18n'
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
  /**
   * 复合缓存键对应的原始 task_id。prune 只拿到 task_id 列表，需要靠它把
   * 同一任务下的备份/恢复/导出条目一并清理。
   */
  taskID: string
  /** 上一次的任务开始时刻；变化时视为任务重启。 */
  startedAt: string
  /** 该任务最近一次算出的有效剩余秒数，供瞬时速度缺失时沿用。 */
  seconds: number | null
}

/**
 * 缓存键：备份、恢复、导出共用同一 task_id，单用 task_id 会互相覆盖 ETA。
 * 复合键把作业类型与作业编号纳入 key，使同一任务的多种作业各自独立。
 * 备份没有 job_id，回落空串，键形如 `backup||photos`。
 */
function cacheKeyOf(item: ActiveProgress): string {
  return `${item.kind || 'backup'}|${item.job_id || ''}|${item.task_id}`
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
    if (item.paused) return t('fmt.eta.paused')

    const seconds = estimateETA(
      item.started_at,
      item.bytes_done,
      item.bytes_total,
      item.files_done,
      item.files_total,
      nowMs ?? now(),
    )
    const key = cacheKeyOf(item)
    let state = states.get(key)
    if (state === undefined || state.startedAt !== item.started_at) {
      state = { taskID: item.task_id, startedAt: item.started_at, seconds: null }
      states.set(key, state)
    }
    if (seconds !== null) state.seconds = seconds
    // started_at 缺失（旧后端/mock）或 elapsed 太短时返回“计算中”，不报错。
    if (state.seconds === null) return t('fmt.eta.calculating')
    return formatCoarseETA(state.seconds)
  }

  /**
   * 按 task_id 清理。缓存键是复合键，无法直接按 task_id 比对，因此遍历时
   * 读取 EtaState.taskID 过滤：只要该条目的任务已不在运行，整条删除。
   * 接口保持接收 task_id 列表，主页任务列表无需改动。
   */
  function prune(activeTaskIDs: readonly string[]): void {
    const running = new Set(activeTaskIDs)
    for (const [key, state] of [...states.entries()]) {
      if (!running.has(state.taskID)) states.delete(key)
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
