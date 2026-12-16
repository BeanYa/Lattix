import { describe, expect, it } from 'vitest'

import { isSameData, reconcileArray } from './equality'

describe('isSameData', () => {
  it('compares primitives, nested objects and arrays by content', () => {
    expect(isSameData(null, null)).toBe(true)
    expect(isSameData(undefined, undefined)).toBe(true)
    expect(isSameData(1, 1)).toBe(true)
    expect(isSameData(1, 2)).toBe(false)
    expect(isSameData({ a: 1, b: { c: [1, 2] } }, { a: 1, b: { c: [1, 2] } })).toBe(true)
    expect(isSameData({ a: 1, b: { c: [1, 2] } }, { a: 1, b: { c: [1, 3] } })).toBe(false)
    expect(isSameData({ a: 1 }, { a: 1, b: undefined })).toBe(false)
    expect(isSameData([1, 2], [1, 2, 3])).toBe(false)
  })
})

describe('reconcileArray', () => {
  it('returns the previous array reference when all items are deeply equal', () => {
    const previous = [
      { id: 1, value: 'a' },
      { id: 2, value: 'b' },
    ]
    const next = [
      { id: 1, value: 'a' },
      { id: 2, value: 'b' },
    ]
    expect(reconcileArray(previous, next, (item) => item.id)).toBe(previous)
  })

  it('reuses unchanged item references and replaces only changed items', () => {
    const previous = [
      { id: 1, value: 'a' },
      { id: 2, value: 'b' },
    ]
    const changed = { id: 2, value: 'changed' }
    const next = [{ id: 1, value: 'a' }, changed]
    const merged = reconcileArray(previous, next, (item) => item.id)
    expect(merged).not.toBe(previous)
    expect(merged[0]).toBe(previous[0])
    expect(merged[1]).toBe(changed)
  })

  it('reuses item references even when order changes', () => {
    const first = { id: 1, value: 'a' }
    const second = { id: 2, value: 'b' }
    const merged = reconcileArray(
      [first, second],
      [
        { id: 2, value: 'b' },
        { id: 1, value: 'a' },
      ],
      (item) => item.id,
    )
    expect(merged).toEqual([second, first])
    expect(merged[0]).toBe(second)
    expect(merged[1]).toBe(first)
  })
})
