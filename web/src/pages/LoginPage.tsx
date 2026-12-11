import { useState } from 'react'
import { Button, Card, Divider, Form, Input, message, Typography } from 'antd'
import { LockOutlined, QrcodeOutlined, UserOutlined } from '@ant-design/icons'
import { useNavigate } from 'react-router-dom'
import { getDingTalkLoginConfig, login } from '@/api/client'
import { reportError } from '@/api/reportError'

const { Title, Text } = Typography

export default function LoginPage() {
  const [loading, setLoading] = useState(false)
  const [dingLoading, setDingLoading] = useState(false)
  const nav = useNavigate()

  const onFinish = async (values: { username: string; password: string }) => {
    setLoading(true)
    try {
      await login(values.username, values.password)
      message.success('登录成功')
      nav('/datasources', { replace: true })
    } catch (e) {
      reportError(e)
    } finally {
      setLoading(false)
    }
  }

  /**
   * 跳去钉钉授权页扫码。
   *
   * **点击那一刻**才取配置：state 是一次性的（库里 5 分钟过期、回调即删），
   * 页面挂载时取一份放着，用户隔几分钟再点就必然失效，只能看到「二维码已失效」。
   *
   * 拿不到配置时只提示、不跳转：这个接口只是登录页的一个可选入口，
   * 它挂了不该挡住下面的密码登录。
   */
  const startDingTalk = async () => {
    setDingLoading(true)
    try {
      const cfg = await getDingTalkLoginConfig()
      if (!cfg.enabled || !cfg.authorize_url) {
        message.warning('钉钉扫码登录未启用，请使用用户名密码登录')
        return
      }
      // 整页跳转而不是新开窗口：回调要回到本应用的 /login/dingtalk/callback，
      // 新窗口会让用户对着两个登录页，分不清哪个才是真的。
      location.href = cfg.authorize_url
    } catch (e) {
      reportError(e)
    } finally {
      setDingLoading(false)
    }
  }

  return (
    <div
      style={{
        minHeight: '100vh',
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'center',
        background: '#f0f2f5',
      }}
    >
      <Card style={{ width: 400 }}>
        <div style={{ textAlign: 'center', marginBottom: 24 }}>
          <Title level={3} style={{ marginBottom: 4 }}>
            DataWarden
          </Title>
          <Text type="secondary">数据审计工单平台</Text>
        </div>
        <Form layout="vertical" onFinish={onFinish} autoComplete="off">
          <Form.Item
            name="username"
            rules={[{ required: true, message: '请输入用户名' }]}
          >
            <Input prefix={<UserOutlined />} placeholder="用户名" size="large" />
          </Form.Item>
          <Form.Item
            name="password"
            rules={[{ required: true, message: '请输入密码' }]}
          >
            <Input.Password prefix={<LockOutlined />} placeholder="密码" size="large" />
          </Form.Item>
          <Button type="primary" htmlType="submit" block size="large" loading={loading}>
            登录
          </Button>
        </Form>

        {/*
          扫码入口**不按配置隐藏**：后端未启用时按钮仍然在，点了给一句明确的话。
          隐藏掉反而更糟——组织里有人被告知「用钉钉扫码登录」，却找不到入口，
          只会以为账号出了问题，而不是「平台还没开这个功能」。
        */}
        <Divider plain style={{ margin: '16px 0' }}>
          <Text type="secondary" style={{ fontSize: 12 }}>
            或
          </Text>
        </Divider>
        <Button
          block
          size="large"
          icon={<QrcodeOutlined />}
          loading={dingLoading}
          onClick={() => void startDingTalk()}
        >
          钉钉扫码登录
        </Button>
      </Card>
    </div>
  )
}
