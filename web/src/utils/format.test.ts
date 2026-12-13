import { beforeEach, describe, expect, it } from 'vitest'
import { setLocale } from '../i18n'
import {
  estimateETA,
  formatCoarseETA,
  formatDuration,
  phaseLabel,
  simplifyWarning,
  statusInfo,
  typeLabel,
} from './format'

// 这些用例断言中文输出，固定为 zh-CN，避免受浏览器/Node navigator 语言影响。
beforeEach(() => {
  setLocale('zh-CN')
})

describe('formatDuration', () => {
  it('按表驱动规则格式化时长', () => {
    const cases: Array<{ input: number | null | undefined; expected: string }> = [
      { input: null, expected: '—' },
      { input: undefined, expected: '—' },
      { input: Number.NaN, expected: '—' },
      { input: Number.POSITIVE_INFINITY, expected: '—' },
      { input: 0, expected: '—' },
      { input: -5, expected: '—' },
      { input: 1, expected: '1秒' },
      { input: 0.2, expected: '1秒' }, // 向上取整，避免剩余时间被低估到 0
      { input: 59.9, expected: '1分0秒' }, // 先向上取整到 60 秒，再走“分秒”分支
      { input: 60, expected: '1分0秒' },
      { input: 61, expected: '1分1秒' },
      { input: 90, expected: '1分30秒' },
      { input: 3599, expected: '59分59秒' },
      { input: 3600, expected: '1小时' },
      { input: 3661, expected: '1小时1分' },
      { input: 7200, expected: '2小时' },
    ]
    for (const { input, expected } of cases) {
      expect(formatDuration(input), `formatDuration(${String(input)})`).toBe(expected)
    }
  })
})

describe('formatCoarseETA', () => {
  it('非正数与非法值显示“即将完成”', () => {
    const cases: Array<number | null | undefined> = [null, undefined, Number.NaN, Number.NEGATIVE_INFINITY, 0, -1]
    for (const input of cases) {
      expect(formatCoarseETA(input), `formatCoarseETA(${String(input)})`).toBe('即将完成')
    }
  })

  it('不足 1 分钟显示“大约 X 秒”，并按 5 秒量化向上取整', () => {
    const cases: Array<{ input: number; expected: string }> = [
      { input: 1, expected: '大约 5 秒' },
      { input: 4, expected: '大约 5 秒' },
      { input: 5, expected: '大约 5 秒' },
      { input: 6, expected: '大约 10 秒' },
      { input: 54, expected: '大约 55 秒' },
      { input: 55, expected: '大约 55 秒' },
    ]
    for (const { input, expected } of cases) {
      expect(formatCoarseETA(input), `formatCoarseETA(${input})`).toBe(expected)
    }
  })

  it('覆盖 59/60/61 秒边界与 5 秒量化', () => {
    const cases: Array<{ input: number; expected: string }> = [
      { input: 56, expected: '剩余 1分0秒' }, // ceil(56/5)*5 = 60
      { input: 59, expected: '剩余 1分0秒' }, // ceil(59/5)*5 = 60
      { input: 60, expected: '剩余 1分0秒' },
      { input: 61, expected: '剩余 1分5秒' }, // ceil(61/5)*5 = 65
      { input: 64, expected: '剩余 1分5秒' },
      { input: 65, expected: '剩余 1分5秒' },
      { input: 66, expected: '剩余 1分10秒' },
    ]
    for (const { input, expected } of cases) {
      expect(formatCoarseETA(input), `formatCoarseETA(${input})`).toBe(expected)
    }
  })

  it('超过 1 小时只显示到分钟', () => {
    const cases: Array<{ input: number; expected: string }> = [
      { input: 3600, expected: '剩余 1小时' },
      { input: 3660, expected: '剩余 1小时1分' },
      { input: 3599, expected: '剩余 1小时' }, // ceil 到 3600
      { input: 7200, expected: '剩余 2小时' },
      { input: 7260, expected: '剩余 2小时1分' },
    ]
    for (const { input, expected } of cases) {
      expect(formatCoarseETA(input), `formatCoarseETA(${input})`).toBe(expected)
    }
  })
})

describe('estimateETA', () => {
  // 统一基准：任务开始于 2026-12-12T10:00:00Z，当前时间 = 开始 + 60s。
  const startedAt = '2026-12-12T10:00:00Z'
  const nowMs = Date.parse(startedAt) + 60_000

  it('按表驱动规则融合字节/文件两个维度的累积平均 ETA（取 max 避免低估）', () => {
    const cases: Array<{
      name: string
      bytesDone: number
      bytesTotal: number
      filesDone: number
      filesTotal: number
      expected: number | null
    }> = [
      {
        name: '字节慢但文件快：取字节 ETA（避免低估，宁可高估）',
        bytesDone: 100,
        bytesTotal: 1000,
        filesDone: 90,
        filesTotal: 100,
        expected: (1000 - 100) / (100 / 60), // 文件约 6.67s，字节约 540s → 取 540s
      },
      {
        name: '两者一致：任一维度结果相同',
        bytesDone: 300,
        bytesTotal: 3000,
        filesDone: 3,
        filesTotal: 30,
        expected: 540, // (3000-300)/(300/60) = 540；(30-3)/(3/60) = 540
      },
      {
        name: '字节快但文件慢：取文件 ETA（避免低估，宁可高估）',
        bytesDone: 900,
        bytesTotal: 1000,
        filesDone: 1,
        filesTotal: 100,
        expected: (100 - 1) / (1 / 60), // 字节约 6.67s，文件约 5940s → 取 5940s
      },
      {
        name: '字节已完成、文件未完成：已完成维度不参与，取文件 ETA',
        bytesDone: 500,
        bytesTotal: 500,
        filesDone: 50,
        filesTotal: 100,
        expected: 60, // (100-50)/(50/60) = 60，而不是误报 0
      },
      {
        name: '文件已完成、字节未完成：取字节 ETA',
        bytesDone: 100,
        bytesTotal: 1000,
        filesDone: 10,
        filesTotal: 10,
        expected: 540, // (1000-100)/(100/60) = 540
      },
      { name: '两者都已完成：0', bytesDone: 10, bytesTotal: 10, filesDone: 10, filesTotal: 10, expected: 0 },
      { name: '总量为 0 且进度为 0：样本不足，返回 null', bytesDone: 0, bytesTotal: 0, filesDone: 0, filesTotal: 0, expected: null },
      { name: '总量未知（0）但有文件进度：仅按文件维度估算', bytesDone: 0, bytesTotal: 0, filesDone: 30, filesTotal: 100, expected: 140 },
    ]
    for (const item of cases) {
      const got = estimateETA(
        startedAt,
        item.bytesDone,
        item.bytesTotal,
        item.filesDone,
        item.filesTotal,
        nowMs,
      )
      if (item.expected === null) {
        expect(got, item.name).toBeNull()
      } else {
        expect(got, item.name).toBeCloseTo(item.expected, 6)
      }
    }
  })

  it('elapsed 不足 3 秒返回 null，避免刚启动就给出离谱数字', () => {
    const at = (nowMs: number) => estimateETA(startedAt, 100, 1000, 10, 100, nowMs)
    expect(at(Date.parse(startedAt) + 1000)).toBeNull()
    expect(at(Date.parse(startedAt) + 2999)).toBeNull()
    expect(at(Date.parse(startedAt) + 3000)).not.toBeNull()
  })

  it('started_at 缺失或非法、nowMs 非法时返回 null', () => {
    expect(estimateETA('', 100, 1000, 10, 100, nowMs)).toBeNull()
    expect(estimateETA('not-a-date', 100, 1000, 10, 100, nowMs)).toBeNull()
    expect(estimateETA(startedAt, 100, 1000, 10, 100, Number.NaN)).toBeNull()
  })
})

describe('simplifyWarning', () => {
  it('把四类 IO 短因映射为中文并保留“跳过”前缀', () => {
    const cases: Array<{ raw: string; expectedText: string }> = [
      {
        raw: '跳过文件 D:\\data\\a.txt：open D:\\data\\a.txt: The process cannot access the file because another process has locked a portion of the file',
        expectedText: '跳过 a.txt：文件被其他程序占用',
      },
      {
        raw: '跳过文件 D:\\data\\b.txt：ERROR_SHARING_VIOLATION',
        expectedText: '跳过 b.txt：文件被其他程序占用',
      },
      {
        raw: '跳过文件 D:\\data\\c.txt：open D:\\data\\c.txt: Access is denied',
        expectedText: '跳过 c.txt：没有读取权限',
      },
      {
        raw: '跳过目录 D:\\data\\dir：stat D:\\data\\dir: permission denied',
        expectedText: '跳过 dir：没有读取权限',
      },
      {
        raw: '跳过文件 D:\\data\\d.txt：open D:\\data\\d.txt: The system cannot find the file specified',
        expectedText: '跳过 d.txt：文件不存在',
      },
      {
        raw: '跳过文件 D:\\data\\e.txt：read D:\\data\\e.txt: no such file or directory',
        expectedText: '跳过 e.txt：文件不存在',
      },
      {
        raw: '跳过文件 D:\\data\\f.txt：读取失败',
        expectedText: '跳过 f.txt：读取失败',
      },
      {
        raw: '跳过特殊文件 /dev/null：permission denied',
        expectedText: '跳过 null：没有读取权限',
      },
    ]
    for (const { raw, expectedText } of cases) {
      const result = simplifyWarning(raw)
      expect(result.text, raw).toBe(expectedText)
      expect(result.original, raw).toBe(raw)
      expect(result.simplified, raw).toBe(true)
    }
  })

  it('读取源文件失败格式映射为短因', () => {
    const cases: Array<{ raw: string; expectedText: string }> = [
      {
        raw: '读取源文件 world/session.lock 失败: open world/session.lock: Access is denied',
        expectedText: '跳过 world/session.lock：没有读取权限',
      },
      {
        raw: '读取源文件 world/level.dat 失败: ERROR_FILE_NOT_FOUND',
        expectedText: '跳过 world/level.dat：文件不存在',
      },
    ]
    for (const { raw, expectedText } of cases) {
      expect(simplifyWarning(raw).text, raw).toBe(expectedText)
    }
  })

  it('业务警告（无 IO 特征）保持原文且不标记简化', () => {
    const cases: string[] = [
      '仅校验模式：没有修改任何卷或索引库',
      '发现 3 个未记录卷',
      '索引重建完成',
      '',
      '   ',
    ]
    for (const raw of cases) {
      const result = simplifyWarning(raw)
      expect(result.text, raw).toBe(raw.trim())
      expect(result.original, raw).toBe(raw.trim())
      expect(result.simplified, raw).toBe(false)
    }
  })

  it('相对路径保留目录层级便于定位', () => {
    const result = simplifyWarning('跳过文件 world/session.lock：读取失败')
    expect(result.text).toBe('跳过 world/session.lock：读取失败')
  })
})

describe('切换语言后即时生效', () => {
  it('statusInfo / typeLabel / phaseLabel 输出英文', () => {
    setLocale('en')
    expect(statusInfo('running').label).toBe('Running')
    expect(statusInfo('no_changes').label).toBe('No changes')
    expect(typeLabel('incremental')).toBe('Incremental')
    expect(phaseLabel('cleanup')).toBe('Cleaning unrecorded volumes')
  })

  it('时长、ETA 与警告短因输出英文', () => {
    setLocale('en')
    expect(formatDuration(3661)).toBe('1h 1m')
    expect(formatCoarseETA(10)).toBe('About 10s')
    expect(formatCoarseETA(0)).toBe('Almost done')
    const result = simplifyWarning(
      '跳过文件 D:\\data\\a.txt：open D:\\data\\a.txt: Access is denied',
    )
    expect(result.text).toBe('Skipped a.txt: No read permission')
  })
})
