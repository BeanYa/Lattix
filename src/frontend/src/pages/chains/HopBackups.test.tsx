// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, expect, it } from 'vitest'

import type { ChainOrchestration, Server } from '@/lib/types'
import { HopBackups } from './HopBackups'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })
const container = document.createElement('div')
document.body.append(container)
const root = createRoot(container)
afterEach(() => {
  act(() => root.render(null))
})

const orchestration: ChainOrchestration = {
  root_server_id: 1,
  active_server_id: 2,
  triggered: true,
  nodes: [
    {
      id: 10,
      kind: 'server',
      server_id: 1,
      alias: 'A1 主选',
      priority: 0,
      is_root: true,
      online: true,
      banned: false,
    },
    {
      id: 11,
      kind: 'trigger',
      subject: 'self',
      action: 'ban_banned',
      priority: 0,
      online: false,
      banned: false,
    },
    {
      id: 12,
      kind: 'server',
      server_id: 2,
      alias: 'A2 当前',
      priority: 0,
      online: true,
      banned: false,
      active: true,
    },
    {
      id: 13,
      kind: 'trigger',
      subject: 'self',
      action: 'ban_banned',
      priority: 0,
      online: false,
      banned: false,
    },
    {
      id: 14,
      kind: 'server',
      server_id: 3,
      alias: 'A3 备选',
      priority: 0,
      online: false,
      banned: true,
      address: '203.0.113.3',
      listen_port: 8443,
    },
    {
      id: 15,
      kind: 'trigger',
      subject: 'self',
      action: 'ban_banned',
      priority: 0,
      online: false,
      banned: false,
    },
    {
      id: 16,
      kind: 'server',
      server_id: 4,
      alias: 'A4 外部',
      priority: 0,
      online: false,
      banned: false,
      kind_of_server: 'external',
    },
  ],
  edges: [
    { from: 10, to: 11 },
    { from: 11, to: 12 },
    { from: 12, to: 13 },
    { from: 13, to: 14 },
    { from: 14, to: 15 },
    { from: 15, to: 16 },
  ],
}

const front = <div className="cg-hop">A2 当前服务器卡片</div>

it('主备按所属跳逐行展示，排除当前前卡、不重叠遮挡，并带文字状态', async () => {
  await act(async () => {
    root.render(
      <HopBackups
        orchestration={orchestration}
        currentServerId={2}
        servers={[{ id: 3, connection_state: 'updating' } as Server]}
      >
        {front}
      </HopBackups>,
    )
  })
  expect(container.querySelector('.cg-hop-group')).not.toBeNull()
  expect(container.querySelector('.cg-hop-stack')).toBeNull()
  expect(container.querySelectorAll('.cg-hop-backup')).toHaveLength(3)
  const items = [...container.querySelectorAll('.cg-hop-backup')]
  expect(items[0].textContent).toContain('主选')
  expect(items[0].textContent).toContain('A1 主选')
  expect(items.some((item) => item.textContent?.includes('A2 当前'))).toBe(false)
  const backup = items.find((item) => item.textContent?.includes('A3 备选'))
  expect(backup?.textContent).toContain('备选')
  expect(backup?.textContent).toContain('203.0.113.3')
  expect(backup?.textContent).toContain('端口 8443')
  expect(backup?.textContent).toContain('Agent 更新中')
  expect(backup?.textContent).toContain('被 ban（不可用）')
  const external = items.find((item) => item.textContent?.includes('A4 外部'))
  expect(external?.textContent).toContain('未托管')
  expect(external?.textContent).not.toContain('Agent 离线')
  expect(container.querySelector('[aria-label="该跳主备节点"]')).not.toBeNull()
})

it('未配置编排或无其他候选时保持原卡片，不额外渲染列表', async () => {
  await act(async () => {
    root.render(<HopBackups>{front}</HopBackups>)
  })
  expect(container.querySelector('.cg-hop')?.textContent).toContain('A2 当前服务器卡片')
  expect(container.querySelector('.cg-hop-backups')).toBeNull()

  await act(async () => {
    root.render(
      <HopBackups
        orchestration={{
          ...orchestration,
          nodes: orchestration.nodes.filter((node) => node.kind === 'server' && node.is_root),
          edges: [],
        }}
        currentServerId={1}
      >
        {front}
      </HopBackups>,
    )
  })
  expect(container.querySelector('.cg-hop-backups')).toBeNull()
})
