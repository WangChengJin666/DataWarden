import { useEffect, useRef, useState } from 'react'
import { Button, Card, Form, Input, Result, Spin, Typography, message } from 'antd'
import { LockOutlined } from '@ant-design/icons'
import { Link, useNavigate, useSearchParams } from 'react-router-dom'
import { getCurrentUser, getToken, isPrivilegedRole, loginWithDingTalk, setInitialPassword } from '@/api/client'
import { reportError } from '@/api/reportError'

const { Text } = Typography

/**
 * 失败原因暂存键。
 *
 * 失败后地址栏里的 code / state 会被清掉（留着它们，按 F5 会拿同一个一次性
 * state 再换一次，得到的必然是「二维码已失效」）。但清掉之后刷新页面就只剩
 * 「缺少授权码」这一句毫无线索的话，真正的失败原因（钉钉拒绝 / 手机号已绑别人 /
 * 账号停用）被换掉了。存一份，刷新时优先读它，读完即删。
 */
const FAIL_KEY = 'dw_dingtalk_login_fail'

/**
 * 存因的保鲜期。
 *
 * 存因是给「失败后按 F5」用的：那时地址栏里的 code / state 已被清掉，只剩这一份
 * 原因。它**不能**无限期有效——否则上一次失败留下的原因会在下一次（毫无关系的）
 * 访问里被当成这次结论显示出来，把真实的「缺少授权码」盖掉。
 */
const FAIL_TTL_MS = 60_000

function rememberFailure(msg: string) {
  try {
    sessionStorage.setItem(FAIL_KEY, JSON.stringify({ at: Date.now(), msg }))
  } catch {
    /* 隐私模式下 sessionStorage 可能抛：存不了只是刷新后看不到原因，不影响本次提示 */
  }
}

/**
 * 读存因，**不删除**。
 *
 * 读后即删是错的：用户失败后按 F5 看到原因，再按一次 F5（或者 React 18 StrictMode
 * 把 effect 跑了两遍）原因就没了，页面退化成一句毫无线索的「缺少授权码」——
 * 而真正的失败原因（手机号已绑别人 / 账号停用）恰恰是用户要拿去问管理员的东西。
 * 存因的失效由两件事负责：TTL（见 FAIL_TTL_MS）与「下一次尝试开始时清掉」
 * （见 effect 里的 forgetFailure）。
 */
function peekFailure(): string | null {
  try {
    const raw = sessionStorage.getItem(FAIL_KEY)
    if (!raw) return null
    const p = JSON.parse(raw) as { at?: unknown; msg?: unknown }
    if (typeof p?.msg !== 'string' || typeof p?.at !== 'number') return null
    // 过期即视为没有：上一次失败留下的原因不该盖掉这一次的真实结论。
    if (Date.now() - p.at > FAIL_TTL_MS) return null
    return p.msg
  } catch {
    return null
  }
}

function forgetFailure() {
  try {
    sessionStorage.removeItem(FAIL_KEY)
  } catch {
    /* 同上 */
  }
}

/**
 * 把失败原因翻成给用户看的中文。
 *
 * axios 在「没有响应」时抛的是英文原文（`Network Error` / `timeout of 660000ms
 * exceeded`）。直接存进 sessionStorage 并在刷新后展示，等于给用户看一句英文报错
 * ——而这类失败恰恰是最常见的（网关超时、网络抖动）。
 */
function readableFailure(e: unknown): string {
  const msg = (e as Error)?.message ?? ''
  const code = (e as { code?: string })?.code
  if (code === 'ECONNABORTED' || code === 'ETIMEDOUT' || /timeout/i.test(msg)) {
    return '登录请求超时，钉钉登录没有完成，请回到登录页重新扫码'
  }
  if (code === 'ERR_NETWORK' || /network error/i.test(msg)) {
    return '网络异常，钉钉登录没有完成，请检查网络后重新扫码'
  }
  return msg || '钉钉登录失败，请回到登录页重新扫码'
}

/** 登录成功后的落点：开发者没有数据源管理页，硬跳过去只会被路由守卫弹回。 */
function homeOf(role: string): string {
  return isPrivilegedRole(role) ? '/datasources' : '/query'
}

/**
 * bcrypt 的硬限是 **72 字节**，不是 72 个字符。
 *
 * 前端按字符数卡上限，25 个汉字（25 字符 / 75 字节）会被放行，
 * 后端按字节卡住回 400——用户看到的是「明明没超长却不让设」。
 * 这里按 UTF-8 字节数判，与后端 validNewPassword 同一口径。
 */
function tooLongByBytes(v: string | undefined): boolean {
  return !!v && new TextEncoder().encode(v).length > 72
}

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
  // 按 code+state 去重，而不是一次性封死：React 18 StrictMode 在开发环境会把
  // effect 跑两遍（参数相同，第二次必须跳过），但参数真的变了（用户手工改了地址栏、
  // 或钉钉又带回来一组新的）时必须允许再来一次——用布尔 ref 会把第二次回调
  // 永远挡在「缺少授权码」上。
  const started = useRef('')
  const [error, setError] = useState<string | null>(null)
  const [needPassword, setNeedPassword] = useState(false)
  const [role, setRole] = useState('developer')
  const [saving, setSaving] = useState(false)
  const [form] = Form.useForm<{ password: string; confirm: string }>()

  const code = params.get('code') ?? ''
  const state = params.get('state') ?? ''

  useEffect(() => {
    const key = `${code}\u0000${state}`
    if (started.current === key) return
    started.current = key
    // 参数变了就是一次新的尝试：上一次的结论不能留在界面上。
    setError(null)
    setNeedPassword(false)

    // 参数齐了就是一次**新的**尝试：上一次失败留下的原因必须清掉，
    // 否则它会在这次尝试也失败时盖掉真正的结论。
    if (code && state) forgetFailure()

    if (!code || !state) {
      // **必须先读存因**：已登录用户扫码失败后按 F5，若先判「已登录就送回系统」，
      // 失败原因永远不会被读到，页面只会静默把人送回系统——用户看到的是
      // 「扫码没反应」，而真正的失败原因（手机号已绑别人 / 账号停用）被吞掉了。
      const saved = peekFailure()
      if (saved) {
        setError(saved)
        return
      }
      // 没有存因、且已经登录过：地址栏里没有 code / state（例如刷新后已被清掉）
      // 不是错误，直接送回系统。否则用户会对着一个其实没出错的页面看到
      // 「缺少授权码」，然后点「返回登录页」——把一次正常会话变成一次登出。
      const cur = getCurrentUser()
      if (getToken() && cur) {
        nav(homeOf(cur.role), { replace: true })
        return
      }
      setError('缺少授权码或登录状态，请回到登录页重新扫码')
      return
    }

    void (async () => {
      try {
        const res = await loginWithDingTalk(code, state)
        forgetFailure()
        setRole(res.role)
        // 一次性 state 已被后端消费，code 也不能复用：留在地址栏里，
        // 用户按 F5 会拿同一个 state 再换一次，得到的必然是「二维码已失效」，
        // 而他们刚登录成功——凭空制造一次失败。
        //
        // **必须沿用 window.history.state**：React Router 的 history 靠 state.idx
        // 记录栈位置，传 null 会把 idx 抹掉，之后 push 出来的 index 变成 NaN，
        // 「后退」行为随之错乱。
        window.history.replaceState(window.history.state, '', window.location.pathname)
        if (res.need_set_password) {
          setNeedPassword(true)
          return
        }
        message.success('登录成功')
        nav(homeOf(res.role), { replace: true })
      } catch (e) {
        // 失败也要清掉地址栏里的 code / state：留着它们，用户按 F5 会拿同一个
        // 一次性 state 再换一次，得到的必然是「二维码已失效」，
        // 把这次真正的失败原因（钉钉拒绝 / 手机号已绑别人 / 账号停用）盖掉。
        window.history.replaceState(window.history.state, '', window.location.pathname)
        const msg = readableFailure(e)
        rememberFailure(msg)
        setError(msg)
      }
    })()
  }, [code, state, nav])

  const save = async () => {
    // 校验单独一个 try：antd 5 的 validateFields 拒绝时抛出的是
    // {values, errorFields, outOfDate} 普通对象，**不是 Error**，
    // 落到下面那个 catch 里 (e as Error).message 是 undefined，
    // 结果是字段下已经有红字了，旁边还多弹一个空 toast。
    let v: { password: string; confirm: string }
    try {
      v = await form.validateFields()
    } catch {
      return // 校验失败，antd 已在字段下展示原因
    }
    setSaving(true)
    try {
      await setInitialPassword(v.password)
      message.success('密码已设置，之后可以用手机号 + 密码登录')
      nav(homeOf(role), { replace: true })
    } catch (e) {
      // 401 时拦截器已经清了会话（回调页在 /login 下不会自动跳转），
      // 卡片本身没有任何出口，用户会卡死在这一页。
      if (!getToken()) {
        message.error('登录已失效，请重新扫码')
        nav('/login', { replace: true })
        return
      }
      reportError(e)
    } finally {
      setSaving(false)
    }
  }

  if (error) {
    // 已登录的人扫码失败（最常见的是「想用另一个钉钉号扫一下」），卡片上必须留
    // 一个回系统的出口：只给「返回登录页」等于逼他先登出，而他的会话明明还有效。
    const cur = getCurrentUser()
    const backHome = getToken() && cur ? homeOf(cur.role) : null
    return (
      <div style={{ minHeight: '100vh', display: 'flex', alignItems: 'center', justifyContent: 'center', background: '#f0f2f5' }}>
        <Card style={{ width: 460 }}>
          <Result
            status="warning"
            title="钉钉登录没有完成"
            subTitle={error}
            extra={[
              backHome ? (
                <Button key="home" type="primary" onClick={() => nav(backHome, { replace: true })}>
                  返回系统
                </Button>
              ) : (
                <Link key="back" to="/login">
                  <Button type="primary">返回登录页</Button>
                </Link>
              ),
              // 已登录时两个出口都给：回系统是主路径，换账号登录是次路径。
              backHome ? (
                <Link key="back" to="/login">
                  <Button>返回登录页</Button>
                </Link>
              ) : null,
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
                // 上限按**字节**判：bcrypt 的硬限是 72 字节（见 tooLongByBytes）。
                // 不能用 antd 的 max: 72 —— 它数的是字符，25 个汉字会被放行。
                {
                  validator: (_r, v: string | undefined) =>
                    tooLongByBytes(v)
                      ? Promise.reject(new Error('密码过长：按 UTF-8 编码不能超过 72 字节（中文约 24 个字）'))
                      : Promise.resolve(),
                },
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
            <Button type="text" block style={{ marginTop: 8 }} onClick={() => nav(homeOf(role), { replace: true })}>
              稍后再设
            </Button>
            {/* 会话可能在填表期间失效（401 时拦截器已清 token）。卡片上必须留一个
                回登录页的出口，否则用户会卡死在这一页。 */}
            <Link to="/login">
              <Button type="text" block style={{ marginTop: 4 }} danger>
                不用钉钉登录，返回登录页
              </Button>
            </Link>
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
