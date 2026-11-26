import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  Alert,
  AutoComplete,
  Button,
  Card,
  Form,
  Input,
  message,
  Modal,
  Popconfirm,
  Select,
  Space,
  Table,
  Tabs,
  Tag,
  Tooltip,
  Typography,
} from 'antd'
import type { ColumnsType } from 'antd/es/table'
import { DownOutlined, UpOutlined } from '@ant-design/icons'
import { EditorView } from '@codemirror/view'
import { sql } from '@codemirror/lang-sql'
import CodeMirror from '@uiw/react-codemirror'
import dayjs from 'dayjs'
import {
  approveChangeBatch,
  approveChangeTicket,
  cancelChangeTicket,
  createChangeTickets,
  executeChangeTicket,
  getCurrentUser,
  listChangeBatch,
  listChangeTickets,
  listDatabases,
  listMyChangeTickets,
  listMyDatasources,
  rejectChangeTicket,
  rollbackChangeBatch,
  rollbackChangeTicket,
} from '@/api/client'
import type {
  ChangeBatchResult,
  ChangeTicket,
  ChangeTicketStatus,
  DatasourceBrief,
  DatasourceType,
} from '@/api/types'
import { countStatements, isUnconditionalWrite, splitStatements, startsWithKeyword } from '@/sql/parse'

const { Text } = Typography

// 变更工单只支持 SQL 类数据源；Redis / MongoDB 在后端也会被拒，这里直接不列。
const CHANGE_SUPPORTED: DatasourceType[] = ['mysql', 'postgresql']

// 一次最多提交的语句数（与后端 maxChangeBatch 一致）。
const MAX_BATCH = 20

// 工单表格每页行数。整批按钮按「当前页」挂入口行，所以要受控分页、知道当前在第几页。
const PAGE_SIZE = 20

/** 改动可能仍在目标库生效、因而可整批回滚的工单。 */
function inEffect(t: ChangeTicket) {
  // 回滚失败的可重试；执行超时、结果未定的可能已经生效
  return t.status === 'executed' || t.status === 'rollback_failed' || (t.status === 'failed' && !!t.exec_unknown)
}

const statusMeta: Record<ChangeTicketStatus, { color: string; label: string }> = {
  pending: { color: 'processing', label: '待审批' },
  approved: { color: 'cyan', label: '待执行' },
  executing: { color: 'processing', label: '执行中' },
  executed: { color: 'success', label: '已执行' },
  failed: { color: 'error', label: '执行失败' },
  rolled_back: { color: 'purple', label: '已回滚' },
  rollback_failed: { color: 'magenta', label: '回滚失败' },
  rejected: { color: 'error', label: '已驳回' },
  canceled: { color: 'default', label: '已撤销' },
}

// 与后端 changesvc.rollbackDenied 一致：回滚语句比前向语句少禁一个 DROP TABLE
// （建表类工单的回滚只能是它），多禁的只有后端也在拦的这三个。
const ROLLBACK_DENIED_KEYWORDS = ['DROP DATABASE', 'DROP SCHEMA', 'TRUNCATE']

function statusTag(status: ChangeTicketStatus, unknown?: boolean) {
  // 执行超时、结果未定的 failed：语句可能已经生效，不能只显示成「执行失败」
  if (status === 'failed' && unknown) return <Tag color="warning">结果未定</Tag>
  const meta = statusMeta[status] ?? { color: 'default', label: status }
  return <Tag color={meta.color}>{meta.label}</Tag>
}

// 后端禁止的语句：它们的回滚语句恢复不了数据。
const DENIED_KEYWORDS = ['DROP TABLE', 'DROP DATABASE', 'DROP SCHEMA', 'TRUNCATE']

/** 提交前的本地校验，返回给用户看的问题列表；为空表示可以提交。 */
function localIssues(sqlText: string, rollbackSql: string): { level: 'warning' | 'error'; text: string }[] {
  const issues: { level: 'warning' | 'error'; text: string }[] = []
  const n = countStatements(sqlText)
  if (n > 1) {
    issues.push({ level: 'error', text: `这一格里有 ${n} 条语句，每张工单只能提交一条，请用分号后换行拆开。` })
  }
  const m = countStatements(rollbackSql)
  if (m > 1) {
    issues.push({ level: 'error', text: `回滚语句当前包含 ${m} 条，只能填写一条。` })
  }
  const denied = DENIED_KEYWORDS.find((kw) => startsWithKeyword(sqlText, kw))
  if (denied) {
    issues.push({ level: 'error', text: `工单不允许执行 ${denied}：这类语句的回滚语句无法恢复数据。` })
  }
  if (ROLLBACK_DENIED_KEYWORDS.find((kw) => startsWithKeyword(rollbackSql, kw))) {
    issues.push({ level: 'error', text: `回滚语句不允许 ${ROLLBACK_DENIED_KEYWORDS.join(' / ')}：这类语句执行后无法恢复数据。` })
  }
  if (isUnconditionalWrite(sqlText)) {
    issues.push({
      level: 'warning',
      text: '这条 UPDATE / DELETE 没有 WHERE 条件，会作用于整张表。确认这确实是想要的结果再提交。',
    })
  }
  return issues
}

const issueAlerts = (issues: { level: 'warning' | 'error'; text: string }[], style?: React.CSSProperties) =>
  issues.map((i, idx) => <Alert key={idx} type={i.level} showIcon message={i.text} style={{ marginTop: 8, ...style }} />)

const preStyle: React.CSSProperties = {
  background: '#fafafa',
  border: '1px solid #f0f0f0',
  borderRadius: 6,
  padding: 12,
  margin: '6px 0 0',
  whiteSpace: 'pre-wrap',
  wordBreak: 'break-all',
  fontSize: 13,
  maxHeight: 260,
  overflow: 'auto',
}

function SqlBlock({ title, value }: { title: string; value: string }) {
  return (
    <div style={{ marginBottom: 12 }}>
      <Text strong>{title}</Text>
      <pre style={preStyle}>{value}</pre>
    </div>
  )
}

interface Issue {
  level: 'warning' | 'error'
  text: string
}

/** 拆分预览里的一行：一条变更语句 + 配对的回滚语句。 */
interface StatementRow {
  key: number
  sql: string
  rollback: string
}

let rowKeySeed = 1

/**
 * 把编辑器里拆出来的语句同步到预览行，尽量保住用户已经做过的事。
 *
 * - 按语句**内容**复用旧行（不按位置）：用户在预览里调过顺序，编辑器再改一个字符，
 *   不该把顺序打回去、把别的行的回滚清空；
 * - 新出现的语句追加在末尾（没有位置信息可参考，放最后最安全，由用户自己挪）；
 * - 用户在预览里删掉的语句按**条数**记在 removed 里（同一条语句出现两次、只删一次时，
 *   另一次必须留着），编辑器再变也不会把它复活——想要回来就把它从编辑器里
 *   再粘一遍（条数超过删掉的，或编辑器清空后重新出现）。
 */
function syncRows(prev: StatementRow[], stmts: string[], removed: Map<string, number>): StatementRow[] {
  // 每种语句需要几行：编辑器里出现的次数，减去用户在预览里删掉的次数
  const wanted = new Map<string, number>()
  for (const s of stmts) {
    wanted.set(s, (wanted.get(s) ?? 0) + 1)
  }
  for (const [sql, n] of removed) {
    const count = wanted.get(sql) ?? 0
    if (count < n) {
      // 编辑器里这条语句的条数比删掉的还少（或已经没有）：多出来的是用户重新粘回来的，
      // 不能继续当删过的——否则「删光两条、再粘回一条」时那一条永远不显示
      removed.delete(sql)
      continue
    }
    if (count === n) wanted.delete(sql)
    else wanted.set(sql, count - n)
  }
  // 先按现有顺序保留还在编辑器里的行（保住用户调过的顺序与已填的回滚）
  const used = new Map<string, number>()
  const next: StatementRow[] = []
  for (const r of prev) {
    const have = used.get(r.sql) ?? 0
    if (have < (wanted.get(r.sql) ?? 0)) {
      next.push(r)
      used.set(r.sql, have + 1)
    }
  }
  // 编辑器里有、而现有行不够的，补在末尾
  for (const [sql, need] of wanted) {
    for (let i = used.get(sql) ?? 0; i < need; i++) {
      next.push({ key: rowKeySeed++, sql, rollback: '' })
    }
  }
  return next
}

interface SubmitProps {
  onSubmitted: () => void
}

/** 提交工单表单。多条语句时进入拆分预览，确认顺序与回滚后一次提交成一个批次。 */
function SubmitTab({ onSubmitted }: SubmitProps) {
  const [form] = Form.useForm()
  const [datasources, setDatasources] = useState<DatasourceBrief[]>([])
  const [dbOptions, setDbOptions] = useState<string[]>([])
  const [submitting, setSubmitting] = useState(false)

  const sqlText: string = Form.useWatch('sql_text', form) ?? ''
  const rollbackSql: string = Form.useWatch('rollback_sql', form) ?? ''

  // 多条语句：拆分预览。拆分只认代码部分的分号（字符串 / 注释里的不算）。
  const stmts = useMemo(() => splitStatements(sqlText ?? ''), [sqlText])
  const multi = stmts.length > 1
  const tooMany = stmts.length > MAX_BATCH

  const [rows, setRows] = useState<StatementRow[]>([])
  // 用户在预览里删掉的语句（按内容记条数），见 syncRows
  const removedRef = useRef(new Map<string, number>())
  const stmtKey = stmts.join('\u0000')
  useEffect(() => {
    setRows((prev) => syncRows(prev, stmts, removedRef.current))
    // stmts 由 stmtKey 派生，用 join 后的串做依赖避免每次渲染都重建
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [stmtKey])

  // 进入多条模式时清掉单条模式的回滚语句：那个字段不渲染了，但值还在 Form 里，
  // 切回单条时它会原样出现，容易让人误以为已经为当前语句填好了回滚。
  useEffect(() => {
    if (multi) form.setFieldValue('rollback_sql', undefined)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [multi])

  const [confirming, setConfirming] = useState(false)

  // 单条模式：直接校验两段 SQL。多条模式：每行各自校验，另外每行必须有回滚语句。
  const singleIssues: Issue[] = useMemo(
    () => (multi ? [] : localIssues(sqlText ?? '', rollbackSql ?? '')),
    [multi, sqlText, rollbackSql],
  )
  const rowIssues = useMemo(
    () =>
      rows.map((r) => {
        const list = localIssues(r.sql, r.rollback)
        if (!r.rollback.trim()) {
          list.unshift({ level: 'error', text: '缺少回滚语句：请为这一条配对一条能撤销它的回滚语句。' })
        }
        return list
      }),
    [rows],
  )
  const hasError =
    tooMany ||
    (multi && rows.length === 0) ||
    singleIssues.some((i) => i.level === 'error') ||
    (multi && rowIssues.some((list) => list.some((i) => i.level === 'error')))

  useEffect(() => {
    listMyDatasources()
      .then((items) => setDatasources(items.filter((d) => CHANGE_SUPPORTED.includes(d.type))))
      .catch((e) => message.error((e as Error).message))
  }, [])

  const loadDatabases = async (id: number) => {
    form.setFieldValue('database', undefined)
    try {
      setDbOptions(await listDatabases(id))
    } catch {
      // 库列表拉不到不影响手填：目标库允许直接输入
      setDbOptions([])
    }
  }

  const move = (from: number, to: number) => {
    if (to < 0 || to >= rows.length) return
    setRows((prev) => {
      const next = [...prev]
      ;[next[from], next[to]] = [next[to], next[from]]
      return next
    })
  }

  const removeRow = (row: StatementRow) => {
    const removed = removedRef.current
    removed.set(row.sql, (removed.get(row.sql) ?? 0) + 1)
    setRows((prev) => prev.filter((x) => x.key !== row.key))
  }

  const validatedFields = async () => {
    const fields: string[] = ['datasource_id', 'database', 'title', 'reason', 'sql_text']
    if (!multi) fields.push('rollback_sql')
    return form.validateFields(fields)
  }

  const doSubmit = async () => {
    // 表单在打开确认弹窗前已经校验过；这里只取值
    const values = await validatedFields().catch(() => null)
    if (!values) {
      setConfirming(false)
      return
    }
    const statements = multi
      ? rows.map((r) => ({ sql_text: r.sql, rollback_sql: r.rollback.trim() }))
      : [{ sql_text: (values.sql_text as string).trim(), rollback_sql: (values.rollback_sql as string).trim() }]
    setSubmitting(true)
    try {
      const res = await createChangeTickets({
        datasource_id: values.datasource_id as number,
        database: (values.database as string).trim(),
        title: (values.title as string).trim(),
        reason: (values.reason as string).trim(),
        statements,
      })
      setConfirming(false)
      if (res.batch_id) {
        message.success(`已拆成 ${res.ids.length} 张工单并提交（同一批次），等待 DBA 整批审批`)
      } else {
        message.success('工单已提交，等待 DBA 审批')
      }
      form.resetFields()
      setRows([])
      removedRef.current = new Map()
      setDbOptions([])
      onSubmitted()
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setSubmitting(false)
    }
  }

  const submit = async () => {
    // 先校验表单：未填标题 / 原因时不打开确认弹窗，否则字段错误被遮罩挡住看不到
    const ok = await validatedFields().then(
      () => true,
      () => false,
    )
    if (!ok) return
    // 多条：先让用户确认执行顺序，确认后才真正提交
    if (multi) {
      setConfirming(true)
      return
    }
    await doSubmit()
  }

  const editorExtensions = useMemo(() => [sql(), EditorView.lineWrapping], [])

  return (
    <Form form={form} layout="vertical" style={{ maxWidth: 960 }} requiredMark="optional">
      <Space size={16} align="start" style={{ display: 'flex' }}>
        <Form.Item
          label="数据源"
          name="datasource_id"
          rules={[{ required: true, message: '请选择数据源' }]}
          style={{ width: 280 }}
        >
          <Select
            placeholder="仅 MySQL / PostgreSQL"
            options={datasources.map((d) => ({ value: d.id, label: d.name }))}
            onChange={(v) => void loadDatabases(v)}
          />
        </Form.Item>
        <Form.Item
          label="目标库"
          name="database"
          extra="MySQL 填库名；PostgreSQL 填 schema。SQL 里的表名请自行带上前缀。"
          rules={[{ required: true, whitespace: true, message: '请选择或填写目标库' }]}
          style={{ width: 280 }}
        >
          <AutoComplete
            placeholder="选择或直接输入"
            options={dbOptions.map((d) => ({ value: d }))}
            filterOption={(input, opt) => String(opt?.value ?? '').includes(input)}
          />
        </Form.Item>
      </Space>
      <Form.Item
        label="标题"
        name="title"
        rules={[{ required: true, whitespace: true, message: '请填写标题' }]}
        style={{ maxWidth: 600 }}
      >
        <Input placeholder="一句话说明这次变更做什么" maxLength={100} />
      </Form.Item>
      <Form.Item
        label="变更原因"
        name="reason"
        rules={[{ required: true, whitespace: true, message: '请填写变更原因' }]}
      >
        <Input.TextArea rows={2} maxLength={2000} placeholder="为什么要改、影响范围、是否已通知业务方" />
      </Form.Item>
      <Form.Item
        label="变更语句"
        name="sql_text"
        extra="多条语句用分号分隔，会自动拆成多张工单按顺序执行；每条都要配对一条回滚语句。"
        rules={[{ required: true, whitespace: true, message: '请填写变更语句' }]}
      >
        <CodeMirror height="200px" theme="light" extensions={editorExtensions} basicSetup={{ lineNumbers: true }} />
      </Form.Item>
      {!multi && (
        <Form.Item
          label="回滚语句（只能一条，审批时与变更语句一并审）"
          name="rollback_sql"
          rules={[{ required: true, whitespace: true, message: '必须填写回滚语句' }]}
          extra="工单执行成功后 DBA 可以直接执行这段语句把数据改回去，请确保它能撤销上面的变更。"
        >
          <CodeMirror height="120px" theme="light" extensions={editorExtensions} basicSetup={{ lineNumbers: true }} />
        </Form.Item>
      )}

      {tooMany && (
        <Alert
          type="error"
          showIcon
          style={{ marginBottom: 8, maxWidth: 960 }}
          message={`一次最多提交 ${MAX_BATCH} 条语句，当前 ${stmts.length} 条，请分多次提交。`}
        />
      )}
      {!multi && issueAlerts(singleIssues)}

      {multi && !tooMany && (
        <Card
          size="small"
          title={`拆分预览：将按以下顺序提交 ${rows.length} 张工单`}
          style={{ marginBottom: 16, maxWidth: 960 }}
          extra={<Text type="secondary">整批按序执行，可整批逆序回滚</Text>}
        >
          <Alert
            type="info"
            showIcon
            style={{ marginBottom: 12 }}
            message="每张工单一条语句，DBA 会按这里的顺序逐张审批并执行；某一条失败则停止，后面的不会执行。请调整顺序并为每条配对回滚语句。"
          />
          {rows.length < stmts.length && (
            <Alert
              type="warning"
              showIcon
              style={{ marginBottom: 12 }}
              message={`已从预览里删除 ${stmts.length - rows.length} 条语句，它们不会提交。删除的语句在编辑器里内容不变就不会再加回来。`}
            />
          )}
          {rows.length === 0 && (
            <Alert type="error" showIcon style={{ marginBottom: 12 }} message="至少保留一条语句才能提交。" />
          )}
          {rows.map((r, i) => (
            <div
              key={r.key}
              style={{ border: '1px solid #f0f0f0', borderRadius: 8, padding: 12, marginBottom: 12, background: '#fff' }}
            >
              <Space style={{ marginBottom: 4 }}>
                <Tag color="blue">{i + 1}</Tag>
                <Button size="small" icon={<UpOutlined />} disabled={i === 0} onClick={() => move(i, i - 1)} />
                <Button
                  size="small"
                  icon={<DownOutlined />}
                  disabled={i === rows.length - 1}
                  onClick={() => move(i, i + 1)}
                />
                <Popconfirm title="删除这条语句？（不会提交）" onConfirm={() => removeRow(r)}>
                  <Button size="small" danger>
                    删除
                  </Button>
                </Popconfirm>
              </Space>
              <pre style={{ ...preStyle, margin: 0 }}>{r.sql}</pre>
              <Input.TextArea
                style={{ marginTop: 8 }}
                rows={2}
                placeholder={`第 ${i + 1} 条的回滚语句（必填）`}
                value={r.rollback}
                onChange={(e) => {
                  const v = e.target.value
                  setRows((p) => p.map((x) => (x.key === r.key ? { ...x, rollback: v } : x)))
                }}
              />
              {issueAlerts(rowIssues[i])}
            </div>
          ))}
        </Card>
      )}

      <Button type="primary" onClick={submit} loading={submitting} disabled={hasError}>
        {multi ? '确认顺序并提交' : '提交工单'}
      </Button>

      {/* 多条语句：提交前再确认一次执行顺序 */}
      <Modal
        title={`确认提交 ${rows.length} 张工单`}
        open={confirming}
        onCancel={() => setConfirming(false)}
        onOk={doSubmit}
        confirmLoading={submitting}
        okText={`按此顺序提交`}
        width={760}
      >
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 12 }}
          message="工单会按下面的顺序逐张执行。后面的语句如果依赖前面的结果，请确认顺序正确。"
        />
        <ol style={{ paddingLeft: 20 }}>
          {rows.map((r) => (
            <li key={r.key} style={{ marginBottom: 6 }}>
              <pre style={{ ...preStyle, maxHeight: 120, padding: 8 }}>{r.sql}</pre>
            </li>
          ))}
        </ol>
      </Modal>
    </Form>
  )
}

export default function ChangesPage() {
  const me = getCurrentUser()
  const isDBA = ['dba', 'superadmin'].includes(me?.role ?? '')
  const [tab, setTab] = useState('submit')
  const [mine, setMine] = useState<ChangeTicket[]>([])
  const [all, setAll] = useState<ChangeTicket[]>([])
  const [allStatus, setAllStatus] = useState<string>('pending')
  // 「全部工单」表格的当前页；切换状态筛选后回到第 1 页
  const [allPage, setAllPage] = useState(1)
  const [loading, setLoading] = useState(false)

  const [detail, setDetail] = useState<ChangeTicket | null>(null)
  // 详情属于某个批次时，顺带拉出同批工单
  const [batchItems, setBatchItems] = useState<ChangeTicket[]>([])
  const [batchItemsFailed, setBatchItemsFailed] = useState(false)
  const [review, setReview] = useState<{ ticket: ChangeTicket; action: 'approve' | 'reject' } | null>(null)
  const [comment, setComment] = useState('')
  const [rollbackTarget, setRollbackTarget] = useState<ChangeTicket | null>(null)
  // 批次操作：整批通过 / 整批回滚
  const [batchAction, setBatchAction] = useState<{ batchId: string; mode: 'approve' | 'rollback' } | null>(null)
  const [batchBusy, setBatchBusy] = useState(false)
  const [busy, setBusy] = useState(false)

  const load = useCallback(async () => {
    setLoading(true)
    try {
      const [m, a] = await Promise.all([
        listMyChangeTickets(),
        isDBA ? listChangeTickets(allStatus) : Promise.resolve([] as ChangeTicket[]),
      ])
      setMine(m)
      setAll(a)
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setLoading(false)
    }
  }, [isDBA, allStatus])

  useEffect(() => {
    void load()
  }, [load])

  useEffect(() => {
    if (!detail?.batch_id) {
      setBatchItems([])
      setBatchItemsFailed(false)
      return
    }
    // 快速切换详情时，过期响应不能覆盖当前批次的列表
    let stale = false
    setBatchItems([])
    setBatchItemsFailed(false)
    listChangeBatch(detail.batch_id)
      .then((b) => {
        if (!stale) setBatchItems(b.items)
      })
      .catch(() => {
        if (!stale) setBatchItemsFailed(true)
      })
    return () => {
      stale = true
    }
  }, [detail])

  /**
   * 单张执行 / 回滚的结果提示。persistFailed 表示语句跑了、但状态没记上：
   * 这时后端给的是「按语句结果推出来的状态」，不能当成功报，要用警告样式并原文展示说明。
   */
  const showResult = (label: string, affected: number, error?: string, persistFailed?: boolean) => {
    if (persistFailed) {
      Modal.warning({
        title: `${label}的结果未记上，请刷新确认`,
        width: 720,
        content: (
          <pre style={{ whiteSpace: 'pre-wrap' }}>
            {error || '语句已在目标库执行，但工单状态写入失败。请刷新确认工单的当前状态；确认之前不要重试，重试会让语句再执行一次。'}
          </pre>
        ),
      })
    } else if (error) {
      Modal.error({ title: `${label}失败`, width: 720, content: <pre style={{ whiteSpace: 'pre-wrap' }}>{error}</pre> })
    } else {
      message.success(`${label}成功，影响 ${affected} 行`)
    }
  }

  /** 整批通过 / 回滚的结果：每张一行，中途停止时说明停在哪。 */
  const showBatchResult = (label: string, res: ChangeBatchResult) => {
    // 语句跑了但状态没记上的行：表里给的状态是按语句结果推的，不能当成功展示
    const persistFailed = res.results.filter((r) => r.persist_failed)
    const cols: ColumnsType<ChangeBatchResult['results'][number]> = [
      { title: '序号', dataIndex: 'seq', width: 60 },
      { title: '工单', dataIndex: 'ticket_id', width: 70 },
      {
        title: '结果',
        width: 110,
        render: (_, r) =>
          r.persist_failed ? (
            <Tag color="warning">结果未记上</Tag>
          ) : r.skipped ? (
            <Tag>跳过</Tag>
          ) : r.status ? (
            statusTag(r.status)
          ) : (
            <Tag color="error">未处理</Tag>
          ),
      },
      { title: '影响行数', dataIndex: 'affected_rows', width: 90, render: (v: number) => v ?? '—' },
      {
        title: '说明',
        render: (_, r) =>
          r.error ? <pre style={{ whiteSpace: 'pre-wrap', margin: 0, fontSize: 12 }}>{r.error}</pre> : '',
      },
    ]
    const modal = persistFailed.length > 0 ? Modal.warning : Modal.info
    modal({
      title: (
        <span>
          {label}
          {persistFailed.length > 0
            ? `（有 ${persistFailed.length} 张结果未记上，请刷新确认）`
            : res.stopped ? '（中途停止）' : '（全部完成）'}
        </span>
      ),
      width: 820,
      content: (
        <>
          {persistFailed.length > 0 && (
            <Alert
              type="warning"
              showIcon
              message="这些工单的语句已经执行，但状态没有写进工单表。请刷新确认它们的当前状态；确认之前不要重试，重试会让语句再执行一次。"
              style={{ margin: '8px 0 12px' }}
            />
          )}
          <Alert type={res.stopped || persistFailed.length > 0 ? 'warning' : 'success'} showIcon message={res.message} style={{ margin: '8px 0 12px' }} />
          <Table
            rowKey={(r) => String(r.ticket_id)}
            size="small"
            pagination={false}
            columns={cols}
            dataSource={res.results}
          />
        </>
      ),
    })
  }

/** 请求没有得到响应（超时 / 断网）：语句可能已经在目标库执行，不能提示成普通的失败。 */
function isNoResponse(err: unknown) {
  const code = (err as { code?: string } | null)?.code
  return code === 'ECONNABORTED' || code === 'ETIMEDOUT' || code === 'ERR_NETWORK'
}

function noResponseWarning(label: string) {
  Modal.warning({
    title: `${label}没有得到执行结果`,
    content: '等待后端响应超时或网络已断开，不代表没有执行。请刷新列表查看工单的当前状态，不要立即重复操作。',
  })
}

  const doReview = async () => {
    if (!review) return
    if (review.action === 'reject' && !comment.trim()) return
    setBusy(true)
    try {
      if (review.action === 'approve') {
        // 通过即自动执行：请求会等到语句跑完，大表 DDL 可能要几分钟
        const res = await approveChangeTicket(review.ticket.id, comment)
        if (res.deferred) {
          Modal.warning({ title: '已审批通过，但本次没有执行', width: 720, content: <pre style={{ whiteSpace: 'pre-wrap' }}>{res.error}</pre> })
        } else if (res.error) {
          showResult('执行', res.affected_rows ?? 0, res.error, res.persist_failed)
        } else {
          showResult('审批通过并执行', res.affected_rows ?? 0, undefined, res.persist_failed)
        }
      } else {
        await rejectChangeTicket(review.ticket.id, comment)
        message.success('已驳回')
      }
      setReview(null)
      setComment('')
      void load()
    } catch (e) {
      if (isNoResponse(e)) {
        // 关掉弹窗：留着「确定」按钮会让人再点一次；后端继续执行，结果看列表
        setReview(null)
        setComment('')
        noResponseWarning(review.action === 'approve' ? '通过并执行' : '驳回')
        void load()
      } else {
        message.error((e as Error).message)
      }
    } finally {
      setBusy(false)
    }
  }

  const doExecute = async (t: ChangeTicket) => {
    setBusy(true)
    try {
      const res = await executeChangeTicket(t.id)
      showResult('执行', res.affected_rows ?? 0, res.error, res.persist_failed)
      void load()
    } catch (e) {
      if (isNoResponse(e)) noResponseWarning('执行')
      else message.error((e as Error).message)
      void load()
    } finally {
      setBusy(false)
    }
  }

  const doRollback = async () => {
    if (!rollbackTarget) return
    setBusy(true)
    try {
      const res = await rollbackChangeTicket(rollbackTarget.id)
      showResult('回滚', res.affected_rows ?? 0, res.error, res.persist_failed)
      setRollbackTarget(null)
      void load()
    } catch (e) {
      if (isNoResponse(e)) {
        // 回滚语句可能已经跑过：留着弹窗再点一次会重跑（对不幂等的回滚会改坏数据）
        setRollbackTarget(null)
        noResponseWarning('回滚')
      } else {
        message.error((e as Error).message)
      }
      void load()
    } finally {
      setBusy(false)
    }
  }

  // ---- 批次：整批通过 / 整批回滚 ----

  const [batchTickets, setBatchTickets] = useState<ChangeTicket[]>([])
  const [batchLoadFailed, setBatchLoadFailed] = useState(false)
  useEffect(() => {
    if (!batchAction) {
      setBatchTickets([])
      setBatchLoadFailed(false)
      return
    }
    // 先清空上一个批次的列表，避免弹窗短暂显示别的批次的工单；
    // 关闭或切换批次后到达的旧响应直接丢弃
    let stale = false
    setBatchTickets([])
    setBatchLoadFailed(false)
    listChangeBatch(batchAction.batchId)
      .then((b) => {
        if (!stale) setBatchTickets(b.items)
      })
      .catch((e) => {
        if (stale) return
        message.error((e as Error).message)
        setBatchLoadFailed(true)
      })
    return () => {
      stale = true
    }
  }, [batchAction])

  const batchLoaded = !!batchAction && !batchLoadFailed && batchTickets.length > 0
  // 当前弹窗指向的批次：doBatch 的 catch 在异步之后才跑，闭包里的 batchAction 是发起请求时的值
  const batchActionRef = useRef(batchAction)
  batchActionRef.current = batchAction
  const batchHasOwn = batchTickets.some((t) => t.username === me?.username)
  const batchPending = batchTickets.some((t) => t.status === 'pending' || t.status === 'approved')
  // 回滚失败的可重试，所以也算「仍生效」；执行超时、结果未定的可能已经生效，同样算
  const batchInEffect = batchTickets.some(inEffect)

  const doBatch = async () => {
    if (!batchAction) return
    setBatchBusy(true)
    try {
      const res =
        batchAction.mode === 'approve'
          ? await approveChangeBatch(batchAction.batchId, comment, batchTickets.length)
          : await rollbackChangeBatch(batchAction.batchId, batchTickets.length)
      setBatchAction(null)
      setComment('')
      showBatchResult(batchAction.mode === 'approve' ? '整批通过' : '整批回滚', res)
      void load()
    } catch (e) {
      // 后端用的是独立 ctx，浏览器超时 / 断网时语句仍会继续执行。
      // 拦截器抛出的是普通 Error，只在「没有响应」时带 axios 的 code。
      if (isNoResponse(e)) {
        // 关掉弹窗：里面的状态是打开时的旧值，留着 OK 按钮会让人再点一次
        setBatchAction(null)
        setComment('')
        Modal.warning({
          title: '没有得到执行结果',
          content: '等待后端响应超时或网络已断开，不代表没有执行。请刷新列表查看各工单的状态，不要立即重复提交。',
        })
      } else {
        message.error((e as Error).message)
        // 后端拒绝了（多半是状态已变化）：重新拉取批次，让弹窗里的状态跟上。
        // 只在用户没有关掉 / 切换弹窗时才做——闭包里的 batchAction 是发起请求时的值。
        if (batchActionRef.current?.batchId === batchAction.batchId) setBatchAction({ ...batchAction })
      }
      void load()
    } finally {
      setBatchBusy(false)
    }
  }

  /**
   * 按批次汇总**当前页**的数据：entryId 是该批在本页 seq 最小的工单，整批按钮只挂在它上面
   * （避免每行都出现一遍）。按页而不是按整个筛选结果算：批次入口行落在别的页时，
   * 本页该批次的其它行上一个按钮都没有。按钮显示与否看参与汇总的行里有没有可处理的状态。
   */
  const batchAgg = (rows: ChangeTicket[]) => {
    const m = new Map<string, { entryId: number; minSeq: number; pending: boolean; inEffect: boolean }>()
    for (const r of rows) {
      if (!r.batch_id) continue
      const cur = m.get(r.batch_id) ?? { entryId: r.id, minSeq: r.seq, pending: false, inEffect: false }
      if (r.seq < cur.minSeq) {
        cur.entryId = r.id
        cur.minSeq = r.seq
      }
      if (r.status === 'pending' || r.status === 'approved') cur.pending = true
      if (inEffect(r)) cur.inEffect = true
      m.set(r.batch_id, cur)
    }
    return m
  }
  const reviewRows = tab === 'review' && isDBA ? all : mine
  const reviewPageRows = reviewRows.slice((allPage - 1) * PAGE_SIZE, allPage * PAGE_SIZE)
  const batchEntries = batchAgg(reviewPageRows)
  // 详情弹窗里的整批按钮看的是整批（不受状态筛选影响）：筛选「待审批」时已执行的入口行不在列表里，
  // 「整批回滚」在表格上完全不出现，只能靠这里。
  const detailBatchPending = batchItems.some((t) => t.status === 'pending' || t.status === 'approved')
  const detailBatchInEffect = batchItems.some(inEffect)

  const columns = (mode: 'mine' | 'review'): ColumnsType<ChangeTicket> => [
    { title: 'ID', dataIndex: 'id', width: 60 },
    { title: '标题', dataIndex: 'title', width: 180, ellipsis: true },
    { title: '数据源', dataIndex: 'datasource_name', width: 120 },
    { title: '目标库', dataIndex: 'database', width: 110, render: (v: string) => <Text code>{v}</Text> },
    { title: '申请人', dataIndex: 'username', width: 90 },
    {
      title: '批次',
      width: 80,
      render: (_, r) =>
        r.batch_id ? (
          <Tooltip title={`批次 ${r.batch_id}`}>
            <Tag color="geekblue">第 {r.seq} 步</Tag>
          </Tooltip>
        ) : (
          '—'
        ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 100,
      render: (v: ChangeTicketStatus, r) => statusTag(v, r.exec_unknown),
    },
    {
      title: '影响行数',
      dataIndex: 'affected_rows',
      width: 90,
      render: (v: number, r) => (r.executed_at ? v : '—'),
    },
    {
      title: '提交时间',
      dataIndex: 'created_at',
      width: 140,
      render: (v: string) => dayjs(v).format('YYYY-MM-DD HH:mm'),
    },
    {
      title: '操作',
      width: 260,
      fixed: 'right',
      render: (_, r) => (
        <Space size={4} wrap>
          <Button size="small" onClick={() => setDetail(r)}>
            查看
          </Button>
          {mode === 'mine' && (r.status === 'pending' || r.status === 'approved') && (
            <Popconfirm
              title="撤销这张工单？"
              description={r.status === 'approved' ? '已通过但尚未执行，撤销后不再执行。' : undefined}
              onConfirm={async () => {
                await cancelChangeTicket(r.id).catch((e) => message.error((e as Error).message))
                void load()
              }}
            >
              <Button size="small">撤销</Button>
            </Popconfirm>
          )}
          {mode === 'review' &&
            r.batch_id &&
            batchEntries.get(r.batch_id)?.entryId === r.id &&
            batchEntries.get(r.batch_id)?.pending && (
              <Button size="small" type="primary" onClick={() => { setBatchAction({ batchId: r.batch_id!, mode: 'approve' }); setComment('') }}>
                整批通过
              </Button>
            )}
          {mode === 'review' &&
            r.batch_id &&
            batchEntries.get(r.batch_id)?.entryId === r.id &&
            batchEntries.get(r.batch_id)?.inEffect && (
              <Button size="small" danger onClick={() => setBatchAction({ batchId: r.batch_id!, mode: 'rollback' })}>
                整批回滚
              </Button>
            )}
          {mode === 'review' && !r.batch_id && r.status === 'pending' && (
            <>
              {r.username === me?.username ? (
                <Text type="warning">不能审批自己的工单</Text>
              ) : (
                <>
                  <Button size="small" type="primary" onClick={() => { setReview({ ticket: r, action: 'approve' }); setComment('') }}>
                    通过并执行
                  </Button>
                  <Button size="small" danger onClick={() => { setReview({ ticket: r, action: 'reject' }); setComment('') }}>
                    驳回
                  </Button>
                </>
              )}
            </>
          )}
          {mode === 'review' && !r.batch_id && r.status === 'approved' && (
            <Button size="small" type="primary" loading={busy} onClick={() => void doExecute(r)}>
              执行
            </Button>
          )}
          {mode === 'review' && !r.batch_id && (r.status === 'executed' || r.status === 'rollback_failed' || (r.status === 'failed' && !!r.exec_unknown)) && (
            <Button
              size="small"
              danger
              loading={busy}
              onClick={() => setRollbackTarget(r)}
              // 回滚失败的是「重试」；结果未定的先到目标库核实再回滚——按钮文案要让人知道点的不是同一个东西
            >
              {r.status === 'rollback_failed' ? '重试回滚' : '回滚'}
            </Button>
          )}
        </Space>
      ),
    },
  ]

  // 批次弹窗里展示的列：序号 / 工单 / 状态 / 变更与回滚语句
  const batchCols: ColumnsType<ChangeTicket> = [
    { title: '序号', dataIndex: 'seq', width: 60 },
    { title: '工单', dataIndex: 'id', width: 70 },
    { title: '状态', dataIndex: 'status', width: 110, render: (v: ChangeTicketStatus, r) => statusTag(v, r.exec_unknown) },
    { title: '变更语句', dataIndex: 'sql_text', render: (v: string) => <pre style={{ ...preStyle, maxHeight: 100, padding: 6 }}>{v}</pre> },
    { title: '回滚语句', dataIndex: 'rollback_sql', render: (v: string) => <pre style={{ ...preStyle, maxHeight: 100, padding: 6 }}>{v}</pre> },
  ]

  return (
    <Card
      title="数据变更"
      extra={
        <Tabs
          activeKey={tab}
          onChange={setTab}
          size="small"
          type="card"
          style={{ marginBottom: -16 }}
          items={[
            { key: 'submit', label: '提交工单' },
            { key: 'mine', label: '我的工单' },
            ...(isDBA ? [{ key: 'review', label: '全部工单' }] : []),
          ]}
        />
      }
    >
      {tab === 'submit' && <SubmitTab onSubmitted={() => void load()} />}

      {tab === 'mine' && (
        <Table
          rowKey="id"
          columns={columns('mine')}
          dataSource={mine}
          pagination={{ pageSize: 20 }}
          loading={loading}
          scroll={{ x: 1230 }}
        />
      )}

      {tab === 'review' && isDBA && (
        <>
          <Space style={{ marginBottom: 12 }}>
            <span>状态：</span>
            <Select
              value={allStatus}
              style={{ width: 160 }}
              onChange={(v) => {
                setAllStatus(v)
                setAllPage(1)
              }}
              options={[
                { value: 'pending', label: '待审批' },
                { value: 'approved', label: '待执行' },
                { value: 'executed', label: '已执行' },
                { value: 'failed', label: '执行失败' },
                { value: 'rolled_back', label: '已回滚' },
                { value: 'rollback_failed', label: '回滚失败' },
                { value: 'rejected', label: '已驳回' },
                { value: '', label: '全部' },
              ]}
            />
          </Space>
          <Table
            rowKey="id"
            columns={columns('review')}
            dataSource={all}
            loading={loading}
            scroll={{ x: 1230 }}
            pagination={{ pageSize: PAGE_SIZE, current: allPage, onChange: setAllPage }}
          />
        </>
      )}

      {/* 详情：两段 SQL + 执行 / 回滚结果 + 同批工单 */}
      <Modal title={`工单 #${detail?.id ?? ''}`} open={!!detail} footer={null} width={860} onCancel={() => setDetail(null)}>
        {detail && (
          <>
            <Text type="secondary">
              {detail.username} · {detail.datasource_name} / <Text code>{detail.database}</Text> ·{' '}
              {dayjs(detail.created_at).format('YYYY-MM-DD HH:mm')}
            </Text>
            <p style={{ margin: '8px 0' }}>
              <Text strong>{detail.title}</Text>
            </p>
            <Text type="secondary">原因：{detail.reason}</Text>
            <SqlBlock title="变更语句" value={detail.sql_text} />
            <SqlBlock title="回滚语句" value={detail.rollback_sql} />
            {detail.review_comment ? <p>审批意见：{detail.review_comment}</p> : null}
            {detail.executed_at ? (
              <Alert
                type={detail.exec_unknown ? 'warning' : detail.exec_error ? 'error' : 'success'}
                showIcon
                message={
                  detail.exec_unknown
                    ? '执行结果未定：语句执行超时，改动可能已经在目标库生效，请核实'
                    : `执行${detail.exec_error ? '失败' : '成功'}：影响 ${detail.affected_rows} 行，耗时 ${detail.exec_elapsed_ms} ms`
                }
                description={detail.exec_error ? <pre style={{ whiteSpace: 'pre-wrap', margin: 0 }}>{detail.exec_error}</pre> : undefined}
              />
            ) : null}
            {detail.rollback_at ? (
              <Alert
                style={{ marginTop: 8 }}
                type={detail.rollback_error ? 'error' : 'success'}
                showIcon
                message={`回滚${detail.rollback_error ? '失败' : '成功'}：影响 ${detail.rollback_affected_rows} 行`}
                description={detail.rollback_error ? <pre style={{ whiteSpace: 'pre-wrap', margin: 0 }}>{detail.rollback_error}</pre> : undefined}
              />
            ) : null}
            {detail.batch_id && (
              <>
                <div style={{ marginTop: 16 }}>
                  <Text strong>同批工单（按执行顺序）</Text>
                  {/* 整批按钮在这里也放一份：表格上的入口行会被状态筛选 / 分页藏起来 */}
                  {isDBA && batchItems.length > 0 && (detailBatchPending || detailBatchInEffect) && (
                    <Space style={{ marginLeft: 12 }}>
                      {detailBatchPending && (
                        <Button
                          size="small"
                          type="primary"
                          loading={busy}
                          onClick={() => { setBatchAction({ batchId: detail.batch_id!, mode: 'approve' }); setComment('') }}
                        >
                          整批通过
                        </Button>
                      )}
                      {detailBatchInEffect && (
                        <Button
                          size="small"
                          danger
                          loading={busy}
                          onClick={() => setBatchAction({ batchId: detail.batch_id!, mode: 'rollback' })}
                        >
                          整批回滚
                        </Button>
                      )}
                    </Space>
                  )}
                  <Table
                    style={{ marginTop: 8 }}
                    rowKey="id"
                    size="small"
                    pagination={false}
                    columns={batchCols}
                    dataSource={batchItems}
                  />
                </div>
              </>
            )}
          </>
        )}
        {detail?.batch_id && !batchItemsFailed && batchItems.length === 0 && <Text type="secondary">（同批工单加载中…）</Text>}
        {detail?.batch_id && batchItemsFailed && (
          <Alert
            type="error"
            showIcon
            style={{ marginTop: 12 }}
            message="同批工单加载失败"
            description="关闭弹窗后重新打开可重试。"
          />
        )}
      </Modal>

      {/* 批次操作弹窗：列出同批工单，整批通过或整批逆序回滚 */}
      <Modal
        title={batchAction?.mode === 'approve' ? `整批通过 ${batchTickets.length} 张工单` : `整批回滚 ${batchTickets.length} 张工单`}
        open={!!batchAction}
        onCancel={() => {
          // 请求在途时关掉弹窗，结果提示会照常弹出，但弹窗里的状态已是旧值；留着比关掉更不容易误操作
          if (!batchBusy) setBatchAction(null)
        }}
        maskClosable={false}
        onOk={doBatch}
        confirmLoading={batchBusy}
        okText={batchAction?.mode === 'approve' ? '确认整批通过并执行' : '确认整批回滚'}
        okButtonProps={{
          danger: batchAction?.mode === 'rollback',
          disabled:
            !batchLoaded ||
            (batchAction?.mode === 'approve' ? batchHasOwn || !batchPending : !batchInEffect),
        }}
        width={900}
      >
        {batchAction && (
          <>
            <Alert
              type="warning"
              style={{ marginBottom: 12 }}
              showIcon
              message={
                batchAction.mode === 'approve'
                  ? '整批通过会立即按顺序执行，并等待全部执行结束。后面的语句通常依赖前面的结果，请核对顺序。'
                  : '整批回滚立即执行、不走审批，且每张工单只能回滚一次。将从最后一条生效的开始逆序回滚；回滚失败的会重试。'
              }
            />
            {batchLoadFailed && (
              <Alert
                type="error"
                showIcon
                style={{ marginBottom: 12 }}
                message="批次工单加载失败，请关闭弹窗后重试。"
                action={
                  <Button size="small" onClick={() => setBatchAction({ ...batchAction })}>
                    重新加载
                  </Button>
                }
              />
            )}
            {batchAction.mode === 'approve' && batchHasOwn && (
              <Alert type="error" showIcon style={{ marginBottom: 12 }} message="批次里有自己提交的工单，不能整批审批。" />
            )}
            {batchAction.mode === 'approve' && (
              <Input.TextArea
                rows={2}
                placeholder="审批意见（可选，对整批生效）"
                value={comment}
                onChange={(e) => setComment(e.target.value)}
              />
            )}
            <div style={{ marginTop: 12 }}>
              <Table
                rowKey="id"
                size="small"
                pagination={false}
                loading={!!batchAction && !batchLoadFailed && batchTickets.length === 0}
                columns={batchCols}
                dataSource={batchAction.mode === 'rollback' ? [...batchTickets].reverse() : batchTickets}
              />
            </div>
          </>
        )}
      </Modal>

      {/* 审批弹窗：并排展示两段 SQL，确认后通过即执行 */}
      <Modal
        title={review?.action === 'approve' ? '通过并执行' : '驳回工单'}
        open={!!review}
        onCancel={() => setReview(null)}
        onOk={doReview}
        confirmLoading={busy}
        okText={review?.action === 'approve' ? '确认通过并执行' : '确认驳回'}
        okButtonProps={{ danger: review?.action === 'reject', disabled: review?.action === 'reject' && !comment.trim() }}
        width={760}
      >
        {review && (
          <>
            <Alert
              type={review.action === 'approve' ? 'warning' : 'info'}
              showIcon
              style={{ marginBottom: 12 }}
              message={
                review.action === 'approve'
                  ? '通过后会立即执行下面的变更语句，并等待执行结束。执行结果会记录在工单上。'
                  : '驳回必须填写原因，申请人会看到。'
              }
            />
            <Text type="secondary">
              {review.ticket.username} · {review.ticket.datasource_name} / <Text code>{review.ticket.database}</Text>
            </Text>
            <p style={{ margin: '8px 0' }}>
              <Text strong>{review.ticket.title}</Text>
            </p>
            <Text type="secondary">原因：{review.ticket.reason}</Text>
            {review.action === 'approve' && localIssues(review.ticket.sql_text, review.ticket.rollback_sql).map((i, idx) => (
              <Alert key={idx} type={i.level} showIcon message={i.text} style={{ marginTop: 8 }} />
            ))}
            <SqlBlock title="变更语句" value={review.ticket.sql_text} />
            <SqlBlock title="回滚语句（执行后可由 DBA 直接执行）" value={review.ticket.rollback_sql} />
            <Input.TextArea
              rows={3}
              placeholder={review.action === 'reject' ? '驳回原因（必填）' : '审批意见（可选）'}
              value={comment}
              onChange={(e) => setComment(e.target.value)}
            />
          </>
        )}
      </Modal>

      {/* 回滚确认：回滚没有审批，点下去就执行，所以要多确认一次 */}
      <Modal
        title={`回滚工单 #${rollbackTarget?.id ?? ''}`}
        open={!!rollbackTarget}
        onCancel={() => setRollbackTarget(null)}
        onOk={doRollback}
        confirmLoading={busy}
        okText="确认回滚"
        okButtonProps={{ danger: true }}
        width={760}
      >
        {rollbackTarget && (
          <>
            {rollbackTarget.status === 'failed' && rollbackTarget.exec_unknown ? (
              <Alert
                type="warning"
                showIcon
                style={{ marginBottom: 12 }}
                message="这张工单的语句执行超时，没有拿到目标库的结果：改动可能已经生效，也可能没有。"
                description="请先到目标库核实。只有确认改动已经生效、并且确实需要撤回时才回滚——变更语句没生效的话，回滚语句可能改坏原有的数据。"
              />
            ) : null}
            <Alert
              type="warning"
              showIcon
              style={{ marginBottom: 12 }}
              message="回滚立即执行、不走审批，且每张工单只能回滚一次。请确认下面的回滚语句能撤销变更。"
            />
            <SqlBlock title="变更语句（已执行）" value={rollbackTarget.sql_text} />
            <SqlBlock title="即将执行的回滚语句" value={rollbackTarget.rollback_sql} />
          </>
        )}
      </Modal>
    </Card>
  )
}
