import { describe, expect, it } from 'vitest'

import type { Server, TrafficStatPoint } from '@/lib/types'

import {
  bandwidthFromSeries,
  buildClusterLoad,
  finiteNonNegative,
  formatSharePercent,
  levelForScore,
  normalizedSkew,
  sanitizeConnectionsByServer,
  type ClusterLoadOverview,
  type ClusterLoadView,
} from './cluster-load'

function assertFinite(value: unknown, path = 'view'): void {
  if (typeof value === 'number') {
    expect(Number.isFinite(value), `${path} = ${value}`).toBe(true)
    return
  }
  if (Array.isArray(value)) {
    value.forEach((item, index) => assertFinite(item, `${path}[${index}]`))
    return
  }
  if (value && typeof value === 'object') {
    for (const [key, item] of Object.entries(value)) {
      assertFinite(item, `${path}.${key}`)
    }
  }
}

function makeServer(
  id: number,
  overrides: {
    alias?: string
    state?: Server['connection_state']
    used?: number
    quota?: number | null
    rx?: number | null
    tx?: number | null
    kind?: Server['kind']
  } = {},
): Server {
  const {
    alias = `edge-${id}`,
    state = 'online',
    used = 0,
    quota = null,
    rx = null,
    tx = null,
    kind = 'managed',
  } = overrides
  return {
    id,
    alias,
    kind,
    connection_state: state,
    traffic_plan: {
      quota_bytes: quota,
      accounting_mode: 'outbound',
      reset_anchor_on: '2026-01-01',
      reset_count: 1,
      reset_unit: 'month',
      period_started_on: '2026-01-01',
      next_reset_on: '2026-02-01',
      tx_bytes: 0,
      rx_bytes: 0,
      used_bytes: used,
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

function makeOverview(overrides: Partial<ClusterLoadOverview> = {}): ClusterLoadOverview {
  return {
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
    ...overrides,
  }
}

function hourlyPoint(ts: number, totalBytes: number): TrafficStatPoint {
  return { ts, up: totalBytes / 2, down: totalBytes / 2 }
}

describe('cluster-load 基础数学与格式化', () => {
  it('finiteNonNegative 过滤 NaN / Infinity / 负数 / 非法输入', () => {
    expect(finiteNonNegative(12)).toBe(12)
    expect(finiteNonNegative(0)).toBe(0)
    expect(finiteNonNegative(-5)).toBe(0)
    expect(finiteNonNegative(Number.NaN)).toBe(0)
    expect(finiteNonNegative(Number.POSITIVE_INFINITY)).toBe(0)
    expect(finiteNonNegative(null)).toBe(0)
    expect(finiteNonNegative('9')).toBe(0)
  })

  it('formatSharePercent 以一位小数输出并夹取非法值', () => {
    expect(formatSharePercent(0.3421)).toBe('34.2%')
    expect(formatSharePercent(0)).toBe('0.0%')
    expect(formatSharePercent(1)).toBe('100.0%')
    expect(formatSharePercent(1.5)).toBe('100.0%')
    expect(formatSharePercent(-0.2)).toBe('0.0%')
    expect(formatSharePercent(Number.NaN)).toBe('0.0%')
  })

  it('normalizedSkew 把最大占比映射为 0–1 倾斜度', () => {
    // 单节点无从比较均衡性，按 0 计。
    expect(normalizedSkew(1, 1)).toBe(0)
    // 4 节点完全均衡：maxShare = 1/4 → 0。
    expect(normalizedSkew(0.25, 4)).toBe(0)
    // 4 节点单点独占：maxShare = 1 → 1。
    expect(normalizedSkew(1, 4)).toBe(1)
    // 4 节点 62.5%： (0.625 - 0.25) / 0.75 = 0.5。
    expect(normalizedSkew(0.625, 4)).toBeCloseTo(0.5, 6)
    expect(normalizedSkew(Number.NaN, 4)).toBe(0)
    expect(normalizedSkew(0.8, 0)).toBe(0)
  })

  it('levelForScore 分级边界：空闲<25≤正常<55≤偏高<80≤过载', () => {
    expect(levelForScore(0)).toBe('idle')
    expect(levelForScore(24.9)).toBe('idle')
    expect(levelForScore(25)).toBe('normal')
    expect(levelForScore(54.9)).toBe('normal')
    expect(levelForScore(55)).toBe('elevated')
    expect(levelForScore(79.9)).toBe('elevated')
    expect(levelForScore(80)).toBe('overloaded')
    expect(levelForScore(Number.NaN)).toBe('idle')
  })
})

describe('bandwidthFromSeries', () => {
  it('空序列 / 非数组输入安全降级为 0', () => {
    for (const input of [null, undefined, [], 'bad' as unknown as TrafficStatPoint[]]) {
      const bandwidth = bandwidthFromSeries(input)
      expect(bandwidth.currentBps).toBe(0)
      expect(bandwidth.peakBps).toBe(0)
      expect(bandwidth.latestTs).toBeNull()
      expect(bandwidth.sampleCount).toBe(0)
      expect(bandwidth.bucketSeconds).toBe(3600)
      assertFinite(bandwidth)
    }
  })

  it('按粒度桶时长折算 bytes/s，取最大 ts 为最新并记录窗口峰值', () => {
    const points: TrafficStatPoint[] = [
      { ts: 100, up: 3600, down: 7200 }, // 3 B/s
      { ts: 300, up: 7200, down: 7200 }, // 4 B/s（峰值 + 最新）
      { ts: 200, up: 1800, down: 1800 }, // 1 B/s（较早）
    ]
    const hourly = bandwidthFromSeries(points, '1h')
    expect(hourly.currentBps).toBeCloseTo(4, 6)
    expect(hourly.peakBps).toBeCloseTo(4, 6)
    expect(hourly.latestTs).toBe(300)
    expect(hourly.latestUp).toBe(7200)
    expect(hourly.latestDown).toBe(7200)
    expect(hourly.sampleCount).toBe(3)

    const fiveMinute = bandwidthFromSeries([{ ts: 1, up: 300, down: 600 }], '5m')
    expect(fiveMinute.bucketSeconds).toBe(300)
    expect(fiveMinute.currentBps).toBeCloseTo(3, 6)
    expect(bandwidthFromSeries([{ ts: 1, up: 86400, down: 86400 }], 'day').currentBps).toBeCloseTo(
      2,
      6,
    )
    expect(bandwidthFromSeries([{ ts: 1, up: 10, down: 10 }], 'month').bucketSeconds).toBe(
      30 * 86400,
    )
  })

  it('脏数据（NaN / Infinity / 负数）按 0 处理且不产生非有限值', () => {
    const points = [
      { ts: Number.NaN, up: Number.NaN, down: Number.POSITIVE_INFINITY },
      { ts: 50, up: -10, down: 3600 },
    ] as TrafficStatPoint[]
    const bandwidth = bandwidthFromSeries(points, '1h')
    expect(bandwidth.currentBps).toBeCloseTo(1, 6)
    expect(bandwidth.peakBps).toBeCloseTo(1, 6)
    expect(bandwidth.latestTs).toBe(50)
    assertFinite(bandwidth)
  })
})

describe('sanitizeConnectionsByServer', () => {
  it('只接受正整数 server_id 键与非负有限数值，其余丢弃', () => {
    const map = sanitizeConnectionsByServer({
      '1': 4,
      '02': 3,
      '0': 9,
      '-3': 2,
      abc: 8,
      '3': -1,
      '4': Number.NaN,
      '5': Number.POSITIVE_INFINITY,
      '6': 2.6,
    })
    expect(map.size).toBe(3)
    expect(map.get(1)).toBe(4)
    expect(map.get(2)).toBe(3)
    expect(map.get(6)).toBe(3)
    expect(map.has(0)).toBe(false)
    expect(map.has(3)).toBe(false)
    expect(map.has(4)).toBe(false)
    expect(map.has(5)).toBe(false)
    expect(sanitizeConnectionsByServer(null).size).toBe(0)
    expect(sanitizeConnectionsByServer(undefined).size).toBe(0)
  })
})

describe('buildClusterLoad 边界与分类', () => {
  it('空集群：0% 空闲、无数据，全部维度不可用且无 NaN / Infinity', () => {
    const view = buildClusterLoad({
      overview: makeOverview(),
      servers: [],
      points: [],
      granularity: '1h',
    })
    expect(view.hasData).toBe(false)
    expect(view.score).toBe(0)
    expect(view.level).toBe('idle')
    expect(view.levelLabel).toBe('空闲')
    expect(view.nodes).toEqual([])
    expect(view.hotspots).toEqual([])
    expect(view.hasConnectionData).toBe(false)
    expect(view.trafficBasis).toBe('none')
    expect(view.components.quota.available).toBe(false)
    expect(view.components.quota.dominant).toBe(false)
    expect(view.components.trafficSkew.available).toBe(false)
    expect(view.components.connectionSkew.available).toBe(false)
    expect(view.totals.quotaUsedPercent).toBeNull()
    expect(view.totals.meanConnections).toBe(0)
    expect(view.totals.bandwidthBps).toBe(0)
    assertFinite(view)
  })

  it('overview 为 null 也不抛错，安全降级', () => {
    const view = buildClusterLoad({ overview: null })
    expect(view.hasData).toBe(false)
    expect(view.score).toBe(0)
    expect(view.level).toBe('idle')
    assertFinite(view)
  })

  it('单节点集群：不误报热点，无配额时倾斜度按 0 计', () => {
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 1,
        agents_total: 1,
        online_connections: 5,
        online_connections_by_server: { '1': 5 },
      }),
      servers: [makeServer(1, { alias: 'solo', used: 600, rx: 100, tx: 50 })],
      points: [hourlyPoint(100, 7200)],
      granularity: '1h',
    })
    expect(view.hasData).toBe(true)
    expect(view.trafficBasis).toBe('cycle')
    expect(view.nodes).toHaveLength(1)
    expect(view.nodes[0].trafficBytes).toBe(600)
    expect(view.nodes[0].trafficShare).toBe(1)
    expect(view.nodes[0].connectionShare).toBe(1)
    expect(view.nodes[0].rateBps).toBe(150)
    expect(view.nodes[0].hotspot).toBeNull()
    expect(view.hotspots).toEqual([])
    expect(view.components.quota.available).toBe(false)
    expect(view.components.trafficSkew.available).toBe(false)
    expect(view.components.trafficSkew.value).toBe(0)
    expect(view.components.connectionSkew.available).toBe(false)
    expect(view.score).toBe(0)
    expect(view.level).toBe('idle')
    expect(view.totals.connections).toBe(5)
    expect(view.totals.meanConnections).toBe(5)
    expect(view.totals.peakConnections).toBe(5)
    expect(view.totals.bandwidthBps).toBeCloseTo(2, 6)
    assertFinite(view)
  })

  it('多节点均衡：配额 25% + 流量/连接倾斜度 0 → 综合 25% 正常', () => {
    const servers = [
      makeServer(1, { used: 250, quota: 1000 }),
      makeServer(2, { used: 250, quota: 1000 }),
      makeServer(3, { used: 250, quota: 1000 }),
      makeServer(4, { used: 250, quota: 1000 }),
    ]
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 4,
        agents_total: 4,
        online_connections: 16,
        online_connections_by_server: { '1': 4, '2': 4, '3': 4, '4': 4 },
        traffic_quota: {
          total_available_bytes: 4000,
          current_available_bytes: 3000,
          used_bytes: 1000,
          limited_servers: 4,
        },
      }),
      servers,
      points: [hourlyPoint(100, 3600), hourlyPoint(200, 3600)],
      granularity: '1h',
    })
    expect(view.trafficBasis).toBe('cycle')
    expect(view.nodes).toHaveLength(4)
    expect(view.hotspots).toEqual([])
    expect(view.components.quota.available).toBe(true)
    expect(view.components.quota.value).toBe(25)
    expect(view.components.quota.dominant).toBe(true)
    expect(view.components.trafficSkew.available).toBe(true)
    expect(view.components.trafficSkew.value).toBe(0)
    expect(view.components.trafficSkew.dominant).toBe(false)
    expect(view.components.connectionSkew.available).toBe(true)
    expect(view.components.connectionSkew.value).toBe(0)
    expect(view.components.connectionSkew.dominant).toBe(false)
    expect(view.score).toBe(25)
    expect(view.level).toBe('normal')
    expect(view.levelLabel).toBe('正常')
    expect(view.totals.peakTrafficShare).toBeCloseTo(0.25, 6)
    expect(view.totals.peakConnectionShare).toBeCloseTo(0.25, 6)
    expect(view.totals.peakConnectionNode?.serverId).toBe(1)
    assertFinite(view)
  })

  it('单点热点过载：配额打满 + 70% 流量/连接集中 → 综合取最高压力维度（过载）并识别 both 热点', () => {
    const servers = [
      makeServer(1, { alias: 'hot-node', used: 700, quota: 1000 }),
      makeServer(2, { used: 100, quota: 0 }),
      makeServer(3, { used: 100, quota: 0 }),
      makeServer(4, { used: 100, quota: 0 }),
    ]
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 4,
        agents_total: 4,
        online_connections: 100,
        online_connections_by_server: { '1': 70, '2': 10, '3': 10, '4': 10 },
        traffic_quota: {
          total_available_bytes: 1000,
          current_available_bytes: 0,
          used_bytes: 1000,
          limited_servers: 1,
        },
      }),
      servers,
      points: [hourlyPoint(100, 3600)],
      granularity: '1h',
    })
    // 流量倾斜度与连接倾斜度：(0.7 - 0.25) / 0.75 = 0.6 → 60。
    expect(view.components.trafficSkew.value).toBeCloseTo(60, 6)
    expect(view.components.connectionSkew.value).toBeCloseTo(60, 6)
    expect(view.components.quota.value).toBe(100)
    // 木桶短板口径：综合 = max(100, 60, 60) = 100。
    expect(view.score).toBe(100)
    expect(view.components.quota.dominant).toBe(true)
    expect(view.components.trafficSkew.dominant).toBe(false)
    expect(view.level).toBe('overloaded')
    expect(view.hotspots).toHaveLength(1)
    expect(view.hotspots[0]).toMatchObject({
      serverId: 1,
      label: 'hot-node',
      kind: 'both',
    })
    expect(view.hotspots[0].trafficShare).toBeCloseTo(0.7, 6)
    expect(view.hotspots[0].connectionShare).toBeCloseTo(0.7, 6)
    expect(view.nodes[0].serverId).toBe(1)
    expect(view.nodes[0].hotspot).toBe('both')
    expect(view.totals.peakTrafficNode?.serverId).toBe(1)
    expect(view.totals.peakConnectionNode?.serverId).toBe(1)
    assertFinite(view)
  })

  it('热点场景：流量占比 80% 但连接均衡、无配额时，倾斜度 60 → 偏高并识别 traffic 热点', () => {
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 2,
        agents_total: 2,
        online_connections: 10,
        online_connections_by_server: { '1': 5, '2': 5 },
      }),
      servers: [makeServer(1, { used: 800 }), makeServer(2, { used: 200 })],
    })
    // 2 节点 80% 流量：(0.8 - 0.5) / 0.5 = 60；连接倾斜度 0。
    // 综合 = max(60, 0) = 60 → 偏高；单节点 80% > 60% 命中 traffic 热点。
    expect(view.components.trafficSkew.value).toBeCloseTo(60, 6)
    expect(view.components.trafficSkew.dominant).toBe(true)
    expect(view.components.connectionSkew.value).toBe(0)
    expect(view.score).toBe(60)
    expect(view.level).toBe('elevated')
    expect(view.hotspots).toHaveLength(1)
    expect(view.hotspots[0].kind).toBe('traffic')
    expect(view.nodes[0].hotspot).toBe('traffic')
    assertFinite(view)
  })

  it('热点兜底：节点数较多导致归一化倾斜度较低时，热点仍将状态至少提升为「偏高」', () => {
    const servers = [
      makeServer(1, { used: 610 }),
      makeServer(2, { used: 130 }),
      makeServer(3, { used: 130 }),
      makeServer(4, { used: 130 }),
    ]
    const view = buildClusterLoad({
      overview: makeOverview({ agents_online: 4, agents_total: 4 }),
      servers,
    })
    // 4 节点 61% 流量：(0.61 - 0.25) / 0.75 = 0.48 → 48（正常区间），但 > 60% 命中热点。
    expect(view.components.trafficSkew.value).toBeCloseTo(48, 6)
    expect(view.score).toBe(48)
    expect(view.level).toBe('elevated')
    expect(view.hotspots).toHaveLength(1)
    expect(view.hotspots[0].kind).toBe('traffic')
    assertFinite(view)
  })

  it('热点阈值严格大于 60%：占比恰为 60% 不报热点', () => {
    const view = buildClusterLoad({
      overview: makeOverview({ agents_online: 2, agents_total: 2 }),
      servers: [makeServer(1, { used: 600 }), makeServer(2, { used: 400 })],
    })
    expect(view.totals.peakTrafficShare).toBeCloseTo(0.6, 6)
    expect(view.hotspots).toEqual([])
    expect(view.nodes.every((node) => node.hotspot === null)).toBe(true)
    assertFinite(view)
  })

  it('零流量 / 缺配额 / 缺失指标：不产生 NaN / Infinity，按不可用维度降级', () => {
    const servers = [
      makeServer(1, { used: 0, quota: null, rx: null, tx: null, state: 'offline' }),
      makeServer(2, { used: 0, quota: Number.NaN, rx: null, tx: Number.POSITIVE_INFINITY }),
    ]
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 1,
        agents_total: 2,
        online_connections: 0,
        online_connections_by_server: { '1': 0, '2': 0 },
        traffic_quota: {
          total_available_bytes: Number.NaN,
          current_available_bytes: 0,
          used_bytes: Number.POSITIVE_INFINITY,
          limited_servers: 0,
        },
      }),
      servers,
      points: [{ ts: 1, up: Number.NaN, down: -2 }],
      granularity: '1h',
    })
    expect(view.hasData).toBe(true)
    expect(view.trafficBasis).toBe('none')
    expect(view.hasConnectionData).toBe(true)
    expect(view.score).toBe(0)
    expect(view.level).toBe('idle')
    expect(view.components.quota.available).toBe(false)
    expect(view.components.trafficSkew.available).toBe(false)
    expect(view.components.connectionSkew.available).toBe(false)
    expect(view.components.connectionSkew.detail).toBe('当前无在线 IP')
    expect(view.hotspots).toEqual([])
    const nodeById = new Map(view.nodes.map((node) => [node.serverId, node]))
    expect(nodeById.get(1)?.online).toBe(false)
    expect(nodeById.get(2)?.online).toBe(true)
    expect(view.nodes.every((node) => node.trafficBytes === 0)).toBe(true)
    expect(view.nodes.every((node) => node.rateBps === null)).toBe(true)
    assertFinite(view)
  })

  it('无连接遥测字段时区分 hasConnectionData=false，且不伪造连接读数', () => {
    const view = buildClusterLoad({
      overview: makeOverview({ agents_online: 2, agents_total: 2 }),
      servers: [makeServer(1, { used: 100 }), makeServer(2, { used: 300 })],
    })
    expect(view.hasConnectionData).toBe(false)
    expect(view.components.connectionSkew.available).toBe(false)
    expect(view.components.connectionSkew.detail).toBe('暂无在线 IP 数据')
    expect(view.totals.connections).toBe(0)
    expect(view.totals.nodeConnections).toBe(0)
    expect(view.nodes.every((node) => node.connections === 0)).toBe(true)
    expect(view.nodes.every((node) => node.connectionShare === 0)).toBe(true)
    assertFinite(view)
  })

  it('跨节点去重总数与节点实例数分别展示，节点占比以节点合计为分母', () => {
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 2,
        agents_total: 2,
        online_connections: 3, // 跨节点按 用户+IP 去重
        online_connections_by_server: { '1': 2, '2': 2 }, // 节点内计数合计 4
      }),
      servers: [makeServer(1, { used: 100 }), makeServer(2, { used: 100 })],
    })
    expect(view.totals.connections).toBe(3)
    expect(view.totals.nodeConnections).toBe(4)
    expect(view.totals.meanConnections).toBe(1.5)
    expect(view.totals.peakConnections).toBe(2)
    const shares = view.nodes.reduce((sum, node) => sum + node.connectionShare, 0)
    expect(shares).toBeCloseTo(1, 6)
    expect(view.nodes[0].connectionShare).toBeCloseTo(0.5, 6)
    assertFinite(view)
  })

  it('服务器列表缺失或周期用量为 0 时回退到 Top 榜本月实体流量口径', () => {
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 2,
        agents_total: 2,
        top_servers: [
          { server_id: 1, user_uuid: '', label: 'edge-one', up: 300, down: 300 },
          { server_id: 2, user_uuid: '', label: 'edge-two', up: 200, down: 200 },
        ],
        traffic_quota: {
          total_available_bytes: 2000,
          current_available_bytes: 1400,
          used_bytes: 600,
          limited_servers: 2,
        },
      }),
      servers: [],
    })
    expect(view.trafficBasis).toBe('month')
    expect(view.nodes).toHaveLength(2)
    expect(view.nodes[0]).toMatchObject({ serverId: 1, label: 'edge-one', trafficBytes: 600 })
    expect(view.nodes[1].trafficBytes).toBe(400)
    expect(view.nodes[0].trafficShare).toBeCloseTo(0.6, 6)
    expect(view.nodes[1].trafficShare).toBeCloseTo(0.4, 6)
    expect(view.components.quota.value).toBe(30)
    expect(view.components.trafficSkew.value).toBeCloseTo(20, 6)
    expect(view.hotspots).toEqual([])
    assertFinite(view)
  })

  it('节点按负载占比降序排序，峰值节点与在线率正确', () => {
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 2,
        agents_total: 4,
        online_connections: 10,
        online_connections_by_server: { '1': 1, '2': 7, '3': 2, '4': 0 },
      }),
      servers: [
        makeServer(1, { used: 100 }),
        makeServer(2, { used: 500 }),
        makeServer(3, { used: 300 }),
        makeServer(4, { used: 100, state: 'offline' }),
      ],
    })
    expect(view.nodes.map((node) => node.serverId)).toEqual([2, 3, 1, 4])
    expect(view.totals.activeNodes).toBe(2)
    expect(view.totals.nodesTotal).toBe(4)
    expect(view.totals.peakConnectionNode).toEqual({ serverId: 2, label: 'edge-2' })
    expect(view.totals.peakTrafficNode?.serverId).toBe(2)
    expect(view.totals.peakTrafficShare).toBeCloseTo(0.5, 6)
    assertFinite(view)
  })
})

describe('buildClusterLoad 视图不变量', () => {
  it('随机边界组合下 score 始终落在 0–100 且全部数值有限', () => {
    const scenarios: ClusterLoadView[] = [
      buildClusterLoad({
        overview: makeOverview({
          agents_online: Number.NaN,
          agents_total: Number.POSITIVE_INFINITY,
          top_servers: [
            { server_id: 1, user_uuid: '', label: '', up: Number.NaN, down: 10 },
            { server_id: Number.NaN, user_uuid: '', label: 'bad', up: 5, down: 5 },
          ],
        }),
        servers: [
          makeServer(1, { used: Number.POSITIVE_INFINITY, quota: -1, rx: 10, tx: Number.NaN }),
        ],
        points: [{ ts: Number.NaN, up: Number.POSITIVE_INFINITY, down: Number.NaN }],
      }),
      buildClusterLoad({
        overview: makeOverview({
          agents_online: 9,
          agents_total: 2,
          online_connections: 999,
          online_connections_by_server: { '1': 999, '2': 999 },
        }),
        servers: [makeServer(1, { used: 10 }), makeServer(2, { used: 10 })],
        points: [hourlyPoint(1, 1)],
      }),
    ]
    for (const view of scenarios) {
      expect(view.score).toBeGreaterThanOrEqual(0)
      expect(view.score).toBeLessThanOrEqual(100)
      expect(['idle', 'normal', 'elevated', 'overloaded']).toContain(view.level)
      assertFinite(view)
    }
  })
})

describe('online_has_sample 样本有效性', () => {
  it('online_has_sample=false 即便带 0 总数/空映射也不伪造真实 0', () => {
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 2,
        agents_total: 2,
        online_has_sample: false,
        online_connections: 0,
        online_connections_by_server: {},
        online_devices: 0,
        online_devices_by_server: { '1': 0, '2': 0 },
      }),
      servers: [makeServer(1, { used: 100 }), makeServer(2, { used: 100 })],
    })
    expect(view.onlineSample).toBe(false)
    expect(view.hasConnectionData).toBe(false)
    expect(view.hasDeviceData).toBe(false)
    expect(view.totals.connections).toBe(0)
    expect(view.totals.devices).toBe(0)
    expect(view.components.connectionSkew.available).toBe(false)
    expect(view.components.connectionSkew.detail).toBe('暂无在线 IP 样本')
    expect(view.nodes.every((node) => node.connections === 0 && node.devices === 0)).toBe(true)
    expect(view.nodes.every((node) => node.hotspot === null)).toBe(true)
    assertFinite(view)
  })

  it('online_has_sample=true 且确为 0 时保留真实 0（可用维度但不产生倾斜）', () => {
    const view = buildClusterLoad({
      overview: makeOverview({
        agents_online: 2,
        agents_total: 2,
        online_has_sample: true,
        online_connections: 0,
        online_connections_by_server: { '1': 0, '2': 0 },
        online_devices: 0,
        online_devices_by_server: { '1': 0, '2': 0 },
      }),
      servers: [makeServer(1, { used: 100 }), makeServer(2, { used: 100 })],
    })
    expect(view.onlineSample).toBe(true)
    expect(view.hasConnectionData).toBe(true)
    expect(view.hasDeviceData).toBe(true)
    expect(view.totals.connections).toBe(0)
    expect(view.components.connectionSkew.available).toBe(false)
    expect(view.components.connectionSkew.detail).toBe('当前无在线 IP')
    assertFinite(view)
  })

  it('旧后端缺字段且无连接映射时显示不可用（—）而非 0', () => {
    const view = buildClusterLoad({
      overview: makeOverview({ agents_online: 1, agents_total: 1 }),
      servers: [makeServer(1, { used: 100 })],
    })
    expect(view.onlineSample).toBeNull()
    expect(view.hasConnectionData).toBe(false)
    expect(view.hasDeviceData).toBe(false)
    expect(view.components.connectionSkew.detail).toBe('暂无在线 IP 数据')
  })
})
