/**
 * 轻量结构/内容相等校验：轮询结果落地前用它判断数据是否真的变化，
 * 避免数据未变时以新对象/新数组引用触发整页重渲染。
 */
export function isSameData(left: unknown, right: unknown): boolean {
  if (Object.is(left, right)) return true
  if (typeof left !== typeof right || left === null || right === null) return false
  if (typeof left !== 'object') return false

  if (Array.isArray(left) || Array.isArray(right)) {
    if (!Array.isArray(left) || !Array.isArray(right) || left.length !== right.length) return false
    for (let index = 0; index < left.length; index += 1) {
      if (!isSameData(left[index], right[index])) return false
    }
    return true
  }

  const leftRecord = left as Record<string, unknown>
  const rightRecord = right as Record<string, unknown>
  const leftKeys = Object.keys(leftRecord)
  const rightKeys = Object.keys(rightRecord)
  if (leftKeys.length !== rightKeys.length) return false
  for (const key of leftKeys) {
    if (!Object.prototype.hasOwnProperty.call(rightRecord, key)) return false
    if (!isSameData(leftRecord[key], rightRecord[key])) return false
  }
  return true
}

/**
 * 合并新列表时复用内容未变化的旧条目引用（按 keyOf 匹配，缺省按索引），
 * 让 React.memo 卡片在单条数据变化时只重渲染真正变化的那一张。
 * 整表内容未变化时直接返回 previous 数组引用。
 */
export function reconcileArray<T>(
  previous: readonly T[],
  next: readonly T[],
  keyOf?: (item: T) => unknown,
): T[] {
  if (isSameData(previous, next)) return previous as T[]

  if (!keyOf) {
    if (previous.length !== next.length) return next as T[]
    const merged = next.map((item, index) =>
      isSameData(previous[index], item) ? previous[index] : item,
    )
    const unchanged = merged.every((item, index) => item === previous[index])
    return unchanged ? (previous as T[]) : merged
  }

  const previousByKey = new Map<unknown, T>()
  for (const item of previous) previousByKey.set(keyOf(item), item)
  const merged = next.map((item) => {
    const previousItem = previousByKey.get(keyOf(item))
    return previousItem !== undefined && isSameData(previousItem, item) ? previousItem : item
  })
  if (
    merged.length === previous.length &&
    merged.every((item, index) => item === previous[index])
  ) {
    return previous as T[]
  }
  return merged
}
