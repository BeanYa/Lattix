import type { CSSProperties, ReactNode } from 'react'
import {
  BarChart3Icon,
  ChevronRightIcon,
  CircleCheckIcon,
  Clock3Icon,
  EllipsisIcon,
  InfoIcon,
  LinkIcon,
  LoaderCircleIcon,
  PencilIcon,
  RotateCcwIcon,
  SendIcon,
  Trash2Icon,
  TriangleAlertIcon,
} from 'lucide-react'

import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { formatDateTime, humanizeBytes } from '@/lib/format'
import { isServerOnline, isServerUpdating, serverConnectionLabel } from '@/lib/server-state'
import { chainStatusStyle, hopStatusStyle, type CgStatusStyle } from '@/lib/status'
import type { Chain, ChainStats, ChainStatus, NodeStatus, Server, XrayNode } from '@/lib/types'
import { cn } from '@/lib/utils'

import { HopLink } from './ChainHopLink'
import { TrafficSummary } from './ChainTrafficSummary'
import { HopBackups } from './HopBackups'
import { chainBackupCount, type ChainEntry } from './chain-entries'
import { formatLatency, latencyTone, segmentForLink, type ChainStatsIndex } from './chain-stats'
import { roleLabel } from './use-traffic-history'

export interface ChainRowProps {
  entry: ChainEntry
  open: boolean
  onToggle: (key: string) => void
  stats: ChainStats | undefined
  statsLoaded: boolean
  index: ChainStatsIndex
  servers: Server[]
  nodes: XrayNode[]
  timezone: string
  unreachable: boolean
  unreachableLabel: string
  retrying: string | null
  onRetryChain: (chain: Chain) => void
  onRetryNode: (node: XrayNode) => void
  onForcePublish: (chain: Chain) => void
  onResetTraffic: (chain: Chain) => void
  onTrafficHistory: (chain: Chain) => void
  onShareChain: (chain: Chain) => void
  onShareNode: (node: XrayNode) => void
  onEditChain: (chain: Chain) => void
  onDeleteChain: (chain: Chain) => void
  onDeleteNode: (node: XrayNode) => void
}

interface SummaryReason {
  text: string
  tone: 'danger' | 'info'
}

interface ChainNote extends SummaryReason {
  key: string
}

const FAILOVER_REASON_LABELS: Record<string, string> = {
  server_banned: '三网测速封禁',
  pair_unreachable: '段间连通超时',
  quota_exhausted: '流量配额耗尽',
  agent_offline: 'Agent 离线超时',
  traffic_load: '流量负载超阈值',
  failback: '主节点恢复回切',
  manual_switch: '管理员手动切换',
}

function statusTone(tone: CgStatusStyle['cg']): string {
  return tone === 'is-lime' ? 'is-ok' : tone
}

function ChainStateMark({
  status,
  style,
}: {
  status: ChainStatus | NodeStatus
  style: CgStatusStyle
}) {
  const Icon =
    style.cg === 'is-lime' || status === 'active_unconfirmed'
      ? CircleCheckIcon
      : style.loading
        ? LoaderCircleIcon
        : TriangleAlertIcon
  return (
    <span className={cn('cg-chain-mark', style.cg)} aria-hidden="true" title={style.label}>
      <Icon className={cn(style.loading && 'animate-spin motion-reduce:animate-none')} />
    </span>
  )
}

/** 折叠摘要的路径文案：单跳只显示真实节点；多跳按入口/中间跳数/出口概括。 */
function summarizeChainPath(chain: Chain): string {
  const hops = chain.hops
  if (hops.length === 0) return '—'
  const label = (hop: (typeof hops)[number], withRole = true) => {
    const alias = hop.server_alias || `#${hop.server_id}`
    const status = hopStatusStyle[hop.status]?.label
    const suffix = hop.status !== 'active' && status ? `（${status}）` : ''
    return `${withRole ? `${roleLabel[hop.role]} ` : ''}${alias}${suffix}`
  }
  if (hops.length === 1) return label(hops[0], false)
  if (hops.length === 2) return `${label(hops[0])} → ${label(hops[1])}`
  const middle = hops.slice(1, -1)
  const middleIssue = middle.some((hop) => hop.status !== 'active') ? '（含异常）' : ''
  return `${label(hops[0])} → 中间 ${middle.length} 跳${middleIssue} → ${label(hops[hops.length - 1])}`
}

function degradedNote(chain: Chain, servers: Server[]): ChainNote | null {
  if (chain.status !== 'degraded') return null
  if (chain.endpoint_status === 'failed') {
    return {
      key: 'degraded-endpoint-failed',
      text: '共享入口部署失败，已发布链路仍保留',
      tone: 'danger',
    }
  }
  if (chain.endpoint_status === 'applying' || chain.endpoint_status === 'pending') {
    return {
      key: 'degraded-endpoint-applying',
      text: '共享入口部署中，已发布链路仍保留',
      tone: 'info',
    }
  }
  const updating = chain.hops.some((hop) =>
    isServerUpdating(servers.find((server) => server.id === hop.server_id)),
  )
  return {
    key: 'degraded-agent',
    text: `${updating ? 'Agent 更新中' : 'Agent 离线'}，已发布链路仍保留`,
    tone: 'danger',
  }
}

function chainNotes(chain: Chain, servers: Server[]): ChainNote[] {
  const notes: ChainNote[] = []
  const degraded = degradedNote(chain, servers)
  if (degraded) notes.push(degraded)
  if (chain.status === 'exchange_failed') {
    notes.push({
      key: 'exchange-failed',
      text: '服务器类型转换失败，请编辑调整或删除',
      tone: 'danger',
    })
  }
  if (chain.revision_forced) {
    notes.push({
      key: 'revision-forced',
      text: '订阅已发布，配置等待 Agent 确认',
      tone: 'info',
    })
  }
  return notes
}

function chainSummaryReason(chain: Chain, notes: ChainNote[]): SummaryReason | null {
  if (chain.error) return { text: chain.error, tone: 'danger' }
  const hopError = chain.hops.find((hop) => hop.error)
  if (hopError) {
    return {
      text: `${roleLabel[hopError.role]}（${hopError.server_alias || `#${hopError.server_id}`}）：${hopError.error}`,
      tone: 'danger',
    }
  }
  if (notes.length > 0) return { text: notes[0].text, tone: notes[0].tone }
  return null
}

function nodeSummaryReason(node: XrayNode, server: Server | undefined): SummaryReason | null {
  if (node.error) return { text: node.error, tone: 'danger' }
  if (!server) return { text: 'Agent 未知', tone: 'danger' }
  if (isServerUpdating(server)) return { text: 'Agent 更新中', tone: 'info' }
  if (!isServerOnline(server)) {
    return { text: `Agent ${serverConnectionLabel(server.connection_state)}`, tone: 'danger' }
  }
  return null
}

function latencyTitle(chain: Chain, statsLoaded: boolean, stats: ChainStats | undefined): string {
  if (chain.hops.length === 1) return '单跳链路无段延迟'
  if (!statsLoaded) return '统计暂不可用，稍后自动重试'
  if (stats?.latency_ms == null) return '暂无段延迟测量值'
  const tone = latencyTone(stats.latency_ms)
  const toneLabel = tone === 'ok' ? '正常' : tone === 'warn' ? '偏高' : '严重'
  return `段延迟 ${formatLatency(stats.latency_ms)}（${toneLabel}）；为各跳间探测值汇总，非端到端业务延迟`
}

function CumulativeValue({ up, down }: { up?: number; down?: number }) {
  const upText = up === undefined ? '—' : humanizeBytes(up)
  const downText = down === undefined ? '—' : humanizeBytes(down)
  return (
    <span className="cg-chain-stat-value cg-chain-cumulative">
      <span className="cg-chain-cumulative-item" title={`累计上传 ${upText}`}>
        <span aria-hidden="true">↑</span>
        <span className="sr-only">累计上传 </span>
        {upText}
      </span>
      <span className="cg-chain-cumulative-item" title={`累计下载 ${downText}`}>
        <span aria-hidden="true">↓</span>
        <span className="sr-only">累计下载 </span>
        {downText}
      </span>
    </span>
  )
}

function ActionMenu({ displayName, children }: { displayName: string; children: ReactNode }) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger
        render={
          <Button
            variant="outline"
            size="icon-sm"
            className="cg-chain-row-more"
            title="更多操作"
            aria-label={`更多操作：${displayName}`}
          />
        }
      >
        <EllipsisIcon aria-hidden="true" />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="cg-chain-row-menu">
        {children}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

function ExpandedChain({
  chain,
  panelId,
  notes,
  index,
  servers,
  nodes,
  timezone,
  stats,
}: {
  chain: Chain
  panelId: string
  notes: ChainNote[]
  index: ChainStatsIndex
  servers: Server[]
  nodes: XrayNode[]
  timezone: string
  stats: ChainStats | undefined
}) {
  const latestFailover = chain.failover_events?.[0]
  const pendingTasks = chain.revision_tasks.filter(
    (task) => task.status === 'pending' || task.status === 'queued',
  )
  const todayBytes = stats?.today ? stats.today.effective_up + stats.today.effective_down : 0
  const serverOnline = (id: number) => isServerOnline(servers.find((server) => server.id === id))
  // 两跳用短横线连接；三跳及以上与窄屏纵向排布，拓扑无需横向滚动。
  const rowLayout = chain.hops.length === 2
  return (
    <div id={panelId} className="cg-chain-entry-body cg-chain-row-body">
      <div className="cg-chain-row-meta">
        <span className="cg-chain-id">#{chain.id}</span>
        <span className="cg-chain-meta">
          <Clock3Icon aria-hidden="true" />
          创建于 {formatDateTime(chain.created_at, timezone)}
        </span>
        {notes.map((note) => (
          <span
            key={note.key}
            className={cn('cg-chain-note', note.tone === 'danger' ? 'is-red' : 'is-blue')}
          >
            {note.text}
          </span>
        ))}
      </div>
      {chain.error ? <p className="cg-chain-error">{chain.error}</p> : null}
      <div className="cg-chain-split">
        <div
          className={cn('cg-hop-flow', rowLayout ? 'is-row' : 'is-column')}
          data-hops={chain.hops.length}
        >
          {chain.hops.map((hop, hopIndex) => {
            const hopStyle = hopStatusStyle[hop.status] ?? hopStatusStyle.pending
            const hopServer = servers.find((server) => server.id === hop.server_id)
            const externalHop =
              hop.role === 'exit' && (hop.node_id === 0 || hopServer?.kind === 'external')
            const updating = isServerUpdating(hopServer)
            const offline = !externalHop && !updating && !serverOnline(hop.server_id)
            const exitNode =
              hop.role === 'exit' ? nodes.find((node) => node.id === hop.node_id) : undefined
            const hopPort =
              hop.role === 'entry'
                ? chain.entry_port !== 0
                  ? chain.entry_port
                  : hop.forward_port
                : hop.role === 'middle'
                  ? hop.forward_port
                  : chain.service_external
                    ? 0
                    : (exitNode?.realized_config?.port ?? exitNode?.port ?? hop.forward_port)
            // 数据契约（panel/orchestration_graph.go 的 buildHopOrchestrationDTO）：
            // ActiveServerID 即当前跳的 hop.server_id，node.Active 仅该服务器为 true。
            // 当前跳前卡是唯一「当前运行」来源；候选列表排除它且不再重复标注当前运行。
            const currentBadge = hop.orchestration
              ? `${hop.server_id === hop.orchestration.root_server_id ? '主选' : '备选'} · 当前运行`
              : null
            return (
              <div
                key={hop.id}
                className={cn('cg-hop-seg', hopIndex > 0 && 'has-link')}
                title={hop.error || undefined}
              >
                {hopIndex > 0 ? (
                  <HopLink
                    segment={segmentForLink(index, chain.hops[hopIndex - 1].id, hop.id)}
                    segments={
                      externalHop ? (index.byHop.get(chain.hops[hopIndex - 1].id) ?? []) : undefined
                    }
                    flowing={chain.status === 'active' && !offline}
                  />
                ) : null}
                <HopBackups
                  orchestration={hop.orchestration}
                  servers={servers}
                  currentServerId={hop.server_id}
                >
                  <div className="cg-hop">
                    <span className="cg-hop-head">
                      <span className="cg-hop-num">{String(hopIndex + 1).padStart(2, '0')}</span>
                      <span
                        className={cn(
                          'cg-hop-dot',
                          updating ? 'is-blue' : offline ? 'is-red' : hopStyle.cg,
                        )}
                        aria-hidden="true"
                      />
                      <span className="cg-hop-role">
                        {roleLabel[hop.role]} · {hopStyle.label}
                      </span>
                      {currentBadge ? (
                        <span className="cg-hop-standby-badge">{currentBadge}</span>
                      ) : null}
                    </span>
                    <strong className="cg-hop-name" title={hop.server_alias || undefined}>
                      {hop.server_alias}
                    </strong>
                    <span className="cg-hop-meta">
                      {hopPort !== 0 ? <span>端口 {hopPort}</span> : null}
                      {(hop.role === 'entry' || chain.hops.length === 1) && chain.entry_shared ? (
                        <span className="cg-hop-shared">共享入口</span>
                      ) : null}
                      {externalHop ? (
                        <span
                          className="cg-hop-external"
                          title="外部直链节点没有 Agent，仅作链路出口"
                        >
                          未托管
                        </span>
                      ) : (
                        <span className={updating ? 'is-blue' : offline ? 'is-red' : 'is-lime'}>
                          {hopServer
                            ? `Agent ${serverConnectionLabel(hopServer.connection_state)}`
                            : 'Agent 未知'}
                        </span>
                      )}
                      {hop.traffic ? (
                        <span>
                          ↑ {humanizeBytes(hop.traffic.effective_up)} · ↓{' '}
                          {humanizeBytes(hop.traffic.effective_down)}
                        </span>
                      ) : null}
                    </span>
                  </div>
                </HopBackups>
              </div>
            )
          })}
        </div>
        <TrafficSummary
          up={chain.traffic?.effective_up}
          down={chain.traffic?.effective_down}
          rawUp={chain.traffic?.raw_up}
          rawDown={chain.traffic?.raw_down}
          multiplier={chain.traffic_multiplier}
          today={todayBytes}
        />
      </div>
      {latestFailover ? (
        <p className="cg-chain-failover-log">
          最近容灾切换（第 {latestFailover.seq + 1} 跳 ·{' '}
          {FAILOVER_REASON_LABELS[latestFailover.reason_code] ?? latestFailover.reason_code}）：
          {latestFailover.from_server_alias || `#${latestFailover.from_server_id}`} →{' '}
          {latestFailover.to_server_alias || `#${latestFailover.to_server_id}`}（
          {formatDateTime(latestFailover.created_at, timezone)}）
        </p>
      ) : null}
      {pendingTasks.length > 0 ? (
        <p className="cg-chain-queue">
          {pendingTasks.filter((task) => task.phase === 'apply').length} 个部署任务、
          {pendingTasks.filter((task) => task.phase === 'cleanup').length} 个清理任务在队列中
        </p>
      ) : null}
      {chain.hops.some((hop) => hop.error) ? (
        <div className="cg-chain-hop-errors">
          {chain.hops
            .filter((hop) => hop.error)
            .map((hop) => (
              <p key={hop.id}>
                {roleLabel[hop.role]}（{hop.server_alias}）：{hop.error}
              </p>
            ))}
        </div>
      ) : null}
    </div>
  )
}

function ExpandedNode({
  node,
  panelId,
  servers,
  timezone,
}: {
  node: XrayNode
  panelId: string
  servers: Server[]
  timezone: string
}) {
  const server = servers.find((candidate) => candidate.id === node.server_id)
  const displayPort = node.realized_config?.port ?? node.port
  return (
    <div id={panelId} className="cg-chain-entry-body cg-chain-row-body">
      <div className="cg-chain-row-meta">
        <span className="cg-chain-id">#{node.id}</span>
        <span className="cg-chain-meta">
          <Clock3Icon aria-hidden="true" />
          创建于 {formatDateTime(node.created_at, timezone)}
        </span>
      </div>
      {node.error ? <p className="cg-chain-error">{node.error}</p> : null}
      <div className="cg-chain-split">
        <div className="cg-chain-direct">
          <span
            className={cn(
              'cg-hop-dot',
              isServerUpdating(server)
                ? 'is-blue'
                : server && isServerOnline(server)
                  ? 'is-lime'
                  : 'is-red',
            )}
            aria-hidden="true"
          />
          <div className="cg-chain-direct-copy">
            <span className="cg-chain-direct-label">直连服务器</span>
            <strong className="cg-chain-direct-name">{node.server_alias}</strong>
            {displayPort ? <span className="cg-chain-direct-port">:{displayPort}</span> : null}
          </div>
          <span
            className={cn(
              'cg-status',
              server
                ? isServerUpdating(server)
                  ? 'is-warn'
                  : isServerOnline(server)
                    ? 'is-ok'
                    : 'is-red'
                : 'is-muted',
            )}
          >
            {server ? `Agent ${serverConnectionLabel(server.connection_state)}` : 'Agent 未知'}
          </span>
        </div>
        <TrafficSummary up={node.traffic?.up} down={node.traffic?.down} />
      </div>
      <p className="cg-chain-row-hint">
        独立节点仅提供累计流量与部署状态，不参与链路段延迟、今日负载与流量倍率统计。
      </p>
    </div>
  )
}

function ChainRowView({
  entry,
  open,
  onToggle,
  stats,
  statsLoaded,
  index,
  servers,
  nodes,
  timezone,
  unreachable,
  unreachableLabel,
  retrying,
  onRetryChain,
  onForcePublish,
  onResetTraffic,
  onTrafficHistory,
  onShareChain,
  onEditChain,
  onDeleteChain,
}: ChainRowProps & { entry: Extract<ChainEntry, { kind: 'chain' }> }) {
  const chain = entry.chain
  const style = chainStatusStyle[chain.status] ?? chainStatusStyle.pending
  const lineIdx = chain.id % 9
  const displayName = chain.name || `中转 #${chain.id}`
  const isDirect = chain.hops.length === 1
  const hasFailedHop = chain.hops.some((hop) => hop.status === 'failed')
  const notes = chainNotes(chain, servers)
  const reason = chainSummaryReason(chain, notes)
  const backupCount = chainBackupCount(chain)
  const panelId = `chain-panel-${entry.key}`
  const latency = stats?.latency_ms ?? null
  const latencyAvailable = statsLoaded && latency !== null
  const today = stats?.today
  const todayAvailable = statsLoaded && today !== undefined
  const todayBytes = todayAvailable && today ? today.effective_up + today.effective_down : 0
  const todayText = todayAvailable && todayBytes > 0 ? humanizeBytes(todayBytes) : '—'
  const todayTitle = !statsLoaded
    ? '统计暂不可用，稍后自动重试'
    : !stats?.today
      ? '今日暂无链路统计'
      : todayBytes > 0
        ? `今日负载 ${humanizeBytes(todayBytes)}（今日折算流量合计）`
        : '今日暂无流量'
  const retryEligible =
    chain.status !== 'exchange_failed' &&
    (chain.status === 'failed' || chain.status === 'active_failed' || hasFailedHop)
  const retryingThis = retrying === `relay-${chain.id}`
  const editDisabled =
    chain.desired_revision_id !== 0 &&
    chain.status !== 'failed' &&
    chain.status !== 'active_failed' &&
    chain.status !== 'exchange_failed' &&
    chain.status !== 'waiting_for_agent'
  const editReason = editDisabled ? '当前有在途发布，完成或失败后可编辑' : null
  return (
    <article
      id={`chain-entry-${entry.key}`}
      className={cn('cg-chain-row', open && 'is-open')}
      data-tone={style.cg}
      data-kind="chain"
      data-open={open || undefined}
      style={
        {
          '--entry-line-color': `var(--panel-line-${lineIdx})`,
        } as CSSProperties
      }
    >
      <header className="cg-chain-row-head">
        <div className="cg-chain-row-main">
          <div className="cg-chain-row-title">
            <button
              type="button"
              className="cg-chain-row-toggle"
              aria-expanded={open}
              aria-controls={open ? panelId : undefined}
              title={displayName}
              onClick={() => onToggle(entry.key)}
            >
              <ChevronRightIcon className="cg-chain-row-chevron" aria-hidden="true" />
              <span
                className="cg-line-badge"
                style={{ ['--line-color' as string]: `var(--panel-line-${lineIdx})` }}
                aria-hidden="true"
              >
                L{lineIdx}
              </span>
              <span className="cg-chain-row-name">{displayName}</span>
              <span className="sr-only">{open ? '收起' : '展开'}链路拓扑与用量</span>
            </button>
            <ChainStateMark status={chain.status} style={style} />
            <span className={cn('cg-status', statusTone(style.cg))}>{style.label}</span>
            {chain.service_external ? (
              <>
                <span
                  className="cg-chain-tag is-external"
                  title="出口为未托管外部直链节点（无出口业务节点）"
                >
                  外部出口
                </span>
                <span className="cg-chain-external-proto" title="外部出口协议">
                  {chain.service_external.protocol}
                </span>
              </>
            ) : null}
            {unreachable ? (
              <span
                className="cg-chain-tag is-unreachable"
                title={`入口服务器三网测速（${unreachableLabel}）判定 Banned`}
              >
                Banned
              </span>
            ) : null}
          </div>
          <div className="cg-chain-row-path">
            <span className="cg-chain-tag">{isDirect ? '直连' : '中转'}</span>
            <span className="cg-chain-path-text">{summarizeChainPath(chain)}</span>
            {backupCount > 0 ? (
              <span className="cg-chain-row-backup-count">备选 {backupCount}</span>
            ) : null}
          </div>
          {!open && reason ? (
            <p className="cg-chain-row-reason" data-tone={reason.tone} title={reason.text}>
              {reason.tone === 'danger' ? (
                <TriangleAlertIcon aria-hidden="true" />
              ) : (
                <InfoIcon aria-hidden="true" />
              )}
              <span>{reason.text}</span>
            </p>
          ) : null}
        </div>
        <div className="cg-chain-row-stats">
          <div className="cg-chain-stat is-latency">
            <span className="cg-chain-stat-label">段延迟</span>
            <span
              className={cn('cg-chain-stat-value', !latencyAvailable && 'is-muted')}
              title={latencyTitle(chain, statsLoaded, stats)}
              aria-label={latencyTitle(chain, statsLoaded, stats)}
            >
              {latencyAvailable && latency !== null ? (
                <>
                  <i
                    className="cg-chain-tone"
                    data-tone={latencyTone(latency)}
                    aria-hidden="true"
                  />
                  {formatLatency(latency)}
                </>
              ) : (
                '—'
              )}
            </span>
          </div>
          <div className="cg-chain-stat is-today">
            <span className="cg-chain-stat-label">今日负载</span>
            <span
              className={cn('cg-chain-stat-value', todayText === '—' && 'is-muted')}
              title={todayTitle}
              aria-label={todayTitle}
            >
              {todayText}
            </span>
          </div>
          <div className="cg-chain-stat is-cumulative">
            <span className="cg-chain-stat-label">累计 ↑ / ↓</span>
            <CumulativeValue
              up={chain.traffic?.effective_up}
              down={chain.traffic?.effective_down}
            />
          </div>
        </div>
        <div className="cg-chain-row-actions">
          <div className="cg-chain-row-shortcuts">
            {retryEligible ? (
              <Button
                variant="outline"
                size="sm"
                className="cg-chain-row-shortcut"
                disabled={retryingThis}
                onClick={() => onRetryChain(chain)}
              >
                {retryingThis ? '重试中…' : '重试链路'}
              </Button>
            ) : null}
            <Button
              variant="outline"
              size="icon-sm"
              className="cg-chain-row-shortcut"
              title="流量历史"
              aria-label={`流量历史：${displayName}`}
              onClick={() => onTrafficHistory(chain)}
            >
              <BarChart3Icon aria-hidden="true" />
            </Button>
            <span title={editReason ?? undefined}>
              <Button
                variant="outline"
                size="icon-sm"
                className="cg-chain-row-shortcut"
                title={editReason ?? '编辑链路'}
                aria-label={
                  editReason ? `编辑链路不可用：${editReason}` : `编辑链路：${displayName}`
                }
                disabled={editDisabled}
                onClick={() => onEditChain(chain)}
              >
                <PencilIcon aria-hidden="true" />
              </Button>
            </span>
          </div>
          <ActionMenu displayName={displayName}>
            {retryEligible ? (
              <DropdownMenuItem disabled={retryingThis} onClick={() => onRetryChain(chain)}>
                <RotateCcwIcon aria-hidden="true" />
                {retryingThis ? '重试中…' : '重试链路'}
              </DropdownMenuItem>
            ) : null}
            <DropdownMenuItem onClick={() => onTrafficHistory(chain)}>
              <BarChart3Icon aria-hidden="true" />
              流量历史
            </DropdownMenuItem>
            <DropdownMenuItem disabled={editDisabled} onClick={() => onEditChain(chain)}>
              <PencilIcon aria-hidden="true" />
              <span>
                编辑链路
                {editReason ? <small className="cg-chain-menu-reason">{editReason}</small> : null}
              </span>
            </DropdownMenuItem>
            {chain.desired_revision_id !== 0 ? (
              <DropdownMenuItem onClick={() => onForcePublish(chain)}>
                <SendIcon aria-hidden="true" />
                强制发布…
              </DropdownMenuItem>
            ) : null}
            <DropdownMenuItem onClick={() => onResetTraffic(chain)}>
              <RotateCcwIcon aria-hidden="true" />
              重置流量…
            </DropdownMenuItem>
            <DropdownMenuItem onClick={() => onShareChain(chain)}>
              <LinkIcon aria-hidden="true" />
              导出分享链接
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem variant="destructive" onClick={() => onDeleteChain(chain)}>
              <Trash2Icon aria-hidden="true" />
              删除链路
            </DropdownMenuItem>
          </ActionMenu>
        </div>
      </header>
      {open ? (
        <ExpandedChain
          chain={chain}
          panelId={panelId}
          notes={notes}
          index={index}
          servers={servers}
          nodes={nodes}
          timezone={timezone}
          stats={stats}
        />
      ) : null}
    </article>
  )
}

function NodeRowView({
  entry,
  open,
  onToggle,
  servers,
  timezone,
  unreachable,
  unreachableLabel,
  retrying,
  onRetryNode,
  onShareNode,
  onDeleteNode,
}: ChainRowProps & { entry: Extract<ChainEntry, { kind: 'node' }> }) {
  const node = entry.node
  const style = chainStatusStyle[node.status] ?? chainStatusStyle.pending
  const lineIdx = node.id % 9
  const displayName = node.name || `直连 #${node.id}`
  const server = servers.find((candidate) => candidate.id === node.server_id)
  const displayPort = node.realized_config?.port ?? node.port
  const reason = nodeSummaryReason(node, server)
  const panelId = `chain-panel-${entry.key}`
  const retryEligible = node.status === 'failed'
  const retryingThis = retrying === `direct-${node.id}`
  return (
    <article
      id={`chain-entry-${entry.key}`}
      className={cn('cg-chain-row', open && 'is-open')}
      data-tone={style.cg}
      data-kind="node"
      data-open={open || undefined}
      style={
        {
          '--entry-line-color': `var(--panel-line-${lineIdx})`,
        } as CSSProperties
      }
    >
      <header className="cg-chain-row-head">
        <div className="cg-chain-row-main">
          <div className="cg-chain-row-title">
            <button
              type="button"
              className="cg-chain-row-toggle"
              aria-expanded={open}
              aria-controls={open ? panelId : undefined}
              title={displayName}
              onClick={() => onToggle(entry.key)}
            >
              <ChevronRightIcon className="cg-chain-row-chevron" aria-hidden="true" />
              <span
                className="cg-line-badge"
                style={{ ['--line-color' as string]: `var(--panel-line-${lineIdx})` }}
                aria-hidden="true"
              >
                L{lineIdx}
              </span>
              <span className="cg-chain-row-name">{displayName}</span>
              <span className="sr-only">{open ? '收起' : '展开'}链路拓扑与用量</span>
            </button>
            <ChainStateMark status={node.status} style={style} />
            <span className={cn('cg-status', statusTone(style.cg))}>{style.label}</span>
            {unreachable ? (
              <span
                className="cg-chain-tag is-unreachable"
                title={`入口服务器三网测速（${unreachableLabel}）判定 Banned`}
              >
                Banned
              </span>
            ) : null}
          </div>
          <div className="cg-chain-row-path">
            <span className="cg-chain-tag" title="历史独立节点，无编辑与流量历史">
              独立节点
            </span>
            <span className="cg-chain-path-text">
              {node.server_alias || `#${node.server_id}`}
              {displayPort ? <span className="cg-chain-node-port">:{displayPort}</span> : null}
            </span>
          </div>
          {!open && reason ? (
            <p className="cg-chain-row-reason" data-tone={reason.tone} title={reason.text}>
              {reason.tone === 'danger' ? (
                <TriangleAlertIcon aria-hidden="true" />
              ) : (
                <InfoIcon aria-hidden="true" />
              )}
              <span>{reason.text}</span>
            </p>
          ) : null}
        </div>
        <div className="cg-chain-row-stats is-node">
          <div className="cg-chain-stat is-cumulative">
            <span className="cg-chain-stat-label">累计 ↑ / ↓</span>
            <CumulativeValue up={node.traffic?.up} down={node.traffic?.down} />
          </div>
        </div>
        <div className="cg-chain-row-actions">
          <div className="cg-chain-row-shortcuts">
            {retryEligible ? (
              <Button
                variant="outline"
                size="sm"
                className="cg-chain-row-shortcut"
                disabled={retryingThis}
                onClick={() => onRetryNode(node)}
              >
                {retryingThis ? '重试中…' : '重试链路'}
              </Button>
            ) : null}
          </div>
          <ActionMenu displayName={displayName}>
            {retryEligible ? (
              <DropdownMenuItem disabled={retryingThis} onClick={() => onRetryNode(node)}>
                <RotateCcwIcon aria-hidden="true" />
                {retryingThis ? '重试中…' : '重试链路'}
              </DropdownMenuItem>
            ) : null}
            <DropdownMenuItem onClick={() => onShareNode(node)}>
              <LinkIcon aria-hidden="true" />
              导出分享链接
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem variant="destructive" onClick={() => onDeleteNode(node)}>
              <Trash2Icon aria-hidden="true" />
              删除链路
            </DropdownMenuItem>
          </ActionMenu>
        </div>
      </header>
      {open ? (
        <ExpandedNode node={node} panelId={panelId} servers={servers} timezone={timezone} />
      ) : null}
    </article>
  )
}

export function ChainRow(props: ChainRowProps) {
  if (props.entry.kind === 'chain') {
    return <ChainRowView {...props} entry={props.entry} />
  }
  return <NodeRowView {...props} entry={props.entry} />
}
