import { useCallback, useRef, useState } from 'react'

import { api } from '@/lib/api'
import { isSameData } from '@/lib/equality'
import { usePolling } from '@/lib/use-polling'
import type { PanelLifecycleSnapshot } from '@/lib/types'

/** 面板状态轮询：与顶栏/侧栏状态徽标刷新节奏一致。 */
export const PANEL_STATE_POLL_INTERVAL_MS = 5000
/** 连续失败达到该次数才进入 OFFLINE；前 1–2 次瞬断保留上次已知快照并显示重连过渡态。 */
export const PANEL_OFFLINE_FAILURE_THRESHOLD = 3

export type PanelConnectionStatus = 'connecting' | 'live' | 'reconnecting' | 'offline'

export interface PanelLifecycleView {
  /** 最近一次成功读取的快照；瞬断宽限期内保留，用于避免状态区闪烁。 */
  snapshot: PanelLifecycleSnapshot | null
  connection: PanelConnectionStatus
  consecutiveFailures: number
}

export const INITIAL_PANEL_LIFECYCLE_VIEW: PanelLifecycleView = {
  snapshot: null,
  connection: 'connecting',
  consecutiveFailures: 0,
}

export function panelLifecycleSuccess(snapshot: PanelLifecycleSnapshot): PanelLifecycleView {
  return {
    snapshot,
    connection: 'live',
    consecutiveFailures: 0,
  }
}

export function panelLifecycleFailure(view: PanelLifecycleView): PanelLifecycleView {
  const consecutiveFailures = Math.min(
    view.consecutiveFailures + 1,
    PANEL_OFFLINE_FAILURE_THRESHOLD,
  )
  const connection: PanelConnectionStatus =
    consecutiveFailures >= PANEL_OFFLINE_FAILURE_THRESHOLD ? 'offline' : 'reconnecting'
  return {
    // 宽限期内保留上一次已知快照；达到 OFFLINE 阈值后仍保留快照供诊断/提示，但状态词切到 OFFLINE。
    snapshot: view.snapshot,
    connection,
    consecutiveFailures,
  }
}

export function isSamePanelLifecycleView(
  left: PanelLifecycleView,
  right: PanelLifecycleView,
): boolean {
  return (
    left.connection === right.connection &&
    left.consecutiveFailures === right.consecutiveFailures &&
    isSameData(left.snapshot, right.snapshot)
  )
}

/**
 * 面板更新/启动/重连瞬断窗口：期间轮询队列暂缓且不升级 critical 告警。
 * 仅覆盖 updating / startup 与有上限的 reconnecting（前 1–2 次失败）；
 * 一旦进入真实 offline，必须恢复真实告警等级与正常轮询/错误态。
 */
export function isPanelTransitionWindow(
  view: Pick<PanelLifecycleView, 'snapshot' | 'connection'>,
): boolean {
  if (view.connection === 'offline') return false
  return (
    view.connection === 'reconnecting' ||
    view.snapshot?.state === 'updating' ||
    view.snapshot?.state === 'startup'
  )
}

/**
 * 轮询 /api/panel/state 并通过 usePolling 获得后台暂停与失败退避：
 * 单次网络抖动不会立刻把状态置空/置 OFFLINE，连续失败 3 次才进入 OFFLINE。
 */
export function usePanelLifecycleSnapshot(): PanelLifecycleView {
  const [view, setView] = useState<PanelLifecycleView>(INITIAL_PANEL_LIFECYCLE_VIEW)
  const viewRef = useRef(view)
  viewRef.current = view
  const requestRef = useRef(0)

  const apply = useCallback((next: PanelLifecycleView) => {
    if (isSamePanelLifecycleView(viewRef.current, next)) return
    viewRef.current = next
    setView(next)
  }, [])

  const load = useCallback(
    async (_silent: boolean, signal?: AbortSignal) => {
      try {
        const snapshot = await api.panelState({ signal })
        if (signal?.aborted) return true
        apply(panelLifecycleSuccess(snapshot))
        return true
      } catch {
        if (signal?.aborted) return true
        apply(panelLifecycleFailure(viewRef.current))
        return false
      }
    },
    [apply],
  )

  usePolling(load, requestRef, PANEL_STATE_POLL_INTERVAL_MS)
  return view
}
