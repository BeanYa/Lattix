// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import type { Chain, ChainHop, ChainStatsResponse, Server, XrayNode } from '@/lib/types'

import { ChainRow, type ChainRowProps } from './ChainRow'
import { buildChainStatsIndex } from './chain-stats'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

function hop(
  partial: Partial<ChainHop> & { id: number; seq: number; role: ChainHop['role'] },
): ChainHop {
  return {
    server_id: 1,
    server_alias: '节点',
    address: '',
    node_id: 0,
    status: 'active',
    error: '',
    forward_port: 443,
    portal_port: 0,
    ...partial,
  }
}

const chain: Chain = {
  id: 5,
  name: '一个非常长的链路名称用于验证展开区完整换行与摘要布局',
  status: 'active',
  error: '',
  created_at: '2026-12-15T19:00:32Z',
  hops: [
    hop({
      id: 51,
      seq: 0,
      role: 'entry',
      server_id: 1,
      server_alias: 'A',
      orchestration: {
        root_server_id: 1,
        active_server_id: 1,
        triggered: false,
        nodes: [
          {
            id: 1,
            kind: 'server',
            server_id: 1,
            alias: 'A',
            priority: 0,
            is_root: true,
            online: true,
            banned: false,
          },
          {
            id: 2,
            kind: 'server',
            server_id: 3,
            alias: '备用 C',
            priority: 0,
            online: false,
            banned: false,
          },
          {
            id: 3,
            kind: 'trigger',
            subject: 'self',
            action: 'ban_banned',
            priority: 0,
            online: false,
            banned: false,
          },
        ],
        edges: [
          { from: 1, to: 3 },
          { from: 3, to: 2 },
        ],
      },
      traffic: { raw_up: 100, raw_down: 200, effective_up: 150, effective_down: 300 },
    }),
    hop({ id: 52, seq: 1, role: 'exit', server_id: 2, server_alias: 'B', node_id: 4 }),
  ],
  service_node_id: 4,
  endpoint_id: 0,
  entry_port: 443,
  traffic_multiplier: '2.000',
  traffic: { raw_up: 545, raw_down: 2200, effective_up: 1100, effective_down: 4500 },
  published_revision_id: 1,
  desired_revision_id: 0,
  revision_forced: false,
  revision_tasks: [],
}

const standaloneNode: XrayNode = {
  id: 5,
  name: '独立直连节点',
  server_id: 5,
  server_alias: '直连服务器 E',
  protocol: 'vless',
  port: 8443,
  status: 'active',
  error: null,
  traffic: { up: 1024, down: 2048 },
  config_template: {} as XrayNode['config_template'],
  realized_config: null,
  created_at: '2026-12-14T10:00:00Z',
}

const servers = [
  { id: 1, connection_state: 'online', alias: '入口 A' },
  { id: 2, connection_state: 'online', alias: '出口 B' },
  { id: 3, connection_state: 'offline', alias: '备用 C' },
  { id: 5, connection_state: 'online', alias: '直连服务器 E' },
] as unknown as Server[]

const statsResponse: ChainStatsResponse = {
  chains: [
    {
      chain_id: 5,
      latency_ms: 64.5,
      segments: [
        {
          hop_id: 51,
          kind: 'tcp',
          target_address: '203.0.113.2',
          target_port: 443,
          latency_ms: 64.5,
          sampled_at: '2026-12-18T00:00:00Z',
        },
      ],
      today: { raw_up: 100, raw_down: 200, effective_up: 150, effective_down: 300 },
    },
  ],
  today_up: 150,
  today_down: 300,
}
const index = buildChainStatsIndex(statsResponse)

function props(overrides: Partial<ChainRowProps> = {}): ChainRowProps {
  return {
    entry: { kind: 'chain', id: 5, key: 'chain-5', createdAt: chain.created_at, chain },
    open: false,
    onToggle: vi.fn(),
    stats: index.byChain.get(5),
    statsLoaded: true,
    index,
    servers,
    nodes: [],
    timezone: '',
    unreachable: false,
    unreachableLabel: '大陆',
    retrying: null,
    onRetryChain: vi.fn(),
    onRetryNode: vi.fn(),
    onForcePublish: vi.fn(),
    onResetTraffic: vi.fn(),
    onTrafficHistory: vi.fn(),
    onShareChain: vi.fn(),
    onShareNode: vi.fn(),
    onEditChain: vi.fn(),
    onDeleteChain: vi.fn(),
    onDeleteNode: vi.fn(),
    ...overrides,
  }
}

let host: HTMLDivElement
let root: ReturnType<typeof createRoot>
beforeEach(() => {
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
})
afterEach(async () => {
  await act(async () => root.unmount())
  host.remove()
  document.body.innerHTML = ''
  vi.restoreAllMocks()
})

it('折叠态只渲染摘要；名称/箭头是唯一展开控件，读数和操作不触发展开', async () => {
  const base = props()
  await act(async () => root.render(<ChainRow {...base} />))
  const toggle = host.querySelector('button.cg-chain-row-toggle') as HTMLButtonElement
  expect(toggle.getAttribute('aria-expanded')).toBe('false')
  expect(toggle.getAttribute('aria-controls')).toBeNull()
  expect(toggle.textContent).toContain(chain.name)
  expect(host.textContent).toContain('入口 A → 出口 B')
  expect(host.querySelector('.cg-chain-row-path .cg-chain-tag')?.textContent).toBe('中转')
  expect(host.querySelector('.cg-chain-row-title .cg-chain-tag')).toBeNull()
  expect(host.textContent).toContain('备选 1')
  expect(host.textContent).toContain('65 ms')
  expect(host.textContent).toContain('今日负载')
  expect(host.textContent).toContain('累计上传 1.1 KB')
  expect(host.textContent).toContain('累计下载 4.4 KB')
  expect(host.querySelector('.cg-hop-flow')).toBeNull()
  expect(host.querySelector('.cg-hop-backups')).toBeNull()

  // 复制路径文本不展开
  const pathText = host.querySelector('.cg-chain-path-text') as HTMLElement
  await act(async () => pathText.click())
  expect(base.onToggle).not.toHaveBeenCalled()

  // 名称/箭头按钮展开
  await act(async () => toggle.click())
  expect(base.onToggle).toHaveBeenCalledTimes(1)
  expect(base.onToggle).toHaveBeenCalledWith('chain-5')

  // 桌面捷径不触发展开
  const trafficButton = host.querySelector('button[aria-label^="流量历史"]') as HTMLButtonElement
  await act(async () => trafficButton.click())
  expect(base.onTrafficHistory).toHaveBeenCalledWith(chain)
  expect(base.onToggle).toHaveBeenCalledTimes(1)
  const editButton = host.querySelector('button[aria-label^="编辑链路"]') as HTMLButtonElement
  await act(async () => editButton.click())
  expect(base.onEditChain).toHaveBeenCalledWith(chain)
  expect(base.onToggle).toHaveBeenCalledTimes(1)
})

it('展开后完整换行显示名称、主备逐行与用量；不再渲染遮挡堆叠', async () => {
  await act(async () => root.render(<ChainRow {...props({ open: true })} />))
  const article = host.querySelector('article.cg-chain-row') as HTMLElement
  expect(article.dataset.open).toBe('true')
  const toggle = host.querySelector('button.cg-chain-row-toggle') as HTMLButtonElement
  expect(toggle.getAttribute('aria-expanded')).toBe('true')
  expect(toggle.getAttribute('aria-controls')).toBe('chain-panel-chain-5')
  expect(host.querySelector('#chain-panel-chain-5')).not.toBeNull()
  expect(article.textContent).toContain(chain.name)
  expect(article.querySelectorAll('.cg-hop')).toHaveLength(2)
  expect(article.querySelector('.cg-hop-stack')).toBeNull()
  expect(article.querySelectorAll('.cg-hop-backup')).toHaveLength(1)
  expect(article.textContent).toContain('备用 C')
  expect(article.textContent).toContain('Agent 离线')
  expect(article.textContent).toContain('当前运行')
  expect(article.textContent).toContain('65 ms')
  expect(article.textContent).toContain('累计上传')
  expect(article.textContent).toContain('1.1 KB')
  expect(article.textContent).toContain('4.4 KB')
  expect(article.textContent).toContain('流量倍率 x2.000')
  expect(article.textContent).toContain('创建于')
})

it('失败链路提供重试捷径；更多菜单操作独立且不触发展开', async () => {
  const failedChain: Chain = {
    ...chain,
    status: 'failed',
    desired_revision_id: 2,
    hops: [chain.hops[0], { ...chain.hops[1], status: 'failed', error: '出口握手失败' }],
  }
  const base = props({
    entry: {
      kind: 'chain',
      id: 5,
      key: 'chain-5',
      createdAt: failedChain.created_at,
      chain: failedChain,
    },
    stats: undefined,
  })
  await act(async () => root.render(<ChainRow {...base} />))
  expect(host.textContent).toContain('重试链路')
  expect(host.textContent).toContain('出口握手失败')
  const retry = [...host.querySelectorAll('button')].find((button) =>
    button.textContent?.includes('重试链路'),
  ) as HTMLButtonElement
  await act(async () => retry.click())
  expect(base.onRetryChain).toHaveBeenCalledWith(failedChain)
  expect(base.onToggle).not.toHaveBeenCalled()

  const more = host.querySelector('button[aria-label^="更多操作"]') as HTMLButtonElement
  await act(async () => more.click())
  const menuItems = [...document.body.querySelectorAll('[role="menuitem"]')]
  expect(menuItems.some((item) => item.textContent?.includes('强制发布'))).toBe(true)
  expect(menuItems.some((item) => item.textContent?.includes('重置流量'))).toBe(true)
  expect(menuItems.some((item) => item.textContent?.includes('删除链路'))).toBe(true)
  const deleteItem = menuItems.find((item) => item.textContent?.includes('删除链路')) as HTMLElement
  await act(async () => deleteItem.click())
  expect(base.onDeleteChain).toHaveBeenCalledWith(failedChain)
  expect(base.onToggle).not.toHaveBeenCalled()
})

it('同号独立节点与链路隔离渲染：仅展示实际读数，展开结构独立', async () => {
  const onToggleChain = vi.fn()
  const onToggleNode = vi.fn()
  await act(async () => {
    root.render(
      <>
        <ChainRow {...props({ onToggle: onToggleChain })} />
        <ChainRow
          {...props({
            entry: {
              kind: 'node',
              id: 5,
              key: 'node-5',
              createdAt: standaloneNode.created_at,
              node: standaloneNode,
            },
            stats: undefined,
            onToggle: onToggleNode,
          })}
        />
      </>,
    )
  })
  const articles = [...host.querySelectorAll('article.cg-chain-row')]
  expect(articles).toHaveLength(2)
  const nodeArticle = articles.find(
    (article) => article.getAttribute('data-kind') === 'node',
  ) as HTMLElement
  expect(nodeArticle.textContent).toContain('独立节点')
  expect(nodeArticle.querySelector('.cg-chain-row-path .cg-chain-tag')?.textContent).toBe(
    '独立节点',
  )
  expect(nodeArticle.querySelector('.cg-chain-row-title .cg-chain-tag')).toBeNull()
  expect(nodeArticle.textContent).toContain('直连服务器 E')
  expect(nodeArticle.textContent).toContain('累计上传 1.0 KB')
  expect(nodeArticle.textContent).toContain('累计下载 2.0 KB')
  expect(nodeArticle.textContent).not.toContain('段延迟')
  expect(nodeArticle.textContent).not.toContain('今日负载')
  expect(nodeArticle.textContent).not.toContain('流量倍率')

  const toggles = host.querySelectorAll('button.cg-chain-row-toggle')
  await act(async () => (toggles[0] as HTMLButtonElement).click())
  await act(async () => (toggles[1] as HTMLButtonElement).click())
  expect(onToggleChain).toHaveBeenCalledWith('chain-5')
  expect(onToggleNode).toHaveBeenCalledWith('node-5')

  // 展开独立节点，仅出现直连服务器与累计用量，不渲染链路拓扑/倍率
  await act(async () => {
    root.render(
      <ChainRow
        {...props({
          entry: {
            kind: 'node',
            id: 5,
            key: 'node-5',
            createdAt: standaloneNode.created_at,
            node: standaloneNode,
          },
          stats: undefined,
          open: true,
        })}
      />,
    )
  })
  expect(host.querySelectorAll('.cg-hop-flow')).toHaveLength(0)
  expect(host.textContent).toContain('直连服务器')
  expect(host.textContent).toContain('Agent 在线')
  expect(host.textContent).toContain('累计上传')
  expect(host.textContent).toContain('1.0 KB')
  expect(host.querySelector('.cg-chain-traffic-multiplier')).toBeNull()
})

it('统计数据缺失时显示 — 而不是 0，独立节点缺失累计也显示 —', async () => {
  await act(async () => {
    root.render(
      <ChainRow
        {...props({
          stats: undefined,
          statsLoaded: false,
        })}
      />,
    )
  })
  const muted = [...host.querySelectorAll('.cg-chain-stat-value.is-muted')]
  expect(muted.length).toBeGreaterThanOrEqual(2)
  for (const node of muted) expect(node.textContent).toBe('—')
  expect(host.textContent).not.toContain('0 B')
})

it('主选 + 4 台备选不截断；末位备选当前运行时前卡名称、角色、状态可见且候选不重复', async () => {
  const multiChain: Chain = {
    ...chain,
    id: 55,
    name: '四备选示例链路 55',
    hops: [
      hop({
        id: 551,
        seq: 0,
        role: 'entry',
        server_id: 55,
        server_alias: '末位备选节点 B4',
        orchestration: {
          root_server_id: 1,
          active_server_id: 55,
          triggered: true,
          nodes: [
            {
              id: 1,
              kind: 'server',
              server_id: 1,
              alias: '主选节点 01',
              priority: 0,
              is_root: true,
              online: true,
              banned: false,
            },
            ...Array.from({ length: 4 }, (_, index) => {
              const triggerId = 10 + index
              const serverId = 52 + index
              return [
                {
                  id: triggerId,
                  kind: 'trigger' as const,
                  subject: 'self' as const,
                  action: 'ban_banned' as const,
                  priority: 0,
                  online: false,
                  banned: false,
                },
                {
                  id: 20 + index,
                  kind: 'server' as const,
                  server_id: serverId,
                  alias:
                    serverId === 55
                      ? '末位备选节点 B4'
                      : ['备选节点 B1', '备选节点 B2', '备选节点 B3'][index],
                  priority: 0,
                  online: serverId !== 54,
                  banned: serverId === 53,
                  active: serverId === 55,
                },
              ]
            }).flat(),
          ],
          edges: [
            ...Array.from({ length: 4 }, (_, index) => [
              { from: 1, to: 10 + index },
              { from: 10 + index, to: 20 + index },
            ]).flat(),
          ],
        },
      }),
      hop({ id: 552, seq: 1, role: 'exit', server_id: 2, server_alias: '出口节点 55', node_id: 5 }),
    ],
  }
  const multiServers = [
    ...servers,
    { id: 52, connection_state: 'online', alias: '备选节点 B1' },
    { id: 53, connection_state: 'online', alias: '备选节点 B2' },
    { id: 54, connection_state: 'offline', alias: '备选节点 B3' },
    { id: 55, connection_state: 'online', alias: '末位备选节点 B4' },
  ] as unknown as Server[]
  await act(async () => {
    root.render(
      <ChainRow
        {...props({
          entry: {
            kind: 'chain',
            id: 55,
            key: 'chain-55',
            createdAt: multiChain.created_at,
            chain: multiChain,
          },
          open: true,
          servers: multiServers,
          stats: undefined,
        })}
      />,
    )
  })
  const article = host.querySelector('article.cg-chain-row') as HTMLElement
  // 末位备选当前运行：前卡展示名称/角色/Agent 状态。
  const frontCard = article.querySelector('.cg-hop') as HTMLElement
  expect(frontCard.textContent).toContain('末位备选节点 B4')
  expect(frontCard.textContent).toContain('当前运行')
  expect(frontCard.textContent).toContain('备选')
  expect(frontCard.textContent).toContain('Agent 在线')
  // 其余 4 台候选逐行展示且不截断：主选 + B1 + B2 + B3。
  const candidates = [...article.querySelectorAll('.cg-hop-backup')]
  expect(candidates).toHaveLength(4)
  const candidateText = candidates.map(
    (item) => item.textContent?.replace(/\s+/g, ' ').trim() ?? '',
  )
  expect(candidateText[0]).toContain('主选节点 01')
  expect(candidateText[0]).toContain('主选')
  expect(candidateText[1]).toContain('备选节点 B1')
  expect(candidateText[2]).toContain('备选节点 B2')
  expect(candidateText[2]).toContain('被 ban（不可用）')
  expect(candidateText[3]).toContain('备选节点 B3')
  expect(candidateText[3]).toContain('Agent 离线')
  expect(candidateText.join(' ')).not.toContain('末位备选节点 B4')
  const topologyText = article.querySelector('.cg-hop-flow')?.textContent ?? ''
  for (const name of [
    '主选节点 01',
    '备选节点 B1',
    '备选节点 B2',
    '备选节点 B3',
    '末位备选节点 B4',
  ]) {
    expect(topologyText.split(name).length - 1).toBe(1)
  }
})

it('展开后摘要错误/降级说明不重复：只在展开区出现一次', async () => {
  const degraded: Chain = {
    ...chain,
    id: 56,
    name: '降级说明不重复示例',
    status: 'degraded',
    endpoint_status: 'applying',
  }
  const base = props({
    entry: {
      kind: 'chain',
      id: 56,
      key: 'chain-56',
      createdAt: degraded.created_at,
      chain: degraded,
    },
    stats: undefined,
  })
  await act(async () => root.render(<ChainRow {...base} />))
  expect(host.querySelectorAll('.cg-chain-row-reason')).toHaveLength(1)
  expect(host.textContent?.split('共享入口部署中，已发布链路仍保留').length - 1).toBe(1)

  await act(async () => root.render(<ChainRow {...base} open />))
  expect(host.querySelectorAll('.cg-chain-row-reason')).toHaveLength(0)
  expect(host.textContent?.split('共享入口部署中，已发布链路仍保留').length - 1).toBe(1)
  const failed: Chain = {
    ...chain,
    id: 57,
    status: 'failed',
    error: '第 2 跳部署失败：示例错误：握手超时',
    hops: [chain.hops[0], { ...chain.hops[1], status: 'failed', error: '示例错误：握手超时' }],
  }
  await act(async () =>
    root.render(
      <ChainRow
        {...props({
          entry: {
            kind: 'chain',
            id: 57,
            key: 'chain-57',
            createdAt: failed.created_at,
            chain: failed,
          },
          open: true,
          stats: undefined,
        })}
      />,
    ),
  )
  expect(host.querySelectorAll('.cg-chain-row-reason')).toHaveLength(0)
  expect(host.textContent?.split('第 2 跳部署失败：示例错误：握手超时').length - 1).toBe(1)
})

it('当前运行唯一：接口 active 字段与当前跳不一致时只在当前前卡标注一次', async () => {
  const inconsistent: Chain = {
    ...chain,
    id: 58,
    name: '当前运行唯一示例',
    hops: [
      hop({
        id: 581,
        seq: 0,
        role: 'entry',
        server_id: 52,
        server_alias: '当前跳备选 52',
        orchestration: {
          root_server_id: 1,
          // 模拟不一致：字段仍指向根服务器，但当前跳 server_id=52 才是数据契约的当前运行。
          active_server_id: 1,
          triggered: true,
          nodes: [
            {
              id: 1,
              kind: 'server',
              server_id: 1,
              alias: '主选节点 01',
              priority: 0,
              is_root: true,
              online: true,
              banned: false,
              active: true,
            },
            {
              id: 2,
              kind: 'trigger',
              subject: 'self',
              action: 'ban_banned',
              priority: 0,
              online: false,
              banned: false,
            },
            {
              id: 3,
              kind: 'server',
              server_id: 52,
              alias: '当前跳备选 52',
              priority: 0,
              online: true,
              banned: false,
              active: false,
            },
          ],
          edges: [
            { from: 1, to: 2 },
            { from: 2, to: 3 },
          ],
        },
      }),
      hop({ id: 582, seq: 1, role: 'exit', server_id: 2, server_alias: '出口节点', node_id: 5 }),
    ],
  }
  await act(async () =>
    root.render(
      <ChainRow
        {...props({
          entry: {
            kind: 'chain',
            id: 58,
            key: 'chain-58',
            createdAt: inconsistent.created_at,
            chain: inconsistent,
          },
          open: true,
          stats: undefined,
          servers: [
            ...servers,
            { id: 52, connection_state: 'online', alias: '当前跳备选 52' },
          ] as unknown as Server[],
        })}
      />,
    ),
  )
  const topology = host.querySelector('.cg-hop-flow') as HTMLElement
  expect(topology.textContent?.split('当前运行').length - 1).toBe(1)
  const frontCard = host.querySelector('.cg-hop') as HTMLElement
  expect(frontCard.textContent).toContain('当前跳备选 52')
  expect(frontCard.textContent).toContain('备选 · 当前运行')
  const candidates = [...host.querySelectorAll('.cg-hop-backup')]
  expect(candidates).toHaveLength(1)
  expect(candidates[0].textContent).toContain('主选节点 01')
  expect(candidates[0].textContent).not.toContain('当前运行')
})
