/* oxlint-disable react/only-export-components -- shared module: tooltip component + anchor helpers */
import { createPortal } from 'react-dom'
import type { ReactNode } from 'react'

export interface TipAnchor {
  x: number
  y: number
}

/** anchorFromElement 取元素外接框顶部中心作为 tooltip 定位点（键盘聚焦用）。 */
export function anchorFromElement(element: Element | null): TipAnchor {
  if (!element) return { x: 24, y: 24 }
  const rect = element.getBoundingClientRect()
  return { x: rect.left + rect.width / 2, y: rect.top }
}

/** anchorFromPointer 取鼠标当前位置作为 tooltip 定位点（指针悬停用）。 */
export function anchorFromPointer(event: { clientX: number; clientY: number }): TipAnchor {
  const x = Number.isFinite(event.clientX) ? event.clientX : 24
  const y = Number.isFinite(event.clientY) ? event.clientY : 24
  return { x, y }
}

const TIP_WIDTH = 276

/**
 * FloatingTip 通过 portal 渲染到 body 的只读提示层：模块容器带 overflow: hidden，
 * 挂在行内的提示会被圆角裁切，因此统一 portal + fixed 定位并做视口夹取。
 */
export function FloatingTip({ x, y, children }: TipAnchor & { children: ReactNode }) {
  if (typeof document === 'undefined') return null
  const viewportWidth =
    typeof window !== 'undefined' && Number.isFinite(window.innerWidth) ? window.innerWidth : 1280
  const maxLeft = Math.max(12, viewportWidth - TIP_WIDTH - 12)
  const left = Math.min(Math.max(12, x - TIP_WIDTH / 2), maxLeft)
  const placeBelow = y < 260
  const top = placeBelow ? y + 16 : y - 12
  return createPortal(
    <div
      className="rt-tip"
      role="tooltip"
      data-placement={placeBelow ? 'bottom' : 'top'}
      style={{
        left,
        top,
        width: `min(${TIP_WIDTH}px, calc(100vw - 24px))`,
        transform: placeBelow ? undefined : 'translateY(-100%)',
      }}
    >
      {children}
    </div>,
    document.body,
  )
}
