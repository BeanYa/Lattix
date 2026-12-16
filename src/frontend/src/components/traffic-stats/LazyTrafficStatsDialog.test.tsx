// @vitest-environment happy-dom
import { act, type ReactElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { TrafficStatsDialogController } from './use-traffic-stats-dialog'
import { LazyTrafficStatsDialog } from './LazyTrafficStatsDialog'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

function makeController(): TrafficStatsDialogController {
  return {
    scope: { kind: 'server', serverId: 1, serverName: 'Tokyo' },
    rangeKey: '7d',
    customRange: { from: '2026-12-01', to: '2026-12-15' },
    setCustomRange: () => {},
    points: [],
    rows: [],
    loading: false,
    open: () => {},
    close: vi.fn(),
    setRange: () => {},
    drillRow: () => {},
  } as unknown as TrafficStatsDialogController
}

function LoadedDialog({ controller }: { controller: TrafficStatsDialogController }) {
  return <div>已加载流量统计：{controller.scope?.serverName}</div>
}

let host: HTMLDivElement | null = null
let root: Root | null = null

async function flush() {
  await act(async () => {
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
  })
}

async function render(element: ReactElement) {
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
  await act(async () => {
    root?.render(element)
  })
  await flush()
}

function findButton(label: string): HTMLButtonElement | undefined {
  return [...document.body.querySelectorAll<HTMLButtonElement>('button')].find(
    (button) => button.textContent?.trim() === label,
  )
}

afterEach(async () => {
  if (root) {
    await act(async () => root?.unmount())
    root = null
  }
  host?.remove()
  host = null
  document.body.innerHTML = ''
  vi.restoreAllMocks()
})

describe('LazyTrafficStatsDialog', () => {
  it('renders a non-empty loading fallback while the lazy chunk is pending', async () => {
    let resolveModule: ((module: { default: typeof LoadedDialog }) => void) | null = null
    const loadDialog = () =>
      new Promise<{ default: typeof LoadedDialog }>((resolve) => {
        resolveModule = resolve
      })
    await render(<LazyTrafficStatsDialog controller={makeController()} loadDialog={loadDialog} />)
    expect(document.body.textContent).toContain('正在加载图表组件')
    expect(document.body.textContent).not.toContain('已加载流量统计')

    await act(async () => {
      resolveModule?.({ default: LoadedDialog })
      await Promise.resolve()
      await Promise.resolve()
    })
    await flush()
    expect(document.body.textContent).toContain('已加载流量统计：Tokyo')
  })

  it('catches lazy chunk load failure and retries successfully', async () => {
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {})
    let attempts = 0
    const loadDialog = vi.fn(async () => {
      attempts += 1
      if (attempts === 1) throw new Error('Failed to fetch dynamically imported module')
      return { default: LoadedDialog }
    })

    await render(<LazyTrafficStatsDialog controller={makeController()} loadDialog={loadDialog} />)
    expect(consoleError).toHaveBeenCalled()
    expect(document.body.textContent).toContain('流量统计加载失败')
    expect(document.body.textContent).toContain('重试')
    expect(document.body.textContent).toContain('刷新页面')
    expect(loadDialog).toHaveBeenCalledTimes(1)

    const reload = vi.spyOn(window.location, 'reload').mockImplementation(() => {})
    const refreshButton = findButton('刷新页面')
    expect(refreshButton).toBeDefined()
    await act(async () => {
      refreshButton?.click()
    })
    expect(reload).toHaveBeenCalledOnce()

    const retryButton = findButton('重试')
    expect(retryButton).toBeDefined()
    await act(async () => {
      retryButton?.click()
      await Promise.resolve()
      await Promise.resolve()
    })
    await flush()
    expect(loadDialog).toHaveBeenCalledTimes(2)
    expect(document.body.textContent).not.toContain('流量统计加载失败')
    expect(document.body.textContent).toContain('已加载流量统计：Tokyo')
    consoleError.mockRestore()
  })
})
