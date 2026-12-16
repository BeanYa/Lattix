// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import type { PanelLifecycleSnapshot } from '@/lib/types'
import {
  INITIAL_PANEL_LIFECYCLE_VIEW,
  PANEL_OFFLINE_FAILURE_THRESHOLD,
  isPanelTransitionWindow,
  panelLifecycleFailure,
  panelLifecycleSuccess,
  usePanelLifecycleSnapshot,
  type PanelLifecycleView,
} from './panel-lifecycle'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

const activeSnapshot = {
  panel_instance_id: 'test-panel',
  state: 'active',
  epoch: 'epoch-1',
  revision: 1,
  entered_at: '2026-10-26T00:00:00Z',
  retry_policy: { min_ms: 100, max_ms: 1000 },
  latency_resume_window_ms: 5000,
} as PanelLifecycleSnapshot

function envelope(data: unknown, code = 'OK') {
  return new Response(
    JSON.stringify({
      code,
      message: '',
      data,
      request_id: 'a'.repeat(32),
      trace_id: 'b'.repeat(32),
    }),
    { headers: { 'Content-Type': 'application/json' } },
  )
}

let currentView: PanelLifecycleView | null = null

function PanelProbe() {
  const view = usePanelLifecycleSnapshot()
  currentView = view
  return (
    <span data-testid="panel-connection" data-panel-connection={view.connection}>
      {view.connection}:{view.snapshot?.state ?? 'none'}
    </span>
  )
}

async function flush() {
  await act(async () => {
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
  })
}

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
    await Promise.resolve()
    await Promise.resolve()
  })
}

beforeEach(() => {
  vi.useFakeTimers()
  currentView = null
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => false })
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    get: () => 'visible',
  })
})

afterEach(() => {
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  document.body.innerHTML = ''
})

describe('panel lifecycle failure grace', () => {
  it('keeps the last snapshot during the first 1–2 failures and only goes OFFLINE at the threshold', () => {
    expect(PANEL_OFFLINE_FAILURE_THRESHOLD).toBe(3)
    expect(INITIAL_PANEL_LIFECYCLE_VIEW.connection).toBe('connecting')

    const live = panelLifecycleSuccess(activeSnapshot)
    expect(live).toMatchObject({
      connection: 'live',
      consecutiveFailures: 0,
      snapshot: activeSnapshot,
    })

    const first = panelLifecycleFailure(live)
    expect(first).toMatchObject({
      connection: 'reconnecting',
      consecutiveFailures: 1,
      snapshot: activeSnapshot,
    })

    const second = panelLifecycleFailure(first)
    expect(second).toMatchObject({
      connection: 'reconnecting',
      consecutiveFailures: 2,
      snapshot: activeSnapshot,
    })

    const third = panelLifecycleFailure(second)
    expect(third).toMatchObject({
      connection: 'offline',
      consecutiveFailures: 3,
      snapshot: activeSnapshot,
    })

    const fourth = panelLifecycleFailure(third)
    expect(fourth).toMatchObject({ connection: 'offline', consecutiveFailures: 3 })

    expect(panelLifecycleSuccess(activeSnapshot).connection).toBe('live')
  })

  it('treats updating/startup and bounded reconnecting as transient, but never real offline', () => {
    expect(isPanelTransitionWindow({ snapshot: activeSnapshot, connection: 'live' })).toBe(false)
    expect(
      isPanelTransitionWindow({
        snapshot: { ...activeSnapshot, state: 'updating' },
        connection: 'live',
      }),
    ).toBe(true)
    expect(
      isPanelTransitionWindow({
        snapshot: { ...activeSnapshot, state: 'startup' },
        connection: 'live',
      }),
    ).toBe(true)
    expect(isPanelTransitionWindow({ snapshot: activeSnapshot, connection: 'reconnecting' })).toBe(
      true,
    )
    expect(isPanelTransitionWindow({ snapshot: activeSnapshot, connection: 'offline' })).toBe(false)
    // 上次快照仍是 updating 时也必须以真实 offline 为准，不能永久冻结/降级。
    expect(
      isPanelTransitionWindow({
        snapshot: { ...activeSnapshot, state: 'updating' },
        connection: 'offline',
      }),
    ).toBe(false)
  })

  it('polls with grace: transient failures show reconnecting, third failure turns OFFLINE', async () => {
    const outcomes = ['ok', 'fail', 'fail', 'fail', 'ok'] as const
    let calls = 0
    vi.stubGlobal('fetch', async (input: string) => {
      const path = new URL(input, 'http://localhost').pathname
      if (path !== '/api/panel/state') throw new Error(`unexpected request: ${path}`)
      const outcome = outcomes[Math.min(calls, outcomes.length - 1)]
      calls += 1
      return outcome === 'ok' ? envelope(activeSnapshot) : envelope(null, 'HTTP_500')
    })
    const host = document.createElement('div')
    document.body.append(host)
    const root = createRoot(host)
    await act(async () => {
      root.render(<PanelProbe />)
    })
    await flush()
    const badge = host.querySelector<HTMLElement>('[data-testid="panel-connection"]')!
    expect(currentView?.connection).toBe('live')
    expect(badge.textContent).toBe('live:active')

    await advance(5000)
    expect(currentView?.connection).toBe('reconnecting')
    expect(currentView?.snapshot).toEqual(activeSnapshot)
    expect(badge.getAttribute('data-panel-connection')).toBe('reconnecting')
    expect(badge.textContent).toContain('active')

    await advance(10_000)
    expect(currentView?.connection).toBe('reconnecting')
    expect(currentView?.snapshot).toEqual(activeSnapshot)

    await advance(20_000)
    expect(currentView?.connection).toBe('offline')
    expect(currentView?.snapshot).toEqual(activeSnapshot)
    expect(badge.getAttribute('data-panel-connection')).toBe('offline')

    await advance(40_000)
    expect(currentView?.connection).toBe('live')
    expect(badge.textContent).toBe('live:active')

    await act(async () => root.unmount())
    host.remove()
  })
})
