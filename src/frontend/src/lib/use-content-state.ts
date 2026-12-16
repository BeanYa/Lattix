import { useCallback, useRef, useState } from 'react'

import { isSameData, reconcileArray } from './equality'

export type ContentUpdater<T> = (next: T) => boolean

/**
 * useContentState 是带内容相等校验的 useState：
 * 新值与当前值内容相同时直接跳过 setState（返回 false），从源头避免无变化轮询触发重渲染。
 */
export function useContentState<T>(
  initial: T,
  merge?: (previous: T, next: T) => T,
): readonly [T, ContentUpdater<T>] {
  const [value, setValue] = useState<T>(initial)
  const valueRef = useRef(value)
  valueRef.current = value
  const mergeRef = useRef(merge)
  mergeRef.current = merge

  const update = useCallback((next: T) => {
    const current = valueRef.current
    const resolved = mergeRef.current
      ? mergeRef.current(current, next)
      : isSameData(current, next)
        ? current
        : next
    if (Object.is(resolved, current)) return false
    valueRef.current = resolved
    setValue(resolved)
    return true
  }, [])

  return [value, update] as const
}

/**
 * useContentList 在 useContentState 基础上复用内容未变化的条目引用，
 * 供卡片/列表类轮询数据使用。
 */
export function useContentList<T>(
  initial: T[],
  keyOf?: (item: T) => unknown,
): readonly [T[], ContentUpdater<T[]>] {
  return useContentState<T[]>(initial, (previous, next) => reconcileArray(previous, next, keyOf))
}
