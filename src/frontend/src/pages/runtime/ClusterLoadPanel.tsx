import { useState, type CSSProperties } from 'react'
import {
  ActivityIcon,
  AlertTriangleIcon,
  ArrowDownUpIcon,
  CheckCircle2Icon,
  GaugeIcon,
  InfoIcon,
  UsersRoundIcon,
  WaypointsIcon,
} from 'lucide-react'

import { formatByteRate, humanizeBytes } from '@/lib/format'
import { cn } from '@/lib/utils'
import {
  CLUSTER_HOTSPOT_THRESHOLD,
  CLUSTER_LEVEL_DESCRIPTION,
  clampPercent,
  formatSharePercent,
  nodeStatusLabel,
  type ClusterLoadComponent,
  type ClusterLoadNode,
  type ClusterLoadView,
} from './cluster-load'
import { anchorFromElement, anchorFromPointer, FloatingTip, type TipAnchor } from './FloatingTip'
import { RuntimeModuleHead } from './RuntimeModuleHead'

/** 节点分布最多直接展示 8 行，其余合并为汇总行，避免大机群撑高页面。 */
export const MAX_VISIBLE_CLUSTER_NODES = 8

interface NodeTipState {
  node: ClusterLoadNode
  anchor: TipAnchor
}

const LEVEL_STATUS_CLASS: Record<ClusterLoadView['level'], string> = {
  idle: 'is-ok',
  normal: 'is-ok',
  elevated: 'is-warn',
  overloaded: 'is-red',
}

function formatComponentValue(value: number): string {
  if (!Number.isFinite(value)) return '0'
  return value >= 10 ? String(Math.round(value)) : value.toFixed(1)
}

function formatMean(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return '0'
  return Number.isInteger(value) ? String(value) : value.toFixed(1)
}

function formatCount(value: number): string {
  return Number.isFinite(value) && value > 0 ? Math.round(value).toLocaleString('zh-CN') : '0'
}

function trafficLabel(view: ClusterLoadView): string {
  if (view.trafficBasis === 'month') return '本月流量'
  if (view.trafficBasis === 'cycle') return '周期流量'
  return '流量'
}

function componentList(view: ClusterLoadView): ClusterLoadComponent[] {
  return [view.components.quota, view.components.trafficSkew, view.components.connectionSkew]
}

function NodeDistribution({
  view,
  onOpenNode,
}: {
  view: ClusterLoadView
  onOpenNode?: (node: ClusterLoadNode) => void
}) {
  const [tip, setTip] = useState<NodeTipState | null>(null)
  const label = trafficLabel(view)
  const visibleNodes = view.nodes.slice(0, MAX_VISIBLE_CLUSTER_NODES)
  const hiddenNodes = view.nodes.slice(MAX_VISIBLE_CLUSTER_NODES)
  const hiddenConnections = hiddenNodes.reduce((sum, node) => sum + node.connections, 0)
  const hiddenTraffic = hiddenNodes.reduce((sum, node) => sum + node.trafficBytes, 0)
  const hiddenConnectionShare = view.totals.nodeConnections
    ? hiddenConnections / view.totals.nodeConnections
    : 0
  const hiddenTrafficShare = view.totals.trafficBytes ? hiddenTraffic / view.totals.trafficBytes : 0

  return (
    <div className="rt-cl-nodes">
      <div className="rt-cl-nodes-head">
        <div className="rt-cl-nodes-title">
          <h3>节点负载分布</h3>
          <span className="rt-cl-nodes-meta">
            {view.nodes.length > 0
              ? `${view.nodes.length} 节点 · ${label}合计 ${view.totals.trafficBytes > 0 ? humanizeBytes(view.totals.trafficBytes) : '—'}`
              : '暂无节点'}
          </span>
        </div>
        <div
          className="rt-cl-legend"
          aria-label={view.onlineSample === false ? '图例（在线读数为暂无样本）' : '图例'}
        >
          <span>
            <i className="is-conn" aria-hidden="true" />
            在线 IP 占比
          </span>
          <span>
            <i className="is-traffic" aria-hidden="true" />
            {label}占比
          </span>
        </div>
      </div>

      {visibleNodes.length === 0 ? (
        <div className="rt-cl-nodes-empty" role="status">
          <InfoIcon aria-hidden="true" />
          <span>暂无节点流量或连接数据</span>
        </div>
      ) : (
        <>
          <div className="rt-cl-nodes-cols" aria-hidden="true">
            <span>节点</span>
            <span>在线 IP / {label}占比</span>
            <span>在线 IP</span>
            <span>{label}</span>
          </div>
          <div className="rt-cl-nodes-list">
            {visibleNodes.map((node) => {
              const status = nodeStatusLabel(node)
              const connectionsText = view.hasConnectionData ? formatCount(node.connections) : '—'
              const devicesText = view.hasDeviceData ? formatCount(node.devices) : '—'
              const trafficText =
                view.trafficBasis !== 'none' ? humanizeBytes(node.trafficBytes) : '—'
              return (
                <button
                  key={node.serverId}
                  type="button"
                  className="rt-cl-node"
                  data-hotspot={node.hotspot ?? undefined}
                  onClick={() => onOpenNode?.(node)}
                  onMouseEnter={(event) => setTip({ node, anchor: anchorFromPointer(event) })}
                  onMouseMove={(event) => setTip({ node, anchor: anchorFromPointer(event) })}
                  onMouseLeave={() => setTip(null)}
                  onFocus={(event) =>
                    setTip({ node, anchor: anchorFromElement(event.currentTarget) })
                  }
                  onBlur={() => setTip(null)}
                  aria-label={`${node.label}，${status}，在线 IP ${connectionsText}，在线设备 ${devicesText}，${label} ${trafficText}${node.hotspot ? '，热点节点' : ''}。点击查看该节点流量下钻`}
                >
                  <span className="rt-cl-node-name">
                    <i
                      className="rt-cl-node-dot"
                      data-online={
                        node.online === true ? 'true' : node.online === false ? 'false' : 'unknown'
                      }
                      aria-hidden="true"
                    />
                    <span className="rt-cl-node-label" title={node.label}>
                      {node.label}
                    </span>
                    {node.hotspot ? (
                      <span className="rt-cl-hot-tag">
                        <AlertTriangleIcon aria-hidden="true" />
                        热点
                      </span>
                    ) : null}
                  </span>
                  <span className="rt-cl-node-bars" aria-hidden="true">
                    <span className="rt-cl-node-track">
                      <i
                        className="is-conn"
                        style={
                          {
                            '--share': `${clampPercent(node.connectionShare * 100)}%`,
                          } as CSSProperties
                        }
                      />
                    </span>
                    <span className="rt-cl-node-track">
                      <i
                        className="is-traffic"
                        style={
                          {
                            '--share': `${clampPercent(node.trafficShare * 100)}%`,
                          } as CSSProperties
                        }
                      />
                    </span>
                  </span>
                  <span className="rt-cl-node-num is-conn">
                    {connectionsText}
                    <em>
                      {view.hasConnectionData ? formatSharePercent(node.connectionShare) : ''}
                    </em>
                  </span>
                  <span className="rt-cl-node-num is-traffic">
                    {trafficText}
                    <em>
                      {view.trafficBasis !== 'none' ? formatSharePercent(node.trafficShare) : ''}
                    </em>
                  </span>
                </button>
              )
            })}
            {hiddenNodes.length > 0 ? (
              <div
                className="rt-cl-node rt-cl-node-rest"
                aria-label={`其余 ${hiddenNodes.length} 台节点汇总`}
              >
                <span className="rt-cl-node-name">
                  <span className="rt-cl-node-label">其余 {hiddenNodes.length} 台节点</span>
                </span>
                <span className="rt-cl-node-bars" aria-hidden="true">
                  <span className="rt-cl-node-track">
                    <i
                      className="is-conn"
                      style={
                        {
                          '--share': `${clampPercent(hiddenConnectionShare * 100)}%`,
                        } as CSSProperties
                      }
                    />
                  </span>
                  <span className="rt-cl-node-track">
                    <i
                      className="is-traffic"
                      style={
                        {
                          '--share': `${clampPercent(hiddenTrafficShare * 100)}%`,
                        } as CSSProperties
                      }
                    />
                  </span>
                </span>
                <span className="rt-cl-node-num is-conn">
                  {view.hasConnectionData ? formatCount(hiddenConnections) : '—'}
                  <em>{view.hasConnectionData ? formatSharePercent(hiddenConnectionShare) : ''}</em>
                </span>
                <span className="rt-cl-node-num is-traffic">
                  {view.trafficBasis !== 'none' ? humanizeBytes(hiddenTraffic) : '—'}
                  <em>
                    {view.trafficBasis !== 'none' ? formatSharePercent(hiddenTrafficShare) : ''}
                  </em>
                </span>
              </div>
            ) : null}
          </div>
        </>
      )}

      {tip ? (
        <FloatingTip x={tip.anchor.x} y={tip.anchor.y}>
          <div className="rt-tip-head">
            <strong>{tip.node.label}</strong>
            <span className="rt-tip-chip" data-online={tip.node.online === true ? 'true' : 'false'}>
              {nodeStatusLabel(tip.node)}
            </span>
          </div>
          <dl className="rt-tip-grid">
            <div>
              <dt>在线 IP</dt>
              <dd>
                {view.hasConnectionData
                  ? `${formatCount(tip.node.connections)} · ${formatSharePercent(tip.node.connectionShare)}`
                  : view.onlineSample === false
                    ? '暂无在线样本'
                    : '暂无 IP 数据'}
              </dd>
            </div>
            <div>
              <dt>在线设备</dt>
              <dd>
                {view.hasDeviceData
                  ? `${formatCount(tip.node.devices)} · ${formatSharePercent(tip.node.deviceShare)}`
                  : view.onlineSample === false
                    ? '暂无在线样本'
                    : '暂无设备数据'}
              </dd>
            </div>
            <div>
              <dt>当前速率</dt>
              <dd>{tip.node.rateBps === null ? '—' : formatByteRate(tip.node.rateBps)}</dd>
            </div>
            <div>
              <dt>{label}</dt>
              <dd>
                {view.trafficBasis !== 'none'
                  ? `${humanizeBytes(tip.node.trafficBytes)} · ${formatSharePercent(tip.node.trafficShare)}`
                  : '暂无流量数据'}
              </dd>
            </div>
            <div>
              <dt>节点配额</dt>
              <dd>
                {tip.node.quotaBytes === null
                  ? '未设上限'
                  : `${tip.node.quotaPercent === null ? '—' : `${Math.round(tip.node.quotaPercent)}%`} · ${humanizeBytes(tip.node.quotaBytes)}`}
              </dd>
            </div>
          </dl>
          {tip.node.hotspot ? (
            <p className="rt-tip-note">
              <AlertTriangleIcon aria-hidden="true" />
              单节点承载超过 {Math.round(CLUSTER_HOTSPOT_THRESHOLD * 100)}% 的集群
              {tip.node.hotspot === 'both'
                ? '流量与连接'
                : tip.node.hotspot === 'traffic'
                  ? '流量'
                  : '连接'}
            </p>
          ) : null}
          <p className="rt-tip-foot">点击查看该节点流量下钻</p>
        </FloatingTip>
      ) : null}
    </div>
  )
}

function HotspotBanner({ view }: { view: ClusterLoadView }) {
  const label = trafficLabel(view)
  if (view.hotspots.length > 0) {
    const hotspot = view.hotspots[0]
    const shares: string[] = []
    if (hotspot.trafficShare > CLUSTER_HOTSPOT_THRESHOLD) {
      shares.push(`${label} ${formatSharePercent(hotspot.trafficShare)}`)
    }
    if (hotspot.connectionShare > CLUSTER_HOTSPOT_THRESHOLD) {
      shares.push(`在线 IP ${formatSharePercent(hotspot.connectionShare)}`)
    }
    return (
      <div className="rt-cl-hotspot" data-tone="warn" role="status">
        <AlertTriangleIcon aria-hidden="true" />
        <p>
          <strong>单点热点 · {hotspot.label}</strong>
          <span>
            承载 {shares.join(' / ')}，超过 {Math.round(CLUSTER_HOTSPOT_THRESHOLD * 100)}%
            阈值，建议分流或扩容
          </span>
        </p>
        {view.hotspots.length > 1 ? <em>另有 {view.hotspots.length - 1} 个热点</em> : null}
      </div>
    )
  }
  if (view.nodes.length < 2) {
    return (
      <div className="rt-cl-hotspot" data-tone="muted" role="status">
        <InfoIcon aria-hidden="true" />
        <p>
          <strong>倾斜度待评估</strong>
          <span>至少需要 2 个节点才能比较流量与连接集中度</span>
        </p>
      </div>
    )
  }
  if (view.totals.trafficBytes <= 0 && view.totals.connections <= 0) {
    if (view.onlineSample === false) {
      return (
        <div className="rt-cl-hotspot" data-tone="muted" role="status">
          <InfoIcon aria-hidden="true" />
          <p>
            <strong>暂无在线样本</strong>
            <span>尚未收到可信在线遥测样本；产生流量或收到遥测后自动评估热点倾斜</span>
          </p>
        </div>
      )
    }
    return (
      <div className="rt-cl-hotspot" data-tone="muted" role="status">
        <InfoIcon aria-hidden="true" />
        <p>
          <strong>暂无流量与连接数据</strong>
          <span>产生流量或在线 IP/设备后自动评估热点倾斜</span>
        </p>
      </div>
    )
  }
  const parts: string[] = []
  if (view.totals.trafficBytes > 0) {
    parts.push(`最大节点流量占比 ${formatSharePercent(view.totals.peakTrafficShare)}`)
  }
  if (view.hasConnectionData && view.totals.nodeConnections > 0) {
    parts.push(`在线 IP 占比 ${formatSharePercent(view.totals.peakConnectionShare)}`)
  }
  return (
    <div className="rt-cl-hotspot" data-tone="ok" role="status">
      <CheckCircle2Icon aria-hidden="true" />
      <p>
        <strong>节点分布均衡</strong>
        <span>
          {parts.join(' · ')}（热点阈值 {Math.round(CLUSTER_HOTSPOT_THRESHOLD * 100)}%）
        </span>
      </p>
    </div>
  )
}

/**
 * ClusterLoadPanel 展示集群综合负载与节点连接/流量分布：
 * 左侧环形仪表 + 三项构成读数，右侧 KPI、热点提示与可下钻节点分布。
 */
export function ClusterLoadPanel({
  view,
  onOpenNode,
}: {
  view: ClusterLoadView
  onOpenNode?: (node: ClusterLoadNode) => void
}) {
  const score = clampPercent(view.score)
  const quota = view.totals.quotaUsedPercent
  const bandwidthKnown = view.totals.bandwidthPeakBps > 0
  const bandwidthDetail = bandwidthKnown
    ? `近窗峰值 ${formatByteRate(view.totals.bandwidthPeakBps)}`
    : '暂无趋势采样'
  const connectionsDetail = view.hasConnectionData
    ? `跨节点按 用户+IP 去重 · 节点内合计 ${formatCount(view.totals.nodeConnections)}`
    : view.onlineSample === false
      ? '暂无在线样本'
      : '暂无在线 IP 遥测'
  const devicesDetail = view.hasDeviceData
    ? `跨节点按 用户+设备 去重 · 节点内合计 ${formatCount(view.totals.nodeDevices)}`
    : view.onlineSample === false
      ? '暂无在线样本'
      : '暂无在线设备遥测'
  const nodeDetail =
    view.totals.peakConnectionNode && view.totals.peakConnections > 0
      ? `峰值 ${view.totals.peakConnectionNode.label} · ${view.totals.activeNodes}/${view.totals.nodesTotal} 节点在线`
      : `${view.totals.activeNodes}/${view.totals.nodesTotal} 节点在线`
  const quotaDetail =
    view.totals.quotaTotalBytes > 0
      ? `已用 ${humanizeBytes(view.totals.quotaUsedBytes)} / ${humanizeBytes(view.totals.quotaTotalBytes)}`
      : '未设置流量配额'

  return (
    <section
      className="rt-mod rt-cl"
      data-level={view.level}
      aria-labelledby="cluster-load-heading"
    >
      <RuntimeModuleHead
        tab="LOAD"
        title="集群连接负载"
        id="cluster-load-heading"
        meta={
          view.hasData
            ? `${view.totals.activeNodes}/${view.totals.nodesTotal} 节点在线 · 综合指数 ${Math.round(view.score)}%`
            : '暂无流量与连接数据'
        }
      />
      <div className="rt-cl-body">
        <div className="rt-cl-score">
          <div
            className="rt-cl-gauge"
            role="img"
            aria-label={`集群综合负载指数 ${Math.round(view.score)}%，状态：${view.levelLabel}`}
          >
            <svg viewBox="0 0 120 120" aria-hidden="true">
              <circle className="rt-cl-gauge-track" cx="60" cy="60" r="52" />
              <circle
                className="rt-cl-gauge-fill"
                cx="60"
                cy="60"
                r="52"
                pathLength={100}
                strokeDasharray={`${score} ${100 - score}`}
                transform="rotate(-90 60 60)"
              />
            </svg>
            <span className="rt-cl-gauge-center">
              <strong>
                {Math.round(view.score)}
                <em>%</em>
              </strong>
              <small>综合负载</small>
            </span>
          </div>

          <div className="rt-cl-verdict">
            <div className="rt-cl-verdict-head">
              <span className={cn('cg-status', LEVEL_STATUS_CLASS[view.level])}>
                {view.levelLabel}
              </span>
              <span className="rt-cl-level-desc">{CLUSTER_LEVEL_DESCRIPTION[view.level]}</span>
            </div>
            <ul className="rt-cl-components" aria-label="综合负载构成">
              {componentList(view).map((component) => (
                <li
                  key={component.key}
                  className="rt-cl-comp"
                  data-tone={component.tone}
                  data-available={component.available}
                  title={`${component.label}：${component.detail}`}
                >
                  <span className="rt-cl-comp-head">
                    <span className="rt-cl-comp-label">{component.label}</span>
                    <strong className="rt-cl-comp-value">
                      {component.available ? `${formatComponentValue(component.value)}%` : '—'}
                    </strong>
                  </span>
                  <span className="rt-cl-comp-track" aria-hidden="true">
                    <i
                      style={
                        {
                          '--meter-value': `${component.available ? component.value : 0}%`,
                        } as CSSProperties
                      }
                    />
                  </span>
                  <span className="rt-cl-comp-detail">
                    {component.detail}
                    {component.available && component.dominant ? ' · 主导维度' : ''}
                  </span>
                </li>
              ))}
            </ul>
          </div>
        </div>

        <div className="rt-cl-side">
          <dl className="rt-cl-kpis">
            <div className="rt-cl-kpi">
              <dt>
                <ActivityIcon aria-hidden="true" />
                实时带宽
              </dt>
              <dd>{bandwidthKnown ? formatByteRate(view.totals.bandwidthBps) : '—'}</dd>
              <small title={bandwidthDetail}>{bandwidthDetail}</small>
            </div>
            <div className="rt-cl-kpi">
              <dt>
                <WaypointsIcon aria-hidden="true" />
                在线 IP
              </dt>
              <dd>{view.hasConnectionData ? formatCount(view.totals.connections) : '—'}</dd>
              <small title={connectionsDetail}>{connectionsDetail}</small>
            </div>
            <div className="rt-cl-kpi">
              <dt>
                <UsersRoundIcon aria-hidden="true" />
                在线设备
              </dt>
              <dd>{view.hasDeviceData ? formatCount(view.totals.devices) : '—'}</dd>
              <small title={devicesDetail}>{devicesDetail}</small>
            </div>
            <div className="rt-cl-kpi">
              <dt>
                <ArrowDownUpIcon aria-hidden="true" />
                单节点 IP
              </dt>
              <dd>
                {view.hasConnectionData
                  ? `均 ${formatMean(view.totals.meanConnections)} / 峰 ${formatCount(view.totals.peakConnections)}`
                  : '—'}
              </dd>
              <small title={nodeDetail}>{nodeDetail}</small>
            </div>
            <div className="rt-cl-kpi">
              <dt>
                <GaugeIcon aria-hidden="true" />
                配额使用率
              </dt>
              <dd>{quota !== null ? `${Math.round(quota)}%` : '—'}</dd>
              <small title={quotaDetail}>{quotaDetail}</small>
            </div>
          </dl>

          <HotspotBanner view={view} />
          <NodeDistribution view={view} onOpenNode={onOpenNode} />
        </div>
      </div>

      <p className="rt-note rt-cl-note">
        综合负载取「配额使用率 / 流量倾斜度 / 在线 IP
        倾斜度」中的最高压力值（木桶短板口径，缺失维度不参与；单节点集群倾斜度按 0 计）。
        倾斜度按各节点相对均衡分布的偏离折算；任一节点流量或在线 IP 占比超过 60%
        记为热点，状态至少为「偏高」。 实时带宽按所选趋势粒度折算为桶平均速率；在线 IP 跨节点按
        用户+IP 去重、在线设备跨节点按 用户+设备 去重，单节点读数为节点内去重计数，
        不将各节点数相加作为全局数；尚无新鲜在线样本时在线读数显示 —（暂无样本），不会当成真实 0。
      </p>
    </section>
  )
}
