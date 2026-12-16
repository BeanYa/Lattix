// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import type { Chain, PanelLifecycleSnapshot, Server } from '@/lib/types'
import { boardQueueRoutePolicy, deriveBoardItems } from './board-queue'
import { useBoardQueueContext } from './board-queue-context'
import { BoardQueueProvider } from './board-queue-provider'
import type { BoardQueueOptions } from './board-queue'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

function envelope(data: unknown) {
  return new Response(
    JSON.stringify({
      code: 'OK',
      message: '',
      data,
      request_id: 'a'.repeat(32),
      trace_id: 'b'.repeat(32),
    }),
    { headers: { 'Content-Type': 'application/json' } },
  )
}

function offlineServer(): Server {
  return {
    id: 1,
    alias: 'Tokyo-01',
    connection_state: 'offline',
    config_drift: false,
    last_disconnect_reason: '',
    last_disconnected_at: null,
    last_seen_at: null,
    created_at: '2026-12-15T10:00:00Z',
  } as unknown as Server
}

function failedChain(): Chain {
  return {
    id: 2,
    name: 'HK -> JP',
    status: 'failed',
    error: 'deploy failed',
    hops: [],
    created_at: '2026-12-15T10:00:00Z',
  } as unknown as Chain
}

describe('board-queue derivation', () => {
  it('downgrades critical alerts to warning during a panel update/restart window', () => {
    const normal = deriveBoardItems([offlineServer()], [failedChain()], null, false)
    expect(normal.map((item) => item.severity)).toEqual(['critical', 'critical'])

    const transient = deriveBoardItems([offlineServer()], [failedChain()], null, true)
    expect(transient).toHaveLength(2)
    expect(transient.every((item) => item.severity === 'warning')).toBe(true)
    expect(transient.every((item) => item.reason.includes('暂缓判定'))).toBe(true)
  })

  it('reduces polling pressure on unrelated routes while keeping chains for the global badge', () => {
    expect(boardQueueRoutePolicy('/board')).toEqual({
      fetchChains: true,
      fetchUsers: true,
      intervalMs: 30_000,
    })
    expect(boardQueueRoutePolicy('/network/servers')).toEqual({
      fetchChains: true,
      fetchUsers: true,
      intervalMs: 30_000,
    })
    expect(boardQueueRoutePolicy('/access/users')).toEqual({
      fetchChains: true,
      fetchUsers: true,
      intervalMs: 30_000,
    })
    expect(boardQueueRoutePolicy('/settings/system')).toEqual({
      fetchChains: true,
      fetchUsers: false,
      intervalMs: 60_000,
    })
    expect(boardQueueRoutePolicy('/run/logs/operations')).toEqual({
      fetchChains: true,
      fetchUsers: false,
      intervalMs: 60_000,
    })
  })
})

function QueueProbe() {
  const { loading, summary, counts } = useBoardQueueContext()
  return (
    <span
      data-testid="queue"
      data-critical={counts.critical}
      data-warning={counts.warning}
    >{`${loading ? 'loading' : 'ready'}:${summary.serversTotal}`}</span>
  )
}

let host: HTMLDivElement
let root: Root

async function flush() {
  await act(async () => {
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
  })
}

async function renderQueue(options: BoardQueueOptions) {
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
  await act(async () => {
    root.render(
      <BoardQueueProvider {...options}>
        <QueueProbe />
      </BoardQueueProvider>,
    )
  })
  await flush()
}

beforeEach(() => {
  vi.useFakeTimers()
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => false })
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    get: () => 'visible',
  })
})

afterEach(async () => {
  if (root) {
    await act(async () => root.unmount())
  }
  host?.remove()
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
  })
  await flush()
}

describe('BoardQueueProvider route-aware polling', () => {
  it('refreshes servers and chains every 60s on Settings/Logs (skips users) and refills on console', async () => {
    const calls = { servers: 0, chains: 0, users: 0 }
    vi.stubGlobal('fetch', async (input: string) => {
      const path = new URL(input, 'http://localhost').pathname
      if (path === '/api/server/list') {
        calls.servers += 1
        return envelope([offlineServer()])
      }
      if (path === '/api/chain/list') {
        calls.chains += 1
        return envelope([failedChain()])
      }
      if (path === '/api/user/list') {
        calls.users += 1
        return envelope([])
      }
      throw new Error(`unexpected request: ${path}`)
    })

    await renderQueue({ pathname: '/settings/system' })
    expect(calls).toEqual({ servers: 1, chains: 1, users: 0 })
    expect(host.textContent).toContain('ready:1')
    expect(host.querySelector('[data-testid="queue"]')?.getAttribute('data-critical')).toBe('2')

    await advance(59_999)
    expect(calls).toEqual({ servers: 1, chains: 1, users: 0 })
    await advance(1)
    expect(calls).toEqual({ servers: 2, chains: 2, users: 0 })

    // 切回控制台视角时立即全量刷新（补上 users）。
    await act(async () => {
      root.render(
        <BoardQueueProvider pathname="/board">
          <QueueProbe />
        </BoardQueueProvider>,
      )
    })
    await flush()
    expect(calls).toEqual({ servers: 3, chains: 3, users: 1 })
  })

  it('refreshes the full queue every 30s on console/network routes', async () => {
    const calls = { servers: 0, chains: 0, users: 0 }
    vi.stubGlobal('fetch', async (input: string) => {
      const path = new URL(input, 'http://localhost').pathname
      if (path === '/api/server/list') {
        calls.servers += 1
        return envelope([])
      }
      if (path === '/api/chain/list') {
        calls.chains += 1
        return envelope([])
      }
      if (path === '/api/user/list') {
        calls.users += 1
        return envelope([])
      }
      throw new Error(`unexpected request: ${path}`)
    })

    await renderQueue({ pathname: '/network/servers' })
    expect(calls).toEqual({ servers: 1, chains: 1, users: 1 })

    await advance(29_999)
    expect(calls).toEqual({ servers: 1, chains: 1, users: 1 })
    await advance(1)
    expect(calls).toEqual({ servers: 2, chains: 2, users: 2 })
  })

  it('pauses polling during a panel update/restart window and resumes afterwards', async () => {
    const calls = { servers: 0, chains: 0, users: 0 }
    vi.stubGlobal('fetch', async (input: string) => {
      const path = new URL(input, 'http://localhost').pathname
      if (path === '/api/server/list') {
        calls.servers += 1
        return envelope([])
      }
      if (path === '/api/chain/list') {
        calls.chains += 1
        return envelope([])
      }
      if (path === '/api/user/list') {
        calls.users += 1
        return envelope([])
      }
      throw new Error(`unexpected request: ${path}`)
    })

    await renderQueue({ pathname: '/board', panelTransition: true })
    expect(calls).toEqual({ servers: 0, chains: 0, users: 0 })
    expect(host.textContent).toContain('loading')

    await act(async () => {
      root.render(
        <BoardQueueProvider pathname="/board" panelTransition={false}>
          <QueueProbe />
        </BoardQueueProvider>,
      )
    })
    await flush()
    expect(calls).toEqual({ servers: 1, chains: 1, users: 1 })
    expect(host.textContent).toContain('ready:0')
  })

  it('does not freeze polling or downgrade alerts once the panel is truly OFFLINE', async () => {
    const calls = { servers: 0, chains: 0, users: 0 }
    vi.stubGlobal('fetch', async (input: string) => {
      const path = new URL(input, 'http://localhost').pathname
      if (path === '/api/server/list') {
        calls.servers += 1
        return envelope([offlineServer()])
      }
      if (path === '/api/chain/list') {
        calls.chains += 1
        return envelope([failedChain()])
      }
      if (path === '/api/user/list') {
        calls.users += 1
        return envelope([])
      }
      throw new Error(`unexpected request: ${path}`)
    })
    const updatingSnapshot = {
      panel_instance_id: 'test-panel',
      state: 'updating',
      epoch: 'epoch-1',
      revision: 1,
      entered_at: '2026-10-26T00:00:00Z',
    } as PanelLifecycleSnapshot

    await renderQueue({
      pathname: '/settings/system',
      panelState: updatingSnapshot,
      panelConnection: 'offline',
    })
    expect(calls).toEqual({ servers: 1, chains: 1, users: 0 })
    expect(host.textContent).toContain('ready:1')
    const probe = host.querySelector('[data-testid="queue"]')
    expect(probe?.getAttribute('data-critical')).toBe('2')
    expect(probe?.getAttribute('data-warning')).toBe('0')

    await advance(60_000)
    expect(calls).toEqual({ servers: 2, chains: 2, users: 0 })
  })
})
