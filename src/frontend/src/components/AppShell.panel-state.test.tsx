// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { Router } from 'wouter'

import { AppShell } from './AppShell'
import { AuthContext } from '@/lib/auth-context'
import { ThemeProvider } from '@/lib/theme'

const panelSnapshot = {
  panel_instance_id: 'test-panel',
  state: 'active',
  epoch: 'test',
  revision: 1,
  entered_at: '2026-10-26T00:00:00Z',
  retry_policy: { min_ms: 100, max_ms: 1000 },
  latency_resume_window_ms: 5000,
}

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

let root: Root
let container: HTMLDivElement

beforeEach(async () => {
  vi.useFakeTimers()
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
  const panelOutcomes = ['ok', 'fail', 'fail', 'fail']
  let panelCalls = 0
  vi.stubGlobal('fetch', async (input: string) => {
    const path = new URL(input, 'http://localhost').pathname
    switch (path) {
      case '/api/panel/state': {
        const outcome = panelOutcomes[Math.min(panelCalls, panelOutcomes.length - 1)]
        panelCalls += 1
        return outcome === 'ok' ? envelope(panelSnapshot) : envelope(null, 'HTTP_500')
      }
      case '/api/server/list':
      case '/api/chain/list':
      case '/api/user/list':
        return envelope([])
      case '/api/panel/get-update-status':
        return envelope({
          running: false,
          stage: '',
          percent: 0,
          message: '',
          current_version: 'v0.1.37',
          target_version: '',
        })
      default:
        throw new Error(`unexpected request: ${path}`)
    }
  })
  container = document.createElement('div')
  document.body.append(container)
  root = createRoot(container)
  await act(async () => {
    root.render(
      <Router ssrPath="/settings/system">
        <AuthContext.Provider
          value={{
            username: 'admin',
            loading: false,
            login: async () => {},
            logout: async () => {},
          }}
        >
          <ThemeProvider>
            <AppShell>
              <p>设置页面</p>
            </AppShell>
          </ThemeProvider>
        </AuthContext.Provider>
      </Router>,
    )
    await Promise.resolve()
    await Promise.resolve()
  })
})

afterEach(async () => {
  await act(async () => root.unmount())
  container.remove()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
    await Promise.resolve()
    await Promise.resolve()
  })
}

describe('AppShell panel state grace period', () => {
  it('shows reconnecting for the first 1–2 failures and OFFLINE only at the third', async () => {
    const chip = () => container.querySelector<HTMLElement>('[data-panel-connection]')!
    expect(chip().getAttribute('data-panel-connection')).toBe('live')
    expect(chip().textContent).toContain('ACTIVE')

    await advance(5000)
    expect(chip().getAttribute('data-panel-connection')).toBe('reconnecting')
    expect(chip().textContent).toContain('RECONNECTING')
    expect(chip().textContent).not.toContain('OFFLINE')
    expect(chip().getAttribute('title')).toContain('重连中')
    expect(chip().getAttribute('title')).toContain('ACTIVE')

    await advance(10_000)
    expect(chip().getAttribute('data-panel-connection')).toBe('reconnecting')
    expect(chip().textContent).not.toContain('OFFLINE')

    await advance(20_000)
    expect(chip().getAttribute('data-panel-connection')).toBe('offline')
    expect(chip().textContent).toContain('OFFLINE')
  })
})
