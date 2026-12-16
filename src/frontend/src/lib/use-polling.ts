import { useEffect, type RefObject } from 'react'

import {
  isRealtimeConnected,
  subscribeRealtimeStatus,
  subscribeRealtimeTopics,
  type RealtimeStatus,
} from './realtime-events'

export type PollingLoad = (
  silent: boolean,
  signal?: AbortSignal,
) => Promise<boolean | void> | boolean | void

export interface UsePollingOptions {
  /** 为 false 时暂停轮询（不注册定时器、不发请求）；恢复 true 时立即补拉一次。 */
  enabled?: boolean
  /**
   * 订阅的 SSE 资源域（如 ['servers']）：SSE 已连接时收到对应版本变更后防抖触发一次
   * 静默刷新，并把定时兜底间隔放宽到 45s–60s；SSE 不可用时保持原轮询间隔。
   */
  topics?: string[]
}

/** 轮询失败退避上限：至少 60s，或基础间隔的 2 倍（长间隔轮询也有温和退避）。 */
const POLLING_MAX_BACKOFF_MS = 60_000

/** SSE 健康时的兜底轮询间隔（原间隔更短则放宽到 45s，更长则保持原值）。 */
export const SSE_FALLBACK_POLL_INTERVAL_MS = 45_000
/** SSE 事件触发刷新的防抖窗口：合并同批主题变更，实现亚秒级更新。 */
export const REALTIME_REFRESH_DEBOUNCE_MS = 200

/** 根据 SSE 连接状态计算有效轮询间隔：连接健康时放宽到 45s–60s，断开时回退原间隔。 */
export function effectivePollingInterval(intervalMs: number, sseConnected: boolean): number {
  if (!sseConnected) return intervalMs
  return Math.max(intervalMs, SSE_FALLBACK_POLL_INTERVAL_MS)
}

/** 第 n 次连续失败后的下次等待时长：基础间隔 × 2^n，封顶 60s（或基础间隔的 2 倍）。 */
export function pollingBackoffDelay(intervalMs: number, consecutiveFailures: number): number {
  if (consecutiveFailures <= 0) return intervalMs
  const cap = Math.max(intervalMs * 2, POLLING_MAX_BACKOFF_MS)
  return Math.min(intervalMs * 2 ** Math.min(consecutiveFailures, 8), cap)
}

function isDocumentHidden(): boolean {
  return (
    typeof document !== 'undefined' && (document.hidden || document.visibilityState === 'hidden')
  )
}

/**
 * usePolling 以固定间隔轮询加载：挂载时立即全量加载一次，之后每 intervalMs 静默刷新；
 * 卸载时中止在途请求，并递增 requestRef 使其回包被忽略。
 *
 * 页面不可见（document.hidden / visibilitychange）时暂停计时器，切回前台立即补拉一次；
 * load 返回 false 或抛错时按指数退避延长下次轮询间隔，成功后立即恢复基础间隔。
 */
export function usePolling(
  load: PollingLoad,
  requestRef: RefObject<number>,
  intervalMs = 5000,
  options?: UsePollingOptions,
) {
  const enabled = options?.enabled ?? true
  const topicsKey = options?.topics?.join(',') ?? ''

  useEffect(() => {
    if (!enabled) return
    const controller = new AbortController()
    let stopped = false
    let timer: number | undefined
    let debounceTimer: number | undefined
    let inFlight = false
    let hasStarted = false
    let pendingImmediate = false
    let consecutiveFailures = 0
    let sseConnected = isRealtimeConnected()
    const hasTopics = topicsKey !== ''

    // 仅订阅了 SSE topic 的轮询在连接健康时放宽兜底间隔；无 topic 的轮询保持原间隔。
    const effectiveInterval = () => effectivePollingInterval(intervalMs, hasTopics && sseConnected)

    const clearDebounce = () => {
      if (debounceTimer !== undefined) {
        window.clearTimeout(debounceTimer)
        debounceTimer = undefined
      }
    }

    const clearTimer = () => {
      if (timer !== undefined) {
        window.clearTimeout(timer)
        timer = undefined
      }
    }

    const schedule = (delay: number) => {
      clearTimer()
      if (stopped || isDocumentHidden()) return
      timer = window.setTimeout(() => {
        timer = undefined
        void run(false)
      }, delay)
    }

    const run = async (initial: boolean) => {
      if (stopped) return
      if (isDocumentHidden()) {
        clearTimer()
        pendingImmediate = false
        return
      }
      if (inFlight) {
        pendingImmediate = true
        return
      }
      clearTimer()
      inFlight = true
      hasStarted = true
      let ok = false
      try {
        const result = await load(!initial, controller.signal)
        ok = result !== false
      } catch {
        ok = false
      } finally {
        inFlight = false
      }
      if (stopped) return
      if (ok) consecutiveFailures = 0
      else consecutiveFailures += 1
      if (isDocumentHidden()) return
      if (pendingImmediate) {
        pendingImmediate = false
        await run(false)
        return
      }
      const baseInterval = effectiveInterval()
      const delay = ok ? baseInterval : pollingBackoffDelay(baseInterval, consecutiveFailures)
      schedule(delay)
    }

    const onVisibilityChange = () => {
      if (stopped) return
      if (isDocumentHidden()) {
        clearTimer()
        pendingImmediate = false
        return
      }
      if (inFlight) {
        pendingImmediate = true
        return
      }
      // 切回前台立即补拉一次；恢复成功后按基础间隔继续。
      void run(!hasStarted)
    }

    const topics = topicsKey ? topicsKey.split(',') : []
    // SSE 连接健康：收到对应资源域版本变更立即防抖触发一次静默刷新。
    const unsubscribeTopics =
      topics.length > 0
        ? subscribeRealtimeTopics(topics, () => {
            if (stopped || isDocumentHidden()) return
            clearDebounce()
            debounceTimer = window.setTimeout(() => {
              debounceTimer = undefined
              if (stopped) return
              void run(false)
            }, REALTIME_REFRESH_DEBOUNCE_MS)
          })
        : () => {}
    // SSE 状态切换：健康时把定时兜底放宽到 45s–60s；断开时无缝退回原短轮询间隔。
    const unsubscribeStatus = hasTopics
      ? subscribeRealtimeStatus((next: RealtimeStatus) => {
          if (stopped) return
          const nextConnected = next === 'connected'
          if (nextConnected === sseConnected) return
          sseConnected = nextConnected
          if (!inFlight && timer !== undefined) {
            const baseInterval = effectiveInterval()
            const delay =
              consecutiveFailures === 0
                ? baseInterval
                : pollingBackoffDelay(baseInterval, consecutiveFailures)
            schedule(delay)
          }
        })
      : () => {}

    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', onVisibilityChange)
    }
    if (!isDocumentHidden()) {
      void run(true)
    }

    return () => {
      stopped = true
      requestRef.current += 1
      controller.abort()
      clearTimer()
      clearDebounce()
      unsubscribeTopics()
      unsubscribeStatus()
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', onVisibilityChange)
      }
    }
  }, [load, requestRef, intervalMs, enabled, topicsKey])
}
