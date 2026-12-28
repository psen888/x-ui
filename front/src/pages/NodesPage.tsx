import { CircleFadingArrowUp, GripVertical, Plus, Server } from 'lucide-react'
import { useCallback, useEffect, useEffectEvent, useMemo, useRef, useState, type DragEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { useSearchParams } from 'react-router'
import { toast } from 'sonner'

import { GroupApi, type GroupItem } from '@/api/group'
import { NodeApi, type NodeDetail, type NodeItem } from '@/api/node'
import { PROXY_LABELS, type Protocol } from '@/api/proxy'
import { ConfirmDialog } from '@/components/ConfirmDialog'
import { ManualNodeModal } from '@/components/node/ManualNodeModal'
import { NodeFormModal } from '@/components/node/NodeFormModal'
import { NodeInstallModal } from '@/components/node/NodeInstallModal'
import { UsageBar } from '@/components/node/UsageBar'
import { RowActions, type RowAction } from '@/components/RowActions'
import { TagList } from '@/components/TagList'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Empty, EmptyContent, EmptyHeader, EmptyMedia, EmptyTitle } from '@/components/ui/empty'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Spinner } from '@/components/ui/spinner'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { useMediaQuery } from '@/hooks/use-media-query'
import { cn } from '@/lib/utils'
import { Formatter } from '@/utils/format'

interface Usage {
  text: string
  ratio: number
}

interface NodeRow {
  node: NodeItem
  // 按 group_ids 查到的分组，分组列表里没有的 id 不显示
  groups: GroupItem[]
  // 表格中名称下方的一行
  sub: string
  // 卡片底部的一行
  foot: string
  // 离线时为 null，各指标显示「—」
  metrics: { cpu: Usage; memory: Usage; disk: Usage; up: string; down: string; uptime: string } | null
}

// 节点页的分组筛选，对应路由 query 的 group：不带为 all，none 为未分组，数字为分组 id
type GroupFilter = 'all' | 'none' | number

type NodeAction = 'edit' | 'install' | 'sync' | 'delete' | 'moveUp' | 'moveDown'

const REFRESH_INTERVAL = 1_000
// 节点页拖拽排序进行中时为 true，定时刷新不覆盖列表
let draggingNode = false
const DASH = '—'
// 地址按 ltr 排版，省略号才会出现在末尾；阿拉伯语下仍靠页面的行首（右侧）对齐
const ADDRESS_ALIGN = 'text-left rtl:text-right'

class GroupFilters {
  // query 里的值无法识别时为 all
  static parse(value: string | null): GroupFilter {
    if (value === 'none') {
      return 'none'
    }
    return value !== null && /^\d+$/.test(value) ? Number(value) : 'all'
  }

  static matches(node: NodeItem, filter: GroupFilter): boolean {
    if (filter === 'all') {
      return true
    }
    if (filter === 'none') {
      return node.group_ids.length === 0
    }
    return node.group_ids.includes(filter)
  }
}

function StatusDot({ online, className }: { online: boolean; className?: string }) {
  return <span className={cn('size-2 shrink-0 rounded-full', online ? 'bg-primary' : 'bg-muted-foreground/40', className)} />
}

function StatusBadge({ node }: { node: NodeItem }) {
  const { t } = useTranslation()
  if (node.kind !== 'managed') {
    return (
      <Badge variant="soft" className="shrink-0">
        {t(node.kind === 'manual' ? 'node.kind.manual' : 'node.kind.external')}
      </Badge>
    )
  }
  return (
    <Badge variant={node.online ? 'success' : 'secondary'} className="shrink-0">
      {node.online ? t('node.online') : t('node.offline')}
    </Badge>
  )
}

function ProtocolTags({ protocols }: { protocols: Protocol[] }) {
  return (
    <div className="flex min-w-0 flex-wrap gap-1">
      {protocols.map((p) => (
        <Badge key={p} variant="soft" title={PROXY_LABELS[p]} className="max-w-full min-w-0">
          <span className="truncate">{PROXY_LABELS[p]}</span>
        </Badge>
      ))}
    </div>
  )
}

function Speed({ up, down }: { up: string; down: string }) {
  return (
    <div className="text-[13px] leading-5">
      <div>↑ {up}</div>
      <div>↓ {down}</div>
    </div>
  )
}

export default function NodesPage() {
  const { t, i18n } = useTranslation()
  const wide = useMediaQuery('(min-width: 1280px)')
  const [params, setParams] = useSearchParams()

  const [nodes, setNodes] = useState<NodeItem[]>([])
  const [loaded, setLoaded] = useState(false)
  // 计算「x 分钟前上报」的基准时间，每次刷新时更新
  const [now, setNow] = useState(() => Date.now())
  const [groups, setGroups] = useState<GroupItem[]>([])
  const [groupsLoaded, setGroupsLoaded] = useState(false)

  const [formOpen, setFormOpen] = useState(false)
  const [manualOpen, setManualOpen] = useState(false)
  const [syncing, setSyncing] = useState(false)
  const [formNode, setFormNode] = useState<NodeItem | null>(null)
  const [installNode, setInstallNode] = useState<NodeDetail | null>(null)
  // 关闭动画期间保留被删除节点，确认框里的名称不跳变
  const [deleteNode, setDeleteNode] = useState<NodeItem | null>(null)
  const [deleteOpen, setDeleteOpen] = useState(false)
  // 外部订阅管理：按来源整组同步/删除
  const [sourcesOpen, setSourcesOpen] = useState(false)
  const [busySource, setBusySource] = useState('')
  const [deleteSource, setDeleteSource] = useState<{ source: string; n: number } | null>(null)
  const [deleteSourceOpen, setDeleteSourceOpen] = useState(false)
  // 待确认的内核更新，关闭动画期间保留内容
  const [upgrade, setUpgrade] = useState<{ version: string; ids: number[] }>({ version: '', ids: [] })
  const [upgradeOpen, setUpgradeOpen] = useState(false)
  const [checking, setChecking] = useState(false)
  // 拖拽排序：armedId 是按下手柄的行（只有它可拖），dragId 是正在拖的行
  const [armedId, setArmedId] = useState<number | null>(null)
  const [dragId, setDragId] = useState<number | null>(null)
  const [dragOverId, setDragOverId] = useState<number | null>(null)
  // 拖拽中暂停列表覆盖（模块变量供 load 读取，避免渲染期访问 ref）
  useEffect(() => {
    draggingNode = dragId !== null
    return () => {
      draggingNode = false
    }
  }, [dragId])

  const formatter = useMemo(() => new Formatter(i18n.resolvedLanguage ?? 'en-US'), [i18n.resolvedLanguage])
  const groupMap = useMemo(() => new Map(groups.map((g) => [g.id, g])), [groups])
  const groupFilter = GroupFilters.parse(params.get('group'))

  const setFilter = useCallback(
    (value: GroupFilter) => {
      setParams(
        (prev) => {
          const next = new URLSearchParams(prev)
          if (value === 'all') {
            next.delete('group')
          } else {
            next.set('group', String(value))
          }
          return next
        },
        { replace: true },
      )
    },
    [setParams],
  )

  // query 里的值无法识别，或分组已不存在时，回退到全部节点
  const rawGroup = params.get('group')
  const unknownGroup = typeof groupFilter === 'number' && groupsLoaded && !groupMap.has(groupFilter)
  useEffect(() => {
    if (rawGroup !== null && (groupFilter === 'all' || unknownGroup)) {
      setFilter('all')
    }
  }, [rawGroup, groupFilter, unknownGroup, setFilter])

  function showError(err: unknown) {
    const key = NodeApi.errorKey(err)
    if (key) {
      toast.error(t(key as 'error.server'))
    }
  }

  // 并发刷新时只采用最后一次请求的结果
  const loadSeq = useRef(0)
  // 连续失败只提示第一次
  const failing = useRef(false)

  async function load() {
    const seq = ++loadSeq.current
    try {
      const list = await NodeApi.list()
      if (seq !== loadSeq.current) {
        return
      }
      // 拖拽中不覆盖列表，避免行在手下跳动；松手保存后下一次刷新即为新顺序
      if (!draggingNode) {
        setNodes(list)
      }
      setNow(Date.now())
      setLoaded(true)
      failing.current = false
    } catch (err) {
      if (seq !== loadSeq.current || failing.current) {
        return
      }
      failing.current = true
      showError(err)
    }
  }

  // 分组只在进入页面和打开节点表单时加载，不随节点列表定时刷新
  const groupsSeq = useRef(0)

  async function loadGroups() {
    const seq = ++groupsSeq.current
    try {
      const list = await GroupApi.list()
      if (seq === groupsSeq.current) {
        setGroups(list)
        setGroupsLoaded(true)
      }
    } catch (err) {
      const key = GroupApi.errorKey(err)
      if (seq === groupsSeq.current && key) {
        toast.error(t(key as 'error.server'))
      }
    }
  }

  const loadOnPoll = useEffectEvent(load)
  const loadGroupsOnMount = useEffectEvent(() => void loadGroups())

  // 上一次请求结束后才排下一次，面板响应慢时请求不会堆积；页面隐藏时停止，重新可见时立即刷新
  useEffect(() => {
    let timer: ReturnType<typeof setTimeout> | undefined
    let polling = true
    async function poll() {
      clearTimeout(timer)
      await loadOnPoll()
      // 并发的 poll 结束时都先清掉已排的定时器，最终只留一个
      clearTimeout(timer)
      timer = polling && !document.hidden ? setTimeout(poll, REFRESH_INTERVAL) : undefined
    }
    function onVisibilityChange() {
      if (document.hidden) {
        clearTimeout(timer)
      } else {
        void poll()
      }
    }
    void poll()
    loadGroupsOnMount()
    document.addEventListener('visibilitychange', onVisibilityChange)
    return () => {
      polling = false
      clearTimeout(timer)
      document.removeEventListener('visibilitychange', onVisibilityChange)
    }
  }, [])

  const rows = useMemo<NodeRow[]>(
    () =>
      nodes
        .filter((node) => GroupFilters.matches(node, groupFilter))
        .map((node) => {
          const f = formatter
          const s = node.online ? node.system : null
          const xray = node.cores.find((c) => c.core === 'xray')?.version
          const updating = node.online && xray && node.xray_version && xray !== node.xray_version
          const versionAndRemark = [
            node.update_failed ? t('node.updateFailed') : updating && t('node.updating'),
            node.server_version && `v${node.server_version}`,
            xray && t('node.xray', { version: xray }),
            node.remark,
          ]
            .filter(Boolean)
            .join(' · ')
          const reported = node.reported_at ? t('node.reportedAgo', { time: f.relative(node.reported_at, now) }) : ''
          const info = node.sub_userinfo
          const traffic = info
            ? [
                t('node.manual.trafficUsed', {
                  used: info.total > 0 ? f.usage(info.upload + info.download, info.total) : f.bytes(info.upload + info.download),
                }),
                info.expire > 0 && t('node.manual.trafficExpire', { date: f.date(new Date(info.expire * 1000).toISOString()) }),
              ]
                .filter(Boolean)
                .join(' · ')
            : ''
          const kindSub =
            node.kind === 'manual'
              ? `${t('node.kind.manual')} · ${t('node.manual.noTraffic')}`
              : node.kind === 'external'
                ? [t('node.kind.external'), traffic, node.source].filter(Boolean).join(' · ')
                : ''
          const offlineSub = kindSub || reported || versionAndRemark
          return {
            node,
            groups: node.group_ids.flatMap((id) => groupMap.get(id) ?? []),
            sub: node.kind !== 'managed' ? kindSub : node.online ? versionAndRemark : offlineSub,
            foot: s ? [f.duration(s.uptime), versionAndRemark].filter(Boolean).join(' · ') : offlineSub,
            metrics: s && {
              cpu: { text: f.percent(s.cpu), ratio: s.cpu / 100 },
              memory: { text: f.usage(s.mem_used, s.mem_total), ratio: s.mem_total ? s.mem_used / s.mem_total : 0 },
              disk: { text: f.usage(s.disk_used, s.disk_total), ratio: s.disk_total ? s.disk_used / s.disk_total : 0 },
              up: f.speed(s.net_up),
              down: f.speed(s.net_down),
              uptime: f.duration(s.uptime),
            },
          }
        }),
    [nodes, groupFilter, formatter, groupMap, now, t],
  )

  // 外部订阅来源及各自节点数，按来源地址排序
  const externalSources = useMemo(() => {
    const bySource = new Map<string, { n: number; info: NodeItem['sub_userinfo'] }>()
    for (const node of nodes) {
      if (node.kind === 'external' && node.source) {
        const entry = bySource.get(node.source) ?? { n: 0, info: null }
        entry.n++
        entry.info ??= node.sub_userinfo
        bySource.set(node.source, entry)
      }
    }
    return [...bySource]
      .map(([source, { n, info }]) => ({ source, n, info }))
      .sort((a, b) => a.source.localeCompare(b.source))
  }, [nodes])

  function openForm(node: NodeItem | null) {
    setFormNode(node)
    setFormOpen(true)
    void loadGroups()
  }

  function onCreated(node: NodeDetail) {
    setInstallNode(node)
    void load()
  }

  function onUpdated() {
    toast.success(t('common.saved'))
    void load()
  }

  async function openInstall(node: NodeItem) {
    try {
      setInstallNode(await NodeApi.get(node.id))
    } catch (err) {
      showError(err)
    }
  }

  // 只更新当前筛选出的节点，便于按分组分批更新
  async function openUpgrade() {
    setChecking(true)
    try {
      const { latest } = await NodeApi.xrayVersions()
      const ids = rows.filter(({ node }) => node.kind === 'managed' && node.xray_version !== latest).map(({ node }) => node.id)
      if (ids.length === 0) {
        toast.success(t('node.upgrade.none', { version: latest }))
        return
      }
      setUpgrade({ version: latest, ids })
      setUpgradeOpen(true)
    } catch (err) {
      showError(err)
    } finally {
      setChecking(false)
    }
  }

  async function confirmUpgrade() {
    try {
      await NodeApi.setXrayVersion(upgrade.ids, upgrade.version)
      toast.success(t('common.saved'))
    } catch (err) {
      showError(err)
    }
    void load()
  }

  async function confirmDelete() {
    if (!deleteNode) {
      return
    }
    try {
      await NodeApi.delete(deleteNode.id)
    } catch (err) {
      showError(err)
    }
    void load()
  }

  // 按当前可见顺序调整：把可见节点的新顺序填回全量列表的原位置，
  // 未筛选出的节点相对位置不变，再把全量顺序保存
  function applyVisibleOrder(visibleIDs: number[]) {
    const byID = new Map(nodes.map((n) => [n.id, n]))
    const queue = visibleIDs.flatMap((id) => byID.get(id) ?? [])
    const visible = new Set(visibleIDs)
    const merged = nodes.map((n) => (visible.has(n.id) ? (queue.shift() ?? n) : n))
    const previous = nodes
    setNodes(merged)
    NodeApi.reorder(merged.map((n) => n.id)).catch((err: unknown) => {
      showError(err)
      setNodes(previous)
    })
  }

  function moveVisible(fromID: number, toID: number) {
    if (fromID === toID) return
    const ids = rows.map(({ node }) => node.id)
    const from = ids.indexOf(fromID)
    const to = ids.indexOf(toID)
    if (from < 0 || to < 0) return
    ids.splice(to, 0, ...ids.splice(from, 1))
    applyVisibleOrder(ids)
  }

  function dragProps(node: NodeItem) {
    return {
      draggable: armedId === node.id,
      onDragStart: (e: DragEvent) => {
        setDragId(node.id)
        e.dataTransfer.effectAllowed = 'move'
        e.dataTransfer.setData('text/plain', String(node.id))
      },
      onDragOver: (e: DragEvent) => {
        if (dragId !== null && dragId !== node.id) {
          e.preventDefault()
          e.dataTransfer.dropEffect = 'move'
          setDragOverId(node.id)
        }
      },
      onDrop: (e: DragEvent) => {
        e.preventDefault()
        if (dragId !== null) {
          moveVisible(dragId, node.id)
        }
        setDragId(null)
        setDragOverId(null)
        setArmedId(null)
      },
      onDragEnd: () => {
        setDragId(null)
        setDragOverId(null)
        setArmedId(null)
      },
      className: cn(dragId === node.id && 'opacity-50', dragOverId === node.id && dragId !== node.id && 'bg-muted/70'),
    }
  }

  function dragHandle(node: NodeItem) {
    return (
      <span
        role="button"
        aria-label={t('node.manual.dragHint')}
        title={t('node.manual.dragHint')}
        className="shrink-0 cursor-grab text-muted-foreground/60 hover:text-muted-foreground active:cursor-grabbing"
        onMouseDown={() => setArmedId(node.id)}
        onMouseUp={() => {
          if (dragId === null) setArmedId(null)
        }}
      >
        <GripVertical className="size-4" />
      </span>
    )
  }

  function actionsFor(node: NodeItem, index: number): RowAction<NodeAction>[] {
    const list: RowAction<NodeAction>[] = [{ key: 'edit', label: t('node.action.edit') }]
    if (index > 0) {
      list.push({ key: 'moveUp', label: t('node.manual.moveUp') })
    }
    if (index < rows.length - 1) {
      list.push({ key: 'moveDown', label: t('node.manual.moveDown') })
    }
    if (node.kind === 'managed') {
      list.push({ key: 'install', label: t('node.action.install') })
    }
    if (node.kind === 'external') {
      list.push({ key: 'sync', label: t('node.action.sync') })
    }
    list.push({ key: 'delete', label: t('node.action.delete'), danger: true })
    return list
  }

  async function syncExternal(node: NodeItem) {
    if (syncing) return
    setSyncing(true)
    try {
      const result = await NodeApi.syncExternal(node.id)
      toast.success(
        t('node.manual.result', {
          added: result.added,
          removed: result.removed,
          kept: result.kept,
          skipped: result.skipped,
        }),
      )
    } catch (err) {
      showError(err)
    } finally {
      setSyncing(false)
      void load()
    }
  }

  async function syncSource(source: string) {
    if (busySource) return
    setBusySource(source)
    try {
      const result = await NodeApi.syncExternalSource(source)
      toast.success(
        t('node.manual.result', {
          added: result.added,
          removed: result.removed,
          kept: result.kept,
          skipped: result.skipped,
        }),
      )
    } catch (err) {
      showError(err)
    } finally {
      setBusySource('')
      void load()
    }
  }

  async function confirmDeleteSource() {
    if (!deleteSource) {
      return
    }
    try {
      const { removed } = await NodeApi.deleteExternalSource(deleteSource.source)
      toast.success(t('node.manual.deletedSource', { n: removed }))
    } catch (err) {
      showError(err)
    }
    void load()
  }

  function onAction(action: NodeAction, node: NodeItem) {
    switch (action) {
      case 'edit':
        openForm(node)
        break
      case 'install':
        void openInstall(node)
        break
      case 'sync':
        void syncExternal(node)
        break
      case 'delete':
        setDeleteNode(node)
        setDeleteOpen(true)
        break
      case 'moveUp':
      case 'moveDown': {
        const ids = rows.map(({ node: n }) => n.id)
        const i = ids.indexOf(node.id)
        const j = action === 'moveUp' ? i - 1 : i + 1
        if (i >= 0 && j >= 0 && j < ids.length) {
          moveVisible(node.id, ids[j])
        }
        break
      }
      default: {
        const unknown: never = action
        throw new Error(`unknown action: ${String(unknown)}`)
      }
    }
  }

  const filterValue = String(groupFilter)
  const moreGroups = (n: number) => t('node.moreGroups', { n })

  function renderList() {
    if (rows.length === 0) {
      return (
        <Empty>
          <EmptyHeader>
            <EmptyTitle className="text-sm font-normal text-muted-foreground">{t('node.empty')}</EmptyTitle>
          </EmptyHeader>
        </Empty>
      )
    }
    if (wide) {
      return (
        <div>
          <Table className="table-fixed">
            <colgroup>
              <col className="w-[15%]" />
              <col className="w-[11%]" />
              <col className="w-[9%]" />
              <col className="w-[12%]" />
              <col className="w-[6%]" />
              <col className="w-[11%]" />
              <col className="w-[12%]" />
              <col className="w-[10%]" />
              <col className="w-[9%]" />
              <col className="w-[5%]" />
            </colgroup>
            <TableHeader>
              <TableRow>
                <TableHead>{t('node.column.node')}</TableHead>
                <TableHead>{t('node.column.address')}</TableHead>
                <TableHead>{t('node.column.groups')}</TableHead>
                <TableHead>{t('node.column.protocols')}</TableHead>
                <TableHead>{t('node.column.cpu')}</TableHead>
                <TableHead>{t('node.column.memory')}</TableHead>
                <TableHead>{t('node.column.disk')}</TableHead>
                <TableHead>{t('node.column.speed')}</TableHead>
                <TableHead>{t('node.column.uptime')}</TableHead>
                <TableHead>
                  <span className="sr-only">{t('node.column.actions')}</span>
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {rows.map(({ node, groups: nodeGroups, sub, metrics }, index) => (
                <TableRow key={node.id} {...dragProps(node)}>
                  <TableCell className="whitespace-normal">
                    <div className="flex items-center gap-2">
                      {dragHandle(node)}
                      <StatusDot online={node.online} />
                      <span className="truncate font-semibold" title={node.name}>
                        {node.name}
                      </span>
                      <StatusBadge node={node} />
                    </div>
                    {sub && (
                      <div className="mt-1 line-clamp-2 ps-4 text-xs wrap-anywhere text-muted-foreground" title={sub}>
                        {sub}
                      </div>
                    )}
                  </TableCell>
                  <TableCell>
                    <div className={cn('truncate', ADDRESS_ALIGN)} dir="ltr" title={node.address}>
                      {node.address}
                    </div>
                  </TableCell>
                  <TableCell className="whitespace-normal">
                    <TagList tags={nodeGroups.map((g) => g.name)} moreLabel={moreGroups(nodeGroups.length - 2)} dir="auto" />
                  </TableCell>
                  <TableCell className="whitespace-normal">
                    {node.protocols.length ? <ProtocolTags protocols={node.protocols} /> : DASH}
                  </TableCell>
                  <TableCell>{metrics ? <UsageBar {...metrics.cpu} /> : DASH}</TableCell>
                  <TableCell>{metrics ? <UsageBar {...metrics.memory} /> : DASH}</TableCell>
                  <TableCell>{metrics ? <UsageBar {...metrics.disk} /> : DASH}</TableCell>
                  <TableCell>{metrics ? <Speed up={metrics.up} down={metrics.down} /> : DASH}</TableCell>
                  <TableCell className="whitespace-normal">{metrics?.uptime ?? DASH}</TableCell>
                  <TableCell>
                    <div className="flex justify-end">
                      <RowActions actions={actionsFor(node, index)} onSelect={(a) => onAction(a, node)} />
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )
    }
    return (
      <div className="grid grid-cols-[repeat(auto-fill,minmax(min(300px,100%),1fr))] gap-4">
        {rows.map(({ node, groups: nodeGroups, foot, metrics }, index) => {
          const drag = dragProps(node)
          return (
          <Card key={node.id} {...drag} className={cn('py-4', drag.className)}>
            <CardContent className="flex flex-col gap-3 px-4">
              <div className="flex items-start gap-2">
                <span className="mt-0.5">{dragHandle(node)}</span>
                <StatusDot online={node.online} className="mt-2" />
                <div className="min-w-0 flex-1">
                  <div className="font-semibold wrap-anywhere">{node.name}</div>
                  <div className={cn('mt-0.5 truncate text-[13px] text-muted-foreground', ADDRESS_ALIGN)} dir="ltr">
                    {node.address}
                  </div>
                  {nodeGroups.length > 0 && (
                    <div className="mt-1.5">
                      <TagList tags={nodeGroups.map((g) => g.name)} moreLabel={moreGroups(nodeGroups.length - 2)} dir="auto" />
                    </div>
                  )}
                  {node.protocols.length > 0 && (
                    <div className="mt-1.5">
                      <ProtocolTags protocols={node.protocols} />
                    </div>
                  )}
                </div>
                <StatusBadge node={node} />
                <div className="-mt-1.5 -me-2 shrink-0">
                  <RowActions actions={actionsFor(node, index)} onSelect={(a) => onAction(a, node)} />
                </div>
              </div>
              {metrics && (
                <div className="grid grid-cols-2 gap-x-4 gap-y-3 text-[13px] [&_[aria-hidden]]:max-w-none">
                  <div>
                    <div className="mb-0.5 text-muted-foreground">{t('node.column.cpu')}</div>
                    <UsageBar {...metrics.cpu} />
                  </div>
                  <div>
                    <div className="mb-0.5 text-muted-foreground">{t('node.column.memory')}</div>
                    <UsageBar {...metrics.memory} />
                  </div>
                  <div>
                    <div className="mb-0.5 text-muted-foreground">{t('node.column.disk')}</div>
                    <UsageBar {...metrics.disk} />
                  </div>
                  <div>
                    <div className="mb-0.5 text-muted-foreground">{t('node.column.speed')}</div>
                    <Speed up={metrics.up} down={metrics.down} />
                  </div>
                </div>
              )}
              {foot && <div className="text-xs text-muted-foreground">{foot}</div>}
            </CardContent>
          </Card>
          )
        })}
      </div>
    )
  }

  function renderContent() {
    if (!loaded) {
      return (
        <div className="flex flex-1 items-center justify-center">
          <Spinner className="size-6" />
        </div>
      )
    }
    if (nodes.length === 0) {
      return (
        <Empty>
          <EmptyHeader>
            <EmptyMedia variant="icon">
              <Server />
            </EmptyMedia>
            <EmptyTitle>{t('node.empty')}</EmptyTitle>
          </EmptyHeader>
          <EmptyContent>
            <div className="flex gap-3">
              <Button onClick={() => openForm(null)}>
                <Plus />
                {t('node.add')}
              </Button>
              <Button
                variant="outline"
                onClick={() => {
                  setManualOpen(true)
                  void loadGroups()
                }}
              >
                <Plus />
                {t('node.manual.title')}
              </Button>
            </div>
          </EmptyContent>
        </Empty>
      )
    }
    return (
      <>
        <div className="flex gap-3 max-md:flex-wrap">
          <Select value={filterValue} onValueChange={(v) => setFilter(GroupFilters.parse(v))}>
            <SelectTrigger aria-label={t('node.filter.label')} className="w-50 max-md:w-full md:me-auto">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">{t('node.filter.all')}</SelectItem>
              <SelectItem value="none">{t('node.filter.none')}</SelectItem>
              {groups.map((g) => (
                <SelectItem key={g.id} value={String(g.id)}>
                  {g.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button
            variant="outline"
            disabled={checking || rows.length === 0}
            onClick={openUpgrade}
            className="max-md:min-w-0 max-md:flex-1"
          >
            {checking ? <Spinner /> : <CircleFadingArrowUp />}
            {t('node.upgrade.button')}
          </Button>
          {externalSources.length > 0 && (
            <Button variant="outline" onClick={() => setSourcesOpen(true)} className="max-md:min-w-0 max-md:flex-1">
              {t('node.manual.manage')}
            </Button>
          )}
          <Button
            variant="outline"
            onClick={() => {
              setManualOpen(true)
              void loadGroups()
            }}
            className="max-md:min-w-0 max-md:flex-1"
          >
            <Plus />
            {t('node.manual.title')}
          </Button>
          <Button onClick={() => openForm(null)} className="max-md:min-w-0 max-md:flex-1">
            <Plus />
            {t('node.add')}
          </Button>
        </div>
        {rows.length > 1 && <div className="text-xs text-muted-foreground">{t('node.manual.dragHint')}</div>}
        {renderList()}
      </>
    )
  }

  return (
    <div className="flex flex-1 flex-col gap-4 tabular-nums">
      {renderContent()}
      <NodeFormModal
        open={formOpen}
        onOpenChange={setFormOpen}
        node={formNode}
        groups={groups}
        onCreated={onCreated}
        onUpdated={onUpdated}
      />
      <ManualNodeModal open={manualOpen} onOpenChange={setManualOpen} groups={groups} onDone={() => void load()} />
      <NodeInstallModal node={installNode} onClose={() => setInstallNode(null)} />
      <ConfirmDialog
        open={deleteOpen}
        onOpenChange={setDeleteOpen}
        title={t('node.delete.title')}
        description={t('node.delete.content', { name: deleteNode?.name ?? '' })}
        confirmText={t('node.delete.confirm')}
        onConfirm={confirmDelete}
      />
      <Dialog open={sourcesOpen} onOpenChange={setSourcesOpen}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{t('node.manual.manage')}</DialogTitle>
          </DialogHeader>
          <div className="flex max-h-[60vh] flex-col gap-3 overflow-y-auto">
            {externalSources.map(({ source, n, info }) => (
              <div key={source} className="flex items-center gap-3 rounded-lg border p-3">
                <div className="min-w-0 flex-1">
                  <div className="truncate text-sm" dir="ltr" title={source}>
                    {source}
                  </div>
                  <div className="mt-0.5 text-xs text-muted-foreground">
                    {[
                      t('node.manual.sourceNodes', { n }),
                      info &&
                        t('node.manual.trafficUsed', {
                          used:
                            info.total > 0
                              ? formatter.usage(info.upload + info.download, info.total)
                              : formatter.bytes(info.upload + info.download),
                        }),
                      info &&
                        info.expire > 0 &&
                        t('node.manual.trafficExpire', {
                          date: formatter.date(new Date(info.expire * 1000).toISOString()),
                        }),
                    ]
                      .filter(Boolean)
                      .join(' · ')}
                  </div>
                </div>
                <Button variant="outline" size="sm" disabled={busySource !== ''} onClick={() => void syncSource(source)}>
                  {busySource === source && <Spinner />}
                  {t('node.manual.syncSource')}
                </Button>
                <Button
                  variant="destructive"
                  size="sm"
                  disabled={busySource !== ''}
                  onClick={() => {
                    setDeleteSource({ source, n })
                    setDeleteSourceOpen(true)
                  }}
                >
                  {t('node.manual.deleteSource')}
                </Button>
              </div>
            ))}
          </div>
        </DialogContent>
      </Dialog>
      <ConfirmDialog
        open={deleteSourceOpen}
        onOpenChange={setDeleteSourceOpen}
        title={t('node.manual.deleteSourceTitle')}
        description={t('node.manual.deleteSourceContent', {
          n: deleteSource?.n ?? 0,
          source: deleteSource?.source ?? '',
        })}
        confirmText={t('node.manual.deleteSourceConfirm')}
        onConfirm={confirmDeleteSource}
      />
      <ConfirmDialog
        open={upgradeOpen}
        onOpenChange={setUpgradeOpen}
        title={t('node.upgrade.button')}
        description={t('node.upgrade.content', { version: upgrade.version, n: upgrade.ids.length, count: upgrade.ids.length })}
        confirmText={t('node.upgrade.confirm')}
        onConfirm={confirmUpgrade}
      />
    </div>
  )
}
