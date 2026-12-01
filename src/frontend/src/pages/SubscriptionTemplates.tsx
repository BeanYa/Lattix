import { useCallback, useEffect, useState, type FormEvent } from 'react'
import { CopyIcon, EyeIcon, FileCode2Icon, PlusIcon, RefreshCwIcon, Trash2Icon } from 'lucide-react'

import { EmptyState, LoadingState, Notice, Page, PageHeader } from '@/components/PagePrimitives'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { api, errorMessage } from '@/lib/api'
import { useAppDialog } from '@/lib/app-dialog'
import { formatDateTime } from '@/lib/format'
import { useOperationProgress } from '@/lib/operation-progress-context'
import { useTimezone } from '@/lib/timezone'
import type { SubscriptionTemplate } from '@/lib/types'

import './subscription-templates.css'

const kinds: Array<{ value: SubscriptionTemplate['kind']; label: string }> = [
  { value: 'portable', label: 'Lattix 中立 YAML' },
  { value: 'acl4ssr', label: 'ACL4SSR INI' },
  { value: 'mihomo', label: 'Mihomo YAML' },
  { value: 'singbox', label: 'Sing-box JSON' },
  { value: 'quanx', label: 'Quantumult X CONF' },
]

export default function SubscriptionTemplates() {
  const { timezone } = useTimezone()
  const { confirm } = useAppDialog()
  const { showOperation } = useOperationProgress()
  const [templates, setTemplates] = useState<SubscriptionTemplate[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [refreshing, setRefreshing] = useState('')
  const [editing, setEditing] = useState<SubscriptionTemplate | null>(null)
  const [preview, setPreview] = useState<SubscriptionTemplate | null>(null)
  const [open, setOpen] = useState(false)
  const [name, setName] = useState('')
  const [kind, setKind] = useState<SubscriptionTemplate['kind']>('portable')
  const [sourceURL, setSourceURL] = useState('')
  const [content, setContent] = useState('')
  const [license, setLicense] = useState('')
  const [saving, setSaving] = useState(false)

  const load = useCallback(async () => {
    try {
      setTemplates(await api.subscriptionTemplates())
    } catch (err) {
      setError(errorMessage(err))
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  const resetForm = () => {
    setEditing(null)
    setName('')
    setKind('portable')
    setSourceURL('')
    setContent('')
    setLicense('')
  }

  const beginEdit = (template?: SubscriptionTemplate) => {
    resetForm()
    if (template) {
      setEditing(template)
      setName(template.name)
      setKind(template.kind)
      setSourceURL(template.source_url)
      setContent(template.content ?? '')
      setLicense(template.license)
    }
    setOpen(true)
  }

  const save = async (event: FormEvent) => {
    event.preventDefault()
    setSaving(true)
    setError('')
    try {
      await api.saveSubscriptionTemplate({
        id: editing?.id,
        name: name.trim(),
        kind,
        source_url: sourceURL.trim(),
        content,
        license: license.trim(),
      })
      setOpen(false)
      resetForm()
      await load()
    } catch (err) {
      setError(errorMessage(err))
    } finally {
      setSaving(false)
    }
  }

  const refresh = async (id = '') => {
    setRefreshing(id || 'all')
    setError('')
    try {
      const { observeId } = await api.refreshSubscriptionTemplates(id)
      if (observeId) showOperation({ observeId })
    } catch (err) {
      setError(errorMessage(err))
    } finally {
      await load()
      setRefreshing('')
    }
  }

  const clone = async (template: SubscriptionTemplate) => {
    try {
      const copy = await api.cloneSubscriptionTemplate(template.id)
      await load()
      beginEdit(copy)
    } catch (err) {
      setError(errorMessage(err))
    }
  }

  const remove = async (template: SubscriptionTemplate) => {
    if (
      !(await confirm({
        title: '删除模板',
        description: `确认删除「${template.name}」？`,
        confirmLabel: '删除模板',
        destructive: true,
      }))
    )
      return
    try {
      await api.deleteSubscriptionTemplate(template.id)
      await load()
    } catch (err) {
      setError(errorMessage(err))
    }
  }

  return (
    <Page className="subtpl-page">
      <PageHeader
        title="订阅模板"
        description="管理订阅转换模板：本地 YAML / INI / CONF 内容或公开 GitHub 文件，支持刷新缓存与克隆。"
        actions={
          <div className="subtpl-actions">
            <button
              type="button"
              className="cg-button"
              onClick={() => refresh()}
              disabled={Boolean(refreshing)}
            >
              <RefreshCwIcon className={refreshing === 'all' ? 'animate-spin' : undefined} />
              刷新全部
            </button>
            <button type="button" className="cg-button is-primary" onClick={() => beginEdit()}>
              <PlusIcon />
              新建模板
            </button>
          </div>
        }
      />
      {error ? <Notice tone="danger">{error}</Notice> : null}
      {loading ? (
        <LoadingState />
      ) : templates.length === 0 ? (
        <EmptyState
          icon={<FileCode2Icon />}
          title="暂无模板"
          description="创建本地模板或添加公开 GitHub 文件"
        />
      ) : (
        <section className="subtpl-mod" aria-label="订阅模板清单">
          <header className="subtpl-mod-head">
            <span className="subtpl-index">TEMPLATES</span>
            <h2 className="subtpl-mod-title">模板清单</h2>
            <span className="subtpl-spacer" />
            <span className="subtpl-mod-meta">
              {String(templates.length).padStart(2, '0')} TEMPLATES
            </span>
          </header>
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>模板</TableHead>
                <TableHead>类型</TableHead>
                <TableHead>来源</TableHead>
                <TableHead>缓存状态</TableHead>
                <TableHead>许可证</TableHead>
                <TableHead>操作</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {templates.map((template) => (
                <TableRow key={template.id}>
                  <TableCell>
                    <div className="subtpl-name">{template.name}</div>
                    <div className="subtpl-id">{template.id}</div>
                  </TableCell>
                  <TableCell>
                    <span className="cg-status">{template.kind}</span>
                  </TableCell>
                  <TableCell>
                    <div className="subtpl-cell-group">
                      <span
                        className={template.origin === 'local' ? 'cg-status is-muted' : 'cg-status'}
                      >
                        {template.origin === 'github'
                          ? 'GitHub'
                          : template.origin === 'builtin'
                            ? '内置'
                            : '本地'}
                      </span>
                      {template.readonly ? <span className="cg-status is-muted">只读</span> : null}
                    </div>
                  </TableCell>
                  <TableCell>
                    {template.last_error ? (
                      <span className="cg-status is-red" title={template.last_error}>
                        刷新失败，沿用缓存
                      </span>
                    ) : template.fetched_at ? (
                      <div className="subtpl-cache">
                        <span className="cg-status is-ok">已缓存</span>
                        <span className="subtpl-cache-time">
                          {formatDateTime(template.fetched_at, timezone)}
                        </span>
                      </div>
                    ) : template.content ? (
                      <span
                        className={
                          template.origin === 'builtin' ? 'cg-status is-ok' : 'cg-status is-muted'
                        }
                      >
                        {template.origin === 'builtin' ? '内置规则' : '本地内容'}
                      </span>
                    ) : (
                      <span className="cg-status is-muted">尚未缓存</span>
                    )}
                  </TableCell>
                  <TableCell>
                    <span className="subtpl-license">{template.license || '-'}</span>
                  </TableCell>
                  <TableCell>
                    <div className="subtpl-row-actions">
                      <button
                        type="button"
                        className="cg-icon-button"
                        title="模板预览"
                        onClick={() => setPreview(template)}
                      >
                        <EyeIcon />
                      </button>
                      {template.origin === 'github' ? (
                        <button
                          type="button"
                          className="cg-icon-button"
                          title="刷新"
                          onClick={() => refresh(template.id)}
                          disabled={Boolean(refreshing)}
                        >
                          <RefreshCwIcon
                            className={refreshing === template.id ? 'animate-spin' : undefined}
                          />
                        </button>
                      ) : null}
                      <button
                        type="button"
                        className="cg-icon-button"
                        title="克隆"
                        onClick={() => clone(template)}
                      >
                        <CopyIcon />
                      </button>
                      {!template.readonly ? (
                        <>
                          <button
                            type="button"
                            className="cg-icon-button"
                            title="编辑"
                            onClick={() => beginEdit(template)}
                          >
                            <FileCode2Icon />
                          </button>
                          <button
                            type="button"
                            className="cg-icon-button is-danger"
                            title="删除"
                            onClick={() => remove(template)}
                          >
                            <Trash2Icon />
                          </button>
                        </>
                      ) : null}
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </section>
      )}

      <Dialog
        open={open}
        onOpenChange={(next) => {
          setOpen(next)
          if (!next) resetForm()
        }}
      >
        <DialogContent className="subtpl-dialog max-h-[90vh] overflow-y-auto sm:max-w-4xl">
          <DialogHeader>
            <DialogTitle>{editing ? '编辑模板' : '新建模板'}</DialogTitle>
            <DialogDescription>
              本地内容保存前会解析校验；GitHub 源仅接受公开的具体文件地址。
            </DialogDescription>
          </DialogHeader>
          <form onSubmit={save} className="subtpl-form">
            <div className="subtpl-form-row">
              <div className="subtpl-field">
                <Label>名称</Label>
                <Input value={name} onChange={(event) => setName(event.target.value)} required />
              </div>
              <div className="subtpl-field">
                <Label>类型</Label>
                <Select
                  value={kind}
                  onValueChange={(value) => value && setKind(value as SubscriptionTemplate['kind'])}
                >
                  <SelectTrigger className="w-full">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {kinds.map((item) => (
                      <SelectItem key={item.value} value={item.value}>
                        {item.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            </div>
            <div className="subtpl-field">
              <Label>公开 GitHub 文件地址（留空则使用本地内容）</Label>
              <Input
                value={sourceURL}
                onChange={(event) => setSourceURL(event.target.value)}
                placeholder="https://github.com/owner/repo/blob/main/path/template.ini"
              />
            </div>
            {!sourceURL ? (
              <div className="subtpl-field">
                <Label>模板内容</Label>
                <textarea
                  className="subtpl-code-input"
                  value={content}
                  onChange={(event) => setContent(event.target.value)}
                  spellCheck={false}
                  required
                />
              </div>
            ) : null}
            <div className="subtpl-field">
              <Label>许可证</Label>
              <Input
                value={license}
                onChange={(event) => setLicense(event.target.value)}
                placeholder="例如 CC BY-SA 4.0"
              />
            </div>
            <DialogFooter>
              <Button type="submit" disabled={saving || !name.trim()}>
                {saving ? '保存中…' : '保存'}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      <Dialog open={preview !== null} onOpenChange={(next) => !next && setPreview(null)}>
        <DialogContent className="subtpl-dialog max-h-[90vh] overflow-y-auto sm:max-w-5xl">
          <DialogHeader>
            <DialogTitle>模板预览</DialogTitle>
            <DialogDescription>{preview?.name} · 未填充 Lattix 用户和链路数据</DialogDescription>
          </DialogHeader>
          <pre className="cg-terminal subtpl-preview">{preview?.content || '尚未取得有效缓存'}</pre>
          <DialogFooter showCloseButton />
        </DialogContent>
      </Dialog>
    </Page>
  )
}
