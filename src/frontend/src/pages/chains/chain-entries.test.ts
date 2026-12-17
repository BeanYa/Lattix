import { describe, expect, it } from 'vitest'

import type { Chain, ChainHop, XrayNode } from '@/lib/types'

import {
  buildChainEntries,
  chainBackupCount,
  closeVisibleKeys,
  countChainFilters,
  countOpenEntries,
  filterChainEntries,
  openVisibleKeys,
  parseChainDeepLink,
  pruneOpenKeys,
  toggleOpenKey,
} from './chain-entries'

function hop(
  partial: Partial<ChainHop> & { id: number; seq: number; role: ChainHop['role'] },
): ChainHop {
  return {
    server_id: partial.seq + 1,
    server_alias: `节点 ${partial.seq + 1}`,
    address: '',
    node_id: 0,
    status: 'active',
    error: '',
    forward_port: 443,
    portal_port: 0,
    ...partial,
  }
}

function makeChain(partial: Partial<Chain> & { id: number }): Chain {
  return {
    name: `链路 ${partial.id}`,
    status: 'active',
    error: '',
    created_at: '2026-01-01T00:00:00Z',
    hops: [
      hop({ id: 1000 + partial.id, seq: 0, role: 'entry', server_alias: `入口 ${partial.id}` }),
    ],
    service_node_id: 0,
    endpoint_id: 0,
    entry_port: 443,
    traffic_multiplier: '1',
    published_revision_id: 1,
    desired_revision_id: 1,
    revision_forced: false,
    revision_tasks: [],
    ...partial,
  }
}

function makeNode(partial: Partial<XrayNode> & { id: number }): XrayNode {
  return {
    name: `节点 ${partial.id}`,
    server_id: 1,
    server_alias: `直连服务器 ${partial.id}`,
    protocol: 'vless',
    port: 443,
    status: 'active',
    error: null,
    traffic: null,
    config_template: {} as XrayNode['config_template'],
    realized_config: null,
    created_at: '2026-01-01T00:00:00Z',
    ...partial,
  }
}

describe('buildChainEntries', () => {
  it('沿用详情口径：排除链路出口节点、按创建时间倒序，并隔离同号链路的 key', () => {
    const relay = makeChain({
      id: 5,
      created_at: '2026-01-02T00:00:00Z',
      hops: [
        hop({ id: 51, seq: 0, role: 'entry', server_alias: '入口 A' }),
        hop({ id: 52, seq: 1, role: 'exit', server_alias: '出口 B', node_id: 2 }),
      ],
    })
    const single = makeChain({ id: 7, created_at: '2026-01-04T00:00:00Z' })
    const nodes = [
      makeNode({ id: 5, name: '独立节点同号', created_at: '2026-01-03T00:00:00Z' }),
      makeNode({ id: 2, name: '中转出口节点', created_at: '2026-01-05T00:00:00Z' }),
      makeNode({ id: 8, name: '最早节点', created_at: '2026-01-01T00:00:00Z' }),
    ]
    const entries = buildChainEntries([relay, single], nodes)
    expect(entries.map((entry) => entry.key)).toEqual(['chain-7', 'node-5', 'chain-5', 'node-8'])
    expect(entries.map((entry) => entry.kind)).toEqual(['chain', 'node', 'chain', 'node'])
    expect(new Set(entries.map((entry) => entry.key)).size).toBe(entries.length)
  })
})

describe('filterChainEntries / countChainFilters', () => {
  const relayActive = makeChain({
    id: 1,
    name: '美西中转',
    hops: [
      hop({ id: 11, seq: 0, role: 'entry', server_alias: '洛杉矶 A' }),
      hop({ id: 12, seq: 1, role: 'exit', server_alias: '东京 B', node_id: 2 }),
    ],
  })
  const singleActive = makeChain({
    id: 2,
    name: '上海直连',
    hops: [hop({ id: 21, seq: 0, role: 'entry', server_alias: '上海直连服务器' })],
  })
  const relayIssue = makeChain({
    id: 3,
    name: '异常中转',
    hops: [
      hop({ id: 31, seq: 0, role: 'entry', server_alias: '入口 C', status: 'failed' }),
      hop({ id: 32, seq: 1, role: 'exit', server_alias: '出口 D', node_id: 3 }),
    ],
  })
  const exchangeFailed = makeChain({ id: 4, name: '转换失败链路', status: 'exchange_failed' })
  const nodeActive = makeNode({ id: 10, name: '独立节点甲', server_alias: 'SERVER-A' })
  const nodeFailed = makeNode({ id: 11, name: '独立节点乙', status: 'failed' })
  const nodePending = makeNode({ id: 12, name: '独立节点丙', status: 'pending' })
  const entries = buildChainEntries(
    [relayActive, singleActive, relayIssue, exchangeFailed],
    [nodeActive, nodeFailed, nodePending],
  )
  const keys = (list: ReturnType<typeof filterChainEntries>) =>
    list.map((entry) => entry.key).toSorted()

  it('计数沿用详情口径（含独立直连节点）', () => {
    expect(countChainFilters(entries)).toEqual({
      all: 7,
      active: 4,
      issue: 3,
      relay: 2,
      direct: 5,
    })
  })

  it('筛选条件与既有语义一致', () => {
    expect(keys(filterChainEntries(entries, '', 'all'))).toEqual(keys(entries))
    expect(keys(filterChainEntries(entries, '', 'active'))).toEqual(
      ['chain-1', 'chain-2', 'chain-3', 'node-10'].toSorted(),
    )
    expect(keys(filterChainEntries(entries, '', 'issue'))).toEqual(
      ['chain-3', 'chain-4', 'node-11'].toSorted(),
    )
    expect(keys(filterChainEntries(entries, '', 'relay'))).toEqual(['chain-1', 'chain-3'])
    expect(keys(filterChainEntries(entries, '', 'direct'))).toEqual(
      ['chain-2', 'chain-4', 'node-10', 'node-11', 'node-12'].toSorted(),
    )
  })

  it('搜索范围：链名称/跳点机器/#id/L 编号，独立节点含「直连」', () => {
    expect(keys(filterChainEntries(entries, '洛杉矶', 'all'))).toEqual(['chain-1'])
    expect(keys(filterChainEntries(entries, '#4', 'all'))).toEqual(['chain-4'])
    expect(keys(filterChainEntries(entries, 'L4', 'all'))).toEqual(['chain-4'])
    expect(keys(filterChainEntries(entries, 'server-a', 'all'))).toEqual(['node-10'])
    expect(keys(filterChainEntries(entries, '直连', 'all'))).toEqual(
      ['chain-2', 'node-10', 'node-11', 'node-12'].toSorted(),
    )
    expect(filterChainEntries(entries, '不存在', 'all')).toEqual([])
  })
})

describe('parseChainDeepLink', () => {
  it('数字 sel 只匹配链路，路径分别匹配链路与独立节点', () => {
    expect(parseChainDeepLink('/network/chains', '?sel=5')).toEqual({
      kind: 'chain',
      id: 5,
      key: 'chain-5',
    })
    expect(parseChainDeepLink('/network/chains/5', '')).toEqual({
      kind: 'chain',
      id: 5,
      key: 'chain-5',
    })
    expect(parseChainDeepLink('/network/nodes/5', '')).toEqual({
      kind: 'node',
      id: 5,
      key: 'node-5',
    })
    expect(parseChainDeepLink('/network/chains', '?sel=abc&tab=details')).toBeNull()
    expect(parseChainDeepLink('/network/chains/5', '?sel=9&keep=1')).toEqual({
      kind: 'chain',
      id: 9,
      key: 'chain-9',
    })
    expect(parseChainDeepLink('/network/nodes/12', '?tab=details&foo=bar')).toEqual({
      kind: 'node',
      id: 12,
      key: 'node-12',
    })
  })
})

describe('展开状态 helpers', () => {
  const entries = buildChainEntries(
    [makeChain({ id: 5, name: '链路甲' }), makeChain({ id: 6, name: '链路乙' })],
    [makeNode({ id: 5, name: '同号独立节点' })],
  )

  it('同号链路与节点按类型 key 隔离切换', () => {
    let open = new Set<string>()
    open = toggleOpenKey(open, 'chain-5')
    expect([...open]).toEqual(['chain-5'])
    expect(open.has('node-5')).toBe(false)
    open = toggleOpenKey(open, 'node-5')
    expect(open.has('chain-5')).toBe(true)
    expect(open.has('node-5')).toBe(true)
    open = toggleOpenKey(open, 'node-5')
    expect([...open]).toEqual(['chain-5'])
  })

  it('批量展开/收起只影响当前可见结果，隐藏项保留状态', () => {
    const visible = entries.filter((entry) => entry.key === 'chain-6')
    let open = new Set(['chain-5'])
    open = openVisibleKeys(open, visible)
    expect([...open].toSorted()).toEqual(['chain-5', 'chain-6'])
    open = closeVisibleKeys(open, visible)
    expect([...open]).toEqual(['chain-5'])
    expect(countOpenEntries(open, entries)).toBe(1)
  })

  it('prune 仅移除已不存在的对象，并在无变化时返回原引用', () => {
    const open = new Set(['chain-5', 'node-5', 'chain-99'])
    const same = pruneOpenKeys(open, new Set(['chain-5', 'node-5', 'chain-99']))
    expect(same).toBe(open)
    const pruned = pruneOpenKeys(open, new Set(['chain-5', 'node-5']))
    expect([...pruned].toSorted()).toEqual(['chain-5', 'node-5'])
  })
})

describe('chainBackupCount', () => {
  it('统计所有跳的备选数量', () => {
    const chain = makeChain({
      id: 9,
      hops: [
        hop({
          id: 91,
          seq: 0,
          role: 'entry',
          orchestration: {
            root_server_id: 1,
            active_server_id: 1,
            triggered: false,
            nodes: [
              {
                id: 1,
                kind: 'server',
                server_id: 1,
                priority: 0,
                is_root: true,
                online: true,
                banned: false,
              },
              {
                id: 2,
                kind: 'server',
                server_id: 2,
                priority: 0,
                online: true,
                banned: false,
              },
              {
                id: 3,
                kind: 'server',
                server_id: 3,
                priority: 0,
                online: false,
                banned: false,
              },
            ],
            edges: [],
          },
        }),
        hop({ id: 92, seq: 1, role: 'exit', server_alias: '出口' }),
      ],
    })
    expect(chainBackupCount(chain)).toBe(2)
  })
})
