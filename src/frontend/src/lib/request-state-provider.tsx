import { useEffect, useMemo, useState, type ReactNode } from 'react'

import { RequestStateContext } from './request-state-context'
import { requester, type RequestError, type RequestLifecycleEvent } from './requester'

export function RequestStateProvider({ children }: { children: ReactNode }) {
  const [active, setActive] = useState<Map<string, RequestLifecycleEvent>>(() => new Map())
  const [lastTransportError, setLastTransportError] = useState<RequestError | null>(null)

  useEffect(
    () =>
      requester.subscribe((event) => {
        // 静默后台轮询不进入 Context：否则每次轮询 start/finish 都会重建 Map 与 value，
        // 导致整个 AppShell 树（以及所有 useRequestState 消费者）被无意义地重渲染。
        if (event.display === 'silent') return

        setActive((current) => {
          if (event.phase === 'start') {
            if (current.has(event.requestId)) return current
            const next = new Map(current)
            next.set(event.requestId, event)
            return next
          }
          if (!current.has(event.requestId)) return current
          const next = new Map(current)
          next.delete(event.requestId)
          return next
        })

        const transportError = event.phase === 'finish' ? event.error : undefined
        if (
          transportError &&
          (transportError.kind === 'transport' || transportError.kind === 'protocol')
        ) {
          setLastTransportError((current) =>
            current === transportError ? current : transportError,
          )
        }
      }),
    [],
  )

  const value = useMemo(
    () => ({
      pendingCount: active.size,
      foregroundPendingCount: active.size,
      lastTransportError,
    }),
    [active, lastTransportError],
  )

  return <RequestStateContext.Provider value={value}>{children}</RequestStateContext.Provider>
}
