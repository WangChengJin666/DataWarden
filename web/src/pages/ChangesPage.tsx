import { useCallback, useEffect, useRef, useState } from 'react'
import { Alert, Button, Card, Collapse, Input, message, Modal, Popconfirm, Select, Space, Table, Tabs, Tag, Typography } from 'antd'
import type { ColumnsType } from 'antd/es/table'
import dayjs from 'dayjs'
import {
  approveChangeTicket,
  cancelChangeTicket,
  CHANGE_LIST_LIMIT,
  executeChangeTicket,
  getCurrentUser,
  listChangeTickets,
  listMyChangeTickets,
  recoverChangeItem,
  rejectChangeTicket,
  rollbackChangeTicket,
  skipItemRollback,
} from '@/api/client'
import type { ChangeTicket, ChangeTicketItem, ChangeTicketStatus } from '@/api/types'
import SubmitTab from './changes/SubmitTab'
import {
  canResume,
  canRollback,
  hasTrouble,
  isNoResponse,
  itemColumns,
  issueAlerts,
  localIssues,
  noResponseWarning,
  PAGE_SIZE,
  recoveredMessage,
  resumeFrom,
  rollbackText,
  rollbackTitle,
  showRunResult,
  SqlBlock,
  statusOptions,
  statusTag,
} from './changes/shared'

const { Text } = Typography

/** 已成功的语句数。 */
const executedCount = (t: ChangeTicket) => t.items.filter((i) => i.status === 'executed').length

/** 各子单影响行数合计（没执行的不算）。 */
const affectedSum = (t: ChangeTicket) => t.items.reduce((n, i) => n + (i.executed_at ? i.affected_rows : 0), 0)

export default function ChangesPage() {
  const me = getCurrentUser()
  const isDBA = ['dba', 'superadmin'].includes(me?.role ?? '')
  const [tab, setTab] = useState('submit')
  const [mine, setMine] = useState<ChangeTicket[]>([])
  const [all, setAll] = useState<ChangeTicket[]>([])
  const [allStatus, setAllStatus] = useState<string>('pending')
  const [loading, setLoading] = useState(false)

  // 列表一行一张父单，行里已带全部子单：详情直接用行数据，操作后由 load 刷新
  const [detail, setDetail] = useState<ChangeTicket | null>(null)
  const [review, setReview] = useState<{ ticket: ChangeTicket; action: 'approve' | 'reject' } | null>(null)
  const [comment, setComment] = useState('')
  const [rollbackTarget, setRollbackTarget] = useState<ChangeTicket | null>(null)
  // 「无需回滚」的确认弹窗：目标工单 + 目标子单 + 必填的核实说明
  const [skipTarget, setSkipTarget] = useState<{ ticket: ChangeTicket; item: ChangeTicketItem } | null>(null)
  const [skipNote, setSkipNote] = useState('')
  const [skipError, setSkipError] = useState('')
  const [busy, setBusy] = useState(false)

  // 列表请求的序号：切换筛选后先发的请求可能后到，过期响应直接丢弃
  const loadSeq = useRef(0)
  const load = useCallback(async () => {
    const seq = ++loadSeq.current
    setLoading(true)
    try {
      const [m, a] = await Promise.all([
        listMyChangeTickets(),
        isDBA ? listChangeTickets(allStatus) : Promise.resolve([] as ChangeTicket[]),
      ])
      if (seq !== loadSeq.current) return
      setMine(m)
      setAll(a)
      // 开着详情时用新数据替换：操作之后详情里的状态、执行明细与按钮不能还是打开时的快照。
      // 内容没变就保留原对象，避免表格白重渲染。
      setDetail((cur) => {
        if (!cur) return cur
        const row = a.find((t) => t.id === cur.id) ?? m.find((t) => t.id === cur.id)
        return !row || JSON.stringify(row) === JSON.stringify(cur) ? cur : row
      })
    } catch (e) {
      if (seq === loadSeq.current) message.error((e as Error).message)
    } finally {
      if (seq === loadSeq.current) setLoading(false)
    }
  }, [isDBA, allStatus])

  useEffect(() => {
    void load()
  }, [load])

  /** 执行类请求的公共收尾：成功弹结果表，失败区分「没响应」与「被拒绝」。 */
  const runAction = async (
    label: string,
    call: () => Promise<void>,
    opts: { closeOnError?: () => void; noResponseLabel?: string } = {},
  ) => {
    setBusy(true)
    try {
      await call()
    } catch (e) {
      if (isNoResponse(e)) {
        // 后端用的是独立 ctx，浏览器超时 / 断网时语句仍会继续执行。
        // 关掉弹窗：留着「确定」按钮会让人再点一次（对不幂等的回滚会改坏数据）
        opts.closeOnError?.()
        noResponseWarning(opts.noResponseLabel ?? label)
      } else {
        message.error((e as Error).message)
      }
      void load()
    } finally {
      setBusy(false)
    }
  }

  const doReview = async () => {
    if (!review) return
    if (review.action === 'reject' && !comment.trim()) return
    const { ticket, action } = review
    const count = Math.max(1, ticket.items.length)
    await runAction(
      action === 'approve' ? '通过并执行' : '驳回',
      async () => {
        if (action === 'reject') {
          await rejectChangeTicket(ticket.id, comment)
          message.success('已驳回')
        } else {
          // 通过即自动执行全部语句：请求会等到跑完为止，超时按「单条上限 × 条数」给
          const res = await approveChangeTicket(ticket.id, comment, count)
          showRunResult('审批通过并执行', res)
        }
        setReview(null)
        setComment('')
        void load()
      },
      { closeOnError: () => { setReview(null); setComment('') } },
    )
  }

  /** 执行（approved 首跑）与「继续执行」（failed / partial_failed 从断点续跑）是同一个接口。 */
  const doExecute = (t: ChangeTicket) =>
    runAction(t.status === 'approved' ? '执行' : '继续执行', async () => {
      const res = await executeChangeTicket(t.id, Math.max(1, t.items.length))
      showRunResult(t.status === 'approved' ? '执行' : '继续执行', res)
      void load()
    })

  const doRollback = async () => {
    if (!rollbackTarget) return
    const target = rollbackTarget
    await runAction(
      '回滚',
      async () => {
        const res = await rollbackChangeTicket(target.id, Math.max(1, target.items.length))
        showRunResult('回滚', res)
        setRollbackTarget(null)
        void load()
      },
      { closeOnError: () => setRollbackTarget(null) },
    )
  }

  /** 把一条停在「执行中」的语句放回待执行：仅用于「语句跑完了、结果没记上」且没人在执行的情况。 */
  const doRecover = async (t: ChangeTicket, it: ChangeTicketItem) => {
    setBusy(true)
    try {
      await recoverChangeItem(t.id, it.seq)
      recoveredMessage(t, it)
      void load()
    } catch (e) {
      message.error((e as Error).message)
      void load()
    } finally {
      setBusy(false)
    }
  }

  const doSkipRollback = async () => {
    if (!skipTarget) return
    setBusy(true)
    try {
      await skipItemRollback(skipTarget.ticket.id, skipTarget.item.seq, skipNote.trim())
      message.success(`工单 #${skipTarget.ticket.id} 第 ${skipTarget.item.seq} 条已标记为无需回滚`)
      setSkipTarget(null)
      setSkipNote('')
      setSkipError('')
      void load()
    } catch (e) {
      // 业务拒绝（400 长度超限 / 409 状态已变）：弹窗是唯一能说明「为什么」的地方，
      // 用 Alert 留在弹窗里，不要只闪一条 toast。
      setSkipError((e as Error).message)
      // 409（状态已被别人改过）时列表/详情还是旧快照，弹窗里留着错误的同时刷新底层数据。
      void load()
    } finally {
      setBusy(false)
    }
  }

  const columns = (mode: 'mine' | 'review'): ColumnsType<ChangeTicket> => [
    { title: 'ID', dataIndex: 'id', width: 60 },
    {
      title: '变更说明',
      // 列里只放一行：说明可能很长，完整内容在详情弹窗里
      dataIndex: 'description',
      width: 220,
      ellipsis: true,
    },
    { title: '数据源', dataIndex: 'datasource_name', width: 120 },
    { title: '目标库', dataIndex: 'database', width: 110, render: (v: string) => <Text code>{v}</Text> },
    { title: '申请人', dataIndex: 'username', width: 90 },
    {
      title: '语句',
      width: 72,
      // 多条语句是同一张工单：这里只告诉人「有几条」，内容在详情的执行明细里
      render: (_, r) => (r.items.length > 1 ? <Tag color="geekblue">{r.items.length} 条</Tag> : '—'),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 100,
      render: (v: ChangeTicketStatus, r) => statusTag(v, v === 'failed' && r.items.some((i) => i.exec_unknown)),
    },
    {
      title: '影响行数',
      width: 90,
      render: (_, r) => (r.items.some((i) => i.executed_at) ? affectedSum(r) : '—'),
    },
    {
      title: '提交时间',
      dataIndex: 'created_at',
      width: 140,
      render: (v: string) => dayjs(v).format('YYYY-MM-DD HH:mm'),
    },
    {
      title: '操作',
      width: 250,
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
          {mode === 'review' && r.status === 'pending' &&
            (r.username === me?.username ? (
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
            ))}
          {mode === 'review' && r.status === 'approved' && (
            <Button size="small" type="primary" loading={busy} onClick={() => void doExecute(r)}>
              执行
            </Button>
          )}
          {mode === 'review' && canResume(r) && (
            <Popconfirm
              title="从失败的那一条继续执行？"
              description={
                resumeFrom(r)?.status === 'failed'
                  ? `第 ${resumeFrom(r)?.seq} 条将再跑一遍（它可能已经生效过）；后面的语句按顺序执行。`
                  : `将从第 ${resumeFrom(r)?.seq} 条开始执行，已成功的不会重跑。`
              }
              onConfirm={() => void doExecute(r)}
            >
              <Button size="small" type="primary" loading={busy}>
                继续执行
              </Button>
            </Popconfirm>
          )}
          {mode === 'review' && canRollback(r) && (
            <Button
              size="small"
              danger
              loading={busy}
              onClick={() => setRollbackTarget(r)}
              // 回滚失败的是「重试」；其余是首次回滚——按钮文案要让人知道点的不是同一个东西
            >
              {r.status === 'rollback_failed' ? '重试回滚' : '回滚'}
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

      {tab === 'mine' && mine.length >= CHANGE_LIST_LIMIT && (
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 12 }}
          message={`只显示最近 ${CHANGE_LIST_LIMIT} 张工单，更早的没有列出。`}
        />
      )}
      {tab === 'mine' && (
        <Table
          rowKey="id"
          columns={columns('mine')}
          dataSource={mine}
          pagination={{ pageSize: PAGE_SIZE }}
          loading={loading}
          scroll={{ x: 1200 }}
        />
      )}

      {tab === 'review' && isDBA && (
        <>
          <Space style={{ marginBottom: 12 }}>
            <span>状态：</span>
            <Select
              value={allStatus}
              style={{ width: 160 }}
              onChange={(v) => setAllStatus(v)}
              options={statusOptions}
            />
          </Space>
          {all.length >= CHANGE_LIST_LIMIT && (
            <Alert
              type="info"
              showIcon
              style={{ marginBottom: 12 }}
              message={`这个筛选下只返回了最近 ${CHANGE_LIST_LIMIT} 张工单，更早的没有列出。`}
            />
          )}
          <Table
            rowKey="id"
            columns={columns('review')}
            dataSource={all}
            loading={loading}
            scroll={{ x: 1200 }}
            pagination={{ pageSize: PAGE_SIZE }}
          />
        </>
      )}

      {/* 详情：上半是工单本身，下半是「执行明细」 */}
      <Modal title={`工单 #${detail?.id ?? ''}`} open={!!detail} footer={null} width={1000} onCancel={() => setDetail(null)}>
        {detail && (
          <>
            <Text type="secondary">
              {detail.username} · {detail.datasource_name} / <Text code>{detail.database}</Text> ·{' '}
              {dayjs(detail.created_at).format('YYYY-MM-DD HH:mm')}
            </Text>
            <p style={{ margin: '8px 0', whiteSpace: 'pre-wrap' }}>
              <Text type="secondary">变更说明：</Text>
              {detail.description}
            </p>
            <SqlBlock title="变更语句（整段原文）" value={detail.sql_text} />
            {detail.review_comment ? <p>审批意见：{detail.review_comment}</p> : null}

            {isDBA && detail.status === 'executing' ? (
              <Alert
                style={{ marginTop: 8 }}
                type="warning"
                showIcon
                message="停在「执行中」：审批、继续执行、回滚、撤销都会被拒绝。"
                description="在下方「执行明细」里找到停在「执行中」的那一条。如果确认没有人在执行它（语句跑完了、结果没记上），对它点「重置为待执行」，再决定是否继续执行。"
              />
            ) : null}
            {detail.status === 'partial_failed' ? (
              <Alert
                style={{ marginTop: 8 }}
                type="warning"
                showIcon
                message="部分语句没有成功"
                description="前面的语句已经生效。修正后可在列表里点「继续执行」（从失败的那一条重跑，已成功的不会重跑），或者整单回滚。"
              />
            ) : null}
            {detail.items.some((i) => i.executed_at) && detail.status !== 'rolled_back' ? (
              <Alert
                style={{ marginTop: 8 }}
                type={detail.status === 'executed' ? 'success' : 'warning'}
                showIcon
                message={`执行：${executedCount(detail)} / ${detail.items.length} 条成功，合计影响 ${affectedSum(detail)} 行`}
              />
            ) : null}
            {detail.rollback_at && (
              <Alert
                style={{ marginTop: 8 }}
                type={detail.rollback_error ? 'error' : 'success'}
                showIcon
                message={`回滚${detail.rollback_error ? '失败' : '成功'}：合计影响 ${detail.rollback_affected_rows} 行`}
                description={detail.rollback_error ? <pre style={{ whiteSpace: 'pre-wrap', margin: 0 }}>{detail.rollback_error}</pre> : undefined}
              />
            )}

            {/* 全部成功时默认收起；有失败 / 结果未定 / 卡在执行中时默认展开。
                key 绑定工单 id：切换工单时重新按它的状态决定展开与否 */}
            <Collapse
              key={detail.id}
              style={{ marginTop: 16 }}
              defaultActiveKey={hasTrouble(detail) ? ['items'] : []}
              items={[
                {
                  key: 'items',
                  label: `执行明细（${detail.items.length} 条）`,
                  children: (
                    <Table
                      rowKey="id"
                      size="small"
                      pagination={false}
                      scroll={{ x: 1000 }}
                      columns={itemColumns({
                        isDBA,
                        busy,
                        onRecover: (it) => void doRecover(detail, it),
                        onSkip: (it) => { setSkipTarget({ ticket: detail, item: it }); setSkipNote(''); setSkipError('') },
                      })}
                      dataSource={detail.items}
                      // 需要人处理的行（执行中 / 失败 / 回滚失败）铺一层浅黄，和成功的行区分开
                      onRow={(r) => ({
                        style:
                          r.status === 'executing' || r.status === 'failed' || r.status === 'rollback_failed'
                            ? { background: '#fffbe6' }
                            : undefined,
                      })}
                    />
                  ),
                },
              ]}
            />
          </>
        )}
      </Modal>

      {/* 审批弹窗：整段原文 + 每条语句的自动回滚预览，确认后通过即执行 */}
      <Modal
        title={review?.action === 'approve' ? '通过并执行' : '驳回工单'}
        open={!!review}
        onCancel={() => setReview(null)}
        onOk={doReview}
        confirmLoading={busy}
        okText={review?.action === 'approve' ? '确认通过并执行' : '确认驳回'}
        okButtonProps={{ danger: review?.action === 'reject', disabled: review?.action === 'reject' && !comment.trim() }}
        width={860}
        maskClosable={false}
      >
        {review && (
          <>
            <Alert
              type={review.action === 'approve' ? 'warning' : 'info'}
              showIcon
              style={{ marginBottom: 12 }}
              message={
                review.action === 'approve'
                  ? `通过后会立即按顺序执行全部 ${review.ticket.items.length} 条语句，并等待执行结束（某一条失败则停止）。执行结果会记录在工单上。`
                  : '驳回必须填写原因，申请人会看到。'
              }
            />
            <Text type="secondary">
              {review.ticket.username} · {review.ticket.datasource_name} / <Text code>{review.ticket.database}</Text>
            </Text>
            <p style={{ margin: '8px 0', whiteSpace: 'pre-wrap' }}>
              <Text type="secondary">变更说明：</Text>
              {review.ticket.description}
            </p>
            <SqlBlock title="变更语句（整段原文）" value={review.ticket.sql_text} />
            {review.action === 'approve' &&
              review.ticket.items.map((it) => (
                <div key={it.id} style={{ marginBottom: 12 }}>
                  <Text strong>
                    第 {it.seq} 条 · 回滚语句{it.rollback_source === 'auto' ? '（平台按执行前的原值自动生成）' : ''}
                  </Text>
                  <pre style={{ whiteSpace: 'pre-wrap', margin: '4px 0', fontSize: 13 }}>{rollbackText(it)}</pre>
                  {issueAlerts(localIssues(it.sql_text))}
                </div>
              ))}
            <Input.TextArea
              rows={3}
              placeholder={review.action === 'reject' ? '驳回原因（必填）' : '审批意见（可选）'}
              value={comment}
              onChange={(e) => setComment(e.target.value)}
            />
          </>
        )}
      </Modal>

      {/* 无需回滚：不碰目标库，只改这一条子单的状态，用来解开「回滚语句不适用」卡住的整单回滚 */}
      <Modal
        title={`标记无需回滚 · 工单 #${skipTarget?.ticket.id ?? ''} · 第 ${skipTarget?.item.seq ?? ''} 条`}
        open={!!skipTarget}
        onCancel={() => {
          setSkipTarget(null)
          setSkipError('')
        }}
        onOk={doSkipRollback}
        confirmLoading={busy}
        okText="确认无需回滚"
        okButtonProps={{ disabled: !skipNote.trim() }}
        width={760}
      >
        {skipTarget && (
          <>
            <Alert
              type="warning"
              showIcon
              style={{ marginBottom: 12 }}
              message="这条语句的执行结果未定。只有在到目标库核实过、确认变更没有生效时才标记：它会记为「已回滚」，但不会执行回滚语句。"
            />
            <SqlBlock title="变更语句（可能没有生效）" value={skipTarget.item.sql_text} />
            <SqlBlock title="回滚语句（不会执行）" value={rollbackText(skipTarget.item)} />
            {skipTarget.item.rollback_error ? (
              <Alert
                type="error"
                style={{ marginBottom: 12 }}
                showIcon
                message="上次回滚失败"
                description={<pre style={{ whiteSpace: 'pre-wrap', margin: 0 }}>{skipTarget.item.rollback_error}</pre>}
              />
            ) : null}
            {skipError ? <Alert type="error" showIcon style={{ marginBottom: 12 }} message={skipError} /> : null}
            <Input.TextArea
              rows={3}
              maxLength={2000}
              showCount
              placeholder="核实说明（必填）：到目标库查了什么、为什么确认变更没有生效"
              value={skipNote}
              onChange={(e) => setSkipNote(e.target.value)}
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
        width={860}
        maskClosable={false}
      >
        {rollbackTarget && (
          <>
            {rollbackTarget.status === 'failed' ? (
              <Alert
                type="warning"
                showIcon
                style={{ marginBottom: 12 }}
                message="这张工单有语句执行超时、没有拿到目标库的结果：改动可能已经生效，也可能没有。"
                description="请先到目标库核实。只有确认改动已经生效、并且确实需要撤回时才回滚——变更语句没生效的话，回滚语句可能改坏原有的数据。"
              />
            ) : null}
            <Alert
              type="warning"
              showIcon
              style={{ marginBottom: 12 }}
              message="回滚立即执行、不走审批，且整张工单只能回滚一次。将从最后一条生效的开始逆序回滚；某一条失败则停止，回滚失败的可重试。"
            />
            {[...rollbackTarget.items].reverse().map((it) => (
              <div key={it.id} style={{ marginBottom: 12, opacity: it.status === 'rolled_back' || it.status === 'canceled' ? 0.5 : 1 }}>
                <Text strong>第 {it.seq} 条{it.status === 'rolled_back' ? '（已回滚，跳过）' : ''}</Text>
                <pre style={{ whiteSpace: 'pre-wrap', margin: '4px 0', fontSize: 13 }}>{it.sql_text}</pre>
                <Text type="secondary">{rollbackTitle(it)}</Text>
                <pre style={{ whiteSpace: 'pre-wrap', margin: '4px 0', fontSize: 13 }}>{rollbackText(it)}</pre>
              </div>
            ))}
          </>
        )}
      </Modal>
    </Card>
  )
}
