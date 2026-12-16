// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { RequestStateProvider } from './request-state-provider'
import { useRequestState, type RequestState } from './request-state-context'
import { requester, type RequestError } from './requester'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

let renders = 0
let latest: RequestState | null = null

function Probe() {
  renders += 1
  latest = useRequestState()
  return <span>{latest.foregroundPendingCount}</span>
}

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

let host: HTMLDivElement
let root: Root

beforeEach(async () => {
  renders = 0
  latest = null
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
  await act(async () => {
    root.render(
      <RequestStateProvider>
        <Probe />
      </RequestStateProvider>,
    )
  })
})

afterEach(async () => {
  await act(async () => root.unmount())
  host.remove()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

async function flush() {
  await act(async () => {
    await Promise.resolve()
    await Promise.resolve()
  })
}

describe('RequestStateProvider', () => {
  it('ignores silent background polling lifecycle events', async () => {
    const fetchMock = vi.fn(async () => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    expect(renders).toBe(1)

    await act(async () => {
      await requester.getJSON('/api/silent-poll', { display: 'silent' })
    })
    await flush()

    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(renders).toBe(1)
    expect(latest).toMatchObject({ foregroundPendingCount: 0, pendingCount: 0 })

    // 静默请求的传输错误也不应更新 Context，避免重启窗口反复重渲染壳层。
    vi.stubGlobal('fetch', async () => new Response('gateway error', { status: 502 }))
    await act(async () => {
      await requester.getJSON('/api/silent-fail', { display: 'silent' }).catch(() => {})
    })
    await flush()
    expect(renders).toBe(1)
    expect(latest).toMatchObject({ lastTransportError: null })
  })

  it('tracks foreground request start/finish and transport errors', async () => {
    let resolveFetch: ((response: Response) => void) | null = null
    vi.stubGlobal(
      'fetch',
      vi.fn(
        () =>
          new Promise<Response>((resolve) => {
            resolveFetch = resolve
          }),
      ),
    )
    expect(renders).toBe(1)

    let pending: Promise<{ ok: boolean }> = Promise.resolve({ ok: false })
    await act(async () => {
      pending = requester.getJSON<{ ok: boolean }>('/api/foreground')
      await Promise.resolve()
    })
    expect(renders).toBe(2)
    expect(latest?.foregroundPendingCount).toBe(1)
    expect(latest?.pendingCount).toBe(1)

    await act(async () => {
      resolveFetch?.(jsonResponse({ ok: true }))
      await pending
    })
    expect(renders).toBe(3)
    expect(latest?.foregroundPendingCount).toBe(0)

    let failed: Promise<unknown> = Promise.resolve()
    await act(async () => {
      vi.stubGlobal('fetch', async () => jsonResponse({ message: 'bad gateway' }, 502))
      failed = requester.getJSON('/api/foreground-fail').catch((error: unknown) => error)
      await failed
    })
    await flush()
    expect(renders).toBe(4)
    const error = (await failed) as RequestError
    expect(error.kind).toBe('transport')
    expect(latest?.lastTransportError).toBe(error)
  })
})
