import type { ReactNode } from 'react'

/** 模块头：强调色索引标签 + 中文标题 + 右侧 meta / 操作（被控统计各面板共用）。 */
export function RuntimeModuleHead({
  tab,
  title,
  id,
  meta,
  children,
}: {
  tab: string
  title: string
  id?: string
  meta?: ReactNode
  children?: ReactNode
}) {
  return (
    <header className="rt-mod-head">
      <span className="rt-tab">{tab}</span>
      <h2 className="rt-mod-title" id={id}>
        {title}
      </h2>
      {meta ? <span className="rt-mod-meta">{meta}</span> : null}
      {children ? <div className="rt-head-actions">{children}</div> : null}
    </header>
  )
}
