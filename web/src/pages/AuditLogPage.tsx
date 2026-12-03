import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  Button,
  Card,
  DatePicker,
  Descriptions,
  Empty,
  Input,
  message,
  Select,
  Space,
  Table,
  Tag,
  Tooltip,
  Typography,
} from 'antd'
import type { ColumnsType } from 'antd/es/table'
import { ReloadOutlined, SearchOutlined } from '@ant-design/icons'
import dayjs, { type Dayjs } from 'dayjs'
import { listAuditActions, listAuditLogs } from '@/api/client'
import type { AuditLogEntry } from '@/api/types'

const { Text, Paragraph } = Typography
const { RangePicker } = DatePicker

const PAGE_SIZE = 50

/**
 * 审计动作 → 中文说明 + 标签色。
 *
 * 只翻译「页面主要看得到的那批」。查不到的 action 原样显示并按前缀
 * 归一个中性色，而不是写成「未知动作」：真实存在的动作名比一句
 * 猜出来的中文更有用（能拿去对照代码），而「未知」会让人以为是数据坏了。
 *
 * 这张表是**展示**用的，不是枚举白名单：后端新增动作时这里不登记
 * 也能正常显示，只是少了中文说明。不要为了「显示好看」把它做成
 * 白名单过滤，那会让新动作的记录在页面上凭空消失。
 */
const actionMeta: Record<string, { label: string; color: string }> = {
  'query.execute': { label: '执行查询', color: 'blue' },
  'query.export': { label: '导出查询结果', color: 'geekblue' },
  'query.denied': { label: '查询被拒', color: 'red' },
  'query.failed': { label: '查询失败', color: 'volcano' },
  'export.sql': { label: '导出 SQL 结果', color: 'geekblue' },
  'export.mongo': { label: '导出 Mongo 结果', color: 'geekblue' },
  'export.redis': { label: '导出 Redis 结果', color: 'geekblue' },
  'mongo.execute': { label: '执行 Mongo 查询', color: 'blue' },
  'mongo.denied': { label: 'Mongo 查询被拒', color: 'red' },
  'mongo.failed': { label: 'Mongo 查询失败', color: 'volcano' },
  'redis.execute': { label: '执行 Redis 查询', color: 'blue' },
  'redis.denied': { label: 'Redis 查询被拒', color: 'red' },
  'redis.failed': { label: 'Redis 查询失败', color: 'volcano' },
  'redis.change_preview': { label: '读取工单界面值', color: 'cyan' },
  'redis.change_preview_denied': { label: '读取工单界面值被拒', color: 'red' },
  'grant.submit': { label: '提交授权申请', color: 'gold' },
  'grant.approve': { label: '审批通过授权', color: 'green' },
  'grant.reject': { label: '驳回授权申请', color: 'orange' },
  'grant.cancel': { label: '撤回授权申请', color: 'default' },
  'grant.revoke': { label: '收回授权', color: 'red' },
  'grant.set_export': { label: '调整导出权限', color: 'orange' },
  'change.submit': { label: '提交变更工单', color: 'gold' },
  'change.approve': { label: '审批通过工单', color: 'green' },
  'change.approve_deferred': { label: '审批通过（执行中）', color: 'green' },
  'change.reject': { label: '驳回工单', color: 'orange' },
  'change.cancel': { label: '取消工单', color: 'default' },
  'change.execute': { label: '执行变更', color: 'purple' },
  'change.executed': { label: '变更完成', color: 'green' },
  'change.failed': { label: '变更失败', color: 'red' },
  'change.partial_failed': { label: '变更部分失败', color: 'volcano' },
  'change.rollback': { label: '回滚变更', color: 'magenta' },
  'change.rolled_back': { label: '回滚完成', color: 'green' },
  'change.rollback_failed': { label: '回滚失败', color: 'red' },
  'change.recover': { label: '补执行子单', color: 'orange' },
  'change.skip_rollback': { label: '确认无需回滚', color: 'cyan' },
  'datasource.create': { label: '新增数据源', color: 'geekblue' },
  'datasource.update': { label: '修改数据源', color: 'gold' },
  'datasource.delete': { label: '删除数据源', color: 'red' },
  'datasource.test': { label: '测试数据源连接', color: 'cyan' },
  'datasource.databases': { label: '拉取库列表', color: 'default' },
  'user.create': { label: '新增用户', color: 'geekblue' },
  'user.update': { label: '修改用户', color: 'gold' },
  'user.delete': { label: '删除用户', color: 'red' },
  'user.status': { label: '启用/停用用户', color: 'orange' },
  'user.reset_password': { label: '重置用户密码', color: 'volcano' },
  'user.change_password': { label: '修改自己的密码', color: 'default' },
  'group.create': { label: '新增用户组', color: 'geekblue' },
  'group.update': { label: '修改用户组', color: 'gold' },
  'group.delete': { label: '删除用户组', color: 'red' },
  'notify.config': { label: '修改通知配置', color: 'purple' },
  'notify.test': { label: '发送测试通知', color: 'default' },
  'notify.send': { label: '发送通知', color: 'default' },
}

function actionTag(action: string) {
  const m = actionMeta[action]
  return <Tag color={m?.color ?? 'default'}>{m?.label ?? action}</Tag>
}

/**
 * 把 detail 渲染成可读文本。
 *
 * 用两列省略的 `<pre>` 而不是 JSON 树控件：审计排查时人通常是
 * 「扫一眼这里有没有我要的那个 key」，展开树要点很多下才能看全。
 * 保留换行与等宽字体，长值靠 tooltip 看全文。
 */
function detailText(detail: unknown): string {
  if (detail == null) return ''
  try {
    return JSON.stringify(detail, null, 2)
  } catch {
    return String(detail)
  }
}

/**
 * 审计日志（/audit-logs，仅超级管理员）。
 *
 * 为什么要单独一页：审计一直在写（querysvc / handler 都调 auditEvent），
 * 但在此之前平台没有任何读取入口——只有能连元数据库的人看得到，
 * 于是「审计」对日常使用而言等于不存在。这一页补的是「谁在什么时候
 * 动了什么」，属于事后追查的最后一环。
 *
 * 三条设计约束：
 *
 * 1. **只读**。没有删除、没有编辑、没有「清理历史」。表上有
 *    BEFORE UPDATE OR DELETE 触发器，页面也不给它留任何按钮。
 * 2. **条件全部可选，默认只看最新**。进页面不做任何筛选就能看到
 *    最近 50 条，这是绝大多数场景（「刚才谁动了这个库」）。
 * 3. **分页靠服务端**。审计量会一直增长，前端拿到全量再切页
 *    迟早会把浏览器拖死，也让「今天到底有多少条」无从展示。
 */
export default function AuditLogPage() {
  const [items, setItems] = useState<AuditLogEntry[]>([])
  const [total, setTotal] = useState(0)
  const [page, setPage] = useState(1)
  const [loading, setLoading] = useState(false)
  const [actions, setActions] = useState<string[]>([])

  // 表单里「正在编辑」的条件与「已提交」的条件分开：
  // 输入框里打字时不该每敲一个字就发一次请求，也不该让列表在
  // 打字过程中反复闪动。点「查询」才把 draft 提交成 applied。
  const [draft, setDraft] = useState<{
    action?: string
    actor?: string
    object?: string
    keyword?: string
    range: [Dayjs, Dayjs] | null
  }>({ range: null })
  const [applied, setApplied] = useState<typeof draft>({ range: null })

  const load = useCallback(
    async (f: typeof draft, p: number) => {
      setLoading(true)
      try {
        // 时间区间按**整天**解释：用户选 12-01 ~ 12-03 时期望包含 12-03 全天，
        // 所以结束日用次日零点作右开边界（后端 until 是不含端点的）。
        const since = f.range ? f.range[0].startOf('day').toISOString() : undefined
        const until = f.range ? f.range[1].add(1, 'day').startOf('day').toISOString() : undefined
        const res = await listAuditLogs({
          action: f.action || undefined,
          actor: f.actor?.trim() || undefined,
          object: f.object?.trim() || undefined,
          keyword: f.keyword?.trim() || undefined,
          since,
          until,
          limit: PAGE_SIZE,
          offset: (p - 1) * PAGE_SIZE,
        })
        setItems(res.items)
        setTotal(res.total)
      } catch (e) {
        message.error((e as Error).message)
      } finally {
        setLoading(false)
      }
    },
    [],
  )

  useEffect(() => {
    void load({ range: null }, 1)
    // 动作清单取一次即可：它的变化只来自「后端新增了动作」，
    // 跟着翻页重拉没有意义，失败也不该挡住列表。
    listAuditActions()
      .then(setActions)
      .catch(() => undefined)
  }, [load])

  const search = () => {
    setApplied(draft)
    setPage(1)
    void load(draft, 1)
  }

  const reset = () => {
    const empty = { range: null }
    setDraft(empty)
    setApplied(empty)
    setPage(1)
    void load(empty, 1)
  }

  const columns: ColumnsType<AuditLogEntry> = useMemo(
    () => [
      { title: 'ID', dataIndex: 'id', width: 80, fixed: 'left' },
      {
        title: '时间',
        dataIndex: 'created_at',
        width: 170,
        render: (v: string) => (
          <Tooltip title={dayjs(v).format('YYYY-MM-DD HH:mm:ss.SSS')}>
            {dayjs(v).format('MM-DD HH:mm:ss')}
          </Tooltip>
        ),
      },
      {
        title: '操作人',
        dataIndex: 'actor_name',
        width: 140,
        render: (v: string, r: AuditLogEntry) =>
          v ? (
            <Space size={4}>
              <Text>{v}</Text>
              <Text type="secondary" style={{ fontSize: 12 }}>
                #{r.actor_id}
              </Text>
            </Space>
          ) : (
            <Text type="secondary">系统 / 匿名</Text>
          ),
      },
      {
        title: '动作',
        dataIndex: 'action',
        width: 180,
        render: (v: string) => (
          <Tooltip title={v}>
            {actionTag(v)}
          </Tooltip>
        ),
      },
      {
        title: '对象',
        dataIndex: 'object',
        width: 150,
        render: (v: string) => (v ? <Text code>{v}</Text> : <Text type="secondary">—</Text>),
      },
      {
        title: '详情',
        dataIndex: 'detail',
        render: (v: unknown) => {
          const text = detailText(v)
          if (!text) return <Text type="secondary">—</Text>
          return (
            <Paragraph
              style={{ margin: 0, maxWidth: 520, fontSize: 12 }}
              ellipsis={{ rows: 2, expandable: true, symbol: '展开' }}
            >
              <pre style={{ margin: 0, whiteSpace: 'pre-wrap', wordBreak: 'break-all' }}>{text}</pre>
            </Paragraph>
          )
        },
      },
      {
        title: 'IP',
        dataIndex: 'ip',
        width: 130,
        render: (v: string) => v || <Text type="secondary">—</Text>,
      },
    ],
    [],
  )

  return (
    <Card
      title="审计日志"
      extra={
        <Space>
          <Text type="secondary">仅超级管理员可查看</Text>
          <Button icon={<ReloadOutlined />} onClick={() => void load(applied, page)}>
            刷新
          </Button>
        </Space>
      }
    >
      {/* 筛选区：全部可选。回车即查询，避免每次都要挪鼠标点按钮。 */}
      <Space wrap style={{ marginBottom: 16 }}>
        <RangePicker
          value={draft.range}
          onChange={(v) => setDraft((d) => ({ ...d, range: v as [Dayjs, Dayjs] | null }))}
          placeholder={['开始日期', '结束日期']}
        />
        <Select
          allowClear
          showSearch
          placeholder="动作"
          style={{ width: 200 }}
          value={draft.action}
          onChange={(v) => setDraft((d) => ({ ...d, action: v }))}
          options={actions.map((a) => ({
            value: a,
            label: actionMeta[a] ? `${actionMeta[a].label}（${a}）` : a,
          }))}
        />
        <Input
          placeholder="操作人（用户名或 ID）"
          style={{ width: 200 }}
          value={draft.actor}
          onChange={(e) => setDraft((d) => ({ ...d, actor: e.target.value }))}
          onPressEnter={search}
        />
        <Input
          placeholder="对象前缀，如 datasource:"
          style={{ width: 200 }}
          value={draft.object}
          onChange={(e) => setDraft((d) => ({ ...d, object: e.target.value }))}
          onPressEnter={search}
        />
        <Input
          placeholder="关键字（详情 / 对象）"
          style={{ width: 200 }}
          value={draft.keyword}
          onChange={(e) => setDraft((d) => ({ ...d, keyword: e.target.value }))}
          onPressEnter={search}
        />
        <Button type="primary" icon={<SearchOutlined />} loading={loading} onClick={search}>
          查询
        </Button>
        <Button onClick={reset}>重置</Button>
      </Space>

      <Table<AuditLogEntry>
        rowKey="id"
        size="small"
        loading={loading}
        columns={columns}
        dataSource={items}
        scroll={{ x: 1100 }}
        locale={{
          emptyText: (
            <Empty
              description={
                applied.action || applied.actor || applied.object || applied.keyword || applied.range
                  ? '没有符合条件的记录'
                  : '还没有审计记录'
              }
            />
          ),
        }}
        expandable={{
          // 展开行显示 IP / UA 与完整 detail：这两项在列里挤成一团没法读，
          // 但排查「是不是同一台机器」「是不是脚本调用」时又必须能看全。
          expandedRowRender: (r) => (
            <Descriptions size="small" column={1} bordered>
              <Descriptions.Item label="IP">{r.ip || '—'}</Descriptions.Item>
              <Descriptions.Item label="User-Agent">
                <Text style={{ wordBreak: 'break-all' }}>{r.user_agent || '—'}</Text>
              </Descriptions.Item>
              <Descriptions.Item label="详情">
                <pre style={{ margin: 0, whiteSpace: 'pre-wrap', wordBreak: 'break-all' }}>
                  {detailText(r.detail) || '—'}
                </pre>
              </Descriptions.Item>
            </Descriptions>
          ),
        }}
        pagination={{
          current: page,
          pageSize: PAGE_SIZE,
          total,
          showSizeChanger: false,
          // 显示总数有实际用途：它回答「这一批操作到底有多少条」，
          // 是判断「是否有人在刷接口」的第一步。
          showTotal: (t) => `共 ${t} 条`,
          onChange: (p) => {
            setPage(p)
            void load(applied, p)
          },
        }}
      />
    </Card>
  )
}
