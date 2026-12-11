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
  Switch,
  Tag,
  Typography,
} from 'antd'
import { SyncOutlined } from '@ant-design/icons'
import dayjs from 'dayjs'
import {
  getDingTalkLoginSettings,
  saveDingTalkLoginSettings,
  syncDingTalkNow,
} from '@/api/client'
import type { DingTalkLoginSettings } from '@/api/types'

const { Text, Paragraph } = Typography

/**
 * 钉钉扫码登录配置（/settings/dingtalk，仅超级管理员）。
 *
 * 与「消息通知」同一套约定，改之前先看：
 *
 * 1. **凭据不回显**。app_key / app_secret 的输入框永远是空的，只用
 *    has_app_key / has_app_secret 显示「已配置」。不打码显示：一段 `ding***`
 *    既不能核对也不能复制，只会诱使人误以为能编辑。
 * 2. **留空 = 不修改**。所以「清空」必须是显式的破坏性动作（单独按钮 + Popconfirm），
 *    而不是「把输入框删光后保存」——后者与「不修改」在请求里无法区分。
 * 3. **能自己验证**。凭据、通讯录权限、回调地址这三样只有真跑一次才知道对不对，
 *    所以「立即同步」与「保存」并列：它会真的去拉一遍在职名单。
 *
 * 权限只给超管（后端 requireSuperAdminMiddleware）：这对凭据能直接换取企业成员身份，
 * 比群机器人 webhook 更敏感。
 */
export default function DingTalkLoginSettingsPage() {
  const [cfg, setCfg] = useState<DingTalkLoginSettings | null>(null)
  const [loading, setLoading] = useState(false)
  const [saving, setSaving] = useState(false)
  const [syncing, setSyncing] = useState(false)
  const [form] = Form.useForm<{
    enabled: boolean
    app_key: string
    app_secret: string
    redirect_uri: string
    sync_enabled: boolean
    sync_hour: number
  }>()

  const load = useCallback(async () => {
    setLoading(true)
    try {
      const c = await getDingTalkLoginSettings()
      setCfg(c)
      // 凭据字段恒为空：后端不回显，这里也不保留上一次输入
      form.setFieldsValue({
        enabled: c.enabled,
        app_key: '',
        app_secret: '',
        redirect_uri: c.redirect_uri,
        sync_enabled: c.sync_enabled,
        sync_hour: c.sync_hour,
      })
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setLoading(false)
    }
  }, [form])

  useEffect(() => {
    void load()
  }, [load])

  const save = async () => {
    const v = await form.validateFields()
    setSaving(true)
    try {
      const next = await saveDingTalkLoginSettings({
        enabled: v.enabled,
        // 凭据：留空 = 不修改（输入框永远为空）
        app_key: v.app_key?.trim() || undefined,
        app_secret: v.app_secret?.trim() || undefined,
        // 回调地址：**总是传字符串**，删空就是清空。
        // 不能写 `|| undefined`——那样「删空想清掉」的请求里根本没有这个字段，
        // 后端按「不修改」处理，界面却显示已清空，管理员被静默误导。
        redirect_uri: v.redirect_uri?.trim() ?? '',
        sync_enabled: v.sync_enabled,
        sync_hour: v.sync_hour ?? 0,
      })
      setCfg(next)
      form.setFieldsValue({ app_key: '', app_secret: '' })
      if (next.enabled && !next.active) {
        message.warning('已保存，但凭据或回调地址不完整，扫码登录仍然不可用')
      } else {
        message.success('已保存，立即生效（凭据出于安全不回显，输入框已清空）')
      }
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setSaving(false)
    }
  }

  const sync = async () => {
    setSyncing(true)
    try {
      const r = await syncDingTalkNow()
      message.success(`同步完成，本次停用 ${r.disabled} 个已离职的账号`)
      await load()
    } catch (e) {
      // 失败原因来自钉钉（凭据错 / 通讯录权限没开 / 名单异常），
      // 是管理员当下唯一能据此修配置的东西。用 Modal 而不是 toast：
      // 这段文字往往要照着去钉钉后台逐项核对，几秒就消失不够用。
      Modal.error({
        title: '离职同步没有执行',
        width: 560,
        content: <Text copyable style={{ whiteSpace: 'pre-wrap' }}>{(e as Error).message}</Text>,
      })
    } finally {
      setSyncing(false)
    }
  }

  const clear = async () => {
    setSaving(true)
    try {
      const next = await saveDingTalkLoginSettings({
        enabled: false,
        redirect_uri: cfg?.redirect_uri ?? '',
        sync_enabled: false,
        sync_hour: cfg?.sync_hour ?? 0,
        clear: true,
      })
      setCfg(next)
      form.setFieldsValue({ enabled: false, app_key: '', app_secret: '' })
      message.success('已清空凭据并关闭扫码登录（密码登录不受影响）')
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setSaving(false)
    }
  }

  return (
    <Card title="钉钉扫码登录" loading={loading}>
      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 16 }}
        message="组织架构内的成员扫码即可登录，首次登录自动建号"
        description={
          <span>
            账号名是钉钉手机号，角色固定为开发者。平台侧<Text strong>不需要维护白名单</Text>；
            员工离职后由每天的定时同步把账号置为停用（最长 24 小时窗口）。
          </span>
        }
      />

      {cfg && (
        <Descriptions size="small" column={3} style={{ marginBottom: 16 }}>
          <Descriptions.Item label="当前状态">
            {cfg.active ? <Tag color="green">可扫码登录</Tag> : <Tag>不可用</Tag>}
          </Descriptions.Item>
          <Descriptions.Item label="AppKey">
            {cfg.has_app_key ? <Tag color="blue">已配置</Tag> : <Tag>未配置</Tag>}
          </Descriptions.Item>
          <Descriptions.Item label="AppSecret">
            {cfg.has_app_secret ? <Tag color="blue">已配置</Tag> : <Tag>未配置</Tag>}
          </Descriptions.Item>
          <Descriptions.Item label="上次同步" span={3}>
            {cfg.last_sync_at ? (
              <span>
                {dayjs(cfg.last_sync_at).format('YYYY-MM-DD HH:mm:ss')}
                <Text type="secondary">（当时在职 {cfg.last_sync_count} 人）</Text>
              </span>
            ) : (
              <Text type="secondary">从未成功同步</Text>
            )}
          </Descriptions.Item>
        </Descriptions>
      )}

      <Form form={form} layout="vertical" style={{ maxWidth: 720 }}>
        <Form.Item
          name="enabled"
          label="启用扫码登录"
          valuePropName="checked"
          extra="关闭后登录页的扫码入口仍然在，但点击会提示未启用；已保存的凭据保留。密码登录始终可用。"
        >
          <Switch />
        </Form.Item>

        <Form.Item
          name="app_key"
          label="AppKey"
          extra={
            cfg?.has_app_key
              ? '已配置（出于安全不回显）。留空表示不修改；要更换请直接填新的。'
              : '钉钉开放平台 → 应用详情 → 凭证与基础信息。'
          }
        >
          <Input.Password
            autoComplete="off"
            placeholder={cfg?.has_app_key ? '已配置，留空则不修改' : 'ding...'}
          />
        </Form.Item>

        <Form.Item
          name="app_secret"
          label="AppSecret"
          extra={
            cfg?.has_app_secret
              ? '已配置（出于安全不回显）。留空表示不修改。'
              : '与 AppKey 同页。这对凭据能直接换取企业成员身份，请按密钥级别保管。'
          }
        >
          <Input.Password
            autoComplete="off"
            placeholder={cfg?.has_app_secret ? '已配置，留空则不修改' : 'AppSecret'}
          />
        </Form.Item>

        <Form.Item
          name="redirect_uri"
          label="回调地址"
          extra="必须与钉钉后台「安全设置 → 回调域名 / 重定向 URL」里填的完全一致，形如 https://datawarden.example.com/login/dingtalk/callback。填错的表现是每次扫码都在钉钉页报参数错误。"
        >
          <Input placeholder="https://datawarden.example.com/login/dingtalk/callback" />
        </Form.Item>

        <Form.Item
          name="sync_enabled"
          label="每天同步离职状态"
          valuePropName="checked"
          extra="开启后每天在下面的小时拉一次钉钉在职名单，离职的账号置为停用。拉取失败、名单为空、或人数比上次骤降一半以上时，本次不做任何改动（防止凭据或权限异常导致全员被停用）。"
        >
          <Switch />
        </Form.Item>

        <Form.Item
          name="sync_hour"
          label="同步时间（小时）"
          extra="0 到 23 的整数，按服务器本地时间。"
        >
          <InputNumber min={0} max={23} precision={0} style={{ width: 120 }} />
        </Form.Item>

        <Space wrap>
          <Button type="primary" loading={saving} onClick={() => void save()}>
            保存
          </Button>
          <Button icon={<SyncOutlined />} loading={syncing} onClick={() => void sync()}>
            立即同步离职状态
          </Button>
          {(cfg?.has_app_key || cfg?.has_app_secret) && (
            <Popconfirm
              title="清空钉钉凭据？"
              description="清空后扫码登录会关闭，需要重新填写 AppKey / AppSecret 才能恢复。密码登录不受影响。"
              okButtonProps={{ danger: true }}
              okText="清空"
              onConfirm={() => void clear()}
            >
              <Button danger type="text">
                清空凭据
              </Button>
            </Popconfirm>
          )}
        </Space>
      </Form>

      <Paragraph type="secondary" style={{ marginTop: 24, marginBottom: 0 }}>
        凭据以明文保存在平台元数据库中（与数据源密码、通知机器人同一口径），
        因此元数据库的读权限与备份加密必须按此约束管理。
      </Paragraph>
    </Card>
  )
}
