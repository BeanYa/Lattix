export interface GridItemRect {
  id: number
  left: number
  top: number
  right: number
  bottom: number
}

/**
 * 将给定的有序 ID 子集回填到原服务器数组中这些 ID 所占据的槽位，
 * 未出现在 orderedIds 中的服务器（例如另一面板分组、筛选态隐藏项或新到达数据）
 * 保持原有相对位置不变。
 */
export function applyServerSubsetOrder<T extends { id: number }>(
  servers: readonly T[],
  orderedIds: readonly number[],
): T[] {
  const byId = new Map<number, T>()
  for (const server of servers) {
    byId.set(server.id, server)
  }

  const normalizedIds: number[] = []
  const subsetSet = new Set<number>()
  for (const id of orderedIds) {
    if (byId.has(id) && !subsetSet.has(id)) {
      subsetSet.add(id)
      normalizedIds.push(id)
    }
  }

  if (normalizedIds.length <= 1) {
    return [...servers]
  }

  let cursor = 0
  return servers.map((server) => {
    if (!subsetSet.has(server.id)) {
      return server
    }
    const nextId = normalizedIds[cursor++]
    return byId.get(nextId) ?? server
  })
}

export function moveItemInList<T>(items: readonly T[], fromIndex: number, toIndex: number): T[] {
  if (
    fromIndex === toIndex ||
    fromIndex < 0 ||
    toIndex < 0 ||
    fromIndex >= items.length ||
    toIndex >= items.length
  ) {
    return [...items]
  }
  const next = [...items]
  const [moved] = next.splice(fromIndex, 1)
  next.splice(toIndex, 0, moved)
  return next
}

export function reorderIdsByStep(ids: readonly number[], id: number, delta: -1 | 1): number[] {
  const fromIndex = ids.indexOf(id)
  if (fromIndex === -1) return [...ids]
  const toIndex = fromIndex + delta
  if (toIndex < 0 || toIndex >= ids.length) return [...ids]
  return moveItemInList(ids, fromIndex, toIndex)
}

/**
 * 拖拽过程中后台轮询更新列表时，保留当前拖拽预览顺序，
 * 移除已删除项并将新增项追加到末尾。
 */
export function reconcilePreviewIds(
  previewIds: readonly number[],
  latestIds: readonly number[],
): number[] {
  const latestSet = new Set(latestIds)
  const kept: number[] = []
  const keptSet = new Set<number>()

  for (const id of previewIds) {
    if (latestSet.has(id) && !keptSet.has(id)) {
      kept.push(id)
      keptSet.add(id)
    }
  }

  for (const id of latestIds) {
    if (!keptSet.has(id)) {
      kept.push(id)
      keptSet.add(id)
    }
  }

  return kept
}

export function sameIdOrder(a: readonly number[], b: readonly number[]): boolean {
  return a.length === b.length && a.every((id, index) => id === b[index])
}

/**
 * 解析计算样式中的 2D/3D 矩阵平移分量，用于在 FLIP 动画进行中还原卡片真实布局槽位，
 * 避免命中检测因卡片尚在动画途中而发生往返抖动。
 */
export function parseTranslate2D(transform: string): { x: number; y: number } {
  if (!transform || transform === 'none') return { x: 0, y: 0 }
  const match2d = transform.match(/^matrix\(([^)]+)\)$/)
  if (match2d) {
    const parts = match2d[1].split(',').map((part) => Number(part.trim()))
    if (parts.length === 6 && Number.isFinite(parts[4]) && Number.isFinite(parts[5])) {
      return { x: parts[4], y: parts[5] }
    }
  }
  const match3d = transform.match(/^matrix3d\(([^)]+)\)$/)
  if (match3d) {
    const parts = match3d[1].split(',').map((part) => Number(part.trim()))
    if (parts.length === 16 && Number.isFinite(parts[12]) && Number.isFinite(parts[13])) {
      return { x: parts[12], y: parts[13] }
    }
  }
  return { x: 0, y: 0 }
}

function pointInRect(
  x: number,
  y: number,
  rect: { left: number; top: number; right: number; bottom: number },
): boolean {
  return x >= rect.left && x <= rect.right && y >= rect.top && y <= rect.bottom
}

/**
 * 2D CSS Grid 命中检测：
 * 1. 若指针落入任意非被拖拽卡片的边界框内，返回该卡片及索引；
 * 2. 若指针位于网格容器末行右侧或末尾卡片下方的空白尾区，返回末尾卡片槽位；
 * 3. 指针在网格外部或卡片间隙时返回 null（保持当前预览不变）。
 */
export function findGridDropTargetIndex(
  rects: readonly GridItemRect[],
  draggedId: number,
  pointerX: number,
  pointerY: number,
  gridRect?: { left: number; top: number; right: number; bottom: number } | null,
): { targetId: number; targetIndex: number } | null {
  for (let i = 0; i < rects.length; i++) {
    const rect = rects[i]
    if (rect.id === draggedId) continue
    if (pointInRect(pointerX, pointerY, rect)) {
      return { targetId: rect.id, targetIndex: i }
    }
  }

  if (rects.length > 0 && gridRect && pointInRect(pointerX, pointerY, gridRect)) {
    const lastIndex = rects.length - 1
    const last = rects[lastIndex]
    const inTrailingArea =
      pointerY > last.bottom ||
      (pointerY >= last.top && pointerY <= last.bottom && pointerX > last.right)
    if (inTrailingArea && last.id !== draggedId) {
      return { targetId: last.id, targetIndex: lastIndex }
    }
  }

  return null
}
