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
  return navigationEntry()?.type === 'reload'
}

function navigationEntry(): PerformanceNavigationTiming | null {
  if (typeof performance === 'undefined' || typeof performance.getEntriesByType !== 'function') {
    return null
  }
  const entries = performance.getEntriesByType('navigation') as
    PerformanceNavigationTiming[] | undefined
  return entries?.[0] ?? null
}

function isChainPagePath(pathname: string): boolean {
  return (
    pathname === '/network/chains' ||
    pathname === '/chains' ||
    /^\/network\/chains\/\d+$/.test(pathname) ||
    /^\/network\/nodes\/\d+$/.test(pathname)
  )
}

// 同一文档内的 SPA 跳转不会更新 navigation timing，type 会一直是首次载入时的值；
// 用一次性消费标记保证刷新链路页后离开再进入、或刷新其它页后再进入都不恢复旧状态。
let reloadRestoreConsumed = false

/**
 * 只有「当前文档本身就是刷新载入的链路页」才恢复会话状态：
 * navigation timing 的 name 是文档最初 URL（不随 SPA pushState 改变），据此识别刷新的是链路页；
 * 且每次文档载入只允许消费一次，避免 SPA 再进入时误恢复。
 */
export function shouldRestoreChainViewOnLoad(): boolean {
  if (reloadRestoreConsumed) return false
  const entry = navigationEntry()
  if (!entry || entry.type !== 'reload') return false
  if (typeof entry.name !== 'string' || !entry.name) return false
  try {
    const base = typeof window !== 'undefined' ? window.location.href : 'http://localhost/'
    const pathname = new URL(entry.name, base).pathname
    return isChainPagePath(pathname)
  } catch {
    return false
  }
}

export function consumeChainViewRestore(): void {
  reloadRestoreConsumed = true
}

/** 仅测试用：重置一次性刷新恢复标记（同一文档内多次挂载的回归测试需要独立起点）。 */
export function resetChainViewRestoreStateForTests(): void {
  reloadRestoreConsumed = false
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
