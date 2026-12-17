import { useCallback, useEffect, useRef, useState } from 'react'

import { api, errorMessage } from '@/lib/api'
import { useContentState } from '@/lib/use-content-state'
import { usePolling } from '@/lib/use-polling'
import type {
  Server,
  TrafficStatGranularity,
  TrafficStatPoint,
  TrafficStatsOverview,
} from '@/lib/types'

// 粒度类型复用全局契约（预检裁定：不在本模块本地重定义）。
export type { TrafficStatGranularity }
export type TrafficStatsGranularity = TrafficStatGranularity

// 各粒度展示窗口：5m/15m→6h、1h→24h、day→30d、month→365d。
const WINDOW_HOURS: Record<TrafficStatGranularity, number> = {
  '5m': 6,
  '15m': 6,
  '1h': 24,
  day: 24 * 30,
  month: 24 * 365,
}

// 出口统一为 Unix 秒（后端 parseStatsUnixSeconds 契约）：内部以 ms 计算，仅在返回处换算。
export function trafficSeriesWindow(
  g: TrafficStatGranularity,
  now = Date.now(),
): { from: number; to: number } {
  const toSeconds = (ms: number) => Math.floor(ms / 1000)
  return { from: toSeconds(now - WINDOW_HOURS[g] * 3_600_000), to: toSeconds(now) }
}

export interface TrafficStatsController {
  overview: TrafficStatsOverview | null
  /** 节点列表（同一次 60s 轮询顺带拉取，供集群连接负载/节点分布复用，不另起轮询）。 */
  servers: Server[]
  points: TrafficStatPoint[]
  granularity: TrafficStatGranularity
  loading: boolean
  setGranularity: (g: TrafficStatGranularity) => void
  errors: { today_error_count: number } | null
}

/**
 * useTrafficStats 为流量统计页控制器：
 * overview+errors+servers 由 usePolling 60s 轮询（挂载全量一次，随后静默刷新）；
 * series 随 granularity 变化由独立 useEffect 立即重拉，与轮询互不重启。
 * servers 为尽力而为的附带数据：失败时保留上一次有效值，不影响 overview/errors
 * 的错误语义；集群负载模块会按缺失指标优雅降级。
 */
export function useTrafficStats({
  onError,
}: {
  onError: (msg: string) => void
}): TrafficStatsController {
  const [overview, setOverview] = useContentState<TrafficStatsOverview | null>(null)
  const [servers, setServers] = useContentState<Server[]>([])
  const [points, setPoints] = useContentState<TrafficStatPoint[]>([])
  const [granularity, setGranularityState] = useState<TrafficStatGranularity>('1h')
  const [loading, setLoading] = useState(true)
  const [errors, setErrors] = useContentState<{ today_error_count: number } | null>(null)
  const request = useRef(0)
  const setPointsRef = useRef(setPoints)
  setPointsRef.current = setPoints

  const load = useCallback(
    async (silent = false, signal?: AbortSignal) => {
      const current = ++request.current
      try {
        const options = {
          signal,
          display: silent ? ('silent' as const) : ('foreground' as const),
        }
        const [overviewResult, errorsResult, serversResult] = await Promise.allSettled([
          api.statsTrafficOverview(options),
          api.statsErrorsSummary(options),
          api.servers(options),
        ])
        if (signal?.aborted || current !== request.current) return true
        if (overviewResult.status === 'rejected') throw overviewResult.reason
        if (errorsResult.status === 'rejected') throw errorsResult.reason
        setOverview(overviewResult.value)
        setErrors(errorsResult.value)
        if (serversResult.status === 'fulfilled') setServers(serversResult.value)
        return true
      } catch (err) {
        if (signal?.aborted || current !== request.current) return true
        if (!silent) onError(errorMessage(err))
        return false
      } finally {
        if (!signal?.aborted && current === request.current) setLoading(false)
      }
    },
    [onError, setOverview, setErrors, setServers],
  )

  usePolling(load, request, 60000)

  // series 随粒度切换重拉：独立于 60s overview 轮询的副作用。
  useEffect(() => {
    let active = true
    const { from, to } = trafficSeriesWindow(granularity)
    api
      .statsTrafficSeries({ dim: 'fleet', granularity, from, to })
      .then((next) => {
        if (active) setPointsRef.current(next)
      })
      .catch((err: unknown) => {
        if (active) onError(errorMessage(err))
      })
    return () => {
      active = false
    }
  }, [granularity, onError])

  const setGranularity = (g: TrafficStatGranularity) => setGranularityState(g)

  return { overview, servers, points, granularity, loading, setGranularity, errors }
}
