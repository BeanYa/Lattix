import { afterEach, describe, expect, it, vi } from 'vitest'

import type { TrafficStatGranularity } from '@/lib/types'

// useTrafficStats 使用 useState/useRef/useCallback/useEffect：以最小状态表 + 副作用表
// 替代 React 渲染器，在无 DOM 的 node 环境驱动 hook（先例：use-chain-form.test.ts）。
/* eslint-disable react-hooks/rules-of-hooks -- 测试以手动"渲染"循环调用 hook，无 React 渲染器可用 */
const h = vi.hoisted(() => {
  const states: unknown[] = []
  const refs: Array<{ current: unknown }> = []
  const effects: Array<{ deps?: unknown[]; cleanup?: () => void }> = []
  let stateCursor = 0
  let refCursor = 0
  let effectCursor = 0
  let pollingArmed = true
  let pollingLoad: ((silent?: boolean, signal?: AbortSignal) => Promise<unknown>) | null = null
  const overview = {
    today: { up: 11, down: 22 },
    today_prev: { up: 1, down: 2 },
    month: { up: 110, down: 220 },
    month_prev: { up: 10, down: 20 },
    agents_online: 2,
    agents_total: 3,
    top_servers: [],
    top_users: [],
  }
  const points = [
    { ts: 1, up: 10, down: 20 },
    { ts: 2, up: 30, down: 40 },
  ]
  const servers = [
    {
      id: 1,
      alias: 'edge-a',
      connection_state: 'online',
      traffic_plan: { quota_bytes: 100, used_bytes: 40 },
    },
    {
      id: 2,
      alias: 'edge-b',
      connection_state: 'offline',
      traffic_plan: { quota_bytes: null, used_bytes: 10 },
    },
  ]
  return {
    states,
    overview,
    points,
    serverList: servers,
    beginRender: () => {
      stateCursor = 0
      refCursor = 0
      effectCursor = 0
    },
    reset: () => {
      states.length = 0
      refs.length = 0
      effects.length = 0
      pollingArmed = true
      pollingLoad = null
    },
    runPolling: (silent: boolean, signal?: AbortSignal) => pollingLoad?.(silent, signal),
    useState: (init: unknown) => {
      const i = stateCursor++
      if (i >= states.length) {
        states.push(typeof init === 'function' ? (init as () => unknown)() : init)
      }
      return [
        states[i],
        (next: unknown) => {
          states[i] =
            typeof next === 'function' ? (next as (prev: unknown) => unknown)(states[i]) : next
        },
      ] as const
    },
    useRef: (init: unknown) => {
      const i = refCursor++
      if (i >= refs.length) refs.push({ current: init })
      return refs[i]
    },
    useCallback: <T>(fn: T): T => fn,
    useEffect: (effect: () => void | (() => void), deps?: readonly unknown[]) => {
      const i = effectCursor++
      const prev = effects[i]
      const prevDeps = prev?.deps
      const changed =
        prev === undefined ||
        prevDeps === undefined ||
        deps === undefined ||
        deps.length !== prevDeps.length ||
        deps.some((d, j) => !Object.is(d, prevDeps[j]))
      if (changed) {
        if (prev?.cleanup) prev.cleanup()
        const cleanup = effect()
        effects[i] = { deps: deps ? [...deps] : undefined, cleanup: cleanup ?? undefined }
      }
    },
    // 真实 usePolling 挂载即全量 load 一次（非 silent）后 60s 定时静默刷新；
    // node 环境无 window 定时器，mock 为仅挂载触发一次。
    usePolling: (load: (silent?: boolean, signal?: AbortSignal) => Promise<unknown>) => {
      pollingLoad = load
      if (!pollingArmed) return
      pollingArmed = false
      void load(false)
    },
    statsTrafficOverview: vi.fn(async () => overview),
    statsTrafficSeries: vi.fn(
      async (_p: {
        dim: 'fleet' | 'server' | 'user'
        granularity: TrafficStatGranularity
        from?: number
        to?: number
      }) => points,
    ),
    statsErrorsSummary: vi.fn(async () => ({ today_error_count: 3 })),
    servers: vi.fn(async () => servers),
  }
})

vi.mock('react', () => ({
  useState: h.useState,
  useRef: h.useRef,
  useCallback: h.useCallback,
  useEffect: h.useEffect,
}))
vi.mock('@/lib/use-polling', () => ({ usePolling: h.usePolling }))
vi.mock('@/lib/api', () => ({
  api: {
    statsTrafficOverview: h.statsTrafficOverview,
    statsTrafficSeries: h.statsTrafficSeries,
    statsErrorsSummary: h.statsErrorsSummary,
    servers: h.servers,
  },
  errorMessage: (err: unknown) => String(err),
}))

import { trafficSeriesWindow, useTrafficStats } from './use-traffic-stats'

const NOW = new Date(2026, 9, 15, 14, 0).getTime()
const HOUR = 3_600_000
const DAY = 86_400_000
// 窗口计算内部用 ms，出口契约为 Unix 秒：期望值统一以 sec() 换算。
const sec = (ms: number) => Math.floor(ms / 1000)

type Controller = ReturnType<typeof useTrafficStats>

function setup(onError: (msg: string) => void = () => {}) {
  h.reset()
  h.statsTrafficOverview.mockClear()
  h.statsTrafficSeries.mockClear()
  h.statsErrorsSummary.mockClear()
  h.servers.mockClear()
  let controller!: Controller
  const render = () => {
    h.beginRender()
    controller = useTrafficStats({ onError })
  }
  render()
  // 异步回包写入状态后需再渲染一次，控制器快照才能取到新状态（模拟 React 重渲染）。
  const settle = async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0))
    render()
  }
  return {
    get controller() {
      return controller
    },
    settle,
    act(fn: (c: Controller) => void) {
      fn(controller)
      render()
    },
  }
}

afterEach(() => {
  vi.restoreAllMocks()
})

describe('trafficSeriesWindow', () => {
  it('各粒度窗口：5m/15m→6h、1h→24h、day→30d、month→365d（Unix 秒）', () => {
    expect(trafficSeriesWindow('5m', NOW)).toEqual({ from: sec(NOW - 6 * HOUR), to: sec(NOW) })
    expect(trafficSeriesWindow('15m', NOW)).toEqual({ from: sec(NOW - 6 * HOUR), to: sec(NOW) })
    expect(trafficSeriesWindow('1h', NOW)).toEqual({ from: sec(NOW - 24 * HOUR), to: sec(NOW) })
    expect(trafficSeriesWindow('day', NOW)).toEqual({ from: sec(NOW - 30 * DAY), to: sec(NOW) })
    expect(trafficSeriesWindow('month', NOW)).toEqual({ from: sec(NOW - 365 * DAY), to: sec(NOW) })
  })

  it('缺省 now 取当前时间（Unix 秒）', () => {
    const before = Date.now()
    const window = trafficSeriesWindow('1h')
    const after = Date.now()
    expect(window.to).toBeGreaterThanOrEqual(sec(before))
    expect(window.to).toBeLessThanOrEqual(sec(after))
    expect(window.to - window.from).toBe(24 * 3600)
  })
})

describe('useTrafficStats', () => {
  it('初始加载：overview+errors+servers 各一次；series 取 fleet/1h 与 24h 窗口并落地状态', async () => {
    vi.spyOn(Date, 'now').mockReturnValue(NOW)
    const t = setup()
    expect(t.controller.overview).toBeNull()
    expect(t.controller.errors).toBeNull()
    expect(t.controller.servers).toEqual([])
    expect(t.controller.loading).toBe(true)
    await t.settle()
    expect(h.statsTrafficOverview).toHaveBeenCalledOnce()
    expect(h.statsErrorsSummary).toHaveBeenCalledOnce()
    expect(h.servers).toHaveBeenCalledOnce()
    expect(h.statsTrafficSeries).toHaveBeenCalledOnce()
    expect(h.statsTrafficSeries.mock.calls[0][0]).toEqual({
      dim: 'fleet',
      granularity: '1h',
      from: sec(NOW - 24 * HOUR),
      to: sec(NOW),
    })
    expect(t.controller.overview).toEqual(h.overview)
    expect(t.controller.errors).toEqual({ today_error_count: 3 })
    expect(t.controller.servers).toEqual(h.serverList)
    expect(t.controller.points).toEqual(h.points)
    expect(t.controller.granularity).toBe('1h')
    expect(t.controller.loading).toBe(false)
  })

  it('setGranularity("day")：仅 series 以 day/30d 窗口重拉，overview 轮询不重启', async () => {
    vi.spyOn(Date, 'now').mockReturnValue(NOW)
    const t = setup()
    await t.settle()
    h.statsTrafficSeries.mockClear()
    h.statsTrafficOverview.mockClear()
    t.act((c) => c.setGranularity('day'))
    await t.settle()
    expect(t.controller.granularity).toBe('day')
    expect(h.statsTrafficSeries).toHaveBeenCalledOnce()
    expect(h.statsTrafficSeries.mock.calls[0][0]).toEqual({
      dim: 'fleet',
      granularity: 'day',
      from: sec(NOW - 30 * DAY),
      to: sec(NOW),
    })
    expect(h.statsTrafficOverview).not.toHaveBeenCalled()
    expect(t.controller.points).toEqual(h.points)
  })

  it('overview/errors 请求透传 signal 与 display：静默轮询不触发 AppShell 加载条', async () => {
    vi.spyOn(Date, 'now').mockReturnValue(NOW)
    const t = setup()
    await t.settle()
    expect(h.statsTrafficOverview).toHaveBeenCalledWith(
      expect.objectContaining({ display: 'foreground', signal: undefined }),
    )
    h.statsTrafficOverview.mockClear()
    h.statsErrorsSummary.mockClear()
    h.servers.mockClear()

    const controller = new AbortController()
    const result = await h.runPolling(true, controller.signal)
    expect(result).toBe(true)
    expect(h.statsTrafficOverview).toHaveBeenCalledWith(
      expect.objectContaining({ display: 'silent', signal: controller.signal }),
    )
    expect(h.statsErrorsSummary).toHaveBeenCalledWith(
      expect.objectContaining({ display: 'silent', signal: controller.signal }),
    )
    expect(h.servers).toHaveBeenCalledWith(
      expect.objectContaining({ display: 'silent', signal: controller.signal }),
    )
    // 保持状态引用，避免未使用变量告警；后端错误计数未变化时 setErrors 跳过重渲染。
    expect(t.controller.errors).toEqual({ today_error_count: 3 })
  })

  it('servers 失败不阻断 overview/errors 落地，也不向上报错（节点指标优雅降级）', async () => {
    vi.spyOn(Date, 'now').mockReturnValue(NOW)
    h.servers.mockRejectedValueOnce(new Error('server list down'))
    const onError = vi.fn()
    const t = setup(onError)
    await t.settle()
    expect(t.controller.overview).toEqual(h.overview)
    expect(t.controller.errors).toEqual({ today_error_count: 3 })
    expect(t.controller.servers).toEqual([])
    expect(t.controller.loading).toBe(false)
    expect(onError).not.toHaveBeenCalled()
  })

  it('wire 契约：series 查询 from/to 为 Unix 秒（Math.floor(ms/1000)，防毫秒回归）', async () => {
    vi.spyOn(Date, 'now').mockReturnValue(NOW)
    const t = setup()
    await t.settle()
    const params = h.statsTrafficSeries.mock.calls[0][0]
    expect(params.from).toBe(Math.floor((NOW - 24 * HOUR) / 1000))
    expect(params.to).toBe(Math.floor(NOW / 1000))
    // 秒级量程：2026-10-15 约 1.79e9；若误传毫秒（约 1.79e12）必然越界。
    expect(params.from).toBeGreaterThan(0)
    expect(params.to).toBeLessThan(1e11)
    expect(t.controller.points).toEqual(h.points)
  })
})
