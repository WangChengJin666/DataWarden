import { useEffect, useState } from 'react'
import {
  Alert,
  Button,
  Card,
  Form,
  Input,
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
import { createDSGroup, deleteDSGroup, listDSGroups, updateDSGroup } from '@/api/client'
import type { DatasourceType, DSGroup } from '@/api/types'

const { Text } = Typography

/** 与后端 maxEnvNameRunes 对齐（按字符算，不是字节）。 */
const MAX_GROUP_NAME = 20

/**
 * 实例组管理：「同一个应用库的多个环境」靠它表达（如 shop 的测试库与生产库）。
 *
 * 组内数据源必须是同一类型——这是跨环境流转的前提。把 MySQL 的变更语句
 * 流转到 PostgreSQL 目标库，语法与回滚形态都不同，必然失败。校验在保存
 * 数据源时做（后端 CheckGroupType 会 409 拒绝），这一页只负责把「组里现在
 * 是什么类型」显示出来，让人在加数据源之前就看得见约束。
 *
 * 组被数据源引用时不能删除：删掉会让那些数据源悄悄退出配对，
 * 流转弹窗里少一个候选而没人会收到提示。
 */
export default function DSGroupPage() {
  const [items, setItems] = useState<DSGroup[]>([])
  const [loading, setLoading] = useState(false)
  const [open, setOpen] = useState(false)
  const [editing, setEditing] = useState<DSGroup | null>(null)
  const [saving, setSaving] = useState(false)
  const [form] = Form.useForm<{ name: string; description: string }>()

  const load = async () => {
    setLoading(true)
    try {
      setItems(await listDSGroups())
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void load()
  }, [])

  // destroyOnClose 会在关闭时卸载 Form，因此回填必须放到 afterOpenChange
  // （在 setOpen(true) 之前 setFieldsValue 会被丢掉，编辑弹窗一片空白）。
  const openCreate = () => {
    setEditing(null)
    setOpen(true)
  }

  const openEdit = (row: DSGroup) => {
    setEditing(row)
    setOpen(true)
  }

  const fillForm = (row: DSGroup | null) => {
    form.setFieldsValue(
      row ? { name: row.name, description: row.description } : { name: '', description: '' },
    )
  }

  const submit = async () => {
    const v = await form.validateFields()
    const payload = { name: v.name.trim(), description: (v.description ?? '').trim() }
    setSaving(true)
    try {
      if (editing) {
        await updateDSGroup(editing.id, payload)
        message.success('已保存')
      } else {
        await createDSGroup(payload)
        message.success('已新增')
      }
      setOpen(false)
      void load()
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setSaving(false)
    }
  }

  const remove = async (row: DSGroup) => {
    try {
      await deleteDSGroup(row.id)
      message.success(`已删除「${row.name}」`)
      void load()
    } catch (e) {
      message.error((e as Error).message)
    }
  }

  const columns: ColumnsType<DSGroup> = [
    { title: '实例组', dataIndex: 'name', key: 'name', width: 180 },
    {
      title: '说明',
      dataIndex: 'description',
      key: 'description',
      ellipsis: true,
      render: (v: string) => v || <Text type="secondary">—</Text>,
    },
    {
      title: '类型',
      dataIndex: 'types',
      key: 'types',
      width: 150,
      // 多种类型并存必须显红：那是「流转一定被拒」的状态，
      // 用蓝色显示等于告诉人「这只是个标签」。后端在保存数据源时就拦了，
      // 这里出现红色只能是历史脏数据（手工改库 / 早期版本），需要人去修。
      render: (v: DatasourceType[] | undefined) =>
        v && v.length ? (
          <Space size={4} wrap>
            {v.map((t) => (
              <Tag key={t} color={v.length > 1 ? 'red' : 'blue'}>
                {t}
              </Tag>
            ))}
          </Space>
        ) : (
          <Text type="secondary">—</Text>
        ),
    },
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
        const blocked = r.datasource_count > 0
        return (
          <Space size="small">
            <Button type="link" size="small" onClick={() => openEdit(r)}>
              编辑
            </Button>
            <Popconfirm
              title={`删除「${r.name}」？`}
              description={
                blocked
                  ? `还有 ${r.datasource_count} 个数据源属于它，删不掉。请先在数据源管理里解除归属。`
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

  const hasMixedTypes = items.some((g) => (g.types?.length ?? 0) > 1)

  return (
    <Card
      title="实例组管理"
      extra={
        <Space>
          <Button icon={<ReloadOutlined />} onClick={load}>
            刷新
          </Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>
            新建实例组
          </Button>
        </Space>
      }
    >
      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 16 }}
        message="实例组用来表达「同一个应用库的不同环境」，例如 shop 的测试库与生产库。"
        description="工单的「流转到其他环境」只能在同一实例组内进行。组内数据源必须是同一种数据库类型（都是 mysql 或都是 postgresql），保存数据源时校验。"
      />
      {hasMixedTypes ? (
        <Alert
          type="error"
          showIcon
          style={{ marginBottom: 16 }}
          message="有实例组里出现了多种类型的数据源：这会让流转在类型校验处被拒。请到「数据源管理」把它们改到正确的组。"
        />
      ) : null}
      <Table
        rowKey="id"
        size="middle"
        columns={columns}
        dataSource={items}
        loading={loading}
        pagination={false}
      />

      <Modal
        title={editing ? '编辑实例组' : '新建实例组'}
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
            label="实例组名"
            rules={[
              { required: true, whitespace: true, message: '请填写实例组名' },
              {
                transform: (v: string) => (v ?? '').trim(),
                validator: (_, v: string) =>
                  (v ?? '').length > MAX_GROUP_NAME
                    ? Promise.reject(new Error(`实例组名不能超过 ${MAX_GROUP_NAME} 个字`))
                    : Promise.resolve(),
              },
            ]}
            extra="建议用应用名，例如 shop / order / crm。改名会立刻作用于组内所有数据源。"
          >
            <Input placeholder="例如：shop" maxLength={MAX_GROUP_NAME} />
          </Form.Item>
          <Form.Item name="description" label="说明">
            <Input.TextArea rows={2} placeholder="选填，一句话说明这个组对应哪个应用" />
          </Form.Item>
        </Form>
      </Modal>
    </Card>
  )
}
