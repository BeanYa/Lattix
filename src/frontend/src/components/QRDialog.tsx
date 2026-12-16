import { useEffect, useRef, useState } from 'react'

import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'

type QRDialogState =
  | { status: 'idle' }
  | { status: 'loading'; text: string }
  | { status: 'ready'; text: string; dataURL: string }
  | { status: 'error'; text: string }

async function loadQRCodeDataURL(text: string): Promise<string> {
  // 打开对话框时才动态加载 qrcode，避免把二维码编码器打进 /users 与 /subscription 首包。
  const QRCode = (await import('qrcode')).default
  return QRCode.toDataURL(text, { margin: 2, width: 320 })
}

// QRDialog 展示内容的二维码（订阅链接移动端扫码导入，§14）。
export function QRDialog({
  text,
  open,
  onClose,
  generate,
}: {
  text: string
  open: boolean
  onClose: () => void
  /** 可选二维码生成器，供测试注入动态加载/生成失败与重试场景。 */
  generate?: (text: string) => Promise<string>
}) {
  const [attempt, setAttempt] = useState(0)
  const [state, setState] = useState<QRDialogState>({ status: 'idle' })
  const generateRef = useRef(generate)
  generateRef.current = generate

  useEffect(() => {
    let cancelled = false
    if (!open || !text) {
      setState({ status: 'idle' })
      return
    }
    setState({ status: 'loading', text })
    const generateDataURL = async () => {
      try {
        const dataURL = await (generateRef.current ?? loadQRCodeDataURL)(text)
        if (!cancelled) setState({ status: 'ready', text, dataURL })
      } catch {
        if (!cancelled) setState({ status: 'error', text })
      }
    }
    void generateDataURL()
    return () => {
      cancelled = true
    }
  }, [open, text, attempt])

  const current = state.status !== 'idle' && state.text === text ? state : null
  const dataURL = current?.status === 'ready' ? current.dataURL : ''

  return (
    <Dialog open={open} onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="max-w-sm">
        <DialogHeader>
          <DialogTitle>订阅二维码</DialogTitle>
          <DialogDescription>使用移动端客户端扫码导入订阅。</DialogDescription>
        </DialogHeader>
        <div className="cg-qr-box">
          {current?.status === 'error' ? (
            <div role="alert" className="flex flex-col items-center gap-2 text-center">
              <p className="cg-hint">二维码加载失败，请检查网络后重试。</p>
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => setAttempt((value) => value + 1)}
              >
                重试
              </Button>
            </div>
          ) : dataURL ? (
            <img src={dataURL} alt="订阅二维码" className="cg-qr-img" />
          ) : (
            <p className="cg-hint" role="status">
              生成中…
            </p>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}
