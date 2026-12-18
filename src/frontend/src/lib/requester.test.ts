import { afterEach, describe, expect, it, vi } from 'vitest'

import { RequestError, Requester, type RequestLifecycleEvent } from './requester'

const REQUEST_ID = '0123456789abcdef0123456789abcdef'
const TRACE_ID = 'fedcba9876543210fedcba9876543210'

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

function envelope(code: string, data: unknown = null, message = '') {
  return {
    code,
    message,
    data,
    request_id: REQUEST_ID,
    trace_id: TRACE_ID,
  }
}

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('Requester', () => {
  it('reads raw JSON endpoints through the shared lifecycle', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(jsonResponse({ title: 'Lattix', nodes_count: 8 })),
    )
    vi.stubGlobal('fetch', fetchMock)

    const client = new Requester()
    const events: RequestLifecycleEvent[] = []
    client.subscribe((event) => events.push(event))

    await expect(
      client.getJSON<{ title: string; nodes_count: number }>('/api/sub/token/info', {
        traceId: TRACE_ID,
      }),
    ).resolves.toEqual({ title: 'Lattix', nodes_count: 8 })

    expect(fetchMock).toHaveBeenCalledOnce()
    expect(fetchMock.mock.calls[0]?.[1]?.headers).toMatchObject({ 'X-Trace-ID': TRACE_ID })
    expect(events).toHaveLength(2)
    expect(events[0]).toMatchObject({ phase: 'start', method: 'GET' })
    expect(events[1]).toMatchObject({ phase: 'finish', method: 'GET' })
  })

  it('sends async preferences with the raw JSON request headers', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(jsonResponse({ id: 'job-1', status: 'queued' }, 202)),
    )
    vi.stubGlobal('fetch', fetchMock)

    await expect(
      new Requester().postJSON(
        '/api/sub/token/template-config/reset',
        {},
        {
          headers: { Prefer: 'respond-async' },
        },
      ),
    ).resolves.toEqual({ id: 'job-1', status: 'queued' })

    const headers = new Headers(fetchMock.mock.calls[0]?.[1]?.headers)
    expect(headers.get('Prefer')).toBe('respond-async')
    expect(headers.get('Content-Type')).toBe('application/json')
    expect(headers.get('X-Request-ID')).toMatch(/^[0-9a-f]{32}$/)
  })

  it('returns data from a valid envelope and emits a balanced lifecycle', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(jsonResponse(envelope('OK', { username: 'admin' }))),
    )
    vi.stubGlobal('fetch', fetchMock)

    const client = new Requester()
    const events: RequestLifecycleEvent[] = []
    client.subscribe((event) => {
      events.push(event)
    })
    client.setCSRFToken('csrf-token')

    await expect(
      client.post<{ username: string }>(
        '/api/auth/login',
        { username: 'admin', password: 'secret' },
        { traceId: TRACE_ID, idempotencyKey: 'operation-key' },
      ),
    ).resolves.toEqual({ username: 'admin' })

    expect(fetchMock).toHaveBeenCalledTimes(1)
    const [path, init] = fetchMock.mock.calls[0]!
    expect(path).toBe('/api/auth/login')
    expect(init?.method).toBe('POST')
    expect(init?.body).toBe(JSON.stringify({ username: 'admin', password: 'secret' }))
    expect(init?.headers).toMatchObject({
      'Content-Type': 'application/json',
      'Idempotency-Key': 'operation-key',
      'X-CSRF-Token': 'csrf-token',
      'X-Trace-ID': TRACE_ID,
    })
    expect(events).toHaveLength(2)
    expect(events[0]).toMatchObject({ phase: 'start', method: 'POST', traceId: TRACE_ID })
    expect(events[1]).toMatchObject({
      phase: 'finish',
      method: 'POST',
      requestId: events[0]?.requestId,
      traceId: TRACE_ID,
    })
    expect(events[0]?.requestId).toMatch(/^[0-9a-f]{32}$/)
    expect(events[1]?.error).toBeUndefined()
  })

  it('narrows an authentication envelope to a business error', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(jsonResponse(envelope('AUTH_REQUIRED', null, 'login required'))),
    )
    vi.stubGlobal('fetch', fetchMock)

    const client = new Requester()
    const onUnauthorized = vi.fn()
    client.setUnauthorizedHandler(onUnauthorized)

    const request = client.get('/api/auth/me', undefined, { traceId: TRACE_ID })

    await expect(request).rejects.toMatchObject({
      name: 'RequestError',
      kind: 'business',
      code: 'AUTH_REQUIRED',
      message: 'login required',
      requestId: REQUEST_ID,
      traceId: TRACE_ID,
    })
    expect(onUnauthorized).toHaveBeenCalledOnce()
    expect(fetchMock).toHaveBeenCalledOnce()
  })

  it('rejects an unknown response code as an invalid protocol envelope', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(jsonResponse(envelope('UNKNOWN_CODE'))),
    )
    vi.stubGlobal('fetch', fetchMock)

    const request = new Requester().get('/api/auth/me', undefined, { traceId: TRACE_ID })
    const error = await request.catch((reason: unknown) => reason)

    expect(error).toBeInstanceOf(RequestError)
    expect(error).toMatchObject({
      kind: 'protocol',
      code: 'INVALID_RESPONSE',
      httpStatus: 200,
      traceId: TRACE_ID,
    })
    expect((error as RequestError).requestId).toMatch(/^[0-9a-f]{32}$/)
    expect((error as RequestError).requestId).not.toBe(REQUEST_ID)
  })

  it('classifies HTTP protocol envelopes separately from business failures', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(jsonResponse(envelope('HTTP_415', null, 'unsupported content type'), 415)),
    )
    vi.stubGlobal('fetch', fetchMock)

    await expect(new Requester().get('/api/auth/me')).rejects.toMatchObject({
      kind: 'protocol',
      code: 'HTTP_415',
      httpStatus: 415,
      requestId: REQUEST_ID,
      traceId: TRACE_ID,
    })
  })

  it('normalizes an aborted request and closes its lifecycle', async () => {
    const fetchMock = vi.fn(
      (_input: RequestInfo | URL, init?: RequestInit) =>
        new Promise<Response>((_resolve, reject) => {
          const signal = init?.signal
          if (!signal) throw new Error('missing request signal')
          const rejectAbort = () => reject(signal.reason)
          if (signal.aborted) rejectAbort()
          else signal.addEventListener('abort', rejectAbort, { once: true })
        }),
    )
    vi.stubGlobal('fetch', fetchMock)

    const client = new Requester()
    const events: RequestLifecycleEvent[] = []
    client.subscribe((event) => {
      events.push(event)
    })
    const controller = new AbortController()

    const request = client.get('/api/auth/me', undefined, {
      signal: controller.signal,
      traceId: TRACE_ID,
    })
    controller.abort()

    await expect(request).rejects.toMatchObject({
      kind: 'cancelled',
      code: 'REQUEST_CANCELLED',
      traceId: TRACE_ID,
    })
    expect(fetchMock).toHaveBeenCalledOnce()
    expect(events).toHaveLength(2)
    expect(events[1]?.error).toMatchObject({
      kind: 'cancelled',
      code: 'REQUEST_CANCELLED',
    })
  })

  it('retries a timed-out GET after a short recovery delay', async () => {
    vi.useFakeTimers()
    const fetchMock = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      if (fetchMock.mock.calls.length > 1) {
        return Promise.resolve(jsonResponse(envelope('OK', { username: 'admin' })))
      }
      return new Promise<Response>((_resolve, reject) => {
        const signal = init?.signal
        if (!signal) throw new Error('missing request signal')
        signal.addEventListener('abort', () => reject(signal.reason), { once: true })
      })
    })
    vi.stubGlobal('fetch', fetchMock)

    const request = new Requester().get<{ username: string }>('/api/auth/me', undefined, {
      timeoutMs: 100,
      traceId: TRACE_ID,
    })

    await vi.advanceTimersByTimeAsync(100)
    await vi.advanceTimersByTimeAsync(500)

    await expect(request).resolves.toEqual({ username: 'admin' })
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('postObserved resolves observeId from envelope', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(
        jsonResponse({
          ...envelope('OK', { id: 42 }),
          observe_id: '0123456789abcdef0123456789abcdef',
        }),
      ),
    )
    vi.stubGlobal('fetch', fetchMock)

    const client = new Requester()
    client.setCSRFToken('csrf-token')

    await expect(
      client.postObserved<{ id: number }>(
        '/api/server/rebuild-xray',
        { server_id: 1 },
        {
          traceId: TRACE_ID,
        },
      ),
    ).resolves.toEqual({
      data: { id: 42 },
      observeId: '0123456789abcdef0123456789abcdef',
    })
    expect(fetchMock).toHaveBeenCalledOnce()
    const [path, init] = fetchMock.mock.calls[0]!
    expect(path).toBe('/api/server/rebuild-xray')
    expect(init?.headers).toMatchObject({
      'Content-Type': 'application/json',
      'Idempotency-Key': expect.stringMatching(/^[0-9a-f]{32}$/),
      'X-CSRF-Token': 'csrf-token',
    })
  })

  it('postObserved resolves undefined observeId when envelope lacks it', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(jsonResponse(envelope('OK', { id: 42 }))),
    )
    vi.stubGlobal('fetch', fetchMock)

    const result = await new Requester().postObserved<{ id: number }>('/api/server/rebuild-xray', {
      server_id: 1,
    })

    expect(result.data).toEqual({ id: 42 })
    expect(result.observeId).toBeUndefined()
  })

  it('maps a timeout while reading the body to a request timeout', async () => {
    vi.useFakeTimers()
    const fetchMock = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      const signal = init?.signal
      if (!signal) throw new Error('missing request signal')
      return Promise.resolve({
        ok: true,
        status: 200,
        headers: new Headers({ 'Content-Type': 'application/json' }),
        json: () =>
          new Promise((_resolve, reject) => {
            const rejectAbort = () => reject(signal.reason)
            if (signal.aborted) rejectAbort()
            else signal.addEventListener('abort', rejectAbort, { once: true })
          }),
      } as Response)
    })
    vi.stubGlobal('fetch', fetchMock)

    const failure = new Requester()
      .post('/api/auth/login', {}, { timeoutMs: 100, traceId: TRACE_ID })
      .catch((reason: unknown) => reason)

    await vi.advanceTimersByTimeAsync(100)

    const error = await failure
    expect(error).toBeInstanceOf(RequestError)
    expect(error).toMatchObject({
      kind: 'transport',
      code: 'REQUEST_TIMEOUT',
      traceId: TRACE_ID,
    })
    expect(fetchMock).toHaveBeenCalledOnce()
  })

  it('maps a parent cancellation while reading the body to a cancelled request', async () => {
    const controller = new AbortController()
    let notifyBodyStarted: () => void = () => {}
    const bodyStarted = new Promise<void>((resolve) => {
      notifyBodyStarted = () => resolve()
    })
    const fetchMock = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      const signal = init?.signal
      if (!signal) throw new Error('missing request signal')
      return Promise.resolve({
        ok: true,
        status: 200,
        headers: new Headers({ 'Content-Type': 'application/json' }),
        json: () => {
          notifyBodyStarted()
          return new Promise((_resolve, reject) => {
            const rejectAbort = () => reject(signal.reason)
            if (signal.aborted) rejectAbort()
            else signal.addEventListener('abort', rejectAbort, { once: true })
          })
        },
      } as Response)
    })
    vi.stubGlobal('fetch', fetchMock)

    const failure = new Requester()
      .post('/api/auth/login', {}, { signal: controller.signal, traceId: TRACE_ID })
      .catch((reason: unknown) => reason)

    await bodyStarted
    controller.abort()

    const error = await failure
    expect(error).toBeInstanceOf(RequestError)
    expect(error).toMatchObject({
      kind: 'cancelled',
      code: 'REQUEST_CANCELLED',
      traceId: TRACE_ID,
    })
  })

  it('reports a non-JSON proxy error page with its HTTP status', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(
        new Response('<html><body>502 Bad Gateway</body></html>', {
          status: 502,
          headers: { 'Content-Type': 'text/html' },
        }),
      ),
    )
    vi.stubGlobal('fetch', fetchMock)

    const error = await new Requester()
      .post('/api/auth/login', {}, { traceId: TRACE_ID })
      .catch((reason: unknown) => reason)

    expect(error).toBeInstanceOf(RequestError)
    expect(error).toMatchObject({
      kind: 'transport',
      code: 'HTTP_502',
      httpStatus: 502,
      message: '服务端返回了非 JSON 响应（HTTP 502）',
    })
    expect(fetchMock).toHaveBeenCalledOnce()
  })

  it('keeps a malformed JSON body as a protocol failure', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(
        new Response('{"title": ', {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
      ),
    )
    vi.stubGlobal('fetch', fetchMock)

    const error = await new Requester()
      .getJSON('/api/sub/token/info', { traceId: TRACE_ID })
      .catch((reason: unknown) => reason)

    expect(error).toBeInstanceOf(RequestError)
    expect(error).toMatchObject({
      kind: 'protocol',
      code: 'INVALID_RESPONSE',
      httpStatus: 200,
      message: '服务端返回了无效 JSON',
      traceId: TRACE_ID,
    })
    expect(fetchMock).toHaveBeenCalledOnce()
  })
})

describe('Requester ETag caching', () => {
  it('attaches If-None-Match and reuses the cached data reference on 304', async () => {
    const data = { servers: [{ id: 1 }, { id: 2 }] }
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) => {
      if (fetchMock.mock.calls.length === 1) {
        return Promise.resolve(
          new Response(JSON.stringify(envelope('OK', data)), {
            status: 200,
            headers: { 'Content-Type': 'application/json', ETag: 'W/"v1"' },
          }),
        )
      }
      return Promise.resolve(new Response(null, { status: 304, headers: { ETag: 'W/"v1"' } }))
    })
    vi.stubGlobal('fetch', fetchMock)

    const client = new Requester()
    const events: RequestLifecycleEvent[] = []
    client.subscribe((event) => events.push(event))

    const first = await client.get<typeof data>('/api/server/list', undefined, {
      etag: true,
      traceId: TRACE_ID,
    })
    expect(first).toEqual(data)
    const firstHeaders = fetchMock.mock.calls[0]?.[1]?.headers as Record<string, string>
    expect(firstHeaders['If-None-Match']).toBeUndefined()
    expect(fetchMock.mock.calls[0]?.[1]?.cache).toBe('no-store')

    const second = await client.get<typeof data>('/api/server/list', undefined, {
      etag: true,
      traceId: TRACE_ID,
    })
    expect(second).toBe(first)
    const secondHeaders = fetchMock.mock.calls[1]?.[1]?.headers as Record<string, string>
    expect(secondHeaders['If-None-Match']).toBe('W/"v1"')
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(events.filter((event) => event.phase === 'finish')).toHaveLength(2)
    expect(events.every((event) => event.error === undefined)).toBe(true)
  })

  it('updates the cached ETag and data when the server returns a new 200', async () => {
    const firstData = { count: 1 }
    const secondData = { count: 2 }
    const fetchMock = vi
      .fn((_input: RequestInfo | URL, _init?: RequestInit) => Promise.resolve(new Response('')))
      .mockImplementationOnce(() =>
        Promise.resolve(
          new Response(JSON.stringify(envelope('OK', firstData)), {
            status: 200,
            headers: { 'Content-Type': 'application/json', ETag: 'W/"v1"' },
          }),
        ),
      )
      .mockImplementationOnce(() =>
        Promise.resolve(
          new Response(JSON.stringify(envelope('OK', secondData)), {
            status: 200,
            headers: { 'Content-Type': 'application/json', ETag: 'W/"v2"' },
          }),
        ),
      )
      .mockImplementationOnce(() => Promise.resolve(new Response(null, { status: 304 })))
    vi.stubGlobal('fetch', fetchMock)

    const client = new Requester()
    const first = await client.get<{ count: number }>('/api/user/list', undefined, { etag: true })
    const second = await client.get<{ count: number }>('/api/user/list', undefined, { etag: true })
    expect(first).toEqual(firstData)
    expect(second).toEqual(secondData)
    expect(second).not.toBe(first)

    const third = await client.get<{ count: number }>('/api/user/list', undefined, { etag: true })
    expect(third).toBe(second)
    const thirdHeaders = fetchMock.mock.calls[2]?.[1]?.headers as Record<string, string>
    expect(thirdHeaders['If-None-Match']).toBe('W/"v2"')
  })

  it('only sends conditional headers for etag-capable requests and clears on logout', async () => {
    const fetchMock = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
      Promise.resolve(
        new Response(JSON.stringify(envelope('OK', { items: [] })), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: 'W/"v1"' },
        }),
      ),
    )
    vi.stubGlobal('fetch', fetchMock)
    const client = new Requester()
    await client.get('/api/server/list', undefined, { etag: true })

    await client.get('/api/server/list')
    const plainHeaders = fetchMock.mock.calls[1]?.[1]?.headers as Record<string, string>
    expect(plainHeaders['If-None-Match']).toBeUndefined()

    await client.get('/api/server/list', undefined, { etag: true })
    const cachedHeaders = fetchMock.mock.calls[2]?.[1]?.headers as Record<string, string>
    expect(cachedHeaders['If-None-Match']).toBe('W/"v1"')

    client.clearETagCache()
    await client.get('/api/server/list', undefined, { etag: true })
    const clearedHeaders = fetchMock.mock.calls[3]?.[1]?.headers as Record<string, string>
    expect(clearedHeaders['If-None-Match']).toBeUndefined()
  })

  it('reports a protocol error when receiving 304 without a local cache entry', async () => {
    const fetchMock = vi.fn(() => Promise.resolve(new Response(null, { status: 304 })))
    vi.stubGlobal('fetch', fetchMock)

    const error = await new Requester()
      .get('/api/server/list', undefined, { etag: true })
      .catch((reason: unknown) => reason)
    expect(error).toBeInstanceOf(RequestError)
    expect(error).toMatchObject({
      kind: 'protocol',
      code: 'HTTP_304',
      httpStatus: 304,
    })
  })
})
