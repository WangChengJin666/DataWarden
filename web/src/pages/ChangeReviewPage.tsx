import { Alert, Button, Card, Popconfirm, Select, Space, Table, Tag, Typography } from 'antd'
import type { ColumnsType } from 'antd/es/table'
import dayjs from 'dayjs'
import { CHANGE_LIST_LIMIT } from '@/api/client'
import type { ChangeTicket, ChangeTicketStatus } from '@/api/types'
import { affectedSum, useTickets } from './changes/useTickets'
import { ChangeActionModals, ChangeDetailModal } from './changes/ActionModals'
import { canResume, canRollback, PAGE_SIZE, resumeFrom, statusOptions, statusTag } from './changes/shared'

const { Text } = Typography

/**
 * 工单审批（/changes/review）：DBA / 超管看全部工单，按状态筛选后审批、执行、回滚。
 *
 * 与原「数据变更」页里的第二个 tab 完全一致，只是拆成独立路由，
 * 菜单上不再挤在一个页面的 tab 里。页面本身不做角色校验，
 * 权限由 App.tsx 的 RequireDBA 与后端接口双重保证。
 */
export default function ChangeReviewPage() {
  const ops = useTickets({ withAll: true })
  const { me, all, allStatus, setAllStatus, loading, setDetail, setReview, setComment, setRollbackTarget, doExecute, busy } =
    ops

  const columns: ColumnsType<ChangeTicket> = [
    { title: 'ID', dataIndex: 'id', width: 60 },
    { title: '变更说明', dataIndex: 'description', width: 240, ellipsis: true },
    { title: '数据源', dataIndex: 'datasource_name', width: 120 },
    { title: '目标库', dataIndex: 'database', width: 110, render: (v: string) => <Text code>{v}</Text> },
    { title: '申请人', dataIndex: 'username', width: 90 },
    {
      title: '语句',
      width: 72,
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
          {r.status === 'pending' &&
            (r.username === me?.username ? (
              <Text type="warning">不能审批自己的工单</Text>
            ) : (
              <>
                <Button
                  size="small"
                  type="primary"
                  onClick={() => {
                    setReview({ ticket: r, action: 'approve' })
                    setComment('')
                  }}
                >
                  通过并执行
                </Button>
                <Button
                  size="small"
                  danger
                  onClick={() => {
                    setReview({ ticket: r, action: 'reject' })
                    setComment('')
                  }}
                >
                  驳回
                </Button>
              </>
            ))}
          {r.status === 'approved' && (
            <Button size="small" type="primary" loading={busy} onClick={() => void doExecute(r)}>
              执行
            </Button>
          )}
          {canResume(r) && (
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
          {canRollback(r) && (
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
    <Card title="工单审批">
      <Space style={{ marginBottom: 12 }}>
        <span>状态：</span>
        <Select value={allStatus} style={{ width: 160 }} onChange={(v) => setAllStatus(v)} options={statusOptions} />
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
        columns={columns}
        dataSource={all}
        loading={loading}
        scroll={{ x: 1200 }}
        pagination={{ pageSize: PAGE_SIZE }}
      />
      <ChangeDetailModal ops={ops} />
      <ChangeActionModals ops={ops} />
    </Card>
  )
}
