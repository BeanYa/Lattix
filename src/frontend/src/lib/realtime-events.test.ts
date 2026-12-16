// @vitest-environment happy-dom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import {
  REALTIME_HIDDEN_CLOSE_DELAY_MS,
  REALTIME_RECONNECT_BASE_DELAY_MS,
  getRealtimeStatus,
  isRealtimeConnected,
  startRealtimeEvents,
  stopRealtimeEvents,
  subscribeRealtimeStatus,
  subscribeRealtimeTopics,
  type RealtimeStatus,
  type RealtimeVersionEvent,
} from './realtime-events'
import { requester } from './requester'

type Listener = (event: Event) => void

class FakeEventSource {
  static instances: FakeEventSource[] = []
  readonly url: string
  onopen: ((event: Event) => void) | null = null
  onerror: ((event: Event) => void) | null = null
  onmessage: ((event: MessageEvent) => void) | null = null
  closed = false
  private readonly listeners = new Map<string, Set<Listener>>()

  constructor(url: string) {
    this.url = url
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

  removeEventListener(type: string, listener: Listener) {
    this.listeners.get(type)?.delete(listener)
  }

  close() {
    this.closed = true
  }

  emitOpen() {
    this.onopen?.(new Event('open'))
  }

  emitError() {
    this.onerror?.(new Event('error'))
  }

  emitSnapshot(versions: Record<string, number>) {
    this.emitNamed('snapshot', versions)
  }

  emitVersion(topic: string, version: number) {
    this.emitNamed('version', { topic, version })
  }

  emitMessage(payload: unknown) {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(payload) }))
  }

  private emitNamed(type: string, payload: unknown) {
    const event = new MessageEvent(type, { data: JSON.stringify(payload) })
    for (const listener of Array.from(this.listeners.get(type) ?? [])) listener(event)
  }
}

let hidden = false

function setHidden(next: boolean) {
  hidden = next
  document.dispatchEvent(new Event('visibilitychange'))
}

function setVisibilityProperties() {
  Object.defineProperty(document, 'hidden', {
    configurable: true,
    get: () => hidden,
  })
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    get: () => (hidden ? 'hidden' : 'visible'),
  })
}

function rpcEnvelope(code: string, data: unknown = null, message = '') {
  return {
    code,
    message,
    data,
    request_id: 'a'.repeat(32),
    trace_id: 'b'.repeat(32),
  }
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

function stubSessionOk() {
  const fetchMock = vi.fn(() =>
    Promise.resolve(jsonResponse(rpcEnvelope('OK', { username: 'admin', csrf_token: 'csrf' }))),
  )
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

async function flushAsync() {
  for (let i = 0; i < 12; i++) await Promise.resolve()
}

beforeEach(() => {
  vi.useFakeTimers()
  hidden = false
  setVisibilityProperties()
  FakeEventSource.instances = []
  stopRealtimeEvents()
  requester.setUnauthorizedHandler(null)
  stubSessionOk()
  vi.stubGlobal('EventSource', FakeEventSource)
})

afterEach(() => {
  stopRealtimeEvents()
  requester.setUnauthorizedHandler(null)
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

const SNAPSHOT: Record<string, number> = {
  servers: 0,
  chains: 0,
  users: 0,
  groups: 0,
  panel: 0,
  stats: 0,
}

function connectAndSnapshot(versions: Record<string, number> = SNAPSHOT) {
  startRealtimeEvents()
  const source = FakeEventSource.instances[0]!
  source.emitOpen()
  source.emitSnapshot(versions)
  return source
}

describe('realtime-events', () => {
  it('creates a single EventSource, tracks connection status, and stops cleanly', () => {
    const statuses: RealtimeStatus[] = []
    const unsubscribe = subscribeRealtimeStatus((status) => statuses.push(status))

    startRealtimeEvents()
    expect(FakeEventSource.instances).toHaveLength(1)
    expect(FakeEventSource.instances[0]?.url).toBe('/api/events')
    expect(getRealtimeStatus()).toBe('connecting')
    expect(isRealtimeConnected()).toBe(false)

    startRealtimeEvents()
    expect(FakeEventSource.instances).toHaveLength(1)

    const source = FakeEventSource.instances[0]!
    source.emitOpen()
    expect(isRealtimeConnected()).toBe(true)

    stopRealtimeEvents()
    expect(source.closed).toBe(true)
    expect(isRealtimeConnected()).toBe(false)
    expect(statuses).toEqual(['connecting', 'connected', 'disconnected'])
    unsubscribe()
  })

  it('dispatches version events only to subscribed matching topics with monotonic dedupe', () => {
    const source = connectAndSnapshot()
    const servers: RealtimeVersionEvent[] = []
    const chains: RealtimeVersionEvent[] = []
    const unsubscribeServers = subscribeRealtimeTopics(['servers'], (event) => servers.push(event))
    const unsubscribeChains = subscribeRealtimeTopics(['chains'], (event) => chains.push(event))

    // 与快照版本相同或更旧的事件被忽略。
    source.emitVersion('servers', 0)
    source.emitVersion('servers', 1)
    source.emitVersion('servers', 3)
    source.emitVersion('servers', 2)
    expect(servers).toEqual([
      { topic: 'servers', version: 1 },
      { topic: 'servers', version: 3 },
    ])
    expect(chains).toEqual([])

    // 未订阅 topic 不触发回调。
    source.emitVersion('users', 5)
    expect(servers).toHaveLength(2)
    expect(chains).toEqual([])

    unsubscribeServers()
    source.emitVersion('servers', 4)
    expect(servers).toHaveLength(2)
    unsubscribeChains()
  })

  it('supports default message events as a compatibility fallback', () => {
    const source = connectAndSnapshot()
    const servers: RealtimeVersionEvent[] = []
    const unsubscribe = subscribeRealtimeTopics(['servers'], (event) => servers.push(event))

    source.emitMessage({ topic: 'servers', version: 2 })
    expect(servers).toEqual([{ topic: 'servers', version: 2 }])
    unsubscribe()
  })

  it('reconnects with exponential backoff and falls back to disconnected while waiting', async () => {
    const source = connectAndSnapshot()
    source.emitError()
    expect(source.closed).toBe(true)
    expect(isRealtimeConnected()).toBe(false)
    expect(getRealtimeStatus()).toBe('disconnected')
    expect(FakeEventSource.instances).toHaveLength(1)

    await flushAsync()
    vi.advanceTimersByTime(REALTIME_RECONNECT_BASE_DELAY_MS - 1)
    expect(FakeEventSource.instances).toHaveLength(1)
    vi.advanceTimersByTime(1)
    expect(FakeEventSource.instances).toHaveLength(2)
    expect(getRealtimeStatus()).toBe('connecting')

    // 第二次仍失败且未成功 open：退避翻倍。
    const second = FakeEventSource.instances[1]!
    second.emitError()
    await flushAsync()
    vi.advanceTimersByTime(REALTIME_RECONNECT_BASE_DELAY_MS * 2 - 1)
    expect(FakeEventSource.instances).toHaveLength(2)
    vi.advanceTimersByTime(1)
    expect(FakeEventSource.instances).toHaveLength(3)
  })

  it('keeps reconnecting when the auth probe reports a transient failure', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.reject(new TypeError('network unreachable'))),
    )
    const source = connectAndSnapshot()
    source.emitError()
    await flushAsync()
    expect(FakeEventSource.instances).toHaveLength(1)
    vi.advanceTimersByTime(REALTIME_RECONNECT_BASE_DELAY_MS)
    expect(FakeEventSource.instances).toHaveLength(2)
    expect(getRealtimeStatus()).toBe('connecting')
  })

  it('stops reconnecting and notifies unauthorized when the session is expired', async () => {
    const onUnauthorized = vi.fn()
    requester.setUnauthorizedHandler(onUnauthorized)
    const fetchMock = vi.fn(() =>
      Promise.resolve(jsonResponse(rpcEnvelope('AUTH_REQUIRED', null, '未登录或会话已过期'))),
    )
    vi.stubGlobal('fetch', fetchMock)
    const source = connectAndSnapshot()
    source.emitError()
    await flushAsync()

    expect(source.closed).toBe(true)
    expect(getRealtimeStatus()).toBe('disconnected')
    expect(isRealtimeConnected()).toBe(false)
    expect(onUnauthorized).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledTimes(1)

    // 不再进行任何退避重连。
    vi.advanceTimersByTime(REALTIME_RECONNECT_BASE_DELAY_MS * 10)
    expect(FakeEventSource.instances).toHaveLength(1)
  })

  it('stops reconnecting and notifies unauthorized on a 401 auth probe response', async () => {
    const onUnauthorized = vi.fn()
    requester.setUnauthorizedHandler(onUnauthorized)
    const fetchMock = vi.fn(() =>
      Promise.resolve(
        new Response('unauthorized', {
          status: 401,
          headers: { 'Content-Type': 'text/plain' },
        }),
      ),
    )
    vi.stubGlobal('fetch', fetchMock)
    connectAndSnapshot().emitError()
    await flushAsync()

    expect(onUnauthorized).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    vi.advanceTimersByTime(REALTIME_RECONNECT_BASE_DELAY_MS * 10)
    expect(FakeEventSource.instances).toHaveLength(1)
  })

  it('replays changed topics from the reconnect snapshot and handles epoch reset', async () => {
    const source = connectAndSnapshot()
    const events: RealtimeVersionEvent[] = []
    const unsubscribe = subscribeRealtimeTopics(['servers', 'chains'], (event) =>
      events.push(event),
    )

    source.emitError()
    await flushAsync()
    vi.advanceTimersByTime(REALTIME_RECONNECT_BASE_DELAY_MS)
    const reconnected = FakeEventSource.instances[1]!
    expect(reconnected).not.toBe(source)
    reconnected.emitOpen()
    reconnected.emitSnapshot({ ...SNAPSHOT, servers: 2 })
    expect(events).toEqual([{ topic: 'servers', version: 2 }])

    // 面板重启后版本号回退到 0：视为新纪元，通知全部 topic 重新拉取。
    reconnected.emitError()
    await flushAsync()
    vi.advanceTimersByTime(REALTIME_RECONNECT_BASE_DELAY_MS)
    const restarted = FakeEventSource.instances[2]!
    restarted.emitOpen()
    restarted.emitSnapshot(SNAPSHOT)
    expect(events.slice(1)).toEqual([
      { topic: 'servers', version: 0 },
      { topic: 'chains', version: 0 },
    ])
    unsubscribe()
  })

  it('closes the stream after being hidden for the timeout and reconnects when visible', () => {
    const source = connectAndSnapshot()
    expect(isRealtimeConnected()).toBe(true)

    setHidden(true)
    vi.advanceTimersByTime(REALTIME_HIDDEN_CLOSE_DELAY_MS - 1)
    expect(source.closed).toBe(false)
    expect(isRealtimeConnected()).toBe(true)

    vi.advanceTimersByTime(1)
    expect(source.closed).toBe(true)
    expect(isRealtimeConnected()).toBe(false)
    expect(getRealtimeStatus()).toBe('disconnected')

    setHidden(false)
    expect(FakeEventSource.instances).toHaveLength(2)
    const resumed = FakeEventSource.instances[1]!
    resumed.emitOpen()
    resumed.emitSnapshot(SNAPSHOT)
    expect(isRealtimeConnected()).toBe(true)
  })

  it('stays disconnected without crashing when EventSource is unavailable', () => {
    vi.stubGlobal('EventSource', undefined)
    startRealtimeEvents()
    expect(getRealtimeStatus()).toBe('disconnected')
    stopRealtimeEvents()
    expect(isRealtimeConnected()).toBe(false)
  })
})
