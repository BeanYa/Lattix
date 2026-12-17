import type { Chain, XrayNode } from '@/lib/types'

import { hopServerCount } from './hop-backups'

export type ChainFilter = 'all' | 'active' | 'issue' | 'relay' | 'direct'
export type EntryKind = 'chain' | 'node'

export interface ChainListEntry {
  kind: EntryKind
  id: number
  key: string
  createdAt: string
}

export type ChainEntry =
  | (ChainListEntry & { kind: 'chain'; chain: Chain })
  | (ChainListEntry & { kind: 'node'; node: XrayNode })

export interface ChainDeepLink {
  kind: EntryKind
  id: number
  key: string
}

export function entryKey(kind: EntryKind, id: number): string {
  return `${kind}-${id}`
}

export function isDirectChain(chain: Chain): boolean {
  return chain.hops.length === 1
}

/** 与既有详情/概览的异常口径一致：链路或任一跳失败/降级。 */
export function hasChainIssue(chain: Chain): boolean {
  return (
    chain.status === 'failed' ||
    chain.status === 'active_failed' ||
    chain.status === 'exchange_failed' ||
    chain.status === 'degraded' ||
    chain.hops.some((hop) => hop.status === 'failed')
  )
}

export function hasEntryIssue(entry: ChainEntry): boolean {
  return entry.kind === 'chain' ? hasChainIssue(entry.chain) : entry.node.status === 'failed'
}

export function selectDirectNodes(chains: Chain[], nodes: XrayNode[]): XrayNode[] {
  const relayExitNodeIds = new Set<number>()
  for (const chain of chains) {
    for (const hop of chain.hops) {
      if (hop.role === 'exit') relayExitNodeIds.add(hop.node_id)
    }
  }
  return nodes.filter((node) => !relayExitNodeIds.has(node.id))
}

/**
 * 统一列表条目：沿用详情口径，独立直连节点（排除作为中转链路出口的节点）+
 * 全部链路，按创建时间倒序。chain 与 node 使用带类型前缀的 key 隔离同号对象。
 */
export function buildChainEntries(chains: Chain[], nodes: XrayNode[]): ChainEntry[] {
  const directNodes = selectDirectNodes(chains, nodes)
  const entries: ChainEntry[] = [
    ...directNodes.map((node) => ({
      kind: 'node' as const,
      id: node.id,
      key: entryKey('node', node.id),
      createdAt: node.created_at,
      node,
    })),
    ...chains.map((chain) => ({
      kind: 'chain' as const,
      id: chain.id,
      key: entryKey('chain', chain.id),
      createdAt: chain.created_at,
      chain,
    })),
  ]
  return entries.toSorted((a, b) => b.createdAt.localeCompare(a.createdAt))
}

export function chainBackupCount(chain: Chain): number {
  let total = 0
  for (const hop of chain.hops) {
    if (hop.orchestration) total += Math.max(0, hopServerCount(hop.orchestration) - 1)
  }
  return total
}

/** 与既有详情搜索口径一致（名称、跳点机器、#id、L 编号；独立节点含「直连」）。 */
export function filterChainEntries(
  entries: ChainEntry[],
  query: string,
  filter: ChainFilter,
): ChainEntry[] {
  const q = query.trim().toLowerCase()
  return entries.filter((entry) => {
    if (entry.kind === 'node') {
      const n = entry.node
      if (filter === 'active' && n.status !== 'active') return false
      if (filter === 'issue' && n.status !== 'failed') return false
      if (filter === 'relay') return false
      if (q) {
        const hay = `${n.name} ${n.server_alias} #${n.id} 直连`.toLowerCase()
        if (!hay.includes(q)) return false
      }
      return true
    }
    const c = entry.chain
    const isDirect = isDirectChain(c)
    const hasIssue = hasChainIssue(c)
    if (filter === 'active' && c.status !== 'active') return false
    if (filter === 'issue' && !hasIssue) return false
    if (filter === 'relay' && isDirect) return false
    if (filter === 'direct' && !isDirect) return false
    if (q) {
      const hopsText = c.hops.map((hop) => hop.server_alias).join(' ')
      const hay = `${c.name} ${hopsText} #${c.id} L${c.id % 9}`.toLowerCase()
      if (!hay.includes(q)) return false
    }
    return true
  })
}

export function countChainFilters(entries: ChainEntry[]): Record<ChainFilter, number> {
  let active = 0
  let issue = 0
  let relay = 0
  let direct = 0
  for (const entry of entries) {
    if (entry.kind === 'node') {
      direct += 1
      if (entry.node.status === 'active') active += 1
      if (entry.node.status === 'failed') issue += 1
      continue
    }
    const chain = entry.chain
    if (isDirectChain(chain)) direct += 1
    else relay += 1
    if (chain.status === 'active') active += 1
    if (hasChainIssue(chain)) issue += 1
  }
  return { all: entries.length, active, issue, relay, direct }
}

/**
 * 既有深链解析：
 * - `?sel=<数字>` 只匹配链路，不回退到同号独立节点（历史语义）；
 * - `/network/chains/:id` 指向链路；
 * - `/network/nodes/:id` 指向独立节点。
 * 与 `Chains.tsx` 既有优先级一致：`sel` 优先于路径匹配。
 */
export function parseChainDeepLink(location: string, search: string): ChainDeepLink | null {
  const sel = new URLSearchParams(search).get('sel')
  if (sel && /^\d+$/.test(sel)) {
    const id = Number(sel)
    return { kind: 'chain', id, key: entryKey('chain', id) }
  }
  const chainMatch = /^\/network\/chains\/(\d+)$/.exec(location)
  if (chainMatch) {
    const id = Number(chainMatch[1])
    return { kind: 'chain', id, key: entryKey('chain', id) }
  }
  const nodeMatch = /^\/network\/nodes\/(\d+)$/.exec(location)
  if (nodeMatch) {
    const id = Number(nodeMatch[1])
    return { kind: 'node', id, key: entryKey('node', id) }
  }
  return null
}

export function toggleOpenKey(openKeys: ReadonlySet<string>, key: string): Set<string> {
  const next = new Set(openKeys)
  if (next.has(key)) next.delete(key)
  else next.add(key)
  return next
}

export function openVisibleKeys(
  openKeys: ReadonlySet<string>,
  visibleEntries: ChainEntry[],
): Set<string> {
  const next = new Set(openKeys)
  for (const entry of visibleEntries) next.add(entry.key)
  return next
}

/** 只收起当前可见结果；筛选隐藏的链路保留展开状态，恢复可见时仍展开。 */
export function closeVisibleKeys(
  openKeys: ReadonlySet<string>,
  visibleEntries: ChainEntry[],
): Set<string> {
  if (visibleEntries.length === 0) return openKeys instanceof Set ? openKeys : new Set(openKeys)
  const next = new Set(openKeys)
  for (const entry of visibleEntries) next.delete(entry.key)
  return next
}

/** 仅保留仍存在的对象；返回原引用表示无变化，避免轮询重复写入。 */
export function pruneOpenKeys(
  openKeys: ReadonlySet<string>,
  validKeys: ReadonlySet<string>,
): Set<string> {
  let changed = false
  for (const key of openKeys) {
    if (!validKeys.has(key)) {
      changed = true
      break
    }
  }
  if (!changed) return openKeys as Set<string>
  const next = new Set<string>()
  for (const key of openKeys) if (validKeys.has(key)) next.add(key)
  return next
}

export function countOpenEntries(openKeys: ReadonlySet<string>, entries: ChainEntry[]): number {
  let count = 0
  for (const entry of entries) if (openKeys.has(entry.key)) count += 1
  return count
}
