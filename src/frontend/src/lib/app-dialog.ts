import { createContext, useContext } from 'react'

export type ConfirmOptions = {
  title: string
  description: string
  confirmLabel?: string
  cancelLabel?: string
  destructive?: boolean
  /**
   * 确认弹窗初始焦点。默认沿用确认按钮；破坏性操作调用方可显式指定取消，
   * 避免回车误触。未指定时保持现有全局行为不变。
   */
  initialFocus?: 'confirm' | 'cancel'
}

export type NoticeOptions = {
  title: string
  description: string
  closeLabel?: string
}

export type AppDialogContextValue = {
  confirm: (options: ConfirmOptions) => Promise<boolean>
  notify: (options: NoticeOptions) => Promise<void>
}

export const AppDialogContext = createContext<AppDialogContextValue | null>(null)

export function useAppDialog(): AppDialogContextValue {
  const context = useContext(AppDialogContext)
  if (!context) {
    throw new Error('useAppDialog must be used within AppDialogProvider')
  }
  return context
}
