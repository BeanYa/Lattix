import { requester } from './requester'

/**
 * 全局单例 SSE 实时事件客户端：
 * - 登录后连接 `/api/events`，接收资源域版本快照（snapshot）与版本变更（version）；
 * - 断线按指数退避重连，期间 `isRealtimeConnected()` 为 false，轮询自动回退原短间隔；
 * - 会话失效（探活返回 AUTH_REQUIRED / 401）时停止重连并通知未授权处理器；
 * - 页面隐藏（document.hidden）超过阈值后优雅关闭连接，回到前台立即重建；
 * - 订阅按 topic 分发，不携带业务载荷。
 */

export type RealtimeTopic = 'servers' | 'chains' | 'users' | 'groups' | 'panel' | 'stats'

export type RealtimeStatus = 'disconnected' | 'connecting' | 'connected'

export interface RealtimeVersionEvent {
  topic: string
  version: number
}

export const REALTIME_EVENT_TOPICS: readonly RealtimeTopic[] = [
  'servers',
  'chains',
  'users',
  'groups',
  'panel',
  'stats',
]

export const REALTIME_RECONNECT_BASE_DELAY_MS = 1_000
export const REALTIME_RECONNECT_MAX_DELAY_MS = 30_000
export const REALTIME_HIDDEN_CLOSE_DELAY_MS = 60_000

type TopicListener = (event: RealtimeVersionEvent) => void
type StatusListener = (status: RealtimeStatus) => void

let source: EventSource | null = null
let active = false
let status: RealtimeStatus = 'disconnected'
let reconnectAttempt = 0
let reconnectTimer: number | undefined
let hiddenTimer: number | undefined
let snapshotReceived = false
let lifecycleGeneration = 0
const versions = new Map<string, number>()
const topicListeners = new Map<string, Set<TopicListener>>()
const statusListeners = new Set<StatusListener>()

function isDocumentHidden(): boolean {
  return (
    typeof document !== 'undefined' && (document.hidden || document.visibilityState === 'hidden')
  )
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

function clearReconnectTimer() {
  if (reconnectTimer !== undefined) {
    window.clearTimeout(reconnectTimer)
    reconnectTimer = undefined
  }
}

function clearHiddenTimer() {
  if (hiddenTimer !== undefined) {
    window.clearTimeout(hiddenTimer)
    hiddenTimer = undefined
  }
}

function setStatus(next: RealtimeStatus) {
  if (status === next) return
  status = next
  for (const listener of Array.from(statusListeners)) {
    try {
      listener(next)
    } catch {
      // 单个监听器异常不影响其他消费者与连接状态机。
    }
  }
}

function emitTopic(event: RealtimeVersionEvent) {
  const listeners = topicListeners.get(event.topic)
  if (!listeners || listeners.size === 0) return
  for (const listener of Array.from(listeners)) {
    try {
      listener(event)
    } catch {
      // 单个订阅者异常不影响其他订阅者。
    }
  }
}

function parseEventData(event: Event): unknown {
  const data = (event as MessageEvent).data
  if (typeof data !== 'string' || data === '') return null
  try {
    return JSON.parse(data) as unknown
  } catch {
    return null
  }
}

function applySnapshot(raw: unknown) {
  if (!isRecord(raw)) return
  const versionMap = isRecord(raw.versions) ? raw.versions : raw
  const entries: Array<[string, number]> = []
  for (const [topic, rawVersion] of Object.entries(versionMap)) {
    const version = typeof rawVersion === 'number' ? rawVersion : Number(rawVersion)
    if (!Number.isFinite(version)) continue
    entries.push([topic, version])
  }
  if (entries.length === 0) return
  if (!snapshotReceived) {
    snapshotReceived = true
    for (const [topic, version] of entries) versions.set(topic, version)
    return
  }
  // 面板重启后版本号会从 0 重新递增：检测到回退则视为新纪元并刷新全部 resource topic。
  const epochReset = entries.some(([topic, version]) => {
    const previous = versions.get(topic)
    return previous !== undefined && version < previous
  })
  if (epochReset) {
    versions.clear()
    for (const [topic, version] of entries) versions.set(topic, version)
    for (const [topic, version] of entries) emitTopic({ topic, version })
    return
  }
  for (const [topic, version] of entries) {
    const previous = versions.get(topic)
    versions.set(topic, version)
    if (previous === undefined || version > previous) emitTopic({ topic, version })
  }
}

function applyVersion(raw: unknown) {
  if (!isRecord(raw)) return
  const topic = raw.topic
  if (typeof topic !== 'string' || topic === '') return
  const rawVersion = raw.version
  const version = typeof rawVersion === 'number' ? rawVersion : Number(rawVersion)
  if (!Number.isFinite(version)) return
  const previous = versions.get(topic)
  if (previous !== undefined && version <= previous) return
  versions.set(topic, version)
  emitTopic({ topic, version })
}

function handleMessage(event: Event) {
  const raw = parseEventData(event)
  if (!isRecord(raw)) return
  if ('versions' in raw) {
    applySnapshot(raw.versions)
    return
  }
  if (typeof raw.topic === 'string') {
    applyVersion(raw)
    return
  }
  applySnapshot(raw)
}

function closeSource() {
  const current = source
  source = null
  if (!current) return
  current.onopen = null
  current.onerror = null
  current.onmessage = null
  try {
    current.close()
  } catch {
    // 关闭中的 EventSource 可能抛错，忽略即可。
  }
}

function scheduleReconnect() {
  clearReconnectTimer()
  if (!active || isDocumentHidden() || typeof EventSource === 'undefined') return
  const exponent = Math.min(reconnectAttempt, 5)
  const delay = Math.min(
    REALTIME_RECONNECT_MAX_DELAY_MS,
    REALTIME_RECONNECT_BASE_DELAY_MS * 2 ** exponent,
  )
  reconnectAttempt += 1
  reconnectTimer = window.setTimeout(() => {
    reconnectTimer = undefined
    if (!active || isDocumentHidden()) return
    connect()
  }, delay)
}

async function handleConnectionFailure(generation: number) {
  const outcome = await requester.probeSession()
  if (!active || generation !== lifecycleGeneration) return
  if (outcome === 'unauthorized') {
    // 会话失效：不再无限退避重连；requester 探活已触发未授权处理器。
    stopRealtimeEvents()
    return
  }
  if (source) return
  scheduleReconnect()
}

function connect() {
  if (!active || source || typeof EventSource === 'undefined') return
  setStatus('connecting')
  const es = new EventSource('/api/events')
  source = es
  es.onopen = () => {
    if (source !== es) return
    reconnectAttempt = 0
    setStatus('connected')
  }
  es.onerror = () => {
    if (source !== es) return
    closeSource()
    if (!active) return
    setStatus('disconnected')
    // EventSource 无法读取响应码/信封：通过 /api/auth/me 轻量探活区分会话失效与临时断线。
    void handleConnectionFailure(lifecycleGeneration)
  }
  es.addEventListener('snapshot', (event) => {
    if (source !== es) return
    applySnapshot(parseEventData(event))
  })
  es.addEventListener('version', (event) => {
    if (source !== es) return
    applyVersion(parseEventData(event))
  })
  es.onmessage = (event) => {
    if (source !== es) return
    handleMessage(event)
  }
}

function handleVisibilityChange() {
  if (!active) return
  if (isDocumentHidden()) {
    clearHiddenTimer()
    hiddenTimer = window.setTimeout(() => {
      hiddenTimer = undefined
      if (!active) return
      closeSource()
      clearReconnectTimer()
      setStatus('disconnected')
    }, REALTIME_HIDDEN_CLOSE_DELAY_MS)
    return
  }
  clearHiddenTimer()
  if (!source) {
    clearReconnectTimer()
    reconnectAttempt = 0
    connect()
  }
}

if (typeof document !== 'undefined') {
  document.addEventListener('visibilitychange', handleVisibilityChange)
}

/** 登录态开启全局 SSE 连接（可重复调用，幂等）。 */
export function startRealtimeEvents() {
  if (active) return
  active = true
  lifecycleGeneration += 1
  if (typeof EventSource === 'undefined') {
    setStatus('disconnected')
    return
  }
  clearHiddenTimer()
  if (isDocumentHidden()) return
  clearReconnectTimer()
  reconnectAttempt = 0
  connect()
}

/** 登出/卸载时优雅关闭连接并清空版本快照与重连状态。 */
export function stopRealtimeEvents() {
  active = false
  lifecycleGeneration += 1
  clearReconnectTimer()
  clearHiddenTimer()
  closeSource()
  snapshotReceived = false
  versions.clear()
  reconnectAttempt = 0
  setStatus('disconnected')
}

/** 当前 SSE 连接状态；`connected` 时轮询应切换为长兜底间隔。 */
export function getRealtimeStatus(): RealtimeStatus {
  return status
}

/** SSE 是否处于健康连接状态（收到 open 且未断开）。 */
export function isRealtimeConnected(): boolean {
  return status === 'connected'
}

/** 订阅连接状态变化（供 usePolling 动态调整兜底轮询间隔）。 */
export function subscribeRealtimeStatus(listener: StatusListener): () => void {
  statusListeners.add(listener)
  return () => {
    statusListeners.delete(listener)
  }
}

/** 订阅指定资源域的版本变更事件；返回取消订阅函数。 */
export function subscribeRealtimeTopics(
  topics: readonly string[],
  listener: TopicListener,
): () => void {
  const subscribed = new Set<string>()
  for (const topic of topics) {
    if (!topic || subscribed.has(topic)) continue
    subscribed.add(topic)
    let listeners = topicListeners.get(topic)
    if (!listeners) {
      listeners = new Set<TopicListener>()
      topicListeners.set(topic, listeners)
    }
    listeners.add(listener)
  }
  return () => {
    for (const topic of subscribed) {
      const listeners = topicListeners.get(topic)
      if (!listeners) continue
      listeners.delete(listener)
      if (listeners.size === 0) topicListeners.delete(topic)
    }
  }
}
