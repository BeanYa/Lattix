// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { AppDialogProvider } from '@/components/AppDialogProvider'
import { api } from '@/lib/api'
import { TimezoneContext } from '@/lib/timezone-context'
import type { SubUser, UserOnlineDetail } from '@/lib/types'

import { OnlineDetailDialog } from './OnlineDetailDialog'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

let root: Root | null = null
let host: HTMLDivElement | null = null

afterEach(async () => {
  if (root) await act(async () => root!.unmount())
  root = null
  host?.remove()
  host = null
  document.body.innerHTML = ''
  vi.useRealTimers()
  vi.restoreAllMocks()
})

function makeUser(id = 1, name = 'alice'): SubUser {
  return {
    id,
    name,
    uuid: `uuid-${id}`,
    online_connections: 1,
    sub_token: 'token',
    sub_url: 'http://panel/sub/token',
    sub_links_url: 'http://panel/sub/token?format=links',
    node_ids: [],
    chain_ids: [],
    effective_chain_ids: [],
    chain_assignments: [],
    traffic: null,
    expires_at: null,
    expired: false,
    disabled: false,
    effective_at: null,
    is_trial: false,
    quota_exhausted: false,
    traffic_limit: 0,
    traffic_reset_day: 0,
    sub_title: '',
    sub_announcement: '',
    plan_name: '',
    app_url: '',
    routing: {} as SubUser['routing'],
    subscription_snapshot: { status: 'ready', revision: 1 },
    external_subscriptions: [],
    created_at: '2026-01-01T00:00:00Z',
  }
}

function makeDetail(overrides: Partial<UserOnlineDetail> = {}): UserOnlineDetail {
  return {
    user_id: 1,
    generated_at: '2026-12-18T08:00:00Z',
    freshness_seconds: 120,
    online_has_sample: true,
    updated_at: '2026-12-18T07:59:30Z',
    online_ip_count: 1,
    online_device_count: 1,
    online_unidentified: true,
    online_unidentified_ip_count: 1,
    devices: [
      {
        id: 10,
        public_id: 'devpublic',
        name: '手机',
        sub_url: 'http://panel/d/devtoken',
        sub_links_url: 'http://panel/d/devtoken?format=links',
        generation_status: 'ready',
        online: true,
        ip_count: 1,
        last_active_at: '2026-12-18T07:59:00Z',
        last_active_kind: 'active',
        ips: [
          {
            index: 1,
            address: '192.0.2.*',
            nodes: ['节点 A'],
            last_active_at: '2026-12-18T07:59:00Z',
            last_active_kind: 'active',
          },
        ],
        created_at: '2026-12-18T07:00:00Z',
      },
      {
        id: 11,
        public_id: 'devpublic2',
        name: '笔记本',
        sub_url: 'http://panel/d/devtoken2',
        sub_links_url: 'http://panel/d/devtoken2?format=links',
        generation_status: 'ready',
        online: false,
        ip_count: 0,
        ips: [],
        created_at: '2026-12-18T07:00:00Z',
      },
    ],
    unidentified_ips: [
      {
        index: 2,
        address: '198.51.100.*',
        nodes: ['节点 B'],
        last_active_at: '2026-12-18T07:58:00Z',
        last_active_kind: 'reported',
      },
    ],
    servers: [
      { server_id: 1, alias: '节点 A', updated_at: '2026-12-18T07:59:30Z', fresh: true },
      { server_id: 2, alias: '旧节点', updated_at: '2026-12-18T07:00:00Z', fresh: false },
    ],
    coverage: {
      device_identifiable: true,
      supported_servers: 1,
      unsupported_servers: [{ server_id: 2, alias: '旧节点', reason: '旧版 Agent 不支持设备凭据' }],
      external_sources: false,
      notes: ['部分受管节点仍运行旧版 Agent，不支持设备凭据。'],
    },
    ...overrides,
  }
}

function Harness({
  open,
  user,
  onClose = () => {},
  onShowQr = () => {},
}: {
  open: boolean
  user: SubUser | null
  onClose?: () => void
  onShowQr?: (url: string) => void
}) {
  return (
    <TimezoneContext.Provider value={{ timezone: 'Asia/Shanghai', refresh: () => {} }}>
      <AppDialogProvider>
        <OnlineDetailDialog open={open} user={user} onClose={onClose} onShowQr={onShowQr} />
      </AppDialogProvider>
    </TimezoneContext.Provider>
  )
}

async function mount(element: React.ReactNode) {
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
  await act(async () => {
    root!.render(element)
  })
  await act(async () => {})
}

describe('OnlineDetailDialog', () => {
  it('打开时请求明细，展示设备/IP 对应、未识别来源、新鲜度与覆盖范围；不渲染明文来源', async () => {
    const detail = makeDetail()
    const spy = vi.spyOn(api, 'userOnlineDetail').mockResolvedValue(detail)
    await mount(<Harness open user={makeUser()} />)
    expect(spy).toHaveBeenCalledWith(1, expect.objectContaining({ signal: expect.anything() }))
    const text = document.body.textContent ?? ''
    expect(text).toContain('在线明细')
    expect(text).toContain('手机')
    expect(text).toContain('笔记本')
    expect(text).toContain('192.0.2.*')
    expect(text).toContain('#1')
    expect(text).toContain('节点 A')
    expect(text).toContain('最后活跃')
    expect(text).toContain('未识别来源')
    expect(text).toContain('198.51.100.*')
    expect(text).toContain('最近上报')
    expect(text).toContain('读数更新于')
    expect(text).toContain('以下节点读数已过期')
    expect(text).toContain('旧节点')
    expect(text).toContain('旧版 Agent 不支持设备凭据')
    expect(text).not.toContain('192.0.2.10')
  })

  it('切换用户与关闭时清空旧响应，旧请求回包不会串户', async () => {
    let resolveFirst: ((value: UserOnlineDetail) => void) | null = null
    const first = new Promise<UserOnlineDetail>((resolve) => {
      resolveFirst = resolve
    })
    const spy = vi
      .spyOn(api, 'userOnlineDetail')
      .mockImplementationOnce(() => first)
      .mockResolvedValue(
        makeDetail({
          user_id: 2,
          devices: [{ ...makeDetail().devices[0], name: 'bob 的设备' }],
        }),
      )
    await mount(<Harness open user={makeUser(1, 'alice')} />)
    await act(async () => {
      root!.render(<Harness open user={makeUser(2, 'bob')} />)
    })
    await act(async () => {})
    expect(document.body.textContent).toContain('bob 的设备')
    expect(document.body.textContent).not.toContain('手机')
    // 旧用户请求迟到返回，不得覆盖当前用户明细。
    await act(async () => {
      resolveFirst!(makeDetail({ user_id: 1 }))
    })
    expect(document.body.textContent).toContain('bob 的设备')
    expect(document.body.textContent).not.toContain('手机')
    expect(spy).toHaveBeenCalledWith(2, expect.anything())
    // 关闭后再次打开同一用户会重新请求且旧响应已清空。
    await act(async () => {
      root!.render(<Harness open={false} user={null} />)
    })
    expect(document.body.textContent).not.toContain('bob 的设备')
  })

  it('错误可重试', async () => {
    const spy = vi
      .spyOn(api, 'userOnlineDetail')
      .mockRejectedValueOnce(new Error('网络异常'))
      .mockResolvedValueOnce(makeDetail())
    await mount(<Harness open user={makeUser()} />)
    expect(document.body.textContent).toContain('在线明细加载失败：网络异常')
    const retry = [...document.body.querySelectorAll('button')].find((item) =>
      item.textContent?.includes('重试'),
    )
    expect(retry).toBeTruthy()
    await act(async () => retry!.click())
    await act(async () => {})
    expect(spy).toHaveBeenCalledTimes(2)
    expect(document.body.textContent).toContain('手机')
  })

  it('撤销设备默认聚焦取消且取消不会调用撤销接口', async () => {
    const detail = makeDetail()
    vi.spyOn(api, 'userOnlineDetail').mockResolvedValue(detail)
    const revoke = vi
      .spyOn(api, 'revokeUserDevice')
      .mockResolvedValue({ device_id: 10, revoked: true })
    await mount(<Harness open user={makeUser()} />)
    const manage = [...document.body.querySelectorAll('button')].find((item) =>
      item.getAttribute('aria-label')?.includes('管理设备 手机'),
    )
    expect(manage).toBeTruthy()
    await act(async () => manage!.click())
    await act(async () => {})
    const revokeItem = [...document.body.querySelectorAll('[role="menuitem"]')].find((item) =>
      item.textContent?.includes('撤销设备'),
    )
    expect(revokeItem).toBeTruthy()
    await act(async () => (revokeItem as HTMLElement).click())
    await act(async () => {})
    const confirmButtons = [...document.body.querySelectorAll('button')]
    const cancel = confirmButtons.find((item) => item.textContent === '取消')
    expect(cancel).toBeTruthy()
    expect(document.activeElement).toBe(cancel)
    await act(async () => cancel!.click())
    expect(revoke).not.toHaveBeenCalled()
  })

  it('仅可信中继可见的设备：在线设备 1、可见 IP 0，并解释地址不可见', async () => {
    const relayDetail = makeDetail({
      online_ip_count: 0,
      online_device_count: 1,
      online_unidentified: false,
      online_unidentified_ip_count: 0,
      unidentified_ips: [],
      devices: [
        {
          id: 20,
          public_id: 'relaydevice',
          name: '中继设备',
          sub_url: 'http://panel/d/relaytoken',
          sub_links_url: 'http://panel/d/relaytoken?format=links',
          generation_status: 'ready',
          online: true,
          ip_count: 0,
          address_hidden: true,
          servers: ['中继节点 A'],
          last_active_at: '2026-12-18T07:59:00Z',
          last_active_kind: 'reported',
          ips: [],
          created_at: '2026-12-18T07:00:00Z',
        },
      ],
    })
    vi.spyOn(api, 'userOnlineDetail').mockResolvedValue(relayDetail)
    await mount(<Harness open user={makeUser()} />)
    const text = document.body.textContent ?? ''
    expect(text).toContain('中继设备')
    expect(text).toContain('地址不可见')
    expect(text).toContain('连接来自可信中继，客户端地址不可见（中继节点 A）')
    expect(text).toContain('同一条专属订阅在多台设备上使用时，只计为一台')
    expect(text).toContain('最近上报')
  })

  it('无可信样本与空状态给出引导', async () => {
    vi.spyOn(api, 'userOnlineDetail').mockResolvedValue(
      makeDetail({
        online_has_sample: false,
        updated_at: null,
        online_ip_count: null,
        online_device_count: null,
        online_unidentified: false,
        online_unidentified_ip_count: 0,
        devices: [],
        unidentified_ips: [],
        servers: [],
      }),
    )
    await mount(<Harness open user={makeUser()} />)
    const text = document.body.textContent ?? ''
    expect(text).toContain('尚未收到可信在线样本')
    expect(text).toContain('还没有专属设备')
    expect(text).toContain('添加第一台设备')
  })
})
