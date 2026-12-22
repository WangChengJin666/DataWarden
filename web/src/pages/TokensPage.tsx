import { useCallback, useEffect, useState } from 'react'
import {
  Alert,
  Button,
  Card,
  Descriptions,
  Form,
  Input,
  InputNumber,
  message,
  Modal,
  Popconfirm,
  Space,
  Table,
  Tag,
  Tooltip,
  Typography,
} from 'antd'
import type { ColumnsType } from 'antd/es/table'
import { CopyOutlined, KeyOutlined } from '@ant-design/icons'
import {
  adminDeleteToken,
  createToken,
  deleteToken,
  getCurrentUser,
  listAllTokens,
  listMyTokens,
  setTokenDisabled,
} from '@/api/client'
import type { AccessToken, CreatedAccessToken } from '@/api/types'
import McpConfigSnippet, { CONFIG_PRE_STYLE, buildMcpConfig, mcpEndpoint } from './McpConfigSnippet'
import { reportError } from '@/api/reportError'

const { Title, Paragraph, Text } = Typography

/**
 * 令牌状态的展示口径，按「谁让它失效的」排序：
 * 管理员禁用 > 过期 > 有效。
 *
 * 禁用排第一：本人看到「已禁用」才会去找管理员，看到「已过期」只会
 * 以为是时间到了、自己重建一个——而重建出来的会再一次被停用。
 * 旧的 revoked_at 只在存量数据里出现，一律显示成「已删除」。
 */
function statusOf(t: AccessToken): { text: string; color: string } {
  if (t.disabled_at) return { text: '已禁用', color: 'red' }
  if (t.deleted_at || t.revoked_at) return { text: '已删除', color: 'default' }
  if (new Date(t.expires_at).getTime() <= Date.now()) return { text: '已过期', color: 'orange' }
  return { text: '有效', color: 'green' }
}

/** 是否已经不能用了（禁用 / 过期 / 已删除）。失效的令牌只保留「删除」动作。 */
function isUsable(t: AccessToken): boolean {
  return statusOf(t).text === '有效'
}

function fmtTime(v: string | null): string {
  if (!v) return '—'
  return new Date(v).toLocaleString()
}

/**
 * 访问令牌（/tokens，所有角色可见）。
 *
 * 四条约束，改动前先看：
 *
 * 1. **明文只显示一次**。创建成功用 Modal 展示，关闭即不可再取，
 *    也不提供「再看一眼」——库里只有哈希。
 * 2. **创建要输当前密码**。令牌是 90 天的长期凭证，只凭会话就能签发
 *    等于「谁短暂拿到过会话，谁就能留一个长期后门」。
 * 3. **删除即时生效且不可恢复**。所以按钮是 Popconfirm 而不是「勾选后批量删除」，
 *    让人看清自己删的是哪一条（设备丢失时这是应急动作）。
 * 4. **禁用是管理员的事**，本人不能解除。本人看到「已禁用」就该找管理员，
 *    而不是再建一条——建了也会被再停用。全平台列表里超管可以禁用 / 删除
 *    任何人的令牌（有人把令牌贴进群里的止血动作）。
 */
export default function TokensPage() {
  const user = getCurrentUser()
  const isSuperAdmin = user?.role === 'superadmin'
  const [items, setItems] = useState<AccessToken[]>([])
  const [loading, setLoading] = useState(false)
  const [createOpen, setCreateOpen] = useState(false)
  const [created, setCreated] = useState<CreatedAccessToken | null>(null)
  const [form] = Form.useForm<{ name: string; ttl_days: number; password: string }>()
  // 超管额外看到的全平台列表。与「我的令牌」分两张卡片：
  // 混在一张表里会让人分不清「这条是我自己的还是别人的」。
  const [all, setAll] = useState<AccessToken[]>([])

  const reload = useCallback(async () => {
    setLoading(true)
    try {
      setItems(await listMyTokens())
    } catch (e) {
      reportError(e)
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void reload()
  }, [reload])

  const refreshAll = useCallback(() => {
    void listAllTokens()
      .then(setAll)
      .catch(() => {
        // 排查用途，失败不打扰
      })
  }, [])

  useEffect(() => {
    if (!isSuperAdmin) return
    void listAllTokens()
      .then(setAll)
      .catch(() => {
        // 排查用途，失败不打扰
      })
  }, [isSuperAdmin])

  const submitCreate = async () => {
    const values = await form.validateFields()
    try {
      const res = await createToken(values)
      setCreateOpen(false)
      form.resetFields()
      setCreated(res)
      void reload()
    } catch (e) {
      reportError(e)
    }
  }

  const doDelete = async (id: number) => {
    try {
      await deleteToken(id)
      message.success('已删除')
      void reload()
      // 超管那张表也要刷：否则删完那一行还在，排查时会误以为删除没生效
      if (isSuperAdmin) refreshAll()
    } catch (e) {
      reportError(e)
    }
  }

  // ---- 以下两个动作仅超管可用（后端两层校验，这里只做入口） ----
  const doAdminDelete = async (id: number) => {
    try {
      await adminDeleteToken(id)
      message.success('已删除')
      void reload()
      refreshAll()
    } catch (e) {
      reportError(e)
    }
  }

  const doAdminDisable = async (t: AccessToken) => {
    const next = !t.disabled_at
    try {
      await setTokenDisabled(t.id, next)
      message.success(next ? '已禁用' : '已启用')
      void reload()
      refreshAll()
    } catch (e) {
      reportError(e)
    }
  }

  const columns: ColumnsType<AccessToken> = [
    { title: '名称', dataIndex: 'name', ellipsis: true },
    {
      title: '前缀',
      dataIndex: 'prefix',
      width: 150,
      render: (p: string) => <Text code>dw_{p}_…</Text>,
    },
    {
      title: '状态',
      width: 90,
      render: (_, t) => {
        const s = statusOf(t)
        return <Tag color={s.color}>{s.text}</Tag>
      },
    },
    { title: '创建时间', dataIndex: 'created_at', width: 170, render: fmtTime },
    { title: '最近使用', dataIndex: 'last_used_at', width: 170, render: fmtTime },
    { title: '过期时间', dataIndex: 'expires_at', width: 170, render: fmtTime },
    {
      title: '操作',
      width: 90,
      render: (_, t) => (
        <Popconfirm
          title="删除这个令牌？"
          description="使用它的客户端会立刻失去访问权限。删除后无法恢复，也查不到记录（审计日志里还留有一条）。"
          okText="删除"
          cancelText="取消"
          onConfirm={() => doDelete(t.id)}
        >
          <Button size="small" danger>
            删除
          </Button>
        </Popconfirm>
      ),
    },
  ]

  return (
    <Space direction="vertical" size={16} style={{ width: '100%' }}>
      <Card>
        <Space style={{ width: '100%', justifyContent: 'space-between' }} align="start">
          <div>
            <Title level={4} style={{ margin: 0 }}>
              <KeyOutlined /> 访问令牌
            </Title>
            <Paragraph type="secondary" style={{ margin: '4px 0 0', maxWidth: 760 }}>
              给 AI 客户端（Claude Desktop、IDE 助手）和脚本用的长期凭证。
              令牌<Text strong>只代表你本人</Text>，能做什么完全取决于你的数据授权；
              每次调用都会记录到审计日志。丢了或怀疑泄露就立刻删除，删除即时生效。
            </Paragraph>
          </div>
          <Button type="primary" onClick={() => setCreateOpen(true)}>
            新建令牌
          </Button>
        </Space>

        {/* 用法放在这里而不是单独一张卡：用户进页面先要知道「怎么把它用起来」，
            而不是先看一张空列表。内容只留配置片段本身——放哪个文件、
            连不上查什么，属于一次性信息，常驻反而是噪声。 */}
        <McpConfigSnippet />
      </Card>

      <Card title="我的令牌">
        <Table
          rowKey="id"
          loading={loading}
          columns={columns}
          dataSource={items}
          pagination={false}
          size="small"
          locale={{
            emptyText: '还没有令牌。新建一个之后，把令牌填进上面那段配置里的占位符即可。',
          }}
        />
      </Card>


      {isSuperAdmin && (
        <Card
          title="全平台令牌"
          extra={
            <Text type="secondary">
              有人把令牌贴进聊天群时：先禁用（可恢复），确认要作废再删除
            </Text>
          }
        >
          <Table
            rowKey="id"
            columns={[
              { title: 'ID', dataIndex: 'id', width: 70 },
              {
                title: '归属用户',
                dataIndex: 'user_id',
                width: 160,
                // 姓名优先、登录名兜底：钉钉建号的 username 是手机号，光看号码认不出人。
                // 登录名与用户 ID 必须留在 tooltip 里：真正对账号、追责、查库的仍是它们。
                // 口径与授权管理 / 授权审批 / 审计日志「操作人」列一致。
                render: (uid: number, t: AccessToken) => {
                  const label = t.display_name?.trim() || t.username
                  if (!label) return `#${uid}`
                  return (
                    <Tooltip title={`登录名 ${t.username ?? '—'} · 用户 ID ${uid}`}>
                      <span>{label}</span>
                    </Tooltip>
                  )
                },
              },
              { title: '名称', dataIndex: 'name', ellipsis: true },
              {
                title: '前缀',
                dataIndex: 'prefix',
                width: 140,
                render: (p: string) => <Text code>dw_{p}_…</Text>,
              },
              {
                title: '状态',
                width: 90,
                render: (_, t: AccessToken) => {
                  const s = statusOf(t)
                  return <Tag color={s.color}>{s.text}</Tag>
                },
              },
              { title: '最近使用', dataIndex: 'last_used_at', width: 170, render: fmtTime },
              {
                title: '操作',
                width: 150,
                render: (_, t: AccessToken) => (
                  <Space size={4}>
                    {/* 禁用/启用是同一个按钮：文案跟着当前状态反转，
                        比并排两个按钮更不容易点错（点错就是把停用解除了）。
                        失效的（已过期）令牌不允许启用——启用了也验不过去。 */}
                    <Button
                      size="small"
                      disabled={!isUsable(t)}
                      onClick={() => void doAdminDisable(t)}
                    >
                      {t.disabled_at ? '启用' : '禁用'}
                    </Button>
                    <Popconfirm
                      title="删除这个令牌？"
                      description="归属人的客户端会立刻失去访问权限，且无法恢复。"
                      okText="删除"
                      cancelText="取消"
                      onConfirm={() => doAdminDelete(t.id)}
                    >
                      <Button size="small" danger>
                        删除
                      </Button>
                    </Popconfirm>
                  </Space>
                ),
              },
            ]}
            dataSource={all}
            pagination={{ pageSize: 20 }}
            size="small"
            scroll={{ x: 900 }}
          />
        </Card>
      )}

      <Modal
        title="新建访问令牌"
        open={createOpen}
        onCancel={() => setCreateOpen(false)}
        onOk={submitCreate}
        okText="创建"
        destroyOnClose
      >
        <Form form={form} layout="vertical" initialValues={{ ttl_days: 90 }}>
          <Form.Item
            name="name"
            label="名称"
            rules={[{ required: true, message: '给这个令牌起个名字，方便以后辨认' }]}
            extra="例如「Claude Desktop @ 我的笔记本」。列表里只显示名称与前缀。"
          >
            <Input maxLength={64} placeholder="Claude Desktop @ 笔记本" />
          </Form.Item>
          <Form.Item
            name="ttl_days"
            label="有效期（天）"
            rules={[{ required: true, message: '请填写有效期' }]}
            extra="到期后令牌自动失效。上限 365 天；用不上的令牌请及时撤销。"
          >
            <InputNumber min={1} max={365} style={{ width: 160 }} />
          </Form.Item>
          <Form.Item
            name="password"
            label="当前密码"
            rules={[{ required: true, message: '请输入当前密码' }]}
            extra="令牌是长期凭证，所以需要二次确认身份。"
          >
            <Input.Password placeholder="当前登录密码" />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        title="令牌已创建"
        open={created !== null}
        onCancel={() => setCreated(null)}
        footer={
          <Button type="primary" onClick={() => setCreated(null)}>
            我已保存
          </Button>
        }
        closable={false}
        maskClosable={false}
      >
        <Alert
          type="warning"
          showIcon
          message="这段令牌只显示这一次"
          description="关闭之后无法再次查看，也不支持找回。请现在复制并保存到客户端的配置里；丢了就撤销重建。"
          style={{ marginBottom: 16 }}
        />
        <Descriptions column={1} size="small" bordered>
          <Descriptions.Item label="名称">{created?.name}</Descriptions.Item>
          <Descriptions.Item label="令牌">
            <Text code copyable style={{ wordBreak: 'break-all' }}>
              {created?.token}
            </Text>
          </Descriptions.Item>
          <Descriptions.Item label="过期时间">{fmtTime(created?.expires_at ?? null)}</Descriptions.Item>
        </Descriptions>

        {/* 这是**唯一**能拿到明文的时刻，所以顺手把可用的配置片段给出来：
            否则用户得先复制令牌、再回列表找「怎么用」、再手工拼 JSON，
            中间任何一步出错都会变成「令牌没错但连不上」。 */}
        <Paragraph strong style={{ margin: '16px 0 8px' }}>
          直接可用的配置（已填好令牌）
        </Paragraph>
        {/* 表达式**必须跟 <pre> 写在同一行**：JSX 会把子节点前后的换行与缩进
            算进文本节点，用户全选复制时会把 '\n          ' 一起带走，
            粘进 .json 文件开头就是空白与坏缩进。实测过才改的。 */}
        <pre style={CONFIG_PRE_STYLE}>{created ? buildMcpConfig(mcpEndpoint(), created.token) : ''}</pre>
        <Button
          style={{ marginTop: 8 }}
          icon={<CopyOutlined />}
          onClick={() => {
            if (!created) return
            void navigator.clipboard
              .writeText(buildMcpConfig(mcpEndpoint(), created.token))
              .then(() => message.success('配置已复制'))
              .catch(() => message.error('浏览器拒绝了剪贴板访问，请手动选中复制'))
          }}
        >
          复制配置
        </Button>
      </Modal>
    </Space>
  )
}
