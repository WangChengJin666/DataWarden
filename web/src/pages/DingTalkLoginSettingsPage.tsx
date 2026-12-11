import { useCallback, useEffect, useRef, useState } from 'react'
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
  resetDingTalkSyncBaseline,
  saveDingTalkLoginSettings,
  syncDingTalkNow,
} from '@/api/client'
import type { DingTalkLoginSettings } from '@/api/types'
import { reportError } from '@/api/reportError'
import {
  buildClearInput,
  buildSaveInput,
  type SettingsFormValues,
} from './dingtalkSettingsInput'

const { Text, Paragraph } = Typography

// 抽成常量：stale 与非 stale 两条分支原本各写了一遍，改文案时容易只改一处。
const INCOMPLETE_CREDENTIALS_WARNING = '已保存，但凭据或回调地址不完整，扫码登录仍然不可用'

/**
 * 带后端响应体的业务错误：失败时 body 里的「已停用人数」是既成事实，必须说出来。
 *
 * - code：axios 的网络错误码（ECONNABORTED / ERR_NETWORK），有它就说明**没有响应**。
 * - status：HTTP 状态码。409 = 后端明确拒绝；502 / 504 且没有 JSON body =
 *   网关 / 反代替后端回的，后端那一轮很可能照跑不误。
 * - data：后端自己的 JSON 响应体。**它在不在，是「后端有没有给结论」的唯一判据**。
 */
type SyncError = Error & {
  code?: string
  status?: number
  data?: { disabled?: number; active_count?: number }
}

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
  const [loadErr, setLoadErr] = useState<string | null>(null)
  const [loading, setLoading] = useState(false)
  // refreshing 与 loading 必须分开：
  // `<Card loading>` 会把整张卡片换成骨架屏，**卸载并重挂整张表单**，
  // 管理员正在改、还没保存的输入会直接消失。「刷新状态」只更新展示用的 cfg，
  // 绝不能复用 loading。
  const [refreshing, setRefreshing] = useState(false)
  // formReady 只在**表单真的被后端数据回填过**之后为真，且一旦为真就不再变回 false。
  //
  // 不能拿 `cfg != null` 当这个判据：refreshState 只更新展示用的 cfg、不回填表单，
  // 首次加载失败之后点一下「刷新状态」就会让 cfg 有值、按钮解禁，
  // 而此时表单仍是空的——保存会把「启用」关掉、把回调地址清空，
  // 一次读失败变成一次静默的配置破坏。
  const [formReady, setFormReady] = useState(false)
  // formReadyRef 是 formReady 的同步镜像，专门给 load() 的 catch 用。
  //
  // catch 里读到的是**发起时**的闭包值，而判断「更新的那次有没有成功回填表单」
  // 需要此刻的最新值；setState 是异步的，state 在 catch 里不可靠。
  const formReadyRef = useRef(false)
  const [saving, setSaving] = useState(false)
  const [clearing, setClearing] = useState(false)
  const [syncing, setSyncing] = useState(false)
  const [resetting, setResetting] = useState(false)
  const [form] = Form.useForm<SettingsFormValues>()

  // cfgSeq 给「谁最后发起读 / 写 cfg」定序。
  //
  // 「刷新状态」刻意不进 busy（否则管理员按完保存就看不到后台状态），于是它与
  // 保存 / 同步 / 重置是两条互不阻塞的路径，响应可能**乱序到达**：刷新先发出、
  // 管理员随后点了保存，保存先回、刷新后回，界面就被旧值盖回去——管理员看到的是
  // 「我明明保存了，怎么又变回去了」，而库里其实是新的。
  //
  // 规则：任何一次操作开始前自增，响应回来时令牌已变就整段丢弃（连同成功提示）。
  const cfgSeq = useRef(0)

  // loadSeq 只给 load() 用，与 cfgSeq 分开。
  //
  // `loading` 只有 load() 会置 / 清，而 cfgSeq 被**所有**操作共享（refreshState /
  // save / sync / resetBaseline / clear 都会自增）。若用 cfgSeq 守 `finally`，
  // 会造出永久骨架屏：首次 load 失败 → 点「刷新状态」成功（cfg 有值、
  // loadErr 刻意不清）→ 点「重新加载」（loading=true）→ 点「立即同步」或
  // 「重置同步基线」（这两个按钮的 disabled 是 `!cfg || busy`，**没有 loading**，
  // 且都会 ++cfgSeq）→ 这次 load 变 stale → finally 不再清 loading →
  // `<Card loading>` 把整张卡片换成骨架屏，连「重新加载」都被卸载，只能整页刷新。
  //
  // ⚠ **勘误（上一批把严重度写高了）**：上面那条序列在当前实现里**不可达**。
  // antd 的 `<Card loading>` 是用 Skeleton **替换** children
  // （node_modules/antd/lib/card/Card.js：`loading ? loadingBlock : children`），
  // 而本页面所有按钮（「重新加载」「刷新状态」「立即同步」「重置同步基线」
  // 「保存」「清空凭据」）全在这张卡片里——load 在飞时它们已被卸载，
  // 管理员点不到，所以「load 飞行中又有人 ++cfgSeq」这条前提无法由 UI 触发。
  //
  // 也就是说：这是一条**潜在 / 理论**缺陷，不是线上可复现的 bug。改用 loadSeq
  // 仍然是对的（不依赖「按钮恰好被 Skeleton 挡住」这个实现细节），但
  // **下一轮复核不要按「线上可复现」去补组件测试**——vitest 没有 jsdom，
  // 这块本来也渲染不了。
  const loadSeq = useRef(0)

  // 三个写按钮任一在跑时，其余全部禁用：并发写会互相覆盖
  // （保存与清空发的都是完整表单，后写的赢，管理员看到的是「我明明改了」）。
  const busy = saving || clearing || syncing || resetting

  const load = useCallback(async () => {
    const my = ++cfgSeq.current
    const myLoad = ++loadSeq.current
    setLoading(true)
    try {
      const c = await getDingTalkLoginSettings()
      if (my !== cfgSeq.current) {
        // stale 成功同样**不能整段丢弃**：更新的操作（StrictMode 的第二次 load、
        // refreshState、某个写操作）已经在路上或已完成，而这次读恰恰是**唯一会回填
        // 表单**的那条路径。丢弃的终态是死界面——表单没回填（formReady 为假、
        // 保存与清空全灰），loadErr 仍是 null，唯一的恢复入口「重新加载」不渲染。
        // 用 functional update：更新的那次可能**已经给出真实失败原因**（StrictMode
        // 双跑、两次都失败时 #2 先失败先置 loadErr），无条件覆盖会把后端原因
        // （如「仅超级管理员可用」）整段抹掉，管理员只看到一句「被打断」，
        // 重试也是白试。
        if (!formReadyRef.current) {
          setLoadErr((prev) => prev ?? '配置读取被更新的操作打断，请点「重新加载」')
        }
        return
      }
      setCfg(c)
      setLoadErr(null)
      // 凭据字段恒为空：后端不回显，这里也不保留上一次输入
      form.setFieldsValue({
        enabled: c.enabled,
        app_key: '',
        app_secret: '',
        redirect_uri: c.redirect_uri,
        sync_enabled: c.sync_enabled,
        sync_hour: c.sync_hour,
      })
      // 只有走到这里，表单里的值才真的来自后端（见 formReady 的注释）。
      formReadyRef.current = true
      setFormReady(true)
    } catch (e) {
      // 加载失败必须**禁用保存**：此时表单是空的，直接保存会把
      // 「启用」关掉、把回调地址清空——一次读失败变成一次静默的配置破坏。
      //
      // stale 时**不能无条件置 loadErr**：React 18 StrictMode（main.tsx）开发环境下
      // effect 会跑两遍，#2 先成功、#1 后失败，此时置上 loadErr 会造出一条**假报错**——
      // 界面显示「读取失败、保存与清空已禁用」，而表单其实已被 #2 正确回填过。
      //
      // 但也**不能一律跳过**：更新的那次若同样失败，loadErr 是唯一的恢复入口
      // （「重新加载」按钮嵌在 `{loadErr && …}` 里），留 null 会造出死界面——
      // cfg 有值、formReady 为假、保存与清空全灰，而管理员既看不到原因也没有按钮可点。
      // 判据是「表单到底有没有被回填过」，用 ref 读最新值。
      // **message 可能是 undefined**：axios 拦截器会造新 Error，但网络层 / JSON
      // 解析失败等路径抛出的不一定是 Error（可能是字符串、普通对象或 undefined）。
      // `setLoadErr(undefined)` 会让上面的 `{loadErr && …}` 不渲染——而「重新加载」
      // 按钮正嵌在那里，于是变成没有任何恢复入口的死界面。必须兜一个非空文案。
      const errMsg = (e as Error).message || '读取钉钉登录配置失败'
      if (my === cfgSeq.current) {
        reportError(e)
        setLoadErr(errMsg)
      } else if (!formReadyRef.current) {
        // 同样用 functional update：不要覆盖更新的那次已经给出的真实原因。
        setLoadErr((prev) => prev ?? errMsg)
      }
    } finally {
      // 只让**最后一次发起的 load** 收尾 loading。stale 的那次若也 setLoading(false)，
      // 会在更新的那次仍在飞时把闸门打开——「刷新状态」按钮的 disabled 与
      // refreshState 里的 `if (loading) return` 双双失效，refreshState 抢走 cfgSeq，
      // 反过来把那次仍在飞的 load 变成 stale（它的回填被丢弃）。
      // 判据必须是 loadSeq 而不是 cfgSeq：sync / resetBaseline 也会自增 cfgSeq，
      // 用它守会把 loading 永久卡在真（见 loadSeq 的注释）。
      if (myLoad === loadSeq.current) setLoading(false)
    }
  }, [form])

  useEffect(() => {
    void load()
  }, [load])

  /**
   * 只刷新展示用的 cfg，**不回填表单**。
   *
   * 「后台是否还有同步在跑」是唯一会自己变化的状态：手动同步跑的是独立 ctx，
   * 关掉页面它照跑。没有这个入口，管理员看到「后台正在执行一次离职同步」之后
   * 只能整页刷新——而整页刷新会把他正在改、还没保存的输入全部抹掉。
   */
  const refreshState = async () => {
    // 首次加载还在飞行中时直接返回：load() 正在回填表单，
    // 这条路径并发进去会把它的失败变成 stale，反过来也一样。
    if (loading) return
    const my = ++cfgSeq.current
    setRefreshing(true)
    try {
      const c = await getDingTalkLoginSettings()
      if (my !== cfgSeq.current) return
      setCfg(c)
      // **刻意不清 loadErr**：这条路径不回填表单，首次加载失败之后它一旦被清掉，
      // 「保存 / 清空」的禁用就只剩 `!cfg` 这一道，而 cfg 此刻已经有值了——
      // 空表单会被当成真值写回库里（见 formReady 的注释）。
      // 真正的重试入口是错误提示里的「重新加载」，它走 load()。
    } catch (e) {
      reportError(e)
    } finally {
      setRefreshing(false)
    }
  }

  const save = async () => {
    // 还没读到配置、或表单没被后端数据回填过：绝不能用空表单去覆盖库里的值
    if (!cfg || !formReady) return
    // 校验单独一个 try：antd 5 的 validateFields 拒绝时抛出的是
    // {values, errorFields, outOfDate} 普通对象，**不是 Error**，
    // 落到下面的 catch 里 (e as Error).message 是 undefined，
    // 结果是字段下已经有红字了，旁边还多弹一个空 toast。
    let v: SettingsFormValues
    try {
      v = await form.validateFields()
    } catch {
      return // 校验失败，antd 已在字段下展示原因
    }
    const my = ++cfgSeq.current
    setSaving(true)
    try {
      // 入参的「留空 = 不修改 / 删空 = 清空」口径抽在 buildSaveInput 里，
      // 有单测钉着（改坏了界面上看不出任何异常）。
      const next = await saveDingTalkLoginSettings(buildSaveInput(v))
      // stale 时**只跳过 setCfg**：写已经生效了，成功提示与凭据输入框清空
      // 必须照常。整段 return 会让一次已生效的保存既不提示也不清输入框，
      // 管理员会以为没保存而再点一次——那是把一次写入变成两次。
      const stale = my !== cfgSeq.current
      if (!stale) setCfg(next)
      form.setFieldsValue({ app_key: '', app_secret: '' })
      if (stale) {
        // 降级提示而不是 success：更新的操作在路上或已完成，
        // 连弹两条互相矛盾的「已保存」会让管理员以为只生效了一次。
        //
        // 但 stale 不改变这次保存的**事实**：凭据 / 回调地址不完整是既成事实，
        // 吞掉它等于让管理员以为扫码登录可用了。可达序列：点「保存」后立刻点
        // 「刷新状态」（该按钮刻意不进 busy），保存先回、刷新后回。
        // 两条**合并成一条**：warning 已经给出确定结论，再叠一句「请刷新确认」
        // 是多余的信息，antd 会叠两条而管理员只看得到最后那条。
        if (next.enabled && !next.active) {
          message.warning(`${INCOMPLETE_CREDENTIALS_WARNING}；页面状态可能已被更新的操作刷新，请确认`)
        } else {
          message.info('保存已生效，页面状态可能已更新，请刷新确认')
        }
      } else if (next.enabled && !next.active) {
        message.warning(INCOMPLETE_CREDENTIALS_WARNING)
      } else {
        message.success('已保存，立即生效（凭据出于安全不回显，输入框已清空）')
      }
    } catch (e) {
      reportError(e)
    } finally {
      setSaving(false)
    }
  }

  const sync = async () => {
    const my = ++cfgSeq.current
    setSyncing(true)
    try {
      const r = await syncDingTalkNow()
      // 首次同步只建立基线、一个账号都不停用：必须说清楚，否则「停用 0 个」
      // 会被读成「没人离职」，而这恰好发生在「刚配好凭据点一下验证」的时候。
      if (r.first_sync) {
        // 不写「首次」：后端判据是 last_sync_at 为空，而「重置同步基线」正好清空它，
        // 这时它明明是第二次跑。说「首次」会让管理员以为平台从没同步过。
        message.success(
          `没有可用的上次同步基线：已记录在职 ${r.active_count} 人，本次未停用任何账号（从下一轮起才会按离职名单停用）`,
        )
      } else {
        message.success(
          `同步完成，本次停用 ${r.disabled} 个已离职的账号（在职 ${r.active_count} 人）`,
        )
      }
      // 只刷新展示用的 cfg，**不要**调 load()：load 会回填整个表单，
      // 把管理员正在改、还没保存的输入直接抹掉。
      //
      // 这次刷新必须**单独** try/catch：同步此时已经成功执行过了，
      // 落到下面那个 catch 里会弹出「离职同步没有执行」的 Modal.error，
      // 把一次成功的同步报成失败——管理员会照着去钉钉后台重查凭据与权限。
      try {
        const c = await getDingTalkLoginSettings()
        if (my === cfgSeq.current) setCfg(c)
      } catch {
        message.warning('同步已完成，但最新状态刷新失败，请手动刷新页面')
      }
    } catch (e) {
      const err = e as SyncError
      // 401 / 403 = 后端**明确拒绝**，这次请求一个账号都没动。
      // 必须排在「结果未知」前面：403 分支过去只抛一句文案、不带 status/data，
      // 落到下面会被判成「同步结果未知，可能仍在后台执行」——把一次确定的拒绝
      // 说成不确定，管理员会去审计日志里白找一轮。
      if (err.status === 401 || err.status === 403) {
        reportError(err)
        return
      }
      // 有没有拿到**后端自己的 JSON 响应体**，是「后端明确给了结论」的唯一判据。
      // 三种形态都属于「结果未知」，绝不能断言「没有执行」：
      //   1. 完全没有响应（超时 / 断网）——后端用的是独立 ctx，前端断开并不会取消它；
      //   2. 网关 / 反代回的 502 / 504——有 response，但 body 是网关的 HTML，
      //      不是后端的 JSON；后端那一轮同样可能已经跑完，甚至已经停了人；
      //   3. 其它任何非 JSON 响应体。
      if (!err.data) {
        const why = err.code
          ? '请求没有拿到响应（超时或网络中断）。'
          : `网关或代理返回了非 JSON 响应（HTTP ${err.status ?? '未知'}），后端可能根本没有收到这次请求，也可能已经执行完。`
        let hint = `${why}后端使用独立上下文，同步很可能仍在后台执行，甚至已经完成。`
        try {
          const c = await getDingTalkLoginSettings()
          if (my === cfgSeq.current) setCfg(c)
          hint += c.reset_running
            ? '当前后台正在重置同步基线，请稍后刷新本页或到审计日志确认结果。'
            : c.sync_running
              ? '当前后台仍有同步在进行，请稍后刷新本页或到审计日志确认结果。'
              : '当前后台已无同步在跑，请到审计日志确认这次同步的结论。'
        } catch {
          hint += '刷新状态也失败了，请到审计日志确认结果。'
        }
        Modal.warning({
          title: '同步结果未知，可能仍在后台执行',
          width: 560,
          content: (
            <Text copyable style={{ whiteSpace: 'pre-wrap' }}>
              {hint}
            </Text>
          ),
        })
        return
      }

      // 409 = 后端明确拒绝：这次请求一个账号都没动，但「有一轮在跑」必须说出来，
      // 并且要立刻重读设置把 sync_running 显示出来——否则第二个管理员看到的
      // 界面是「没在跑」，只会反复点。
      if (err.status === 409) {
        let hint = err.message
        let resetRunning = false
        try {
          const c = await getDingTalkLoginSettings()
          if (my === cfgSeq.current) setCfg(c)
          resetRunning = c.reset_running
          hint += c.reset_running
            ? '页面已刷新：后台正在重置同步基线（重置与同步共用同一把锁），请等它结束后再试。'
            : c.sync_running
              ? '页面已刷新：后台那一轮仍在进行，完成后请刷新本页或到审计日志确认结果。'
              : '页面已刷新：后台此刻已无同步在跑（那一轮可能刚刚结束），请到审计日志确认它的结论。'
        } catch {
          hint += '刷新状态也失败了，请到审计日志确认结果。'
        }
        Modal.warning({
          title: resetRunning
            ? '同步基线正在被重置，本次请求没有执行'
            : '已有一次离职同步在进行，本次请求没有执行',
          width: 560,
          content: (
            <Text copyable style={{ whiteSpace: 'pre-wrap' }}>
              {hint}
            </Text>
          ),
        })
        return
      }

      // 其余有响应：后端把「已经停用了多少人」放在 body 里（与审计同口径）。
      // 标题必须跟着变——只说「没有执行」会让管理员以为一个账号都没动过。
      const n = typeof err.data?.disabled === 'number' ? err.data.disabled : 0
      Modal.error({
        title: n > 0 ? `离职同步中断，已停用 ${n} 个账号` : '离职同步没有执行',
        width: 560,
        content: (
          <Text copyable style={{ whiteSpace: 'pre-wrap' }}>
            {err.message}
          </Text>
        ),
      })
    } finally {
      setSyncing(false)
    }
  }

  const resetBaseline = async () => {
    const my = ++cfgSeq.current
    setResetting(true)
    try {
      const next = await resetDingTalkSyncBaseline()
      // 同 save：stale 只跳过 setCfg。重置已经生效，必须如实告诉管理员。
      const stale = my !== cfgSeq.current
      if (!stale) setCfg(next)
      if (stale) {
        message.info('基线重置已生效，页面状态可能已更新，请刷新确认')
      } else {
        message.success('已重置同步基线：下一次同步只记录在职名单、不停用任何账号')
      }
    } catch (e) {
      const err = e as SyncError
      // 409 = 有同步在跑、后端拒绝了这次重置：必须立刻重读 sync_running，
      // 否则第二个管理员看到的界面仍是「没在跑」，只会反复点。
      if (err.status === 409) {
        let hint = err.message
        let resetRunning = false
        try {
          const c = await getDingTalkLoginSettings()
          if (my === cfgSeq.current) setCfg(c)
          resetRunning = c.reset_running
          hint += c.reset_running
            ? '页面已刷新：另一个管理员正在重置基线，请等它结束后再试。'
            : c.sync_running
              ? '页面已刷新：后台那一轮同步仍在进行，请等它结束后再重置。'
              : '页面已刷新：后台此刻已无同步在跑，请稍后重试。'
        } catch {
          hint += '刷新状态也失败了，请手动刷新页面。'
        }
        Modal.warning({
          title: resetRunning ? '已有一次基线重置在进行，本次请求没有执行' : '基线重置没有执行',
          width: 560,
          content: (
            <Text copyable style={{ whiteSpace: 'pre-wrap' }}>
              {hint}
            </Text>
          ),
        })
        return
      }
      reportError(e)
    } finally {
      setResetting(false)
    }
  }

  const clear = async () => {
    if (!cfg || !formReady) return
    const my = ++cfgSeq.current
    setClearing(true)
    try {
      // 按**当前表单**而非照抄 cfg 的约定抽在 buildClearInput 里，有单测钉着。
      const next = await saveDingTalkLoginSettings(buildClearInput(form.getFieldsValue(), cfg))
      // stale 时只跳过 setCfg。**表单回填必须照常**：清空已经生效，库里此刻是
      // 「已关闭 + 回调地址按后端口径」，表单若停在旧值，下一次保存会把旧值原样
      // 写回（enabled=true 且无凭据 = 「已启用但不可用」）。后端回值一定比旧表单新。
      const stale = my !== cfgSeq.current
      if (!stale) setCfg(next)
      // 按后端回的值整份回填：清空是破坏性动作，表单必须与库里一致，
      // 只改 enabled 一个字段会留下「界面显示的回调地址 ≠ 库里实际值」。
      form.setFieldsValue({
        enabled: next.enabled,
        redirect_uri: next.redirect_uri,
        sync_enabled: next.sync_enabled,
        sync_hour: next.sync_hour,
      })
      // 凭据输入框**无条件**清空：写已经生效，管理员刚输入的明文不该留在屏幕上。
      form.setFieldsValue({ app_key: '', app_secret: '' })
      if (stale) {
        message.info('凭据已清空，页面状态可能已更新，请刷新确认')
      } else {
        message.success('已清空凭据并关闭扫码登录（密码登录不受影响）')
      }
    } catch (e) {
      reportError(e)
    } finally {
      setClearing(false)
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

      {loadErr && (
        <Alert
          type="error"
          showIcon
          style={{ marginBottom: 16 }}
          message="读取钉钉登录配置失败"
          description={
            <Space direction="vertical" size={8}>
              <span>
                {loadErr}。为避免用空表单覆盖库里的配置，保存与清空已禁用。
              </span>
              {/* 重试必须走 load()：只有它会回填表单并把 formReady 置真。
                  「刷新状态」只更新展示用的 cfg，救不了这个状态。 */}
              {/* busy 时禁用：load() 会回填整个表单，与正在跑的写操作并发会互相覆盖。 */}
              <Button size="small" loading={loading} disabled={busy} onClick={() => void load()}>
                重新加载
              </Button>
            </Space>
          }
        />
      )}

      {cfg?.baseline_broken && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 16 }}
          message="同步基线已失效，离职同步会一直被拒绝"
          description="上次同步记录了时间却没有人数，「名单骤降一半」这条保护因此形同虚设，平台不会在这种情况下停用任何人。请确认钉钉凭据与通讯录权限无误后，点下方「重置同步基线」——重置后下一轮只记录在职名单、不停用任何账号。"
        />
      )}

      {cfg?.sync_running && (
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 16 }}
          message={cfg.reset_running ? '后台正在重置同步基线' : '后台正在执行一次离职同步'}
          description={
            cfg.reset_running
              ? '基线重置与同步共用同一把锁，此刻「立即同步」会被拒绝，请稍后重试。'
              : `起始于 ${
                  cfg.sync_started_at
                    ? dayjs(cfg.sync_started_at).format('YYYY-MM-DD HH:mm:ss')
                    : '未知时间'
                }。它不会因为关闭页面而中断，完成后请刷新本页或到审计日志查看结果。`
          }
        />
      )}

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
          // 不加 required 的话，清空输入框会被 `v.sync_hour ?? 0` 静默变成「0 点」：
          // 管理员以为没改，实际把每天的离职同步从原定时间挪到了半夜 0 点，
          // 而保存照样提示成功。
          rules={[{ required: true, message: '请填写同步时间（0 到 23 的整数）' }]}
        >
          <InputNumber min={0} max={23} precision={0} style={{ width: 120 }} />
        </Form.Item>

        <Space wrap>
          <Button
            type="primary"
            loading={saving}
            disabled={!cfg || !formReady || busy}
            onClick={() => void save()}
          >
            保存
          </Button>
          {/* loading 时也禁用：首次加载正在回填表单，并发进去会让它的失败变 stale。 */}
          <Button
            loading={refreshing}
            onClick={() => void refreshState()}
            disabled={busy || refreshing || loading}
          >
            刷新状态
          </Button>
          <Button
            icon={<SyncOutlined />}
            loading={syncing}
            // sync_running 时也禁用：点下去只会拿到 409，而界面上明明已经
            // 有一条「后台正在执行一次离职同步」的提示。
            disabled={!cfg || busy || cfg.sync_running}
            onClick={() => void sync()}
          >
            立即同步离职状态
          </Button>
          <Popconfirm
            title="重置同步基线？"
            description="会清空「上次同步的时间与人数」。下一次同步按首次处理：只记录在职名单、不停用任何账号。"
            onConfirm={() => void resetBaseline()}
          >
            <Button disabled={!cfg || busy} loading={resetting}>
              重置同步基线
            </Button>
          </Popconfirm>
          {(cfg?.has_app_key || cfg?.has_app_secret) && (
            <Popconfirm
              title="清空钉钉凭据？"
              description="清空后扫码登录会关闭，需要重新填写 AppKey / AppSecret 才能恢复。密码登录不受影响。"
              okButtonProps={{ danger: true }}
              okText="清空"
              onConfirm={() => void clear()}
            >
              <Button danger type="text" loading={clearing} disabled={!formReady || busy}>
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
