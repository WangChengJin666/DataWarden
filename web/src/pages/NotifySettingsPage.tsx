import { useCallback, useEffect, useState } from 'react'
import {
  Alert,
  Button,
  Card,
  Descriptions,
  Form,
  Input,
  message,
  Modal,
  Popconfirm,
  Space,
  Switch,
  Tag,
  Typography,
} from 'antd'
import { SendOutlined } from '@ant-design/icons'
import dayjs from 'dayjs'
import { getNotifyConfig, saveNotifyConfig, testNotifyConfig } from '@/api/client'
import type { NotifyConfig } from '@/api/types'

const { Text, Link: TLink } = Typography

/**
 * 消息通知设置（/settings/notify，仅超级管理员）。
 *
 * 页面设计的三条约束，改动前先看：
 *
 * 1. **凭据不回显**。webhook 与加签密钥的输入框永远是空的，占位符显示
 *    「已配置」/「未配置」。之所以不显示打码后的值：一段 `https://oapi.***`
 *    既不能核对也不能复制，只会诱使人误以为能编辑。
 * 2. **留空 = 不修改**。后端按这个语义实现（与数据源密码同约定）。
 *    因此「清空」必须是一个显式的破坏性动作，单独一个按钮 + Popconfirm，
 *    而不是「把输入框删光后保存」——后者与「不修改」在请求里无法区分。
 * 3. **保存后要能自己验证**。配置对不对只有真发一条才知道（签名、关键词、
 *    机器人是否还在群里），所以「发送测试」和「保存」是并列的两个按钮。
 */
export default function NotifySettingsPage() {
  const [cfg, setCfg] = useState<NotifyConfig | null>(null)
  const [loading, setLoading] = useState(false)
  const [saving, setSaving] = useState(false)
  const [testing, setTesting] = useState(false)
  const [form] = Form.useForm<{ enabled: boolean; webhook: string; secret: string; base_url: string }>()

  const load = useCallback(async () => {
    setLoading(true)
    try {
      const c = await getNotifyConfig()
      setCfg(c)
      // 凭据字段恒为空：后端不回显，这里也不保留上一次输入
      form.setFieldsValue({ enabled: c.enabled, webhook: '', secret: '', base_url: c.base_url })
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
      const next = await saveNotifyConfig({
        enabled: v.enabled,
        // 凭据：留空 = 不修改（后端就是这么约定的，输入框永远为空）
        webhook: v.webhook?.trim() || undefined,
        secret: v.secret?.trim() || undefined,
        // 对外地址：**总是传字符串**，删空就是清空。
        // 这里不能写 `|| undefined`——那样「删空想清掉地址」的请求里根本没有
        // 这个字段，后端按「不修改」处理，界面却显示已清空，用户被静默误导。
        base_url: v.base_url?.trim() ?? '',
      })
      setCfg(next)
      // 凭据输入框清空是安全设计（永不回显）；但用户刚填完就看到输入框空了，
      // 容易以为没保存上，所以提示里点明这一点。
      form.setFieldsValue({ webhook: '', secret: '' })
      if (next.enabled && !next.has_webhook) {
        message.warning('已保存，但没有填机器人地址，通知不会发送')
      } else {
        message.success('已保存，立即生效（机器人凭据出于安全不回显，输入框已清空）')
      }
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setSaving(false)
    }
  }

  const test = async () => {
    const v = form.getFieldsValue()
    setTesting(true)
    try {
      await testNotifyConfig({ webhook: v.webhook?.trim() || undefined, secret: v.secret?.trim() || undefined })
      message.success('测试消息已发送，去群里看看')
    } catch (e) {
      // 失败原因来自钉钉（签名不匹配 / 关键词不通过 / IP 不在白名单），
      // 是管理员当下唯一能据此修配置的东西。用 Modal 而不是 message.error：
      // toast 几秒就消失，而这段文字往往要照着去钉钉后台逐项核对。
      // 也不用 window.alert——内嵌预览里会被拦，且样式与整体不一致。
      Modal.error({
        title: '测试消息发送失败',
        width: 560,
        content: <Text copyable style={{ whiteSpace: 'pre-wrap' }}>{(e as Error).message}</Text>,
      })
    } finally {
      setTesting(false)
    }
  }

  const clear = async () => {
    setSaving(true)
    try {
      const next = await saveNotifyConfig({ enabled: false, clear: true })
      setCfg(next)
      form.setFieldsValue({ enabled: false, webhook: '', secret: '', base_url: next.base_url })
      message.success('已清空机器人凭据并关闭通知（平台对外地址保留，可单独修改）')
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setSaving(false)
    }
  }

  return (
    <Card title="消息通知" loading={loading}>
      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 16 }}
        message="授权申请与数据变更工单的关键事件会推到这个钉钉群"
        description={
          <span>
            消息里只有单据号、数据源、目标库与一个详情链接，<Text strong>不含 SQL 与变更说明</Text>。
            机器人建议在钉钉侧开启「加签」，并把密钥填在下面。
          </span>
        }
      />

      {cfg && (
        <Descriptions size="small" column={3} style={{ marginBottom: 16 }}>
          <Descriptions.Item label="当前状态">
            {cfg.active ? <Tag color="green">会发送</Tag> : <Tag>不发送</Tag>}
          </Descriptions.Item>
          <Descriptions.Item label="机器人">
            {cfg.has_webhook ? <Tag color="blue">已配置</Tag> : <Tag>未配置</Tag>}
          </Descriptions.Item>
          <Descriptions.Item label="加签">
            {cfg.has_secret ? <Tag color="blue">已配置</Tag> : <Text type="secondary">未开启</Text>}
          </Descriptions.Item>
          {cfg.updated_at && (
            <Descriptions.Item label="最后修改" span={3}>
              {dayjs(cfg.updated_at).format('YYYY-MM-DD HH:mm:ss')}
            </Descriptions.Item>
          )}
        </Descriptions>
      )}

      <Form form={form} layout="vertical" style={{ maxWidth: 720 }}>
        <Form.Item
          name="enabled"
          label="启用通知"
          valuePropName="checked"
          extra="关闭后不再发送任何消息，已保存的凭据保留。"
        >
          <Switch />
        </Form.Item>

        <Form.Item
          name="webhook"
          label="钉钉机器人 Webhook"
          extra={
            cfg?.has_webhook
              ? '已配置（出于安全不回显）。留空表示不修改；要更换请直接填新的完整地址。'
              : '在钉钉群 → 群设置 → 智能群助手 → 添加机器人 → 自定义，复制 Webhook 完整地址。'
          }
        >
          <Input.Password
            autoComplete="off"
            placeholder={cfg?.has_webhook ? '已配置，留空则不修改' : 'https://oapi.dingtalk.com/robot/send?access_token=...'}
          />
        </Form.Item>

        <Form.Item
          name="secret"
          label="加签密钥"
          extra={
            cfg?.has_secret
              ? '已配置（出于安全不回显）。留空表示不修改。'
              : '机器人安全设置选「加签」时才有，形如 SEC 开头。用 IP 白名单方式时可以不填。'
          }
        >
          <Input.Password
            autoComplete="off"
            placeholder={cfg?.has_secret ? '已配置，留空则不修改' : 'SEC...'}
          />
        </Form.Item>

        <Form.Item
          name="base_url"
          label="平台对外地址"
          extra="用于拼通知里的「查看详情」链接，例如 https://datawarden.example.com。删空后保存＝通知不带链接（通知照发）。"
        >
          <Input placeholder="https://datawarden.example.com" />
        </Form.Item>

        <Space wrap>
          <Button type="primary" loading={saving} onClick={() => void save()}>
            保存
          </Button>
          <Button icon={<SendOutlined />} loading={testing} onClick={() => void test()}>
            发送测试消息
          </Button>
          {cfg?.has_webhook && (
            <Popconfirm
              title="清空机器人凭据？"
              description="清空后通知会关闭，需要重新填写 Webhook 才能恢复。平台对外地址不会被清空。"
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

      <Typography.Paragraph type="secondary" style={{ marginTop: 24, marginBottom: 0 }}>
        机器人凭据以明文保存在平台元数据库中（与数据源密码同一口径），
        因此元数据库的读权限与备份加密必须按此约束管理。详见
        <TLink href="https://github.com/opensourceprj/DataWarden/blob/main/SECURITY.md" target="_blank">
          {' '}
          SECURITY.md{' '}
        </TLink>
        。
      </Typography.Paragraph>
    </Card>
  )
}
