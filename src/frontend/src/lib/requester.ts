import {
  isRPCCode,
  type RPCCode,
  type RPCEnvelope,
  type RPCPathByMethod,
} from './api-contract.generated'

export type { RPCCode, RPCEnvelope } from './api-contract.generated'

export type RequestFailureKind = 'business' | 'transport' | 'protocol' | 'cancelled'
export type TrackedResult<T> = { data: T; observeId?: string }
export type RequestErrorCode =
  | RPCCode
  | `HTTP_${number}`
  | 'INVALID_RESPONSE'
  | 'REQUEST_CANCELLED'
  | 'REQUEST_TIMEOUT'
  | 'NETWORK_UNREACHABLE'

export class RequestError extends Error {
  readonly kind: RequestFailureKind
  readonly code: RequestErrorCode
  readonly httpStatus: number
  readonly requestId: string
  readonly traceId: string

  constructor(options: {
    kind: RequestFailureKind
    code: RequestErrorCode
    message: string
    httpStatus?: number
    requestId?: string
    traceId?: string
  }) {
    super(options.message)
    this.name = 'RequestError'
    this.kind = options.kind
    this.code = options.code
    this.httpStatus = options.httpStatus ?? 0
    this.requestId = options.requestId ?? ''
    this.traceId = options.traceId ?? ''
  }
}

export interface RequestLifecycleEvent {
  phase: 'start' | 'finish'
  requestId: string
  traceId: string
  method: 'GET' | 'POST' | 'DOWNLOAD'
  path: string
  display: 'foreground' | 'silent'
  error?: RequestError
}

export interface RequestOptions {
  signal?: AbortSignal
  timeoutMs?: number
  display?: 'foreground' | 'silent'
  traceId?: string
  idempotencyKey?: string
  /** 为 true 时对 GET 响应启用 ETag 条件请求缓存：自动附带 If-None-Match 并复用 304 缓存数据。 */
  etag?: boolean
}

type LifecycleListener = (event: RequestLifecycleEvent) => void

const ID_BYTES = 16
const GET_MAX_ATTEMPTS = 3
const GET_RETRY_DELAYS_MS = [500, 1_500] as const

export function newRequestId(): string {
  const bytes = new Uint8Array(ID_BYTES)
  crypto.getRandomValues(bytes)
  return Array.from(bytes, (value) => value.toString(16).padStart(2, '0')).join('')
}

interface ETagCacheEntry {
  etag: string
  data: unknown
}

const MAX_ETAG_CACHE_ENTRIES = 128

export class Requester {
  private csrfToken = ''
  private unauthorizedHandler: (() => void) | null = null
  private readonly listeners = new Set<LifecycleListener>()
  private readonly etagCache = new Map<string, ETagCacheEntry>()

  setCSRFToken(token: string | null) {
    this.csrfToken = token ?? ''
  }

  /** 清空 ETag 条件缓存（登出/会话失效时调用，避免跨登录态复用旧数据）。 */
  clearETagCache() {
    this.etagCache.clear()
  }

  setUnauthorizedHandler(handler: (() => void) | null) {
    this.unauthorizedHandler = handler
  }

  /** 主动通知未授权处理器（需鉴权通道如 SSE 探活发现会话失效时复用）。 */
  notifyUnauthorized() {
    this.unauthorizedHandler?.()
  }

  /**
   * 轻量探活当前会话（GET /api/auth/me，不重试、5s 超时）：
   * 区分会话失效（AUTH_REQUIRED / 401，并已通知未授权处理器）与临时网络/服务异常。
   */
  async probeSession(): Promise<'ok' | 'unauthorized' | 'unknown'> {
    try {
      await this.execute<unknown>(
        'GET',
        '/api/auth/me',
        undefined,
        { display: 'silent', timeoutMs: 5_000 },
        1,
      )
      return 'ok'
    } catch (error) {
      if (error instanceof RequestError && isUnauthorizedError(error)) return 'unauthorized'
      return 'unknown'
    }
  }

  subscribe(listener: LifecycleListener): () => void {
    this.listeners.add(listener)
    return () => this.listeners.delete(listener)
  }

  get<T>(
    path: RPCPathByMethod<'GET'>,
    query?: Record<string, string | number | boolean | undefined>,
    options?: RequestOptions,
  ): Promise<T> {
    const search = new URLSearchParams()
    for (const [key, value] of Object.entries(query ?? {})) {
      if (value !== undefined) search.set(key, String(value))
    }
    const suffix = search.size ? `?${search.toString()}` : ''
    return this.execute<T>('GET', path + suffix, undefined, options, GET_MAX_ATTEMPTS)
  }

  getJSON<T>(path: string, options?: RequestOptions): Promise<T> {
    return this.executeJSON<T>(path, options, GET_MAX_ATTEMPTS)
  }

  /** postJSON 面向无 RPC 信封的公开 JSON 端点（/api/sub/{token}/...，token 即鉴权）：
   * 请求/响应均为裸 JSON，错误体形如 {"error":"..."}。 */
  async postJSON<T>(
    path: string,
    body: object = {},
    options?: RequestOptions & { headers?: HeadersInit },
  ): Promise<T> {
    const requestId = newRequestId()
    const traceId = newRequestId()
    const display = options?.display ?? 'foreground'
    const lifecycle = { requestId, traceId, method: 'POST' as const, path, display }
    this.emit({ phase: 'start', ...lifecycle })
    const { signal, cleanup, abortSource } = combinedSignal(
      options?.signal,
      options?.timeoutMs ?? 15_000,
    )
    try {
      const headers = new Headers(options?.headers)
      headers.set('X-Request-ID', requestId)
      headers.set('X-Trace-ID', traceId)
      headers.set('Content-Type', 'application/json')
      const response = await fetch(path, {
        method: 'POST',
        credentials: 'include',
        headers,
        body: JSON.stringify(body),
        signal,
      })
      if (!response.ok) {
        let message = `请求失败（HTTP ${response.status}）`
        if (isJSONContentType(response.headers.get('Content-Type') ?? '')) {
          try {
            const payload = (await response.json()) as { error?: unknown }
            if (typeof payload.error === 'string' && payload.error) message = payload.error
          } catch {
            // 错误体不是 JSON：保留默认提示。
          }
        }
        throw new RequestError({
          kind: 'protocol',
          code: `HTTP_${response.status}`,
          message,
          httpStatus: response.status,
          requestId,
          traceId,
        })
      }
      const result = await parseJSON<T>(response, requestId, traceId, signal)
      this.emit({ phase: 'finish', ...lifecycle })
      return result
    } catch (error) {
      const normalized = normalizeError(error, requestId, traceId, abortSource())
      this.emit({ phase: 'finish', ...lifecycle, error: normalized })
      throw normalized
    } finally {
      cleanup()
    }
  }

  post<T>(path: RPCPathByMethod<'POST'>, body: object = {}, options?: RequestOptions): Promise<T> {
    return this.execute<T>('POST', path, body, options, 1)
  }

  postObserved<T>(
    path: RPCPathByMethod<'POST'>,
    body: object = {},
    options?: RequestOptions,
  ): Promise<TrackedResult<T>> {
    return this.executeObserved<T>('POST', path, body, options)
  }

  async download(path: string, options?: RequestOptions): Promise<void> {
    const traceId = options?.traceId ?? newRequestId()
    const requestId = newRequestId()
    const display = options?.display ?? 'foreground'
    const lifecycle = { requestId, traceId, method: 'DOWNLOAD' as const, path, display }
    this.emit({ phase: 'start', ...lifecycle })
    let requestError: RequestError | undefined
    const { signal, cleanup, abortSource } = combinedSignal(
      options?.signal,
      options?.timeoutMs ?? 30_000,
    )
    try {
      const response = await fetch(path, {
        method: 'GET',
        credentials: 'include',
        signal,
        headers: { 'X-Request-ID': requestId, 'X-Trace-ID': traceId },
      })
      const contentType = response.headers.get('Content-Type') ?? ''
      if (contentType.includes('json')) {
        const envelope = await parseEnvelope<never>(response, requestId, traceId, signal)
        const error = businessError(envelope, response.status)
        if (isUnauthorizedError(error)) this.notifyUnauthorized()
        throw error
      }
      if (!response.ok) {
        throw new RequestError({
          kind: 'transport',
          code: `HTTP_${response.status}`,
          message: `下载失败（HTTP ${response.status}）`,
          httpStatus: response.status,
          requestId,
          traceId,
        })
      }
      const blob = await response.blob()
      const disposition = response.headers.get('Content-Disposition') ?? ''
      const match = disposition.match(/filename="?([^";]+)"?/)
      const filename = match?.[1] ?? 'lattix-backup.db'
      const url = URL.createObjectURL(blob)
      const anchor = document.createElement('a')
      anchor.href = url
      anchor.download = filename
      anchor.click()
      globalThis.setTimeout(() => URL.revokeObjectURL(url), 1000)
    } catch (error) {
      requestError = normalizeError(error, requestId, traceId, abortSource())
      throw requestError
    } finally {
      cleanup()
      this.emit({ phase: 'finish', ...lifecycle, error: requestError })
    }
  }

  private async executeJSON<T>(
    path: string,
    options: RequestOptions | undefined,
    maxAttempts: number,
  ): Promise<T> {
    const traceId = options?.traceId ?? newRequestId()
    const display = options?.display ?? 'foreground'
    let lastError: RequestError | undefined

    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      const requestId = newRequestId()
      const lifecycle = { requestId, traceId, method: 'GET' as const, path, display }
      this.emit({ phase: 'start', ...lifecycle })
      const { signal, cleanup, abortSource } = combinedSignal(
        options?.signal,
        options?.timeoutMs ?? 15_000,
      )
      try {
        const response = await fetch(path, {
          method: 'GET',
          credentials: 'include',
          signal,
          headers: { 'X-Request-ID': requestId, 'X-Trace-ID': traceId },
        })
        if (!response.ok) {
          // 反代/网关错误页（HTML）优先按 Content-Type 给出清晰、带状态码的错误。
          ensureJSONResponse(response, requestId, traceId)
          throw new RequestError({
            kind: 'transport',
            code: `HTTP_${response.status}`,
            message: `请求失败（HTTP ${response.status}）`,
            httpStatus: response.status,
            requestId,
            traceId,
          })
        }
        const result = await parseJSON<T>(response, requestId, traceId, signal)
        this.emit({ phase: 'finish', ...lifecycle })
        cleanup()
        return result
      } catch (error) {
        cleanup()
        lastError = normalizeError(error, requestId, traceId, abortSource())
        this.emit({ phase: 'finish', ...lifecycle, error: lastError })
        const retryable =
          lastError.code === 'NETWORK_UNREACHABLE' || lastError.code === 'REQUEST_TIMEOUT'
        if (attempt + 1 >= maxAttempts || !retryable) throw lastError
        const retryDelay = GET_RETRY_DELAYS_MS[Math.min(attempt, GET_RETRY_DELAYS_MS.length - 1)]
        if (!(await waitForRetry(retryDelay, options?.signal))) {
          throw cancelledError(requestId, traceId)
        }
      }
    }
    throw lastError
  }

  private async execute<T>(
    method: 'GET' | 'POST',
    path: string,
    body: object | undefined,
    options: RequestOptions | undefined,
    maxAttempts: number,
  ): Promise<T> {
    const traceId = options?.traceId ?? newRequestId()
    const display = options?.display ?? 'foreground'
    const idempotencyKey = options?.idempotencyKey ?? (method === 'POST' ? newRequestId() : '')
    let lastError: RequestError | undefined

    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      const requestId = newRequestId()
      const lifecycle = { requestId, traceId, method, path, display }
      this.emit({ phase: 'start', ...lifecycle })
      const { signal, cleanup, abortSource } = combinedSignal(
        options?.signal,
        options?.timeoutMs ?? 15_000,
      )
      try {
        const headers: Record<string, string> = {
          'X-Request-ID': requestId,
          'X-Trace-ID': traceId,
        }
        if (method === 'POST') {
          headers['Content-Type'] = 'application/json'
          headers['Idempotency-Key'] = idempotencyKey
          if (this.csrfToken) headers['X-CSRF-Token'] = this.csrfToken
        }
        const etagEnabled = method === 'GET' && options?.etag === true
        const cached = etagEnabled ? this.etagCache.get(path) : undefined
        if (cached) headers['If-None-Match'] = cached.etag
        const response = await fetch(path, {
          method,
          credentials: 'include',
          headers,
          body: method === 'POST' ? JSON.stringify(body ?? {}) : undefined,
          // 手动管理 ETag 条件请求，禁用浏览器隐式缓存以免 304 被浏览器合并吞掉。
          cache: etagEnabled ? 'no-store' : undefined,
          signal,
        })
        if (etagEnabled && response.status === 304) {
          if (!cached) {
            throw new RequestError({
              kind: 'protocol',
              code: 'HTTP_304',
              message: '服务端返回了 304 但本地没有可复用的 ETag 缓存',
              httpStatus: response.status,
              requestId: response.headers.get('X-Request-ID') ?? requestId,
              traceId: response.headers.get('X-Trace-ID') ?? traceId,
            })
          }
          this.emit({ phase: 'finish', ...lifecycle })
          cleanup()
          return cached.data as T
        }
        const envelope = await parseEnvelope<T>(response, requestId, traceId, signal)
        if (!response.ok) {
          throw new RequestError({
            kind: 'protocol',
            code: envelope.code || `HTTP_${response.status}`,
            message: envelope.message || `请求协议失败（HTTP ${response.status}）`,
            httpStatus: response.status,
            requestId: envelope.request_id,
            traceId: envelope.trace_id,
          })
        }
        if (envelope.code !== 'OK' && envelope.code !== 'ACCEPTED') {
          throw businessError(envelope, response.status)
        }
        if (etagEnabled) {
          const etag = response.headers.get('ETag')
          if (etag) this.storeETag(path, etag, envelope.data)
        }
        this.emit({ phase: 'finish', ...lifecycle })
        cleanup()
        return envelope.data
      } catch (error) {
        cleanup()
        lastError = normalizeError(error, requestId, traceId, abortSource())
        if (isUnauthorizedError(lastError)) this.notifyUnauthorized()
        this.emit({ phase: 'finish', ...lifecycle, error: lastError })
        if (
          attempt + 1 >= maxAttempts ||
          lastError.kind !== 'transport' ||
          isUnauthorizedError(lastError)
        ) {
          throw lastError
        }
        const retryDelay = GET_RETRY_DELAYS_MS[Math.min(attempt, GET_RETRY_DELAYS_MS.length - 1)]
        if (!(await waitForRetry(retryDelay, options?.signal))) {
          throw cancelledError(requestId, traceId)
        }
      }
    }
    throw lastError
  }

  private async executeObserved<T>(
    method: 'POST',
    path: string,
    body: object | undefined,
    options: RequestOptions | undefined,
  ): Promise<TrackedResult<T>> {
    const traceId = options?.traceId ?? newRequestId()
    const display = options?.display ?? 'foreground'
    const idempotencyKey = options?.idempotencyKey ?? newRequestId()
    const requestId = newRequestId()
    const lifecycle = { requestId, traceId, method, path, display }
    this.emit({ phase: 'start', ...lifecycle })
    const { signal, cleanup, abortSource } = combinedSignal(
      options?.signal,
      options?.timeoutMs ?? 15_000,
    )
    try {
      const headers: Record<string, string> = {
        'Content-Type': 'application/json',
        'Idempotency-Key': idempotencyKey,
        'X-Request-ID': requestId,
        'X-Trace-ID': traceId,
      }
      if (this.csrfToken) headers['X-CSRF-Token'] = this.csrfToken
      const response = await fetch(path, {
        method,
        credentials: 'include',
        headers,
        body: JSON.stringify(body ?? {}),
        signal,
      })
      const envelope = await parseEnvelope<T>(response, requestId, traceId, signal)
      if (!response.ok) {
        throw new RequestError({
          kind: 'protocol',
          code: envelope.code || `HTTP_${response.status}`,
          message: envelope.message || `请求协议失败（HTTP ${response.status}）`,
          httpStatus: response.status,
          requestId: envelope.request_id,
          traceId: envelope.trace_id,
        })
      }
      if (envelope.code !== 'OK' && envelope.code !== 'ACCEPTED') {
        const error = businessError(envelope, response.status)
        if (isUnauthorizedError(error)) this.notifyUnauthorized()
        throw error
      }
      this.emit({ phase: 'finish', ...lifecycle })
      cleanup()
      return { data: envelope.data, observeId: envelope.observe_id }
    } catch (error) {
      cleanup()
      const lastError = normalizeError(error, requestId, traceId, abortSource())
      this.emit({ phase: 'finish', ...lifecycle, error: lastError })
      throw lastError
    }
  }

  private storeETag(path: string, etag: string, data: unknown) {
    if (!this.etagCache.has(path) && this.etagCache.size >= MAX_ETAG_CACHE_ENTRIES) {
      const oldest = this.etagCache.keys().next().value
      if (oldest !== undefined) this.etagCache.delete(oldest)
    }
    this.etagCache.set(path, { etag, data })
  }

  private emit(event: RequestLifecycleEvent) {
    for (const listener of this.listeners) listener(event)
  }
}

async function parseEnvelope<T>(
  response: Response,
  fallbackRequestId: string,
  fallbackTraceId: string,
  signal?: AbortSignal,
): Promise<RPCEnvelope<T> & { observe_id?: string }> {
  if (signal?.aborted) throw signal.reason
  ensureJSONResponse(response, fallbackRequestId, fallbackTraceId)
  let value: unknown
  try {
    value = await response.json()
  } catch (error) {
    // 超时/取消不是协议错误：原样抛出，交给 normalizeError(abortSource) 归类。
    if (isAbortError(error, signal)) throw error
    throw invalidJSONError(response, fallbackRequestId, fallbackTraceId)
  }
  if (!isRecord(value)) {
    throw invalidEnvelope(response.status, fallbackRequestId, fallbackTraceId)
  }
  const {
    code,
    message,
    data,
    request_id: requestId,
    trace_id: traceId,
    observe_id: observeId,
  } = value
  if (
    !(isRPCCode(code) || isProtocolCode(code)) ||
    typeof message !== 'string' ||
    !isMessageId(requestId) ||
    !isMessageId(traceId) ||
    !('data' in value)
  ) {
    throw invalidEnvelope(response.status, fallbackRequestId, fallbackTraceId)
  }
  return {
    code,
    message,
    data: data as T,
    request_id: requestId,
    trace_id: traceId,
    ...(observeId !== undefined ? { observe_id: observeId as string } : {}),
  }
}

async function parseJSON<T>(
  response: Response,
  requestId: string,
  traceId: string,
  signal?: AbortSignal,
): Promise<T> {
  if (signal?.aborted) throw signal.reason
  ensureJSONResponse(response, requestId, traceId)
  try {
    return (await response.json()) as T
  } catch (error) {
    if (isAbortError(error, signal)) throw error
    throw invalidJSONError(response, requestId, traceId)
  }
}

/** 反代/网关错误页（如 nginx 502 HTML）不是 JSON：按传输错误上报并带上 HTTP 状态。 */
function ensureJSONResponse(response: Response, requestId: string, traceId: string): void {
  const contentType = response.headers.get('Content-Type')
  if (!contentType || isJSONContentType(contentType)) return
  throw new RequestError({
    kind: 'transport',
    code: `HTTP_${response.status}`,
    message: `服务端返回了非 JSON 响应（HTTP ${response.status}）`,
    httpStatus: response.status,
    requestId: response.headers.get('X-Request-ID') ?? requestId,
    traceId: response.headers.get('X-Trace-ID') ?? traceId,
  })
}

function isJSONContentType(contentType: string): boolean {
  return contentType.toLowerCase().includes('json')
}

/** AbortError（超时/父级取消）必须原样抛出，由 normalizeError 结合 abortSource 归类。 */
function isAbortError(error: unknown, signal?: AbortSignal): boolean {
  if (signal?.aborted) return true
  if (error instanceof DOMException) return error.name === 'AbortError'
  return error instanceof Error && error.name === 'AbortError'
}

function invalidJSONError(
  response: Response,
  fallbackRequestId: string,
  fallbackTraceId: string,
): RequestError {
  return new RequestError({
    kind: 'protocol',
    code: 'INVALID_RESPONSE',
    message: '服务端返回了无效 JSON',
    httpStatus: response.status,
    requestId: response.headers.get('X-Request-ID') ?? fallbackRequestId,
    traceId: response.headers.get('X-Trace-ID') ?? fallbackTraceId,
  })
}

function invalidEnvelope(httpStatus: number, requestId: string, traceId: string): RequestError {
  return new RequestError({
    kind: 'protocol',
    code: 'INVALID_RESPONSE',
    message: '服务端响应不符合 RPC 信封',
    httpStatus,
    requestId,
    traceId,
  })
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

function isProtocolCode(value: unknown): value is `HTTP_${number}` {
  return typeof value === 'string' && /^HTTP_[1-5]\d{2}$/.test(value)
}

function isUnauthorizedError(error: RequestError): boolean {
  return error.code === 'AUTH_REQUIRED' || error.code === 'HTTP_401' || error.httpStatus === 401
}

function isMessageId(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{32}$/.test(value)
}

function businessError<T>(envelope: RPCEnvelope<T>, httpStatus: number): RequestError {
  return new RequestError({
    kind: isRPCCode(envelope.code) ? 'business' : 'protocol',
    code: envelope.code,
    message: envelope.message || envelope.code,
    httpStatus,
    requestId: envelope.request_id,
    traceId: envelope.trace_id,
  })
}

type AbortSource = 'parent' | 'timeout' | null

function normalizeError(
  error: unknown,
  requestId: string,
  traceId: string,
  abortSource: AbortSource = null,
): RequestError {
  if (error instanceof RequestError) return error
  if (abortSource === 'timeout') {
    return new RequestError({
      kind: 'transport',
      code: 'REQUEST_TIMEOUT',
      message: '请求超时',
      requestId,
      traceId,
    })
  }
  if (abortSource === 'parent' || (error instanceof DOMException && error.name === 'AbortError')) {
    return cancelledError(requestId, traceId)
  }
  return new RequestError({
    kind: 'transport',
    code: 'NETWORK_UNREACHABLE',
    message: error instanceof Error ? error.message : '网络不可达',
    requestId,
    traceId,
  })
}

function cancelledError(requestId: string, traceId: string): RequestError {
  return new RequestError({
    kind: 'cancelled',
    code: 'REQUEST_CANCELLED',
    message: '请求已取消',
    requestId,
    traceId,
  })
}

function combinedSignal(parent: AbortSignal | undefined, timeoutMs: number) {
  const controller = new AbortController()
  let source: AbortSource = null
  const timeout = globalThis.setTimeout(() => {
    if (source === null) source = 'timeout'
    controller.abort()
  }, timeoutMs)
  const abort = () => {
    if (source === null) source = 'parent'
    controller.abort(parent?.reason)
  }
  if (parent?.aborted) {
    abort()
  } else {
    parent?.addEventListener('abort', abort, { once: true })
  }
  return {
    signal: controller.signal,
    abortSource: () => source,
    cleanup: () => {
      globalThis.clearTimeout(timeout)
      parent?.removeEventListener('abort', abort)
    },
  }
}

function waitForRetry(delayMs: number, signal?: AbortSignal): Promise<boolean> {
  if (signal?.aborted) return Promise.resolve(false)
  return new Promise((resolve) => {
    const finish = (ready: boolean) => {
      globalThis.clearTimeout(timer)
      signal?.removeEventListener('abort', onAbort)
      resolve(ready)
    }
    const timer = globalThis.setTimeout(() => finish(true), delayMs)
    const onAbort = () => finish(false)
    signal?.addEventListener('abort', onAbort, { once: true })
  })
}

export const requester = new Requester()
