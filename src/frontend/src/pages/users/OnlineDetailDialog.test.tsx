// @vitest-environment happy-dom
import { StrictMode, act, useLayoutEffect } from 'react'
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

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function detailFor(id: number, deviceName: string) {
  return makeDetail({
    user_id: id,
    devices: [
      {
        ...makeDetail().devices[0],
        id: id * 100,
        public_id: `dev-${id}`,
        name: deviceName,
        sub_url: `http://panel/d/token-${id}`,
      },
    ],
  })
}

function findButtonByText(text: string): HTMLButtonElement | undefined {
  return [...document.body.querySelectorAll('button')].find((button) =>
    button.textContent?.trim().includes(text),
  ) as HTMLButtonElement | undefined
}

function findMenuItemByText(text: string): HTMLElement | undefined {
  return [...document.body.querySelectorAll('[role="menuitem"]')].find((item) =>
    item.textContent?.trim().includes(text),
  ) as HTMLElement | undefined
}

describe('OnlineDetailDialog session isolation', () => {
  it('A 撤销在途切到 B、关闭再重开 A：旧成功/失败均不刷新旧用户或覆盖新会话', async () => {
    const revokeA = deferred<{ device_id: number; revoked: boolean }>()
    const detailSpy = vi
      .spyOn(api, 'userOnlineDetail')
      .mockImplementation((uid) =>
        Promise.resolve(uid === 1 ? detailFor(1, 'alice 的手机') : detailFor(2, 'bob 的设备')),
      )
    const revokeSpy = vi.spyOn(api, 'revokeUserDevice').mockImplementation(() => revokeA.promise)
    const onClose = vi.fn()
    await mount(<Harness open user={makeUser(1, 'alice')} onClose={onClose} />)
    const manage = [...document.body.querySelectorAll('button')].find((item) =>
      item.getAttribute('aria-label')?.includes('管理设备 alice 的手机'),
    )
    expect(manage).toBeTruthy()
    await act(async () => manage!.click())
    await act(async () => {})
    await act(async () => findMenuItemByText('撤销设备')!.click())
    await act(async () => {})
    // 确认框打开后先切到 B：确认仍属于 A 会话，旧回调不得开始撤销/刷新 B。
    await act(async () => {
      root!.render(<Harness open user={makeUser(2, 'bob')} onClose={onClose} />)
    })
    await act(async () => {})
    const confirmButton = [...document.body.querySelectorAll('button')].find(
      (button) => button.textContent?.trim() === '撤销设备',
    )
    if (confirmButton) {
      await act(async () => confirmButton.click())
      await act(async () => {})
      expect(revokeSpy).not.toHaveBeenCalled()
      // 关闭确认框（若仍在 DOM，点击取消）。
      const cancel = [...document.body.querySelectorAll('button')].find(
        (button) => button.textContent?.trim() === '取消',
      )
      if (cancel) await act(async () => cancel.click())
    }
    expect(document.body.textContent).toContain('bob 的设备')
    expect(document.body.textContent).not.toContain('alice 的手机')

    // 在当前 B 会话启动一个真实在途撤销，随后切走并关闭/重开 A。
    await act(async () => {
      const manageB = [...document.body.querySelectorAll('button')].find((item) =>
        item.getAttribute('aria-label')?.includes('管理设备 bob 的设备'),
      )
      manageB!.click()
    })
    await act(async () => {})
    await act(async () => findMenuItemByText('撤销设备')!.click())
    await act(async () => {})
    const confirmB = [...document.body.querySelectorAll('button')].find(
      (button) => button.textContent?.trim() === '撤销设备',
    )
    await act(async () => confirmB!.click())
    await act(async () => {})
    expect(revokeSpy).toHaveBeenCalledTimes(1)
    const callsBeforeSwitch = detailSpy.mock.calls.length
    await act(async () => {
      root!.render(<Harness open={false} user={null} onClose={onClose} />)
    })
    await act(async () => {})
    await act(async () => {
      root!.render(<Harness open user={makeUser(1, 'alice')} onClose={onClose} />)
    })
    await act(async () => {})
    expect(document.body.textContent).toContain('alice 的手机')
    const callsAfterReopen = detailSpy.mock.calls.length
    await act(async () => {
      revokeA.reject(new Error('旧撤销失败'))
    })
    await act(async () => {})
    // 旧会话失败不得改动重开后的 A 会话：无错误、无旧 refresh、未取消新请求。
    expect(document.body.textContent).not.toContain('旧撤销失败')
    expect(detailSpy.mock.calls.length).toBe(callsAfterReopen)
    expect(detailSpy.mock.calls.length).toBeGreaterThanOrEqual(callsBeforeSwitch)
    expect(document.body.textContent).toContain('alice 的手机')
    expect(document.body.textContent).toContain('在线明细 · alice')
    // 重开的 A 会话操作仍可用（busy 已按会话重置）。
    const addBtn = findButtonByText('添加设备')!
    expect(addBtn.disabled).toBe(false)
  })

  it('A→B→A 的旧加载成功与失败均不覆盖同名新会话，旧请求不取消新请求', async () => {
    const first = deferred<UserOnlineDetail>()
    const second = deferred<UserOnlineDetail>()
    const spy = vi
      .spyOn(api, 'userOnlineDetail')
      .mockImplementationOnce(() => first.promise)
      .mockImplementationOnce(() => second.promise)
      .mockResolvedValueOnce(detailFor(1, '新 alice 设备'))
      .mockImplementation((uid) =>
        Promise.resolve(
          uid === 2 ? detailFor(2, 'bob 的设备') : detailFor(uid, `user-${uid} 的设备`),
        ),
      )
    await mount(<Harness open user={makeUser(1, 'alice')} />)
    const firstSignal = (spy.mock.calls[0]?.[1] as { signal?: AbortSignal } | undefined)?.signal
    await act(async () => {
      root!.render(<Harness open user={makeUser(2, 'bob')} />)
    })
    await act(async () => {})
    await act(async () => {
      root!.render(<Harness open user={makeUser(1, 'alice')} />)
    })
    await act(async () => {})
    expect(firstSignal?.aborted).toBe(true)
    // 旧 A 请求迟到成功：不得覆盖新 A 会话。
    await act(async () => first.resolve(detailFor(1, '旧 alice 设备')))
    await act(async () => {})
    expect(document.body.textContent).not.toContain('旧 alice 设备')
    // 新 A 会话仍可继续（第二次请求成功展示）。
    await act(async () => second.resolve(detailFor(1, '新 alice 设备')))
    await act(async () => {})
    expect(document.body.textContent).toContain('新 alice 设备')

    // 再测旧请求迟到失败：不得显示错误。
    const failing = deferred<UserOnlineDetail>()
    spy.mockImplementationOnce(() => failing.promise)
    await act(async () => {
      root!.render(<Harness open user={makeUser(3, 'carol')} />)
    })
    await act(async () => {})
    await act(async () => {
      root!.render(<Harness open user={makeUser(2, 'bob')} />)
    })
    await act(async () => {})
    await act(async () => {
      failing.reject(new Error('旧 carol 失败'))
    })
    await act(async () => {})
    expect(document.body.textContent).not.toContain('旧 carol 失败')
    expect(document.body.textContent).toContain('bob 的设备')
  })

  it('挂起的添加/改名/重试/复制在切换与关闭后不回写新会话状态，忙碌与错误按会话重置', async () => {
    const add = deferred<{ id: number; public_id: string; name: string }>()
    const rename = deferred<{ id: number; public_id: string; name: string }>()
    const regen = deferred<{ id: number; public_id: string; name: string }>()
    const copy = deferred<void>()
    const clipboard = { writeText: vi.fn(() => copy.promise) }
    Object.defineProperty(navigator, 'clipboard', { value: clipboard, configurable: true })
    const detailSpy = vi
      .spyOn(api, 'userOnlineDetail')
      .mockImplementation((uid) =>
        Promise.resolve(uid === 1 ? detailFor(1, 'alice 的手机') : detailFor(2, 'bob 的设备')),
      )
    const createSpy = vi
      .spyOn(api, 'createUserDevice')
      .mockImplementation(() => add.promise as never)
    const renameSpy = vi
      .spyOn(api, 'renameUserDevice')
      .mockImplementation(() => rename.promise as never)
    const regenSpy = vi
      .spyOn(api, 'regenerateUserDevice')
      .mockImplementation(() => regen.promise as never)
    const onShowQr = vi.fn()
    await mount(<Harness open user={makeUser(1, 'alice')} onShowQr={onShowQr} />)
    // 添加挂起
    await act(async () => findButtonByText('添加设备')!.click())
    await act(async () => {})
    const nameInput = document.body.querySelector<HTMLInputElement>('#online-add-device-name')!
    await act(async () => {
      const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!
      setter.call(nameInput, '新设备')
      nameInput.dispatchEvent(new Event('input', { bubbles: true }))
    })
    await act(async () => {
      document.body
        .querySelector<HTMLFormElement>('.cg-online-add-form')!
        .dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    })
    await act(async () => {})
    expect(createSpy).toHaveBeenCalledTimes(1)
    // 切到 B：忙碌/错误/表单状态重置，旧 add 迟到成功不得刷新 A 或影响 B。
    await act(async () => {
      root!.render(<Harness open user={makeUser(2, 'bob')} onShowQr={onShowQr} />)
    })
    await act(async () => {})
    const callsAfterB = detailSpy.mock.calls.length
    await act(async () => add.resolve({ id: 99, public_id: 'newdev', name: '新设备' }))
    await act(async () => {})
    expect(detailSpy.mock.calls.length).toBe(callsAfterB)
    expect(document.body.textContent).toContain('bob 的设备')
    expect(document.body.textContent).not.toContain('新设备')
    expect(findButtonByText('添加设备')!.disabled).toBe(false)
    // 切回 A，在改名挂起时关闭再重开；旧失败不得污染新会话，busy 重置。
    await act(async () => {
      root!.render(<Harness open user={makeUser(1, 'alice')} onShowQr={onShowQr} />)
    })
    await act(async () => {})
    const manage = [...document.body.querySelectorAll('button')].find((item) =>
      item.getAttribute('aria-label')?.includes('管理设备 alice 的手机'),
    )!
    await act(async () => manage.click())
    await act(async () => {})
    await act(async () => findMenuItemByText('改名')!.click())
    await act(async () => {})
    const renameInput = document.body.querySelector<HTMLInputElement>('#rename-100')!
    await act(async () => {
      const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!
      setter.call(renameInput, '改名后')
      renameInput.dispatchEvent(new Event('input', { bubbles: true }))
    })
    await act(async () => {
      renameInput
        .closest('form')!
        .dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    })
    await act(async () => {})
    expect(renameSpy).toHaveBeenCalledTimes(1)
    await act(async () => {
      root!.render(<Harness open={false} user={null} onShowQr={onShowQr} />)
    })
    await act(async () => {})
    await act(async () => {
      root!.render(<Harness open user={makeUser(1, 'alice')} onShowQr={onShowQr} />)
    })
    await act(async () => {})
    await act(async () => rename.reject(new Error('旧改名失败')))
    await act(async () => {})
    expect(document.body.textContent).not.toContain('旧改名失败')
    expect(findButtonByText('添加设备')!.disabled).toBe(false)

    // 重试挂起：新会话展示 sync_error（凭据下发失败可见可重试）与重试按钮。
    detailSpy.mockImplementationOnce(() =>
      Promise.resolve(
        makeDetail({
          user_id: 3,
          devices: [
            {
              ...detailFor(3, 'carol 的手机').devices[0],
              sync_error: '设备凭据下发失败，请重试或等待节点重连同步',
            },
          ],
        }),
      ),
    )
    await act(async () => {
      root!.render(<Harness open user={makeUser(3, 'carol')} onShowQr={onShowQr} />)
    })
    await act(async () => {})
    expect(document.body.textContent).toContain('设备凭据下发失败')
    const retryButton = findButtonByText('重试')
    expect(retryButton).toBeTruthy()
    await act(async () => retryButton!.click())
    await act(async () => {})
    expect(regenSpy).toHaveBeenCalledTimes(1)
    await act(async () => {
      root!.render(<Harness open user={makeUser(2, 'bob')} onShowQr={onShowQr} />)
    })
    await act(async () => {})
    await act(async () => regen.reject(new Error('旧重试失败')))
    await act(async () => {})
    expect(document.body.textContent).not.toContain('旧重试失败')
    expect(findButtonByText('添加设备')!.disabled).toBe(false)

    // 复制挂起：切用户后旧失败不得把 actionError 写入新会话。
    await act(async () => {
      const manageB = [...document.body.querySelectorAll('button')].find((item) =>
        item.getAttribute('aria-label')?.includes('管理设备 bob 的设备'),
      )!
      manageB.click()
    })
    await act(async () => {})
    await act(async () => findMenuItemByText('复制专属订阅')!.click())
    await act(async () => {})
    expect(clipboard.writeText).toHaveBeenCalledTimes(1)
    expect(clipboard.writeText).toHaveBeenCalledWith('http://panel/d/token-2')
    await act(async () => {
      root!.render(<Harness open user={makeUser(1, 'alice')} onShowQr={onShowQr} />)
    })
    await act(async () => {})
    await act(async () => copy.reject(new Error('剪贴板失败')))
    await act(async () => {})
    expect(document.body.textContent).not.toContain('复制失败')
    // 二维码回调仅由当前会话触发（旧会话的按钮已随切换卸载）。
    expect(onShowQr).not.toHaveBeenCalled()
  })

  it('二维码回调绑定当前会话/当前设备，切换用户后不会操作旧设备；标题随用户更新', async () => {
    vi.spyOn(api, 'userOnlineDetail').mockImplementation((uid) =>
      Promise.resolve(detailFor(uid, uid === 1 ? 'alice 的手机' : 'bob 的设备')),
    )
    const onShowQr = vi.fn()
    await mount(<Harness open user={makeUser(1, 'alice')} onShowQr={onShowQr} />)
    expect(document.body.textContent).toContain('在线明细 · alice')
    let manage = [...document.body.querySelectorAll('button')].find((item) =>
      item.getAttribute('aria-label')?.includes('管理设备 alice 的手机'),
    )!
    await act(async () => manage.click())
    await act(async () => {})
    await act(async () => findMenuItemByText('展示二维码')!.click())
    await act(async () => {})
    expect(onShowQr).toHaveBeenCalledTimes(1)
    expect(onShowQr).toHaveBeenLastCalledWith(expect.stringContaining('/d/'))
    await act(async () => {
      root!.render(<Harness open user={makeUser(2, 'bob')} onShowQr={onShowQr} />)
    })
    await act(async () => {})
    expect(document.body.textContent).toContain('在线明细 · bob')
    expect(document.body.textContent).not.toContain('alice 的手机')
    manage = [...document.body.querySelectorAll('button')].find((item) =>
      item.getAttribute('aria-label')?.includes('管理设备 bob 的设备'),
    )!
    await act(async () => manage.click())
    await act(async () => {})
    await act(async () => findMenuItemByText('展示二维码')!.click())
    await act(async () => {})
    expect(onShowQr).toHaveBeenCalledTimes(2)
    expect(onShowQr.mock.calls[1][0]).not.toBe(onShowQr.mock.calls[0][0])
  })
  it('切换用户首个 commit 不会同时提交 B 标题与 A 的明细、操作或二维码', async () => {
    vi.spyOn(api, 'userOnlineDetail').mockImplementation((uid) =>
      Promise.resolve(detailFor(uid, uid === 1 ? 'alice 的手机' : 'bob 的设备')),
    )
    const snapshots: { title: string; text: string; controls: string }[] = []
    function FirstCommitProbe() {
      useLayoutEffect(() => {
        snapshots.push({
          title: document.querySelector('[role="dialog"] h2')?.textContent ?? '',
          text: document.body.textContent ?? '',
          controls: [...document.body.querySelectorAll('button')]
            .map((button) => button.getAttribute('aria-label') || button.textContent || '')
            .join('|'),
        })
      })
      return null
    }
    await mount(
      <>
        <Harness open user={makeUser(1, 'alice')} />
        <FirstCommitProbe />
      </>,
    )
    await act(async () => {})
    expect(document.body.textContent).toContain('alice 的手机')
    snapshots.length = 0
    await act(async () => {
      root!.render(
        <>
          <Harness open user={makeUser(2, 'bob')} />
          <FirstCommitProbe />
        </>,
      )
    })
    await act(async () => {})
    const bobFirstCommits = snapshots.filter((item) => item.title.includes('bob'))
    expect(bobFirstCommits.length).toBeGreaterThan(0)
    for (const snapshot of bobFirstCommits) {
      expect(snapshot.text).not.toContain('alice 的手机')
      expect(snapshot.text).not.toContain('alice 的设备')
      expect(snapshot.controls).not.toContain('管理设备 alice')
      expect(snapshot.controls).not.toContain('alice 的手机')
    }
    expect(document.body.textContent).toContain('bob 的设备')
  })

  it('StrictMode 首次 open=true 经 cleanup 失效后二次 setup 仍加载并继续轮询', async () => {
    vi.useFakeTimers()
    const spy = vi
      .spyOn(api, 'userOnlineDetail')
      .mockImplementation((uid) => Promise.resolve(detailFor(uid, 'alice 的手机')))
    await mount(
      <StrictMode>
        <Harness open user={makeUser(1, 'alice')} />
      </StrictMode>,
    )
    await act(async () => {})
    expect(spy.mock.calls.length).toBeGreaterThan(0)
    expect(document.body.textContent).toContain('alice 的手机')
    const afterInitial = spy.mock.calls.length
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5000)
    })
    expect(spy.mock.calls.length).toBeGreaterThan(afterInitial)
    expect(document.body.textContent).toContain('alice 的手机')
  })
})
