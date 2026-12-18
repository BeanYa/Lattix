// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { SubUser } from '@/lib/types'

import { UserCard, type UserCardActions } from './UserCard'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

let root: Root | null = null
let host: HTMLDivElement | null = null

afterEach(async () => {
  if (root) await act(async () => root!.unmount())
  root = null
  host?.remove()
  host = null
  document.body.innerHTML = ''
})

function makeUser(overrides: Partial<SubUser> = {}): SubUser {
  return {
    id: 1,
    name: 'alice',
    uuid: 'uuid',
    online_connections: 0,
    online_ip_count: 0,
    online_device_count: 0,
    online_has_sample: true,
    online_unidentified: false,
    online_unidentified_ip_count: 0,
    sub_token: 'token',
    sub_url: 'http://panel/sub/token',
    sub_links_url: 'http://panel/sub/token?format=links',
    node_ids: [],
    chain_ids: [],
    effective_chain_ids: [],
    chain_assignments: [],
    traffic: { up: 120_000_000, down: 810_000_000 },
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
    ...overrides,
  }
}

function actions(overrides: Partial<UserCardActions> = {}): UserCardActions {
  return {
    onOpenOnlineDetail: vi.fn(),
    onOpenContent: vi.fn(),
    onRegenerate: vi.fn(),
    onReactivate: vi.fn(),
    onOpenSubSettings: vi.fn(),
    onResetToken: vi.fn(),
    onOpenPreview: vi.fn(),
    onOpenHistory: vi.fn(),
    onResetTraffic: vi.fn(),
    onToggleDisabled: vi.fn(),
    onDelete: vi.fn(),
    onShowQr: vi.fn(),
    onOpenSubPage: vi.fn(),
    ...overrides,
  }
}

async function render(user: SubUser, cardActions = actions()) {
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
  await act(async () => {
    root!.render(
      <UserCard
        user={user}
        timezone=""
        highlighted={false}
        regenerating={false}
        resettingToken={false}
        resettingTraffic={false}
        toggling={false}
        deleting={false}
        actions={cardActions}
      />,
    )
  })
  return { host, cardActions }
}

describe('UserCard 在线双读数', () => {
  it('真实 0 显示 0，四设备五 IP 并排展示且可打开在线明细', async () => {
    const { host, cardActions } = await render(
      makeUser({ online_ip_count: 5, online_device_count: 4, online_connections: 5 }),
    )
    const text = host.textContent ?? ''
    expect(text).toContain('在线 IP')
    expect(text).toContain('在线设备')
    expect(text).toContain('5')
    expect(text).toContain('4')
    const button = [...host.querySelectorAll('button')].find((item) =>
      item.textContent?.includes('在线明细'),
    )
    expect(button).toBeTruthy()
    await act(async () => button!.click())
    expect(cardActions.onOpenOnlineDetail).toHaveBeenCalledOnce()
  })

  it('真实 0 显示 0；仅有未识别来源显示 — 未识别；混合显示数量并直标另有未识别', async () => {
    const zero = await render(makeUser())
    expect(zero.host.textContent).toContain('0')
    await act(async () => root!.unmount())
    root = null
    zero.host.remove()

    const unknown = await render(
      makeUser({
        online_connections: 2,
        online_ip_count: 2,
        online_device_count: 0,
        online_unidentified: true,
        online_unidentified_ip_count: 2,
      }),
    )
    expect(unknown.host.textContent).toContain('— 未识别')
    await act(async () => root!.unmount())
    root = null
    unknown.host.remove()

    const mixed = await render(
      makeUser({
        online_connections: 5,
        online_ip_count: 5,
        online_device_count: 4,
        online_unidentified: true,
        online_unidentified_ip_count: 1,
      }),
    )
    expect(mixed.host.textContent).toContain('另有未识别')
    await act(async () => root!.unmount())
    root = null
    mixed.host.remove()

    const missing = await render(
      makeUser({
        online_connections: 0,
        online_ip_count: null,
        online_device_count: null,
        online_has_sample: false,
      }),
    )
    expect(missing.host.textContent).toContain('—')
  })
})
