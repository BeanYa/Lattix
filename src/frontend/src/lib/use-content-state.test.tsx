// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, describe, expect, it } from 'vitest'

import { useContentList, useContentState, type ContentUpdater } from './use-content-state'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

describe('useContentState / useContentList', () => {
  afterEach(() => {
    document.body.innerHTML = ''
  })

  it('skips setState and re-render when content is unchanged', async () => {
    let renders = 0
    let updateState: ContentUpdater<{ items: number[]; label: string }> | null = null
    let updateList: ContentUpdater<Array<{ id: number; value: string }>> | null = null
    let latestList: Array<{ id: number; value: string }> = []

    function Probe() {
      renders += 1
      const [state, update] = useContentState({ items: [1, 2], label: 'a' })
      const [list, updateItems] = useContentList<{ id: number; value: string }>(
        [
          { id: 1, value: 'x' },
          { id: 2, value: 'y' },
        ],
        (item) => item.id,
      )
      updateState = update
      updateList = updateItems
      latestList = list
      return <span>{`${state.label}:${list.length}`}</span>
    }

    const host = document.createElement('div')
    document.body.append(host)
    const root = createRoot(host)
    await act(async () => {
      root.render(<Probe />)
    })
    expect(renders).toBe(1)
    const firstList = latestList

    await act(async () => {
      expect(updateState?.({ items: [1, 2], label: 'a' })).toBe(false)
      expect(updateList?.(firstList.map((item) => ({ ...item })))).toBe(false)
    })
    expect(renders).toBe(1)

    await act(async () => {
      expect(updateState?.({ items: [1, 2], label: 'b' })).toBe(true)
    })
    expect(renders).toBe(2)
    const nextList = [
      { id: 1, value: 'x' },
      { id: 2, value: 'changed' },
    ]
    await act(async () => {
      expect(updateList?.(nextList)).toBe(true)
    })
    expect(renders).toBe(3)
    expect(latestList[0]).toBe(firstList[0])
    expect(latestList[1]).toBe(nextList[1])

    await act(async () => root.unmount())
  })
})
