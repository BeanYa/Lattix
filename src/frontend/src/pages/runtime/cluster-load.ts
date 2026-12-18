import { humanizeBytes } from '@/lib/format'
import { isServerOnline, serverConnectionLabel } from '@/lib/server-state'
import type {
  Server,
  ServerConnectionState,
  TrafficStatGranularity,
  TrafficStatPoint,
  TrafficStatsOverview,
} from '@/lib/types'

/**
 * 集群连接负载（监控页「集群连接负载」模块）的纯计算层。
 *
 * 数据来源全部是已有接口（不新增轮询）：
 * - /api/stats/traffic/overview：流量额度、Top 服务器、被控在线/总数，以及后端
 *   从遥测在线快照派生的只读字段 online_connections / online_connections_by_server；
 * - /api/stats/traffic/series：全网流量时序（按当前趋势粒度折算实时带宽与近窗峰值）；
 * - /api/server/list：逐节点周期流量、配额、实时网卡速率、在线状态。
 *
 * 综合负载指数取若干「可用维度」中的最高压力值（木桶短板口径，避免均衡维度稀释瓶颈）：
 * - 配额使用率：已用流量 / 已设上限服务器的流量上限合计（0–100%）；
 * - 流量倾斜度：各节点周期/本月流量相对均衡分布（1/n）的归一化偏离（0–100）；
 * - 连接倾斜度：各节点在线连接数相对均衡分布的归一化偏离（0–100）。
 * 缺失维度不参与；任一节点流量或连接占比超过 60% 时识别为热点，状态至少为「偏高」。
 * 所有输入都会做非负/有限值清洗，任何边界都不会产生 NaN / Infinity。
 */

/** 后端 overview 扩展的在线连接只读字段（旧后端可缺省，前端按缺失优雅降级）。 */
export interface ClusterLoadOverview extends TrafficStatsOverview {
  online_connections?: number | null
  online_connections_by_server?: Record<string, number> | null
  online_devices?: number | null
  online_devices_by_server?: Record<string, number> | null
  online_has_sample?: boolean
}

export type ClusterLoadLevel = 'idle' | 'normal' | 'elevated' | 'overloaded'

export type ClusterLoadTone = 'ok' | 'warn' | 'danger' | 'muted'

export const CLUSTER_LEVEL_LABEL: Record<ClusterLoadLevel, string> = {
  idle: '空闲',
  normal: '正常',
  elevated: '偏高',
  overloaded: '过载',
}

export const CLUSTER_LEVEL_DESCRIPTION: Record<ClusterLoadLevel, string> = {
  idle: '集群流量与连接压力较低，节点分布均衡。',
  normal: '集群运行在常规水位，暂无明显瓶颈。',
  elevated: '部分维度接近上限或存在热点倾斜，建议关注高负载节点。',
  overloaded: '配额、流量或连接高度集中，建议尽快分流或扩容。',
}

/** 热点判定阈值：单节点承载超过 60% 的集群流量或连接。 */
export const CLUSTER_HOTSPOT_THRESHOLD = 0.6

/** 综合负载状态阈值（含下界）：空闲 < 25 ≤ 正常 < 55 ≤ 偏高 < 80 ≤ 过载。 */
export const CLUSTER_LEVEL_THRESHOLDS = { normal: 25, elevated: 55, overloaded: 80 } as const

export type ClusterLoadBasis = 'cycle' | 'month' | 'none'
export type ClusterLoadHotspotKind = 'traffic' | 'connections' | 'both'

export interface ClusterLoadComponent {
  key: 'quota' | 'trafficSkew' | 'connectionSkew'
  label: string
  available: boolean
  /** 组件自身 0–100 读数（不可用时为 0）。 */
  value: number
  /** 是否为当前综合指数的最高压力维度（木桶短板）。 */
  dominant: boolean
  detail: string
  tone: ClusterLoadTone
}

export interface ClusterLoadNode {
  serverId: number
  label: string
  online: boolean | null
  connectionState: ServerConnectionState | null
  /** 在线 IP 数（节点内按 用户+IP 去重；无数据时按 0 展示，并以 hasConnectionData 区分）。 */
  connections: number
  /** 节点在线 IP 数 / 全部节点 IP 数之和，0–1。 */
  connectionShare: number
  /** 在线设备数（节点内按 用户+设备 去重；无数据时按 0 展示）。 */
  devices: number
  /** 节点在线设备数 / 全部节点设备数之和，0–1。 */
  deviceShare: number
  /** 节点周期/本月流量（trafficBasis 决定口径），字节。 */
  trafficBytes: number
  /** 节点流量 / 集群节点流量合计，0–1。 */
  trafficShare: number
  /** 节点当前实时速率（rx + tx，bytes/s）；无遥测指标时为 null。 */
  rateBps: number | null
  quotaBytes: number | null
  /** 节点自身配额使用率（原始百分比，可超过 100）；无限额时为 null。 */
  quotaPercent: number | null
  hotspot: ClusterLoadHotspotKind | null
}

export interface ClusterLoadHotspot {
  serverId: number
  label: string
  trafficShare: number
  connectionShare: number
  connections: number
  trafficBytes: number
  kind: ClusterLoadHotspotKind
}

export interface ClusterLoadView {
  score: number
  level: ClusterLoadLevel
  levelLabel: string
  hasData: boolean
  components: Record<'quota' | 'trafficSkew' | 'connectionSkew', ClusterLoadComponent>
  nodes: ClusterLoadNode[]
  hotspots: ClusterLoadHotspot[]
  hasConnectionData: boolean
  hasDeviceData: boolean
  /** 后端 online_has_sample：true=有新鲜样本（真实 0 也显示 0）；false=无新鲜样本（—）；null=旧后端未提供。 */
  onlineSample: boolean | null
  trafficBasis: ClusterLoadBasis
  totals: {
    connections: number
    nodeConnections: number
    devices: number
    nodeDevices: number
    meanDevices: number
    peakDevices: number
    activeNodes: number
    nodesTotal: number
    meanConnections: number
    peakConnections: number
    peakConnectionNode: { serverId: number; label: string } | null
    peakConnectionShare: number
    trafficBytes: number
    meanTrafficBytes: number
    peakTrafficNode: {
      serverId: number
      label: string
      trafficBytes: number
      share: number
    } | null
    peakTrafficShare: number
    quotaUsedPercent: number | null
    quotaTotalBytes: number
    quotaUsedBytes: number
    bandwidthBps: number
    bandwidthPeakBps: number
    latestSampleTs: number | null
  }
}

export interface ClusterBandwidth {
  currentBps: number
  peakBps: number
  latestTs: number | null
  latestUp: number
  latestDown: number
  sampleCount: number
  bucketSeconds: number
}

export interface ClusterLoadInput {
  overview: ClusterLoadOverview | null
  points?: TrafficStatPoint[] | null
  granularity?: TrafficStatGranularity
  servers?: Server[] | null
}

/** 各趋势粒度单桶时长（秒）；month 按 30 天折算平均速率（仅用于带宽量级参考）。 */
export const TRAFFIC_BUCKET_SECONDS: Record<TrafficStatGranularity, number> = {
  '5m': 300,
  '15m': 900,
  '1h': 3_600,
  day: 86_400,
  month: 30 * 86_400,
}

/** finiteNonNegative 把任意输入清洗为有限非负数（非法/负数/NaN/Infinity → 0）。 */
export function finiteNonNegative(value: unknown): number {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? value : 0
}

export function clampPercent(value: number): number {
  if (!Number.isFinite(value)) return 0
  return Math.min(100, Math.max(0, value))
}

export function safeRatio(numerator: number, denominator: number): number {
  if (!Number.isFinite(numerator) || !Number.isFinite(denominator) || denominator <= 0) return 0
  const ratio = numerator / denominator
  return Number.isFinite(ratio) ? ratio : 0
}

export function round1(value: number): number {
  if (!Number.isFinite(value)) return 0
  return Math.round(value * 10) / 10
}

/** formatSharePercent 把 0–1 的占比格式化为一位小数百分比（非法/负值按 0.0%）。 */
export function formatSharePercent(share: number, digits = 1): string {
  const safe = Number.isFinite(share) ? Math.min(1, Math.max(0, share)) : 0
  return `${(safe * 100).toFixed(digits)}%`
}

/** levelForScore 按综合负载指数分级（入参为 0–100）。 */
export function levelForScore(score: number): ClusterLoadLevel {
  const safe = clampPercent(score)
  if (safe >= CLUSTER_LEVEL_THRESHOLDS.overloaded) return 'overloaded'
  if (safe >= CLUSTER_LEVEL_THRESHOLDS.elevated) return 'elevated'
  if (safe >= CLUSTER_LEVEL_THRESHOLDS.normal) return 'normal'
  return 'idle'
}

/**
 * normalizedSkew 把最大节点占比映射为 0–1 的倾斜度：
 * 完全均衡（maxShare = 1/n）→ 0；单节点独占（maxShare = 1）→ 1。
 * 单节点集群无从比较均衡性，固定为 0；非法输入返回 0。
 */
export function normalizedSkew(maxShare: number, nodeCount: number): number {
  if (!Number.isFinite(maxShare) || !Number.isFinite(nodeCount) || nodeCount <= 1) return 0
  const uniform = 1 / nodeCount
  const spread = 1 - uniform
  if (spread <= 0) return 0
  const raw = (Math.min(1, Math.max(0, maxShare)) - uniform) / spread
  return Number.isFinite(raw) ? Math.min(1, Math.max(0, raw)) : 0
}

/**
 * sanitizeConnectionsByServer 解析后端 online_connections_by_server：
 * 键必须是正整数服务器 id，值清洗为非负整数；非法条目忽略。
 */
export function sanitizeConnectionsByServer(
  record: Record<string, number> | null | undefined,
): Map<number, number> {
  const result = new Map<number, number>()
  if (!record || typeof record !== 'object' || Array.isArray(record)) return result
  for (const [key, value] of Object.entries(record)) {
    const id = Number(key)
    if (!Number.isInteger(id) || id <= 0) continue
    if (typeof value !== 'number' || !Number.isFinite(value) || value < 0) continue
    result.set(id, Math.round(value))
  }
  return result
}

/** bandwidthFromSeries 把流量时序桶（字节）折算为桶平均速率（bytes/s）与最新/峰值。 */
export function bandwidthFromSeries(
  points: TrafficStatPoint[] | null | undefined,
  granularity: TrafficStatGranularity = '1h',
): ClusterBandwidth {
  const bucketSeconds = TRAFFIC_BUCKET_SECONDS[granularity] ?? TRAFFIC_BUCKET_SECONDS['1h']
  const empty: ClusterBandwidth = {
    currentBps: 0,
    peakBps: 0,
    latestTs: null,
    latestUp: 0,
    latestDown: 0,
    sampleCount: 0,
    bucketSeconds,
  }
  if (!Array.isArray(points) || points.length === 0) return empty
  let peakBps = 0
  let latest: { ts: number | null; bps: number; up: number; down: number } | null = null
  let sampleCount = 0
  for (const point of points) {
    if (!point || typeof point !== 'object') continue
    const up = finiteNonNegative(point.up)
    const down = finiteNonNegative(point.down)
    const bps = safeRatio(up + down, bucketSeconds)
    sampleCount += 1
    if (bps > peakBps) peakBps = bps
    const ts =
      typeof point.ts === 'number' && Number.isFinite(point.ts) && point.ts > 0 ? point.ts : null
    if (
      latest === null ||
      (ts !== null && (latest.ts === null || ts > latest.ts)) ||
      (ts === null && latest.ts === null)
    ) {
      latest = { ts, bps, up, down }
    }
  }
  if (latest === null) return { ...empty, sampleCount }
  return {
    currentBps: latest.bps,
    peakBps,
    latestTs: latest.ts,
    latestUp: latest.up,
    latestDown: latest.down,
    sampleCount,
    bucketSeconds,
  }
}

interface NodeAccumulator {
  serverId: number
  label: string
  online: boolean | null
  connectionState: ServerConnectionState | null
  connections: number
  devices: number
  trafficBytes: number
  rateBps: number | null
  quotaBytes: number | null
  quotaPercent: number | null
}

function serverRateBps(server: Server): number | null {
  const rx = server.metrics?.network_rx_bps
  const tx = server.metrics?.network_tx_bps
  const hasRx = typeof rx === 'number' && Number.isFinite(rx)
  const hasTx = typeof tx === 'number' && Number.isFinite(tx)
  if (!hasRx && !hasTx) return null
  return finiteNonNegative(rx) + finiteNonNegative(tx)
}

function serverQuotaBytes(server: Server): number | null {
  const quota = server.traffic_plan?.quota_bytes
  return typeof quota === 'number' && Number.isFinite(quota) && quota > 0 ? quota : null
}

function componentTone(value: number, warn: number, danger: number): ClusterLoadTone {
  if (!Number.isFinite(value)) return 'muted'
  if (value >= danger) return 'danger'
  if (value >= warn) return 'warn'
  return 'ok'
}

function shareTone(share: number): ClusterLoadTone {
  if (!Number.isFinite(share)) return 'muted'
  if (share >= 0.8) return 'danger'
  if (share > CLUSTER_HOTSPOT_THRESHOLD) return 'warn'
  return 'ok'
}

function hotspotKind(
  trafficShare: number,
  connectionShare: number,
  eligible: boolean,
): ClusterLoadHotspotKind | null {
  if (!eligible) return null
  const trafficHot = trafficShare > CLUSTER_HOTSPOT_THRESHOLD
  const connectionHot = connectionShare > CLUSTER_HOTSPOT_THRESHOLD
  if (trafficHot && connectionHot) return 'both'
  if (trafficHot) return 'traffic'
  if (connectionHot) return 'connections'
  return null
}

/**
 * buildClusterLoad 由已有流量/连接/服务器数据计算集群连接负载视图。
 * 任何字段缺失、为 null、NaN、Infinity 或负值时都安全降级为 0 / 不可用维度，
 * 不会抛出异常，也不会产生 NaN / Infinity。
 */
export function buildClusterLoad(input: ClusterLoadInput): ClusterLoadView {
  const overview = input?.overview ?? null
  const serversInput = Array.isArray(input?.servers) ? input.servers : []
  const points = Array.isArray(input?.points) ? input.points : []
  const granularity = input?.granularity ?? '1h'

  const bandwidth = bandwidthFromSeries(points, granularity)

  const topItems = (Array.isArray(overview?.top_servers) ? overview.top_servers : [])
    .map((item) => {
      const serverId =
        typeof item?.server_id === 'number' && Number.isFinite(item.server_id)
          ? Math.trunc(item.server_id)
          : 0
      const up = finiteNonNegative(item?.up)
      const down = finiteNonNegative(item?.down)
      return {
        serverId,
        label: typeof item?.label === 'string' ? item.label.trim() : '',
        up,
        down,
        total: up + down,
      }
    })
    .filter((item) => item.serverId > 0)
  const topById = new Map(topItems.map((item) => [item.serverId, item]))

  const servers = serversInput.filter(
    (server): server is Server =>
      Boolean(server) &&
      typeof server === 'object' &&
      typeof server.id === 'number' &&
      Number.isFinite(server.id) &&
      server.id > 0,
  )
  const serversById = new Map<number, Server>()
  for (const server of servers) {
    if (!serversById.has(server.id)) serversById.set(server.id, server)
  }

  const onlineSample =
    typeof overview?.online_has_sample === 'boolean' ? overview.online_has_sample : null
  // 显式 online_has_sample=false 表示尚无新鲜样本：即使后端附空 map/0 总数，
  // 也绝不当成真实 0（显示 —/暂无样本）；旧后端缺字段时沿用 map/总数字段探测。
  const onlineDataAllowed = onlineSample !== false
  const connectionMapPresent =
    Boolean(overview?.online_connections_by_server) &&
    typeof overview?.online_connections_by_server === 'object' &&
    !Array.isArray(overview?.online_connections_by_server)
  const hasOverviewTotal =
    typeof overview?.online_connections === 'number' &&
    Number.isFinite(overview.online_connections) &&
    overview.online_connections >= 0
  const hasConnectionData = onlineDataAllowed && (connectionMapPresent || hasOverviewTotal)
  const connectionsByServer = onlineDataAllowed
    ? sanitizeConnectionsByServer(overview?.online_connections_by_server)
    : new Map<number, number>()
  const deviceMapPresent =
    Boolean(overview?.online_devices_by_server) &&
    typeof overview?.online_devices_by_server === 'object' &&
    !Array.isArray(overview?.online_devices_by_server)
  const hasOverviewDeviceTotal =
    typeof overview?.online_devices === 'number' &&
    Number.isFinite(overview.online_devices) &&
    overview.online_devices >= 0
  const hasDeviceData = onlineDataAllowed && (deviceMapPresent || hasOverviewDeviceTotal)
  const devicesByServer = onlineDataAllowed
    ? sanitizeConnectionsByServer(overview?.online_devices_by_server)
    : new Map<number, number>()

  const cycleTotal = servers.reduce(
    (sum, server) => sum + finiteNonNegative(server.traffic_plan?.used_bytes),
    0,
  )
  const topTotal = topItems.reduce((sum, item) => sum + item.total, 0)
  const trafficBasis: ClusterLoadBasis =
    servers.length > 0 && cycleTotal > 0 ? 'cycle' : topTotal > 0 ? 'month' : 'none'

  const nodes = new Map<number, NodeAccumulator>()
  const ensureNode = (serverId: number, fallbackLabel: string): NodeAccumulator => {
    let node = nodes.get(serverId)
    if (!node) {
      node = {
        serverId,
        label: topById.get(serverId)?.label || fallbackLabel,
        online: null,
        connectionState: null,
        connections: connectionsByServer.get(serverId) ?? 0,
        devices: devicesByServer.get(serverId) ?? 0,
        trafficBytes: 0,
        rateBps: null,
        quotaBytes: null,
        quotaPercent: null,
      }
      nodes.set(serverId, node)
    }
    return node
  }

  if (servers.length > 0) {
    for (const server of servers) {
      const node = ensureNode(server.id, `服务器 #${server.id}`)
      const label = typeof server.alias === 'string' ? server.alias.trim() : ''
      const topLabel = topById.get(server.id)?.label
      if (label) node.label = label
      else if (topLabel) node.label = topLabel
      node.online = isServerOnline(server)
      node.connectionState = server.connection_state ?? null
      node.rateBps = serverRateBps(server)
      node.quotaBytes = serverQuotaBytes(server)
      const used = finiteNonNegative(server.traffic_plan?.used_bytes)
      if (trafficBasis === 'cycle') {
        node.trafficBytes = used
      } else if (trafficBasis === 'month') {
        node.trafficBytes = topById.get(server.id)?.total ?? 0
      }
      if (node.quotaBytes !== null) {
        const percent = safeRatio(used, node.quotaBytes) * 100
        node.quotaPercent = Number.isFinite(percent) ? percent : null
      }
    }
  }

  // 流量口径回退为「本月实体流量」时（服务器列表缺失或周期用量均为 0），
  // 由 Top 榜补齐节点（带节点名与流量），保证节点分布仍有可解释的数据源。
  if (trafficBasis === 'month' || servers.length === 0) {
    for (const item of topItems) {
      if (!item.total) continue
      const node = ensureNode(item.serverId, `服务器 #${item.serverId}`)
      if (item.label) node.label = item.label
      if (node.trafficBytes === 0) node.trafficBytes = item.total
    }
  }
  // 仅在连接快照中出现的节点也纳入分布，避免热点节点因缺少服务器行而消失。
  for (const [serverId, connections] of connectionsByServer) {
    if (!nodes.has(serverId)) {
      const node = ensureNode(serverId, `服务器 #${serverId}`)
      node.connections = connections
    }
  }
  for (const [serverId, devices] of devicesByServer) {
    if (!nodes.has(serverId)) {
      const node = ensureNode(serverId, `服务器 #${serverId}`)
      node.devices = devices
    }
  }

  let trafficTotal = 0
  let nodeConnections = 0
  let nodeDevices = 0
  let peakTrafficBytes = 0
  let peakTrafficNodeId: number | null = null
  let peakConnections = 0
  let peakConnectionNodeId: number | null = null
  for (const node of nodes.values()) {
    trafficTotal += node.trafficBytes
    nodeConnections += node.connections
    nodeDevices += node.devices
    if (node.trafficBytes > peakTrafficBytes) {
      peakTrafficBytes = node.trafficBytes
      peakTrafficNodeId = node.serverId
    }
    if (node.connections > peakConnections) {
      peakConnections = node.connections
      peakConnectionNodeId = node.serverId
    }
  }
  trafficTotal = finiteNonNegative(trafficTotal)
  nodeConnections = finiteNonNegative(nodeConnections)
  nodeDevices = finiteNonNegative(nodeDevices)

  const nodeCount = nodes.size
  const peakTrafficShare = Math.max(
    0,
    ...Array.from(nodes.values(), (node) => safeRatio(node.trafficBytes, trafficTotal)),
  )
  const peakConnectionShare = Math.max(
    0,
    ...Array.from(nodes.values(), (node) => safeRatio(node.connections, nodeConnections)),
  )
  const eligibleForHotspot = nodeCount >= 2

  const viewNodes: ClusterLoadNode[] = Array.from(nodes.values())
    .map((node) => {
      const trafficShare = safeRatio(node.trafficBytes, trafficTotal)
      const connectionShare = hasConnectionData ? safeRatio(node.connections, nodeConnections) : 0
      const deviceShare = hasDeviceData ? safeRatio(node.devices, nodeDevices) : 0
      return {
        serverId: node.serverId,
        label: node.label,
        online: node.online,
        connectionState: node.connectionState,
        connections: hasConnectionData ? node.connections : 0,
        connectionShare,
        devices: hasDeviceData ? node.devices : 0,
        deviceShare,
        trafficBytes: node.trafficBytes,
        trafficShare,
        rateBps: node.rateBps,
        quotaBytes: node.quotaBytes,
        quotaPercent: node.quotaPercent,
        hotspot: hotspotKind(trafficShare, connectionShare, eligibleForHotspot),
      }
    })
    .sort((left, right) => {
      const leftWeight = Math.max(left.connectionShare, left.trafficShare)
      const rightWeight = Math.max(right.connectionShare, right.trafficShare)
      if (rightWeight !== leftWeight) return rightWeight - leftWeight
      if (right.connections !== left.connections) return right.connections - left.connections
      if (right.trafficBytes !== left.trafficBytes) return right.trafficBytes - left.trafficBytes
      const leftOnline = left.online === true ? 1 : 0
      const rightOnline = right.online === true ? 1 : 0
      if (rightOnline !== leftOnline) return rightOnline - leftOnline
      return left.serverId - right.serverId
    })

  const hotspots: ClusterLoadHotspot[] = viewNodes.flatMap((node) =>
    node.hotspot
      ? [
          {
            serverId: node.serverId,
            label: node.label,
            trafficShare: node.trafficShare,
            connectionShare: node.connectionShare,
            connections: node.connections,
            trafficBytes: node.trafficBytes,
            kind: node.hotspot,
          },
        ]
      : [],
  )
  hotspots.sort(
    (left, right) =>
      Math.max(right.trafficShare, right.connectionShare) -
      Math.max(left.trafficShare, left.connectionShare),
  )

  const quotaTotalBytes = finiteNonNegative(overview?.traffic_quota?.total_available_bytes)
  const quotaUsedBytes = finiteNonNegative(overview?.traffic_quota?.used_bytes)
  const quotaPercentRaw =
    quotaTotalBytes > 0 ? safeRatio(quotaUsedBytes, quotaTotalBytes) * 100 : null
  const quotaAvailable = quotaPercentRaw !== null && Number.isFinite(quotaPercentRaw)

  const trafficSkewAvailable = trafficTotal > 0 && nodeCount >= 2
  const trafficSkewValue = trafficSkewAvailable
    ? normalizedSkew(peakTrafficShare, nodeCount) * 100
    : 0
  const connectionSkewAvailable = hasConnectionData && nodeConnections > 0 && nodeCount >= 2
  const connectionSkewValue = connectionSkewAvailable
    ? normalizedSkew(peakConnectionShare, nodeCount) * 100
    : 0

  const quotaComponent: ClusterLoadComponent = {
    key: 'quota',
    label: '配额使用率',
    available: quotaAvailable,
    value: quotaPercentRaw !== null ? clampPercent(quotaPercentRaw) : 0,
    dominant: false,
    detail:
      quotaPercentRaw !== null
        ? `已用 ${humanizeBytes(quotaUsedBytes)} / ${humanizeBytes(quotaTotalBytes)}`
        : '未设置流量配额',
    tone: quotaPercentRaw !== null ? componentTone(quotaPercentRaw, 70, 90) : 'muted',
  }
  const trafficSkewComponent: ClusterLoadComponent = {
    key: 'trafficSkew',
    label: '流量倾斜度',
    available: trafficSkewAvailable,
    value: trafficSkewValue,
    dominant: false,
    detail: trafficSkewAvailable
      ? `峰值节点 ${formatSharePercent(peakTrafficShare)} · ${nodeCount} 节点`
      : nodeCount < 2
        ? '需至少 2 个节点'
        : '暂无节点流量',
    tone: trafficSkewAvailable ? shareTone(peakTrafficShare) : 'muted',
  }
  const connectionSkewComponent: ClusterLoadComponent = {
    key: 'connectionSkew',
    label: '在线 IP 倾斜度',
    available: connectionSkewAvailable,
    value: connectionSkewValue,
    dominant: false,
    detail: connectionSkewAvailable
      ? `峰值节点 ${formatSharePercent(peakConnectionShare)} · 节点内 IP 合计 ${nodeConnections}`
      : !hasConnectionData
        ? onlineSample === false
          ? '暂无在线 IP 样本'
          : '暂无在线 IP 数据'
        : nodeCount < 2
          ? '需至少 2 个节点'
          : '当前无在线 IP',
    tone: connectionSkewAvailable ? shareTone(peakConnectionShare) : 'muted',
  }

  const components = {
    quota: quotaComponent,
    trafficSkew: trafficSkewComponent,
    connectionSkew: connectionSkewComponent,
  }
  const availableComponents = [
    quotaComponent,
    trafficSkewComponent,
    connectionSkewComponent,
  ].filter((component) => component.available)
  // 木桶短板口径：综合指数取可用维度中的最高压力值；并列最高均标记为主导维度。
  let rawMax = 0
  for (const component of availableComponents) {
    const value = clampPercent(component.value)
    if (value > rawMax) rawMax = value
  }
  for (const component of availableComponents) {
    if (clampPercent(component.value) === rawMax) component.dominant = true
  }
  const score = round1(clampPercent(rawMax))

  let level = levelForScore(score)
  if (hotspots.length > 0 && level !== 'overloaded' && level !== 'elevated') {
    level = 'elevated'
  }

  const activeNodesRaw = finiteNonNegative(overview?.agents_online)
  const onlineFromNodes = viewNodes.filter((node) => node.online === true).length
  const nodesTotal = Math.max(
    Math.round(finiteNonNegative(overview?.agents_total)),
    nodeCount,
    Math.round(activeNodesRaw),
    onlineFromNodes,
  )
  const activeNodes = Math.min(
    nodesTotal,
    Math.max(0, Math.round(activeNodesRaw > 0 ? activeNodesRaw : onlineFromNodes)),
  )

  const overviewConnections = overview?.online_connections
  const clusterConnections =
    onlineDataAllowed && hasOverviewTotal && typeof overviewConnections === 'number'
      ? Math.round(overviewConnections)
      : nodeConnections
  const meanDenominator = activeNodes > 0 ? activeNodes : nodeCount
  const meanConnections = meanDenominator > 0 ? clusterConnections / meanDenominator : 0
  const overviewDevices = overview?.online_devices
  const clusterDevices =
    onlineDataAllowed && hasOverviewDeviceTotal && typeof overviewDevices === 'number'
      ? Math.round(overviewDevices)
      : nodeDevices
  const meanDevices = meanDenominator > 0 ? clusterDevices / meanDenominator : 0

  const peakConnectionNode =
    peakConnectionNodeId === null
      ? null
      : {
          serverId: peakConnectionNodeId,
          label: nodes.get(peakConnectionNodeId)?.label || `服务器 #${peakConnectionNodeId}`,
        }
  const peakTrafficNode = (() => {
    if (peakTrafficNodeId === null) return null
    const node = nodes.get(peakTrafficNodeId)
    return {
      serverId: peakTrafficNodeId,
      label: node?.label || `服务器 #${peakTrafficNodeId}`,
      trafficBytes: node?.trafficBytes ?? 0,
      share: safeRatio(node?.trafficBytes ?? 0, trafficTotal),
    }
  })()

  const hasData =
    nodeCount > 0 ||
    trafficTotal > 0 ||
    clusterConnections > 0 ||
    clusterDevices > 0 ||
    quotaTotalBytes > 0 ||
    bandwidth.peakBps > 0

  return {
    score,
    level,
    levelLabel: CLUSTER_LEVEL_LABEL[level],
    hasData,
    components,
    nodes: viewNodes,
    hotspots,
    hasConnectionData,
    hasDeviceData,
    onlineSample,
    trafficBasis,
    totals: {
      connections: clusterConnections,
      nodeConnections,
      devices: clusterDevices,
      nodeDevices,
      meanDevices: Number.isFinite(meanDevices) ? meanDevices : 0,
      peakDevices: viewNodes.reduce((max, node) => Math.max(max, node.devices), 0),
      activeNodes,
      nodesTotal,
      meanConnections: Number.isFinite(meanConnections) ? meanConnections : 0,
      peakConnections: viewNodes.reduce((max, node) => Math.max(max, node.connections), 0),
      peakConnectionNode,
      peakConnectionShare,
      trafficBytes: trafficTotal,
      meanTrafficBytes: nodeCount > 0 ? trafficTotal / nodeCount : 0,
      peakTrafficNode,
      peakTrafficShare,
      quotaUsedPercent: quotaPercentRaw,
      quotaTotalBytes,
      quotaUsedBytes,
      bandwidthBps: bandwidth.currentBps,
      bandwidthPeakBps: bandwidth.peakBps,
      latestSampleTs: bandwidth.latestTs,
    },
  }
}

/** nodeStatusLabel 返回节点展示用状态词（外部节点/未连接等复用统一映射）。 */
export function nodeStatusLabel(node: Pick<ClusterLoadNode, 'online' | 'connectionState'>): string {
  if (node.connectionState) return serverConnectionLabel(node.connectionState)
  if (node.online === true) return '在线'
  return '未知'
}
