import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type MouseEvent as ReactMouseEvent,
  type PointerEvent as ReactPointerEvent,
} from 'react'

import {
  findGridDropTargetIndex,
  moveItemInList,
  parseTranslate2D,
  reconcilePreviewIds,
  reorderIdsByStep,
  sameIdOrder,
  type GridItemRect,
} from './server-card-order'

const DRAG_THRESHOLD_PX = 4
const SWAP_HYSTERESIS_PX = 16
const AUTO_SCROLL_EDGE_PX = 64
const AUTO_SCROLL_MAX_STEP_PX = 14

export interface ActiveGridDrag<T extends { id: number }> {
  id: number
  item: T
  width: number
  height: number
  initialX: number
  initialY: number
}

interface HandleProps {
  onPointerDown: (event: ReactPointerEvent<HTMLButtonElement>) => void
  onKeyDown: (event: ReactKeyboardEvent<HTMLButtonElement>) => void
  onClick: (event: ReactMouseEvent<HTMLButtonElement>) => void
}

interface PendingDragSession<T extends { id: number }> {
  id: number
  item: T
  pointerId: number
  startX: number
  startY: number
  offsetX: number
  offsetY: number
  width: number
  height: number
  initialRectLeft: number
  initialRectTop: number
  initialIds: number[]
  active: boolean
}

function findScrollContainer(element: HTMLElement | null): HTMLElement | null {
  let current = element?.parentElement ?? null
  while (current) {
    const style = window.getComputedStyle(current)
    const overflowY = style.overflowY
    if (
      (overflowY === 'auto' || overflowY === 'scroll') &&
      current.scrollHeight > current.clientHeight
    ) {
      return current
    }
    current = current.parentElement
  }
  return document.scrollingElement instanceof HTMLElement ? document.scrollingElement : null
}

function prefersReducedMotion(): boolean {
  return (
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-reduced-motion: reduce)').matches
  )
}

export function useSortableGrid<T extends { id: number }>({
  items,
  disabled,
  onReorder,
  getLabel,
}: {
  items: readonly T[]
  disabled: boolean
  onReorder?: (orderedIds: number[]) => void
  getLabel: (item: T) => string
}) {
  const gridRef = useRef<HTMLDivElement | null>(null)
  const overlayRef = useRef<HTMLDivElement | null>(null)
  const cardRefs = useRef<Map<number, HTMLElement>>(new Map())
  const handleRefs = useRef<Map<number, HTMLButtonElement>>(new Map())
  const flipCleanupTimers = useRef<Map<number, number>>(new Map())
  const pendingFlipRectsRef = useRef<Map<number, DOMRect> | null>(null)

  const [previewIds, setPreviewIds] = useState<number[] | null>(null)
  const [activeDrag, setActiveDrag] = useState<ActiveGridDrag<T> | null>(null)
  const [announcement, setAnnouncement] = useState('')

  const itemsRef = useRef(items)
  itemsRef.current = items
  const disabledRef = useRef(disabled)
  disabledRef.current = disabled
  const onReorderRef = useRef(onReorder)
  onReorderRef.current = onReorder
  const getLabelRef = useRef(getLabel)
  getLabelRef.current = getLabel

  const sessionRef = useRef<PendingDragSession<T> | null>(null)
  const previewIdsRef = useRef<number[] | null>(null)
  const lastPointerRef = useRef<{ x: number; y: number } | null>(null)
  const lastSwapPointRef = useRef<{ x: number; y: number } | null>(null)
  const autoScrollRafRef = useRef<number | null>(null)
  const cleanupListenersRef = useRef<(() => void) | null>(null)
  const cardRefCallbacks = useRef(new Map<number, (element: HTMLElement | null) => void>())
  const handleRefCallbacks = useRef(new Map<number, (element: HTMLButtonElement | null) => void>())
  const handlePropsCache = useRef(new WeakMap<T, HandleProps>())

  const latestIds = useMemo(() => items.map((item) => item.id), [items])

  const reconciledPreviewIds = useMemo(() => {
    if (!previewIds) return null
    return reconcilePreviewIds(previewIds, latestIds)
  }, [latestIds, previewIds])
  previewIdsRef.current = reconciledPreviewIds

  const orderedItems = useMemo(() => {
    if (!reconciledPreviewIds) return [...items]
    const byId = new Map(items.map((item) => [item.id, item]))
    return reconciledPreviewIds
      .map((id) => byId.get(id))
      .filter((item): item is T => item !== undefined)
  }, [items, reconciledPreviewIds])

  // 按 id 缓存 ref 回调，避免卡片 React.memo 因 ref 引用变化被无效重渲染/DOM 解绑重绑。
  const setCardRef = useCallback((id: number) => {
    const cache = cardRefCallbacks.current
    let callback = cache.get(id)
    if (!callback) {
      callback = (element: HTMLElement | null) => {
        if (element) {
          cardRefs.current.set(id, element)
        } else {
          cardRefs.current.delete(id)
        }
      }
      cache.set(id, callback)
    }
    return callback
  }, [])

  const setHandleRef = useCallback((id: number) => {
    const cache = handleRefCallbacks.current
    let callback = cache.get(id)
    if (!callback) {
      callback = (element: HTMLButtonElement | null) => {
        if (element) {
          handleRefs.current.set(id, element)
        } else {
          handleRefs.current.delete(id)
        }
      }
      cache.set(id, callback)
    }
    return callback
  }, [])

  const stopAutoScroll = useCallback(() => {
    if (autoScrollRafRef.current !== null) {
      window.cancelAnimationFrame(autoScrollRafRef.current)
      autoScrollRafRef.current = null
    }
  }, [])

  const resetDragState = useCallback(() => {
    stopAutoScroll()
    cleanupListenersRef.current?.()
    cleanupListenersRef.current = null
    sessionRef.current = null
    lastPointerRef.current = null
    lastSwapPointRef.current = null
    pendingFlipRectsRef.current = null
    document.body.classList.remove('sv-dragging-cursor')
    setPreviewIds(null)
    setActiveDrag(null)
  }, [stopAutoScroll])

  const cancelDrag = useCallback(() => {
    const current = sessionRef.current
    if (!current) return
    const hadActive = current.active
    const label = getLabelRef.current(current.item)
    resetDragState()
    if (hadActive) {
      setAnnouncement(`已取消拖动 ${label}`)
    }
  }, [resetDragState])

  useEffect(() => {
    if (disabled && sessionRef.current) {
      cancelDrag()
    }
  }, [cancelDrag, disabled])

  useEffect(() => {
    const timers = flipCleanupTimers.current
    return () => {
      stopAutoScroll()
      cleanupListenersRef.current?.()
      cleanupListenersRef.current = null
      document.body.classList.remove('sv-dragging-cursor')
      for (const timer of timers.values()) {
        window.clearTimeout(timer)
      }
      timers.clear()
    }
  }, [stopAutoScroll])

  const updatePreviewAtPointer = useCallback((clientX: number, clientY: number) => {
    const session = sessionRef.current
    if (!session || !session.active) return

    const currentIds = previewIdsRef.current ?? itemsRef.current.map((candidate) => candidate.id)
    const draggedIndex = currentIds.indexOf(session.id)
    if (draggedIndex === -1) return

    const lastSwap = lastSwapPointRef.current
    if (lastSwap && Math.hypot(clientX - lastSwap.x, clientY - lastSwap.y) < SWAP_HYSTERESIS_PX) {
      return
    }

    const rects: GridItemRect[] = []
    for (const id of currentIds) {
      const el = cardRefs.current.get(id)
      if (!el) continue
      const rect = el.getBoundingClientRect()
      const translate = parseTranslate2D(window.getComputedStyle(el).transform)
      rects.push({
        id,
        left: rect.left - translate.x,
        top: rect.top - translate.y,
        right: rect.right - translate.x,
        bottom: rect.bottom - translate.y,
      })
    }

    const gridRect = gridRef.current?.getBoundingClientRect() ?? null
    const hit = findGridDropTargetIndex(rects, session.id, clientX, clientY, gridRect)
    if (!hit || hit.targetIndex === draggedIndex) return

    const nextIds = moveItemInList(currentIds, draggedIndex, hit.targetIndex)
    if (sameIdOrder(currentIds, nextIds)) return

    const prevRects = new Map<number, DOMRect>()
    for (const [id, el] of cardRefs.current.entries()) {
      prevRects.set(id, el.getBoundingClientRect())
    }
    pendingFlipRectsRef.current = prevRects
    lastSwapPointRef.current = { x: clientX, y: clientY }
    previewIdsRef.current = nextIds
    setPreviewIds(nextIds)
  }, [])

  const startAutoScrollLoop = useCallback(() => {
    if (autoScrollRafRef.current !== null) return
    const step = () => {
      autoScrollRafRef.current = null
      const session = sessionRef.current
      const pointer = lastPointerRef.current
      if (!session || !session.active || !pointer) return

      const container = findScrollContainer(gridRef.current)
      if (!container) return

      const isRootScroller = container === document.documentElement || container === document.body
      const topEdge = isRootScroller ? 0 : container.getBoundingClientRect().top
      const bottomEdge = isRootScroller
        ? window.innerHeight
        : container.getBoundingClientRect().bottom

      let deltaY = 0
      if (pointer.y < topEdge + AUTO_SCROLL_EDGE_PX) {
        const ratio = Math.min(1, (topEdge + AUTO_SCROLL_EDGE_PX - pointer.y) / AUTO_SCROLL_EDGE_PX)
        deltaY = -Math.ceil(ratio * AUTO_SCROLL_MAX_STEP_PX)
      } else if (pointer.y > bottomEdge - AUTO_SCROLL_EDGE_PX) {
        const ratio = Math.min(
          1,
          (pointer.y - (bottomEdge - AUTO_SCROLL_EDGE_PX)) / AUTO_SCROLL_EDGE_PX,
        )
        deltaY = Math.ceil(ratio * AUTO_SCROLL_MAX_STEP_PX)
      }

      if (deltaY !== 0) {
        const prevScrollTop = container.scrollTop
        container.scrollTop += deltaY
        if (container.scrollTop !== prevScrollTop) {
          updatePreviewAtPointer(pointer.x, pointer.y)
        }
        autoScrollRafRef.current = window.requestAnimationFrame(step)
      }
    }
    autoScrollRafRef.current = window.requestAnimationFrame(step)
  }, [updatePreviewAtPointer])

  useLayoutEffect(() => {
    if (!activeDrag || !overlayRef.current) return
    const pointer = lastPointerRef.current
    const session = sessionRef.current
    const x = pointer && session ? pointer.x - session.offsetX : activeDrag.initialX
    const y = pointer && session ? pointer.y - session.offsetY : activeDrag.initialY
    overlayRef.current.style.transform = `translate3d(${x}px, ${y}px, 0)`
  }, [activeDrag])

  // FLIP 动画：重排后让邻居卡片平滑过渡到新槽位。
  useLayoutEffect(() => {
    const prevRects = pendingFlipRectsRef.current
    if (!prevRects) return
    pendingFlipRectsRef.current = null

    if (prefersReducedMotion()) return

    const activeId = activeDrag?.id ?? null
    for (const [id, el] of cardRefs.current.entries()) {
      if (id === activeId) continue
      const prev = prevRects.get(id)
      if (!prev) continue

      const existingTimer = flipCleanupTimers.current.get(id)
      if (existingTimer !== undefined) {
        window.clearTimeout(existingTimer)
        flipCleanupTimers.current.delete(id)
      }

      el.style.transition = 'none'
      el.style.transform = ''
      const next = el.getBoundingClientRect()
      const dx = prev.left - next.left
      const dy = prev.top - next.top
      if (Math.abs(dx) < 0.5 && Math.abs(dy) < 0.5) {
        el.style.transition = ''
        continue
      }

      el.style.transform = `translate3d(${dx}px, ${dy}px, 0)`
      el.getBoundingClientRect()
      el.style.transition = 'transform 180ms cubic-bezier(0.2, 0, 0, 1)'
      el.style.transform = ''

      const finish = () => {
        el.style.transition = ''
        el.removeEventListener('transitionend', onEnd)
        const timer = flipCleanupTimers.current.get(id)
        if (timer !== undefined) {
          window.clearTimeout(timer)
          flipCleanupTimers.current.delete(id)
        }
      }
      const onEnd = (event: TransitionEvent) => {
        if (event.target === el && event.propertyName === 'transform') {
          finish()
        }
      }
      el.addEventListener('transitionend', onEnd)
      flipCleanupTimers.current.set(id, window.setTimeout(finish, 240))
    }
  }, [activeDrag?.id, reconciledPreviewIds])

  const beginPointerDrag = useCallback(
    (item: T, event: ReactPointerEvent<HTMLButtonElement>) => {
      if (disabledRef.current || event.button !== 0 || !event.isPrimary) return
      event.stopPropagation()

      const cardEl = cardRefs.current.get(item.id)
      if (!cardEl) return

      resetDragState()

      const rect = cardEl.getBoundingClientRect()
      const initialIds = itemsRef.current.map((entry) => entry.id)
      const session: PendingDragSession<T> = {
        id: item.id,
        item,
        pointerId: event.pointerId,
        startX: event.clientX,
        startY: event.clientY,
        offsetX: event.clientX - rect.left,
        offsetY: event.clientY - rect.top,
        width: rect.width,
        height: rect.height,
        initialRectLeft: rect.left,
        initialRectTop: rect.top,
        initialIds,
        active: false,
      }
      sessionRef.current = session

      const blockTrailingClick = () => {
        const handler = (clickEvent: MouseEvent) => {
          clickEvent.preventDefault()
          clickEvent.stopPropagation()
          window.clearTimeout(timer)
        }
        const timer = window.setTimeout(() => {
          window.removeEventListener('click', handler, { capture: true })
        }, 0)
        window.addEventListener('click', handler, { capture: true, once: true })
      }

      const onPointerMove = (moveEvent: PointerEvent) => {
        const current = sessionRef.current
        if (!current || moveEvent.pointerId !== current.pointerId) return
        if (disabledRef.current) {
          cancelDrag()
          return
        }

        lastPointerRef.current = { x: moveEvent.clientX, y: moveEvent.clientY }

        if (!current.active) {
          const distance = Math.hypot(
            moveEvent.clientX - current.startX,
            moveEvent.clientY - current.startY,
          )
          if (distance < DRAG_THRESHOLD_PX) return

          current.active = true
          document.body.classList.add('sv-dragging-cursor')
          previewIdsRef.current = [...current.initialIds]
          setPreviewIds([...current.initialIds])
          setActiveDrag({
            id: current.id,
            item: current.item,
            width: current.width,
            height: current.height,
            initialX: moveEvent.clientX - current.offsetX,
            initialY: moveEvent.clientY - current.offsetY,
          })
          setAnnouncement(`开始拖动 ${getLabelRef.current(current.item)}`)
        }

        moveEvent.preventDefault()
        if (overlayRef.current) {
          const x = moveEvent.clientX - current.offsetX
          const y = moveEvent.clientY - current.offsetY
          overlayRef.current.style.transform = `translate3d(${x}px, ${y}px, 0)`
        }

        updatePreviewAtPointer(moveEvent.clientX, moveEvent.clientY)
        startAutoScrollLoop()
      }

      const onPointerUp = (upEvent: PointerEvent) => {
        const current = sessionRef.current
        if (!current || upEvent.pointerId !== current.pointerId) return
        const wasActive = current.active
        const finalIds = previewIdsRef.current ?? current.initialIds
        const initialIdsSnapshot = current.initialIds
        const label = getLabelRef.current(current.item)

        resetDragState()

        if (!wasActive) return
        blockTrailingClick()

        if (!sameIdOrder(initialIdsSnapshot, finalIds)) {
          const toIndex = finalIds.indexOf(current.id)
          setAnnouncement(
            toIndex >= 0 ? `已将 ${label} 移动到第 ${toIndex + 1} 位` : `已更新 ${label} 位置`,
          )
          onReorderRef.current?.(finalIds)
        } else {
          setAnnouncement(`${label} 位置未改变`)
        }
      }

      const onPointerCancel = (cancelEvent: PointerEvent) => {
        const current = sessionRef.current
        if (!current || cancelEvent.pointerId !== current.pointerId) return
        cancelDrag()
      }

      const onKeyDown = (keyEvent: KeyboardEvent) => {
        if (keyEvent.key === 'Escape') {
          keyEvent.preventDefault()
          cancelDrag()
        }
      }

      const onBlur = () => {
        cancelDrag()
      }

      window.addEventListener('pointermove', onPointerMove, { passive: false })
      window.addEventListener('pointerup', onPointerUp)
      window.addEventListener('pointercancel', onPointerCancel)
      window.addEventListener('keydown', onKeyDown)
      window.addEventListener('blur', onBlur)

      cleanupListenersRef.current = () => {
        window.removeEventListener('pointermove', onPointerMove)
        window.removeEventListener('pointerup', onPointerUp)
        window.removeEventListener('pointercancel', onPointerCancel)
        window.removeEventListener('keydown', onKeyDown)
        window.removeEventListener('blur', onBlur)
      }
    },
    [cancelDrag, resetDragState, startAutoScrollLoop, updatePreviewAtPointer],
  )

  const handleKeyDown = useCallback((item: T, event: ReactKeyboardEvent<HTMLButtonElement>) => {
    if (disabledRef.current || !onReorderRef.current) return
    let delta: -1 | 1 | null = null
    if (event.key === 'ArrowLeft' || event.key === 'ArrowUp') delta = -1
    else if (event.key === 'ArrowRight' || event.key === 'ArrowDown') delta = 1
    if (delta === null) return

    event.preventDefault()
    event.stopPropagation()

    const currentIds = itemsRef.current.map((entry) => entry.id)
    const nextIds = reorderIdsByStep(currentIds, item.id, delta)
    if (sameIdOrder(currentIds, nextIds)) return

    const nextIndex = nextIds.indexOf(item.id)
    setAnnouncement(`已将 ${getLabelRef.current(item)} 移动到第 ${nextIndex + 1} 位`)
    onReorderRef.current(nextIds)

    window.requestAnimationFrame(() => {
      handleRefs.current.get(item.id)?.focus()
    })
  }, [])

  // 同一 item 对象复用同一组拖拽回调；数据未变的卡片在 memo 下不会因回调变化重渲染。
  const getHandleProps = useCallback(
    (item: T) => {
      const cache = handlePropsCache.current
      const cached = cache.get(item)
      if (cached) return cached
      const props: HandleProps = {
        onPointerDown: (event) => beginPointerDrag(item, event),
        onKeyDown: (event) => handleKeyDown(item, event),
        onClick: (event) => {
          event.stopPropagation()
        },
      }
      cache.set(item, props)
      return props
    },
    [beginPointerDrag, handleKeyDown],
  )

  return {
    gridRef,
    overlayRef,
    orderedItems,
    activeDrag,
    isDragging: activeDrag !== null,
    announcement,
    setCardRef,
    setHandleRef,
    getHandleProps,
  }
}
