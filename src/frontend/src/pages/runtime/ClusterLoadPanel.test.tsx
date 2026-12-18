// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { Server } from '@/lib/types'

import { ClusterLoadPanel } from './ClusterLoadPanel'
import { buildClusterLoad, type ClusterLoadNode, type ClusterLoadView } from './cluster-load'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

const mounted: Array<{ root: Root; host: HTMLElement }> = []

afterEach(async () => {
  for (const item of mounted.splice(0)) {
    await act(async () => item.root.unmount())
    item.host.remove()
  }
  document.body.innerHTML = ''
})

function makeServer(
  id: number,
  alias: string,
  options: {
    used?: number
    quota?: number | null
    rx?: number | null
    tx?: number | null
    state?: Server['connection_state']
  } = {},
): Server {
  const { used = 0, quota = null, rx = null, tx = null, state = 'online' } = options
  return {
    id,
    alias,
    kind: 'managed',
    connection_state: state,
    traffic_plan: {
      quota_bytes: quota,
      used_bytes: used,
      accounting_mode: 'outbound',
      reset_anchor_on: '2026-01-01',
      reset_count: 1,
      reset_unit: 'month',
      period_started_on: '2026-01-01',
      next_reset_on: '2026-02-01',
      tx_bytes: 0,
      rx_bytes: 0,
      complete: true,
    },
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

function buildHotspotView(): ClusterLoadView {
  return buildClusterLoad({
    overview: {
      today: { up: 0, down: 0 },
      today_prev: { up: 0, down: 0 },
      month: { up: 0, down: 0 },
      month_prev: { up: 0, down: 0 },
      agents_online: 4,
      agents_total: 4,
      top_servers: [],
      top_users: [],
      traffic_quota: {
        total_available_bytes: 1000,
        current_available_bytes: 0,
        used_bytes: 1000,
        limited_servers: 1,
      },
      online_connections: 100,
      online_connections_by_server: { '1': 70, '2': 10, '3': 10, '4': 10 },
      online_devices: 40,
      online_devices_by_server: { '1': 28, '2': 4, '3': 4, '4': 4 },
    },
    servers: [
      makeServer(1, '东京-超长名称-主入口-用于测试省略号与完整提示', {
        used: 700,
        quota: 1000,
        rx: 120_000,
        tx: 40_000,
      }),
      makeServer(2, '新加坡-中转', { used: 100, quota: null, rx: 20_000, tx: 5_000 }),
      makeServer(3, '法兰克福-出口', { used: 100, quota: null, state: 'offline' }),
      makeServer(4, '洛杉矶-边缘', { used: 100, quota: null, rx: 0, tx: 0 }),
    ],
    points: [
      { ts: 100, up: 1_800, down: 1_800 },
      { ts: 200, up: 3_600, down: 3_600 },
    ],
    granularity: '1h',
  })
}

async function renderPanel(
  view: ClusterLoadView,
  onOpenNode?: (node: ClusterLoadNode) => void,
): Promise<{ host: HTMLElement; unmount: () => Promise<void> }> {
  const host = document.createElement('div')
  document.body.append(host)
  const root = createRoot(host)
  await act(async () => {
    root.render(<ClusterLoadPanel view={view} onOpenNode={onOpenNode} />)
  })
  mounted.push({ root, host })
  return {
    host,
    unmount: async () => {
      await act(async () => root.unmount())
      host.remove()
    },
  }
}

function assertNoBadNumbers(root: ParentNode): void {
  expect(root.textContent ?? '').not.toMatch(/NaN|Infinity|undefined/)
}

describe('ClusterLoadPanel', () => {
  it('渲染环形仪表、状态分级、三项构成、KPI、热点提示与节点分布', async () => {
    const view = buildHotspotView()
    expect(view.level).toBe('overloaded')
    const { host } = await renderPanel(view)

    const gauge = host.querySelector('[role="img"]')
    expect(gauge?.getAttribute('aria-label')).toContain('100%')
    expect(gauge?.getAttribute('aria-label')).toContain('过载')
    expect(host.querySelector('.rt-cl-gauge-center strong')?.textContent).toBe('100%')
    expect(host.textContent).toContain('配额使用率')
    expect(host.textContent).toContain('流量倾斜度')
    expect(host.textContent).toContain('在线 IP 倾斜度')
    expect(host.textContent).toContain('主导维度')
    // KPI 明确标注 IP 与设备双读数：集群按用户+IP、用户+设备分别去重。
    expect(host.textContent).toContain('实时带宽')
    expect(host.textContent).toContain('在线 IP')
    expect(host.textContent).toContain('在线设备')
    expect(host.textContent).toContain('单节点 IP')
    expect(host.textContent).toContain('配额使用率')
    expect(host.textContent).toContain('跨节点按 用户+IP 去重')
    expect(host.textContent).toContain('跨节点按 用户+设备 去重')
    expect(host.textContent).toContain('100')
    expect(host.textContent).toContain('均 25 / 峰 70')
    // 热点提示与节点行标记。
    const banner = host.querySelector('.rt-cl-hotspot')
    expect(banner?.getAttribute('data-tone')).toBe('warn')
    expect(banner?.textContent).toContain('单点热点')
    expect(banner?.textContent).toContain('70.0%')
    const rows = host.querySelectorAll('button.rt-cl-node')
    expect(rows).toHaveLength(4)
    expect(rows[0].getAttribute('data-hotspot')).toBe('both')
    expect(rows[0].getAttribute('aria-label')).toContain('热点节点')
    expect(rows[0].getAttribute('aria-label')).toContain('在线 IP 70')
    expect(rows[0].getAttribute('aria-label')).toContain('在线设备 28')
    expect(rows[0].getAttribute('aria-label')).toContain('周期流量 700 B')
    expect(rows[0].textContent).toContain('70.0%')
    assertNoBadNumbers(host)
  })

  it('节点行 hover 显示完整 tooltip（节点名/连接/速率/流量/配额），移出后隐藏', async () => {
    const view = buildHotspotView()
    const { host } = await renderPanel(view)
    const row = host.querySelectorAll<HTMLButtonElement>('button.rt-cl-node')[0]
    await act(async () => {
      row.dispatchEvent(new MouseEvent('mouseover', { bubbles: true, clientX: 160, clientY: 320 }))
    })
    const tip = document.body.querySelector('[role="tooltip"]')
    expect(tip).not.toBeNull()
    expect(tip?.textContent).toContain('东京-超长名称-主入口-用于测试省略号与完整提示')
    expect(tip?.textContent).toContain('在线')
    expect(tip?.textContent).toContain('70 · 70.0%')
    expect(tip?.textContent).toContain('28 · 70.0%')
    expect(tip?.textContent).toContain('156 KB/s')
    expect(tip?.textContent).toContain('700 B · 70.0%')
    expect(tip?.textContent).toContain('70% · 1000 B')
    expect(tip?.textContent).toContain('单节点承载超过 60%')

    await act(async () => {
      row.dispatchEvent(new MouseEvent('mouseout', { bubbles: true, relatedTarget: document.body }))
    })
    expect(document.body.querySelector('[role="tooltip"]')).toBeNull()
  })

  it('键盘聚焦节点行显示 tooltip，失焦隐藏；点击回调节点数据', async () => {
    const view = buildHotspotView()
    const onOpenNode = vi.fn()
    const { host } = await renderPanel(view, onOpenNode)
    const row = host.querySelectorAll<HTMLButtonElement>('button.rt-cl-node')[0]
    await act(async () => {
      row.focus()
    })
    expect(document.body.querySelector('[role="tooltip"]')?.textContent).toContain(
      '东京-超长名称-主入口-用于测试省略号与完整提示',
    )
    await act(async () => {
      row.blur()
    })
    expect(document.body.querySelector('[role="tooltip"]')).toBeNull()

    await act(async () => {
      row.click()
    })
    expect(onOpenNode).toHaveBeenCalledOnce()
    expect(onOpenNode.mock.calls[0][0]).toMatchObject({ serverId: 1, connections: 70 })
  })

  it('空集群优雅降级：0% 空闲、无节点数据、不出现 NaN / Infinity', async () => {
    const view = buildClusterLoad({
      overview: {
        today: { up: 0, down: 0 },
        today_prev: { up: 0, down: 0 },
        month: { up: 0, down: 0 },
        month_prev: { up: 0, down: 0 },
        agents_online: 0,
        agents_total: 0,
        top_servers: [],
        top_users: [],
        traffic_quota: {
          total_available_bytes: 0,
          current_available_bytes: 0,
          used_bytes: 0,
          limited_servers: 0,
        },
      },
      servers: [],
      points: [],
    })
    const { host } = await renderPanel(view)
    expect(host.querySelector('.rt-cl-gauge-center strong')?.textContent).toBe('0%')
    expect(host.textContent).toContain('空闲')
    expect(host.textContent).toContain('暂无节点流量或连接数据')
    expect(host.querySelectorAll('button.rt-cl-node')).toHaveLength(0)
    expect(host.textContent).toContain('倾斜度待评估')
    assertNoBadNumbers(host)
  })

  it('单节点集群：不显示热点标签，提示倾斜度待评估', async () => {
    const view = buildClusterLoad({
      overview: {
        today: { up: 0, down: 0 },
        today_prev: { up: 0, down: 0 },
        month: { up: 0, down: 0 },
        month_prev: { up: 0, down: 0 },
        agents_online: 1,
        agents_total: 1,
        top_servers: [],
        top_users: [],
        traffic_quota: {
          total_available_bytes: 0,
          current_available_bytes: 0,
          used_bytes: 0,
          limited_servers: 0,
        },
        online_connections: 3,
        online_connections_by_server: { '1': 3 },
      },
      servers: [makeServer(1, '唯一节点', { used: 600, rx: 1_000 })],
      points: [{ ts: 100, up: 3_600, down: 3_600 }],
      granularity: '1h',
    })
    const { host } = await renderPanel(view)
    const rows = host.querySelectorAll('button.rt-cl-node')
    expect(rows).toHaveLength(1)
    expect(rows[0].hasAttribute('data-hotspot')).toBe(false)
    expect(host.querySelector('.rt-cl-hotspot')?.getAttribute('data-tone')).toBe('muted')
    expect(host.querySelector('.rt-cl-hotspot')?.textContent).toContain('倾斜度待评估')
    expect(host.textContent).toContain('100.0%')
    assertNoBadNumbers(host)
  })

  it('超过 8 个节点时仅展示前 8 行并追加「其余 N 台节点」汇总行', async () => {
    const servers = Array.from({ length: 10 }, (_, index) =>
      makeServer(index + 1, `node-${index + 1}`, { used: 1000 - index * 100 }),
    )
    const connections: Record<string, number> = {}
    for (let id = 1; id <= 10; id += 1) connections[String(id)] = 10
    const view = buildClusterLoad({
      overview: {
        today: { up: 0, down: 0 },
        today_prev: { up: 0, down: 0 },
        month: { up: 0, down: 0 },
        month_prev: { up: 0, down: 0 },
        agents_online: 10,
        agents_total: 10,
        top_servers: [],
        top_users: [],
        traffic_quota: {
          total_available_bytes: 0,
          current_available_bytes: 0,
          used_bytes: 0,
          limited_servers: 0,
        },
        online_connections: 10,
        online_connections_by_server: connections,
      },
      servers,
    })
    const { host } = await renderPanel(view)
    expect(host.querySelectorAll('button.rt-cl-node')).toHaveLength(8)
    const rest = host.querySelector('.rt-cl-node-rest')
    expect(rest).not.toBeNull()
    expect(rest?.textContent).toContain('其余 2 台节点')
    expect(rest?.getAttribute('aria-label')).toContain('其余 2 台节点汇总')
    assertNoBadNumbers(host)
  })
})

describe('ClusterLoadPanel online_has_sample=false', () => {
  it('无样本时 KPI/倾斜/热点/读屏文案均不误报真实 0', async () => {
    const view = buildClusterLoad({
      overview: {
        today: { up: 0, down: 0 },
        today_prev: { up: 0, down: 0 },
        month: { up: 0, down: 0 },
        month_prev: { up: 0, down: 0 },
        agents_online: 2,
        agents_total: 2,
        top_servers: [],
        top_users: [],
        traffic_quota: {
          total_available_bytes: 0,
          current_available_bytes: 0,
          used_bytes: 0,
          limited_servers: 0,
        },
        online_has_sample: false,
        online_connections: 0,
        online_connections_by_server: {},
        online_devices: 0,
        online_devices_by_server: { '1': 0, '2': 0 },
      },
      servers: [makeServer(1, 'edge-1'), makeServer(2, 'edge-2')],
    })
    const { host } = await renderPanel(view)
    const kpis = [...host.querySelectorAll('.rt-cl-kpi')]
    const ipKpi = kpis.find((item) => item.textContent?.includes('在线 IP'))!
    const deviceKpi = kpis.find((item) => item.textContent?.includes('在线设备'))!
    expect(ipKpi.querySelector('dd')?.textContent).toBe('—')
    expect(deviceKpi.querySelector('dd')?.textContent).toBe('—')
    expect(ipKpi.textContent).toContain('暂无在线样本')
    expect(deviceKpi.textContent).toContain('暂无在线样本')
    expect(host.textContent).not.toContain('当前无在线 IP')
    expect(host.textContent).not.toContain('当前无在线 IP 数据')
    expect(host.textContent).toContain('在线 IP 倾斜度')
    expect(host.querySelector('.rt-cl-hotspot')?.textContent).toContain('暂无在线样本')
    expect(host.querySelector('.rt-cl-hotspot')?.textContent).not.toContain('暂无流量与连接数据')
    const firstNode = host.querySelector('button.rt-cl-node')
    expect(firstNode?.getAttribute('aria-label')).toContain('在线 IP —')
    expect(firstNode?.getAttribute('aria-label')).toContain('在线设备 —')
    expect(firstNode?.textContent).not.toContain('0 IP')
    assertNoBadNumbers(host)
  })

  it('online_has_sample=true 且确为 0 时显示真实 0 与当前无在线 IP', async () => {
    const view = buildClusterLoad({
      overview: {
        today: { up: 0, down: 0 },
        today_prev: { up: 0, down: 0 },
        month: { up: 0, down: 0 },
        month_prev: { up: 0, down: 0 },
        agents_online: 2,
        agents_total: 2,
        top_servers: [],
        top_users: [],
        traffic_quota: {
          total_available_bytes: 0,
          current_available_bytes: 0,
          used_bytes: 0,
          limited_servers: 0,
        },
        online_has_sample: true,
        online_connections: 0,
        online_connections_by_server: { '1': 0, '2': 0 },
        online_devices: 0,
        online_devices_by_server: { '1': 0, '2': 0 },
      },
      servers: [makeServer(1, 'edge-1'), makeServer(2, 'edge-2')],
    })
    const { host } = await renderPanel(view)
    const kpis = [...host.querySelectorAll('.rt-cl-kpi')]
    const ipKpi = kpis.find((item) => item.textContent?.includes('在线 IP'))!
    expect(ipKpi.querySelector('dd')?.textContent).toBe('0')
    expect(host.textContent).toContain('当前无在线 IP')
    expect(host.textContent).not.toContain('暂无在线样本')
  })
})
