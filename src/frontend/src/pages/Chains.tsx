import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useLocation, useSearch } from 'wouter'
import { ChevronDownIcon, PlusIcon, RouteIcon, SearchIcon, TriangleAlertIcon } from 'lucide-react'

import { EmptyState, LoadingState, Notice, Page, PageHeader } from '@/components/PagePrimitives'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { api, errorMessage } from '@/lib/api'
import { useAppDialog } from '@/lib/app-dialog'
import { humanizeBytes } from '@/lib/format'
import { useOperationProgress } from '@/lib/operation-progress-context'
import { isServerBanned } from '@/lib/server-state'
import { useTimezone } from '@/lib/timezone'
import { useContentList, useContentState } from '@/lib/use-content-state'
import { usePolling } from '@/lib/use-polling'
import type { CatalogProbeRegion, Chain, ChainStatsResponse, Server, XrayNode } from '@/lib/types'

import { ChainRow } from './chains/ChainRow'
import {
  buildChainEntries,
  closeVisibleKeys,
  countChainFilters,
  countOpenEntries,
  filterChainEntries,
  openVisibleKeys,
  parseChainDeepLink,
  pruneOpenKeys,
  toggleOpenKey,
  type ChainFilter,
} from './chains/chain-entries'
import { buildChainStatsIndex } from './chains/chain-stats'
import {
  clearChainViewSession,
  consumeChainViewRestore,
  readChainViewSession,
  shouldRestoreChainViewOnLoad,
  writeChainViewSession,
  type ChainViewSession,
} from './chains/chain-view-session'
import { ShareLinkDialog } from './chains/ShareLinkDialog'
import { TrafficHistoryDialog } from './chains/TrafficHistoryDialog'
import { useShareLink } from './chains/use-share-link'
import { useTrafficHistory } from './chains/use-traffic-history'
import { OrchestrationTemplates } from './chains/orchestration/OrchestrationTemplates'

import './chains.css'

const FILTER_OPTIONS: ReadonlyArray<{ id: ChainFilter; label: string }> = [
  { id: 'all', label: '全部' },
  { id: 'active', label: '正常' },
  { id: 'issue', label: '异常/降级' },
  { id: 'relay', label: '中转' },
  { id: 'direct', label: '直连' },
]

export default function Chains() {
  const [location, navigate] = useLocation()
  const searchString = useSearch()
  const { timezone } = useTimezone()
  const { confirm } = useAppDialog()
  const { showOperation } = useOperationProgress()
  const [chains, setChains] = useContentList<Chain>([], (chain) => chain.id)
  const [nodes, setNodes] = useContentList<XrayNode>([], (node) => node.id)
  const [servers, setServers] = useContentList<Server>([], (server) => server.id)
  const [chainStats, setChainStats] = useContentState<ChainStatsResponse | null>(null)
  // 三网测速目标省市（§三网测速）：Ban 标签 hover 详情随之显示测速省市地域。
  const [probeRegion, setProbeRegion] = useState<CatalogProbeRegion | null>(null)
  const [loading, setLoading] = useState(true)
  const [hasLoaded, setHasLoaded] = useState(false)
  const [error, setError] = useState('')
  // 轮询错误单独存放：刷新成功即可自动清除，不覆盖操作类错误横幅。
  const [loadError, setLoadError] = useState('')
  const orchestrationErrors = chains
    .filter((chain) => chain.orchestration_error)
    .map((chain) => ({ name: chain.name, error: chain.orchestration_error as string }))
  const [retrying, setRetrying] = useState<string | null>(null)
  const [query, setQuery] = useState('')
  const [filter, setFilter] = useState<ChainFilter>('all')
  const [deepLinkNotice, setDeepLinkNotice] = useState('')
  const loadRequest = useRef(0)
  const boardRef = useRef<HTMLElement>(null)
  const scrollParentRef = useRef<HTMLElement | null>(null)

  // 普通新访问默认折叠；仅「真实刷新了链路页」时从有界会话状态恢复展开与阅读位置。
  // 普通 SPA 再进入时 navigation timing 仍可能保留 reload，因此由一次性恢复判定兜底。
  const bootRef = useRef<{ restore: boolean; session: ChainViewSession | null } | null>(null)
  if (bootRef.current === null) {
    const restore = shouldRestoreChainViewOnLoad()
    bootRef.current = { restore, session: restore ? readChainViewSession() : null }
  }
  const boot = bootRef.current
  const [openKeys, setOpenKeys] = useState<Set<string>>(() => new Set(boot?.session?.open ?? []))
  const openKeysRef = useRef(openKeys)
  openKeysRef.current = openKeys
  const scrollTopRef = useRef(boot?.session?.scrollTop ?? 0)
  const restoreScrollRef = useRef<number | null>(boot?.session?.scrollTop ?? null)
  const restoreOnceRef = useRef(false)
  const savingReadyRef = useRef(false)
  const locatedDeepLinkRef = useRef<string | null>(null)

  const load = useCallback(
    async (silent = false, signal?: AbortSignal) => {
      const request = ++loadRequest.current
      const options = signal
        ? { signal, ...(silent ? { display: 'silent' as const } : {}) }
        : silent
          ? { display: 'silent' as const }
          : undefined
      try {
        // 链路统计（§链路统计）失败不阻断链路列表：统计位保持旧值展示。
        const [nextChains, nextNodes, nextServers, nextStats] = await Promise.all([
          api.chains(options),
          api.nodes(options),
          api.servers(options),
          api.chainStats(options).catch(() => undefined),
        ])
        if (signal?.aborted || request !== loadRequest.current) return true
        setChains(nextChains)
        setNodes(nextNodes)
        setServers(nextServers)
        if (nextStats !== undefined) setChainStats(nextStats)
        setLoadError('')
        setHasLoaded(true)
        return true
      } catch (err) {
        if (signal?.aborted || request !== loadRequest.current) return true
        setLoadError(errorMessage(err))
        return false
      } finally {
        if (!signal?.aborted && request === loadRequest.current) setLoading(false)
      }
    },
    [setChains, setNodes, setServers, setChainStats],
  )

  usePolling(load, loadRequest, 5000, { topics: ['chains', 'servers', 'stats'] })

  // 三网测速目标省市（§三网测速）：Ban 标签 hover 详情随之显示测速省市地域。
  useEffect(() => {
    api
      .settings()
      .then((s) => setProbeRegion(s.catalog_probe_region))
      .catch(() => {})
  }, [])

  const traffic = useTrafficHistory({ onError: setError })
  const share = useShareLink()

  const entries = useMemo(() => buildChainEntries(chains, nodes), [chains, nodes])
  const statsIndex = useMemo(() => buildChainStatsIndex(chainStats), [chainStats])
  const filterCounts = useMemo(() => countChainFilters(entries), [entries])
  const filteredEntries = useMemo(
    () => filterChainEntries(entries, query, filter),
    [entries, filter, query],
  )
  const deepLink = useMemo(
    () => parseChainDeepLink(location, searchString),
    [location, searchString],
  )

  // 会话滚动：监听 AppShell 的内层滚动容器，仅在刷新恢复完成后开始写入。
  useEffect(() => {
    if (!boot?.restore) {
      clearChainViewSession()
    } else {
      // 本次文档载入只恢复一次；SPA 离开后重新进入不会再次恢复旧状态。
      consumeChainViewRestore()
    }
    const parent = boardRef.current?.closest('.overflow-y-auto') as HTMLElement | null
    if (!parent) return
    scrollParentRef.current = parent
    let raf = 0
    const onScroll = () => {
      scrollTopRef.current = parent.scrollTop
      if (!savingReadyRef.current || raf) return
      raf = requestAnimationFrame(() => {
        raf = 0
        writeChainViewSession(openKeysRef.current, parent.scrollTop)
      })
    }
    parent.addEventListener('scroll', onScroll, { passive: true })
    return () => {
      parent.removeEventListener('scroll', onScroll)
      if (raf) cancelAnimationFrame(raf)
    }
  }, [boot?.restore])

  useEffect(() => {
    writeChainViewSession(openKeys, scrollTopRef.current)
  }, [openKeys])

  // 数据刷新后仅移除已不存在的对象；被筛选隐藏但仍存在的展开状态保留。
  useEffect(() => {
    if (!hasLoaded) return
    const validKeys = new Set(entries.map((entry) => entry.key))
    setOpenKeys((previous) => pruneOpenKeys(previous, validKeys))
  }, [entries, hasLoaded])

  // 深链首次有效载入只定位并展开一次；之后手动收起或轮询刷新不再重新打开。
  useEffect(() => {
    if (!deepLink) {
      locatedDeepLinkRef.current = null
      setDeepLinkNotice((previous) => (previous ? '' : previous))
      return
    }
    if (!hasLoaded) return
    if (locatedDeepLinkRef.current === deepLink.key) return
    locatedDeepLinkRef.current = deepLink.key
    const target = entries.find((entry) => entry.key === deepLink.key)
    if (target) {
      setDeepLinkNotice('')
      setOpenKeys((previous) =>
        previous.has(target.key) ? previous : new Set(previous).add(target.key),
      )
      const rowId = `chain-entry-${target.key}`
      requestAnimationFrame(() => {
        const row = document.getElementById(rowId)
        row?.scrollIntoView?.({ block: 'start' })
      })
      return
    }
    if (deepLink.kind === 'node' && nodes.some((node) => node.id === deepLink.id)) {
      setDeepLinkNotice(`节点 #${deepLink.id} 是链路出口节点，请在所属链路中查看`)
      return
    }
    setDeepLinkNotice(
      `${deepLink.kind === 'chain' ? '链路' : '独立节点'} #${deepLink.id} 不存在或已删除`,
    )
  }, [deepLink, entries, hasLoaded, nodes])

  // 刷新恢复：等首批数据与展开内容渲染后恢复内层滚动位置；深链存在时由深链定位。
  useEffect(() => {
    if (loading || restoreOnceRef.current) return
    restoreOnceRef.current = true
    const saved = restoreScrollRef.current
    restoreScrollRef.current = null
    if (hasLoaded && saved !== null && !deepLink) {
      const raf = requestAnimationFrame(() => {
        const parent =
          scrollParentRef.current ??
          (boardRef.current?.closest('.overflow-y-auto') as HTMLElement | null)
        if (parent) parent.scrollTop = saved
        savingReadyRef.current = true
      })
      return () => cancelAnimationFrame(raf)
    }
    savingReadyRef.current = true
  }, [deepLink, hasLoaded, loading])

  const retryLoad = () => {
    setError('')
    if (!hasLoaded && entries.length === 0) setLoading(true)
    void load()
  }

  const toggleEntry = (key: string) => {
    setOpenKeys((previous) => toggleOpenKey(previous, key))
  }

  const visibleOpenCount = countOpenEntries(openKeys, filteredEntries)
  const canExpandVisible = visibleOpenCount < filteredEntries.length
  const canCollapseVisible = visibleOpenCount > 0
  const expandVisible = () => {
    setOpenKeys((previous) => openVisibleKeys(previous, filteredEntries))
  }
  const collapseVisible = () => {
    setOpenKeys((previous) => closeVisibleKeys(previous, filteredEntries))
  }
  const clearFilters = () => {
    setQuery('')
    setFilter('all')
  }

  // 入口（第一跳）服务器被 Ban 判定的链路集合：行内打「Banned」标
  //（§告警分类 Ban告警；非直连服务器不参与评估，isServerBanned 内一并防御）。
  const unreachableChainIds = useMemo(() => {
    const ids = new Set<number>()
    for (const chain of chains) {
      const entry = chain.hops.find((hop) => hop.role === 'entry')
      if (!entry) continue
      const entryServer = servers.find((server) => server.id === entry.server_id)
      if (entryServer && isServerBanned(entryServer)) ids.add(chain.id)
    }
    return ids
  }, [chains, servers])
  // 标签文案跟随三网测速目标省市：市级目标显示市，否则省（未就绪/缺省回「大陆」）。
  const unreachableLabel = (probeRegion && (probeRegion.city || probeRegion.province)) || '大陆'

  const onForcePublish = async (chain: Chain) => {
    const name = chain.name || `#${chain.id}`
    if (
      !(await confirm({
        title: `强制发布「${name}」`,
        description: `链路「${name}」将立即更新订阅，离线 Agent 的任务继续排队。此操作不会自动回滚。`,
        confirmLabel: '强制发布',
        destructive: true,
        initialFocus: 'cancel',
      }))
    )
      return
    try {
      const { observeId } = await api.forcePublishChain(chain.id)
      if (observeId) showOperation({ observeId })
      load()
    } catch (err) {
      setError(errorMessage(err))
    }
  }

  const onResetTraffic = async (chain: Chain) => {
    const name = chain.name || `#${chain.id}`
    if (
      !(await confirm({
        title: `重置流量「${name}」`,
        description: `重置链路「${name}」及各跳当前显示的累计流量？历史原始计数不会回写 Agent。`,
        confirmLabel: '重置',
        destructive: true,
        initialFocus: 'cancel',
      }))
    )
      return
    try {
      await api.resetChainTraffic(chain.id)
      load()
    } catch (err) {
      setError(errorMessage(err))
    }
  }

  const onRetry = async (chain: Chain) => {
    setRetrying(`relay-${chain.id}`)
    try {
      const { observeId } = await api.retryChain(chain.id)
      if (observeId) showOperation({ observeId })
      load()
    } catch (err) {
      setError(errorMessage(err))
    } finally {
      setRetrying(null)
    }
  }

  const onRetryDirect = async (node: XrayNode) => {
    setRetrying(`direct-${node.id}`)
    try {
      const { observeId } = await api.retryNode(node.id)
      if (observeId) showOperation({ observeId })
      load()
    } catch (err) {
      setError(errorMessage(err))
    } finally {
      setRetrying(null)
    }
  }

  const onDelete = async (chain: Chain) => {
    const name = chain.name || `#${chain.id}`
    if (
      !(await confirm({
        title: `删除链路「${name}」`,
        description: `确定删除链路「${name}」？将逐跳拆除转发/隧道并删除出口节点。`,
        confirmLabel: '删除链路',
        destructive: true,
        initialFocus: 'cancel',
      }))
    ) {
      return
    }
    try {
      const { observeId } = await api.deleteChain(chain.id)
      if (observeId) showOperation({ observeId })
      load()
    } catch (err) {
      setError(errorMessage(err))
    }
  }

  const onDeleteDirect = async (node: XrayNode) => {
    const name = node.name || `#${node.id}`
    if (
      !(await confirm({
        title: `删除直连链路「${name}」`,
        description: `确定删除直连链路「${name}」？将从服务器移除业务入站。`,
        confirmLabel: '删除链路',
        destructive: true,
        initialFocus: 'cancel',
      }))
    ) {
      return
    }
    try {
      const { observeId } = await api.deleteNode(node.id)
      if (observeId) showOperation({ observeId })
      load()
    } catch (err) {
      setError(errorMessage(err))
    }
  }

  const openShareChain = (chain: Chain) => {
    void share.open({
      kind: 'chain',
      id: chain.id,
      name: chain.name || `中转 #${chain.id}`,
      // 外部直链出口没有出口业务节点（node_id=0），不参与用户预选。
      exitNodeId: chain.hops.find((hop) => hop.role === 'exit' && hop.node_id !== 0)?.node_id,
    })
  }

  const openShareNode = (node: XrayNode) => {
    void share.open({
      kind: 'node',
      id: node.id,
      name: node.name || `直连 #${node.id}`,
    })
  }

  const topError = error || (entries.length > 0 ? loadError : '')
  const todayTotal = chainStats ? (chainStats.today_up ?? 0) + (chainStats.today_down ?? 0) : null

  return (
    <Page className="cg-chains">
      <PageHeader
        title="链路"
        description="直连与中转链路的部署状态、跳点拓扑与累计流量，统一在此编排与维护。"
        actions={
          <button
            type="button"
            className="cg-button is-primary"
            onClick={() => navigate('/network/chains/new')}
          >
            <PlusIcon />
            创建链路
          </button>
        }
      />

      {topError ? (
        <Notice
          tone="danger"
          actions={
            <button type="button" className="cg-button is-sm" onClick={retryLoad}>
              重试
            </button>
          }
        >
          {topError}
        </Notice>
      ) : null}
      {orchestrationErrors.length > 0 ? (
        <Notice tone="danger">
          自动编排已暂停：
          {orchestrationErrors.map((item) => `「${item.name}」${item.error}`).join('；')}
          。修改并保存该跳编排后会自动恢复。
        </Notice>
      ) : null}
      {deepLinkNotice ? <Notice tone="warning">{deepLinkNotice}</Notice> : null}

      <section className="cg-chain-board" ref={boardRef}>
        {entries.length > 0 && !loading ? (
          <div className="cg-chain-toolbar">
            <div className="cg-search-wrap">
              <SearchIcon className="cg-search-icon" aria-hidden="true" />
              <input
                type="search"
                className="cg-search-input"
                placeholder="搜名称、跳点或编号"
                title="搜索链路名称、跳点机器、线路编号 L0–L8"
                value={query}
                onChange={(event) => setQuery(event.target.value)}
                aria-label="搜索链路名称、跳点机器、线路编号 L0–L8"
              />
            </div>
            <div className="cg-filter-pills" role="group" aria-label="链路筛选">
              {FILTER_OPTIONS.map((item) => (
                <button
                  key={item.id}
                  type="button"
                  className="cg-filter-pill"
                  aria-pressed={filter === item.id}
                  onClick={() => setFilter(item.id)}
                >
                  <span>{item.label}</span>
                  <span className="cg-filter-count">{filterCounts[item.id]}</span>
                </button>
              ))}
            </div>
            <div className="cg-chain-toolbar-meta">
              <span
                className="cg-chain-today-stat"
                title="链路今日折算流量合计（不含独立节点）；搜索与筛选不改变该合计"
              >
                <span className="cg-chain-today-label">链路今日负载（不含独立节点）</span>
                <strong className="cg-chain-today-value">
                  {todayTotal === null ? '—' : humanizeBytes(todayTotal)}
                </strong>
              </span>
              <div className="cg-chain-bulk" role="group" aria-label="批量展开当前结果">
                <button
                  type="button"
                  className="cg-chain-bulk-btn"
                  disabled={!canExpandVisible}
                  onClick={expandVisible}
                >
                  展开当前结果
                </button>
                <button
                  type="button"
                  className="cg-chain-bulk-btn"
                  disabled={!canCollapseVisible}
                  onClick={collapseVisible}
                >
                  收起当前结果
                </button>
              </div>
              <DropdownMenu>
                <DropdownMenuTrigger
                  render={
                    <button
                      type="button"
                      className="cg-chain-bulk-more"
                      aria-label="当前结果的批量展开操作"
                    />
                  }
                >
                  <span>批量</span>
                  <ChevronDownIcon aria-hidden="true" />
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" className="cg-chain-row-menu">
                  <DropdownMenuItem disabled={!canExpandVisible} onClick={expandVisible}>
                    展开当前结果
                  </DropdownMenuItem>
                  <DropdownMenuItem disabled={!canCollapseVisible} onClick={collapseVisible}>
                    收起当前结果
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          </div>
        ) : null}
        {loading && entries.length === 0 ? (
          <LoadingState className="cg-board-state" />
        ) : !hasLoaded && loadError ? (
          <EmptyState
            className="cg-board-state"
            icon={<TriangleAlertIcon />}
            title="无法加载链路"
            description={loadError}
          >
            <button type="button" className="cg-button is-primary is-sm" onClick={retryLoad}>
              重试
            </button>
          </EmptyState>
        ) : entries.length === 0 ? (
          <EmptyState
            className="cg-board-state"
            icon={<RouteIcon />}
            title="暂无链路"
            description="点击右上角“创建链路”开始"
          >
            <button
              type="button"
              className="cg-button is-primary is-sm"
              onClick={() => navigate('/network/chains/new')}
            >
              创建链路
            </button>
          </EmptyState>
        ) : filteredEntries.length === 0 ? (
          <EmptyState
            className="cg-board-state"
            icon={<RouteIcon />}
            title="未找到匹配的链路"
            description="尝试调整搜索词或切换上方筛选条件"
          >
            <button type="button" className="cg-button is-sm" onClick={clearFilters}>
              清除搜索与筛选
            </button>
          </EmptyState>
        ) : (
          <div className="cg-chain-rows">
            {filteredEntries.map((entry) => (
              <ChainRow
                key={entry.key}
                entry={entry}
                open={openKeys.has(entry.key)}
                onToggle={toggleEntry}
                stats={entry.kind === 'chain' ? statsIndex.byChain.get(entry.id) : undefined}
                statsLoaded={chainStats !== null}
                index={statsIndex}
                servers={servers}
                nodes={nodes}
                timezone={timezone}
                unreachable={
                  entry.kind === 'chain'
                    ? unreachableChainIds.has(entry.id)
                    : isServerBanned(servers.find((server) => server.id === entry.node.server_id))
                }
                unreachableLabel={unreachableLabel}
                retrying={retrying}
                onRetryChain={onRetry}
                onRetryNode={onRetryDirect}
                onForcePublish={onForcePublish}
                onResetTraffic={onResetTraffic}
                onTrafficHistory={traffic.openTraffic}
                onShareChain={openShareChain}
                onShareNode={openShareNode}
                onEditChain={(chain) => navigate(`/network/chains/${chain.id}/edit`)}
                onDeleteChain={onDelete}
                onDeleteNode={onDeleteDirect}
              />
            ))}
          </div>
        )}
        {entries.length > 0 && !loading ? (
          <p className="cg-chain-stats-hint">
            段延迟为 API
            提供的各跳间探测值汇总口径，非端到端业务延迟；今日负载为链路今日折算流量合计；
            独立节点仅展示自身累计流量。
          </p>
        ) : null}
      </section>

      <OrchestrationTemplates />

      <TrafficHistoryDialog controller={traffic} />
      <ShareLinkDialog controller={share} />
    </Page>
  )
}
