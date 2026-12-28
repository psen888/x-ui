import type { TFunction } from 'i18next'
import { toast } from 'sonner'

import type { ImportResult } from '@/api/node'

// 导入/同步结果提示：跳过时附明细（最多 5 条，超出显示等 N 条）
export function showImportResult(t: TFunction, result: ImportResult) {
  const details = result.skipped_details ?? []
  const lines = details.slice(0, 5).map((d) => {
    const reason =
      d.reason === 'unsupported_protocol'
        ? t('node.manual.skipUnsupported', { protocol: d.protocol ?? '' })
        : d.reason === 'duplicate'
          ? t('node.manual.skipDuplicate')
          : t('node.manual.skipParseFailed')
    return d.name ? `${d.name}：${reason}` : reason
  })
  if (result.skipped > lines.length) {
    lines.push(t('node.manual.skipMore', { n: result.skipped - lines.length }))
  }
  toast.success(
    t('node.manual.result', {
      added: result.added,
      removed: result.removed,
      kept: result.kept,
      skipped: result.skipped,
    }),
    lines.length > 0 ? { description: lines.join('\n'), duration: 8000 } : undefined,
  )
}

