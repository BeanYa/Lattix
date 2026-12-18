import { describe, expect, it } from 'vitest'

import type { Server, TrafficStatTopItem } from '@/lib/types'

import { formatServerShare, buildTopServersView } from './top-servers'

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
    for (const [key, item] of Object.entries(value)) assertFinite(item, `${path}.${key}`)
  }
}

function item(serverId: number, label: string, up: number, down: number): TrafficStatTopItem {
  return { server_id: serverId, user_uuid: '', label, up, down }
}

function server(
  id: number,
  overrides: {
    alias?: string
    state?: Server['connection_state']
    rx?: number | null
    tx?: number | null
  } = {},
): Server {
  const { alias = `node-${id}`, state = 'online', rx = null, tx = null } = overrides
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

describe('buildTopServersView', () => {
  it('空列表 / null / undefined / 全零流量：返回空视图且不产生 NaN', () => {
    for (const input of [null, undefined, [], [item(1, 'zero', 0, 0)]]) {
      const view = buildTopServersView(input, [])
      expect(view.hasData).toBe(false)
      expect(view.rows).toEqual([])
      expect(view.donutSegments).toEqual([])
      expect(view.total).toBe(0)
      expect(view.maxTotal).toBe(0)
      expect(view.topShare).toBe(0)
      expect(view.top3Share).toBe(0)
      expect(view.count).toBe(0)
      assertFinite(view)
    }
  })

  it('单台服务器：占比 100%，环图单段，堆叠条内部上下行比例正确', () => {
    const view = buildTopServersView([item(7, 'solo', 300, 700)], [server(7, { rx: 100, tx: 20 })])
    expect(view.hasData).toBe(true)
    expect(view.count).toBe(1)
    expect(view.total).toBe(1000)
    expect(view.maxTotal).toBe(1000)
    expect(view.rows[0]).toMatchObject({
      serverId: 7,
      rank: 1,
      label: 'solo',
      up: 300,
      down: 700,
      total: 1000,
      share: 1,
      upShare: 0.3,
      downShare: 0.7,
      barRatio: 1,
      colorSlot: 0,
      online: true,
      rateBps: 120,
    })
    expect(view.donutSegments).toHaveLength(1)
    expect(view.donutSegments[0]).toMatchObject({
      key: '7',
      label: 'solo',
      value: 1000,
      share: 1,
      colorSlot: 0,
      serverIds: [7],
      rank: 1,
    })
    expect(view.topShare).toBe(1)
    expect(view.top3Share).toBe(1)
    assertFinite(view)
  })

  it('5 台服务器：全部单独成段，无「其余」段，占比之和为 100%', () => {
    const items = [5, 4, 3, 2, 1].map((id, index) =>
      item(id, `s-${id}`, (index + 1) * 100, (index + 1) * 100),
    )
    const view = buildTopServersView(items, [])
    expect(view.rows).toHaveLength(5)
    expect(view.donutSegments).toHaveLength(5)
    expect(view.donutSegments.every((segment) => segment.key !== 'rest')).toBe(true)
    expect(view.rows.map((row) => row.serverId)).toEqual([1, 2, 3, 4, 5])
    expect(view.rows.map((row) => row.barRatio)).toEqual([1, 0.8, 0.6, 0.4, 0.2])
    const totalShare = view.rows.reduce((sum, row) => sum + row.share, 0)
    expect(totalShare).toBeCloseTo(1, 6)
    expect(view.topShare).toBeCloseTo(1000 / 3000, 6)
    expect(view.top3Share).toBeCloseTo((1000 + 800 + 600) / 3000, 6)
    assertFinite(view)
  })

  it('10 台服务器（含长名称）：Top 5 单独成段，第 6 台起合并为「其余 5 台」', () => {
    const longName = '非常长的东京中转服务器名称-用于验证省略号与悬浮提示'
    const items = Array.from({ length: 10 }, (_, index) => {
      const amount = (10 - index) * 100
      return item(index + 1, index === 0 ? longName : `edge-${index + 1}`, amount, amount)
    })
    const view = buildTopServersView(items, [])
    expect(view.rows).toHaveLength(10)
    expect(view.rows[0].label).toBe(longName)
    expect(view.rows[0].rank).toBe(1)
    expect(view.rows[0].share).toBeCloseTo(2000 / 11000, 6)
    expect(view.rows[0].barRatio).toBe(1)
    expect(view.rows[0].colorSlot).toBe(0)
    expect(view.rows[4].colorSlot).toBe(4)
    expect(view.rows[5].colorSlot).toBe(-1)
    expect(view.donutSegments).toHaveLength(6)
    const rest = view.donutSegments[5]
    expect(rest).toMatchObject({
      key: 'rest',
      label: '其余 5 台',
      colorSlot: 5,
      rank: null,
      serverIds: [6, 7, 8, 9, 10],
    })
    expect(rest.value).toBe(2 * (500 + 400 + 300 + 200 + 100))
    expect(rest.share).toBeCloseTo(3000 / 11000, 6)
    const segmentShareSum = view.donutSegments.reduce((sum, segment) => sum + segment.share, 0)
    expect(segmentShareSum).toBeCloseTo(1, 6)
    assertFinite(view)
  })

  it('按合计降序排序（同合计按 server_id 升序），并从服务器列表补充状态/连接/速率', () => {
    const items = [
      item(2, 'beta', 100, 400), // 500
      item(1, 'alpha', 500, 0), // 500
      item(3, '', 50, 50), // 100，空名称回退服务器 alias
      item(4, '', 200, 0), // 200，服务器列表缺失 + alias 为空回退 #4
    ]
    const view = buildTopServersView(
      items,
      [
        server(2, { alias: 'beta-alias', state: 'offline', rx: 10, tx: null }),
        server(1, { alias: 'alpha-alias', state: 'online', rx: 100, tx: 50 }),
        server(3, { alias: 'gamma-alias', state: 'updating', rx: null, tx: null }),
      ],
      new Map([
        [1, 12],
        [2, 3],
      ]),
    )
    expect(view.rows.map((row) => row.serverId)).toEqual([1, 2, 4, 3])
    expect(view.rows[0]).toMatchObject({
      label: 'alpha',
      share: 500 / 1300,
      upShare: 1,
      downShare: 0,
      connections: 12,
      online: true,
      rateBps: 150,
    })
    expect(view.rows[1]).toMatchObject({
      label: 'beta',
      connections: 3,
      online: false,
      connectionState: 'offline',
      rateBps: 10,
    })
    expect(view.rows[2]).toMatchObject({
      label: '服务器 #4',
      connections: 0,
      online: null,
      connectionState: null,
      rateBps: null,
    })
    expect(view.rows[3]).toMatchObject({
      label: 'gamma-alias',
      connections: 0,
      online: false,
      connectionState: 'updating',
      rateBps: null,
    })
    assertFinite(view)
  })

  it('支持对象形式的 online_connections_by_server（键为字符串服务器 id）', () => {
    const view = buildTopServersView([item(1, 'a', 10, 10), item(2, 'b', 5, 5)], [], {
      '1': 9,
      '2': 1,
    })
    expect(view.rows[0].connections).toBe(9)
    expect(view.rows[1].connections).toBe(1)
    assertFinite(view)
  })

  it('脏数据清洗：NaN / Infinity / 负数 / 非法 id 被忽略或归零，占比不为 NaN', () => {
    const items = [
      { server_id: Number.NaN, user_uuid: '', label: 'bad-id', up: 10, down: 10 },
      item(1, 'valid', Number.POSITIVE_INFINITY, 100),
      item(2, 'negative', -50, 100),
      item(3, 'nan', Number.NaN, Number.NaN),
    ] as TrafficStatTopItem[]
    const view = buildTopServersView(items, [], { '1': Number.NaN, '2': -2 })
    expect(view.rows.map((row) => row.serverId)).toEqual([1, 2])
    expect(view.rows[0]).toMatchObject({ label: 'valid', up: 0, down: 100, total: 100 })
    expect(view.rows[1]).toMatchObject({ label: 'negative', up: 0, down: 100, total: 100 })
    expect(view.rows[0].share).toBeCloseTo(0.5, 6)
    expect(view.rows[1].share).toBeCloseTo(0.5, 6)
    expect(view.rows.every((row) => row.connections === 0)).toBe(true)
    expect(view.total).toBe(200)
    assertFinite(view)
  })
})

describe('formatServerShare', () => {
  it('输出一位小数百分比并夹取非法值', () => {
    expect(formatServerShare(0.342)).toBe('34.2%')
    expect(formatServerShare(0)).toBe('0.0%')
    expect(formatServerShare(Number.NaN)).toBe('0.0%')
  })
})

describe('buildTopServersView online_has_sample', () => {
  const servers = [server(1), server(2)]
  const items = [item(1, 'node-1', 300, 700), item(2, 'node-2', 200, 300)]

  it('online_has_sample=false 时在线列返回 null（暂无样本）而非 0', () => {
    const view = buildTopServersView(items, servers, { '1': 0, '2': 0 }, { '1': 0, '2': 0 }, false)
    expect(view.onlineSample).toBe(false)
    expect(view.hasData).toBe(true)
    expect(view.rows.every((row) => row.connections === null && row.devices === null)).toBe(true)
  })

  it('online_has_sample=true 且确为 0 时保留真实 0', () => {
    const view = buildTopServersView(items, servers, { '1': 0, '2': 0 }, { '1': 0, '2': 0 }, true)
    expect(view.onlineSample).toBe(true)
    expect(view.rows[0].connections).toBe(0)
    expect(view.rows[0].devices).toBe(0)
  })

  it('旧后端缺 online_has_sample：有 map 用 map，无 map 显示暂无数据', () => {
    const withMaps = buildTopServersView(items, servers, { '1': 5 }, { '1': 2 })
    expect(withMaps.onlineSample).toBeNull()
    expect(withMaps.rows[0].connections).toBe(5)
    expect(withMaps.rows[0].devices).toBe(2)
    const noMaps = buildTopServersView(items, servers)
    expect(noMaps.rows.every((row) => row.connections === null && row.devices === null)).toBe(true)
  })
})
