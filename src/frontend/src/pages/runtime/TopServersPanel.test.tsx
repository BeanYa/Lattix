// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { Server, TrafficStatTopItem } from '@/lib/types'

import { buildTopServersView, type TopServersView } from './top-servers'
import { TopServersPanel } from './TopServersPanel'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

const mounted: Array<{ root: Root; host: HTMLElement }> = []

afterEach(async () => {
  for (const item of mounted.splice(0)) {
    await act(async () => item.root.unmount())
    item.host.remove()
  }
  document.body.innerHTML = ''
})

const LONG_NAME = '东京-超长名称-主入口-用于验证省略号与完整悬浮提示'

function makeServer(
  id: number,
  alias: string,
  options: {
    state?: Server['connection_state']
    rx?: number | null
    tx?: number | null
  } = {},
): Server {
  const { state = 'online', rx = null, tx = null } = options
  return {
    id,
    alias,
    kind: 'managed',
    connection_state: state,
    metrics:
      rx === null && tx === null
        ? null
        : {
            load1: 0,
            load5: 0,
            load15: 0,
            cpu_percent: 1,
            mem_total: 1,
            mem_used: 1,
            disk_total: 1,
            disk_used: 1,
            network_interface: 'eth0',
            network_tx_bytes: 0,
            network_rx_bytes: 0,
            network_tx_bps: tx,
            network_rx_bps: rx,
            uptime_seconds: 1,
            latency_ms: null,
            updated_at: '2026-01-01T00:00:00Z',
          },
  } as unknown as Server
}

function makeItems(): TrafficStatTopItem[] {
  return [
    { server_id: 1, user_uuid: '', label: LONG_NAME, up: 3000, down: 7000 },
    { server_id: 2, user_uuid: '', label: '新加坡-中转', up: 2000, down: 3000 },
    { server_id: 3, user_uuid: '', label: '法兰克福-出口', up: 1500, down: 1500 },
    { server_id: 4, user_uuid: '', label: '洛杉矶-边缘', up: 1000, down: 1000 },
    { server_id: 5, user_uuid: '', label: '首尔-备用', up: 500, down: 500 },
    { server_id: 6, user_uuid: '', label: '香港-入口', up: 200, down: 300 },
    { server_id: 7, user_uuid: '', label: '悉尼-出口', up: 100, down: 100 },
  ]
}

function buildView(): TopServersView {
  return buildTopServersView(
    makeItems(),
    [
      makeServer(1, 'alias-ignored', { state: 'online', rx: 120_000, tx: 40_000 }),
      makeServer(2, 'alias-ignored', { state: 'offline', rx: 1_000, tx: null }),
      makeServer(3, 'alias-ignored', { state: 'updating' }),
    ],
    { '1': 42, '2': 8 },
    { '1': 17, '2': 3 },
  )
}

async function renderPanel(
  view: TopServersView,
  onOpenServer: (row: TopServersView['rows'][number]) => void = () => {},
): Promise<{ host: HTMLElement }> {
  const host = document.createElement('div')
  document.body.append(host)
  const root = createRoot(host)
  await act(async () => {
    root.render(<TopServersPanel view={view} onOpenServer={onOpenServer} />)
  })
  mounted.push({ root, host })
  return { host }
}

function assertNoBadNumbers(root: ParentNode): void {
  expect(root.textContent ?? '').not.toMatch(/NaN|Infinity|undefined/)
}

describe('TopServersPanel', () => {
  it('渲染排名、长名称、精确上下行数值、占比、堆叠条与占比环图/图例', async () => {
    const view = buildView()
    const { host } = await renderPanel(view)
    const rows = host.querySelectorAll<HTMLButtonElement>('button.rt-ts-row')
    expect(rows).toHaveLength(7)
    // 排名前导零 + 精确数值（3 KB → 2.9 KB, 7 KB → 6.8 KB）与占比（10000/21700 = 46.1%）。
    expect(rows[0].textContent).toContain('01')
    expect(rows[0].textContent).toContain(LONG_NAME)
    expect(rows[0].textContent).toContain('↑ 2.9 KB')
    expect(rows[0].textContent).toContain('↓ 6.8 KB')
    expect(rows[0].textContent).toContain('46.1%')
    expect(rows[6].textContent).toContain('07')
    // 长名称截断依赖 CSS ellipsis，同时保留 title 全文。
    const name = rows[0].querySelector('.rt-ts-name')
    expect(name?.getAttribute('title')).toBe(LONG_NAME)
    expect(rows[0].getAttribute('aria-label')).toContain(LONG_NAME)
    expect(rows[0].getAttribute('aria-label')).toContain('在线 IP 42')
    expect(rows[0].getAttribute('aria-label')).toContain('在线设备 17')

    // 环图：Top 5 单独成段 + 其余 2 台汇总段。
    expect(host.querySelectorAll('circle.rt-ts-donut-seg')).toHaveLength(6)
    const legendItems = host.querySelectorAll('li.rt-ts-legend-item')
    expect(legendItems).toHaveLength(6)
    expect(legendItems[5].textContent).toContain('其余 2 台')
    expect(host.querySelector('.rt-ts-share-summary')?.textContent).toContain('榜首 46.1%')
    expect(host.querySelector('.rt-ts-share-summary')?.textContent).toContain('前三合计 82.9%')
    expect(host.querySelector('.rt-ts-share-note')?.textContent).toContain('榜单固定 Top 10')
    assertNoBadNumbers(host)
  })

  it('行 hover 展示完整明细（上传/下载/合计/占比/连接/状态/速率），移出后隐藏', async () => {
    const view = buildView()
    const { host } = await renderPanel(view)
    const row = host.querySelectorAll<HTMLButtonElement>('button.rt-ts-row')[0]
    await act(async () => {
      row.dispatchEvent(new MouseEvent('mouseover', { bubbles: true, clientX: 200, clientY: 400 }))
    })
    const tip = document.body.querySelector('[role="tooltip"]')
    expect(tip).not.toBeNull()
    expect(tip?.textContent).toContain(LONG_NAME)
    expect(tip?.textContent).toContain('#1')
    expect(tip?.textContent).toContain('↑ 2.9 KB')
    expect(tip?.textContent).toContain('↓ 6.8 KB')
    expect(tip?.textContent).toContain('9.8 KB')
    expect(tip?.textContent).toContain('46.1%')
    expect(tip?.textContent).toContain('42 个（节点内去重）')
    expect(tip?.textContent).toContain('17 台（节点内去重）')
    expect(tip?.textContent).toContain('在线')
    expect(tip?.textContent).toContain('156 KB/s')

    await act(async () => {
      row.dispatchEvent(new MouseEvent('mouseout', { bubbles: true, relatedTarget: document.body }))
    })
    expect(document.body.querySelector('[role="tooltip"]')).toBeNull()
  })

  it('键盘聚焦显示 tooltip / 失焦隐藏；点击行回调对应服务器并携带完整数据', async () => {
    const view = buildView()
    const onOpenServer = vi.fn()
    const { host } = await renderPanel(view, onOpenServer)
    const rows = host.querySelectorAll<HTMLButtonElement>('button.rt-ts-row')
    await act(async () => {
      rows[1].focus()
    })
    const tip = document.body.querySelector('[role="tooltip"]')
    expect(tip?.textContent).toContain('新加坡-中转')
    expect(tip?.textContent).toContain('离线')
    expect(tip?.textContent).toContain('8 个（节点内去重）')
    await act(async () => {
      rows[1].blur()
    })
    expect(document.body.querySelector('[role="tooltip"]')).toBeNull()

    await act(async () => {
      rows[0].click()
    })
    expect(onOpenServer).toHaveBeenCalledOnce()
    expect(onOpenServer.mock.calls[0][0]).toMatchObject({
      serverId: 1,
      rank: 1,
      label: LONG_NAME,
      up: 3000,
      down: 7000,
      total: 10000,
      connections: 42,
      devices: 17,
    })
  })

  it('环图图例 hover 时中心读数切换为该段名称与占比，移出恢复上榜合计', async () => {
    const view = buildView()
    const { host } = await renderPanel(view)
    const center = () => host.querySelector('.rt-ts-donut-center')
    expect(center()?.textContent).toContain('上榜合计')
    expect(center()?.textContent).toContain('21.2 KB')
    const legendItems = host.querySelectorAll<HTMLLIElement>('li.rt-ts-legend-item')
    await act(async () => {
      legendItems[1].dispatchEvent(new MouseEvent('mouseover', { bubbles: true }))
    })
    expect(center()?.textContent).toContain('新加坡-中转')
    expect(center()?.textContent).toContain('4.9 KB')
    expect(center()?.textContent).toContain('占比 23.0%')
    expect(legendItems[1].getAttribute('data-active')).toBe('true')
    await act(async () => {
      legendItems[1].dispatchEvent(new MouseEvent('mouseout', { bubbles: true }))
    })
    expect(center()?.textContent).toContain('上榜合计')
    expect(center()?.textContent).toContain('21.2 KB')
  })

  it('空态（0 台服务器）：展示说明文案，不渲染列表与环图', async () => {
    const view = buildTopServersView([], [])
    const { host } = await renderPanel(view)
    expect(host.querySelector('.rt-ts-empty')?.textContent).toContain('暂无服务器流量记录')
    expect(host.querySelectorAll('button.rt-ts-row')).toHaveLength(0)
    expect(host.querySelector('svg.rt-ts-donut')).toBeNull()
    assertNoBadNumbers(host)
  })

  it('单台服务器：占比 100%，无「其余」段', async () => {
    const view = buildTopServersView(
      [{ server_id: 9, user_uuid: '', label: 'solo', up: 512, down: 512 }],
      [],
    )
    const { host } = await renderPanel(view)
    const rows = host.querySelectorAll<HTMLButtonElement>('button.rt-ts-row')
    expect(rows).toHaveLength(1)
    expect(rows[0].textContent).toContain('100.0%')
    expect(host.querySelectorAll('circle.rt-ts-donut-seg')).toHaveLength(1)
    expect(host.querySelectorAll('li.rt-ts-legend-item')).toHaveLength(1)
    expect(host.querySelector('.rt-ts-share-summary')?.textContent).toContain('榜首 100.0%')
    expect(host.querySelector('.rt-ts-share-summary')?.textContent).toContain('前三合计 100.0%')
    assertNoBadNumbers(host)
  })

  it('无连接数据 / 节点不在服务器列表时，tooltip 优雅显示「暂无数据」「未知」', async () => {
    const view = buildTopServersView(
      [{ server_id: 5, user_uuid: '', label: 'orphan', up: 100, down: 100 }],
      [],
    )
    const { host } = await renderPanel(view)
    const row = host.querySelector<HTMLButtonElement>('button.rt-ts-row')
    expect(row?.getAttribute('aria-label')).not.toContain('在线连接')
    await act(async () => {
      row?.focus()
    })
    const tip = document.body.querySelector('[role="tooltip"]')
    expect(tip?.textContent).toContain('暂无数据')
    expect(tip?.textContent).toContain('未知')
    expect(tip?.textContent).toContain('—')
    assertNoBadNumbers(host)
  })
})

describe('TopServersPanel online_has_sample=false', () => {
  it('无样本时 aria 与 tooltip 显示暂无样本而非 0', async () => {
    const view = buildTopServersView(
      makeItems(),
      [makeServer(1, 'alias-ignored')],
      { '1': 0 },
      { '1': 0 },
      false,
    )
    const { host } = await renderPanel(view)
    const row = host.querySelector('button.rt-ts-row')!
    expect(row.getAttribute('aria-label')).toContain('在线 IP 暂无样本')
    expect(row.getAttribute('aria-label')).toContain('在线设备 暂无样本')
    expect(row.getAttribute('aria-label')).not.toContain('在线 IP 0')
    expect(host.textContent).toContain('暂无新鲜在线样本时在线列显示暂无样本/—')
    await act(async () => {
      row.dispatchEvent(new MouseEvent('mouseover', { bubbles: true, clientX: 20, clientY: 20 }))
    })
    expect(document.body.textContent).toContain('暂无在线样本')
    expect(document.body.textContent).not.toContain('0 个（节点内去重）')
  })
})
