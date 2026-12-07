import { useEffect, useState } from 'react'
import {
  Alert,
  Button,
  Card,
  Form,
  Input,
  InputNumber,
  message,
  Modal,
  Popconfirm,
  Space,
  Table,
  Tag,
  Typography,
} from 'antd'
import { PlusOutlined, ReloadOutlined } from '@ant-design/icons'
import type { ColumnsType } from 'antd/es/table'
import dayjs from 'dayjs'
import {
  createDatasourceEnv,
  deleteDatasourceEnv,
  listDatasourceEnvs,
  updateDatasourceEnv,
} from '@/api/client'
import type { DatasourceEnv } from '@/api/types'

const { Text } = Typography

/** 与后端 maxEnvNameRunes 对齐（按字符算，不是字节）。 */
const MAX_ENV_NAME = 20

/**
 * 环境管理：数据源的「测试 / 预发 / 生产」这类标签，值由 DBA 自定义。
 *
 * 排序（sort）只决定下拉与列表里的显示顺序，**不参与任何校验**：
 * 工单流转的目标由操作人自选，平台不判断「哪个环境更该先上」。
 * 所以这里的操作只有增删改，没有「上移 / 下移」这类流程语义，
 * 也就没有「生产必须排在最后」这种隐性约定——把 sort 当排序方向用是错的。
 *
 * 内置的「未分类」（builtin）不可改名、不可删除，只能改排序：
 * 它是一个兜底值，存量数据源要靠它落位，允许删掉就等于允许出现
 * 「没有任何环境的数据源」这种无法用界面表达的状态。
 */
export default function EnvPage() {
  const [items, setItems] = useState<DatasourceEnv[]>([])
  const [loading, setLoading] = useState(false)
  const [open, setOpen] = useState(false)
  const [editing, setEditing] = useState<DatasourceEnv | null>(null)
  const [saving, setSaving] = useState(false)
  const [form] = Form.useForm<{ name: string; sort: number }>()

  const load = async () => {
    setLoading(true)
    try {
      setItems(await listDatasourceEnvs())
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void load()
  }, [])

  // destroyOnClose 让 Form 只在弹窗打开时挂载，因此在 setOpen(true) 之前
  // setFieldsValue 会把值丢掉（编辑时一片空白）。回填统一放到 afterOpenChange。
  const openCreate = () => {
    setEditing(null)
    setOpen(true)
  }

  const openEdit = (row: DatasourceEnv) => {
    setEditing(row)
    setOpen(true)
  }

  const fillForm = (row: DatasourceEnv | null) => {
    form.setFieldsValue(row ? { name: row.name, sort: row.sort } : { name: '', sort: 100 })
  }

  const submit = async () => {
    // 内置行不接受改名（后端 409）：表单里那个输入框是禁用的，
    // 提交时把原名字兜回去，免得被 disabled 字段的空值覆盖成 ""。
    const v = await form.validateFields()
    const name = (editing?.builtin ? editing.name : v.name).trim()
    setSaving(true)
    try {
      if (editing) {
        await updateDatasourceEnv(editing.id, { name, sort: v.sort })
        message.success('已保存')
      } else {
        await createDatasourceEnv({ name, sort: v.sort })
        message.success('已新增')
      }
      setOpen(false)
      void load()
    } catch (e) {
      // 409（重名 / 内置行 / 还在用）的文案由后端给出，直接展示：
      // 用户需要知道该「换个名字」还是「先去改数据源」，吞掉就只剩一片红。
      message.error((e as Error).message)
    } finally {
      setSaving(false)
    }
  }

  const remove = async (row: DatasourceEnv) => {
    try {
      await deleteDatasourceEnv(row.id)
      message.success(`已删除「${row.name}」`)
      void load()
    } catch (e) {
      message.error((e as Error).message)
    }
  }

  const columns: ColumnsType<DatasourceEnv> = [
    {
      title: '环境',
      dataIndex: 'name',
      key: 'name',
      width: 200,
      render: (v: string, r) => (
        <Space size={6}>
          {v}
          {r.builtin ? <Tag>内置</Tag> : null}
        </Space>
      ),
    },
    { title: '排序', dataIndex: 'sort', key: 'sort', width: 90 },
    {
      title: '数据源',
      dataIndex: 'datasource_count',
      key: 'datasource_count',
      width: 100,
      render: (v: number) => (v > 0 ? `${v} 个` : <Text type="secondary">—</Text>),
    },
    {
      title: '创建时间',
      dataIndex: 'created_at',
      key: 'created_at',
      width: 170,
      render: (v: string) => dayjs(v).format('YYYY-MM-DD HH:mm'),
    },
    {
      title: '操作',
      key: 'actions',
      width: 160,
      render: (_, r) => {
        // 有数据源在用这个环境时删除按钮直接禁用：后端也会以 409 拒绝，
        // 但让用户点一次才知道不行是白费一次往返，而且弹窗里已经写清原因了。
        //
        // 注意这个判定**不是全部**：`datasource_count` 只统计数据源，
        // 而 change_ticket_promotion 的 from_env_id / to_env_id 也引用环境表，
        // 存在流转记录时后端仍会 409。那部分前端拿不到计数，只能靠后端文案兜住。
        const blocked = r.builtin || r.datasource_count > 0
        return (
          <Space size="small">
            <Button type="link" size="small" onClick={() => openEdit(r)}>
              编辑
            </Button>
            <Popconfirm
              title={`删除「${r.name}」？`}
              description={
                r.builtin
                  ? '「未分类」是内置环境，不能删除（可以改排序）。'
                  : r.datasource_count > 0
                    ? `还有 ${r.datasource_count} 个数据源在用，删不掉。请先把它们改到别的环境。`
                    : '删除后不可恢复。'
              }
              okText="删除"
              cancelText="取消"
              okButtonProps={{ danger: true }}
              onConfirm={() => remove(r)}
              disabled={blocked}
            >
              <Button type="link" size="small" danger disabled={blocked}>
                删除
              </Button>
            </Popconfirm>
          </Space>
        )
      },
    },
  ]

  return (
    <Card
      title="环境管理"
      extra={
        <Space>
          <Button icon={<ReloadOutlined />} onClick={load}>
            刷新
          </Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>
            新建环境
          </Button>
        </Space>
      }
    >
      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 16 }}
        message="环境是数据源的标签（如 测试 / 预发 / 生产），值由你自定义。"
        description="「排序」只影响下拉与列表的显示顺序，不影响任何校验——平台不判断哪个环境该先上。工单的「流转到其他数据源」也不看环境配对：目标由操作人自选、审批人把关，唯一要求是数据源类型相同。"
      />
      <Table
        rowKey="id"
        size="middle"
        columns={columns}
        dataSource={items}
        loading={loading}
        pagination={false}
      />

      <Modal
        title={editing ? '编辑环境' : '新建环境'}
        open={open}
        onCancel={() => setOpen(false)}
        onOk={submit}
        confirmLoading={saving}
        okText={editing ? '保存' : '创建'}
        destroyOnClose
        afterOpenChange={(visible) => {
          if (visible) fillForm(editing)
        }}
      >
        <Form form={form} layout="vertical" preserve={false}>
          <Form.Item
            name="name"
            label="环境名"
            rules={[
              { required: true, whitespace: true, message: '请填写环境名' },
              // 长度按 trim 之后算：与后端 len([]rune(strings.TrimSpace(name))) 同口径，
              // 否则输入 20 字符再带尾随空格会前端放行、后端 400。
              {
                transform: (v: string) => (v ?? '').trim(),
                validator: (_, v: string) =>
                  (v ?? '').length > MAX_ENV_NAME
                    ? Promise.reject(new Error(`环境名不能超过 ${MAX_ENV_NAME} 个字`))
                    : Promise.resolve(),
              },
            ]}
            extra={editing?.builtin ? '内置环境的名称不可修改（可以改排序）。' : undefined}
          >
            <Input
              placeholder="例如：测试 / 预发 / 生产"
              maxLength={MAX_ENV_NAME}
              disabled={editing?.builtin}
            />
          </Form.Item>
          <Form.Item
            name="sort"
            label="排序"
            extra="数字小的排前面，仅影响显示顺序。"
            rules={[{ required: true, message: '请填写排序数字' }]}
          >
            <InputNumber min={0} max={9999} style={{ width: '100%' }} />
          </Form.Item>
        </Form>
      </Modal>
    </Card>
  )
}
