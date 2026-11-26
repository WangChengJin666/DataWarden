import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  Alert,
  AutoComplete,
  Button,
  Card,
  Form,
  Input,
  message,
  Modal,
  Select,
  Space,
  Table,
  Tabs,
  Tag,
  Typography,
} from 'antd'
import type { ColumnsType } from 'antd/es/table'
import { EditorView } from '@codemirror/view'
import { sql } from '@codemirror/lang-sql'
import CodeMirror from '@uiw/react-codemirror'
import dayjs from 'dayjs'
import {
  approveChangeTicket,
  cancelChangeTicket,
  createChangeTicket,
  executeChangeTicket,
  getCurrentUser,
  listChangeTickets,
  listDatabases,
  listMyChangeTickets,
  listMyDatasources,
  rejectChangeTicket,
  rollbackChangeTicket,
} from '@/api/client'
import type {
  ChangeTicket,
  ChangeTicketStatus,
  DatasourceBrief,
  DatasourceType,
} from '@/api/types'
import { countStatements, isUnconditionalWrite, startsWithKeyword } from '@/sql/parse'

const { Text } = Typography

// 变更工单只支持 SQL 类数据源；Redis / MongoDB 在后端也会被拒，这里直接不列。
const CHANGE_SUPPORTED: DatasourceType[] = ['mysql', 'postgresql']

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

// 后端禁止的语句：它们的回滚语句恢复不了数据。
const DENIED_KEYWORDS = ['DROP TABLE', 'DROP DATABASE', 'DROP SCHEMA', 'TRUNCATE']

/** 提交前的本地校验，返回给用户看的问题列表；为空表示可以提交。 */
function localIssues(sqlText: string, rollbackSql: string): { level: 'warning' | 'error'; text: string }[] {
  const issues: { level: 'warning' | 'error'; text: string }[] = []
  const n = countStatements(sqlText)
  if (n > 1) {
    issues.push({ level: 'error', text: `变更语句当前包含 ${n} 条，一张工单只能提交一条，请拆成多张工单。` })
  }
  const m = countStatements(rollbackSql)
  if (m > 1) {
    issues.push({ level: 'error', text: `回滚语句当前包含 ${m} 条，只能填写一条。` })
  }
  const denied = DENIED_KEYWORDS.find((kw) => startsWithKeyword(sqlText, kw))
  if (denied) {
    issues.push({ level: 'error', text: `工单不允许执行 ${denied}：这类语句的回滚语句无法恢复数据。` })
  }
  if (startsWithKeyword(rollbackSql, 'DROP DATABASE') || startsWithKeyword(rollbackSql, 'DROP SCHEMA')) {
    issues.push({ level: 'error', text: '回滚语句不允许 DROP DATABASE / DROP SCHEMA。' })
  }
  if (isUnconditionalWrite(sqlText)) {
    issues.push({
      level: 'warning',
      text: '这条 UPDATE / DELETE 没有 WHERE 条件，会作用于整张表。确认这确实是想要的结果再提交。',
    })
  }
  return issues
}

function SqlBlock({ title, value }: { title: string; value: string }) {
  return (
    <div style={{ marginBottom: 12 }}>
      <Text strong>{title}</Text>
      <pre
        style={{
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
        }}
      >
        {value}
      </pre>
    </div>
  )
}

interface SubmitProps {
  onSubmitted: () => void
}

/** 提交工单表单。 */
function SubmitTab({ onSubmitted }: SubmitProps) {
  const [form] = Form.useForm()
  const [datasources, setDatasources] = useState<DatasourceBrief[]>([])
  const [dbOptions, setDbOptions] = useState<string[]>([])
  const [submitting, setSubmitting] = useState(false)

  const sqlText = Form.useWatch('sql_text', form) ?? ''
  const rollbackSql = Form.useWatch('rollback_sql', form) ?? ''
  const issues = useMemo(() => localIssues(sqlText ?? '', rollbackSql ?? ''), [sqlText, rollbackSql])
  const hasError = issues.some((i) => i.level === 'error')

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

  const submit = async () => {
    const values = await form.validateFields()
    setSubmitting(true)
    try {
      await createChangeTicket({
        datasource_id: values.datasource_id,
        database: values.database.trim(),
        title: values.title.trim(),
        reason: values.reason.trim(),
        sql_text: values.sql_text.trim(),
        rollback_sql: values.rollback_sql.trim(),
      })
      message.success('工单已提交，等待 DBA 审批')
      form.resetFields()
      setDbOptions([])
      onSubmitted()
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setSubmitting(false)
    }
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
        label="变更语句（只能一条）"
        name="sql_text"
        rules={[{ required: true, whitespace: true, message: '请填写变更语句' }]}
      >
        <CodeMirror height="200px" theme="light" extensions={editorExtensions} basicSetup={{ lineNumbers: true }} />
      </Form.Item>
      <Form.Item
        label="回滚语句（只能一条，审批时与变更语句一并审）"
        name="rollback_sql"
        rules={[{ required: true, whitespace: true, message: '必须填写回滚语句' }]}
        extra="工单执行成功后 DBA 可以直接执行这段语句把数据改回去，请确保它能撤销上面的变更。"
      >
        <CodeMirror height="120px" theme="light" extensions={editorExtensions} basicSetup={{ lineNumbers: true }} />
      </Form.Item>

      {issues.map((i, idx) => (
        <Alert
          key={idx}
          type={i.level}
          showIcon
          message={i.text}
          style={{ marginBottom: 8, maxWidth: 960 }}
        />
      ))}

      <Button type="primary" onClick={submit} loading={submitting} disabled={hasError}>
        提交工单
      </Button>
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
  const [loading, setLoading] = useState(false)

  const [detail, setDetail] = useState<ChangeTicket | null>(null)
  const [review, setReview] = useState<{ ticket: ChangeTicket; action: 'approve' | 'reject' } | null>(null)
  const [comment, setComment] = useState('')
  const [rollbackTarget, setRollbackTarget] = useState<ChangeTicket | null>(null)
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

  const showResult = (label: string, affected: number, error?: string) => {
    if (error) {
      Modal.error({ title: `${label}失败`, width: 720, content: <pre style={{ whiteSpace: 'pre-wrap' }}>{error}</pre> })
    } else {
      message.success(`${label}成功，影响 ${affected} 行`)
    }
      }

  const doReview = async () => {
    if (!review) return
    if (review.action === 'reject' && !comment.trim()) return
    setBusy(true)
    try {
      if (review.action === 'approve') {
        // 通过即自动执行：请求会等到语句跑完，大表 DDL 可能要几分钟
        const res = await approveChangeTicket(review.ticket.id, comment)
        if (res.error) {
          showResult('执行', res.affected_rows, res.error)
        } else {
          showResult('审批通过并执行', res.affected_rows)
        }
      } else {
        await rejectChangeTicket(review.ticket.id, comment)
        message.success('已驳回')
      }
      setReview(null)
      setComment('')
      void load()
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const doExecute = async (t: ChangeTicket) => {
    setBusy(true)
    try {
      const res = await executeChangeTicket(t.id)
      showResult('执行', res.affected_rows, res.error)
      void load()
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const doRollback = async () => {
    if (!rollbackTarget) return
    setBusy(true)
    try {
      const res = await rollbackChangeTicket(rollbackTarget.id)
      showResult('回滚', res.affected_rows, res.error)
      setRollbackTarget(null)
      void load()
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const columns = (mode: 'mine' | 'review'): ColumnsType<ChangeTicket> => [
    { title: 'ID', dataIndex: 'id', width: 60 },
    { title: '标题', dataIndex: 'title', width: 180, ellipsis: true },
    { title: '数据源', dataIndex: 'datasource_name', width: 120 },
    { title: '目标库', dataIndex: 'database', width: 110, render: (v: string) => <Text code>{v}</Text> },
    { title: '申请人', dataIndex: 'username', width: 90 },
    {
      title: '状态',
      dataIndex: 'status',
      width: 100,
      render: (v: ChangeTicketStatus) => <Tag color={statusMeta[v].color}>{statusMeta[v].label}</Tag>,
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
          {mode === 'mine' && r.status === 'pending' && (
            <Button
              size="small"
              onClick={async () => {
                await cancelChangeTicket(r.id).catch((e) => message.error((e as Error).message))
                void load()
              }}
            >
              撤销
            </Button>
          )}
          {mode === 'review' && r.status === 'pending' && (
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
          {mode === 'review' && r.status === 'approved' && (
            <Button size="small" type="primary" loading={busy} onClick={() => void doExecute(r)}>
              执行
            </Button>
          )}
          {mode === 'review' && r.status === 'executed' && (
            <Button size="small" danger loading={busy} onClick={() => setRollbackTarget(r)}>
              回滚
            </Button>
          )}
        </Space>
      ),
    },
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
          loading={loading}
          scroll={{ x: 1150 }}
          pagination={{ pageSize: 20 }}
        />
      )}

      {tab === 'review' && isDBA && (
        <>
          <Space style={{ marginBottom: 12 }}>
            <span>状态：</span>
            <Select
              value={allStatus}
              style={{ width: 160 }}
              onChange={setAllStatus}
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
            scroll={{ x: 1150 }}
            pagination={{ pageSize: 20 }}
          />
        </>
      )}

      {/* 详情：两段 SQL + 执行 / 回滚结果 */}
      <Modal title={`工单 #${detail?.id ?? ''}`} open={!!detail} footer={null} width={760} onCancel={() => setDetail(null)}>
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
                type={detail.exec_error ? 'error' : 'success'}
                showIcon
                message={`执行${detail.exec_error ? '失败' : '成功'}：影响 ${detail.affected_rows} 行，耗时 ${detail.exec_elapsed_ms} ms`}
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
