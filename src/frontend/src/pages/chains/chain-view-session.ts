/**
 * 有界的会话级阅读位置：只保存展开对象的 key 与内层滚动容器的 scrollTop，
 * 仅在浏览器刷新（navigation type = reload）时恢复；普通新访问默认折叠。
 * 不保存搜索词、筛选或按 URL 分组的滚动缓存。
 */
export const CHAIN_VIEW_SESSION_KEY = 'lattix.chains.view.v1'
export const CHAIN_VIEW_MAX_OPEN_KEYS = 100
export const CHAIN_VIEW_SESSION_TTL_MS = 12 * 60 * 60 * 1000
const ENTRY_KEY_PATTERN = /^(chain|node)-\d+$/
const MAX_SCROLL_TOP = 10_000_000

export interface ChainViewSession {
  open: string[]
  scrollTop: number
  savedAt: number
}

export function parseChainViewSession(
  raw: string | null,
  now: number = Date.now(),
): ChainViewSession | null {
  if (!raw) return null
  try {
    const value: unknown = JSON.parse(raw)
    if (!value || typeof value !== 'object') return null
    const record = value as Record<string, unknown>
    const savedAt = record.savedAt
    if (typeof savedAt !== 'number' || !Number.isFinite(savedAt)) return null
    if (now - savedAt > CHAIN_VIEW_SESSION_TTL_MS || savedAt > now + 5 * 60 * 1000) return null
    const scrollTop = record.scrollTop
    if (typeof scrollTop !== 'number' || !Number.isFinite(scrollTop) || scrollTop < 0) return null
    const openRaw = record.open
    if (!Array.isArray(openRaw)) return null
    const open: string[] = []
    const seen = new Set<string>()
    for (const key of openRaw) {
      if (typeof key !== 'string' || !ENTRY_KEY_PATTERN.test(key) || seen.has(key)) continue
      seen.add(key)
      open.push(key)
      if (open.length >= CHAIN_VIEW_MAX_OPEN_KEYS) break
    }
    return { open, scrollTop: Math.min(Math.floor(scrollTop), MAX_SCROLL_TOP), savedAt }
  } catch {
    return null
  }
}

export function serializeChainViewSession(
  openKeys: Iterable<string>,
  scrollTop: number,
  now: number = Date.now(),
): string {
  const open: string[] = []
  const seen = new Set<string>()
  for (const key of openKeys) {
    if (!ENTRY_KEY_PATTERN.test(key) || seen.has(key)) continue
    seen.add(key)
    open.push(key)
    if (open.length >= CHAIN_VIEW_MAX_OPEN_KEYS) break
  }
  const safeScrollTop =
    Number.isFinite(scrollTop) && scrollTop > 0
      ? Math.min(Math.floor(scrollTop), MAX_SCROLL_TOP)
      : 0
  return JSON.stringify({ open, scrollTop: safeScrollTop, savedAt: now } satisfies ChainViewSession)
}

export function isReloadNavigation(): boolean {
  if (typeof performance === 'undefined' || typeof performance.getEntriesByType !== 'function') {
    return false
  }
  const entries = performance.getEntriesByType('navigation') as
    PerformanceNavigationTiming[] | undefined
  return entries?.[0]?.type === 'reload'
}

export function readChainViewSession(now: number = Date.now()): ChainViewSession | null {
  if (typeof window === 'undefined') return null
  try {
    return parseChainViewSession(window.sessionStorage.getItem(CHAIN_VIEW_SESSION_KEY), now)
  } catch {
    return null
  }
}

export function writeChainViewSession(openKeys: Iterable<string>, scrollTop: number): void {
  if (typeof window === 'undefined') return
  try {
    window.sessionStorage.setItem(
      CHAIN_VIEW_SESSION_KEY,
      serializeChainViewSession(openKeys, scrollTop),
    )
  } catch {
    // 会话存储不可用或配额受限时忽略：只影响刷新恢复，不影响列表使用。
  }
}

export function clearChainViewSession(): void {
  if (typeof window === 'undefined') return
  try {
    window.sessionStorage.removeItem(CHAIN_VIEW_SESSION_KEY)
  } catch {
    // 忽略存储异常
  }
}
