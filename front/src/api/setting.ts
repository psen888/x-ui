import { api, ApiError } from './client'

export interface Settings {
  // IANA 时区名
  timezone: string
  // 面板 HTTPS 使用的证书，0 表示不启用
  certificate_id: number
  subscription_name: string
  // 订阅地址前缀，如 api/sub
  sub_path: string
}

export class SubscriptionName {
  static valid(name: string): boolean {
    return [...name.trim()].length <= 128 && !/[\p{Cc}\p{Zl}\p{Zp}/\\]/u.test(name)
  }
}

export class SubPath {
  // 与后端校验一致：1-4 段，每段字母数字 - _，且不与面板路径冲突
  static valid(path: string): boolean {
    const segments = path.trim().split('/')
    if (path.trim().length > 64 || segments.length > 4) return false
    if (!segments.every((seg) => /^[A-Za-z0-9_-]{1,32}$/.test(seg))) return false
    if (['assets', 'login', 'plans', 'users', 'nodes', 'groups', 'certificates', 'dns-accounts', 'settings'].includes(segments[0])) return false
    if (segments[0] === 'api' && (segments.length < 2 || ['login','me','settings','nodes','cores','groups','plans','subscription-templates','users','inbounds','dns','certificates','proxy','server'].includes(segments[1]))) return false
    return true
  }
}

export class SettingApi {
  static get(): Promise<Settings> {
    return api.get<Settings>('/settings')
  }

  static update(settings: Settings): Promise<Settings> {
    return api.put<Settings>('/settings', settings)
  }

  // 设置接口错误对应的文案 key；401 已由 ApiClient 跳转登录页，返回 null 表示不提示
  static errorKey(err: unknown): string | null {
    if (!(err instanceof ApiError)) {
      return 'error.server'
    }
    switch (err.status) {
      case 0:
        return 'error.network'
      case 400:
        return 'setting.error.invalid'
      case 401:
        return null
      default:
        return 'error.server'
    }
  }
}

export type TemplateFormat = 'clash' | 'stash' | 'sing-box'

export interface SubscriptionTemplate {
  format: TemplateFormat
  content: string
  subscription_name: string
}

export class SubscriptionTemplateApi {
  static list(): Promise<SubscriptionTemplate[]> {
    return api.get<SubscriptionTemplate[]>('/subscription-templates')
  }

  // content 为空时恢复默认模板；返回正在使用的模板
  static update(format: TemplateFormat, content: string, subscriptionName?: string): Promise<SubscriptionTemplate> {
    return api.put<SubscriptionTemplate>(`/subscription-templates/${format}`, { content, subscription_name: subscriptionName })
  }

  // 同 SettingApi.errorKey
  static errorKey(err: unknown): string | null {
    if (err instanceof ApiError && err.status === 400) {
      return 'setting.template.error.invalid'
    }
    if (err instanceof ApiError && err.status === 413) {
      return 'setting.template.error.tooLong'
    }
    return SettingApi.errorKey(err)
  }
}
