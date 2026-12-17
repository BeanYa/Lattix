import type { ReactNode } from 'react'

import { isServerUpdating } from '@/lib/server-state'
import type { ChainOrchestration, Server } from '@/lib/types'

import { buildHopBackupCandidates } from './hop-backups'

/**
 * 链路展开区的主备候选列表：当前跳服务器由前卡展示，其余候选按行列出，
 * 不再使用遮挡式叠卡；状态以文字表达（当前运行、主选/备选、Agent 状态、被 ban）。
 */
export function HopBackups({
  orchestration,
  servers = [],
  currentServerId,
  children,
}: {
  orchestration?: ChainOrchestration
  servers?: Pick<Server, 'id' | 'connection_state'>[]
  currentServerId?: number
  children: ReactNode
}) {
  const candidates = buildHopBackupCandidates(orchestration, currentServerId)
  if (candidates.length === 0) return <>{children}</>
  const updatingIDs = new Set(servers.filter(isServerUpdating).map((server) => server.id))
  return (
    <div className="cg-hop-group">
      {children}
      <ul className="cg-hop-backups" aria-label="该跳主备节点">
        {candidates.map(({ node, isRoot, backupIndex, active }) => {
          const serverUpdating = node.server_id ? updatingIDs.has(node.server_id) : false
          const external = node.kind_of_server === 'external'
          const statusClass = serverUpdating ? 'is-blue' : node.online ? 'is-lime' : 'is-red'
          return (
            <li
              key={node.id}
              className="cg-hop-backup"
              data-root={isRoot || undefined}
              data-active={active || undefined}
            >
              <span className="cg-hop-backup-index" aria-hidden="true">
                {isRoot ? 'R' : `B${backupIndex}`}
              </span>
              <span className="cg-hop-backup-role">
                {isRoot ? '主选' : '备选'}
                {active ? ' · 当前运行' : ''}
              </span>
              <strong className="cg-hop-backup-name" title={node.alias || undefined}>
                {node.alias || `#${node.server_id}`}
              </strong>
              <span className="cg-hop-backup-meta">
                {node.address ? <span>{node.address}</span> : null}
                {node.listen_port ? <span>端口 {node.listen_port}</span> : null}
                {external ? (
                  <span className="cg-hop-external" title="外部直链节点没有 Agent，仅作链路出口">
                    未托管
                  </span>
                ) : (
                  <span className={statusClass}>
                    {serverUpdating ? 'Agent 更新中' : node.online ? 'Agent 在线' : 'Agent 离线'}
                  </span>
                )}
                {node.banned ? (
                  <span className="cg-hop-backup-banned">被 ban（不可用）</span>
                ) : null}
              </span>
            </li>
          )
        })}
      </ul>
    </div>
  )
}
