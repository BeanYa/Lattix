// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { QRDialog } from './QRDialog'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

async function flush() {
  await act(async () => {
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
  })
}

let host: HTMLDivElement | null = null
let root: Root | null = null

async function render(text: string, generate: (value: string) => Promise<string>) {
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
  await act(async () => {
    root?.render(<QRDialog text={text} open onClose={() => {}} generate={generate} />)
  })
  await flush()
}

afterEach(async () => {
  if (root) {
    await act(async () => root?.unmount())
    root = null
  }
  host?.remove()
  host = null
  document.body.innerHTML = ''
  vi.restoreAllMocks()
})

describe('QRDialog', () => {
  it('shows loading feedback while generating and renders the QR image on success', async () => {
    let resolveImage: ((dataURL: string) => void) | null = null
    const generate = vi.fn(
      () =>
        new Promise<string>((resolve) => {
          resolveImage = resolve
        }),
    )
    await render('https://sub.example/abc', generate)
    expect(document.body.textContent).toContain('生成中…')

    await act(async () => {
      resolveImage?.('data:image/png;base64,abc')
      await Promise.resolve()
      await Promise.resolve()
    })
    await flush()
    expect(document.body.querySelector('img[alt="订阅二维码"]')?.getAttribute('src')).toBe(
      'data:image/png;base64,abc',
    )
    expect(document.body.textContent).not.toContain('生成中…')
  })

  it('shows an explicit error and can retry after dynamic import/generation failure', async () => {
    const generate = vi
      .fn<(text: string) => Promise<string>>()
      .mockRejectedValueOnce(new Error('Failed to fetch dynamically imported module'))
      .mockResolvedValueOnce('data:image/png;base64,retried')
    await render('https://sub.example/abc', generate)

    expect(document.body.textContent).toContain('二维码加载失败')
    expect(document.body.textContent).not.toContain('生成中…')
    const retryButton = [...document.body.querySelectorAll<HTMLButtonElement>('button')].find(
      (button) => button.textContent?.trim() === '重试',
    )
    expect(retryButton).toBeDefined()

    await act(async () => {
      retryButton?.click()
      await Promise.resolve()
      await Promise.resolve()
    })
    await flush()
    expect(generate).toHaveBeenCalledTimes(2)
    expect(document.body.textContent).not.toContain('二维码加载失败')
    expect(document.body.querySelector('img[alt="订阅二维码"]')?.getAttribute('src')).toBe(
      'data:image/png;base64,retried',
    )
  })
})
