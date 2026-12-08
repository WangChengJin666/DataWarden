import { useEffect, useState } from 'react'
import { Alert, Button, Card, Popconfirm, Space, Table, Tag, Typography } from 'antd'
import type { ColumnsType } from 'antd/es/table'
import dayjs from 'dayjs'
import { CHANGE_LIST_LIMIT, getCurrentUser, isPrivilegedRole, listDatasourceEnvs } from '@/api/client'
import type { ChangeTicket, ChangeTicketStatus } from '@/api/types'
import { affectedSum, useTickets } from './changes/useTickets'
import { ChangeActionModals, ChangeDetailModal } from './changes/ActionModals'
import { canPromote, envTag, PAGE_SIZE, statusTag } from './changes/shared'

const { Text } = Typography

/**
 * 我的工单（/changes/mine）：只列当前账号提交的工单，可看详情、撤销未执行的。
 * 提交入口是 /changes/new，审批在 /changes/review（仅 DBA）。
 */
export default function ChangesPage() {
  const ops = useTickets()
  const { mine, loading, setDetail, doCancel, setPromoteTarget, setPromoteError } = ops

  // 环境清单只用来给标签配色（按 sort 位置决定颜色深浅）。
  //
  // 只有 DBA 会去拿：这条接口对开发者是 403，而这一页开发者最常来。
  // 拿不到时一律显示中性色标签——环境**名**随工单一起返回，配色丢了不影响
  // 「这张单在哪个环境执行」这件事本身。
  const [envs, setEnvs] = useState<{ name: string; sort: number }[]>([])
  useEffect(() => {
    if (!isPrivilegedRole(getCurrentUser()?.role)) return
    void listDatasourceEnvs()
      .then((items) => setEnvs(items.map((e) => ({ name: e.name, sort: e.sort }))))
      .catch(() => setEnvs([]))
  }, [])

  const columns: ColumnsType<ChangeTicket> = [
    { title: 'ID', dataIndex: 'id', width: 60 },
    {
      title: '变更说明',
      // 列里只放一行：说明可能很长，完整内容在详情弹窗里
      dataIndex: 'description',
      width: 240,
      render: (v: string, r) => (
        <Space direction="vertical" size={2} style={{ display: 'flex' }}>
          <Typography.Text ellipsis={{ tooltip: v }}>{v}</Typography.Text>
          {/* 流转来的单子必须一眼能看出来源：审批人看到的 SQL 是从别处搬来的，
              而它在本环境的执行结果、回滚语句都是重新生成的 */}
          {r.promoted_from_ticket_id ? (
            <Tag color="geekblue">↑ 来自 #{r.promoted_from_ticket_id}</Tag>
          ) : null}
        </Space>
      ),
    },
    { title: '数据源', dataIndex: 'datasource_name', width: 120 },
    {
      title: '环境',
      dataIndex: 'env_name',
      width: 100,
      render: (v: string) => envTag(v, envs) ?? <Text type="secondary">—</Text>,
    },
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
      render: (v: ChangeTicketStatus, r) =>
        statusTag(v, v === 'failed' && r.items.some((i) => i.exec_unknown), r.scheduled_at, r.scheduled_fired_at),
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
      width: 220,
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
          {canPromote(r) && (
            <Button
              size="small"
              onClick={() => {
                setPromoteError('')
                setPromoteTarget(r)
              }}
            >
              流转到其他数据源
            </Button>
          )}
          {r.promoted_to_ticket_id && (
            <Button size="small" type="link" disabled>
              已流转到 #{r.promoted_to_ticket_id}
            </Button>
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
        // 加了「环境」列与「流转」按钮，横向宽度跟上
        scroll={{ x: 1400 }}
      />
      <ChangeDetailModal ops={ops} />
      <ChangeActionModals ops={ops} />
    </Card>
  )
}
