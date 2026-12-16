// @vitest-environment happy-dom
import { act, useRef } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { startRealtimeEvents, stopRealtimeEvents } from './realtime-events'
import {
  SSE_FALLBACK_POLL_INTERVAL_MS,
  effectivePollingInterval,
  pollingBackoffDelay,
  usePolling,
  type PollingLoad,
} from './use-polling'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

let hidden = false

type Listener = (event: Event) => void

class FakeEventSource {
  static instances: FakeEventSource[] = []
  onopen: ((event: Event) => void) | null = null
  onerror: ((event: Event) => void) | null = null
  onmessage: ((event: MessageEvent) => void) | null = null
  closed = false
  private readonly listeners = new Map<string, Set<Listener>>()

  constructor(_url: string) {
    FakeEventSource.instances.push(this)
  }

  addEventListener(type: string, listener: Listener) {
    let set = this.listeners.get(type)
    if (!set) {
      set = new Set<Listener>()
      this.listeners.set(type, set)
    }
    set.add(listener)
  }

  emitOpen() {
    this.onopen?.(new Event('open'))
  }

  emitError() {
    this.onerror?.(new Event('error'))
  }

  emitSnapshot(versions: Record<string, number>) {
    const event = new MessageEvent('snapshot', { data: JSON.stringify(versions) })
    for (const listener of Array.from(this.listeners.get('snapshot') ?? [])) listener(event)
  }

  emitVersion(topic: string, version: number) {
    const event = new MessageEvent('version', { data: JSON.stringify({ topic, version }) })
    for (const listener of Array.from(this.listeners.get('version') ?? [])) listener(event)
  }

  close() {
    this.closed = true
  }
}

function PollingProbe({
  load,
  intervalMs = 5000,
  enabled,
  topics,
}: {
  load: PollingLoad
  intervalMs?: number
  enabled?: boolean
  topics?: string[]
}) {
  const requestRef = useRef(0)
  usePolling(
    load,
    requestRef,
    intervalMs,
    enabled === undefined && topics === undefined ? undefined : { enabled, topics },
  )
  return null
}

async function mount(
  load: PollingLoad,
  options?: { intervalMs?: number; enabled?: boolean; topics?: string[] },
) {
  const host = document.createElement('div')
  document.body.append(host)
  const root = createRoot(host)
  await act(async () => {
    root.render(<PollingProbe load={load} {...options} />)
    await Promise.resolve()
    await Promise.resolve()
  })
  return {
    async unmount() {
      await act(async () => root.unmount())
      host.remove()
    },
  }
}

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
  })
}

async function setVisibility(nextHidden: boolean) {
  hidden = nextHidden
  await act(async () => {
    document.dispatchEvent(new Event('visibilitychange'))
    await Promise.resolve()
    await Promise.resolve()
  })
}

beforeEach(() => {
  vi.useFakeTimers()
  hidden = false
  FakeEventSource.instances = []
  Object.defineProperty(document, 'hidden', {
    configurable: true,
    get: () => hidden,
  })
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    get: () => (hidden ? 'hidden' : 'visible'),
  })
})

afterEach(() => {
  stopRealtimeEvents()
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  document.body.innerHTML = ''
})

describe('pollingBackoffDelay', () => {
  it('grows exponentially from the base interval and caps at 60s', () => {
    expect(pollingBackoffDelay(5000, 0)).toBe(5000)
    expect(pollingBackoffDelay(5000, 1)).toBe(10_000)
    expect(pollingBackoffDelay(5000, 2)).toBe(20_000)
    expect(pollingBackoffDelay(5000, 3)).toBe(40_000)
    expect(pollingBackoffDelay(5000, 4)).toBe(60_000)
    expect(pollingBackoffDelay(5000, 12)).toBe(60_000)
  })
})

describe('effectivePollingInterval', () => {
  it('extends short intervals to the SSE fallback while preserving long ones', () => {
    expect(effectivePollingInterval(5000, false)).toBe(5000)
    expect(effectivePollingInterval(5000, true)).toBe(SSE_FALLBACK_POLL_INTERVAL_MS)
    expect(effectivePollingInterval(30_000, true)).toBe(SSE_FALLBACK_POLL_INTERVAL_MS)
    expect(effectivePollingInterval(60_000, true)).toBe(60_000)
    expect(effectivePollingInterval(120_000, true)).toBe(120_000)
  })
})

describe('usePolling', () => {
  it('loads immediately in foreground, then polls silently on the interval', async () => {
    const load = vi.fn<PollingLoad>(async () => true)
    const probe = await mount(load)
    expect(load).toHaveBeenCalledTimes(1)
    expect(load.mock.calls[0]?.[0]).toBe(false)
    expect(load.mock.calls[0]?.[1]).toBeInstanceOf(AbortSignal)

    await advance(5000)
    expect(load).toHaveBeenCalledTimes(2)
    expect(load.mock.calls[1]?.[0]).toBe(true)

    const signal = load.mock.calls[0]?.[1]
    await probe.unmount()
    expect(signal?.aborted).toBe(true)
  })

  it('pauses while the document is hidden and refreshes immediately on return', async () => {
    hidden = true
    const load = vi.fn<PollingLoad>(async () => true)
    const probe = await mount(load)
    expect(load).not.toHaveBeenCalled()

    await setVisibility(false)
    expect(load).toHaveBeenCalledTimes(1)
    expect(load.mock.calls[0]?.[0]).toBe(false)

    await advance(5000)
    expect(load).toHaveBeenCalledTimes(2)

    await setVisibility(true)
    await advance(20_000)
    expect(load).toHaveBeenCalledTimes(2)

    await setVisibility(false)
    expect(load).toHaveBeenCalledTimes(3)
    expect(load.mock.calls[2]?.[0]).toBe(true)

    await advance(5000)
    expect(load).toHaveBeenCalledTimes(4)
    await probe.unmount()
  })

  it('backs off on failures and restores the base interval after a success', async () => {
    const load = vi
      .fn<PollingLoad>()
      .mockResolvedValueOnce(false)
      .mockResolvedValueOnce(false)
      .mockResolvedValue(true)
    const probe = await mount(load)
    expect(load).toHaveBeenCalledTimes(1)

    await advance(9999)
    expect(load).toHaveBeenCalledTimes(1)
    await advance(1)
    expect(load).toHaveBeenCalledTimes(2)

    await advance(19_999)
    expect(load).toHaveBeenCalledTimes(2)
    await advance(1)
    expect(load).toHaveBeenCalledTimes(3)

    // 第 3 次成功：立即恢复基础 5s 间隔。
    await advance(4999)
    expect(load).toHaveBeenCalledTimes(3)
    await advance(1)
    expect(load).toHaveBeenCalledTimes(4)
    await probe.unmount()
  })

  it('treats a rejected load as a failure and resets after success', async () => {
    const load = vi
      .fn<PollingLoad>()
      .mockRejectedValueOnce(new Error('backend restarting'))
      .mockResolvedValue(true)
    const probe = await mount(load)
    expect(load).toHaveBeenCalledTimes(1)

    await advance(10_000)
    expect(load).toHaveBeenCalledTimes(2)

    await advance(5000)
    expect(load).toHaveBeenCalledTimes(3)
    await probe.unmount()
  })

  it('resets a queued immediate refresh when the page becomes hidden', async () => {
    let resolveFirst: (() => void) | null = null
    const load = vi
      .fn<PollingLoad>()
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFirst = () => resolve(true)
          }),
      )
      .mockResolvedValue(true)
    const probe = await mount(load)
    expect(load).toHaveBeenCalledTimes(1)

    await setVisibility(true)
    await setVisibility(false)
    await setVisibility(true)
    await act(async () => {
      resolveFirst?.()
      await Promise.resolve()
      await Promise.resolve()
    })

    await setVisibility(false)
    expect(load).toHaveBeenCalledTimes(2)

    await advance(5000)
    expect(load).toHaveBeenCalledTimes(3)
    await probe.unmount()
  })

  it('does not poll while disabled and starts immediately when enabled', async () => {
    const load = vi.fn<PollingLoad>(async () => true)
    const host = document.createElement('div')
    document.body.append(host)
    const root = createRoot(host)
    const render = (enabled: boolean) =>
      act(async () => {
        root.render(<PollingProbe load={load} enabled={enabled} />)
        await Promise.resolve()
        await Promise.resolve()
      })
    await render(false)
    expect(load).not.toHaveBeenCalled()
    await advance(15_000)
    expect(load).not.toHaveBeenCalled()

    await render(true)
    expect(load).toHaveBeenCalledTimes(1)
    await advance(5000)
    expect(load).toHaveBeenCalledTimes(2)

    await act(async () => root.unmount())
    host.remove()
  })

  it('extends the fallback interval when SSE is connected and refreshes on matching topics', async () => {
    vi.stubGlobal('EventSource', FakeEventSource)
    const load = vi.fn<PollingLoad>(async () => true)
    startRealtimeEvents()
    const source = FakeEventSource.instances[0]!
    source.emitOpen()
    source.emitSnapshot({ servers: 0, chains: 0, users: 0, groups: 0, panel: 0, stats: 0 })

    const probe = await mount(load, { intervalMs: 5000, topics: ['servers'] })
    expect(load).toHaveBeenCalledTimes(1)

    // SSE 健康：5s 轮询被放宽到 45s 兜底。
    await advance(44_999)
    expect(load).toHaveBeenCalledTimes(1)
    await advance(1)
    expect(load).toHaveBeenCalledTimes(2)

    // 收到 servers 版本变更：防抖 200ms 后立即静默刷新。
    source.emitVersion('servers', 1)
    await advance(199)
    expect(load).toHaveBeenCalledTimes(2)
    await advance(1)
    expect(load).toHaveBeenCalledTimes(3)
    expect(load.mock.calls[2]?.[0]).toBe(true)

    // 无关 topic 不触发刷新；同批多事件合并为一次刷新。
    source.emitVersion('users', 1)
    await advance(500)
    expect(load).toHaveBeenCalledTimes(3)

    source.emitVersion('servers', 2)
    source.emitVersion('servers', 3)
    await advance(200)
    expect(load).toHaveBeenCalledTimes(4)
    await probe.unmount()
  })

  it('keeps the base interval for pollers without topics even while SSE is connected', async () => {
    vi.stubGlobal('EventSource', FakeEventSource)
    const load = vi.fn<PollingLoad>(async () => true)
    startRealtimeEvents()
    const source = FakeEventSource.instances[0]!
    source.emitOpen()
    source.emitSnapshot({ servers: 0, chains: 0, users: 0, groups: 0, panel: 0, stats: 0 })

    const probe = await mount(load, { intervalMs: 5000 })
    expect(load).toHaveBeenCalledTimes(1)
    await advance(5000)
    expect(load).toHaveBeenCalledTimes(2)
    await probe.unmount()
  })

  it('falls back to the original short interval when SSE disconnects', async () => {
    vi.stubGlobal('EventSource', FakeEventSource)
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.reject(new TypeError('network unreachable'))),
    )
    const load = vi.fn<PollingLoad>(async () => true)
    startRealtimeEvents()
    const source = FakeEventSource.instances[0]!
    source.emitOpen()
    source.emitSnapshot({ servers: 0, chains: 0, users: 0, groups: 0, panel: 0, stats: 0 })

    const probe = await mount(load, { intervalMs: 5000, topics: ['servers'] })
    expect(load).toHaveBeenCalledTimes(1)
    await advance(10_000)
    expect(load).toHaveBeenCalledTimes(1)

    // SSE 断开：状态回退 disconnected，定时器立即改回 5s 基础间隔。
    source.emitError()
    expect(FakeEventSource.instances).toHaveLength(1)
    await advance(5000)
    expect(load).toHaveBeenCalledTimes(2)

    // 此时重连定时器（1s）已创建新连接但尚未 open：仍按 5s 短间隔兜底。
    await advance(5000)
    expect(load).toHaveBeenCalledTimes(3)
    await probe.unmount()
  })
})
