import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import {
  CopyIcon,
  EllipsisIcon,
  PlusIcon,
  QrCodeIcon,
  RefreshCwIcon,
  WifiOffIcon,
} from 'lucide-react'

import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { api, errorMessage } from '@/lib/api'
import { useAppDialog } from '@/lib/app-dialog'
import { useTimezone } from '@/lib/timezone'
import type { SubUser, UserDeviceDetail, UserDeviceIPDetail, UserOnlineDetail } from '@/lib/types'

import './online-detail.css'

const ONLINE_POLL_MS = 5000

interface OnlineDialogSession {
  id: number
  open: boolean
  userId: number | null
  key: string
}

function formatClock(value: string | null | undefined, timezone: string): string {
  if (!value) return ''
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return ''
  try {
    return new Intl.DateTimeFormat('zh-CN', {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      hour12: false,
      ...(timezone ? { timeZone: timezone } : {}),
    }).format(date)
  } catch {
    return date.toLocaleString()
  }
}

function ipFamily(address: string): string {
  return address.includes(':') ? 'IPv6' : 'IPv4'
}

function lastActiveLabel(
  kind: string | undefined,
  value: string | null | undefined,
  timezone: string,
): string {
  if (!value) return ''
  const clock = formatClock(value, timezone)
  if (!clock) return ''
  return `${kind === 'reported' ? '最近上报' : '最后活跃'} ${clock}`
}

function IPRows({ ips, timezone }: { ips: UserDeviceIPDetail[]; timezone: string }) {
  if (ips.length === 0) return null
  return (
    <ul className="cg-online-ips">
      {ips.map((ip) => {
        const when = lastActiveLabel(ip.last_active_kind, ip.last_active_at, timezone)
        return (
          <li key={ip.index} className="cg-online-ip-row">
            <span className="cg-online-ip-index" title="本次明细内的 IP 序号">
              #{ip.index}
            </span>
            <span className="cg-online-ip-family">{ipFamily(ip.address)}</span>
            <code className="cg-online-ip-address">{ip.address}</code>
            <span className="cg-online-ip-nodes" title={ip.nodes.join('、')}>
              {ip.nodes.length > 0 ? ip.nodes.join('、') : '节点未知'}
            </span>
            {when ? (
              <span
                className="cg-online-ip-time"
                data-kind={ip.last_active_kind === 'reported' ? 'reported' : 'active'}
              >
                {when}
              </span>
            ) : null}
          </li>
        )
      })}
    </ul>
  )
}

export function OnlineDetailDialog({
  open,
  user,
  onClose,
  onShowQr,
}: {
  open: boolean
  user: SubUser | null
  onClose: () => void
  onShowQr: (url: string) => void
}) {
  const { timezone } = useTimezone()
  const { confirm } = useAppDialog()
  const [detail, setDetail] = useState<UserOnlineDetail | null>(null)
  const [detailOwner, setDetailOwner] = useState<{ sessionId: number; userId: number } | null>(null)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const [errorOwner, setErrorOwner] = useState<number | null>(null)
  const [actionError, setActionError] = useState('')
  const [actionErrorOwner, setActionErrorOwner] = useState<number | null>(null)
  const [adding, setAdding] = useState(false)
  const [newName, setNewName] = useState('')
  const [renamingId, setRenamingId] = useState<number | null>(null)
  const [renameValue, setRenameValue] = useState('')
  const [busy, setBusy] = useState(false)
  const [copiedId, setCopiedId] = useState<number | null>(null)
  const [retryingId, setRetryingId] = useState<number | null>(null)
  const requestSeq = useRef(0)
  const activeAbort = useRef<AbortController | null>(null)
  const userId = user?.id ?? null
  const sessionKey = `${open ? 'open' : 'closed'}:${userId ?? ''}`
  const sessionRef = useRef<OnlineDialogSession>({
    id: 0,
    open: false,
    userId: null,
    key: 'closed:',
  })
  // 渲染期检测 open/userId 变化即推进代际：旧异步回调在新用户/关闭的首帧起
  // 立刻失效（不等 effect 清理），从而不能刷新/覆盖/中止新会话请求。
  if (sessionRef.current.key !== sessionKey) {
    sessionRef.current = {
      id: sessionRef.current.id + 1,
      open,
      userId,
      key: sessionKey,
    }
  }
  const session = sessionRef.current
  const isSessionActive = useCallback((candidate: OnlineDialogSession, targetUserId?: number) => {
    const current = sessionRef.current
    if (current.id !== candidate.id || !current.open || current.userId === null) return false
    return targetUserId === undefined || current.userId === targetUserId
  }, [])
  // 渲染期按 owner 过滤：切换用户/会话的首个 commit 也不会把旧用户明细、错误或
  // 操作状态与 B 标题同时提交（不依赖 effect 事后清空）。
  const visibleDetail =
    detail &&
    detailOwner &&
    detailOwner.sessionId === session.id &&
    detailOwner.userId === session.userId
      ? detail
      : null
  const visibleError = errorOwner === session.id ? error : ''
  const visibleActionError = actionErrorOwner === session.id ? actionError : ''

  const loadDetail = useCallback(
    async (targetUserId: number, silent: boolean, targetSession: OnlineDialogSession) => {
      if (!isSessionActive(targetSession, targetUserId)) return
      activeAbort.current?.abort()
      const controller = new AbortController()
      activeAbort.current = controller
      const request = ++requestSeq.current
      try {
        const next = await api.userOnlineDetail(targetUserId, {
          signal: controller.signal,
          ...(silent ? { display: 'silent' as const } : {}),
        })
        if (request !== requestSeq.current || !isSessionActive(targetSession, targetUserId)) return
        setDetail(next)
        setDetailOwner({ sessionId: targetSession.id, userId: targetUserId })
        setError('')
        setErrorOwner(targetSession.id)
      } catch (err) {
        if (
          controller.signal.aborted ||
          request !== requestSeq.current ||
          !isSessionActive(targetSession, targetUserId)
        ) {
          return
        }
        setError(errorMessage(err))
        setErrorOwner(targetSession.id)
      } finally {
        if (request === requestSeq.current && isSessionActive(targetSession, targetUserId)) {
          setLoading(false)
        }
      }
    },
    [isSessionActive],
  )

  useEffect(() => {
    let currentSession = sessionRef.current
    // StrictMode 会在 setup → cleanup（把 session 置 invalid）→ setup 之间重放
    // effect；二次 setup 必须按当前 props 恢复活跃会话，否则 isSessionActive
    // 永远为 false，首次加载与轮询都不会启动。
    if (
      open &&
      userId !== null &&
      (!currentSession.open ||
        currentSession.userId !== userId ||
        currentSession.key !== sessionKey)
    ) {
      currentSession = {
        id: currentSession.id + 1,
        open: true,
        userId,
        key: sessionKey,
      }
      sessionRef.current = currentSession
    }
    requestSeq.current += 1
    activeAbort.current?.abort()
    activeAbort.current = null
    setDetail(null)
    setDetailOwner(null)
    setLoading(false)
    setError('')
    setErrorOwner(null)
    setActionError('')
    setActionErrorOwner(null)
    setBusy(false)
    setRetryingId(null)
    setAdding(false)
    setNewName('')
    setRenamingId(null)
    setRenameValue('')
    setCopiedId(null)
    if (!open || userId === null) {
      return () => {
        if (sessionRef.current.id === currentSession.id) {
          sessionRef.current = {
            ...currentSession,
            id: currentSession.id + 1,
            open: false,
            userId: null,
            key: `invalidated:${currentSession.id + 1}`,
          }
        }
        activeAbort.current?.abort()
        activeAbort.current = null
      }
    }
    setLoading(true)
    void loadDetail(userId, false, currentSession)
    const timer = window.setInterval(() => {
      if (document.visibilityState === 'hidden') return
      if (!isSessionActive(currentSession, userId)) return
      void loadDetail(userId, true, currentSession)
    }, ONLINE_POLL_MS)
    return () => {
      window.clearInterval(timer)
      if (sessionRef.current.id === currentSession.id) {
        sessionRef.current = {
          ...currentSession,
          id: currentSession.id + 1,
          open: false,
          userId: null,
          key: `invalidated:${currentSession.id + 1}`,
        }
      }
      activeAbort.current?.abort()
      activeAbort.current = null
    }
  }, [open, userId, sessionKey, loadDetail, isSessionActive])

  const refresh = useCallback(
    async (targetUserId: number, targetSession: OnlineDialogSession, silent = true) => {
      if (!isSessionActive(targetSession, targetUserId)) return
      await loadDetail(targetUserId, silent, targetSession)
    },
    [isSessionActive, loadDetail],
  )

  const deviceCountText = useMemo(() => {
    if (
      !visibleDetail ||
      !visibleDetail.online_has_sample ||
      visibleDetail.online_device_count === null
    )
      return '—'
    if (visibleDetail.online_device_count === 0 && visibleDetail.online_unidentified)
      return '— 未识别'
    return String(visibleDetail.online_device_count)
  }, [visibleDetail])

  const ipCountText = useMemo(() => {
    if (
      !visibleDetail ||
      !visibleDetail.online_has_sample ||
      visibleDetail.online_ip_count === null
    )
      return '—'
    return String(visibleDetail.online_ip_count)
  }, [visibleDetail])

  const handleAdd = async (event: FormEvent) => {
    event.preventDefault()
    if (userId === null || busy || !isSessionActive(session, userId)) return
    const targetUserId = userId
    const actionSession = session
    const name = newName.trim()
    if (!name) {
      setActionError('请填写设备名称')
      setActionErrorOwner(actionSession.id)
      return
    }
    setBusy(true)
    setActionError('')
    setActionErrorOwner(actionSession.id)
    try {
      await api.createUserDevice(targetUserId, name)
      if (!isSessionActive(actionSession, targetUserId)) return
      setNewName('')
      setAdding(false)
      await refresh(targetUserId, actionSession)
    } catch (err) {
      if (!isSessionActive(actionSession, targetUserId)) return
      setActionError(errorMessage(err))
      setActionErrorOwner(actionSession.id)
    } finally {
      if (isSessionActive(actionSession, targetUserId)) setBusy(false)
    }
  }

  const handleRename = async (device: UserDeviceDetail) => {
    if (userId === null || busy || !isSessionActive(session, userId)) return
    const targetUserId = userId
    const actionSession = session
    const name = renameValue.trim()
    if (!name) {
      setActionError('请填写设备名称')
      setActionErrorOwner(actionSession.id)
      return
    }
    setBusy(true)
    setActionError('')
    setActionErrorOwner(actionSession.id)
    try {
      await api.renameUserDevice(device.id, name)
      if (!isSessionActive(actionSession, targetUserId)) return
      setRenamingId(null)
      setRenameValue('')
      await refresh(targetUserId, actionSession)
    } catch (err) {
      if (!isSessionActive(actionSession, targetUserId)) return
      setActionError(errorMessage(err))
      setActionErrorOwner(actionSession.id)
    } finally {
      if (isSessionActive(actionSession, targetUserId)) setBusy(false)
    }
  }

  const handleRevoke = async (device: UserDeviceDetail) => {
    if (userId === null || busy || !isSessionActive(session, userId)) return
    const targetUserId = userId
    const actionSession = session
    const confirmed = await confirm({
      title: '撤销设备',
      description: `确认撤销设备「${device.name}」？其专属订阅链接将立即失效；凭据移除会下发到受管节点，离线节点将在重连后同步，既有连接可能存活至节点应用或连接关闭。该设备立即不再计入在线设备。`,
      confirmLabel: '撤销设备',
      destructive: true,
      initialFocus: 'cancel',
    })
    if (!confirmed || !isSessionActive(actionSession, targetUserId)) return
    setBusy(true)
    setActionError('')
    setActionErrorOwner(actionSession.id)
    try {
      await api.revokeUserDevice(device.id)
      if (!isSessionActive(actionSession, targetUserId)) return
      await refresh(targetUserId, actionSession)
    } catch (err) {
      if (!isSessionActive(actionSession, targetUserId)) return
      setActionError(errorMessage(err))
      setActionErrorOwner(actionSession.id)
    } finally {
      if (isSessionActive(actionSession, targetUserId)) setBusy(false)
    }
  }

  const handleRegenerate = async (device: UserDeviceDetail) => {
    if (userId === null || retryingId !== null || !isSessionActive(session, userId)) return
    const targetUserId = userId
    const actionSession = session
    setRetryingId(device.id)
    setActionError('')
    setActionErrorOwner(actionSession.id)
    try {
      await api.regenerateUserDevice(device.id)
      if (!isSessionActive(actionSession, targetUserId)) return
      await refresh(targetUserId, actionSession)
    } catch (err) {
      if (!isSessionActive(actionSession, targetUserId)) return
      setActionError(errorMessage(err))
      setActionErrorOwner(actionSession.id)
    } finally {
      if (isSessionActive(actionSession, targetUserId)) setRetryingId(null)
    }
  }

  const handleCopy = async (device: UserDeviceDetail) => {
    if (userId === null || !isSessionActive(session, userId)) return
    const targetUserId = userId
    const actionSession = session
    try {
      await navigator.clipboard.writeText(device.sub_url)
      if (!isSessionActive(actionSession, targetUserId)) return
      setCopiedId(device.id)
      window.setTimeout(() => {
        if (!isSessionActive(actionSession, targetUserId)) return
        setCopiedId((current) => (current === device.id ? null : current))
      }, 1600)
    } catch {
      if (!isSessionActive(actionSession, targetUserId)) return
      setActionError('复制失败，请长按或手动复制订阅地址')
      setActionErrorOwner(actionSession.id)
    }
  }

  const handleShowQr = (subUrl: string) => {
    if (userId === null || !isSessionActive(session, userId)) return
    onShowQr(subUrl)
  }

  const staleServers = (visibleDetail?.servers ?? []).filter((server) => !server.fresh)
  const notes = visibleDetail?.coverage.notes ?? []
  const unsupported = visibleDetail?.coverage.unsupported_servers ?? []
  const hasContent =
    visibleDetail !== null &&
    (visibleDetail.devices.length > 0 ||
      visibleDetail.unidentified_ips.length > 0 ||
      visibleDetail.online_has_sample)

  return (
    <Dialog open={open} onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="cg-online-dialog [&>*]:min-w-0">
        <DialogHeader>
          <DialogTitle>在线明细{user ? ` · ${user.name}` : ''}</DialogTitle>
          <DialogDescription>
            设备按专属订阅识别；每台设备请单独导入。未识别来源与离线设备分开显示。
          </DialogDescription>
        </DialogHeader>

        <div className="cg-online-body">
          {loading || (!visibleDetail && !visibleError) ? <p className="cg-hint">读取中…</p> : null}

          {visibleError ? (
            <div className="cg-online-error" role="alert">
              <span>在线明细加载失败：{visibleError}</span>
              <Button
                variant="outline"
                size="sm"
                className="cg-online-action"
                onClick={() => userId !== null && void loadDetail(userId, false, session)}
              >
                <RefreshCwIcon />
                重试
              </Button>
            </div>
          ) : null}

          {visibleActionError ? (
            <div className="cg-online-error" role="alert">
              <span>{visibleActionError}</span>
            </div>
          ) : null}

          {visibleDetail ? (
            <>
              <div className="cg-online-summary">
                <div className="cg-online-stat">
                  <span>在线 IP</span>
                  <strong>{ipCountText}</strong>
                </div>
                <div className="cg-online-stat">
                  <span>在线设备</span>
                  <strong>
                    {deviceCountText}
                    {visibleDetail.online_has_sample &&
                    visibleDetail.online_device_count !== null &&
                    visibleDetail.online_device_count > 0 &&
                    visibleDetail.online_unidentified ? (
                      <small>另有未识别</small>
                    ) : null}
                  </strong>
                </div>
                <Button
                  variant="outline"
                  size="sm"
                  className="cg-online-add"
                  disabled={busy}
                  onClick={() => setAdding((value) => !value)}
                >
                  <PlusIcon />
                  {adding ? '取消添加' : '添加设备'}
                </Button>
              </div>

              {adding ? (
                <form className="cg-online-add-form" onSubmit={(event) => void handleAdd(event)}>
                  <label className="sr-only" htmlFor="online-add-device-name">
                    设备名称
                  </label>
                  <input
                    id="online-add-device-name"
                    className="cg-online-input"
                    type="text"
                    maxLength={64}
                    autoFocus
                    placeholder="设备名称，例如 手机 / 笔记本"
                    value={newName}
                    onChange={(event) => setNewName(event.target.value)}
                  />
                  <Button type="submit" size="sm" className="cg-online-action" disabled={busy}>
                    {busy ? '添加中…' : '添加'}
                  </Button>
                </form>
              ) : null}

              <p className="cg-hint cg-online-rule">
                同一条专属订阅在多台设备上使用时，只计为一台。
              </p>

              {!visibleDetail.online_has_sample ? (
                <div className="cg-online-empty">
                  <WifiOffIcon aria-hidden="true" />
                  <div>
                    <strong>尚未收到可信在线样本</strong>
                    <p>受管节点上报遥测后，这里会显示真实在线读数；过期读数不会冒充实时。</p>
                  </div>
                </div>
              ) : null}

              {visibleDetail.devices.length === 0 ? (
                <div className="cg-online-empty">
                  <div>
                    <strong>还没有专属设备</strong>
                    <p>
                      添加设备并复制其专属订阅，在设备上单独导入后才会产生在线记录；新设备在连接前始终没有在线记录。
                    </p>
                    {!adding ? (
                      <Button
                        variant="outline"
                        size="sm"
                        className="cg-online-action"
                        onClick={() => setAdding(true)}
                      >
                        <PlusIcon />
                        添加第一台设备
                      </Button>
                    ) : null}
                  </div>
                </div>
              ) : (
                <section className="cg-online-devices" aria-label="设备列表">
                  {visibleDetail.devices.map((device) => {
                    const onlineText =
                      device.online === null ? '— 暂无读数' : device.online ? '在线' : '离线'
                    const lastActive = lastActiveLabel(
                      device.last_active_kind,
                      device.last_active_at,
                      timezone,
                    )
                    return (
                      <article
                        key={device.public_id}
                        className="cg-online-device"
                        data-online={device.online === true ? 'true' : 'false'}
                      >
                        <header className="cg-online-device-head">
                          <div className="cg-online-device-ident">
                            {renamingId === device.id ? (
                              <form
                                className="cg-online-rename"
                                onSubmit={(event) => {
                                  event.preventDefault()
                                  void handleRename(device)
                                }}
                              >
                                <label className="sr-only" htmlFor={`rename-${device.id}`}>
                                  重命名设备 {device.name}
                                </label>
                                <input
                                  id={`rename-${device.id}`}
                                  className="cg-online-input"
                                  type="text"
                                  maxLength={64}
                                  autoFocus
                                  value={renameValue}
                                  onChange={(event) => setRenameValue(event.target.value)}
                                  onKeyDown={(event) => {
                                    if (event.key === 'Escape') {
                                      event.preventDefault()
                                      event.stopPropagation()
                                      setRenamingId(null)
                                      setRenameValue('')
                                    }
                                  }}
                                />
                                <Button
                                  type="submit"
                                  size="sm"
                                  className="cg-online-action"
                                  disabled={busy}
                                >
                                  保存
                                </Button>
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="sm"
                                  className="cg-online-action"
                                  onClick={() => {
                                    setRenamingId(null)
                                    setRenameValue('')
                                  }}
                                >
                                  取消
                                </Button>
                              </form>
                            ) : (
                              <>
                                <h4 className="cg-online-device-name" title={device.name}>
                                  {device.name}
                                </h4>
                                <span
                                  className="cg-online-status"
                                  data-state={
                                    device.online === null
                                      ? 'unknown'
                                      : device.online
                                        ? 'online'
                                        : 'offline'
                                  }
                                >
                                  {onlineText}
                                </span>
                                <span className="cg-online-device-meta">
                                  {device.online
                                    ? device.ip_count > 0
                                      ? `${device.ip_count} 个 IP`
                                      : device.address_hidden
                                        ? '地址不可见'
                                        : '0 个 IP'
                                    : '无在线 IP'}
                                  {lastActive ? ` · ${lastActive}` : ''}
                                </span>
                              </>
                            )}
                          </div>
                          <DropdownMenu>
                            <DropdownMenuTrigger
                              render={
                                <Button
                                  variant="outline"
                                  size="sm"
                                  className="cg-online-manage cg-online-action"
                                  aria-label={`管理设备 ${device.name}`}
                                  disabled={busy || renamingId === device.id}
                                />
                              }
                            >
                              <EllipsisIcon />
                              管理
                            </DropdownMenuTrigger>
                            <DropdownMenuContent align="end" className="cg-online-menu">
                              <DropdownMenuItem onClick={() => void handleCopy(device)}>
                                <CopyIcon />
                                {copiedId === device.id ? '已复制专属订阅' : '复制专属订阅'}
                              </DropdownMenuItem>
                              <DropdownMenuItem onClick={() => handleShowQr(device.sub_url)}>
                                <QrCodeIcon />
                                展示二维码
                              </DropdownMenuItem>
                              <DropdownMenuItem
                                onClick={() => {
                                  setRenamingId(device.id)
                                  setRenameValue(device.name)
                                }}
                              >
                                改名
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem
                                variant="destructive"
                                onClick={() => void handleRevoke(device)}
                              >
                                撤销设备
                              </DropdownMenuItem>
                            </DropdownMenuContent>
                          </DropdownMenu>
                        </header>

                        {device.generation_status === 'error' || device.sync_error ? (
                          <div className="cg-online-device-error" role="status">
                            <span>
                              {device.generation_status === 'error'
                                ? `专属订阅生成失败：${device.generation_error || '未知错误'}`
                                : device.sync_error}
                            </span>
                            <Button
                              variant="outline"
                              size="sm"
                              className="cg-online-action"
                              disabled={retryingId === device.id}
                              onClick={() => void handleRegenerate(device)}
                            >
                              <RefreshCwIcon />
                              {retryingId === device.id ? '重试中…' : '重试'}
                            </Button>
                          </div>
                        ) : null}

                        {device.ips.length > 0 ? (
                          <IPRows ips={device.ips} timezone={timezone} />
                        ) : device.online && device.address_hidden ? (
                          <p className="cg-online-device-empty cg-online-relay-only">
                            连接来自可信中继，客户端地址不可见
                            {device.servers && device.servers.length > 0
                              ? `（${device.servers.join('、')}）`
                              : ''}
                            ；仍按专属设备计为在线。
                          </p>
                        ) : (
                          <p className="cg-online-device-empty">
                            {device.online === null
                              ? '暂无在线读数'
                              : device.online
                                ? '正在等待连接源地址'
                                : '当前离线'}
                          </p>
                        )}
                      </article>
                    )
                  })}
                </section>
              )}

              {visibleDetail.unidentified_ips.length > 0 ? (
                <section className="cg-online-unidentified" aria-label="未识别来源">
                  <header>
                    <h4>未识别来源</h4>
                    <span>旧订阅或不支持识别的连接；未知来源不按台数推测。</span>
                  </header>
                  <IPRows ips={visibleDetail.unidentified_ips} timezone={timezone} />
                </section>
              ) : null}

              <footer className="cg-online-foot">
                <p>
                  {visibleDetail.updated_at
                    ? `读数更新于 ${formatClock(visibleDetail.updated_at, timezone)}（新鲜度 ${visibleDetail.freshness_seconds} 秒）`
                    : '尚无在线读数样本'}
                  {!visibleDetail.online_has_sample ? ' · 过期读数不计入' : ''}
                </p>
                {staleServers.length > 0 ? (
                  <p className="cg-online-stale">
                    以下节点读数已过期，未计入当前读数：
                    {staleServers.map((server) => server.alias).join('、')}
                  </p>
                ) : null}
                {notes.length > 0 || unsupported.length > 0 ? (
                  <details className="cg-online-coverage">
                    <summary>采集范围与限制</summary>
                    <ul>
                      {unsupported.map((server) => (
                        <li key={server.server_id}>
                          {server.alias}：{server.reason}
                        </li>
                      ))}
                      {notes.map((note, index) => (
                        <li key={index}>{note}</li>
                      ))}
                    </ul>
                  </details>
                ) : null}
                {visibleDetail.coverage.supported_servers > 0 ? (
                  <p className="cg-online-supported">
                    已覆盖 {visibleDetail.coverage.supported_servers}{' '}
                    台支持设备凭据的受管服务器；集群读数按用户与
                    IP、用户与设备分别去重，单机读数只在节点内去重，不将各节点数相加当全局数。
                  </p>
                ) : null}
                {!hasContent ? <span className="sr-only">暂无在线明细</span> : null}
              </footer>
            </>
          ) : null}
        </div>
      </DialogContent>
    </Dialog>
  )
}
