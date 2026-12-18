import { describe, expect, it } from 'vitest'

import { commandPaletteOnlineLabel, isUserOnline, onlineReadout } from './online'
import type { SubUser } from './types'

function user(overrides: Partial<SubUser> = {}): SubUser {
  return {
    id: 1,
    name: 'alice',
    uuid: 'uuid',
    online_connections: 0,
    sub_token: 'token',
    sub_url: 'http://example/sub/token',
    sub_links_url: 'http://example/sub/token?format=links',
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
    ...overrides,
  }
}

describe('onlineReadout / isUserOnline', () => {
  it('旧后端只提供 online_connections 时双读数显示为空但账号在线可判断', () => {
    const legacy = user({ online_connections: 3 })
    expect(onlineReadout(legacy)).toMatchObject({
      dual: false,
      hasSample: true,
      ips: null,
      devices: null,
    })
    expect(isUserOnline(legacy)).toBe(true)
  })

  it('新后端无可信样本时读数为 null（前端显示 —）且不算在线', () => {
    const missing = user({
      online_connections: 0,
      online_ip_count: null,
      online_device_count: null,
      online_has_sample: false,
    })
    expect(onlineReadout(missing)).toMatchObject({
      dual: true,
      hasSample: false,
      ips: null,
      devices: null,
    })
    expect(isUserOnline(missing)).toBe(false)
  })

  it('真实 0 与已识别/未识别混合读数可区分', () => {
    const zero = user({
      online_connections: 0,
      online_ip_count: 0,
      online_device_count: 0,
      online_has_sample: true,
      online_unidentified: false,
    })
    expect(onlineReadout(zero)).toMatchObject({
      dual: true,
      hasSample: true,
      ips: 0,
      devices: 0,
      unidentified: false,
    })
    expect(isUserOnline(zero)).toBe(false)

    const onlyUnknown = user({
      online_connections: 2,
      online_ip_count: 2,
      online_device_count: 0,
      online_has_sample: true,
      online_unidentified: true,
      online_unidentified_ip_count: 2,
    })
    expect(onlineReadout(onlyUnknown)).toMatchObject({ devices: 0, unidentified: true })
    expect(isUserOnline(onlyUnknown)).toBe(true)

    const mixed = user({
      online_connections: 5,
      online_ip_count: 5,
      online_device_count: 4,
      online_has_sample: true,
      online_unidentified: true,
      online_unidentified_ip_count: 1,
    })
    expect(onlineReadout(mixed)).toMatchObject({ ips: 5, devices: 4, unidentified: true })
  })

  it('仅可信中继可见的设备：0 个可见 IP、1 台在线设备仍算在线', () => {
    const relayOnly = user({
      online_connections: 0,
      online_ip_count: 0,
      online_device_count: 1,
      online_has_sample: true,
      online_unidentified: false,
    })
    expect(onlineReadout(relayOnly)).toMatchObject({
      dual: true,
      hasSample: true,
      ips: 0,
      devices: 1,
      unidentified: false,
    })
    expect(isUserOnline(relayOnly)).toBe(true)
  })

  it('命令面板与卡片口径一致：混合未识别提示、旧后端回退、无样本不显示', () => {
    expect(
      commandPaletteOnlineLabel(
        user({
          online_ip_count: 6,
          online_device_count: 4,
          online_has_sample: true,
          online_unidentified: true,
        }),
      ),
    ).toBe('在线 6 IP · 4 设备 · 另有未识别')
    expect(
      commandPaletteOnlineLabel(
        user({
          online_ip_count: 2,
          online_device_count: 0,
          online_has_sample: true,
          online_unidentified: true,
        }),
      ),
    ).toBe('在线 2 IP · — 未识别')
    expect(
      commandPaletteOnlineLabel(
        user({
          online_ip_count: 0,
          online_device_count: 0,
          online_has_sample: true,
          online_unidentified: false,
        }),
      ),
    ).toBe('在线 0 IP · 0 设备')
    expect(
      commandPaletteOnlineLabel(
        user({ online_ip_count: 0, online_device_count: null, online_has_sample: false }),
      ),
    ).toBe(undefined)
    const legacyUser = { ...user({}), online_connections: 4 } as never
    delete (legacyUser as Record<string, unknown>).online_ip_count
    delete (legacyUser as Record<string, unknown>).online_device_count
    expect(commandPaletteOnlineLabel(legacyUser)).toBe('在线 4 IP')
  })
})
