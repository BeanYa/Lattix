import { useCallback, useMemo, useRef, useState } from 'react'
import { isUserOnline } from './online'

import { api, errorMessage } from '@/lib/api'
import { reconcileArray } from '@/lib/equality'
import { isPanelTransitionWindow, type PanelConnectionStatus } from '@/lib/panel-lifecycle'
import type { Chain, PanelLifecycleSnapshot, Server, SubUser } from '@/lib/types'
import { useContentList, useContentState } from '@/lib/use-content-state'
import { usePolling } from '@/lib/use-polling'

/**
 * 控制台待处理队列的数据派生层（方案 3.1 / 5.1.1）。
 *
 * 数据源：复用现有 api.servers、api.chains 与 api.users，
 * 由 requester 统一处理重试、取消与错误；不新增请求库。
 */

/** 队列严重度：critical = 故障，warning = 降级 / 待处理。 */
export type BoardSeverity = 'critical' | 'warning'

/** 控制台单条待处理事项；同一对象（服务器或链路）最多一条。 */
export type BoardItem = {
  /** 稳定标识，形如 server-12 / chain-7，可直接作为列表 key。 */
  id: string
  kind: 'server' | 'chain'
  severity: BoardSeverity
  /** 对象名称：服务器 alias / 链路 name。 */
  title: string
  /** 触发原因；同时命中多个条件时以「；」拼接。 */
  reason: string
  /** 影响面文案；由关联链路与用户列表客户端 join 派生。 */
  impact?: string
  /** 影响用户数（用于同严重度内排序）。 */
  impactUsers?: number
  /** 链路色槽位（0-8），仅 kind='chain' 时存在。 */
  lineIndex?: number
  /** 异常可确认的起始时间（ISO 字符串）；无可靠时间时不填。 */
  since?: string
  /** 对象详情页或带选中态的列表地址。 */
  href: string
  actions?: { label: string; href: string; tone?: 'primary' | 'default' }[]
}

/** 机群脉搏所需的汇总读数；与队列同一轮请求派生，避免页面重复拉取。 */
export type BoardSummary = {
  serversTotal: number
  serversOnline: number
  serversDrift: number
  chainsTotal: number
  chainsHealthy: number
  usersTotal: number
  usersOnline: number
  /** 最近一次成功刷新的时间（ISO）；全部请求失败时保留上一次值。 */
  updatedAt: string | null
}

/** 控制台相关页面的轮询间隔：30 秒静默刷新一次。 */
const POLL_INTERVAL_MS = 30_000
/** Settings/Logs 等无关页面降低轮询压力：仅轮询服务器列表，60 秒一次。 */
const UNRELATED_POLL_INTERVAL_MS = 60_000
/** 需要完整队列数据的路由域：控制台、网络域与访问域。 */
const RELEVANT_ROUTE_PREFIXES = ['/board', '/network', '/access']
/** 队列最多展示 8 条；计数仍基于全部条目。 */
const MAX_ITEMS = 8

/** critical 排在 warning 之前。 */
const SEVERITY_RANK: Record<BoardSeverity, number> = { critical: 0, warning: 1 }

/** 服务器是否命中异常；命中时返回该对象应得的最高严重度。 */
function serverSeverity(server: Server): BoardSeverity | null {
  if (
    server.connection_state === 'offline' ||
    server.connection_state === 'auth_rejected' ||
    server.connection_state === 'never_connected'
  ) {
    return 'critical'
  }
  return server.config_drift ? 'warning' : null
}

/** 汇总单个服务器的全部命中原因；同一对象只生成一条队列项时用于拼接。 */
function serverReasons(server: Server): string[] {
  const reasons: string[] = []
  if (server.connection_state === 'offline') {
    reasons.push(
      server.last_disconnect_reason
        ? `Agent 已离线：${server.last_disconnect_reason}`
        : 'Agent 已离线，面板无法下发配置或同步状态',
    )
  } else if (server.connection_state === 'auth_rejected') {
    reasons.push(
      server.last_disconnect_reason
        ? `Agent 认证被拒绝：${server.last_disconnect_reason}`
        : 'Agent 认证被拒绝：令牌可能已失效，请轮换令牌后重连',
    )
  } else if (server.connection_state === 'never_connected') {
    reasons.push('服务器从未成功连接 Agent：请检查安装命令与网络连通性')
  }
  if (server.config_drift) {
    reasons.push('配置漂移：Agent 上报值与期望配置不一致')
  }
  return reasons
}

/** 服务器异常的发生时间；仅使用后端已暴露的时间字段，避免凭空造时间。 */
function serverSince(server: Server): string | undefined {
  if (server.connection_state === 'offline' || server.connection_state === 'auth_rejected') {
    return server.last_disconnected_at ?? server.last_seen_at ?? undefined
  }
  if (server.connection_state === 'never_connected') {
    return server.created_at || undefined
  }
  return server.agent_settings_reported_at ?? undefined
}

/** 链路异常的发生时间；契约无状态变更时间，退回 created_at 作近似。 */
function chainSince(chain: Chain): string | undefined {
  return chain.created_at || undefined
}

/** 计算单条链路影响的去重用户 ID 集合。 */
function usersForChain(chainId: number, users: SubUser[]): Set<number> {
  const matched = new Set<number>()
  for (const user of users) {
    const chainIds = user.effective_chain_ids ?? user.chain_ids ?? []
    if (chainIds.includes(chainId)) {
      matched.add(user.id)
    }
  }
  return matched
}

/** 面板更新/重启瞬断窗口内把 critical 降级为 warning，避免误报大面积离线告警。 */
function effectiveSeverity(
  severity: BoardSeverity,
  panelTransition: boolean,
): { severity: BoardSeverity; downgraded: boolean } {
  if (panelTransition && severity === 'critical') {
    return { severity: 'warning', downgraded: true }
  }
  return { severity, downgraded: false }
}

/** 服务器 → 队列项；不命中异常时返回 null。 */
function buildServerItem(
  server: Server,
  chains: Chain[],
  users: SubUser[] | null,
  panelTransition: boolean,
): BoardItem | null {
  const baseSeverity = serverSeverity(server)
  if (!baseSeverity) return null
  const { severity, downgraded } = effectiveSeverity(baseSeverity, panelTransition)
  const since = serverSince(server)
  const href = `/network/servers?sel=${server.id}`
  const affectedChains = chains.filter((chain) =>
    chain.hops.some((hop) => hop.server_id === server.id),
  )
  let impact: string | undefined
  let impactUsers = 0
  if (users !== null) {
    const userSet = new Set<number>()
    for (const chain of affectedChains) {
      for (const uid of usersForChain(chain.id, users)) {
        userSet.add(uid)
      }
    }
    impactUsers = userSet.size
    impact =
      affectedChains.length > 0
        ? `${affectedChains.length} 条链路 · ${userSet.size} 位用户`
        : '0 条链路 · 0 位用户'
  }
  const baseReason = serverReasons(server).join('；')
  const reason = downgraded ? `${baseReason}（面板更新/重连期间暂缓判定）` : baseReason
  return {
    id: `server-${server.id}`,
    kind: 'server',
    severity,
    title: server.alias || `服务器 #${server.id}`,
    reason,
    ...(impact ? { impact, impactUsers } : {}),
    ...(since ? { since } : {}),
    href,
    actions: [{ label: '查看服务器', href, tone: 'primary' }],
  }
}

/** 链路 → 队列项；处理 failed / active_failed / exchange_failed / degraded / waiting_for_agent。 */
function buildChainItem(
  chain: Chain,
  users: SubUser[] | null,
  panelTransition: boolean,
): BoardItem | null {
  if (
    chain.status !== 'failed' &&
    chain.status !== 'active_failed' &&
    chain.status !== 'exchange_failed' &&
    chain.status !== 'degraded' &&
    chain.status !== 'waiting_for_agent'
  ) {
    return null
  }
  const isCritical =
    chain.status === 'failed' ||
    chain.status === 'active_failed' ||
    chain.status === 'exchange_failed'
  const { severity, downgraded } = effectiveSeverity(
    isCritical ? 'critical' : 'warning',
    panelTransition,
  )
  const since = chainSince(chain)
  const href = `/network/chains/${chain.id}`
  const actions: BoardItem['actions'] = [{ label: '查看链路', href, tone: 'primary' }]
  const entryServerId = chain.hops[0]?.server_id
  if (entryServerId !== undefined) {
    actions.push({ label: '打开入口服务器', href: `/network/servers?sel=${entryServerId}` })
  }
  let impact: string | undefined
  let impactUsers = 0
  if (users !== null) {
    const userSet = usersForChain(chain.id, users)
    impactUsers = userSet.size
    impact = `影响 ${userSet.size} 位用户 · ${chain.hops.length} 跳`
  }
  const failedHop = chain.hops.find((h) => h.status === 'failed')
  const baseReason =
    chain.status === 'exchange_failed'
      ? `转换失败：${chain.error || '服务器类型或可用端口变更后自动适配失败，请编辑调整或删除链路'}`
      : isCritical
        ? `链路异常：${chain.error || (failedHop ? `跳点 ${failedHop.server_alias} 部署失败` : '发布失败，请检查失败跳')}`
        : chain.status === 'waiting_for_agent'
          ? `等待 Agent：${chain.error || '目标服务器离线，新配置已在队列中等待下发'}`
          : `链路降级：${chain.error || '部分跳点 Agent 离线，已发布 revision 仍保持生效'}`
  const reason = downgraded ? `${baseReason}（面板更新/重连期间暂缓判定）` : baseReason

  return {
    id: `chain-${chain.id}`,
    kind: 'chain',
    severity,
    title: chain.name || `链路 #${chain.id}`,
    reason,
    lineIndex: chain.id % 9,
    ...(impact ? { impact, impactUsers } : {}),
    ...(since ? { since } : {}),
    href,
    actions,
  }
}

/** 取排序用时间戳；缺失或非法时间视为最旧，排在同级末尾。 */
function itemTimestamp(item: BoardItem): number {
  if (!item.since) return 0
  const timestamp = Date.parse(item.since)
  return Number.isNaN(timestamp) ? 0 : timestamp
}

/** 先按 severity，再按影响人数降序，再按发生时间倒序，最后按名称保证稳定排序。 */
function compareItems(left: BoardItem, right: BoardItem): number {
  const bySeverity = SEVERITY_RANK[left.severity] - SEVERITY_RANK[right.severity]
  if (bySeverity !== 0) return bySeverity
  const byImpact = (right.impactUsers ?? -1) - (left.impactUsers ?? -1)
  if (byImpact !== 0) return byImpact
  const byTime = itemTimestamp(right) - itemTimestamp(left)
  if (byTime !== 0) return byTime
  return left.title.localeCompare(right.title, 'zh-CN')
}

/** 从列表派生全部队列项（已排序、未截断）；面板更新/重连窗口内 critical 降级为 warning。 */
export function deriveBoardItems(
  servers: Server[],
  chains: Chain[],
  users: SubUser[] | null,
  panelTransition = false,
): BoardItem[] {
  const items: BoardItem[] = []
  for (const server of servers) {
    const item = buildServerItem(server, chains, users, panelTransition)
    if (item) items.push(item)
  }
  for (const chain of chains) {
    const item = buildChainItem(chain, users, panelTransition)
    if (item) items.push(item)
  }
  return items.sort(compareItems)
}

/**
 * 路由轮询策略：
 * - 控制台/网络/访问域每 30s 全量刷新 servers + chains + users；
 * - Settings/Logs//run/* 等无关页面每 60s 降频刷新 servers + chains（保留全局告警角标），仅跳过 users。
 */
export function boardQueueRoutePolicy(pathname: string): {
  fetchChains: boolean
  fetchUsers: boolean
  intervalMs: number
} {
  const relevant =
    pathname === '/' ||
    RELEVANT_ROUTE_PREFIXES.some(
      (prefix) => pathname === prefix || pathname.startsWith(`${prefix}/`),
    )
  return relevant
    ? { fetchChains: true, fetchUsers: true, intervalMs: POLL_INTERVAL_MS }
    : { fetchChains: true, fetchUsers: false, intervalMs: UNRELATED_POLL_INTERVAL_MS }
}

export interface BoardQueueOptions {
  /** 当前路由，用于判断是否需要完整队列数据。 */
  pathname?: string
  /** 最近一次面板状态快照与连接状态；更新/重启窗口内暂缓 critical 告警。 */
  panelState?: PanelLifecycleSnapshot | null
  panelConnection?: PanelConnectionStatus
  panelTransition?: boolean
}

export function useBoardQueue(options?: BoardQueueOptions): {
  items: BoardItem[]
  counts: { critical: number; warning: number }
  summary: BoardSummary
  loading: boolean
  error: string | null
  refresh: () => void
} {
  const pathname = options?.pathname ?? '/board'
  const panelState = options?.panelState ?? null
  const panelConnection = options?.panelConnection ?? 'live'
  const panelTransition =
    options?.panelTransition ??
    isPanelTransitionWindow({ snapshot: panelState, connection: panelConnection })
  const routePolicy = boardQueueRoutePolicy(pathname)

  const [servers, setServers] = useContentList<Server>([], (server) => server.id)
  const [chains, setChains] = useContentList<Chain>([], (chain) => chain.id)
  const [users, setUsers] = useContentState<SubUser[] | null>(null, (previous, next) => {
    if (next === null) return previous
    if (previous === null) return next
    return reconcileArray(previous, next, (user) => user.id)
  })
  const [loading, setLoading] = useState(true)
  const loadingRef = useRef(true)
  const [error, setError] = useContentState<string | null>(null)
  const [updatedAt, setUpdatedAt] = useContentState<string | null>(null)
  const updatedAtRef = useRef<string | null>(null)
  const panelTransitionRef = useRef(panelTransition)
  panelTransitionRef.current = panelTransition
  const request = useRef(0)

  const load = useCallback(
    async (silent = false, signal?: AbortSignal, force = false) => {
      const current = ++request.current
      const policy = boardQueueRoutePolicy(pathname)
      const fetchChains = policy.fetchChains
      const fetchUsers = policy.fetchUsers || force
      const options = {
        signal,
        display: silent ? ('silent' as const) : ('foreground' as const),
      }
      const [serverResult, chainResult, userResult] = await Promise.allSettled([
        api.servers(options),
        fetchChains ? api.chains(options) : Promise.resolve<Chain[] | null>(null),
        fetchUsers
          ? api.users({ signal, display: 'silent' })
          : Promise.resolve<SubUser[] | null>(null),
      ])
      if (signal?.aborted || current !== request.current) return true
      const failures: string[] = []
      let dataChanged = false
      if (serverResult.status === 'fulfilled') {
        dataChanged = setServers(serverResult.value) || dataChanged
      } else {
        failures.push(`服务器列表加载失败：${errorMessage(serverResult.reason)}`)
      }
      if (fetchChains) {
        if (chainResult.status === 'fulfilled' && chainResult.value !== null) {
          dataChanged = setChains(chainResult.value) || dataChanged
        } else if (chainResult.status === 'rejected') {
          failures.push(`链路列表加载失败：${errorMessage(chainResult.reason)}`)
        }
      }
      if (fetchUsers) {
        if (userResult.status === 'fulfilled' && userResult.value !== null) {
          dataChanged = setUsers(userResult.value) || dataChanged
        } else if (userResult.status === 'rejected') {
          failures.push(`用户列表加载失败：${errorMessage(userResult.reason)}`)
        }
      }
      if (
        serverResult.status === 'fulfilled' ||
        (fetchChains && chainResult.status === 'fulfilled')
      ) {
        if (dataChanged || updatedAtRef.current === null) {
          const timestamp = new Date().toISOString()
          updatedAtRef.current = timestamp
          setUpdatedAt(timestamp)
        }
      }
      setError(failures.length > 0 ? failures.join('；') : null)
      if (loadingRef.current) {
        loadingRef.current = false
        setLoading(false)
      }
      return failures.length === 0
    },
    [pathname, setServers, setChains, setUsers, setUpdatedAt, setError],
  )

  usePolling(load, request, routePolicy.intervalMs, {
    enabled: !panelTransition,
    topics: routePolicy.fetchUsers ? ['servers', 'chains', 'users'] : ['servers', 'chains'],
  })

  const allItems = useMemo(
    () => deriveBoardItems(servers, chains, users, panelTransition),
    [servers, chains, users, panelTransition],
  )
  const counts = useMemo(() => {
    let critical = 0
    let warning = 0
    for (const item of allItems) {
      if (item.severity === 'critical') critical += 1
      else warning += 1
    }
    return { critical, warning }
  }, [allItems])

  const summary = useMemo<BoardSummary>(() => {
    let serversOnline = 0
    let serversDrift = 0
    for (const server of servers) {
      if (server.connection_state === 'online') serversOnline += 1
      if (server.config_drift) serversDrift += 1
    }
    let chainsHealthy = 0
    for (const chain of chains) {
      if (chain.status === 'active' || chain.status === 'active_unconfirmed') chainsHealthy += 1
    }
    const userList = users ?? []
    let usersOnline = 0
    for (const u of userList) {
      if (isUserOnline(u)) usersOnline += 1
    }
    return {
      serversTotal: servers.length,
      serversOnline,
      serversDrift,
      chainsTotal: chains.length,
      chainsHealthy,
      usersTotal: userList.length,
      usersOnline,
      updatedAt,
    }
  }, [servers, chains, users, updatedAt])

  const items = useMemo(() => allItems.slice(0, MAX_ITEMS), [allItems])

  const refresh = useCallback(() => {
    if (panelTransitionRef.current) return
    void load(false, undefined, true)
  }, [load])

  return { items, counts, summary, loading, error, refresh }
}
