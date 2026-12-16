import {
  Component,
  lazy,
  Suspense,
  useMemo,
  useState,
  type ComponentType,
  type ReactNode,
} from 'react'

import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'

import type { TrafficStatsDialogController } from './use-traffic-stats-dialog'

type TrafficStatsDialogComponent = ComponentType<{
  controller: TrafficStatsDialogController
}>
type TrafficStatsDialogModule = { default: TrafficStatsDialogComponent }

/** 仅在弹窗实际打开时动态加载 TrafficStatsDialog（内部引入 ECharts）。 */
async function loadTrafficStatsDialog(): Promise<TrafficStatsDialogModule> {
  const module = await import('./TrafficStatsDialog')
  return { default: module.TrafficStatsDialog }
}

function TrafficStatsDialogLoading({ onClose }: { onClose: () => void }) {
  return (
    <Dialog open onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="max-w-sm">
        <DialogHeader>
          <DialogTitle>流量统计</DialogTitle>
          <DialogDescription>正在加载流量统计组件…</DialogDescription>
        </DialogHeader>
        <p role="status" className="text-sm text-muted-foreground">
          正在加载图表组件，请稍候…
        </p>
      </DialogContent>
    </Dialog>
  )
}

function TrafficStatsDialogLoadError({
  onRetry,
  onClose,
}: {
  onRetry: () => void
  onClose: () => void
}) {
  return (
    <Dialog open onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="max-w-sm">
        <DialogHeader>
          <DialogTitle>流量统计加载失败</DialogTitle>
          <DialogDescription>
            流量统计组件暂时无法加载，可能是面板更新后页面资源版本已变化。
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-wrap justify-end gap-2">
          <Button type="button" variant="outline" size="sm" onClick={onRetry}>
            重试
          </Button>
          <Button type="button" size="sm" onClick={() => window.location.reload()}>
            刷新页面
          </Button>
        </div>
      </DialogContent>
    </Dialog>
  )
}

interface DialogErrorBoundaryProps {
  children: ReactNode
  onRetry: () => void
  onClose: () => void
}

class DialogErrorBoundary extends Component<DialogErrorBoundaryProps, { hasError: boolean }> {
  state = { hasError: false }

  static getDerivedStateFromError() {
    return { hasError: true }
  }

  handleRetry = () => {
    this.setState({ hasError: false })
    this.props.onRetry()
  }

  render() {
    if (this.state.hasError) {
      return <TrafficStatsDialogLoadError onRetry={this.handleRetry} onClose={this.props.onClose} />
    }
    return this.props.children
  }
}

export function LazyTrafficStatsDialog({
  controller,
  loadDialog = loadTrafficStatsDialog,
}: {
  controller: TrafficStatsDialogController
  /** 可选加载器，供测试注入懒加载失败/重试场景。 */
  loadDialog?: () => Promise<TrafficStatsDialogModule>
}) {
  const [attempt, setAttempt] = useState(0)
  // 重试时重建 lazy 实例，重新触发动态 import，而不是复用已 reject 的 React.lazy 缓存。
  const LazyDialog = useMemo(() => {
    void attempt
    return lazy(loadDialog)
  }, [loadDialog, attempt])

  return (
    <DialogErrorBoundary
      onRetry={() => setAttempt((current) => current + 1)}
      onClose={controller.close}
    >
      <Suspense fallback={<TrafficStatsDialogLoading onClose={controller.close} />}>
        <LazyDialog controller={controller} />
      </Suspense>
    </DialogErrorBoundary>
  )
}
