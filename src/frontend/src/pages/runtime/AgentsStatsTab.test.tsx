// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { Router } from 'wouter'
import { afterEach, describe, expect, it, vi } from 'vitest'

const mocks = vi.hoisted(() => {
  const GB = 1024 ** 3
  const TB = 1024 ** 4
  return {
    open: vi.fn(),
    overview: {
      today: { up: 180 * GB, down: 420 * GB },
      today_prev: { up: 160 * GB, down: 380 * GB },
      month: { up: 2.1 * TB, down: 5.4 * TB },
      month_prev: { up: 1.8 * TB, down: 4.6 * TB },
      agents_online: 2,
      agents_total: 2,
      top_servers: [
        { server_id: 1, user_uuid: '', label: 'edge-a', up: 300 * GB, down: 700 * GB },
        { server_id: 2, user_uuid: '', label: 'edge-b', up: 100 * GB, down: 400 * GB },
      ],
      top_users: [
        {
          server_id: 0,
          user_uuid: '11111111-2222-3333-4444-555555555551',
          label: 'alice',
          up: 10 * GB,
          down: 20 * GB,
        },
      ],
      traffic_quota: {
        total_available_bytes: 4 * TB,
        current_available_bytes: 3 * TB,
        used_bytes: 1 * TB,
        limited_servers: 2,
      },
      online_connections: 90,
      online_connections_by_server: { '1': 60, '2': 30 },
    },
    servers: [
      {
        id: 1,
        alias: 'edge-a',
        kind: 'managed',
        connection_state: 'online',
        traffic_plan: { quota_bytes: 2 * TB, used_bytes: 600 * GB },
        metrics: null,
      },
      {
        id: 2,
        alias: 'edge-b',
        kind: 'managed',
        connection_state: 'online',
        traffic_plan: { quota_bytes: 2 * TB, used_bytes: 400 * GB },
        metrics: null,
      },
    ],
    points: [
      { ts: 100, up: 46 * GB, down: 138 * GB },
      { ts: 200, up: 45 * GB, down: 135 * GB },
    ],
  }
})

vi.mock('./use-traffic-stats', () => ({
  useTrafficStats: () => ({
    overview: mocks.overview,
    servers: mocks.servers,
    points: mocks.points,
    granularity: '1h',
    loading: false,
    setGranularity: () => {},
    errors: { today_error_count: 2 },
  }),
}))

vi.mock('@/components/traffic-stats/use-traffic-stats-dialog', () => ({
  useTrafficStatsDialog: () => ({ open: mocks.open, close: () => {} }),
}))

vi.mock('@/components/traffic-stats/TrafficStatsDialog', () => ({
  TrafficStatsDialog: () => null,
}))

vi.mock('@/components/echarts', () => ({
  Chart: () => <div data-chart-stub="true" />,
}))

vi.mock('@/lib/theme-context', () => ({
  useTheme: () => ({ theme: 'dark' }),
}))

vi.mock('@/pages/costs-shared', () => ({
  chartThemeColors: () => ({
    palette: ['#fff', '#ccc'],
    textColor: '#fff',
    axisColor: '#ccc',
    gridColor: '#333',
    surfaceColor: '#111',
  }),
}))

import AgentsStatsTab from './AgentsStatsTab'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

const mounted: Array<{ root: Root; host: HTMLElement }> = []

afterEach(async () => {
  for (const item of mounted.splice(0)) {
    await act(async () => item.root.unmount())
    item.host.remove()
  }
  document.body.innerHTML = ''
  mocks.open.mockClear()
})

async function renderTab(): Promise<HTMLElement> {
  const host = document.createElement('div')
  document.body.append(host)
  const root = createRoot(host)
  await act(async () => {
    root.render(
      <Router>
        <AgentsStatsTab />
      </Router>,
    )
  })
  mounted.push({ root, host })
  return host
}

describe('AgentsStatsTab 监控页组装', () => {
  it('按顺序渲染流量概览 → 集群连接负载 → 流量额度 → 趋势 → Top 服务器 → Top 用户', async () => {
    const host = await renderTab()
    const headings = Array.from(host.querySelectorAll('h2, h3')).map((node) => node.textContent)
    expect(headings).toEqual([
      '流量概览',
      '集群连接负载',
      '节点负载分布',
      '服务器流量额度',
      '全网流量趋势',
      'Top 服务器',
      'Top 用户',
    ])
    // 新模块均由同一轮数据派生并完成渲染。
    expect(host.querySelector('[aria-labelledby="cluster-load-heading"]')).not.toBeNull()
    expect(host.querySelectorAll('button.rt-cl-node')).toHaveLength(2)
    expect(host.querySelectorAll('button.rt-ts-row')).toHaveLength(2)
    expect(host.querySelectorAll('button.rt-ts-row')[0].textContent).toContain('edge-a')
    // 旧 Top 用户列表保留（行点击仍走原下钻弹窗）。
    expect(host.querySelector('.rt-top')?.textContent).toContain('alice')
    // 不出现 NaN / Infinity。
    expect(host.textContent ?? '').not.toMatch(/NaN|Infinity/)
  })

  it('点击集群节点行与 Top 服务器行均打开服务器流量下钻弹窗', async () => {
    const host = await renderTab()
    const nodeRow = host.querySelectorAll<HTMLButtonElement>('button.rt-cl-node')[0]
    await act(async () => {
      nodeRow.click()
    })
    expect(mocks.open).toHaveBeenLastCalledWith({
      kind: 'server',
      serverId: 1,
      serverName: 'edge-a',
    })

    const serverRow = host.querySelectorAll<HTMLButtonElement>('button.rt-ts-row')[1]
    await act(async () => {
      serverRow.click()
    })
    expect(mocks.open).toHaveBeenLastCalledWith({
      kind: 'server',
      serverId: 2,
      serverName: 'edge-b',
    })
    expect(mocks.open).toHaveBeenCalledTimes(2)
  })
})
