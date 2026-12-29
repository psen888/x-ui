import { TriangleAlert } from 'lucide-react'
import { QRCodeSVG } from 'qrcode.react'
import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ApiError } from '@/api/client'
import { SettingApi, SubPath } from '@/api/setting'
import { UserApi, type Subscription, type UserItem } from '@/api/user'
import { ConfirmDialog } from '@/components/ConfirmDialog'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Field, FieldGroup, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Spinner } from '@/components/ui/spinner'
import { Clipboard } from '@/utils/clipboard'

// user 为要查看订阅的用户；每次打开由父组件换 key 重新挂载
export function SubscriptionModal({
  open,
  onOpenChange,
  user,
  onReset,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  user: UserItem | null
  // 重置同时更换了用户的 UUID
  onReset: () => void
}) {
  const { t } = useTranslation()
  const [subscription, setSubscription] = useState<Subscription | null>(null)
  // 加载失败的文案 key
  const [error, setError] = useState<string | null>(null)
  const [resetOpen, setResetOpen] = useState(false)
  // 地址输入框草稿，null 表示跟随已保存地址
  const [draft, setDraft] = useState<string | null>(null)
  const [saving, setSaving] = useState(false)

  const userId = user?.id
  useEffect(() => {
    if (userId === undefined) {
      return
    }
    let stale = false
    UserApi.subscription(userId).then(
      (result) => !stale && setSubscription(result),
      (err) => !stale && setError(UserApi.errorKey(err)),
    )
    return () => {
      stale = true
    }
  }, [userId])

  async function copy(text: string) {
    try {
      await Clipboard.copy(text)
      toast.success(t('common.copied'))
    } catch {
      toast.error(t('common.copyFailed'))
    }
  }

  async function reset() {
    if (!user) {
      return
    }
    try {
      setSubscription(await UserApi.resetSubscription(user.id))
      setDraft(null)
      toast.success(t('user.resetDone'))
      onReset()
    } catch (err) {
      const key = UserApi.errorKey(err)
      if (key) {
        toast.error(t(key as 'error.server'))
      }
    }
  }

  const address = subscription ? `${location.origin}/${subscription.sub_path}/${subscription.token}` : ''
  const shown = draft ?? address
  // 从输入里拆出前缀和最后一段令牌，两部分都可改：
  // 前缀是全局设置（所有用户共用），令牌只属于这个用户
  const draftPath = shown.trim().replace(/\/+$/, '').replace(/^https?:\/\/[^/]+/i, '').replace(/^\/+/, '')
  const draftSegments = draftPath.split('/')
  const draftToken = draftSegments.pop() ?? ''
  const draftSubPath = draftSegments.join('/')
  const tokenChanged = subscription !== null && draftToken !== subscription.token
  const subPathChanged = subscription !== null && draftSubPath !== subscription.sub_path
  const changed = tokenChanged || subPathChanged

  async function save() {
    if (!user || !changed) {
      return
    }
    if (!/^[A-Za-z0-9_-]{4,64}$/.test(draftToken)) {
      toast.error(t('user.subscription.tokenInvalid'))
      return
    }
    if (!SubPath.valid(draftSubPath)) {
      toast.error(t('setting.subPathInvalid'))
      return
    }
    setSaving(true)
    try {
      if (subPathChanged) {
        const settings = await SettingApi.get()
        await SettingApi.update({ ...settings, sub_path: draftSubPath })
      }
      setSubscription(
        tokenChanged ? await UserApi.setSubscriptionToken(user.id, draftToken) : await UserApi.subscription(user.id),
      )
      setDraft(null)
      toast.success(t('user.subscription.saved'))
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        toast.error(t('user.subscription.tokenExists'))
      } else if (err instanceof ApiError && err.status === 400) {
        toast.error(t('user.subscription.tokenInvalid'))
      } else {
        const key = UserApi.errorKey(err)
        if (key) {
          toast.error(t(key as 'error.server'))
        }
      }
    } finally {
      setSaving(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[640px]">
        <DialogHeader>
          <DialogTitle className="wrap-anywhere">
            {t('user.subscription.title', { name: user?.username ?? '' })}
          </DialogTitle>
        </DialogHeader>
        {user && user.status !== 'active' && (
          <Alert className="text-warning">
            <TriangleAlert />
            <AlertDescription>{t(`user.subscription.unavailable.${user.status}`)}</AlertDescription>
          </Alert>
        )}
        {subscription ? (
          <FieldGroup className="min-w-0">
            <Field>
              <FieldLabel htmlFor="subscription-address">{t('user.subscription.address')}</FieldLabel>
              <div className="flex gap-2">
                <Input
                  id="subscription-address"
                  dir="ltr"
                  value={shown}
                  onChange={(e) => setDraft(e.target.value)}
                  onKeyDown={(e) => e.key === 'Enter' && save()}
                  className="min-w-0 flex-1 font-mono max-md:h-11"
                />
                {changed ? (
                  <Button className="max-md:h-11" disabled={saving} onClick={save}>
                    {t('user.subscription.save')}
                  </Button>
                ) : (
                  <Button variant="outline" className="max-md:h-11" onClick={() => copy(address)}>
                    {t('common.copy')}
                  </Button>
                )}
              </div>
              <p className="text-sm text-muted-foreground">{t('user.subscription.customHint')}</p>
            </Field>
            <QRCodeSVG
              value={address}
              title={t('user.subscription.address')}
              size={240}
              marginSize={4}
              className="h-auto max-w-full self-center rounded-md"
            />
            <div>
              <Button variant="outline" className="max-md:h-11" onClick={() => setResetOpen(true)}>
                {t('user.subscription.resetAddress')}
              </Button>
            </div>
          </FieldGroup>
        ) : error ? (
          <div role="alert" className="py-12 text-center text-sm text-destructive">
            {t(error as 'error.server')}
          </div>
        ) : (
          <div className="flex justify-center py-12">
            <Spinner className="size-6" />
          </div>
        )}
        <ConfirmDialog
          open={resetOpen}
          onOpenChange={setResetOpen}
          title={t('user.subscription.resetAddress')}
          description={t('user.subscription.resetConfirm')}
          confirmText={t('user.subscription.reset')}
          onConfirm={reset}
        />
      </DialogContent>
    </Dialog>
  )
}
