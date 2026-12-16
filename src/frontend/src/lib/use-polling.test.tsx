// @vitest-environment happy-dom
import { act, useRef } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { pollingBackoffDelay, usePolling, type PollingLoad } from './use-polling'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

let hidden = false

function PollingProbe({
  load,
  intervalMs = 5000,
  enabled,
}: {
  load: PollingLoad
  intervalMs?: number
  enabled?: boolean
}) {
  const requestRef = useRef(0)
  usePolling(load, requestRef, intervalMs, enabled === undefined ? undefined : { enabled })
  return null
}

async function mount(load: PollingLoad, options?: { intervalMs?: number; enabled?: boolean }) {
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
})
