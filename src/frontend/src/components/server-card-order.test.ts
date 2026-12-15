import { describe, expect, it } from 'vitest'

import {
  applyServerSubsetOrder,
  findGridDropTargetIndex,
  moveItemInList,
  parseTranslate2D,
  reconcilePreviewIds,
  reorderIdsByStep,
  sameIdOrder,
  type GridItemRect,
} from './server-card-order'

describe('server-card-order', () => {
  it('applyServerSubsetOrder preserves untouched items in their original slots', () => {
    const servers = [
      { id: 1, kind: 'managed', alias: 'm1' },
      { id: 10, kind: 'external', alias: 'e1' },
      { id: 2, kind: 'managed', alias: 'm2' },
      { id: 3, kind: 'managed', alias: 'm3' },
      { id: 20, kind: 'external', alias: 'e2' },
      { id: 4, kind: 'managed', alias: 'm4' },
    ]

    const reorderedManaged = applyServerSubsetOrder(servers, [3, 1, 2])
    expect(reorderedManaged.map((item) => item.id)).toEqual([3, 10, 1, 2, 20, 4])

    const reorderedExternal = applyServerSubsetOrder(reorderedManaged, [20, 10])
    expect(reorderedExternal.map((item) => item.id)).toEqual([3, 20, 1, 2, 10, 4])
  })

  it('applyServerSubsetOrder dedupes and ignores unknown server IDs', () => {
    const servers = [{ id: 1 }, { id: 2 }, { id: 3 }]
    const result = applyServerSubsetOrder(servers, [3, 999, 1, 3, 2])
    expect(result.map((item) => item.id)).toEqual([3, 1, 2])
  })

  it('moveItemInList moves elements cleanly and ignores out-of-bounds indices', () => {
    expect(moveItemInList([10, 20, 30, 40], 0, 2)).toEqual([20, 30, 10, 40])
    expect(moveItemInList([10, 20, 30, 40], 3, 1)).toEqual([10, 40, 20, 30])
    expect(moveItemInList([10, 20], 1, 1)).toEqual([10, 20])
    expect(moveItemInList([10, 20], -1, 0)).toEqual([10, 20])
    expect(moveItemInList([10, 20], 0, 5)).toEqual([10, 20])
  })

  it('reorderIdsByStep shifts an item left or right and clamps at boundaries', () => {
    expect(reorderIdsByStep([1, 2, 3], 1, -1)).toEqual([1, 2, 3])
    expect(reorderIdsByStep([1, 2, 3], 1, 1)).toEqual([2, 1, 3])
    expect(reorderIdsByStep([1, 2, 3], 3, -1)).toEqual([1, 3, 2])
    expect(reorderIdsByStep([1, 2, 3], 3, 1)).toEqual([1, 2, 3])
    expect(reorderIdsByStep([1, 2, 3], 99, 1)).toEqual([1, 2, 3])
  })

  it('reconcilePreviewIds drops deleted IDs and appends newly added IDs', () => {
    expect(reconcilePreviewIds([3, 1, 2], [1, 3, 4])).toEqual([3, 1, 4])
    expect(reconcilePreviewIds([2, 1], [1, 2])).toEqual([2, 1])
  })

  it('sameIdOrder compares length and element equality', () => {
    expect(sameIdOrder([1, 2, 3], [1, 2, 3])).toBe(true)
    expect(sameIdOrder([1, 2, 3], [1, 3, 2])).toBe(false)
    expect(sameIdOrder([1, 2], [1, 2, 3])).toBe(false)
  })

  it('parseTranslate2D extracts translation offsets from matrix and matrix3d', () => {
    expect(parseTranslate2D('none')).toEqual({ x: 0, y: 0 })
    expect(parseTranslate2D('')).toEqual({ x: 0, y: 0 })
    expect(parseTranslate2D('matrix(1, 0, 0, 1, 120.5, -36)')).toEqual({ x: 120.5, y: -36 })
    expect(parseTranslate2D('matrix3d(1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 392, 0, 0, 1)')).toEqual({
      x: 392,
      y: 0,
    })
  })

  it('findGridDropTargetIndex detects card hits, trailing area, and ignores gaps/self', () => {
    const rects: GridItemRect[] = [
      { id: 1, left: 0, top: 0, right: 300, bottom: 200 },
      { id: 2, left: 320, top: 0, right: 620, bottom: 200 },
      { id: 3, left: 0, top: 220, right: 300, bottom: 420 },
    ]
    const gridRect = { left: 0, top: 0, right: 620, bottom: 440 }

    expect(findGridDropTargetIndex(rects, 1, 100, 100, gridRect)).toBeNull()
    expect(findGridDropTargetIndex(rects, 1, 310, 100, gridRect)).toBeNull()
    expect(findGridDropTargetIndex(rects, 1, 400, 120, gridRect)).toEqual({
      targetId: 2,
      targetIndex: 1,
    })
    expect(findGridDropTargetIndex(rects, 1, 450, 300, gridRect)).toEqual({
      targetId: 3,
      targetIndex: 2,
    })
    expect(findGridDropTargetIndex(rects, 3, 450, 300, gridRect)).toBeNull()
    expect(findGridDropTargetIndex(rects, 1, 700, 300, gridRect)).toBeNull()
  })
})
