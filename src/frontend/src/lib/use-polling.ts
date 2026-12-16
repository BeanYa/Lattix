import { useEffect, type RefObject } from 'react'

export type PollingLoad = (
  silent: boolean,
  signal?: AbortSignal,
) => Promise<boolean | void> | boolean | void

export interface UsePollingOptions {
  /** 为 false 时暂停轮询（不注册定时器、不发请求）；恢复 true 时立即补拉一次。 */
  enabled?: boolean
}

/** 轮询失败退避上限：至少 60s，或基础间隔的 2 倍（长间隔轮询也有温和退避）。 */
const POLLING_MAX_BACKOFF_MS = 60_000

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

  useEffect(() => {
    if (!enabled) return
    const controller = new AbortController()
    let stopped = false
    let timer: number | undefined
    let inFlight = false
    let hasStarted = false
    let pendingImmediate = false
    let consecutiveFailures = 0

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
      const delay = ok ? intervalMs : pollingBackoffDelay(intervalMs, consecutiveFailures)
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
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', onVisibilityChange)
      }
    }
  }, [load, requestRef, intervalMs, enabled])
}
