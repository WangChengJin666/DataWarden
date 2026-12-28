import { useEffect, useState } from 'react'
import {
  Alert,
  Button,
  Card,
  Collapse,
  Divider,
  Form,
  Input,
  InputNumber,
  message,
  Modal,
  Popconfirm,
  Select,
  Space,
  Switch,
  Table,
  Tag,
  Typography,
} from 'antd'
import {
  ApiOutlined,
  DeleteOutlined,
  EditOutlined,
  PlusOutlined,
  ReloadOutlined,
} from '@ant-design/icons'
import type { ColumnsType } from 'antd/es/table'
import dayjs from 'dayjs'
import {
  createDatasource,
  deleteDatasource,
  getCurrentUser,
  isPrivilegedRole,
  listDatasourceEnvs,
  listDatasources,
  testDatasourceConnection,
  updateDatasource,
} from '@/api/client'
import type {
  Datasource,
  DatasourceEnv,
  DatasourceInput,
  DatasourceType,
  TestConnResult,
} from '@/api/types'
import { reportError } from '@/api/reportError'

const { Text } = Typography

const typeLabels: Record<DatasourceType, string> = {
  mysql: 'MySQL',
  postgresql: 'PostgreSQL',
  redis: 'Redis',
  mongodb: 'MongoDB',
}

const typeColors: Record<DatasourceType, string> = {
  mysql: 'blue',
  postgresql: 'geekblue',
  redis: 'red',
  mongodb: 'green',
}

/**
 * 去掉空值的高级参数项。
 *
 * Form.Item 用 Select allowClear 清空后留下的是 undefined，
 * 直接提交会变成 {"replicaSet": undefined}。后端遍历时 `v == ""` 拦不住
 * undefined 的 JSON 序列化差异，所以统一在这里清一遍。
 */
function cleanOptions(raw: unknown): Record<string, string> | undefined {
  if (!raw || typeof raw !== 'object') return undefined
  const out: Record<string, string> = {}
  for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
    if (v !== undefined && v !== null && String(v).trim() !== '') {
      out[k] = String(v).trim()
    }
  }
  return Object.keys(out).length ? out : undefined
}

// 各类型数据源对账号的要求。
// Redis 的默认认证方式只有密码（requirepass），没有账号概念；
// 平台内部的 Redis 客户端也不传用户名，所以这里不允许填，避免误导。
const usernamePolicy: Record<
  DatasourceType,
  { required: boolean; label: string; placeholder: string; hint: string }
> = {
  mysql: {
    required: true,
    label: '连接账号',
    placeholder: '例如 readonly',
    hint: '',
  },
  postgresql: {
    required: true,
    label: '连接账号',
    placeholder: '例如 readonly',
    hint: '',
  },
  mongodb: {
    required: true,
    label: '连接账号',
    placeholder: '例如 readonly',
    hint: '',
  },
  redis: {
    required: false,
    label: '连接账号（可选）',
    placeholder: 'Redis 通常不需要',
    hint: 'Redis 默认只用密码认证，账号留空即可。若你的实例启用了 ACL 且账号不是 default，才需要填写。',
  },
}

// 「库」字段在各类数据库里的语义不同，必填与否必须分开判断：
//
//   PostgreSQL  连接串为 postgres://user:pw@host:port/DBNAME，
//               库名是连接的一部分，留空会连到与用户同名的库并失败 → 必填
//   MySQL       DSN 为 user:pw@tcp(host:port)/DBNAME，库名可留空，
//               留空即「连接但不选库」，语句里写 db.table 完全可用 → 可选
//   Redis       **不显示这个字段**：一个数据源覆盖整个实例，db 号在查询 /
//               导出 / 工单时由用户选择（见 showDatabaseField）
//   MongoDB     必须知道默认库才能确定连哪个库 → 必填
//
// 之前一律设成必填是错的：用户完全可以先登记 MySQL 数据源，
// 之后在查询里用 `库名.表名` 指定，不该被表单拦住。
const databasePolicy: Record<
  DatasourceType,
  { required: boolean; label: string; placeholder: string; hint: string }
> = {
  postgresql: {
    required: false,
    // 这个字段是**引导库**（DSN 的 dbname），迁移 0042 之后可空：
    // 留空时后端用 postgres。它只用于测试连接与探库——pg_database 是
    // 共享目录，连上任意一个库就能列出实例上全部库——**不参与查询语义**，
    // 查询用哪个 database 由请求携带（见下面的「库白名单」）。
    //
    // 不是查询页里选的那个「模式（schema）」：两者在 PG 下是不同概念，
    // label 必须说清是哪一种，否则用户会照查询页看到的下拉（public 等
    // schema）来填，存进库后 DSN 变成 dbname=public，直接连不上。
    label: '引导库（可选，仅测试连接用）',
    placeholder: '留空即用 postgres',
    hint: '只用于测试连接与列出实例上的库；查询用哪个库由用户在查询页选择，两者不同',
  },
  mysql: {
    required: false,
    label: '默认库（可选）',
    placeholder: '可留空，查询时写库名.表名',
    hint: '',
  },
  redis: {
    required: false,
    // 这一项只在没有命中 showDatabaseField 时兜底，正常情况下 Redis 不渲染该字段
    label: 'db 号（不在这里配置）',
    placeholder: '',
    hint: '',
  },
  mongodb: {
    required: true,
    label: '默认库（必填）',
    placeholder: '例如 test',
    hint: '',
  },
}

// 各类型支持的「高级参数」白名单与默认值。
//
// 为什么要做成白名单而不是自由键值对：这些参数会改变连接语义，
// 后端也只接受白名单里的键（adapter.mongoAllowedOptions）。
// 前端给出候选，用户不用去翻驱动文档；后端仍然独立校验，不信任前端。
const advancedOptions: Record<
  DatasourceType,
  { key: string; label: string; placeholder: string; options?: { value: string; label: string }[] }[]
> = {
  mongodb: [
    {
      key: 'replicaSet',
      label: '副本集名称（replicaSet）',
      placeholder: '例如 rs0；单节点可留空',
    },
    {
      key: 'readPreference',
      label: '读偏好（readPreference）',
      placeholder: '默认 primary',
      options: [
        { value: 'primary', label: 'primary（只读主）' },
        { value: 'primaryPreferred', label: 'primaryPreferred（主优先）' },
        { value: 'secondary', label: 'secondary（只读从）' },
        { value: 'secondaryPreferred', label: 'secondaryPreferred（从优先）' },
        { value: 'nearest', label: 'nearest（最近节点）' },
      ],
    },
    {
      key: 'tls',
      label: '启用 TLS（tls）',
      placeholder: 'true / false',
      options: [
        { value: 'true', label: 'true（云实例通常需要）' },
        { value: 'false', label: 'false' },
      ],
    },
    {
      key: 'tlsCAFile',
      label: 'CA 证书路径（tlsCAFile）',
      placeholder: '服务器上的绝对路径，如 /etc/ssl/mongo-ca.pem',
    },
    {
      key: 'authMechanism',
      label: '认证机制（authMechanism）',
      placeholder: '默认 SCRAM-SHA-256',
      options: [
        { value: 'SCRAM-SHA-256', label: 'SCRAM-SHA-256' },
        { value: 'SCRAM-SHA-1', label: 'SCRAM-SHA-1（老版本实例）' },
        { value: 'MONGODB-X509', label: 'MONGODB-X509' },
      ],
    },
  ],
  postgresql: [
    {
      key: 'sslmode',
      label: 'SSL 模式（sslmode）',
      placeholder: '默认 disable',
      options: [
        { value: 'disable', label: 'disable（内网直连）' },
        { value: 'require', label: 'require（云实例必须）' },
        { value: 'verify-ca', label: 'verify-ca' },
        { value: 'verify-full', label: 'verify-full' },
      ],
    },
  ],
  mysql: [
    {
      key: 'tls',
      label: '启用 TLS（tls）',
      placeholder: 'true / false',
      options: [
        { value: 'true', label: 'true' },
        { value: 'false', label: 'false' },
      ],
    },
  ],
  redis: [],
}

export default function DatasourcePage() {
  const [items, setItems] = useState<Datasource[]>([])
  const [loading, setLoading] = useState(false)
  const [modalOpen, setModalOpen] = useState(false)
  const [editing, setEditing] = useState<Datasource | null>(null)
  // 环境下拉的候选。这个接口是 DBA 专属，而这一页本来就只给 DBA
  // （菜单隐藏 + 路由守卫），不必再按角色判断要不要请求。
  //
  // 拉不到时静默降级成空数组：那只影响下拉可选项，不该让整页报错。
  const [envs, setEnvs] = useState<DatasourceEnv[]>([])
  // 测试连接的状态：结果只用于展示，不写入任何持久化状态
  const [testing, setTesting] = useState(false)
  const [testResult, setTestResult] = useState<TestConnResult | null>(null)
  const [form] = Form.useForm()
  // 实时监听类型，用于按类型调整账号字段的必填规则与文案
  const currentType: DatasourceType | undefined = Form.useWatch('type', form)
  const policy = currentType ? usernamePolicy[currentType] : usernamePolicy.postgresql
  const dbPolicy = currentType ? databasePolicy[currentType] : databasePolicy.postgresql
  // Redis 的 db 号不在数据源里配置：一个数据源覆盖整个实例，查询 / 导出 / 工单时再选。
  // 登记时不填，免得让人以为「填了 3 就只能查 db 3」。
  const showDatabaseField = currentType !== 'redis'
  const advancedFields = currentType ? advancedOptions[currentType] : []

  const isDBA = isPrivilegedRole(getCurrentUser()?.role)

  const load = async () => {
    setLoading(true)
    try {
      setItems(await listDatasources())
    } catch (e) {
      reportError(e)
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void load()
    void listDatasourceEnvs()
      .then(setEnvs)
      .catch(() => setEnvs([]))
  }, [])

  const openCreate = () => {
    setEditing(null)
    setTestResult(null)
    form.resetFields()
    form.setFieldsValue({
      // 给类型一个默认值：不预设的话「测试连接」会因类型必填而直接被拦，
      // 用户点了按钮却没有任何反馈，很难理解是哪里没填。
      type: 'postgresql',
      port: 5432,
      // 库白名单默认留空 = 自动发现该账号可 CONNECT 的全部库
      databases: [],
      // 认证库留空表示用默认的 admin（与 mongosh 一致）
      auth_source: '',
      options: {},
      apply_enabled: false,
      // 免申请查询默认关闭：开关是权限口子，必须由 DBA 显式打开。
      open_query: false,
      max_apply_days: 7,
      // 默认选第一个**非内置**环境：「未分类」是兜底值，主动选它等于主动放弃
      // 按环境筛选，界面不该替人做这个决定。没有自建环境时回落到第一个；
      // 一个环境都没有时留空，必填校验会提示先去「环境管理」建。
      env_id: (envs.find((e) => !e.builtin) ?? envs[0])?.id,
    })
    setModalOpen(true)
  }

  const openEdit = (record: Datasource) => {
    setEditing(record)
    setTestResult(null)
    form.resetFields()
    form.setFieldsValue({
      name: record.name,
      type: record.type,
      host: record.host,
      port: record.port,
      database: record.database,
      // 白名单必须带回表单：Update 是全量覆盖，不带就等于显式清空
      //（后端只在「根本没传这个字段」时才保留原值）
      databases: record.databases ?? [],
      username: record.username,
      // 认证库要一起带进表单，否则编辑时会被空值覆盖掉。
      auth_source: record.auth_source ?? '',
      options: record.options ?? {},
      // 密码一律留空：后端不再回显明文（库里是密文），
      // 留空提交即表示「不修改」。
      password: undefined,
      apply_enabled: record.apply_enabled,
      open_query: record.open_query ?? false,
      max_apply_days: record.max_apply_days,
      description: record.description,
      // 环境必须带回表单，否则保存时会被 undefined 覆盖成「未分类」。
      env_id: record.env_id,
    })
    setModalOpen(true)
  }

  const submit = async () => {
    try {
      const values = await form.validateFields()
      // 不再提交 apply_scopes：可申请范围由数据源整体决定，
      // 登记时不填 = 该数据源下的库和表都可以申请。
      const input: DatasourceInput = {
        ...values,
        // Redis 不绑定 db：编辑老数据时表单里可能还带着之前的 db 号，不提交。
        // 后端同样会清空，这里只是不让请求体里出现一个已经没有意义的值。
        database: values.type === 'redis' ? '' : values.database,
        // 白名单只对 PostgreSQL 有意义：其它类型直接不带这个字段，
        // 后端会归一成空（不报错——那只是上一个类型留下的表单值）。
        ...(values.type === 'postgresql'
          ? { databases: (values.databases as string[] | undefined) ?? [] }
          : {}),
        // 空的高级参数不提交：后端会按「未设置」处理，避免存一堆空字符串
        options: cleanOptions(values.options) ?? {},
      }
      if (editing) {
        // 编辑时密码留空表示不修改，交给后端保留原密文。
        // 后端不再回显明文，所以「已配置」的数据源这里必然是空的。
        if (!input.password) {
          // 解不开的行留空提交毫无意义：后端会保留坏密文，Tag 永远不消失。
          // 表单 rules 已经拦了一层，这里再拦一次防绕过。
          if (editing.password_undecryptable) {
            message.warning('当前密码解不开，必须重新填写')
            return
          }
          delete input.password
        }
        await updateDatasource(editing.id, input)
        message.success('已更新')
      } else {
        if (!input.password) {
          message.warning('请填写连接密码')
          return
        }
        await createDatasource(input)
        message.success('已创建')
      }
      setModalOpen(false)
      void load()
    } catch (e) {
      if ((e as { errorFields?: unknown }).errorFields) return
      reportError(e)
    }
  }

  // testConnection 用当前表单值实连一次目标库。
  // 只看连接相关的字段，不要求「可申请配置」这类字段已填好——
  // 用户往往还没配完就想先确认网络和账号能不能通。
  const testConnection = async () => {
    setTestResult(null)
    let values
    try {
      // 只校验连接相关字段：用户往往还没配完「可申请范围」就想先确认能否连上。
      // 库名是否必填按类型决定（只有 PostgreSQL 必须填），见 databasePolicy。
      values = await form.validateFields(
        dbPolicy.required
          ? ['type', 'host', 'port', 'database']
          : ['type', 'host', 'port'],
      )
    } catch {
      return // 必填项没填，validateFields 已在表单上标红
    }

    if (!editing && !values.type) return

    setTesting(true)
    try {
      const res = await testDatasourceConnection({
        type: values.type,
        host: values.host,
        port: values.port,
        // Redis 不绑定 db：即使编辑的是老数据（表单里还带着之前的 db 号），
        // 也不把它送过去——探测固定连 db 0，与表单上的说明一致。
        database: values.type === 'redis' ? '' : form.getFieldValue('database'),
        username: form.getFieldValue('username'),
        password: form.getFieldValue('password') || undefined,
        // MongoDB 必须把认证库一起送过去：后端用的是表单里的值，
        // 不传就会退回默认的 admin，测出来的结果和保存后不一致。
        auth_source: form.getFieldValue('auth_source') || undefined,
        // 高级参数也一样：测试连接和正式查询必须是同一套连接条件，
        // 否则会出现「测试通过但查询连不上」这种最难查的错。
        options: cleanOptions(form.getFieldValue('options')),
        datasource_id: editing?.id,
      })
      setTestResult(res)
    } catch (e) {
      setTestResult({ ok: false, message: (e as Error).message })
    } finally {
      setTesting(false)
    }
  }

  const remove = async (id: number) => {
    try {
      await deleteDatasource(id)
      message.success('已删除')
      void load()
    } catch (e) {
      reportError(e)
    }
  }

  const columns: ColumnsType<Datasource> = [
    {
      title: '名称',
      dataIndex: 'name',
      width: 150,
      render: (v: string, r) => (
        <div>
          <div style={{ fontWeight: 500 }}>{v}</div>
          {/* 描述与名称相同时不重复显示，否则同一行出现两遍一样的字 */}
          {r.description && r.description !== v ? (
            <Text
              type="secondary"
              style={{ fontSize: 12 }}
              ellipsis={{ tooltip: r.description }}
            >
              {r.description}
            </Text>
          ) : null}
        </div>
      ),
    },
    {
      title: '类型',
      dataIndex: 'type',
      width: 110,
      render: (v: DatasourceType) => <Tag color={typeColors[v]}>{typeLabels[v] ?? v}</Tag>,
    },
    {
      title: '环境',
      dataIndex: 'env_name',
      width: 100,
      // 环境名是自定义值，不给它上语义颜色（不写「生产=红」）：
      // 有人把环境叫 PROD、有人叫 prod，按名字判断一定漏。
      // 需要「越靠后越危险」的着色时用 shared.tsx 的 envTag（它按 sort 位置取色）。
      render: (v: string) => (v ? <Tag color="cyan">{v}</Tag> : <Text type="secondary">—</Text>),
    },
    {
      title: '地址',
      width: 200,
      ellipsis: true,
      render: (_, r) => (
        <Text code style={{ fontSize: 12 }}>
          {r.host}:{r.port}
          {/* Redis 不绑定 db，即使老数据里还留着 db 号也不显示：它已经不生效 */}
          {r.type !== 'redis' && r.database ? `/${r.database}` : ''}
        </Text>
      ),
    },
    {
      title: '账号',
      dataIndex: 'username',
      width: 150,
      render: (v: string, r) => {
        // 是否「可用」要按类型判断：Redis 只用密码认证，没有账号是正常的；
        // 其他类型必须账号和密码都配齐。
        // 不配齐的数据源连不上，用醒目标签提示去补填，而不是显示无意义的 "-"
        const ready = usernamePolicy[r.type].required
          ? r.has_password && !!v
          : r.has_password

        // 库里密文在、但当前主密钥解不开（换过 DATAWARDEN_MASTER_KEY 或密文损坏）：
        // 必须一眼看见并去重填。否则表现成「账号或密码错误」，
        // 会被误当成目标库的密码被改了，越修越乱。
        if (r.password_undecryptable) {
          return (
            <Tag color="error" style={{ marginInlineEnd: 0 }}>
              密码解不开，请重填
            </Tag>
          )
        }

        if (!ready) {
          return (
            <Tag color="warning" style={{ marginInlineEnd: 0 }}>
              待配置账号密码
            </Tag>
          )
        }
        // Redis 且未填账号：说明用的是默认 default 用户，明确写出来避免误解为空
        if (!v) {
          return (
            <Text type="secondary" style={{ fontSize: 12 }}>
              default
            </Text>
          )
        }
        return (
          <Text code style={{ fontSize: 12 }}>
            {v}
          </Text>
        )
      },
    },
    {
      title: '可申请',
      dataIndex: 'apply_enabled',
      width: 140,
      render: (v: boolean, r) =>
        v ? (
          <Space direction="vertical" size={2}>
            {/* Tag 自带 margin-inline-end，竖向堆叠时会顶得文字偏左，这里清零 */}
            <Tag color="success" style={{ marginInlineEnd: 0 }}>
              已开放
            </Tag>
            <Text type="secondary" style={{ fontSize: 12 }}>
              最长 {r.max_apply_days} 天
            </Text>
          </Space>
        ) : (
          <Tag style={{ marginInlineEnd: 0 }}>未开放</Tag>
        ),
    },
    {
      title: '免申请',
      dataIndex: 'open_query',
      width: 120,
      render: (v: boolean) =>
        v ? (
          <Tag color="processing" style={{ marginInlineEnd: 0 }}>
            已开启
          </Tag>
        ) : (
          <Tag style={{ marginInlineEnd: 0 }}>关闭</Tag>
        ),
    },
    {
      title: '可申请范围',
      width: 180,
      render: (_, r) =>
        r.apply_enabled ? (
          <Space direction="vertical" size={2}>
            <Text style={{ fontSize: 12 }}>全部库表</Text>
            <Text type="secondary" style={{ fontSize: 12 }}>
              有该数据源的授权即可访问
            </Text>
          </Space>
        ) : (
          <Text type="secondary">—</Text>
        ),
    },
    {
      title: '创建时间',
      dataIndex: 'created_at',
      width: 140,
      render: (v: string) => dayjs(v).format('YYYY-MM-DD HH:mm'),
    },
    {
      title: '操作',
      width: 120,
      fixed: 'right',
      render: (_, r) =>
        isDBA ? (
          <Space>
            <Button size="small" icon={<EditOutlined />} onClick={() => openEdit(r)}>
              编辑
            </Button>
            <Popconfirm
              title="确认删除该数据源？"
              description="若已被申请或授权引用，删除会失败。"
              onConfirm={() => remove(r.id)}
            >
              <Button size="small" danger icon={<DeleteOutlined />} />
            </Popconfirm>
          </Space>
        ) : (
          <Text type="secondary">—</Text>
        ),
    },
  ]

  return (
    <Card
      title="数据源管理"
      extra={
        <Space>
          <Button icon={<ReloadOutlined />} onClick={() => void load()}>
            刷新
          </Button>
          {isDBA ? (
            <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>
              新增数据源
            </Button>
          ) : null}
        </Space>
      }
    >
      {!isDBA ? (
        // 正常路径下开发者已经进不来这个页面（侧边栏隐藏 + 路由拦截），
        // 这里只是兜底：权限是后加的，可能有人收藏了旧链接。
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 16 }}
          message="数据源管理不开放给开发者"
          description={
            <span>
              数据源的登记、编辑、删除由 DBA 负责。开发者需要连接库时，请到
              <Text strong>「申请授权」</Text>
              页提交申请，由 DBA 审批后获得对应库表的只读授权。
            </span>
          }
        />
      ) : null}

      {isDBA ? (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 16 }}
          message="连接账号必须按用途授予权限：查询要只读，工单要可写"
          description={
            <span>
              <div>
                平台用一个连接账号做两件事：执行<Text strong>只读查询</Text>与执行
                <Text strong>数据更新工单</Text>。账号权限不足时，工单审批通过后执行会失败。
              </div>
              <ul style={{ margin: '8px 0 0', paddingLeft: 20 }}>
                <li>
                  只用查询功能的数据源：
                  <Text strong>给只读账号</Text>，绝不用业务主账号，缩小密码泄露后的攻击面。
                </li>
                <li>
                  需要提交数据更新工单的数据源：必须
                  <Text strong>为该数据源提供可写权限</Text>
                  （INSERT / UPDATE / DELETE，以及工单可能涉及的建表、加列、加索引等结构变更权限），
                  否则变更语句无法执行——只会停在审批通过后的执行阶段报错，白白占用一次审批。
                  按最小权限授予：只开放实际会改动的库表，不要直接给业务主账号。
                </li>
              </ul>
              <div style={{ marginTop: 8 }}>
                另外，连接密码以明文存入平台元数据库，接口只回显掩码（如{' '}
                <Text code>s3cr******</Text>
                ），不返回明文，但任何能读取 <Text code>datasource</Text>{' '}
                表的人（含 DBA、数据库备份文件、误发的 dump）都能直接看到。
                请对平台元数据库做好访问控制与备份加密。
              </div>
            </span>
          }
        />
      ) : null}

      <Table
        rowKey="id"
        columns={columns}
        dataSource={items}
        loading={loading}
        // 新增「环境」列后总宽多了 100，横向滚动宽度跟着加，
        // 否则表格会把「操作」列挤到看不见的位置
        scroll={{ x: 1330 }}
        pagination={{ pageSize: 20, showTotal: (t) => `共 ${t} 条` }}
      />

      <Modal
        title={editing ? '编辑数据源' : '新增数据源'}
        open={modalOpen}
        onCancel={() => {
          setModalOpen(false)
          setTestResult(null)
        }}
        onOk={submit}
        width={760}
        okText="保存"
        footer={(_, { OkBtn, CancelBtn }) => (
          <Space>
            <Button
              onClick={testConnection}
              loading={testing}
              icon={<ApiOutlined />}
            >
              测试连接
            </Button>
            <CancelBtn />
            <OkBtn />
          </Space>
        )}
        // forceRender 让表单在 Modal 首次打开前就挂载，
        // 这样 setFieldsValue 写入的值不会被丢弃。
        // 之前用 destroyOnClose，表单在关闭时被销毁，
        // 打开前 setFieldsValue 的值无处可依，导致编辑弹窗空白。
        forceRender
      >
        <Form form={form} layout="vertical">
          <Space size="middle" style={{ display: 'flex' }}>
            <Form.Item
              name="name"
              label="名称"
              rules={[{ required: true, message: '请输入名称' }]}
              style={{ flex: 1 }}
            >
              <Input placeholder="例如 shop-prod" />
            </Form.Item>
            <Form.Item
              name="type"
              label="类型"
              rules={[{ required: true, message: '请选择类型' }]}
              style={{ width: 160 }}
            >
              <Select
                options={Object.entries(typeLabels).map(([value, label]) => ({
                  value,
                  label,
                }))}
                onChange={(v: DatasourceType) => {
                  form.setFieldValue('port', v === 'mysql' ? 3306 : v === 'redis' ? 6379 : v === 'mongodb' ? 27017 : 5432)
                  // 切换类型时必须清掉「语义已经变了」的字段：
                  //   database —— MySQL 里是库名，Redis 下已没有这个字段。
                  //     从 MySQL(shop) 切到别的类型会残留 "shop"，而界面上看不出这个值是哪来的。
                  //   username —— Redis 通常是密码认证，残留账号会被拿去 AUTH 失败。
                  //   auth_source —— 只有 MongoDB 用。
                  // 之前只清了 username 和 auth_source，database 一直没清。
                  form.setFieldValue('database', '')
                  // 白名单同理：只有 PostgreSQL 有这一层，切走时残留的值
                  // 会在切回来时「复活」，用户看不出它是被清过还是一直都在。
                  form.setFieldValue('databases', [])
                  form.setFieldValue('auth_source', '')
                  // 高级参数不能整体清空。
                  //
                  // 之前的写法是 form.setFieldValue('options', {})，这会带来两个问题：
                  //   1. 编辑已有数据源时，用户只是想改端口，碰一下「类型」下拉
                  //      （哪怕又选回原类型）就把已保存的 replicaSet / sslmode 全删了，
                  //      保存后数据源静默失效
                  //   2. Collapse 里的 Form.Item 是嵌套字段 ['options', key]，
                  //      整体置空后 UI 上也不会提示「这些值被丢了」
                  //
                  // 正确做法是只删掉「新类型不支持」的键：后端对不支持的键会
                  // 直接报错，所以必须清理；但属于两类型共有的键（如 tls）应当保留。
                  const allowedKeys = new Set(advancedOptions[v].map((f) => f.key))
                  const prev = (form.getFieldValue('options') ?? {}) as Record<string, string>
                  const kept: Record<string, string> = {}
                  for (const [k, val] of Object.entries(prev)) {
                    if (allowedKeys.has(k) && val !== undefined && val !== '') kept[k] = val
                  }
                  form.setFieldValue('options', kept)
                  if (!usernamePolicy[v].required) {
                    form.setFieldValue('username', '')
                  }
                }}
              />
            </Form.Item>
          </Space>

          {/* 环境放在「名称 / 类型」之后、「连接信息」之前：
              它是这个数据源的**归类**，与连接无关，但必须在填连接信息前就想清楚——
              它是审批人判断风险、以及工单列表配色的依据。 */}
          <Space size="middle" style={{ display: 'flex', alignItems: 'flex-start' }}>
            <Form.Item
              name="env_id"
              label="环境"
              rules={[{ required: true, message: '请选择环境' }]}
              extra="没有合适的？先去「环境管理」新建一个"
              style={{ flex: 1 }}
            >
              <Select
                placeholder="选择环境"
                options={envs.map((e) => ({ value: e.id, label: e.name }))}
                notFoundContent="还没有环境，先去「环境管理」新建一个"
              />
            </Form.Item>
          </Space>

          {/* 连接信息分两行排：
              「主机 + 端口」一行，「数据库名」独占下一行。
              原来三个字段挤在同一行，而这一行的各个 Form.Item 宽度
              都是自动计算的：数据库名的 label 和 extra 提示都长，
              label 可能被折成两行，栏位宽度也被撑开，
              结果主机/端口那一栏比数据库名低了一截，看起来像错位。
              拆行后每行的顶边都在同一条基线上，也不再依赖
              label 是否折行这种不可控因素。 */}
          <Space size="middle" style={{ display: 'flex', alignItems: 'flex-start' }}>
            <Form.Item
              name="host"
              label="主机"
              rules={[{ required: true, message: '请输入主机' }]}
              extra={
                currentType === 'mongodb'
                  ? '副本集可填多个成员，用逗号分隔；IPv6 需写成 [::1]'
                  : ''
              }
              style={{ flex: 1 }}
            >
              <Input
                placeholder={
                  currentType === 'mongodb' ? '10.0.0.5 或 10.0.0.5,10.0.0.6' : '10.0.0.5'
                }
              />
            </Form.Item>
            <Form.Item
              name="port"
              label="端口"
              rules={[{ required: true, message: '请输入端口' }]}
              style={{ width: 120 }}
            >
              <InputNumber min={1} max={65535} style={{ width: '100%' }} />
            </Form.Item>
          </Space>

          {/* 数据库名独占一行：label 和 extra 提示都比较长，
              放在「主机/端口」旁边时会把两栏挤成不等高、看起来错位。
              这里沿用账号/密码那一行的排版方式（左对齐、顶部对齐）。 */}
          {showDatabaseField ? (
            <Form.Item
              name="database"
              label={dbPolicy.label}
              // hint 之前定义了却没渲染，是死字段。这里接上 extra，
              // 让「PG 下填的是 database 名、不是 schema」这句话能真正显示出来。
              extra={dbPolicy.hint || undefined}
              rules={
                dbPolicy.required
                  ? [
                      {
                        required: true,
                        message:
                          currentType === 'mongodb'
                            ? 'MongoDB 必须填写默认库，否则无法确定要查哪个库'
                            : 'PostgreSQL 必须填写数据库名',
                      },
                    ]
                  : []
              }
            >
              <Input placeholder={dbPolicy.placeholder} />
            </Form.Item>
          ) : (
            // Redis 不绑定 db：用一段说明占住同一位置，告诉人 db 号去哪里填。
            // 不留空行，否则主机/端口与账号/密码之间的间距会跟其他类型不一样。
            <Text type="secondary" style={{ display: 'block', marginBottom: 16 }}>
              Redis 不在数据源里配置 db 号：一个数据源覆盖整个实例，查询、导出和工单时再选择要操作的
              db。测试连接会连 db 0 验证网络与密码。
            </Text>
          )}

          {currentType === 'postgresql' ? (
            <Form.Item
              name="databases"
              label="库白名单（可选）"
              extra="留空 = 自动发现该账号可 CONNECT 的全部库；填了就只允许这些库。多个库名回车分隔。"
              rules={[
                {
                  // 后端对通配符回 400（精确匹配下写了 * 等于把整条数据源锁死），
                  // 这里先在表单上标红，别让人填完保存才吃一句报错。
                  validator: async (_, value: string[] | undefined) => {
                    if (!value) return
                    if (value.some((v) => /[*%]/.test(v))) {
                      throw new Error('必须是具体的库名，不能含通配符；留空表示自动发现')
                    }
                  },
                },
              ]}
            >
              <Select
                mode="tags"
                placeholder="留空即自动发现全部可访问的库"
                tokenSeparators={[',', ' ']}
                // 允许自由输入：账号可能对某个库有权限但探库失败，
                // 这时手填比「下拉里没有就配不了」有用。
                notFoundContent={null}
              />
            </Form.Item>
          ) : null}

          <Space size="middle" style={{ display: 'flex', alignItems: 'flex-start' }}>
            <Form.Item
              name="username"
              label={policy.label}
              rules={
                policy.required
                  ? [{ required: true, message: '请输入连接账号' }]
                  : []
              }
              // 与密码字段的 extra 保持同高，否则同一行两个字段底部不齐
              extra={
                policy.required
                  ? '查询用只读账号；要提工单的数据源须有写权限'
                  : 'Redis 通常不需要填账号'
              }
              style={{ flex: 1 }}
            >
              <Input placeholder={policy.placeholder} autoComplete="off" />
            </Form.Item>
            <Form.Item
              name="password"
              label="连接密码"
              rules={
                !editing
                  ? [{ required: true, message: '请输入连接密码' }]
                  : editing.password_undecryptable
                    ? // 解不开时**必须**重填：留空提交会被后端当成「不修改」，
                      // 坏密文原样保留，列表上的告警 Tag 永远不会消失，
                      // 用户却以为修好了。
                      [{ required: true, message: '当前密码解不开，必须重新填写' }]
                    : []
              }
              extra={
                editing && editing.password_undecryptable
                  ? '当前主密钥解不开这条已存的密码（换过 DATAWARDEN_MASTER_KEY 或密文损坏）；请重新填写'
                  : editing && editing.has_password
                    ? '已配置密码；留空表示不修改，填新值即覆盖'
                    : '密码加密存入平台库；需提工单的数据源请配可写账号'
              }
              style={{ flex: 1 }}
            >
              <Input.Password
                placeholder={
                  editing && editing.password_undecryptable
                    ? '必须重新填写'
                    : editing && editing.has_password
                      ? '留空则保留原密码'
                      : '请输入密码'
                }
                // 关掉浏览器的自动填充/自动保存提示：
                // 编辑时这里刻意留空，浏览器若自动填入旧值会被当成「改了密码」。
                autoComplete="off"
              />
            </Form.Item>
          </Space>

          {/* 认证库只对 MongoDB 有意义：账号归属于某个库，
              用错库会在服务端表现成「认证失败」，而密码其实是对的。
              其他类型不渲染，避免多出一个看不懂的字段。 */}
          {currentType === 'mongodb' ? (
            <Form.Item
              name="auth_source"
              label="认证库（authSource）"
              extra="留空按 admin 认证（与 mongosh 一致）。账号建在业务库的专属用户，请填该库名。"
              style={{ maxWidth: 360 }}
            >
              <Input placeholder="留空 = admin" autoComplete="off" />
            </Form.Item>
          ) : null}

          {/* 高级参数默认折叠：只在连不上云实例或副本集时才需要动，
              常驻会让人误以为必填。 */}
          {advancedFields.length > 0 ? (
            <Collapse
              ghost
              style={{ marginBottom: 8 }}
              items={[
                {
                  key: 'advanced',
                  label: (
                    <Text style={{ fontSize: 13 }}>
                      高级连接参数
                      <Text type="secondary" style={{ fontSize: 12, marginLeft: 8 }}>
                        云实例 / 副本集 / TLS 通常需要
                      </Text>
                    </Text>
                  ),
                  children: (
                    <Space direction="vertical" style={{ width: '100%' }}>
                      {advancedFields.map((f) => (
                        <Form.Item
                          key={f.key}
                          name={['options', f.key]}
                          label={f.label}
                          style={{ marginBottom: 12 }}
                        >
                          {f.options ? (
                            <Select
                              allowClear
                              placeholder={f.placeholder}
                              options={f.options}
                              style={{ maxWidth: 340 }}
                            />
                          ) : (
                            <Input placeholder={f.placeholder} style={{ maxWidth: 340 }} />
                          )}
                        </Form.Item>
                      ))}
                    </Space>
                  ),
                },
              ]}
            />
          ) : null}

          {testResult ? (
            <Alert
              style={{ marginBottom: 16 }}
              type={testResult.ok ? 'success' : 'error'}
              showIcon
              closable
              onClose={() => setTestResult(null)}
              message={testResult.ok ? '连接成功' : '连接失败'}
              description={
                <Space direction="vertical" size={0}>
                  {testResult.ok ? null : <Text>{testResult.message}</Text>}
                  {testResult.ok && testResult.elapsed_ms !== undefined ? (
                    <Text type="secondary" style={{ fontSize: 12 }}>
                      耗时 {testResult.elapsed_ms} ms
                    </Text>
                  ) : null}
                </Space>
              }
            />
          ) : null}

          <Form.Item name="description" label="描述">
            <Input.TextArea rows={2} placeholder="给开发者看的说明，会显示在「申请授权」页" />
          </Form.Item>

          <Divider orientation="left" plain>
            可申请配置
          </Divider>

          <Space size="large" align="start">
            <Form.Item
              name="apply_enabled"
              label="开放申请"
              valuePropName="checked"
              extra="关闭后开发者无法在「申请授权」页看到该数据源"
            >
              <Switch />
            </Form.Item>
            <Form.Item
              name="open_query"
              label="免申请查询"
              valuePropName="checked"
              extra="开启后所有开发者无需申请即可查询该数据源（含提交变更工单与导出）"
            >
              <Switch />
            </Form.Item>
            <Form.Item
              name="max_apply_days"
              label="最长申请天数"
              rules={[{ required: true, message: '请设置天数' }]}
            >
              <InputNumber min={1} max={365} addonAfter="天" />
            </Form.Item>
          </Space>

          {/* 范围不再需要填写：授权粒度是「数据源 + 库」，开放申请即可申请
              其下任意库表。这里明确写出来，避免管理员以为漏填了配置项。 */}
          <Alert
            type="info"
            showIcon
            message="可申请范围：全部库表"
            description="开放申请后，开发者即可申请该数据源下的任意库；拿到授权就能查询该库下的所有表，无需逐库逐表配置。"
          />
        </Form>
      </Modal>
    </Card>
  )
}

