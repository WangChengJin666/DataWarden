import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { Alert, AutoComplete, Button, Input, InputNumber, Space, Table, Tag, Typography, message } from 'antd'
import { DeleteOutlined, PlusOutlined, ReloadOutlined } from '@ant-design/icons'
import { previewRedisKey } from '@/api/client'
import { reportError } from '@/api/reportError'
import type { RedisKeyPreview } from '@/api/types'
import {
  renderListOps,
  ttlMsToSeconds,
  type RedisChange,
  type RedisEdit,
  type RedisInitial,
  type RedisKeyState,
  type RedisType,
} from './redisCommands'
import { matchNameOption } from '../queryFilters'

const { Text } = Typography

/**
 * 无法按值快照还原、提交时必然被后端拒绝的类型。
 * 这里只读展示并说明原因——让用户看到「值在这儿，但不能在这改」，
 * 比把编辑器藏起来更好：否则他会以为界面坏了。
 */
const READONLY_HINT: Record<string, string> = {
  stream: 'stream 无法按值快照还原，不能在这里直接编辑。如确需修改，请切到「高级：直接写命令」，或联系 DBA。',
  geo: 'geo 是 zset 的编码形态，快照还原不了，不能在这里直接编辑。请切到「高级：直接写命令」。',
}

const TYPE_OPTIONS = ['string', 'hash', 'list', 'set', 'zset'].map((v) => ({ value: v, label: v }))

/**
 * rows 里是否有重复的 key（field / member）。
 *
 * **按原值比较，不 trim**：提交时用的是 `r.k` 原值（见 change 里的 hashField /
 * zsetMember 分支），所以 `'a'` 与 `' a '` 是两个不同的 field，不该被判为重复。
 * 这里若 trim，就会把一个本来能正常提交的 key 误拦成「按钮灰了但不知道为什么」。
 * 空 / 全空白的行跳过：它们不产生命令。
 */
function hasDuplicateRowKeys(rows: Row[]): boolean {
  const seen = new Set<string>()
  for (const r of rows) {
    if (!r.k.trim()) continue
    if (seen.has(r.k)) return true
    seen.add(r.k)
  }
  return false
}

/** zset 的 items 是 `member:score`，member 自身可能含冒号，按最后一个冒号切。 */
function splitZSetItem(item: string): { member: string; score: string } {
  const i = item.lastIndexOf(':')
  if (i < 0) return { member: item, score: '' }
  return { member: item.slice(0, i), score: item.slice(i + 1) }
}

/** 表格里的一行：k 是 field / member / 元素，v 是 value / score。 */
interface Row {
  k: string
  v: string
}

interface PairProps {
  /** hash 是 field/value，zset 是 member/score */
  mode: 'hash' | 'zset'
  rows: Row[]
  onChange: (rows: Row[]) => void
}

/** field/value 或 member/score 两列表格。 */
function PairRows({ mode, rows, onChange }: PairProps) {
  const isHash = mode === 'hash'
  // 同名 field / member：hash 上会是「后者覆盖前者」，用户以为是改名其实冲掉了另一个；
  // zset 上同名就是同一个成员（score 被覆盖）。两种都得提示。
  // 与 hasDuplicateRowKeys 同口径：按原值比较，空 / 全空白行不算
  const dupKeys = rows.map((r) => r.k).filter((k, i, arr) => k.trim() && arr.indexOf(k) !== i)
  return (
    <Space direction="vertical" size={8} style={{ width: '100%' }}>
      {dupKeys.length > 0 ? (
        <Alert
          type="error"
          showIcon
          message={`${isHash ? 'field' : 'member'} 名重复：${[...new Set(dupKeys)].join('、')}`}
          description={
            isHash
              ? '同一个 field 写两次只会保留一个值，另一个的值会被覆盖。请改成不同的名字。'
              : '同一个 member 只能有一个 score，重复的行只有最后一行生效。'
          }
        />
      ) : null}
      <Table
        size="small"
        pagination={false}
        rowKey={(_, i) => String(i)}
        dataSource={rows}
        locale={{ emptyText: '还没有内容' }}
        columns={[
          {
            title: isHash ? 'field' : 'member',
            dataIndex: 'k',
            width: '40%',
            render: (v: string, _r: Row, i: number) => (
              <Input value={v} onChange={(e) => onChange(rows.map((x, j) => (j === i ? { ...x, k: e.target.value } : x)))} />
            ),
          },
          {
            title: isHash ? 'value' : 'score',
            dataIndex: 'v',
            render: (v: string, _r: Row, i: number) => (
              <Input
                value={v}
                placeholder={isHash ? '' : '数字，如 1 或 2.5'}
                onChange={(e) => onChange(rows.map((x, j) => (j === i ? { ...x, v: e.target.value } : x)))}
              />
            ),
          },
          {
            title: '',
            width: 48,
            render: (_v: string, _r: Row, i: number) => (
              <Button
                type="text"
                danger
                icon={<DeleteOutlined />}
                aria-label="删除这一行"
                onClick={() => onChange(rows.filter((_, j) => j !== i))}
              />
            ),
          },
        ]}
      />
      <Button icon={<PlusOutlined />} onClick={() => onChange([...rows, { k: '', v: '' }])}>
        增加一行
      </Button>
    </Space>
  )
}

interface ValueRowsProps {
  rows: Row[]
  onChange: (rows: Row[]) => void
  /** 新建 list/set 时至少要一个元素：Redis 没有「空列表」这个状态 */
  creating?: boolean
  /** 有重复元素时提示：删一个会删掉第一个匹配项，未必是点的那个 */
  warnDuplicate?: boolean
}

/** list 元素表：带下标，可改、可删、可追加。 */
function ListRows({ rows, onChange, creating, warnDuplicate }: ValueRowsProps) {
  const duplicated = rows.length !== new Set(rows.map((r) => r.k)).size
  return (
    <Space direction="vertical" size={8} style={{ width: '100%' }}>
      {duplicated && warnDuplicate ? (
        <Alert
          type="warning"
          showIcon
          message="列表里有重复元素，暂不支持在这里删除"
          description="Redis 删元素按值删（LREM 删第一个匹配项），无法精确指定第几个，强行删会删错位置。请把重复的元素先去重，或切到「高级：直接写命令」手写。"
        />
      ) : null}
      <Table
        size="small"
        pagination={false}
        rowKey={(_, i) => String(i)}
        dataSource={rows}
        locale={{ emptyText: '还没有内容' }}
        columns={[
          {
            title: '#',
            width: 60,
            render: (_v: string, _r: Row, i: number) => <Text type="secondary">{i}</Text>,
          },
          {
            title: '元素',
            dataIndex: 'k',
            render: (v: string, _r: Row, i: number) => (
              <Input value={v} onChange={(e) => onChange(rows.map((x, j) => (j === i ? { ...x, k: e.target.value } : x)))} />
            ),
          },
          {
            title: '',
            width: 48,
            render: (_v: string, _r: Row, i: number) => (
              <Button
                type="text"
                danger
                icon={<DeleteOutlined />}
                aria-label="删除这个元素"
                // 有重复值时禁用：LREM 按值删第一个匹配项，删不到用户点的这个，
                // 放行会「点了删除、结果删错位置」，比不让删更糟
                disabled={duplicated && warnDuplicate}
                title={duplicated && warnDuplicate ? '列表有重复元素，无法精确删除' : undefined}
                onClick={() => onChange(rows.filter((_, j) => j !== i))}
              />
            ),
          },
        ]}
      />
      <Space>
        <Button icon={<PlusOutlined />} onClick={() => onChange([...rows, { k: '', v: '' }])}>
          增加元素
        </Button>
        {creating ? <Text type="secondary">至少填一个元素：Redis 没有「空列表」这个状态</Text> : null}
      </Space>
    </Space>
  )
}

/** set 成员表：可以加、可以删。 */
function SetChipRows({ rows, onChange, creating }: ValueRowsProps) {
  return (
    <Space direction="vertical" size={8} style={{ width: '100%' }}>
      <Space wrap size={4}>
        {rows.map((r, i) => (
          <Tag
            key={i}
            closable
            onClose={() => onChange(rows.filter((_, j) => j !== i))}
            style={{ fontSize: 13 }}
          >
            {r.k || '（空）'}
          </Tag>
        ))}
        {rows.length === 0 ? <Text type="secondary">还没有成员</Text> : null}
      </Space>
      <Input.Search
        placeholder="输入成员后回车添加"
        enterButton="添加"
        allowClear
        onSearch={(v) => {
          const m = v.trim()
          if (!m) return
          if (rows.some((r) => r.k === m)) {
            // SADD 幂等，但预览里出现一条无意义的命令只会让人怀疑
            message.info('这个成员已存在')
            return
          }
          onChange([...rows, { k: m, v: '' }])
        }}
      />
      {creating ? <Text type="secondary">至少加一个成员：Redis 没有「空集合」这个状态</Text> : null}
    </Space>
  )
}

/** string 值编辑器：短值用单行，长值或多行用 textarea。 */
function StringEditor({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  const multiline = value.includes('\n') || value.length > 80
  return multiline ? (
    <Input.TextArea rows={6} value={value} onChange={(e) => onChange(e.target.value)} placeholder="新值" />
  ) : (
    <Input value={value} onChange={(e) => onChange(e.target.value)} placeholder="新值" />
  )
}

export interface RedisValueEditorProps {
  datasourceId?: number
  /** 目标 db 号的原始输入（AutoComplete 里可能是空串或非法值，由parseRedisDB 归一） */
  database?: string
  /** 从查询页跳转带进来的 key：变了就自动取一次值 */
  presetKey?: string
  /** 编辑态变化时回调；null 表示「没有可提交的改动」 */
  onChange: (change: RedisChange | null) => void
  /**
   * 当前是否是激活的标签页。
   *
   * antd 的 Tabs 默认不卸载非活动面板，所以「切到高级模式」时本组件仍然挂载、
   * 内部状态还会变；如果照常上报，会把父组件刚清空的 redisChange 又填回去，
   * 提交出用户以为已经清掉的内容。非激活时一律上报 null。
   */
  active?: boolean
}

/**
 * Redis 工单的「值编辑」区：取值 → 按类型渲染编辑器 → 把编辑态交给父组件拼命令。
 *
 * 它不负责提交，也不负责拼命令（那在 redisCommands.ts，纯函数、可单测）。
 * 这样这个文件只剩「拿到什么值、怎么渲染、怎么收集改动」。
 *
 * 二选一的另一侧（手写命令）由 SubmitTab 负责，切换时清空各自的状态。
 */
export default function RedisValueEditor({
  datasourceId,
  database,
  presetKey,
  onChange,
  active = true,
}: RedisValueEditorProps) {
  const [keyInput, setKeyInput] = useState('')
  const [loading, setLoading] = useState(false)
  const [preview, setPreview] = useState<RedisKeyPreview | null>(null)
  const [forbidden, setForbidden] = useState(false)

  // 新建模式下的类型
  const [createType, setCreateType] = useState<RedisType>('string')
  // 编辑态
  const [strValue, setStrValue] = useState('')
  const [rows, setRows] = useState<Row[]>([])
  const [ttlSeconds, setTtlSeconds] = useState(0)
  const [deleteRequested, setDeleteRequested] = useState(false)
  // list 的改动单独累积：集合可能超过 1000 项而被截断，按「前后行 diff」推删除
  // 会误删没展示出来的元素，所以只记录用户显式做过的操作。
  const [listEdits, setListEdits] = useState<RedisEdit[]>([])
  // 列表改动被跳过时的原因（重复值），空串表示没有
  const [listWarning, setListWarning] = useState('')

  // onChange 在父组件里通常是内联箭头函数（每次渲染都是新引用）。
  // effect 里直接依赖它会让「值一变就重跑」变成「每渲染都重跑」，所以用 ref 取最新值。
  const onChangeRef = useRef(onChange)
  onChangeRef.current = onChange

  const exists = !!preview?.exists
  const readonlyReason = preview
    ? // 后端明确告知「这个类型改不了」（stream / geo）：直接用类型给原因，
      // 不要退化成弹一条 unsupported redis type 的错误
      preview.unsupported_type
      ? READONLY_HINT[preview.unsupported_type] ??
        `${preview.unsupported_type} 类型的值无法按值快照还原，不能在这里直接编辑。请切到「高级：直接写命令」。`
      : preview.type === 'string' && preview.encoding && preview.encoding !== 'text'
        ? READONLY_HINT[preview.encoding] ??
          `${preview.encoding} 是二进制内容，无法按值快照还原，不能在这里直接编辑。请切到「高级：直接写命令」。`
        : READONLY_HINT[preview.type]
    : undefined

  // 原来的 TTL（秒），用于判断用户有没有动过 TTL
  const originalTtlSeconds = preview && preview.ttl_ms > 0 ? ttlMsToSeconds(preview.ttl_ms) : 0

  const load = async (rawKey: string) => {
    const k = rawKey.trim()
    if (!k) {
      message.warning('请先填写要变更的 key')
      return
    }
    if (!datasourceId) {
      message.warning('请先选择数据源')
      return
    }
    setLoading(true)
    setForbidden(false)
    setDeleteRequested(false)
    setListEdits([])
    try {
      // db 号与提交时同一个口径：非纯十进制按 0（后端提交入口会再严格校验一次）
      const db = /^\d+$/.test((database ?? '').trim()) ? Number((database ?? '').trim()) : 0
      const res = await previewRedisKey({ datasource_id: datasourceId, db, key: k })
      setPreview(res)
      setStrValue(res.value ?? '')
      // 换了 key 就必须清掉上一个 key 的列表警告，否则会显示在无关的编辑区下面
      setListWarning('')
      setTtlSeconds(res.ttl_ms > 0 ? ttlMsToSeconds(res.ttl_ms) : 0)
      if (res.fields) {
        setRows(Object.entries(res.fields).map(([k2, v]) => ({ k: k2, v })))
      } else if (res.type === 'zset') {
        setRows(
          (res.items ?? []).map((it) => {
            const { member, score } = splitZSetItem(it)
            return { k: member, v: score }
          }),
        )
      } else {
        setRows((res.items ?? []).map((it) => ({ k: it, v: '' })))
      }
    } catch (e) {
      const msg = (e as Error).message
      // 403 的文案已经说明了原因，这里只补一个「怎么办」
      if (/没有读授权|no permission/.test(msg)) {
        setForbidden(true)
        // 无权限时没有可编辑的对象，清掉旧的预览
        setPreview(null)
        setListEdits([])
      setListWarning('')
      } else {
        // 其他失败（连不上、超时）：**保留**当前编辑态。
        // 用户可能已经改了几处，一次失败的取值不该把这些改动全丢掉。
        //
        // 走 reportError 而不是 message.error：这条请求**没有**标 skipAuthRedirect，
        // 它的 403 会被拦截器弹一次「你的权限已变更」并跳登录——这里再弹一次就是
        // 两条互相矛盾的 toast，且跳转之后没人看得到。
        reportError(e)
      }
    } finally {
      setLoading(false)
    }
  }

  // 外部带进来的 key（从查询页跳转）：数据源就位后自动取一次。
  //
  // 只消费一次，**不随 database 变化重取**：用户可能只是想把目标 db 从 3 改成 0，
  // 此时拿同一个 key 去 db 0 取值，若 db 0 恰好有同名 key，用户会以为自己还在改
  // db 3 的数据——界面上根本看不出差别。改 db 是显式动作，要取新值就自己点「取值」。
  const presetConsumed = useRef(false)
  useEffect(() => {
    if (presetConsumed.current) return
    if (!presetKey || !datasourceId) return
    presetConsumed.current = true
    setKeyInput(presetKey)
    void load(presetKey)
    // load 不是稳定引用；这里刻意只在「首次具备条件」时跑一次
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [presetKey, datasourceId])

  // 把编辑态翻译成 RedisChange
  const change = useMemo<RedisChange | null>(() => {
    if (!preview) return null
    const key = (exists ? preview.key : keyInput).trim()
    if (!key) return null

    if (!exists) {
      const initial: RedisInitial =
        createType === 'string'
          ? strValue
          : createType === 'hash' || createType === 'zset'
            ? rows.filter((r) => r.k.trim()).map((r) => [r.k, r.v] as [string, string])
            : rows.filter((r) => r.k.trim()).map((r) => r.k)
      return { mode: 'create', key, type: createType, initial, ttlSeconds }
    }

    if (readonlyReason) return null

    // hash / zset 的 field 或 member 重名时不能提交：
    // 同一个 field 在一条 HSET 里出现两次，Redis 会用后一个覆盖前一个，
    // 「提交成功」但用户以为改了两个不同的东西。这不是能靠提示兜住的错误，
    // 返回 null 让 commands 为空、提交按钮直接禁用。
    if ((preview.type === 'hash' || preview.type === 'zset') && hasDuplicateRowKeys(rows)) {
      return null
    }

    const edits: RedisEdit[] = []
    if (deleteRequested) edits.push({ kind: 'deleteKey' })

    if (preview.type === 'string' && strValue !== (preview.value ?? '')) {
      edits.push({ kind: 'setString', value: strValue })
    }

    const origFields = preview.fields ?? {}
    if (preview.type === 'hash') {
      for (const r of rows) {
        if (!r.k.trim()) continue
        if (origFields[r.k] !== r.v) edits.push({ kind: 'hashField', field: r.k, value: r.v })
      }
      const now = new Set(rows.map((r) => r.k))
      for (const f of Object.keys(origFields)) {
        if (!now.has(f)) edits.push({ kind: 'hashField', field: f, value: null })
      }
    }

    const origItems = preview.items ?? []
    if (preview.type === 'set') {
      const orig = new Set(origItems)
      const now = new Set(rows.map((r) => r.k))
      for (const r of rows) {
        if (r.k.trim() && !orig.has(r.k)) edits.push({ kind: 'setMember', member: r.k, add: true })
      }
      for (const it of orig) {
        if (!now.has(it)) edits.push({ kind: 'setMember', member: it, add: false })
      }
    }

    if (preview.type === 'zset') {
      const orig = new Map(origItems.map((it) => {
        const { member, score } = splitZSetItem(it)
        return [member, score] as const
      }))
      const now = new Set(rows.map((r) => r.k))
      for (const r of rows) {
        if (!r.k.trim()) continue
        if (orig.get(r.k) !== r.v) edits.push({ kind: 'zsetMember', member: r.k, score: r.v })
      }
      for (const m of orig.keys()) {
        if (!now.has(m)) edits.push({ kind: 'zsetMember', member: m, score: null })
      }
    }

    // list 只发「用户显式做过的操作」：集合超过 1000 项时 items 被截断，
    // 按前后行 diff 推出来的「删除」会误删没展示出来的元素。
    if (preview.type === 'list') {
      for (const e of listEdits) edits.push(e)
    }

    if (ttlSeconds !== originalTtlSeconds) edits.push({ kind: 'ttl', seconds: ttlSeconds })

    if (!edits.length) return null
    const original: RedisKeyState = {
      key: preview.key,
      type: preview.type as RedisType,
      value: preview.value,
      fields: preview.fields,
      items: preview.items,
      ttlMs: preview.ttl_ms,
      elementCount: preview.element_count,
    }
    return { mode: 'update', key, original, edits }
  }, [
    preview,
    exists,
    keyInput,
    createType,
    strValue,
    rows,
    ttlSeconds,
    deleteRequested,
    readonlyReason,
    originalTtlSeconds,
    listEdits,
  ])

  // 用 layout effect 而不是普通 effect：提交按钮的 disabled 与「将提交的命令」卡片
  // 都依赖父组件的 redisChange，晚一帧就会出现「屏幕上是空的、提交的却是旧内容」。
  // useLayoutEffect 在浏览器绘制前同步执行，把这条时序窗口压到零。
  //
  // 依赖里**不放假值 change**（active 为假时上报 null）：只在「真实编辑态」或
  // 「active 变假」这两个时刻各报一次，避免每次渲染都重复上报同一个 null。
  const reported = useRef<RedisChange | null | undefined>(undefined)
  useLayoutEffect(() => {
    const next = active ? change : null
    if (reported.current === next) return
    reported.current = next
    onChangeRef.current(next)
  }, [change, active])

  // 卸载时清掉父组件的编辑态：否则下次挂载前父组件还留着上一次的值
  useEffect(() => {
    return () => {
      reported.current = undefined
      onChangeRef.current(null)
    }
  }, [])

  const canEdit = !!preview && !readonlyReason
  const type = (exists ? preview?.type : createType) as RedisType | undefined

  return (
    <Space direction="vertical" size={12} style={{ width: '100%' }}>
      <Space.Compact style={{ width: '100%', maxWidth: 640 }}>
        <Input
          placeholder="要变更的 key（精确 key，不带通配符）"
          value={keyInput}
          onChange={(e) => setKeyInput(e.target.value)}
          onPressEnter={() => void load(keyInput)}
          disabled={!datasourceId}
        />
        <Button icon={<ReloadOutlined />} loading={loading} onClick={() => void load(keyInput)} disabled={!datasourceId}>
          取值
        </Button>
      </Space.Compact>

      {forbidden ? (
        <Alert
          type="warning"
          showIcon
          message="你对这个 key 没有读授权"
          description="界面编辑需要先读到这个 key 的当前值。请先在「申请授权」里申请，或切到「高级：直接写命令」提交。"
        />
      ) : null}

      {preview ? (
        <Space wrap size={8}>
          <Tag color={exists ? 'default' : 'green'}>{exists ? preview.type : '不存在（新建）'}</Tag>
          <Tag color="purple">db {preview.db}</Tag>
          {preview.exists ? (
            <Text type="secondary" style={{ fontSize: 12 }}>
              过期：
              {preview.ttl_ms === -3 ? (
                <Text type="warning">未读到（PTTL 失败，改值时会保留原过期时间）</Text>
              ) : preview.ttl_ms > 0
                ? originalTtlSeconds > 0
                  ? `剩余约 ${originalTtlSeconds} 秒`
                  : // 不足 1 秒：显示「0 秒」会像永不过期或已失效，
                    // 而它其实马上就到。原样给毫秒更准确
                    `即将过期（剩 ${preview.ttl_ms} 毫秒）`
                : '永不过期'}
            </Text>
          ) : null}
          {/* element_count < 0 表示「总数未知」（后端计数命令失败），
              不能当成 0 显示——0 会让用户以为集合是空的 */}
          {preview.element_count < 0 ? (
            <Tag color="warning">总数未知（计数失败）</Tag>
          ) : preview.element_count > (preview.items?.length ?? 0) ? (
            <Tag color="warning">
              共 {preview.element_count} 项，只展示前 {preview.items?.length ?? 0} 项
            </Tag>
          ) : null}
        </Space>
      ) : null}

      {readonlyReason ? (
        <Alert type="info" showIcon message="这个 key 不能直接编辑" description={readonlyReason} />
      ) : null}

      {/* 不存在的 key：先选类型 */}
      {preview && !exists ? (
        <Space wrap>
          <Text>类型</Text>
          <AutoComplete
            style={{ width: 160 }}
            options={TYPE_OPTIONS}
            value={createType}
            onChange={(v) => setCreateType(((v as RedisType) || 'string') as RedisType)}
            // combobox 模式下不显式给 filterOption 默认不做过滤（候选打不动），
            // 与查询页库名下拉共用同一个谓词
            filterOption={(input, opt) => matchNameOption(input, opt?.value)}
          />
        </Space>
      ) : null}

      {canEdit && type === 'string' ? <StringEditor value={strValue} onChange={setStrValue} /> : null}
      {canEdit && type === 'hash' ? <PairRows mode="hash" rows={rows} onChange={setRows} /> : null}
      {canEdit && type === 'zset' ? <PairRows mode="zset" rows={rows} onChange={setRows} /> : null}
      {canEdit && type === 'list' && !exists ? (
        <ListRows rows={rows} onChange={setRows} creating />
      ) : null}
      {canEdit && type === 'set' && !exists ? <SetChipRows rows={rows} onChange={setRows} creating /> : null}
      {canEdit && type === 'list' && exists ? (
        <>
          <ListRows rows={rows} onChange={(next) => setListRowsWithEdits(next)} warnDuplicate />
          {listWarning ? (
            <Alert type="error" showIcon message="有一次删除没有生效" description={listWarning} />
          ) : null}
        </>
      ) : null}
      {canEdit && type === 'set' && exists ? <SetChipRows rows={rows} onChange={setRows} /> : null}

      {exists && canEdit ? (
        <Space wrap>
          <Text>过期</Text>
          <InputNumber
            min={0}
            value={ttlSeconds}
            // 清空输入框时不要落成 0：0 的语义是「永不过期」，会把 PERSIST 发出去，
            // 而用户可能只是想重新输入。保持原值，等用户明确填数字。
            onChange={(v) => {
              if (typeof v === 'number' && Number.isFinite(v) && v >= 0) setTtlSeconds(v)
            }}
            style={{ width: 160 }}
          />
          <Text type="secondary">秒，0 表示永不过期</Text>
        </Space>
      ) : null}

      {exists && canEdit ? (
        <Space wrap>
          <Button danger type={deleteRequested ? 'primary' : 'default'} onClick={() => setDeleteRequested((v) => !v)}>
            {deleteRequested ? '已标记删除（点此取消）' : '删除这个 key'}
          </Button>
          {deleteRequested ? (
            <Text type="danger">
              提交后整个 key 会被删除，回滚会把它恢复成当前值。
              标记删除时，上面的值改动不会提交（只发一条 DEL）。
            </Text>
          ) : null}
        </Space>
      ) : null}
    </Space>
  )

  /**
   * list 的行操作 → 命令（逻辑全在 renderListOps 里，纯函数、有单测）。
   *
   * 这里只负责把「原始列表 / 当前行 / 是否截断」三样交给它。
   * 不在组件里就地推命令的原因：LSET 的下标依赖 LREM 之后的列表位置，
   * 多步编辑很容易算错，而算错的表现是「静默改错元素」或 LSET 越界报错。
   */
  function setListRowsWithEdits(next: Row[]) {
    const orig = preview?.items ?? []
    // 总数未知（-1，计数命令失败）时必须按「可能被截断」保守处理：
    // 屏幕上的 items 只是前 1000 项，若真列表更长，按下标的 LSET 会落到看不见的元素上。
    // 之前写成 `element_count > orig.length`，-1 > 1000 为 false，把「未知」判成了「完整」。
    const count = preview?.element_count ?? 0
    const truncated = count < 0 || count > orig.length
    const res = renderListOps(orig, next.map((r) => r.k), truncated)
    setListEdits(res.edits)
    // 有操作被跳过（重复值下的删除）时要把原因留在界面上，
    // 否则「界面删了、命令里没有」会被当成 bug 却查不到原因
    setListWarning(res.warning ?? '')
    setRows(next)
  }
}
