import { useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ApiError } from '@/api/client'
import type { GroupItem } from '@/api/group'
import { NodeApi, type ImportResult } from '@/api/node'
import { GroupSelect } from '@/components/node/NodeFormModal'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Field, FieldGroup, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Spinner } from '@/components/ui/spinner'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Textarea } from '@/components/ui/textarea'

// 手动添加（粘贴分享链接）与外部订阅导入共用一个弹窗，两个页签
export function ManualNodeModal({
  open,
  onOpenChange,
  groups,
  onDone,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  groups: GroupItem[]
  onDone: () => void
}) {
  const { t } = useTranslation()
  const [tab, setTab] = useState<'manual' | 'external'>('manual')
  const [links, setLinks] = useState('')
  const [name, setName] = useState('')
  const [url, setUrl] = useState('')
  const [groupIds, setGroupIds] = useState<number[]>([])
  const [loading, setLoading] = useState(false)

  const [prevOpen, setPrevOpen] = useState(open)
  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setLinks('')
      setName('')
      setUrl('')
      setGroupIds([])
    }
  }

  function showResult(result: ImportResult) {
    toast.success(
      t('node.manual.result', {
        added: result.added,
        removed: result.removed,
        kept: result.kept,
        skipped: result.skipped,
      }),
    )
  }

  async function submit(e: FormEvent) {
    e.preventDefault()
    setLoading(true)
    try {
      const result =
        tab === 'manual'
          ? await NodeApi.addManual(links, name.trim(), groupIds)
          : await NodeApi.importExternal(url.trim(), groupIds)
      showResult(result)
      onOpenChange(false)
      onDone()
    } catch (err) {
      // 服务端错误信息是中文原文，直接展示比通用文案更明确
      if (err instanceof ApiError && err.status !== 0 && err.status !== 401 && err.message) {
        toast.error(err.message)
      } else {
        const key = NodeApi.errorKey(err)
        if (key) {
          toast.error(t(key as 'error.server'))
        }
      }
    } finally {
      setLoading(false)
    }
  }

  const canSubmit = tab === 'manual' ? links.trim() !== '' : url.trim() !== ''

  return (
    <Dialog open={open} onOpenChange={(v) => !loading && onOpenChange(v)}>
      <DialogContent className="sm:max-w-[520px]">
        <DialogHeader>
          <DialogTitle>{t('node.manual.title')}</DialogTitle>
        </DialogHeader>
        <form noValidate onSubmit={submit} className="flex min-w-0 flex-col gap-6">
          <Tabs value={tab} onValueChange={(v) => setTab(v as 'manual' | 'external')}>
            <TabsList className="w-full">
              <TabsTrigger value="manual">{t('node.manual.tabManual')}</TabsTrigger>
              <TabsTrigger value="external">{t('node.manual.tabExternal')}</TabsTrigger>
            </TabsList>
            <TabsContent value="manual">
              <FieldGroup>
                <Field>
                  <FieldLabel htmlFor="manual-links">{t('node.manual.links')}</FieldLabel>
                  <Textarea
                    id="manual-links"
                    dir="ltr"
                    rows={6}
                    value={links}
                    placeholder={'vless://…\ntrojan://…\nhysteria2://…'}
                    autoCapitalize="off"
                    spellCheck={false}
                    onChange={(e) => setLinks(e.target.value)}
                  />
                  <p className="text-xs text-muted-foreground">{t('node.manual.linksHint')}</p>
                </Field>
                <Field>
                  <FieldLabel htmlFor="manual-name">{t('node.manual.name')}</FieldLabel>
                  <Input id="manual-name" value={name} maxLength={255} onChange={(e) => setName(e.target.value)} />
                  <p className="text-xs text-muted-foreground">{t('node.manual.nameHint')}</p>
                </Field>
              </FieldGroup>
            </TabsContent>
            <TabsContent value="external">
              <FieldGroup>
                <Field>
                  <FieldLabel htmlFor="external-url">{t('node.manual.url')}</FieldLabel>
                  <Input
                    id="external-url"
                    dir="ltr"
                    value={url}
                    placeholder="https://…"
                    autoCapitalize="off"
                    spellCheck={false}
                    onChange={(e) => setUrl(e.target.value)}
                  />
                  <p className="text-xs text-muted-foreground">{t('node.manual.urlHint')}</p>
                </Field>
              </FieldGroup>
            </TabsContent>
          </Tabs>
          <Field>
            <FieldLabel htmlFor="manual-groups">{t('node.form.groups')}</FieldLabel>
            <GroupSelect id="manual-groups" groups={groups} value={groupIds} onChange={setGroupIds} />
          </Field>
          <DialogFooter>
            <Button type="button" variant="outline" disabled={loading} onClick={() => onOpenChange(false)}>
              {t('common.cancel')}
            </Button>
            <Button type="submit" disabled={loading || !canSubmit}>
              {loading && <Spinner />}
              {tab === 'manual' ? t('node.manual.add') : t('node.manual.import')}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
