// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { expect, it } from 'vitest'

import { AppDialogProvider } from './AppDialogProvider'
import { useAppDialog, type ConfirmOptions } from '@/lib/app-dialog'

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

function Probe({ options }: { options: ConfirmOptions }) {
  const { confirm } = useAppDialog()
  return (
    <button type="button" onClick={() => void confirm(options)}>
      打开确认
    </button>
  )
}

async function openConfirm(options: ConfirmOptions) {
  const host = document.createElement('div')
  document.body.append(host)
  const root = createRoot(host)
  await act(async () => {
    root.render(
      <AppDialogProvider>
        <Probe options={options} />
      </AppDialogProvider>,
    )
  })
  const trigger = host.querySelector('button') as HTMLButtonElement
  await act(async () => trigger.click())
  return { host, root }
}

it('破坏性操作显式指定 initialFocus=cancel 时默认聚焦取消，避免误触删除', async () => {
  const { host, root } = await openConfirm({
    title: '删除链路「A」',
    description: '确定删除链路「A」？',
    confirmLabel: '删除链路',
    destructive: true,
    initialFocus: 'cancel',
  })
  try {
    const buttons = [...document.body.querySelectorAll('button')]
    const cancel = buttons.find((button) => button.textContent === '取消') as HTMLButtonElement
    const confirmButton = buttons.find(
      (button) => button.textContent === '删除链路',
    ) as HTMLButtonElement
    expect(cancel).toBeTruthy()
    expect(confirmButton).toBeTruthy()
    expect(document.activeElement).toBe(cancel)
  } finally {
    await act(async () => root.unmount())
    host.remove()
    document.body.innerHTML = ''
  }
})

it('未指定 initialFocus 时保持既有默认行为（聚焦确认按钮）', async () => {
  const { host, root } = await openConfirm({
    title: '删除链路「A」',
    description: '确定删除链路「A」？',
    confirmLabel: '删除链路',
    destructive: true,
  })
  try {
    const buttons = [...document.body.querySelectorAll('button')]
    const confirmButton = buttons.find(
      (button) => button.textContent === '删除链路',
    ) as HTMLButtonElement
    expect(confirmButton).toBeTruthy()
    expect(document.activeElement).toBe(confirmButton)
  } finally {
    await act(async () => root.unmount())
    host.remove()
    document.body.innerHTML = ''
  }
})
