import type { ChainOrchestration, OrchestrationNode } from '@/lib/types'

export interface HopBackupCandidate {
  node: OrchestrationNode
  isRoot: boolean
  /** 备选序号（从 1 开始），根服务器为 null。 */
  backupIndex: number | null
  active: boolean
}

/** 编排图内不同服务器总数（入口/根 + 备选）。 */
export function hopServerCount(orchestration?: ChainOrchestration | null): number {
  if (!orchestration) return 0
  const ids = new Set<number>()
  for (const node of orchestration.nodes) {
    if (node.kind === 'server' && node.server_id) ids.add(node.server_id)
  }
  return ids.size
}

/**
 * 按「根服务器在前，其余服务器按编排图 BFS 顺序」返回去重后的服务器节点。
 * 无根服务器时返回空（与既有只读编排展示一致）。
 */
export function orderedHopServers(orchestration?: ChainOrchestration | null): OrchestrationNode[] {
  if (!orchestration) return []
  const byId = new Map(orchestration.nodes.map((node) => [node.id, node]))
  const outgoing = new Map<number, number[]>()
  for (const edge of orchestration.edges) {
    const list = outgoing.get(edge.from) ?? []
    list.push(edge.to)
    outgoing.set(edge.from, list)
  }
  const root = orchestration.nodes.find((node) => node.kind === 'server' && node.is_root)
  if (!root) return []
  const ordered: OrchestrationNode[] = [root]
  const seenNodeIds = new Set<number>([root.id])
  const seenServerIds = new Set<number>(root.server_id ? [root.server_id] : [])
  const queue: OrchestrationNode[] = [root]
  while (queue.length > 0) {
    const server = queue.shift() as OrchestrationNode
    for (const triggerId of outgoing.get(server.id) ?? []) {
      const trigger = byId.get(triggerId)
      if (!trigger || trigger.kind !== 'trigger') continue
      for (const targetId of outgoing.get(trigger.id) ?? []) {
        const target = byId.get(targetId)
        if (!target || target.kind !== 'server') continue
        if (seenNodeIds.has(target.id)) continue
        if (target.server_id && seenServerIds.has(target.server_id)) continue
        seenNodeIds.add(target.id)
        if (target.server_id) seenServerIds.add(target.server_id)
        ordered.push(target)
        queue.push(target)
      }
    }
  }
  return ordered
}

/**
 * 某跳的主备候选行（逐行展示，不含重叠堆叠）。
 * 当前跳的服务器已由跳位卡本身展示，这里排除它，只返回其余候选。
 */
export function buildHopBackupCandidates(
  orchestration: ChainOrchestration | null | undefined,
  currentServerId?: number,
): HopBackupCandidate[] {
  if (!orchestration) return []
  // 数据契约：当前跳 hop.server_id 是权威的当前运行服务器（后端
  // buildHopOrchestrationDTO 将 ActiveServerID 设为 hop.ServerID、仅该 node.Active=true）。
  // 调用方传入 currentServerId 时，它已被前卡承载并从候选中排除；其余候选一律不再
  // 标 active，避免接口字段不一致时出现双「当前运行」。
  const activeServerId = currentServerId ?? orchestration.active_server_id
  let backupIndex = 0
  const candidates = orderedHopServers(orchestration).map((node) => {
    const isRoot = node.is_root === true
    return {
      node,
      isRoot,
      backupIndex: isRoot ? null : ++backupIndex,
      active: node.server_id !== undefined && node.server_id === activeServerId,
    }
  })
  return candidates.filter((candidate) => candidate.node.server_id !== currentServerId)
}
