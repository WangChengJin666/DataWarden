import { useEffect, useRef, useState } from 'react'
import { Button, Card, Form, Input, Result, Spin, Typography, message } from 'antd'
import { LockOutlined } from '@ant-design/icons'
import { Link, useNavigate, useSearchParams } from 'react-router-dom'
import { loginWithDingTalk, setInitialPassword } from '@/api/client'

const { Text } = Typography

/**
 * 钉钉扫码回调页（/login/dingtalk/callback，公开路由）。
 *
 * 钉钉带 `code` 与 `state` 回到这里，本页负责把它们换成平台令牌。
 *
 * 三个必须知道的约束：
 *
 * 1. **只能提交一次**。state 是一次性的（后端 `DELETE … RETURNING`），
 *    React 18 的 StrictMode 在开发环境会把 effect 跑两遍——第二次必然拿到
 *    「二维码已失效」，用户看到的是「刚扫完就失败」。所以用 ref 把提交锁死。
 * 2. **失败不能停在空白页**。扫码失败有五六种原因（state 过期、钉钉拒绝、
 *    手机号已被别人绑定、账号停用……），每种都要给出后端的中文原文与
 *    「返回登录页」的下一步，而不是一句「登录失败」。
 * 3. **设密码是引导不是拦路**。钉钉建出来的账号默认没有密码（库里是哨兵哈希），
 *    不设也能继续用钉钉登录；设了才能用「用户名 + 密码」登录。
 *    所以弹窗可以取消，取消后照常进系统。
 */
export default function LoginDingTalkCallbackPage() {
  const [params] = useSearchParams()
  const nav = useNavigate()
  const started = useRef(false)
  const [error, setError] = useState<string | null>(null)
  const [needPassword, setNeedPassword] = useState(false)
  const [saving, setSaving] = useState(false)
  const [form] = Form.useForm<{ password: string; confirm: string }>()

  const code = params.get('code') ?? ''
  const state = params.get('state') ?? ''

  useEffect(() => {
    if (started.current) return
    started.current = true

    if (!code || !state) {
      setError('缺少授权码或登录状态，请回到登录页重新扫码')
      return
    }

    void (async () => {
      try {
        const res = await loginWithDingTalk(code, state)
        if (res.need_set_password) {
          setNeedPassword(true)
          return
        }
        message.success('登录成功')
        nav('/datasources', { replace: true })
      } catch (e) {
        setError((e as Error).message)
      }
    })()
  }, [code, state, nav])

  const save = async () => {
    const v = await form.validateFields()
    setSaving(true)
    try {
      await setInitialPassword(v.password)
      message.success('密码已设置，之后可以用手机号 + 密码登录')
      nav('/datasources', { replace: true })
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setSaving(false)
    }
  }

  if (error) {
    return (
      <div style={{ minHeight: '100vh', display: 'flex', alignItems: 'center', justifyContent: 'center', background: '#f0f2f5' }}>
        <Card style={{ width: 460 }}>
          <Result
            status="warning"
            title="钉钉登录没有完成"
            subTitle={error}
            extra={[
              <Link key="back" to="/login">
                <Button type="primary">返回登录页</Button>
              </Link>,
            ]}
          />
        </Card>
      </div>
    )
  }

  if (needPassword) {
    return (
      <div style={{ minHeight: '100vh', display: 'flex', alignItems: 'center', justifyContent: 'center', background: '#f0f2f5' }}>
        <Card style={{ width: 420 }} title="设置登录密码">
          <Text type="secondary">
            你的账号已由钉钉验证并创建，账号名是钉钉手机号。设置密码后可以脱离钉钉登录；
            现在不设也可以继续使用扫码登录。
          </Text>
          <Form form={form} layout="vertical" style={{ marginTop: 16 }} autoComplete="off">
            <Form.Item
              name="password"
              label="密码"
              rules={[
                { required: true, message: '请输入密码' },
                { min: 8, message: '密码至少 8 个字符' },
                { max: 72, message: '密码不能超过 72 个字符' },
                // 后端会拒绝首尾带空白的密码（复制粘贴很容易带上尾随空格），
                // 这里提前拦，避免用户「明明照着填了却登不进去」。
                {
                  validator: (_r, v: string | undefined) =>
                    v && v.trim() !== v ? Promise.reject(new Error('密码首尾不能有空白字符')) : Promise.resolve(),
                },
              ]}
            >
              <Input.Password prefix={<LockOutlined />} placeholder="至少 8 个字符" size="large" />
            </Form.Item>
            <Form.Item
              name="confirm"
              label="确认密码"
              dependencies={['password']}
              rules={[
                { required: true, message: '请再输入一次密码' },
                ({ getFieldValue }) => ({
                  validator: (_r, v: string | undefined) =>
                    !v || v === getFieldValue('password')
                      ? Promise.resolve()
                      : Promise.reject(new Error('两次输入的密码不一致')),
                }),
              ]}
            >
              <Input.Password prefix={<LockOutlined />} placeholder="再输入一次" size="large" />
            </Form.Item>
            <Button type="primary" block size="large" loading={saving} onClick={() => void save()}>
              保存并进入系统
            </Button>
            <Button type="text" block style={{ marginTop: 8 }} onClick={() => nav('/datasources', { replace: true })}>
              稍后再设
            </Button>
          </Form>
        </Card>
      </div>
    )
  }

  return (
    <div style={{ minHeight: '100vh', display: 'flex', alignItems: 'center', justifyContent: 'center', background: '#f0f2f5' }}>
      <Spin size="large" tip="正在登录…">
        <div style={{ width: 200, height: 120 }} />
      </Spin>
    </div>
  )
}
