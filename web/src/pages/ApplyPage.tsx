import { useEffect, useState } from 'react'
import {
  Alert,
  Button,
  Card,
  Checkbox,
  Form,
  Input,
  InputNumber,
  message,
  Modal,
  Space,
  Table,
  Tag,
  Tooltip,
  Typography,
} from 'antd'
import type { ColumnsType } from 'antd/es/table'
import dayjs from 'dayjs'
import {
  cancelRequest,
  createGrantRequest,
  getCurrentUser,
  isPrivilegedRole,
  listApplyable,
  listMyRequests,
} from '@/api/client'
import type {
  ApplyableDatasource,
  Datasource,
  GrantRequest,
  GrantRequestStatus,
} from '@/api/types'
import { reportError } from '@/api/reportError'
import { applyButtonProps, applyButtonState } from './applyButtonState'

const { Text } = Typography

const statusMeta: Record<GrantRequestStatus, { color: string; label: string }> = {
  pending: { color: 'processing', label: '待审批' },
  approved: { color: 'success', label: '已通过' },
  rejected: { color: 'error', label: '已驳回' },
  canceled: { color: 'default', label: '已撤销' },
}

export default function ApplyPage() {
  const [applyable, setApplyable] = useState<ApplyableDatasource[]>([])
  const [mine, setMine] = useState<GrantRequest[]>([])
  const [loading, setLoading] = useState(false)
  const [modalOpen, setModalOpen] = useState(false)
  const [selected, setSelected] = useState<Datasource | null>(null)
  const [form] = Form.useForm()

  // 管理角色本页无意义（他们本就免授权，提交会被后端 409 拒绝）。
  // App.tsx 的 RequireDeveloper 与菜单已经在前面挡过，这里兜底是为了
  // 「改浏览器 localStorage 里的角色」或将来有人复用这个组件时不至于
  // 打出一串注定失败的请求。
  const isPrivileged = isPrivilegedRole(getCurrentUser()?.role)

  const load = async () => {
    setLoading(true)
    try {
      const [a, m] = await Promise.all([listApplyable(), listMyRequests()])
      setApplyable(a)
      setMine(m)
    } catch (e) {
      reportError(e)
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    if (!isPrivileged) void load()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isPrivileged])

  const openApply = (ds: Datasource) => {
    setSelected(ds)
    form.resetFields()
    form.setFieldsValue({
      days: Math.min(7, ds.max_apply_days),
      // 默认不勾：导出是数据外带，要用户主动选，不替他做主。
      can_export: false,
    })
    setModalOpen(true)
  }

  const submit = async () => {
    if (!selected) return
    try {
      const values = await form.validateFields()
      await createGrantRequest({
        datasource_id: selected.id,
        days: values.days,
        reason: values.reason,
        // 明确传布尔值：不勾也要把 false 发过去，
        // 让「这个人是主动不要导出」和「旧客户端没这个字段」在库里可区分。
        can_export: values.can_export === true,
      })
      message.success('申请已提交，等待 DBA 审批')
      setModalOpen(false)
      void load()
    } catch (e) {
      if ((e as { errorFields?: unknown }).errorFields) return
      reportError(e)
    }
  }

  const doCancel = async (id: number) => {
    try {
      await cancelRequest(id)
      message.success('已撤销')
      void load()
    } catch (e) {
      reportError(e)
    }
  }

  // 可申请数据源用表格分页呈现。之前一个数据源一张小卡片，卡片里还有两块
  // Descriptions，稍有十几个数据源就把「我的申请」挤到屏幕外，要点申请还得
  // 来回滚动找。表格把连接信息和最长天数收进列里，一屏能看一页。
  //
  // applied 为 true 的行，操作列换成禁用的「已申请」：
  // 它表示「当前无需再申请」——有待审批的申请单，或者已经持有生效授权。
  // 后半段尤其不能漏：只判 pending 时，审批通过后按钮还写着「申请授权」，
  // 用户会以为权限没批下来，点进去又被 409 拒绝。
  const applyColumns: ColumnsType<ApplyableDatasource> = [
    {
      title: '数据源',
      dataIndex: 'name',
      width: 200,
      render: (v: string, r) => (
        <Space direction="vertical" size={0}>
          <Text strong>{v}</Text>
          <Text type="secondary" style={{ fontSize: 12 }}>
            {r.host}:{r.port}
          </Text>
        </Space>
      ),
    },
    {
      title: '类型',
      dataIndex: 'type',
      width: 110,
      render: (v: string) => <Tag>{v}</Tag>,
    },
    {
      title: '说明',
      dataIndex: 'description',
      render: (v: string) => v || <Text type="secondary">—</Text>,
    },
    {
      title: '最长可申请',
      dataIndex: 'max_apply_days',
      width: 110,
      align: 'right',
      render: (v: number) => `${v} 天`,
    },
    {
      title: '操作',
      width: 110,
      align: 'right',
      render: (_, r) => {
        // 三态判定与按钮外观都抽在 applyButtonState 里（可单测）：免申请 / 已申请
        // 都是后端 409 拒绝的形态，按钮必须同样置灰，不能出现「可点但提交被拒」。
        const p = applyButtonProps(applyButtonState(r))
        const btn = (
          <Button
            size="small"
            type={p.primary ? 'primary' : 'default'}
            disabled={p.disabled}
            onClick={p.disabled ? undefined : () => openApply(r)}
          >
            {p.label}
          </Button>
        )
        // antd 的 Tooltip 在 disabled 按钮上不触发，需要包一层可交互元素。
        return p.tooltip ? (
          <Tooltip title={p.tooltip}>
            <span style={{ display: 'inline-block' }}>{btn}</span>
          </Tooltip>
        ) : (
          btn
        )
      },
    },
  ]

  const columns: ColumnsType<GrantRequest> = [
    { title: 'ID', dataIndex: 'id', width: 70 },
    { title: '数据源', dataIndex: 'datasource_name', width: 160 },
    { title: '天数', dataIndex: 'days', width: 70 },
    {
      title: '导出',
      dataIndex: 'can_export',
      width: 80,
      render: (v: boolean) =>
        v ? <Tag color="blue">可导出</Tag> : <Text type="secondary">仅查看</Text>,
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 100,
      render: (v: GrantRequestStatus) => (
        <Tag color={statusMeta[v].color}>{statusMeta[v].label}</Tag>
      ),
    },
    {
      title: '审批意见',
      dataIndex: 'review_comment',
      render: (v: string) => v || <Text type="secondary">—</Text>,
    },
    {
      title: '提交时间',
      dataIndex: 'created_at',
      width: 150,
      render: (v: string) => dayjs(v).format('YYYY-MM-DD HH:mm'),
    },
    {
      title: '操作',
      width: 90,
      render: (_, r) =>
        r.status === 'pending' ? (
          <a onClick={() => doCancel(r.id)}>撤销</a>
        ) : (
          <Text type="secondary">—</Text>
        ),
    },
  ]

  // 兜底提示：正常运行到不了这里（路由与菜单已挡），见 isPrivileged 处的注释。
  if (isPrivileged) {
    return (
      <Card title="申请授权">
        <Text type="secondary">
          当前角色已拥有全部数据源的查询权限，无需申请授权。请直接前往「数据查询」。
        </Text>
      </Card>
    )
  }

  return (
    <Space direction="vertical" size="large" style={{ width: '100%' }}>
      <Card title="可申请的数据源">
        <Table
          rowKey="id"
          size="middle"
          columns={applyColumns}
          dataSource={applyable}
          loading={loading}
          locale={{
            emptyText: '暂无开放申请的数据源。请联系 DBA 在「数据源管理」中开启申请。',
          }}
          pagination={{
            defaultPageSize: 5,
            showSizeChanger: true,
            pageSizeOptions: [5, 10, 20, 50],
            hideOnSinglePage: true,
            showTotal: (total) => `共 ${total} 个数据源`,
          }}
        />
        <Text type="secondary" style={{ fontSize: 12 }}>
          审批通过后即可查询该数据源下的全部库与表，申请时无需选择库；
          已持有授权或申请仍在审批中的数据源显示为「已申请」，无需重复提交。
          需要导出 Excel 的请在申请时勾选「可导出查询结果」，导出权限按数据源单独审批。
        </Text>
      </Card>

      <Card title="我的申请">
        <Table
          rowKey="id"
          columns={columns}
          dataSource={mine}
          loading={loading}
          pagination={{ pageSize: 10 }}
        />
      </Card>

      <Modal
        title={`申请授权：${selected?.name ?? ''}`}
        open={modalOpen}
        onCancel={() => setModalOpen(false)}
        onOk={submit}
        okText="提交申请"
        destroyOnClose
      >
        <Form form={form} layout="vertical" preserve={false}>
          {/* 申请不再选库：一次申请覆盖整个数据源。
              之前这里的「申请库」输入框要求用户记住库名并手打，
              拼错一个字母就得等审批通过后自己发现——而权限模型里
              本来就没有「一库一申请」的必要（审批通过即拥有该数据源
              全部库表），留着只会增加一次出错机会。 */}
          <Alert
            type="info"
            showIcon
            style={{ marginBottom: 16 }}
            message="审批通过后，可查询该数据源下所有库和表"
            description="无需逐库或逐表申请，也无需填写库名。"
          />
          <Form.Item
            name="days"
            label="申请天数"
            rules={[{ required: true, message: '请填写天数' }]}
            extra={`最长 ${selected?.max_apply_days ?? 0} 天`}
          >
            <InputNumber min={1} max={selected?.max_apply_days ?? 1} addonAfter="天" style={{ width: '100%' }} />
          </Form.Item>
          {/* 导出权限是独立的一项：查询权限和导出权限分开审批，
              同一份授权里没勾导出，就只能在页面上看结果、不能落成文件。 */}
          <Form.Item
            name="can_export"
            valuePropName="checked"
            style={{ marginBottom: 8 }}
          >
            <Checkbox>可导出查询结果</Checkbox>
          </Form.Item>
          <div style={{ marginBottom: 16 }}>
            <Text type="secondary" style={{ fontSize: 12 }}>
              勾选后审批通过可在查询页把结果导出为 Excel，不勾则只能在线查看。
              导出权限按数据源单独生效：这里只影响 {selected?.name ?? '该数据源'}，不会带到其它数据源上。
            </Text>
          </div>
          <Form.Item
            name="reason"
            label="申请理由"
            rules={[{ required: true, message: '请填写理由' }]}
            extra="审批时 DBA 会看到这段说明"
          >
            <Input.TextArea rows={3} placeholder="例如：排查订单超时问题，需要查询近 3 天数据" />
          </Form.Item>
        </Form>
      </Modal>
    </Space>
  )
}
