// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { ThemeProvider } from '@/lib/theme'
import type { Server } from '@/lib/types'

import { AppDialogProvider } from './AppDialogProvider'
import { ServerMonitorGrid } from './ServerMonitor'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

function makeServer(overrides: Partial<Server> & { id: number; alias: string }): Server {
  return {
    kind: 'managed',
    connection_state: 'online',
    last_connected_at: '2026-12-15T10:00:00Z',
    last_disconnected_at: null,
    last_reconnected_at: null,
    reconnect_count: 0,
    last_disconnect_reason: '',
    last_seen_at: '2026-12-15T10:00:00Z',
    xray_version: '26.1.0',
    agent_version: '0.1.58',
    address: '203.0.113.10',
    learned_addr: '203.0.113.10',
    nic_addresses: [],
    addresses: ['203.0.113.10'],
    config_drift: false,
    machine_type: 'direct',
    allowed_ports: [],
    tags: [],
    country_code: 'JP',
    location: 'Tokyo',
    non_direct: false,
    agent_settings_status: 'synced',
    agent_settings_revision: 1,
    agent_settings_desired_revision: 1,
    agent_settings_error: '',
    agent_settings_reported_at: '2026-12-15T10:00:00Z',
    custom_settings: null,
    effective_xray_version: '26.1.0',
    metrics: null,
    billing: {
      enabled: false,
      provider: null,
      amount_minor: 0,
      currency: 'CNY',
      service_started_on: '',
      interval_count: 1,
      interval_unit: 'month',
      next_renewal_on: '',
      status: 'disabled',
      assumed_valid_through: '',
      status_changed_at: '',
    },
    traffic_plan: {
      quota_bytes: null,
      accounting_mode: 'outbound',
      reset_anchor_on: '2026-12-01',
      reset_count: 1,
      reset_unit: 'month',
      period_started_on: '2026-12-01',
      next_reset_on: '2027-01-01',
      tx_bytes: 0,
      rx_bytes: 0,
      used_bytes: 0,
      complete: true,
    },
    created_at: '2026-12-15T10:00:00Z',
    ...overrides,
  }
}

function makeRect(left: number, top: number, width: number, height: number): DOMRect {
  return {
    left,
    top,
    width,
    height,
    right: left + width,
    bottom: top + height,
    x: left,
    y: top,
    toJSON: () => ({}),
  }
}

function mockGridRects(container: HTMLElement, gridSelector: string, cardSelector: string) {
  const grid = container.querySelector<HTMLElement>(gridSelector)
  if (!grid) throw new Error(`Grid not found: ${gridSelector}`)
  const cards = Array.from(grid.querySelectorAll<HTMLElement>(cardSelector))
  grid.getBoundingClientRect = () => makeRect(0, 0, Math.max(1, cards.length) * 360, 400)
  cards.forEach((card, index) => {
    const left = index * 352
    card.getBoundingClientRect = () => makeRect(left, 0, 340, 320)
  })
  return { grid, cards }
}

const cleanups: Array<() => Promise<void>> = []

afterEach(async () => {
  while (cleanups.length > 0) {
    const cleanup = cleanups.pop()
    if (cleanup) await cleanup()
  }
  document.body.classList.remove('sv-dragging-cursor')
})

async function renderGrid(
  servers: Server[],
  {
    onReorder = vi.fn(),
    onEdit = vi.fn(),
    onDelete = vi.fn(),
  }: {
    onReorder?: (ids: number[]) => void
    onEdit?: (server: Server) => void
    onDelete?: (server: Server) => void
  } = {},
) {
  const host = document.createElement('div')
  document.body.append(host)
  const root: Root = createRoot(host)
  const noop = () => {}

  await act(async () => {
    root.render(
      <ThemeProvider>
        <AppDialogProvider>
          <ServerMonitorGrid
            servers={servers}
            samples={[]}
            probes={null}
            loading={false}
            onEdit={onEdit}
            onRepair={noop}
            onCleanupXray={noop}
            onRebuildXray={noop}
            onRotateToken={noop}
            onUpgrade={noop}
            onRenew={noop}
            onDelete={onDelete}
            onReorder={onReorder}
          />
        </AppDialogProvider>
      </ThemeProvider>,
    )
  })

  cleanups.push(async () => {
    await act(async () => {
      root.unmount()
    })
    host.remove()
  })

  return { host, onReorder, onEdit, onDelete }
}

describe('ServerMonitorGrid drag-and-drop reordering', () => {
  it('reorders managed cards when dragging handle past threshold onto another card', async () => {
    const servers = [
      makeServer({ id: 1, alias: 'Tokyo-01' }),
      makeServer({ id: 2, alias: 'Singapore-02' }),
      makeServer({ id: 3, alias: 'Frankfurt-03' }),
    ]
    const { host, onReorder } = await renderGrid(servers)
    mockGridRects(host, '.sv-cards', '.sv-card')

    const handle = host.querySelector<HTMLButtonElement>('button[aria-label*="拖动排序 Tokyo-01"]')!
    expect(handle).not.toBeNull()

    await act(async () => {
      handle.dispatchEvent(
        new PointerEvent('pointerdown', {
          bubbles: true,
          button: 0,
          pointerId: 1,
          isPrimary: true,
          clientX: 20,
          clientY: 20,
        }),
      )
    })

    await act(async () => {
      window.dispatchEvent(
        new PointerEvent('pointermove', {
          bubbles: true,
          pointerId: 1,
          isPrimary: true,
          clientX: 400,
          clientY: 40,
        }),
      )
    })

    expect(document.body.classList.contains('sv-dragging-cursor')).toBe(true)
    expect(document.body.querySelector('.sv-drag-overlay')).not.toBeNull()
    expect(host.querySelector('.sv-card.is-drag-placeholder')).not.toBeNull()

    await act(async () => {
      window.dispatchEvent(
        new PointerEvent('pointerup', {
          bubbles: true,
          pointerId: 1,
          isPrimary: true,
          clientX: 400,
          clientY: 40,
        }),
      )
    })

    expect(onReorder).toHaveBeenCalledTimes(1)
    expect(onReorder).toHaveBeenCalledWith([2, 1, 3])
    expect(document.body.classList.contains('sv-dragging-cursor')).toBe(false)
    expect(document.body.querySelector('.sv-drag-overlay')).toBeNull()
  })

  it('ignores micro-movements under threshold, Escape cancel, and same-slot drop', async () => {
    const servers = [
      makeServer({ id: 1, alias: 'Tokyo-01' }),
      makeServer({ id: 2, alias: 'Singapore-02' }),
    ]
    const { host, onReorder } = await renderGrid(servers)
    mockGridRects(host, '.sv-cards', '.sv-card')
    const handle = host.querySelector<HTMLButtonElement>('button[aria-label*="拖动排序 Tokyo-01"]')!

    // Micro-move (2px < 4px threshold)
    await act(async () => {
      handle.dispatchEvent(
        new PointerEvent('pointerdown', {
          bubbles: true,
          button: 0,
          pointerId: 1,
          isPrimary: true,
          clientX: 20,
          clientY: 20,
        }),
      )
      window.dispatchEvent(
        new PointerEvent('pointermove', {
          bubbles: true,
          pointerId: 1,
          clientX: 22,
          clientY: 21,
        }),
      )
      window.dispatchEvent(
        new PointerEvent('pointerup', {
          bubbles: true,
          pointerId: 1,
          clientX: 22,
          clientY: 21,
        }),
      )
    })
    expect(onReorder).not.toHaveBeenCalled()

    // Drag onto card 2, then press Escape to cancel
    await act(async () => {
      handle.dispatchEvent(
        new PointerEvent('pointerdown', {
          bubbles: true,
          button: 0,
          pointerId: 2,
          isPrimary: true,
          clientX: 20,
          clientY: 20,
        }),
      )
      window.dispatchEvent(
        new PointerEvent('pointermove', {
          bubbles: true,
          pointerId: 2,
          clientX: 400,
          clientY: 30,
        }),
      )
    })
    expect(document.body.querySelector('.sv-drag-overlay')).not.toBeNull()

    await act(async () => {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
    })
    expect(document.body.querySelector('.sv-drag-overlay')).toBeNull()
    expect(onReorder).not.toHaveBeenCalled()

    // Drag >= 4px within the same card (slot unchanged)
    await act(async () => {
      handle.dispatchEvent(
        new PointerEvent('pointerdown', {
          bubbles: true,
          button: 0,
          pointerId: 3,
          isPrimary: true,
          clientX: 20,
          clientY: 20,
        }),
      )
      window.dispatchEvent(
        new PointerEvent('pointermove', {
          bubbles: true,
          pointerId: 3,
          clientX: 35,
          clientY: 25,
        }),
      )
      window.dispatchEvent(
        new PointerEvent('pointerup', {
          bubbles: true,
          pointerId: 3,
          clientX: 35,
          clientY: 25,
        }),
      )
    })
    expect(onReorder).not.toHaveBeenCalled()
  })

  it('does not conflict with card selection or detail dialog clicks', async () => {
    const servers = [
      makeServer({ id: 1, alias: 'Tokyo-01' }),
      makeServer({ id: 2, alias: 'Singapore-02' }),
    ]
    const { host, onReorder } = await renderGrid(servers)

    const secondCardTitle = host.querySelector<HTMLButtonElement>(
      'button[aria-label="选择 Singapore-02，在线"]',
    )!
    await act(async () => {
      secondCardTitle.click()
    })
    expect(secondCardTitle.getAttribute('aria-pressed')).toBe('true')
    expect(onReorder).not.toHaveBeenCalled()

    const detailBtn = host.querySelector<HTMLButtonElement>(
      'button[aria-label="查看 Tokyo-01 详情与历史"]',
    )!
    await act(async () => {
      detailBtn.click()
    })
    expect(document.body.textContent).toContain('运行概览、主机信息')
    expect(onReorder).not.toHaveBeenCalled()
  })

  it('supports keyboard arrow reordering on focused drag handles', async () => {
    const servers = [
      makeServer({ id: 1, alias: 'Tokyo-01' }),
      makeServer({ id: 2, alias: 'Singapore-02' }),
      makeServer({ id: 3, alias: 'Frankfurt-03' }),
    ]
    const { host, onReorder } = await renderGrid(servers)
    const firstHandle = host.querySelector<HTMLButtonElement>(
      'button[aria-label*="拖动排序 Tokyo-01"]',
    )!

    await act(async () => {
      firstHandle.focus()
      firstHandle.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }))
    })

    expect(onReorder).toHaveBeenCalledWith([2, 1, 3])
    const live = host.querySelector('[aria-live="polite"]')
    expect(live?.textContent).toContain('Tokyo-01')
  })

  it('disables drag handles while searching or filtering and re-enables when cleared', async () => {
    const servers = [
      makeServer({ id: 1, alias: 'Tokyo-01', connection_state: 'online' }),
      makeServer({ id: 2, alias: 'Singapore-02', connection_state: 'offline' }),
    ]
    const { host, onReorder } = await renderGrid(servers)

    const searchInput = host.querySelector<HTMLInputElement>('input[aria-label="搜索服务器"]')!
    await act(async () => {
      const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set
      setter?.call(searchInput, 'Tokyo')
      searchInput.dispatchEvent(new Event('input', { bubbles: true }))
      searchInput.dispatchEvent(new Event('change', { bubbles: true }))
    })

    expect(host.querySelector('.sv-sort-hint')?.textContent).toContain('筛选中已暂停拖动排序')
    const disabledHandle = host.querySelector<HTMLButtonElement>('.sv-drag-handle')!
    expect(disabledHandle.disabled).toBe(true)

    await act(async () => {
      disabledHandle.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }),
      )
    })
    expect(onReorder).not.toHaveBeenCalled()

    await act(async () => {
      const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set
      setter?.call(searchInput, '')
      searchInput.dispatchEvent(new Event('input', { bubbles: true }))
      searchInput.dispatchEvent(new Event('change', { bubbles: true }))
    })

    expect(host.querySelector('.sv-sort-hint')).toBeNull()
    const enabledHandle = host.querySelector<HTMLButtonElement>('.sv-drag-handle')!
    expect(enabledHandle.disabled).toBe(false)
  })

  it('hides drag handles when a board has a single server', async () => {
    const { host } = await renderGrid([makeServer({ id: 1, alias: 'Only-01' })])
    expect(host.querySelector('.sv-drag-handle')).toBeNull()
  })

  it('reorders external server cards independently without breaking edit/delete buttons', async () => {
    const servers = [
      makeServer({
        id: 10,
        alias: 'HK-Ext-01',
        kind: 'external',
        connection_state: 'external',
        external_exit: { protocol: 'http', address: '203.0.113.1', port: 8080 },
      }),
      makeServer({
        id: 20,
        alias: 'JP-Ext-02',
        kind: 'external',
        connection_state: 'external',
        external_exit: { protocol: 'socks', address: '203.0.113.2', port: 1080 },
      }),
    ]
    const { host, onReorder, onEdit, onDelete } = await renderGrid(servers)
    mockGridRects(host, '.sv-ext-grid', '.sv-ext-card')

    const handle = host.querySelector<HTMLButtonElement>(
      'button[aria-label*="拖动排序 HK-Ext-01"]',
    )!
    await act(async () => {
      handle.dispatchEvent(
        new PointerEvent('pointerdown', {
          bubbles: true,
          button: 0,
          pointerId: 5,
          isPrimary: true,
          clientX: 20,
          clientY: 20,
        }),
      )
      window.dispatchEvent(
        new PointerEvent('pointermove', {
          bubbles: true,
          pointerId: 5,
          clientX: 400,
          clientY: 30,
        }),
      )
      window.dispatchEvent(
        new PointerEvent('pointerup', {
          bubbles: true,
          pointerId: 5,
          clientX: 400,
          clientY: 30,
        }),
      )
    })

    expect(onReorder).toHaveBeenCalledWith([20, 10])

    const editBtn = host.querySelector<HTMLButtonElement>('button[aria-label="编辑 HK-Ext-01"]')!
    const deleteBtn = host.querySelector<HTMLButtonElement>('button[aria-label="删除 JP-Ext-02"]')!
    await act(async () => {
      editBtn.click()
      deleteBtn.click()
    })
    expect(onEdit).toHaveBeenCalledWith(expect.objectContaining({ id: 10 }))
    expect(onDelete).toHaveBeenCalledWith(expect.objectContaining({ id: 20 }))
  })
})
