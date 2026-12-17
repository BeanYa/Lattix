// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import type { Chain, ChainHop, ChainStatsResponse, Server, XrayNode } from '@/lib/types'

import Chains from './Chains'
import { resetChainViewRestoreStateForTests } from './chains/chain-view-session'

const mocks = vi.hoisted(() => ({
  location: '/network/chains',
  search: '',
  navigate: vi.fn(),
  confirm: vi.fn(async () => true),
  poll: null as null | ((silent?: boolean, signal?: AbortSignal) => Promise<boolean | void>),
}))
vi.mock('wouter', () => ({
  useLocation: () => [mocks.location, mocks.navigate],
  useSearch: () => mocks.search,
}))
vi.mock('@/lib/use-polling', async () => {
  const { useEffect } = await import('react')
  return {
    usePolling: (load: (silent?: boolean, signal?: AbortSignal) => Promise<boolean | void>) => {
      mocks.poll = load
      useEffect(() => {
        void load()
      }, [load])
    },
  }
})
vi.mock('@/lib/app-dialog', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/app-dialog')>()),
  useAppDialog: () => ({ confirm: mocks.confirm, notify: vi.fn() }),
}))
vi.mock('@/lib/operation-progress-context', () => ({
  useOperationProgress: () => ({ showOperation: vi.fn() }),
}))
vi.mock('@/lib/timezone', () => ({
  useTimezone: () => ({ timezone: '', refresh: vi.fn() }),
}))

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

function hop(
  partial: Partial<ChainHop> & { id: number; seq: number; role: ChainHop['role'] },
): ChainHop {
  return {
    server_id: 1,
    server_alias: '服务器',
    address: '',
    node_id: 0,
    status: 'active',
    error: '',
    forward_port: 443,
    portal_port: 0,
    ...partial,
  }
}

function makeChain(partial: Partial<Chain> & { id: number }): Chain {
  return {
    name: `链路 ${partial.id}`,
    status: 'active',
    error: '',
    created_at: '2026-12-15T10:00:00Z',
    hops: [
      hop({ id: 100 + partial.id, seq: 0, role: 'entry', server_alias: `入口 ${partial.id}` }),
      hop({
        id: 200 + partial.id,
        seq: 1,
        role: 'exit',
        server_id: 2,
        server_alias: `出口 ${partial.id}`,
        node_id: 2,
      }),
    ],
    service_node_id: 0,
    endpoint_id: 0,
    entry_port: 443,
    traffic_multiplier: '1.000',
    traffic: { raw_up: 1000, raw_down: 2000, effective_up: 1000, effective_down: 2000 },
    published_revision_id: 1,
    desired_revision_id: 0,
    revision_forced: false,
    revision_tasks: [],
    ...partial,
  }
}

function makeNode(partial: Partial<XrayNode> & { id: number }): XrayNode {
  return {
    name: `节点 ${partial.id}`,
    server_id: 3,
    server_alias: `直连服务器 ${partial.id}`,
    protocol: 'vless',
    port: 8443,
    status: 'active',
    error: null,
    traffic: { up: 1024, down: 2048 },
    config_template: {} as XrayNode['config_template'],
    realized_config: null,
    created_at: '2026-12-15T11:00:00Z',
    ...partial,
  }
}

const alphaChain = makeChain({
  id: 7,
  name: 'Alpha 中转',
  created_at: '2026-12-15T12:00:00Z',
})
const betaChain = makeChain({
  id: 8,
  name: 'Beta 直连',
  created_at: '2026-12-15T10:00:00Z',
  hops: [hop({ id: 108, seq: 0, role: 'entry', server_alias: 'Beta 服务器' })],
})
const sameIdNode = makeNode({
  id: 7,
  name: '同号独立节点',
  created_at: '2026-12-15T11:00:00Z',
})
const relayExitNode = makeNode({
  id: 2,
  name: '中转出口节点',
  server_id: 2,
  created_at: '2026-12-15T13:00:00Z',
})
const servers = [
  { id: 1, alias: '入口服务器', connection_state: 'online' },
  { id: 2, alias: '出口服务器', connection_state: 'online' },
  { id: 3, alias: '直连服务器', connection_state: 'online' },
] as unknown as Server[]
const stats: ChainStatsResponse = {
  chains: [
    {
      chain_id: 7,
      latency_ms: 64.5,
      segments: [],
      today: { raw_up: 10, raw_down: 20, effective_up: 10, effective_down: 20 },
    },
    {
      chain_id: 8,
      latency_ms: null,
      segments: [],
      today: { raw_up: 5, raw_down: 5, effective_up: 5, effective_down: 5 },
    },
  ],
  today_up: 15,
  today_down: 25,
}

let host: HTMLDivElement
let root: ReturnType<typeof createRoot>
const scrollIntoView = vi.fn()

function mockData(options?: {
  chains?: Chain[]
  nodes?: XrayNode[]
  servers?: Server[]
  stats?: ChainStatsResponse
}) {
  vi.spyOn(api, 'chains').mockResolvedValue(options?.chains ?? [alphaChain, betaChain])
  vi.spyOn(api, 'nodes').mockResolvedValue(options?.nodes ?? [sameIdNode, relayExitNode])
  vi.spyOn(api, 'servers').mockResolvedValue(options?.servers ?? servers)
  vi.spyOn(api, 'chainStats').mockResolvedValue(options?.stats ?? stats)
  vi.spyOn(api, 'settings').mockResolvedValue({
    catalog_probe_region: { province: '广东', city: '深圳' },
  } as Awaited<ReturnType<typeof api.settings>>)
  vi.spyOn(api, 'orchestrationTemplates').mockResolvedValue([])
}

async function flush(ms = 20) {
  await act(async () => {
    await Promise.resolve()
    await new Promise((resolve) => setTimeout(resolve, ms))
  })
}

async function renderChains() {
  await act(async () => root.render(<Chains />))
  await flush()
}

function articleFor(kind: 'chain' | 'node', id: number): HTMLElement {
  const article = document.getElementById(`chain-entry-${kind}-${id}`)
  expect(article, `missing ${kind}-${id}`).not.toBeNull()
  return article as HTMLElement
}

function toggleFor(kind: 'chain' | 'node', id: number): HTMLButtonElement {
  return articleFor(kind, id).querySelector('button.cg-chain-row-toggle') as HTMLButtonElement
}

function pill(label: string): HTMLButtonElement {
  const match = [...host.querySelectorAll<HTMLButtonElement>('.cg-filter-pill')].find((button) =>
    button.textContent?.startsWith(label),
  )
  expect(match, `missing filter ${label}`).toBeTruthy()
  return match as HTMLButtonElement
}

function buttonByText(scope: ParentNode, label: string): HTMLButtonElement {
  const match = [...scope.querySelectorAll<HTMLButtonElement>('button')].find((button) =>
    button.textContent?.includes(label),
  )
  expect(match, `missing button ${label}`).toBeTruthy()
  return match as HTMLButtonElement
}

async function setSearch(value: string) {
  const input = host.querySelector('input[type="search"]') as HTMLInputElement
  const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value')?.set
  await act(async () => {
    setter?.call(input, value)
    input.dispatchEvent(new Event('input', { bubbles: true }))
  })
}

async function poll() {
  await act(async () => {
    await mocks.poll?.(false)
  })
  await flush()
}

beforeEach(() => {
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
  mocks.location = '/network/chains'
  mocks.search = ''
  mocks.navigate.mockClear()
  mocks.confirm.mockClear()
  mocks.confirm.mockResolvedValue(true)
  mocks.poll = null
  scrollIntoView.mockClear()
  Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', {
    configurable: true,
    value: scrollIntoView,
  })
  window.sessionStorage.clear()
  resetChainViewRestoreStateForTests()
  mockData()
})
afterEach(async () => {
  await act(async () => root.unmount())
  host.remove()
  document.body.innerHTML = ''
  window.sessionStorage.clear()
  resetChainViewRestoreStateForTests()
  vi.restoreAllMocks()
})

it('统一列表沿用详情 entries/计数（含独立节点），并按对象类型隔离同号展开状态', async () => {
  await renderChains()
  const articles = [...host.querySelectorAll('article.cg-chain-row')]
  expect(articles).toHaveLength(3)
  expect(host.textContent).toContain('Alpha 中转')
  expect(host.textContent).toContain('Beta 直连')
  expect(host.textContent).toContain('同号独立节点')
  expect(host.textContent).not.toContain('中转出口节点')
  expect(pill('全部').textContent).toContain('3')
  expect(pill('正常').textContent).toContain('3')
  expect(pill('中转').textContent).toContain('1')
  expect(pill('直连').textContent).toContain('2')
  expect(host.textContent).toContain('链路今日负载（不含独立节点）')
  expect(host.textContent).toContain('40 B')

  await act(async () => toggleFor('node', 7).click())
  expect(articleFor('node', 7).dataset.open).toBe('true')
  expect(toggleFor('chain', 7).getAttribute('aria-expanded')).toBe('false')
  await act(async () => toggleFor('chain', 7).click())
  expect(articleFor('chain', 7).dataset.open).toBe('true')
  expect(articleFor('node', 7).dataset.open).toBe('true')
  await act(async () => toggleFor('node', 7).click())
  expect(articleFor('chain', 7).dataset.open).toBe('true')
  expect(toggleFor('node', 7).getAttribute('aria-expanded')).toBe('false')
})

it('筛选与批量展开/收起只影响当前可见结果；隐藏再恢复仍保留展开状态', async () => {
  await renderChains()
  await act(async () => toggleFor('chain', 7).click())
  expect(articleFor('chain', 7).dataset.open).toBe('true')

  // 搜索隐藏后恢复：状态保持
  await setSearch('Beta')
  expect(document.getElementById('chain-entry-chain-7')).toBeNull()
  expect(document.getElementById('chain-entry-chain-8')).not.toBeNull()
  await setSearch('')
  expect(articleFor('chain', 7).dataset.open).toBe('true')

  // 筛选直连：Alpha 隐藏；展开当前结果只展开可见的 Beta 与同号节点
  await act(async () => pill('直连').click())
  expect(document.getElementById('chain-entry-chain-7')).toBeNull()
  expect(articleFor('chain', 8).dataset.open).toBeUndefined()
  await act(async () => buttonByText(host, '展开当前结果').click())
  expect(articleFor('chain', 8).dataset.open).toBe('true')
  expect(articleFor('node', 7).dataset.open).toBe('true')
  await act(async () => buttonByText(host, '收起当前结果').click())
  expect(articleFor('chain', 8).dataset.open).toBeUndefined()
  expect(articleFor('node', 7).dataset.open).toBeUndefined()

  // 恢复全部：隐藏的 Alpha 仍保持展开
  await act(async () => pill('全部').click())
  expect(articleFor('chain', 7).dataset.open).toBe('true')
  expect(articleFor('chain', 8).dataset.open).toBeUndefined()

  // 再全部展开/收起当前结果
  await act(async () => buttonByText(host, '展开当前结果').click())
  expect(articleFor('chain', 7).dataset.open).toBe('true')
  expect(articleFor('chain', 8).dataset.open).toBe('true')
  expect(articleFor('node', 7).dataset.open).toBe('true')
  await act(async () => buttonByText(host, '收起当前结果').click())
  for (const article of host.querySelectorAll('article.cg-chain-row')) {
    expect(article.getAttribute('data-open')).toBeNull()
  }

  // 无结果空态提供清除筛选
  await setSearch('没有任何匹配')
  expect(host.textContent).toContain('未找到匹配的链路')
  await act(async () => buttonByText(host, '清除搜索与筛选').click())
  expect(host.textContent).toContain('Alpha 中转')
})

it('深链：数字 sel 只匹配链路不回退同号节点，节点路径匹配独立节点且不改写无关参数', async () => {
  mocks.search = '?sel=7&keep=1&tab=details'
  await renderChains()
  expect(articleFor('chain', 7).dataset.open).toBe('true')
  expect(articleFor('node', 7).dataset.open).toBeUndefined()
  expect(host.textContent).not.toContain('是链路出口节点')
  expect(mocks.navigate).not.toHaveBeenCalled()

  await act(async () => root.unmount())
  root = createRoot(host)
  host.innerHTML = ''
  mocks.location = '/network/chains'
  mocks.search = '?sel=99'
  mockData({
    nodes: [sameIdNode, relayExitNode, makeNode({ id: 99, name: '同号节点 99' })],
  })
  await renderChains()
  expect(articleFor('node', 99).dataset.open).toBeUndefined()
  expect(host.textContent).toContain('链路 #99 不存在或已删除')
  expect(host.textContent).toContain('同号节点 99')

  await act(async () => root.unmount())
  root = createRoot(host)
  host.innerHTML = ''
  mocks.location = '/network/nodes/7'
  mocks.search = '?keep=1'
  mockData()
  await renderChains()
  expect(articleFor('node', 7).dataset.open).toBe('true')
  expect(articleFor('chain', 7).dataset.open).toBeUndefined()

  // 指向中转出口节点时提示属于链路出口
  await act(async () => root.unmount())
  root = createRoot(host)
  host.innerHTML = ''
  mocks.location = '/network/nodes/2'
  mocks.search = ''
  mockData()
  await renderChains()
  expect(host.textContent).toContain('节点 #2 是链路出口节点')
})

it('深链首次有效载入只定位一次；手动收起后轮询不重开，刷新保留其他展开与焦点', async () => {
  mocks.location = '/network/chains/7'
  await renderChains()
  await flush()
  expect(articleFor('chain', 7).dataset.open).toBe('true')
  expect(scrollIntoView).toHaveBeenCalled()

  // 手动收起
  await act(async () => toggleFor('chain', 7).click())
  expect(articleFor('chain', 7).dataset.open).toBeUndefined()
  const scrollCalls = scrollIntoView.mock.calls.length
  await poll()
  expect(articleFor('chain', 7).dataset.open).toBeUndefined()
  expect(scrollIntoView.mock.calls.length).toBe(scrollCalls)

  // 手动展开另一条并聚焦按钮；轮询刷新不应重置展开或焦点
  const toggle8 = toggleFor('chain', 8)
  await act(async () => toggle8.click())
  toggle8.focus()
  expect(document.activeElement).toBe(toggle8)
  await poll()
  expect(articleFor('chain', 8).dataset.open).toBe('true')
  expect(articleFor('chain', 7).dataset.open).toBeUndefined()
  expect(document.activeElement).toBe(toggle8)
  // 展开状态按对象 key 缓存于会话存储，供刷新恢复
  const stored = JSON.parse(window.sessionStorage.getItem('lattix.chains.view.v1') ?? '{}') as {
    open?: string[]
  }
  expect(stored.open).toEqual(['chain-8'])
})

it('仅真实刷新链路页时从有界会话状态恢复展开；普通访问与 SPA 再进入不串状态', async () => {
  const original = Object.getOwnPropertyDescriptor(performance, 'getEntriesByType')
  const seedSession = () => {
    window.sessionStorage.setItem(
      'lattix.chains.view.v1',
      JSON.stringify({ open: ['chain-7'], scrollTop: 0, savedAt: Date.now() }),
    )
  }
  const setNavigation = (type: string, name: string) => {
    Object.defineProperty(performance, 'getEntriesByType', {
      configurable: true,
      value: () => [{ type, name }],
    })
  }
  const remount = async () => {
    await act(async () => root.unmount())
    root = createRoot(host)
    host.innerHTML = ''
  }
  try {
    // 1) 真实刷新链路页：恢复
    setNavigation('reload', 'http://localhost/network/chains')
    seedSession()
    await renderChains()
    expect(articleFor('chain', 7).dataset.open).toBe('true')

    // 2) 同一文档内离开后再进入（navigation timing 仍是 reload，但一次性恢复已消费）：不恢复
    await remount()
    seedSession()
    await renderChains()
    expect(articleFor('chain', 7).dataset.open).toBeUndefined()
    expect(window.sessionStorage.getItem('lattix.chains.view.v1')).not.toContain('chain-7')

    // 3) 刷新其它页后再进入链路页：reload 的文档最初 URL 不是链路页 → 不恢复
    resetChainViewRestoreStateForTests()
    setNavigation('reload', 'http://localhost/network/servers')
    await remount()
    seedSession()
    await renderChains()
    expect(articleFor('chain', 7).dataset.open).toBeUndefined()
    expect(window.sessionStorage.getItem('lattix.chains.view.v1')).not.toContain('chain-7')

    // 4) 普通导航进入：不恢复
    resetChainViewRestoreStateForTests()
    setNavigation('navigate', 'http://localhost/network/chains')
    await remount()
    seedSession()
    await renderChains()
    expect(articleFor('chain', 7).dataset.open).toBeUndefined()
    expect(window.sessionStorage.getItem('lattix.chains.view.v1')).not.toContain('chain-7')
  } finally {
    if (original) Object.defineProperty(performance, 'getEntriesByType', original)
    else delete (performance as unknown as Record<string, unknown>).getEntriesByType
  }
})

it('同一文档内 SPA 再进入链路页：真实刷新恢复过一次后不再重复恢复旧展开', async () => {
  const original = Object.getOwnPropertyDescriptor(performance, 'getEntriesByType')
  const seedSession = () => {
    window.sessionStorage.setItem(
      'lattix.chains.view.v1',
      JSON.stringify({ open: ['chain-7'], scrollTop: 0, savedAt: Date.now() }),
    )
  }
  try {
    Object.defineProperty(performance, 'getEntriesByType', {
      configurable: true,
      value: () => [{ type: 'reload', name: 'http://localhost/network/chains' }],
    })
    seedSession()
    await renderChains()
    expect(articleFor('chain', 7).dataset.open).toBe('true')
    // 手动收起后离开，再从导航 SPA 进入：不应恢复刚才的展开。
    await act(async () => toggleFor('chain', 7).click())
    await act(async () => root.unmount())
    root = createRoot(host)
    host.innerHTML = ''
    seedSession()
    await renderChains()
    expect(articleFor('chain', 7).dataset.open).toBeUndefined()
    expect(window.sessionStorage.getItem('lattix.chains.view.v1')).not.toContain('chain-7')
  } finally {
    if (original) Object.defineProperty(performance, 'getEntriesByType', original)
    else delete (performance as unknown as Record<string, unknown>).getEntriesByType
  }
})

it('旧视图参数 tab 被安全忽略，不强制切换视图或重置搜索筛选', async () => {
  mocks.search = '?tab=details&other=1'
  await renderChains()
  const articles = [...host.querySelectorAll('article.cg-chain-row')]
  expect(articles.length).toBe(3)
  for (const article of articles) {
    expect(article.getAttribute('data-open')).toBeNull()
  }
  expect(host.textContent).not.toContain('链路读数')
  expect(host.textContent).not.toContain('概览')
})

it('轮询失败保留可用列表与展开状态，顶部提示可重试；重试成功清除错误', async () => {
  await renderChains()
  await act(async () => toggleFor('chain', 7).click())
  vi.mocked(api.chains).mockRejectedValueOnce(new Error('网络失败'))
  await poll()
  expect(host.textContent).toContain('Alpha 中转')
  expect(host.textContent).toContain('网络失败')
  expect(articleFor('chain', 7).dataset.open).toBe('true')
  const retry = buttonByText(host, '重试')
  await act(async () => retry.click())
  await flush()
  expect(host.textContent).not.toContain('网络失败')
  expect(articleFor('chain', 7).dataset.open).toBe('true')
})

it('首次加载失败显示失败态与重试，不误显示暂无链路；重试后恢复', async () => {
  vi.mocked(api.chains).mockRejectedValueOnce(new Error('无法连接后端'))
  await renderChains()
  expect(host.textContent).toContain('无法加载链路')
  expect(host.textContent).toContain('无法连接后端')
  expect(host.textContent).not.toContain('暂无链路')
  await act(async () => buttonByText(host, '重试').click())
  await flush()
  expect(host.textContent).not.toContain('无法加载链路')
  expect(host.textContent).toContain('Alpha 中转')
})

it('空列表提供创建入口；统计缺失显示 — 不冒充 0', async () => {
  mockData({ chains: [], nodes: [], stats: undefined })
  vi.mocked(api.chainStats).mockRejectedValue(new Error('stats down'))
  await renderChains()
  expect(host.textContent).toContain('暂无链路')
  expect(host.textContent).toContain('创建链路')
  await act(async () => buttonByText(host, '创建链路').click())
  expect(mocks.navigate).toHaveBeenCalledWith('/network/chains/new')
})

it('操作隔离：更多菜单删除点名链路、请求取消聚焦且不触发展开', async () => {
  await renderChains()
  expect(articleFor('chain', 7).getAttribute('data-open')).toBeNull()
  const deleteSpy = vi
    .spyOn(api, 'deleteChain')
    .mockResolvedValue({ observeId: '' } as Awaited<ReturnType<typeof api.deleteChain>>)
  const more = articleFor('chain', 7).querySelector(
    'button[aria-label^="更多操作"]',
  ) as HTMLButtonElement
  await act(async () => more.click())
  const menuItems = [...document.body.querySelectorAll('[role="menuitem"]')]
  const deleteItem = menuItems.find((item) => item.textContent?.includes('删除链路')) as HTMLElement
  expect(deleteItem).toBeTruthy()
  await act(async () => deleteItem.click())
  await flush()
  expect(mocks.confirm).toHaveBeenCalledWith(
    expect.objectContaining({
      title: '删除链路「Alpha 中转」',
      destructive: true,
      initialFocus: 'cancel',
    }),
  )
  expect(deleteSpy).toHaveBeenCalledWith(7)
  expect(articleFor('chain', 7).getAttribute('data-open')).toBeNull()
})
