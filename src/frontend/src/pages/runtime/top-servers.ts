import { isServerOnline } from '@/lib/server-state'
import type { Server, ServerConnectionState, TrafficStatTopItem } from '@/lib/types'
import {
  finiteNonNegative,
  formatSharePercent,
  safeRatio,
  sanitizeConnectionsByServer,
} from './cluster-load'

/**
 * Top 服务器图形化展示的纯计算层（监控页「Top 服务器」模块）。
 *
 * 输入为 /api/stats/traffic/overview 的 top_servers（本月实体维度 Top 10）与
 * /api/server/list 的节点信息（在线状态、实时速率）及在线连接快照。
 * 占比分母固定为「榜单内服务器流量合计」：Top 10 在绝大多数机群即全量实体流量；
 * 节点超过 10 台时榜单合计小于全网实体总量，界面文案与 tooltip 会明确说明口径。
 */

/** 环形分布图单独展示的榜首服务器数量，其余合并为「其余 N 台」。 */
export const TOP_SERVER_SLICE_LIMIT = 5

export interface TopServerRow {
  serverId: number
  rank: number
  label: string
  up: number
  down: number
  total: number
  /** 占榜单内服务器流量合计，0–1。 */
  share: number
  /** 上传/下载分别占该节点流量的比例，0–1（用于堆叠条内部分段）。 */
  upShare: number
  downShare: number
  /** 相对榜首流量的条形长度，0–1。 */
  barRatio: number
  /** 环形图色槽 0–4（Top 5），其余为 -1。 */
  colorSlot: number
  /** 单节点在线 IP（节点内按 用户+IP 去重）；无数据为 null。 */
  connections: number | null
  /** 单节点在线设备（节点内按 用户+设备 去重）；无数据为 null。 */
  devices: number | null
  online: boolean | null
  connectionState: ServerConnectionState | null
  rateBps: number | null
}

export interface TopServerDonutSegment {
  key: string
  label: string
  value: number
  share: number
  /** 环形图色槽 0–4（Top 5）或 5（其余 N 台）。 */
  colorSlot: number
  serverIds: number[]
  rank: number | null
}

export interface TopServersView {
  rows: TopServerRow[]
  total: number
  maxTotal: number
  donutSegments: TopServerDonutSegment[]
  topShare: number
  top3Share: number
  hasData: boolean
  count: number
  /** 后端 online_has_sample：false 表示暂无可信在线样本（在线列显示暂无样本）；null=旧后端缺字段。 */
  onlineSample: boolean | null
}

function rowRateBps(server: Server | undefined): number | null {
  const rx = server?.metrics?.network_rx_bps
  const tx = server?.metrics?.network_tx_bps
  const hasRx = typeof rx === 'number' && Number.isFinite(rx)
  const hasTx = typeof tx === 'number' && Number.isFinite(tx)
  if (!hasRx && !hasTx) return null
  return finiteNonNegative(rx) + finiteNonNegative(tx)
}

function toConnectionsMap(
  source: Map<number, number> | Record<string, number> | null | undefined,
): Map<number, number> | null {
  if (source === null || source === undefined) return null
  if (source instanceof Map) return source
  return sanitizeConnectionsByServer(source)
}

/**
 * buildTopServersView 生成 Top 服务器列表与占比环图数据：
 * - 仅保留流量合计 > 0 的条目，按合计降序、server_id 升序稳定排序；
 * - 空列表 / 全零流量返回 hasData=false 的空视图（不产生 NaN）；
 * - 单台服务器时占比 100%、环图单段；超过 5 台时第 6 台起合并为「其余 N 台」。
 */
export function buildTopServersView(
  items: TrafficStatTopItem[] | null | undefined,
  servers: Server[] | null | undefined,
  connectionsByServer?: Map<number, number> | Record<string, number> | null,
  devicesByServer?: Map<number, number> | Record<string, number> | null,
  onlineHasSample?: boolean | null,
): TopServersView {
  const empty: TopServersView = {
    rows: [],
    total: 0,
    maxTotal: 0,
    donutSegments: [],
    topShare: 0,
    top3Share: 0,
    hasData: false,
    count: 0,
    onlineSample: null,
  }
  const serverList = Array.isArray(servers) ? servers : []
  const serversById = new Map<number, Server>()
  for (const server of serverList) {
    if (
      server &&
      typeof server === 'object' &&
      typeof server.id === 'number' &&
      Number.isFinite(server.id) &&
      server.id > 0 &&
      !serversById.has(server.id)
    ) {
      serversById.set(server.id, server)
    }
  }
  const onlineSample = typeof onlineHasSample === 'boolean' ? onlineHasSample : null
  const onlineDataAllowed = onlineSample !== false
  const connections = onlineDataAllowed ? toConnectionsMap(connectionsByServer) : null
  const hasConnectionData = connections !== null
  const devices = onlineDataAllowed ? toConnectionsMap(devicesByServer) : null
  const hasDeviceData = devices !== null

  const sanitized = (Array.isArray(items) ? items : [])
    .map((item, index) => {
      const serverId =
        typeof item?.server_id === 'number' && Number.isFinite(item.server_id)
          ? Math.trunc(item.server_id)
          : 0
      const up = finiteNonNegative(item?.up)
      const down = finiteNonNegative(item?.down)
      const server = serversById.get(serverId)
      const rawLabel = typeof item?.label === 'string' ? item.label.trim() : ''
      const serverLabel = typeof server?.alias === 'string' ? server.alias.trim() : ''
      return {
        serverId,
        index,
        label: rawLabel || serverLabel || `服务器 #${serverId}`,
        up,
        down,
        total: up + down,
        server,
      }
    })
    .filter((item) => item.serverId > 0 && item.total > 0)
    .sort((left, right) => {
      if (right.total !== left.total) return right.total - left.total
      if (left.serverId !== right.serverId) return left.serverId - right.serverId
      return left.index - right.index
    })

  const total = sanitized.reduce((sum, item) => sum + item.total, 0)
  if (sanitized.length === 0 || total <= 0) return empty

  const maxTotal = sanitized.reduce((max, item) => Math.max(max, item.total), 0)
  const rows: TopServerRow[] = sanitized.map((item, index) => {
    const connectionValue = connections?.get(item.serverId) ?? 0
    const deviceValue = devices?.get(item.serverId) ?? 0
    return {
      serverId: item.serverId,
      rank: index + 1,
      label: item.label,
      up: item.up,
      down: item.down,
      total: item.total,
      share: safeRatio(item.total, total),
      upShare: safeRatio(item.up, item.total),
      downShare: safeRatio(item.down, item.total),
      barRatio: safeRatio(item.total, maxTotal),
      colorSlot: index < TOP_SERVER_SLICE_LIMIT ? index : -1,
      connections: hasConnectionData ? connectionValue : null,
      devices: hasDeviceData ? deviceValue : null,
      online: item.server ? isServerOnline(item.server) : null,
      connectionState: item.server?.connection_state ?? null,
      rateBps: rowRateBps(item.server),
    }
  })

  const topRows = rows.slice(0, TOP_SERVER_SLICE_LIMIT)
  const donutSegments: TopServerDonutSegment[] = topRows.map((row) => ({
    key: String(row.serverId),
    label: row.label,
    value: row.total,
    share: row.share,
    colorSlot: row.colorSlot,
    serverIds: [row.serverId],
    rank: row.rank,
  }))
  const restRows = rows.slice(TOP_SERVER_SLICE_LIMIT)
  if (restRows.length > 0) {
    const restValue = restRows.reduce((sum, row) => sum + row.total, 0)
    donutSegments.push({
      key: 'rest',
      label: `其余 ${restRows.length} 台`,
      value: restValue,
      share: safeRatio(restValue, total),
      colorSlot: TOP_SERVER_SLICE_LIMIT,
      serverIds: restRows.map((row) => row.serverId),
      rank: null,
    })
  }

  const topShare = rows[0]?.share ?? 0
  const top3Share = rows.slice(0, 3).reduce((sum, row) => sum + row.share, 0)

  return {
    rows,
    total,
    maxTotal,
    donutSegments,
    topShare,
    top3Share,
    hasData: true,
    count: rows.length,
    onlineSample,
  }
}

/** formatServerShare 是 Top 服务器占比的展示格式化（委托统一的一位小数百分比）。 */
export function formatServerShare(share: number): string {
  return formatSharePercent(share)
}
