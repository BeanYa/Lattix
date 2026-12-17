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
