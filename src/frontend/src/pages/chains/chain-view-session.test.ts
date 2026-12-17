import { describe, expect, it } from 'vitest'

import {
  CHAIN_VIEW_MAX_OPEN_KEYS,
  CHAIN_VIEW_SESSION_TTL_MS,
  parseChainViewSession,
  serializeChainViewSession,
} from './chain-view-session'

describe('chain-view-session', () => {
  const now = 1_800_000_000_000

  it('只保存展开 key 与滚动位置，并过滤非法 key / 超量 key', () => {
    const open = ['chain-5', 'node-7', 'bad-key', 'chain-5', 'chain-6']
    const parsed = parseChainViewSession(serializeChainViewSession(open, 123.9, now), now)
    expect(parsed).toEqual({ open: ['chain-5', 'node-7', 'chain-6'], scrollTop: 123, savedAt: now })

    const huge = Array.from(
      { length: CHAIN_VIEW_MAX_OPEN_KEYS + 20 },
      (_, index) => `chain-${index}`,
    )
    const capped = parseChainViewSession(serializeChainViewSession(huge, 10, now), now)
    expect(capped?.open).toHaveLength(CHAIN_VIEW_MAX_OPEN_KEYS)
  })

  it('拒绝损坏、过期或字段非法的会话状态', () => {
    expect(parseChainViewSession(null, now)).toBeNull()
    expect(parseChainViewSession('not json', now)).toBeNull()
    expect(parseChainViewSession(JSON.stringify({ open: [], scrollTop: 0 }), now)).toBeNull()
    expect(
      parseChainViewSession(JSON.stringify({ open: [], scrollTop: -1, savedAt: now }), now),
    ).toBeNull()
    expect(
      parseChainViewSession(
        JSON.stringify({ open: [], scrollTop: 0, savedAt: now - CHAIN_VIEW_SESSION_TTL_MS - 1 }),
        now,
      ),
    ).toBeNull()
    expect(
      parseChainViewSession(JSON.stringify({ open: 'x', scrollTop: 0, savedAt: now }), now),
    ).toBeNull()
  })

  it('序列化内容不包含搜索词、筛选或 URL 缓存', () => {
    const raw = serializeChainViewSession(new Set(['chain-1']), 0, now)
    expect(JSON.parse(raw)).toEqual({ open: ['chain-1'], scrollTop: 0, savedAt: now })
  })
})
