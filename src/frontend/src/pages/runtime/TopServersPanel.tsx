import { useState, type CSSProperties } from 'react'
import { ServerIcon } from 'lucide-react'

import { formatByteRate, humanizeBytes } from '@/lib/format'
import { serverConnectionLabel } from '@/lib/server-state'
import { clampPercent, formatSharePercent } from './cluster-load'
import { anchorFromElement, anchorFromPointer, FloatingTip, type TipAnchor } from './FloatingTip'
import { RuntimeModuleHead } from './RuntimeModuleHead'
import type { TopServerRow, TopServersView } from './top-servers'

interface RowTipState {
  row: TopServerRow
  anchor: TipAnchor
}

const DONUT_GAP = 0.9

/** donutVisibleLength 计算单段环图/图例条可见长度（pathLength=100 单位），段间留细缝。 */
function donutVisibleLength(share: number, segmentCount: number): number {
  const length = clampPercent(share * 100)
  const gap = segmentCount > 1 ? Math.min(DONUT_GAP, length) : 0
  return Math.max(0, length - gap)
}

function Donut({
  view,
  activeKey,
  onActive,
}: {
  view: TopServersView
  activeKey: string | null
  onActive: (key: string | null) => void
}) {
  let cumulative = 0
  const offsets = view.donutSegments.map((segment) => {
    const start = cumulative
    cumulative += segment.share
    return start
  })
  const active = view.donutSegments.find((segment) => segment.key === activeKey) ?? null
  return (
    <div className="rt-ts-donut-wrap">
      <svg
        className="rt-ts-donut"
        viewBox="0 0 120 120"
        role="img"
        aria-label={`Top 服务器流量占比环图：榜首 ${formatSharePercent(view.topShare)}，前三合计 ${formatSharePercent(view.top3Share)}`}
      >
        <circle className="rt-ts-donut-track" cx="60" cy="60" r="46" />
        {view.donutSegments.map((segment, index) => {
          const visible = donutVisibleLength(segment.share, view.donutSegments.length)
          return (
            <circle
              key={segment.key}
              className={`rt-ts-donut-seg is-slot-${segment.colorSlot}`}
              cx="60"
              cy="60"
              r="46"
              pathLength={100}
              strokeDasharray={`${visible} ${Math.max(0, 100 - visible)}`}
              strokeDashoffset={-offsets[index] * 100}
              transform="rotate(-90 60 60)"
              data-active={activeKey === segment.key ? 'true' : undefined}
              onMouseEnter={() => onActive(segment.key)}
              onMouseLeave={() => onActive(null)}
            >
              <title>{`${segment.label}：${humanizeBytes(segment.value)}（${formatSharePercent(segment.share)}）`}</title>
            </circle>
          )
        })}
      </svg>
      <span className="rt-ts-donut-center">
        <small>{active ? active.label : '上榜合计'}</small>
        <strong>{active ? humanizeBytes(active.value) : humanizeBytes(view.total)}</strong>
        <em>
          {active
            ? `占比 ${formatSharePercent(active.share)}`
            : `榜首 ${formatSharePercent(view.topShare)}`}
        </em>
      </span>
    </div>
  )
}

/**
 * TopServersPanel 将「Top 服务器」从纯数字列表升级为图形化统计：
 * 左侧为上下行堆叠比例条（排名/名称/精确上下行/占比），右侧为 Top 5 + 其余占比环图；
 * 行 hover/focus 显示完整明细（含连接/状态/速率），点击沿用原有流量下钻弹窗。
 */
export function TopServersPanel({
  view,
  onOpenServer,
}: {
  view: TopServersView
  onOpenServer: (row: TopServerRow) => void
}) {
  const [tip, setTip] = useState<RowTipState | null>(null)
  const [activeSegment, setActiveSegment] = useState<string | null>(null)

  const clearTip = () => setTip(null)
  const showPointerTip = (row: TopServerRow, event: { clientX: number; clientY: number }) =>
    setTip({ row, anchor: anchorFromPointer(event) })
  const showFocusTip = (row: TopServerRow, element: Element) =>
    setTip({ row, anchor: anchorFromElement(element) })

  return (
    <section className="rt-mod rt-ts" aria-labelledby="top-servers-heading">
      <RuntimeModuleHead
        tab="TOP"
        title="Top 服务器"
        id="top-servers-heading"
        meta={view.hasData ? `本月实体口径 · ${view.count} 台` : '本月实体口径'}
      />
      {!view.hasData ? (
        <div className="rt-ts-empty" role="status">
          <span className="rt-ts-empty-icon" aria-hidden="true">
            <ServerIcon />
          </span>
          <div>
            <strong>暂无服务器流量记录</strong>
            <p>本月产生实体维度流量后，服务器将自动出现在榜单与占比图中。</p>
          </div>
        </div>
      ) : (
        <div className="rt-ts-body">
          <div className="rt-ts-list-wrap">
            <div className="rt-ts-legend" aria-hidden="true">
              <span>
                <i className="is-up" />
                上传
              </span>
              <span>
                <i className="is-down" />
                下载
              </span>
              <span className="rt-ts-legend-note">条形长度 = 相对榜首流量 · 占比 = 占上榜合计</span>
            </div>
            <div className="rt-ts-list">
              {view.rows.map((row) => (
                <button
                  key={row.serverId}
                  type="button"
                  className="rt-ts-row"
                  data-hot={row.rank === 1 ? 'true' : undefined}
                  onClick={() => onOpenServer(row)}
                  onMouseEnter={(event) => showPointerTip(row, event)}
                  onMouseMove={(event) => showPointerTip(row, event)}
                  onMouseLeave={clearTip}
                  onFocus={(event) => showFocusTip(row, event.currentTarget)}
                  onBlur={clearTip}
                  aria-label={`第 ${row.rank} 名 ${row.label}，上传 ${humanizeBytes(row.up)}，下载 ${humanizeBytes(row.down)}，合计 ${humanizeBytes(row.total)}，占上榜流量 ${formatSharePercent(row.share)}${row.connections !== null ? `，在线 IP ${row.connections}` : view.onlineSample === false ? '，在线 IP 暂无样本' : ''}${row.devices !== null ? `，在线设备 ${row.devices}` : view.onlineSample === false ? '，在线设备 暂无样本' : ''}。点击查看流量下钻`}
                >
                  <span className="rt-ts-rank" data-rank={row.rank}>
                    {String(row.rank).padStart(2, '0')}
                  </span>
                  <span className="rt-ts-name" title={row.label}>
                    {row.label}
                  </span>
                  <span className="rt-ts-bar" aria-hidden="true">
                    <span
                      className="rt-ts-bar-fill"
                      style={
                        {
                          '--bar-ratio': `${clampPercent(row.barRatio * 100)}%`,
                        } as CSSProperties
                      }
                    >
                      {row.up > 0 ? (
                        <span
                          className="is-up"
                          style={
                            {
                              '--seg': `${clampPercent(row.upShare * 100)}%`,
                            } as CSSProperties
                          }
                        />
                      ) : null}
                      {row.down > 0 ? (
                        <span
                          className="is-down"
                          style={
                            {
                              '--seg': `${clampPercent(row.downShare * 100)}%`,
                            } as CSSProperties
                          }
                        />
                      ) : null}
                    </span>
                  </span>
                  <span className="rt-ts-volume">
                    <span className="is-up">↑ {humanizeBytes(row.up)}</span>
                    <span className="is-down">↓ {humanizeBytes(row.down)}</span>
                  </span>
                  <span className="rt-ts-share" title="占上榜服务器流量合计">
                    {formatSharePercent(row.share)}
                  </span>
                </button>
              ))}
            </div>
          </div>

          <aside className="rt-ts-share-panel" aria-label="Top 服务器流量占比">
            <Donut view={view} activeKey={activeSegment} onActive={setActiveSegment} />
            <ul className="rt-ts-legend-list">
              {view.donutSegments.map((segment) => {
                const visible = donutVisibleLength(segment.share, view.donutSegments.length)
                return (
                  <li
                    key={segment.key}
                    className={`rt-ts-legend-item is-slot-${segment.colorSlot}`}
                    data-active={activeSegment === segment.key ? 'true' : undefined}
                    title={`${segment.label}：${humanizeBytes(segment.value)}（${formatSharePercent(segment.share)}）`}
                    onMouseEnter={() => setActiveSegment(segment.key)}
                    onMouseLeave={() => setActiveSegment(null)}
                  >
                    <i aria-hidden="true" />
                    <span className="rt-ts-legend-name">{segment.label}</span>
                    <strong>{formatSharePercent(segment.share)}</strong>
                    <em aria-hidden="true" style={{ width: `${visible}%` }} />
                  </li>
                )
              })}
            </ul>
            <p className="rt-ts-share-summary">
              榜首 {formatSharePercent(view.topShare)} · 前三合计{' '}
              {formatSharePercent(view.top3Share)}
            </p>
            <p className="rt-ts-share-note">
              占比 = 单节点上传+下载 ÷ 榜单内服务器本月实体流量合计；榜单固定 Top
              10，榜外节点不计入分母。
            </p>
          </aside>
        </div>
      )}

      {view.hasData ? (
        <p className="rt-note rt-ts-note">
          在线 IP / 在线设备为单节点读数（节点内分别按 用户+IP、用户+设备
          去重），不是跨节点全局数；勿将各节点相加作为全局数；暂无新鲜在线样本时在线列显示暂无样本/—。
        </p>
      ) : null}

      {tip ? (
        <FloatingTip x={tip.anchor.x} y={tip.anchor.y}>
          <div className="rt-tip-head">
            <strong>{tip.row.label}</strong>
            <span className="rt-tip-chip">#{tip.row.rank}</span>
          </div>
          <dl className="rt-tip-grid">
            <div>
              <dt>上传</dt>
              <dd>↑ {humanizeBytes(tip.row.up)}</dd>
            </div>
            <div>
              <dt>下载</dt>
              <dd>↓ {humanizeBytes(tip.row.down)}</dd>
            </div>
            <div>
              <dt>合计</dt>
              <dd>{humanizeBytes(tip.row.total)}</dd>
            </div>
            <div>
              <dt>占上榜流量</dt>
              <dd>{formatSharePercent(tip.row.share)}</dd>
            </div>
            <div>
              <dt>在线 IP</dt>
              <dd>
                {tip.row.connections !== null
                  ? `${tip.row.connections.toLocaleString('zh-CN')} 个（节点内去重）`
                  : view.onlineSample === false
                    ? '暂无在线样本'
                    : '暂无数据'}
              </dd>
            </div>
            <div>
              <dt>在线设备</dt>
              <dd>
                {tip.row.devices !== null
                  ? `${tip.row.devices.toLocaleString('zh-CN')} 台（节点内去重）`
                  : view.onlineSample === false
                    ? '暂无在线样本'
                    : '暂无数据'}
              </dd>
            </div>
            <div>
              <dt>节点状态</dt>
              <dd>
                {tip.row.connectionState ? serverConnectionLabel(tip.row.connectionState) : '未知'}
              </dd>
            </div>
            <div>
              <dt>当前速率</dt>
              <dd>{tip.row.rateBps !== null ? formatByteRate(tip.row.rateBps) : '—'}</dd>
            </div>
          </dl>
          <p className="rt-tip-foot">点击查看该服务器流量下钻</p>
        </FloatingTip>
      ) : null}
    </section>
  )
}
