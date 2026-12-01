import { Alert, Button, Card, Popconfirm, Space, Table, Tag, Typography } from 'antd'
import type { ColumnsType } from 'antd/es/table'
import dayjs from 'dayjs'
import { CHANGE_LIST_LIMIT } from '@/api/client'
import type { ChangeTicket, ChangeTicketStatus } from '@/api/types'
import { affectedSum, useTickets } from './changes/useTickets'
import { ChangeActionModals, ChangeDetailModal } from './changes/ActionModals'
import { PAGE_SIZE, statusTag } from './changes/shared'

const { Text } = Typography

/**
 * 我的工单（/changes/mine）：只列当前账号提交的工单，可看详情、撤销未执行的。
 * 提交入口是 /changes/new，审批在 /changes/review（仅 DBA）。
 */
export default function ChangesPage() {
  const ops = useTickets()
  const { mine, loading, setDetail, doCancel } = ops

  const columns: ColumnsType<ChangeTicket> = [
    { title: 'ID', dataIndex: 'id', width: 60 },
    {
      title: '变更说明',
      // 列里只放一行：说明可能很长，完整内容在详情弹窗里
      dataIndex: 'description',
      width: 240,
      ellipsis: true,
    },
    { title: '数据源', dataIndex: 'datasource_name', width: 120 },
    { title: '目标库', dataIndex: 'database', width: 110, render: (v: string) => <Text code>{v}</Text> },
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
      width: 150,
      fixed: 'right',
      render: (_, r) => (
        <Space size={4} wrap>
          <Button size="small" onClick={() => setDetail(r)}>
            查看
          </Button>
          {(r.status === 'pending' || r.status === 'approved') && (
            <Popconfirm
              title="撤销这张工单？"
              description={r.status === 'approved' ? '已通过但尚未执行，撤销后不再执行。' : undefined}
              onConfirm={() => void doCancel(r)}
            >
              <Button size="small">撤销</Button>
            </Popconfirm>
          )}
        </Space>
      ),
    },
  ]

  return (
    <Card title="我的工单">
      {mine.length >= CHANGE_LIST_LIMIT && (
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 12 }}
          message={`只显示最近 ${CHANGE_LIST_LIMIT} 张工单，更早的没有列出。`}
        />
      )}
      <Table
        rowKey="id"
        columns={columns}
        dataSource={mine}
        pagination={{ pageSize: PAGE_SIZE }}
        loading={loading}
        scroll={{ x: 1100 }}
      />
      <ChangeDetailModal ops={ops} />
      <ChangeActionModals ops={ops} />
    </Card>
  )
}
