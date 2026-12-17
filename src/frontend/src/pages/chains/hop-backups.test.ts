import { describe, expect, it } from 'vitest'

import type { ChainOrchestration, OrchestrationNode } from '@/lib/types'

import { buildHopBackupCandidates, hopServerCount, orderedHopServers } from './hop-backups'

function server(
  id: number,
  serverId: number,
  root = false,
  extra: Partial<OrchestrationNode> = {},
): OrchestrationNode {
  return {
    id,
    kind: 'server',
    server_id: serverId,
    priority: 0,
    is_root: root,
    online: true,
    banned: false,
    alias: `Server ${serverId}`,
    ...extra,
  }
}

function trigger(id: number, subject: string, action: string): OrchestrationNode {
  return {
    id,
    kind: 'trigger',
    priority: 0,
    subject: subject as OrchestrationNode['subject'],
    action: action as OrchestrationNode['action'],
    online: false,
    banned: false,
  }
}

function graph(): ChainOrchestration {
  return {
    root_server_id: 1,
    active_server_id: 2,
    triggered: true,
    nodes: [
      server(10, 1, true),
      trigger(11, 'self', 'ban_suspected'),
      trigger(12, 'self', 'ban_banned'),
      server(13, 2, false, { active: true }),
      trigger(14, 'root', 'recovered'),
      server(15, 3),
      trigger(16, 'self', 'ban_banned'),
    ],
    edges: [
      { from: 10, to: 11 },
      { from: 10, to: 12 },
      { from: 11, to: 13 },
      { from: 12, to: 13 },
      { from: 14, to: 10 },
      { from: 10, to: 14 },
      { from: 13, to: 16 },
      { from: 16, to: 15 },
    ],
  }
}

describe('hop-backups', () => {
  it('按根服务器在前、其余按 BFS 顺序返回去重后的服务器', () => {
    expect(orderedHopServers(graph()).map((node) => node.server_id)).toEqual([1, 2, 3])
    expect(hopServerCount(graph())).toBe(3)
    expect(orderedHopServers(null)).toEqual([])
    expect(hopServerCount(undefined)).toBe(0)
  })

  it('排除当前跳服务器；故障切换到备选时根服务器仍作为主选列出', () => {
    const data = graph()
    const candidates = buildHopBackupCandidates(data, 2)
    expect(candidates.map((item) => item.node.server_id)).toEqual([1, 3])
    expect(candidates[0]).toMatchObject({ isRoot: true, backupIndex: null })
    expect(candidates[1]).toMatchObject({ isRoot: false, backupIndex: 2, active: false })

    data.active_server_id = 1
    const normal = buildHopBackupCandidates(data, 1)
    expect(normal.map((item) => item.node.server_id)).toEqual([2, 3])
    expect(normal.map((item) => item.backupIndex)).toEqual([1, 2])
  })

  it('主选 + 4 台备选不截断；末位备选正在运行时其余候选完整列出且不重复', () => {
    const rootId = 10
    const nodes: OrchestrationNode[] = [server(rootId, 1, true)]
    const edges: Array<{ from: number; to: number }> = []
    for (let index = 0; index < 4; index += 1) {
      const triggerId = 30 + index
      const backupServerId = index + 2
      nodes.push(trigger(triggerId, 'self', 'ban_banned'))
      nodes.push(server(40 + index, backupServerId, false, { active: backupServerId === 5 }))
      edges.push({ from: rootId, to: triggerId }, { from: triggerId, to: 40 + index })
    }
    const data: ChainOrchestration = {
      root_server_id: 1,
      active_server_id: 5,
      triggered: true,
      nodes,
      edges,
    }
    expect(orderedHopServers(data).map((node) => node.server_id)).toEqual([1, 2, 3, 4, 5])
    expect(hopServerCount(data)).toBe(5)
    // 当前运行的末位备选（server 5）由前卡承载；其余 4 台候选不重复、不遗漏。
    const activeLast = buildHopBackupCandidates(data, 5)
    expect(activeLast.map((item) => item.node.server_id)).toEqual([1, 2, 3, 4])
    expect(activeLast.map((item) => item.backupIndex)).toEqual([null, 1, 2, 3])
    expect(activeLast.some((item) => item.node.server_id === 5)).toBe(false)
    expect(activeLast.every((item) => item.active === false)).toBe(true)
    // 字段不一致（active 指向根服务器、当前跳是末位备选）也不在其余候选中标 active。
    const inconsistent = buildHopBackupCandidates(
      {
        ...data,
        active_server_id: 1,
        nodes: data.nodes.map((node) => ({
          ...node,
          active: node.server_id === 1 || node.server_id === 5,
        })),
      },
      5,
    )
    expect(inconsistent.map((item) => item.node.server_id)).toEqual([1, 2, 3, 4])
    expect(inconsistent.every((item) => item.active === false)).toBe(true)
    // 主选运行时 4 台备选全部保留（不沿用旧 buildHopStack 的 4 台上限）。
    const rootActive = buildHopBackupCandidates({ ...data, active_server_id: 1 }, 1)
    expect(rootActive.map((item) => item.node.server_id)).toEqual([2, 3, 4, 5])
    expect(rootActive.map((item) => item.backupIndex)).toEqual([1, 2, 3, 4])
  })

  it('没有根服务器时返回空，重复 server_id 只计一次', () => {
    const data = graph()
    data.nodes = data.nodes.filter((node) => !node.is_root)
    expect(orderedHopServers(data)).toEqual([])
    expect(buildHopBackupCandidates(data, 1)).toEqual([])

    const duplicate = graph()
    duplicate.nodes.push(server(20, 1))
    expect(orderedHopServers(duplicate).map((node) => node.server_id)).toEqual([1, 2, 3])
    expect(hopServerCount(duplicate)).toBe(3)
  })
})
