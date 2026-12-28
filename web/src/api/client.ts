import axios, { AxiosError } from 'axios'
import { message } from 'antd'
import type {
  AccessToken,
  ApplyableDatasource,
  AuditLogFilter,
  AuditLogPage,
  ChangeTicket,
  ChangeTicketStatus,
  ChangeTicketResult,
  CreatedAccessToken,
  Datasource,
  DatasourceBrief,
  DatasourceEnv,
  DatasourceInput,
  DatasourceType,
  DingTalkLoginConfig,
  DingTalkLoginResponse,
  DingTalkLoginSettings,
  DingTalkLoginSettingsInput,
  GrantRequest,
  GrantView,
  LoginResponse,
  NotifyConfig,
  QueryResult,
  RedisKeyPreview,
  RedisQueryResult,
  Role,
  SqlValidateResult,
  TableColumns,
  TestConnResult,
  MeProfile,
  UserFilter,
  UserGroup,
  UserStatus,
  UserView,
} from './types'

const TOKEN_KEY = 'dw_token'
const USER_KEY = 'dw_user'

export function getToken(): string | null {
  return localStorage.getItem(TOKEN_KEY)
}

export function setSession(token: string, username: string, role: string) {
  localStorage.setItem(TOKEN_KEY, token)
  localStorage.setItem(USER_KEY, JSON.stringify({ username, role }))
}

export function clearSession() {
  localStorage.removeItem(TOKEN_KEY)
  localStorage.removeItem(USER_KEY)
}

export function getCurrentUser(): { username: string; role: string } | null {
  const raw = localStorage.getItem(USER_KEY)
  if (!raw) return null
  try {
    return JSON.parse(raw)
  } catch {
    return null
  }
}

/**
 * role 是否属于管理角色（dba / superadmin），对应后端 model.Role.IsPrivileged()。
 *
 * 抽出来是因为原来这个判断散落在 9 处（App.tsx、AppLayout、ApplyPage、
 * QueryPage、ReviewPage、GrantsPage、DatasourcePage、changes/useTickets），
 * 每处都手写 `['dba', 'superadmin'].includes(...)`。
 * 加新角色（比如审计员）时漏改任意一处，表现就是「菜单看得见 / 路由进不去 /
 * 页面又显示可用」这种三角矛盾，排查成本很高。后端早就用一个 IsPrivileged()
 * 收敛了，前端一直散着——本次改动正好新增了两处，一并收掉。
 *
 * 清单不单独导出：目前所有调用方都只关心「是不是管理角色」，
 * 直接比较数组的写法往往意味着「我只要 dba、不要 superadmin」，
 * 那种需求应当显式写出来，而不是借这个常量走捷径。
 *
 * 空串与未知角色一律返回 false（与后端一致）：调用方必须把 false 走成
 * 「低权限」分支，不要反着用成「非管理角色就拒绝」——那会让角色缺失的
 * 用户被锁在任何页面之外（RequireDeveloper 的返工就是这么来的）。
 */
const PRIVILEGED_ROLES = ['dba', 'superadmin'] as const

export function isPrivilegedRole(role: string | null | undefined): boolean {
  return PRIVILEGED_ROLES.some((r) => r === role)
}

/**
 * 大整数安全的 JSON 解析：把「解析后精度已经丢了的整数」按原文保留为字符串。
 *
 * 背景：数据库的 BIGINT / unsigned bigint / 整数型 NUMERIC 列在 Go 侧是 int64 / uint64，
 * 序列化成 JSON 数字（如 9007199254740993）。浏览器 JSON.parse 把数字一律读成
 * IEEE-754 double，超过 2^53-1 的值会静默失真（末位变成 0 或就近取整），
 * 页面上看起来「查出来了」但值是错的——只能靠保留数字原文解决。
 *
 * 实现分两步（不依赖 JSON.parse 的 reviver 第 3 参数 context.source——实测当前
 * 运行时里那块能力没有实现，拿不到原文）：
 *   1. 扫描 JSON 文本，把**结构之外**的裸数字先包成带哨兵前缀的字符串
 *      （字符串字面量里的数字、转义序列不动）；
 *   2. JSON.parse 之后用 reviver 把哨兵字符串还原：安全整数（|n| <= 2^53-1）
 *      还原成 number（行为不变），超出 double 精度的整数保留原文字符串。
 *
 * 步骤 1 为什么用「字符串字面量 / 裸数字」二选一的正则：JSON 语法里这两者是
 * 互斥的顶层 token；先吃掉完整字符串（含转义）再吃裸数字，就不会误伤
 * `"id":"123"` 这类本来就是文本的值。哨兵前缀用普通可见字符 `__DW_BIGINT__:`
 * ——不能用 \u0000 之类的控制字符，包进 JSON 字符串后会变成裸控制字符导致解析失败。
 */
const BIGINT_SENTINEL = '__DW_BIGINT__:'

/** 把文本里结构之外的裸数字包成哨兵字符串（见 parseJsonBigintSafe 的说明）。 */
export function markJsonNumbers(text: string): string {
  return text.replace(
    /"(?:[^"\\]|\\.)*"|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g,
    (m) => (m[0] === '"' ? m : `"${BIGINT_SENTINEL}${m}"`),
  )
}

export function parseJsonBigintSafe(text: string): unknown {
  const marked = markJsonNumbers(text)
  const reviver = (_key: string, value: unknown): unknown => {
    if (typeof value !== 'string' || !value.startsWith(BIGINT_SENTINEL)) return value
    const raw = value.slice(BIGINT_SENTINEL.length)
    // 策略：**只有安全整数**（|n| <= 2^53-1）还原成 number，其余一律保留原文（字符串）。
    //
    // 为什么不用「Number(raw) 往返一致」：double 会对装不下的大整数做就近取整，
    // 9007199254740993 → 9007199254740992 这种「还原成另一个数」必须判成失真；
    // 而小数 / 指数即使碰巧能往返（0.1、1.5e300），保留原文对页面来说也只是
    // 多一个字符串展示，不会错——展示层统一 String(v)，结果相同。宁保守，不误导。
    const exact = Number(raw)
    // 只有安全整数（|n| <= 2^53-1）还原成 number；9007199254740993 这类超出
    // double 精确表示范围的整数（会就近取整成另一个数）保留原文字符串。
    // 要求 String(exact) === raw，保证 -0（String 变成 '0'）、1e3（变成 '1000'）
    // 这些文本形态不一致的也走原文分支，行为可预期。
    const safeInteger = Number.isSafeInteger(exact) && String(exact) === raw
    return safeInteger ? exact : raw
  }
  return JSON.parse(marked, reviver)
}

const http = axios.create({
  baseURL: '/api/v1',
  timeout: 60000,
  // 覆盖 axios 默认的 JSON.parse：后端 BIGINT 等大整数不能在这里丢精度（见 parseJsonBigintSafe）
  transformResponse: [
    function transformResponse(data: unknown) {
      if (typeof data !== 'string' || data === '') return data
      try {
        return parseJsonBigintSafe(data)
      } catch {
        // 非 JSON（网关 HTML 错误页等）：原样返回，交给后面的拦截器 / 调用方处理
        return data
      }
    },
  ],
})

/**
 * 导出实例只是为了能测「请求接线」（见 client.test.ts）。
 *
 * 超时、exposeErrorBody、skipAuthRedirect 这些都写在 config 上，纯函数测得到
 * 「配置本身对不对」，测不到「调用方真的把它发出去了」。漏挂一个开关的表现是
 * 页面安静地退化成「同步没有执行」，而后台其实已经停了人。
 */
export const httpClient = http

/**
 * 请求级「403 不跳登录」开关。
 *
 * 统一拦截器把 403 一律当成「权限已变更 → 清会话跳登录」，这对大多数
 * 业务接口是对的。但元数据类接口的 403 有另一种含义：**这个人本来就没有
 * 这个库的授权**（例如申请人还没批下来的数据源）。那种情况下清会话是误伤，
 * 用户会看到「权限已变更，请重新登录」，重登之后依旧如此。
 *
 * 这类调用方在 config 上标 `skipAuthRedirect: true`（见 getSchema），
 * 拦截器就直接把后端的中文错误抛回去，会话保持不动。
 */
declare module 'axios' {
  export interface AxiosRequestConfig {
    skipAuthRedirect?: boolean
    /**
     * 请求级「把后端响应体挂到 Error 上」开关。
     *
     * 拦截器会把 axios 的 AxiosError 换成一个**新的 Error**（只留一句文案），
     * 原始的 `response` 随之丢失。调用方因此读不到 body——而「后端有没有给
     * 结论」恰恰只能靠 body 判断（网关的 HTML 错误页 vs 后端自己的 JSON）。
     *
     * 只有标注了这个开关的请求才会拿到 `err.data`，避免把后端错误体扩散给
     * 所有调用方。
     */
    exposeErrorBody?: boolean
  }
}

// 自动附加令牌
http.interceptors.request.use((config) => {
  const token = getToken()
  if (token) {
    config.headers.Authorization = `Bearer ${token}`
  }
  return config
})

// 统一错误处理：401 清会话并跳登录
http.interceptors.response.use(
  (res) => res,
  (err: AxiosError<{ error?: string }>) => {
    if (err.response?.status === 401) {
      clearSession()
      if (!location.pathname.startsWith('/login')) {
        location.href = '/login'
      }
    }
    // 403 不一定是 bug：更常见的是「我的角色/状态在别处被改了，但本地
    // 缓存的 dw_user 还是旧值」——菜单照旧显示，点进去一片 403，
    // 用户会以为系统坏了。清掉会话让 ta 重新登录取最新身份，
    // 并说明原因，而不是让 ta 反复重试。
    //
    // 例外：标注了 skipAuthRedirect 的请求（元数据补全）里，403 表示
    // 「本来就没有这个库的授权」而不是「身份过期」，清会话会把没授权的人
    // 反复踢出登录。这类请求只把后端文案抛给调用方。
    if (err.response?.status === 403 && !err.config?.skipAuthRedirect) {
      clearSession()
      if (!location.pathname.startsWith('/login')) {
        message.error('你的权限已变更，请重新登录')
        // 给错误打标记：reportError 靠它判断「拦截器已经弹过了」。
        //
        // 页面不该自己按 status === 403 猜拦截器弹没弹——拦截器对 403 有三种
        // 处理（弹+跳 / skipAuthRedirect 不弹不跳 / /login 上不弹不跳），
        // 猜错的表现是页面彻底静默：标了 skipAuthRedirect 的请求本来该弹后端
        // 文案，被按 403 吞掉之后一个提示都没有。
        ;(err as AxiosError<{ error?: string }> & { authRedirected?: boolean }).authRedirected = true
        location.href = '/login'
      }
    }
    // 文案、status / code、（按需）响应体的翻译全部收敛在 toBusinessError 里。
    // 拦截器只保留副作用：纯函数不能碰 location / localStorage / toast。
    return Promise.reject(toBusinessError(err))
  },
)

/**
 * 把 axios 错误翻译成给用户看的业务错误：文案 + status / code /（按需）响应体。
 *
 * 抽成纯函数是因为拦截器里的分支一旦写错，表现是「409 与『已停用 N 个』两个分支
 * 在生产里根本不可达」——页面上看不出任何异常，只有单测能钉住。
 */
export function toBusinessError(err: AxiosError<{ error?: string }>): Error {
  const status = err.response?.status
  // 403：后端有中文文案就优先用它——它说的是**这次为什么被拒**（例如
  // 「仅超级管理员可用」），而固定文案说的是「你的权限变了」，
  // 两者指向的排查方向完全不同。status 必须带出去：调用方要靠它区分
  // 「后端明确拒绝」与「结果未知」，只抛一句文案会把这两者混成同一种。
  if (status === 403) {
    // 标了 skipAuthRedirect 的 403 说的是「你本来就没有这个资源的授权」，
    // 与「权限已变更」完全无关——沿用后者的措辞会把人引到重新登录上，
    // 而重登之后依旧如此。
    const fallback = err.config?.skipAuthRedirect
      ? '没有该资源的访问权限'
      : '权限不足或权限已变更，请重新登录'
    return withCode(new Error(err.response?.data?.error || fallback), err)
  }
  // 503 在本项目里有两种来源：「等超管集合锁超时」（账号管理）与
  // 「功能未装配」（钉钉登录客户端工厂没接上）。两者后端都会给中文文案，
  // 这里一律优先用它；兜底文案必须**通用**，不能再写成账号管理语境——
  // 钉钉那条路径上它会变成一句与现场无关的误导。
  if (status === 503) {
    return withCode(new Error(err.response?.data?.error || '服务暂时不可用，请稍后重试'), err)
  }
  // 有响应但后端没给 error 字段（5xx 的空体、反代的纯文本页）：
  // axios 的 err.message 是英文（`Request failed with status code 502`），
  // 直接抛给用户就是一句看不懂的话。翻成带状态码的中文。
  const msg =
    err.response?.data?.error ||
    (err.response ? `请求失败（HTTP ${err.response.status}），请稍后重试` : err.message) ||
    '请求失败'
  // 没有响应（超时 / 断网）时把 axios 的 code 带出去：调用方要区分「请求超时」
  // 与「后端拒绝了」，前者的操作可能已经在服务端执行了。
  return withCode(new Error(msg), err)
}

/**
 * 把 axios 错误码（ECONNABORTED / ETIMEDOUT / ERR_NETWORK）与状态码挂到业务错误上。
 *
 * 导出只是为了能直接测（见 client.test.ts）：拦截器会把 AxiosError 换成一个
 * **新的 Error**，`response` 随之丢失，调用方能不能拿到 body / status / code
 * 全靠这个函数——它一旦写错，表现是「409 与『已停用 N 个』两个分支在生产里
 * 根本不可达」，而这种空转在页面上看不出任何异常。
 */
export function withCode(e: Error, err: AxiosError): Error {
  // 拦截器在「已经弹过 toast 并跳登录」时打在原始 AxiosError 上的标记。
  // 必须搬过来：调用方拿到的是这个新 Error，看不到原始的 err。
  if ((err as AxiosError & { authRedirected?: boolean }).authRedirected) {
    ;(e as Error & { authRedirected?: boolean }).authRedirected = true
  }
  // 请求级开关：把后端自己的 JSON 响应体挂上去。
  //
  // **只挂对象形态**：字符串 / 数组（网关的 HTML 错误页、二进制响应）既用不上
  // 又扩大敏感面，而「有没有后端自己的 JSON 响应体」正是调用方判断
  // 「后端明确给了结论」的唯一判据——非对象一律当作没有。
  if (err.config?.exposeErrorBody) {
    const body = err.response?.data
    if (body && typeof body === 'object' && !Array.isArray(body)) {
      ;(e as Error & { data?: unknown }).data = body
    }
  }
  if (!err.response && err.code) {
    ;(e as Error & { code?: string }).code = err.code
  }
  // **不**在这里挂后端响应体：拦截器是全局的，整份 body 挂到每一个 Error 上
  // 会把后端的错误体（含内部字段）扩散到所有调用方。只有「离职同步」那条路径
  // 需要 body 里的既成事实（已停用人数），它在 syncDingTalkNow 里单独透传。
  // 状态码也要带出去：调用方要区分「后端明确拒绝（409）」与
  // 「网关 / 反代替后端回的 502 / 504」——后者有 response，却不代表
  // 后端没执行（手动同步用的是独立 ctx，前端断开并不会取消它）。
  if (err.response?.status) {
    ;(e as Error & { status?: number }).status = err.response.status
  }
  return e
}

export async function login(username: string, password: string): Promise<LoginResponse> {
  const { data } = await http.post<LoginResponse>('/login', { username, password })
  setSession(data.token, username, data.role)
  return data
}

// ---------- 钉钉扫码登录 ----------
//
// 链路：登录页点击 → GET /auth/dingtalk/config 拿一次性 state 与授权地址 →
// 整页跳到钉钉授权页扫码 → 钉钉带 code/state 回到 /login/dingtalk/callback →
// 回调页 POST /auth/dingtalk/login 换平台令牌。

/**
 * 取扫码登录是否可用，以及**一次性**的授权地址与 state。
 *
 * state 在库里只活 5 分钟、回调时即被删除，所以**必须点击那一刻才调**：
 * 页面挂载时取一份放着，用户喝口水再点，state 已经失效，扫码后只会拿到
 * 「二维码已失效，请刷新后重试」。
 *
 * 这是公开接口（此时还没有身份）。调用方**不要**因为它失败就把扫码入口藏起来：
 * 登录页的按钮是刻意常显的，藏掉只会让人以为平台根本不支持扫码。
 * 正确做法是照常显示按钮，点击时提示「扫码登录暂不可用，请用密码登录」——
 * 密码登录这条路必须始终可用。
 */
export async function getDingTalkLoginConfig(): Promise<DingTalkLoginConfig> {
  const { data } = await http.get<DingTalkLoginConfig>('/auth/dingtalk/config')
  return data
}

/**
 * 用钉钉授权码换平台令牌，并写入本地会话。
 *
 * 用户名取响应里的 username（钉钉手机号）：扫码登录用户没输过用户名，
 * 少了它会话就是「有 token 无身份」，菜单会坍缩成只有「日常查询」。
 */
export async function loginWithDingTalk(code: string, state: string): Promise<DingTalkLoginResponse> {
  const { data } = await http.post<DingTalkLoginResponse>('/auth/dingtalk/login', { code, state })
  setSession(data.token, data.username, data.role)
  return data
}

/**
 * 给「还没设过密码」的账号设置首个密码（钉钉建号后的引导）。
 *
 * 后端 store 的 WHERE 带哨兵条件：已有密码的账号命中 0 行 → 409。
 * 它**不是**改密入口，已有密码的人要走「修改密码」（要验旧密码）。
 */
export async function setInitialPassword(newPassword: string): Promise<void> {
  await http.post('/auth/dingtalk/password', { new_password: newPassword })
}

// ---------- 钉钉登录配置（仅超管） ----------

/** 读取配置。响应不含凭据值，只有「是否已配置」标志。 */
export async function getDingTalkLoginSettings(): Promise<DingTalkLoginSettings> {
  const { data } = await http.get<DingTalkLoginSettings>('/dingtalk-login/settings')
  return data
}

/**
 * 保存配置。
 *
 * app_key / app_secret **留空表示不修改**（与数据源密码、通知凭据同约定）：
 * 凭据不回显，页面上永远是空的，把空当清空会让「只改一下回调地址」抹掉凭据。
 * 真要清空走 clear: true。
 *
 * redirect_uri 相反：**总是传字符串**，空串表示清空——它不是秘密、页面上回显着，
 * 用 `|| undefined` 会让请求里根本没有这个字段（后端按不修改处理），而界面以为已清空。
 */
export async function saveDingTalkLoginSettings(
  input: DingTalkLoginSettingsInput,
): Promise<DingTalkLoginSettings> {
  const { data } = await http.put<DingTalkLoginSettings>('/dingtalk-login/settings', input)
  return data
}

/**
 * 手动触发一次离职同步。
 *
 * 存在的意义是让管理员不必等到晚上就能验证凭据与通讯录权限：
 * 这类问题只有在真正拉一次名单时才会暴露。失败时后端回 502 并带上（已脱敏的）原因。
 *
 * **first_sync 必须被调用方说出来**：第一次成功同步只记录在职名单、一个账号都不停用
 * （后端 sync.go 的 fail-safe 3：没有「上次人数」作基线时，残缺名单会把在职的人关在门外）。
 * 此时 disabled 必然是 0，只提示「本次停用 0 个」会被读成「没人离职」，
 * 而这恰好发生在「刚配好凭据、点这个按钮验证配置」的那一刻。
 */
export async function syncDingTalkNow(): Promise<{
  disabled: number
  first_sync: boolean
  active_count: number
}> {
  const { data } = await http.post<{
    disabled: number
    first_sync: boolean
    active_count: number
  }>('/dingtalk-login/sync', {}, dingTalkSyncRequestConfig())
  return data
}

/**
 * 手动同步这条请求的 axios 配置。
 *
 * 抽成纯函数有两个理由：
 *  1. 它是**两个必须同时成立**的开关——超时要比后端上限长（否则前端先断，
 *     把一次成功的同步报成失败），且必须开 exposeErrorBody（否则调用方读不到
 *     body 里的「已停用 N 个」）。漏掉任何一个，页面都会安静地退化成
 *     「同步没有执行」，而后台其实已经停了人。
 *  2. 能在 vitest 里直接断言（见 client.test.ts），不需要 jsdom。
 */
export function dingTalkSyncRequestConfig(): { timeout: number; exposeErrorBody: true } {
  return { timeout: DINGTALK_SYNC_TIMEOUT_MS, exposeErrorBody: true }
}

/**
 * 手动离职同步的前端超时。
 *
 * 后端跑的是**独立 ctx**（上限 10 分钟），前端断开并不会取消它。用 axios 默认的
 * 60s，组织稍大就必然先超时：界面报「同步没有执行」，而后台正在/已经停用人，
 * 第二个管理员点「立即同步」只会拿到 409——他看到的界面是「没在跑」，实际在跑。
 *
 * 必须比后端上限更长，让后端自己先给结论。
 */
const DINGTALK_SYNC_TIMEOUT_MS = 11 * 60 * 1000

/**
 * 重置「上次同步」判据。
 *
 * 判据失效（last_sync_at 有值而人数 <= 0）或名单骤降被拦下之后，同步会**永久**
 * 停摆：后端只在成功时写 last_sync_*，而这两条路径永远不成功。这是唯一受支持的
 * 恢复路径——否则只能手工连库 UPDATE。
 *
 * 重置本身不停用任何人：下一轮按「首次同步」处理，只记录在职名单。
 */
export async function resetDingTalkSyncBaseline(): Promise<DingTalkLoginSettings> {
  const { data } = await http.post<DingTalkLoginSettings>('/dingtalk-login/reset-baseline')
  return data
}

// ---------- 数据源 ----------

export async function listDatasources(): Promise<Datasource[]> {
  const { data } = await http.get<{ items: Datasource[] }>('/datasources')
  return data.items ?? []
}

export async function createDatasource(input: DatasourceInput): Promise<number> {
  const { data } = await http.post<{ id: number }>('/datasources', input)
  return data.id
}

export async function updateDatasource(id: number, input: DatasourceInput): Promise<void> {
  await http.put(`/datasources/${id}`, input)
}

export async function deleteDatasource(id: number): Promise<void> {
  await http.delete(`/datasources/${id}`)
}

// ---------- 环境标签（仅 DBA） ----------
//
// 环境只是数据源的**展示标签**：它影响列表配色与筛选，**不参与任何校验**
// （流转的唯一硬约束是数据源类型相同）。路由挂 requireDBAMiddleware，
// 非管理角色连读都读不到——环境清单能推断出内网有几套生产集群。

/** 环境列表（按 sort 升序）。含内置的「未分类」。 */
export async function listDatasourceEnvs(): Promise<DatasourceEnv[]> {
  // 这条接口只对 DBA 开放（见后端路由注释：环境清单能推断出有几套生产集群）。
  // 开发者调它会拿到 403，而拦截器对 403 一律 clearSession() 跳登录——
  // 结果是「开发者打开我的工单页，因为一个配色用的请求被踢下线」。
  //
  // 所以标 skipAuthRedirect：拿不到就由调用方静默降级成中性色。
  // 注意这只改「403 要不要清会话」，不改后端授权——会话仍然有效，
  // 下一个真实的管理接口照样会被拒。
  const { data } = await http.get<{ items: DatasourceEnv[] }>('/datasource-envs', {
    skipAuthRedirect: true,
  })
  return data.items ?? []
}

export async function createDatasourceEnv(payload: { name: string; sort: number }): Promise<number> {
  const { data } = await http.post<{ id: number }>('/datasource-envs', payload)
  return data.id
}

/**
 * 改环境名或排序。
 *
 * 内置「未分类」只接受改排序：后端对改名返回 409。前端也把输入框置灰，
 * 但那只是少一次报错——真正的闸门在后端。
 */
export async function updateDatasourceEnv(
  id: number,
  payload: { name: string; sort: number },
): Promise<void> {
  await http.put(`/datasource-envs/${id}`, payload)
}

/**
 * 删除环境。内置「未分类」与被引用的都会以 409 拒绝。
 *
 * 「被引用」不限数据源：流转记录（change_ticket_promotion 的 from_env_id /
 * to_env_id）同样会让删除撞外键，所以后端文案只写「还有数据源或流转记录在用」。
 * 直接展示后端给的文案即可，别在前端按自己的猜测重写原因。
 */
export async function deleteDatasourceEnv(id: number): Promise<void> {
  await http.delete(`/datasource-envs/${id}`)
}

// ---------- 授权申请 ----------

export async function listApplyable(): Promise<ApplyableDatasource[]> {
  const { data } = await http.get<{ items: ApplyableDatasource[] }>('/grant/applyable')
  return data.items ?? []
}

/**
 * 提交授权申请。
 *
 * 不再传 scope：申请粒度就是数据源本身，审批通过即拥有该数据源下
 * 所有库表的查询权限，范围由后端固化，客户端自述的范围会被忽略。
 */
export async function createGrantRequest(payload: {
  datasource_id: number
  days: number
  reason: string
  /**
   * 是否申请「可导出查询结果」。不传等价于不要——
   * 后端不会补默认值，这个勾选是用户明确表达诉求的地方。
   */
  can_export?: boolean
}): Promise<number> {
  const { data } = await http.post<{ id: number }>('/grant/requests', payload)
  return data.id
}

export async function listMyRequests(): Promise<GrantRequest[]> {
  const { data } = await http.get<{ items: GrantRequest[] }>('/grant/requests/mine')
  return data.items ?? []
}

export async function listRequests(status = 'pending'): Promise<GrantRequest[]> {
  const { data } = await http.get<{ items: GrantRequest[] }>('/grant/requests', {
    params: { status },
  })
  return data.items ?? []
}

export async function approveRequest(id: number, comment: string): Promise<void> {
  await http.post(`/grant/requests/${id}/approve`, { comment })
}

export async function rejectRequest(id: number, comment: string): Promise<void> {
  await http.post(`/grant/requests/${id}/reject`, { comment })
}

export async function cancelRequest(id: number): Promise<void> {
  await http.post(`/grant/requests/${id}/cancel`)
}

// ---------- 已生效授权 ----------

/**
 * 列出「我能查的数据源」。
 *
 * 查询页必须用这个而不是 listDatasources()：后者走 GET /datasources，
 * 路由限 DBA，开发者调用会 403，下拉变成空的，什么都查不了。
 * 而且它返回的是一份精简视图，不含 host/port/username。
 */
export async function listMyDatasources(): Promise<DatasourceBrief[]> {
  const { data } = await http.get<{ items: DatasourceBrief[] }>('/grants/mine')
  return data.items ?? []
}

export async function listActiveGrants(): Promise<GrantView[]> {
  const { data } = await http.get<{ items: GrantView[] }>('/grants')
  return data.items ?? []
}

export async function revokeGrant(id: number): Promise<void> {
  await http.post(`/grants/${id}/revoke`)
}

/**
 * 开关某条授权的导出能力。
 *
 * 只改授权记录，不动申请单（申请单是「当时申请了什么」的留痕）。
 * 后端不重建 Casbin 策略：导出判定在导出接口里现查 can_export，
 * 所以改完立刻生效，没有「等 60 秒刷新」的延迟。
 */
export async function setGrantExport(id: number, canExport: boolean): Promise<void> {
  await http.post(`/grants/${id}/export`, { can_export: canExport })
}

// ---------- 元数据（库 / 表 / 字段） ----------

/**
 * 列出数据源上当前用户可见的库。
 *
 * 后端会按授权过滤，所以返回为空有两种可能：
 *   1. 没有任何授权
 *   2. 账号只有单库权限，列不出全量库名
 * 两种情况下前端都退回「手填」，不当作错误处理。
 */
export async function listDatabases(datasourceId: number): Promise<string[]> {
  const { data } = await http.get<{ items: string[] }>(
    `/datasources/${datasourceId}/databases`,
  )
  return data.items ?? []
}

/**
 * 同 listDatabases，但带回 nonEmpty（仅 Redis 数据源有：当前有 key 的 db 号）。
 *
 * Redis 的「库」是 db 号：后端探测实例（CONFIG 给出的范围 ∪ 非空 db）并按授权过滤。
 * CONFIG 被禁时只返回非空 db；空库无法区分「存在但空」和「不存在」，
 * 所以前端只能拿它做候选，不能据此拒绝手填。
 */
export async function listDatabasesWithMeta(datasourceId: number): Promise<{
  items: string[]
  nonEmpty: string[]
  scanMaxKeys: number
}> {
  const { data } = await http.get<{
    items: string[]
    non_empty?: string[]
    scan_max_keys?: number
  }>(`/datasources/${datasourceId}/databases`)
  return {
    items: data.items ?? [],
    nonEmpty: data.non_empty ?? [],
    // Redis 模糊查询单次最多返回多少 key（REDIS_SCAN_MAX_KEYS）；非 Redis 数据源没有，给 0
    scanMaxKeys: data.scan_max_keys ?? 0,
  }
}

/**
 * 列出 PostgreSQL 某个 database 下的 schema。
 *
 * PG 是 database → schema → table 三层，其它类型没有这一层（返回空数组）。
 * 失败必须报错而不是当成「没有 schema」：后端对失败回 502，
 * 「空且 200」只表达「确实一个 schema 都没有」。
 *
 * `skipAuthRedirect` 与 getSchema 同理且**必须传**：后端对「没有该库权限」回 403，
 * 而全局拦截器对任何 403 都 clearSession() + 跳登录——提交工单页的申请人
 * 往往还没有授权（正在申请中），查询页的库名又允许手填（填错就是 403）。
 * 不豁免的话，选完数据源一打字就被踢下线，表单内容全丢。
 * 会话本身没问题，403 在这里只是「列不出候选」，由调用方降级成手填。
 */
export async function listSchemas(
  datasourceId: number,
  db: string,
  opts: { skipAuthRedirect?: boolean } = {},
): Promise<string[]> {
  const { data } = await http.get<{ items: string[] }>(
    `/datasources/${datasourceId}/schemas`,
    { params: { db }, ...(opts.skipAuthRedirect ? { skipAuthRedirect: true } : {}) },
  )
  return data.items ?? []
}

/**
 * 列出指定库下当前用户可见的表 / 集合。
 *
 * schema 只有 PostgreSQL 用（该层级的第三级），且**必填**——后端缺了会 400，
 * 不会猜一个默认值（猜错就是把另一个 schema 的表当成这个 schema 的）。
 */
export async function listTables(
  datasourceId: number,
  db: string,
  schema?: string,
): Promise<string[]> {
  const { data } = await http.get<{ items: string[] }>(
    `/datasources/${datasourceId}/tables`,
    { params: { db, ...(schema ? { schema } : {}) } },
  )
  return data.items ?? []
}

/** 列出表的字段名，供 SQL 编辑器做列名补全。 */
export async function listColumns(
  datasourceId: number,
  db: string,
  table: string,
  schema?: string,
): Promise<string[]> {
  const { data } = await http.get<{ items: string[] }>(
    `/datasources/${datasourceId}/columns`,
    { params: { db, table, ...(schema ? { schema } : {}) } },
  )
  return data.items ?? []
}

/**
 * 一次取回整库的表结构（表名 + 字段名）。
 *
 * SQL 编辑器要提示 `别名.` 之后的字段，而别名指向哪张表得先解析语句才知道。
 * 逐表调 listColumns 会随着输入不断发请求、且每次都要等一次往返，
 * 所以这里一次性拿全库、在内存里缓存，由前端解析别名后直接查表。
 *
 * 后端只返回当前用户有读权限的表；数据源类型不支持批量读取（Mongo / Redis）
 * 时返回空数组，不报错——补全拿不到不影响查询。
 *
 * `skipAuthRedirect` 必须为 true 的场合：提交工单页用它取字段补全的数据，
 * 而申请人很可能**还没有**该库的授权（正向 DBA 申请中）。后端此时回 403
 * 「no permission on this database」，走统一拦截器就会清会话跳登录——
 * 于是「没授权」被误报成「权限已变更，请重新登录」。这里显式跳过跳转，
 * 由调用方把 403 当普通的「没有字段提示」处理。会话本身没问题，不该被清。
 */
export async function getSchema(
  datasourceId: number,
  db: string,
  opts: { skipAuthRedirect?: boolean; schema?: string } = {},
): Promise<TableColumns[]> {
  const { data } = await http.get<{ items: TableColumns[] }>(
    `/datasources/${datasourceId}/schema`,
    {
      params: { db, ...(opts.schema ? { schema: opts.schema } : {}) },
      ...(opts.skipAuthRedirect ? { skipAuthRedirect: true } : {}),
    },
  )
  return data.items ?? []
}

// ---------- 查询 ----------

export async function executeSQL(payload: {
  datasource_id: number
  database: string
  /** PostgreSQL 必填：schema 名。后端缺了会 400，不会猜默认值。 */
  schema?: string
  /** 选填，仅写入审计明细便于追溯；鉴权按库判定，不参与放行 */
  tables?: string[]
  sql: string
  row_limit?: number
}): Promise<QueryResult> {
  const { data } = await http.post<QueryResult>('/query/sql', payload, {
    // 后端执行超时是 QUERY_TIMEOUT_SEC（默认 30s，超时主动中断并回 500），
    // axios 全局 60s 只是覆盖默认档位。部署若把 QUERY_TIMEOUT_SEC 调大
    // （大表 count(*) 等全表扫描确实需要更久），必须确认这里也够用，
    // 否则前端会在后端还在跑时先报超时——与 exportQuery 的 90s 同一取舍。
    timeout: 90_000,
  })
  return data
}

/**
 * 导出查询结果为 Excel。
 *
 * 与 executeSQL / executeMongo 的区别：多一道「这个数据源是否批了导出」
 * 的权限闸门（授权记录上的 can_export），所以前端需要按数据源判断
 * 按钮可见性，而不是按人判断。
 *
 * 后端用同一份凭证重新执行同一条语句再生成文件，所以这里必须把查询
 * 参数原样传过去——不是把前端表格里的数据回传。
 *
 * 失败时后端回 JSON（{error}），成功时回二进制。用 responseType: 'blob'
 * 之后，错误响应也会是 blob，需要在这里读出来转成可读的 Error。
 */
export async function exportQuery(payload: {
  datasource_id: number
  /** 三种数据源共用一个导出接口，后端按 type 分派 */
  type: 'sql' | 'mongo' | 'redis'
  database?: string
  /** PostgreSQL 必填：schema 名（与 executeSQL 同一口径）。 */
  schema?: string
  collection?: string
  /** Mongo 原生命令，与 collection/filter 二选一 */
  command?: string
  filter?: string
  sql?: string
  /** Redis：精确 key，与 pattern 二选一 */
  key?: string
  /** Redis：SCAN 模式 */
  pattern?: string
  /** Redis：落在哪个 db，不传按 0（与查询接口同一个字段，鉴权与导出闸门都按它判定） */
  db?: number
  row_limit?: number
  filename?: string
}): Promise<{ blob: Blob; filename: string; truncated: boolean }> {
  const res = await http.post('/query/export', payload, {
    // 超时要比后端自己的执行超时略长，但不能长太多。
    //
    // 后端 querysvc 的执行超时是 QUERY_TIMEOUT_SEC（默认 30s），
    // 超了会由后端主动中断并返回 500。若前端设 300s，用户要点完之后
    // 干等 5 分钟才见到失败——而真正的失败信息后端在 30s 时就已经给了。
    // 这里的余量只用来覆盖"查询已跑完、xlsx 生成 + 传输"这段：
    // 90s 足够 2 万行生成与下载，又不会把失败反馈拖到无法忍受。
    //
    // 若部署时把 QUERY_TIMEOUT_SEC 调到 60 以上，这里要同步放大，
    // 否则会在后端还在跑的时候就把请求判超时。
    timeout: 90_000,
    responseType: 'blob',
    // 只豁免 403，让 401 继续走全局拦截器。
    //
    // 为什么必须豁免 403：全局拦截器遇到 403 会 clearSession() 并跳 /login。
    // 而「这个库没批导出」是与登录无关的权限拒绝（开发者本人有效），
    // 走全局拦截器会把人直接踢下线，看起来像账号出问题，实际只是点错了库。
    //
    // 为什么必须保留 401：token 过期时用户必须被送回登录页。
    // 若这里写成 `() => true`（对所有状态码都放行），401 也会被吞掉，
    // 用户只会看到「导出失败（HTTP 401）」，页面却停在那里不跳转——
    // 那比原来的行为更糟。所以豁免范围只到 403。
    validateStatus: (status) => (status >= 200 && status < 300) || status === 403,
  })

  // 403：后端回的是 JSON 错误体，但 responseType 是 blob，
  // 全局拦截器读 err.response.data.error 只会拿到 Blob，
  // 提示会退化成 "[object Blob]"。所以在这里自己读出来。
  if (res.status === 403) {
    throw new Error(await readBlobError(res.data as Blob, res.status))
  }
  const blob = res.data as Blob

  return {
    blob,
    filename: filenameFromHeader(res.headers['content-disposition']),
    truncated: res.headers['x-export-truncated'] === '1',
  }
}

/**
 * 从错误响应里读出可读的错误文案。
 *
 * 导出接口出错时回的是 JSON（没挂 responseType 的普通接口能直接读 data.error），
 * 但这里 data 已经是 Blob。必须手动 text() + JSON.parse，
 * 否则用户只能看到一句 "[object Blob]"。
 */
async function readBlobError(blob: Blob | undefined, status: number): Promise<string> {
  if (!blob) return `导出失败（HTTP ${status}）`
  try {
    const text = await blob.text()
    const msg = JSON.parse(text).error
    if (typeof msg === 'string' && msg) return msg
  } catch {
    // 不是 JSON（网关返回 HTML 错误页之类），走下面的兜底
  }
  // 走到这里说明后端没有给 JSON 错误体（网关错误页之类）。
  // 401 已经交给全局拦截器，这里保留一句兜底只为兜住极端情况。
  if (status === 403) return '当前授权不包含导出权限，请到「申请授权」页申请'
  if (status === 401) return '登录已过期，请重新登录'
  return `导出失败（HTTP ${status}）`
}

/**
 * 把 blob 落到本地磁盘。
 *
 * 用一次性的 <a download> 而不是 window.open：后者会被浏览器当成弹窗拦截，
 * 而这里要的是「点了就下载」，不打开新标签页。
 * objectURL 必须回收，否则每导一次就泄漏一份完整文件的引用。
 */
export function saveBlob(blob: Blob, filename: string) {
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = filename
  document.body.appendChild(a)
  a.click()
  document.body.removeChild(a)
  // 立刻 revoke 在某些浏览器里会让下载中断，推迟一拍更稳。
  setTimeout(() => URL.revokeObjectURL(url), 10_000)
}

/**
 * 从 Content-Disposition 取文件名，优先用 RFC 5987 的 filename*，
 * 它才是能正确带中文的那一份（filename 被后端降级成了下划线）。
 */
function filenameFromHeader(header: unknown): string {
  const fallback = 'query_result.xlsx'
  if (typeof header !== 'string' || !header) return fallback
  const star = /filename\*=UTF-8''([^;]+)/i.exec(header)
  if (star) {
    try {
      return decodeURIComponent(star[1].trim())
    } catch {
      // 编码坏了就退回到普通 filename
    }
  }
  const plain = /filename="?([^";]+)"?/i.exec(header)
  return plain ? plain[1].trim() : fallback
}

export async function executeRedis(payload: {
  datasource_id: number
  /**
   * Redis 的 db 号，不传按 0。数据源不绑定 db（一个数据源覆盖整个实例），
   * 每次查询自己指定落在哪个 db；鉴权对象 ds:<id>:<db>:<key> 用的也是它。
   */
  db?: number
  key?: string
  pattern?: string
  row_limit?: number
}): Promise<RedisQueryResult> {
  const { data } = await http.post<RedisQueryResult>('/query/redis', payload)
  return data
}

/**
 * 按 key 取值，供数据更新工单的「界面编辑值」使用。
 *
 * 与 executeRedis 的区别：只接受精确 key（不带通配符），返回 ttl_ms 与元素总数。
 * 后端鉴权与查询同构（同一套 key 级候选），无权限时返回 403。
 */
export async function previewRedisKey(payload: {
  datasource_id: number
  /** 落在哪个 db，不传按 0（与查询接口同一个字段） */
  db?: number
  key: string
}): Promise<RedisKeyPreview> {
  const { data } = await http.post<RedisKeyPreview>('/redis/key/preview', payload)
  return data
}

/** 测试数据源连接。不写库，只验证配置能否连上。 */
export async function testDatasourceConnection(payload: {
  type: DatasourceType | string
  host: string
  port: number
  database?: string
  username?: string
  /** 编辑场景可留空，后端会用已存的密码测试 */
  password?: string
  /** 仅 MongoDB：账号所在的认证库，留空回落 admin */
  auth_source?: string
  /** 连接高级参数，必须与保存时一致的同一套 */
  options?: Record<string, string>
  datasource_id?: number
}): Promise<TestConnResult> {
  const { data } = await http.post<TestConnResult>('/datasources/test', payload)
  return data
}

/** 执行 MongoDB 查询。两种形式二选一：传 command，或传 collection+filter。 */
export async function executeMongo(payload: {
  datasource_id: number
  database?: string
  collection?: string
  filter?: string
  command?: string
  row_limit?: number
}): Promise<QueryResult> {
  const { data } = await http.post<QueryResult>('/query/mongo', payload)
  return data
}

// ---------- 组管理（仅超级管理员） ----------

export async function listGroups(): Promise<UserGroup[]> {
  const { data } = await http.get<{ items: UserGroup[] }>('/groups')
  return data.items ?? []
}

export async function createGroup(input: {
  name: string
  description: string
}): Promise<number> {
  const { data } = await http.post<{ id: number }>('/groups', input)
  return data.id
}

export async function updateGroup(
  id: number,
  input: { name: string; description: string },
): Promise<void> {
  await http.put(`/groups/${id}`, input)
}

/**
 * 删除组。
 *
 * 组员不会被删除，只会变成「未分组」——后端靠外键 ON DELETE SET NULL 保证。
 * 前端文案要如实说明，否则管理员会以为人也没了。
 */
export async function deleteGroup(id: number): Promise<void> {
  await http.delete(`/groups/${id}`)
}

// ---------- 用户管理（仅超级管理员） ----------

export async function listUsers(filter: UserFilter = {}): Promise<UserView[]> {
  const params: Record<string, string> = {}
  if (filter.keyword) params.keyword = filter.keyword
  if (filter.role) params.role = filter.role
  if (filter.status?.length) params.status = filter.status.join(',')
  if (filter.ungrouped) params.ungrouped = '1'
  else if (filter.group_id != null) params.group_id = String(filter.group_id)

  const { data } = await http.get<{ items: UserView[] }>('/users', { params })
  return data.items ?? []
}

/**
 * 新建用户。
 *
 * 密码由后端随机生成，返回体里的 password 是明文唯一一次出现的地方：
 * 调用方必须立刻展示给管理员转交，绝不能存到 localStorage / sessionStorage。
 */
export async function createUser(input: {
  username: string
  /** 展示用姓名，选填；不参与登录与鉴权。 */
  display_name?: string
  email: string
  role: Role
  status?: Exclude<UserStatus, 'deleted'>
  group_id?: number | null
}): Promise<{ id: number; password: string }> {
  const { data } = await http.post<{ id: number; password: string }>('/users', input)
  return data
}

/**
 * 修改用户资料。
 *
 * **整体替换**：display_name 与 email 一样，不传就是清空。
 * 只想改角色时也必须把姓名原样带上，否则会把它抹掉。
 */
export async function updateUser(
  id: number,
  input: { display_name: string; email: string; role: Role; group_id?: number | null },
): Promise<void> {
  await http.put(`/users/${id}`, input)
}

/**
 * 取当前登录者（id / 用户名 / 姓名）。
 *
 * **不返回角色**：菜单按登录时写进本地会话的角色渲染，鉴权在后端每一处判定里。
 * 再给一个「库里当前角色」会造出第二个口径，而它与 token 里的角色可能不同。
 *
 * 姓名是会被超管修改的展示字段，登录时写进本地会话的那份会过期，
 * 需要展示姓名的地方都应现查，而不是读 getCurrentUser()。
 */
export async function getMe(): Promise<MeProfile> {
  const { data } = await http.get<MeProfile>('/me')
  return data
}

export async function setUserStatus(
  id: number,
  status: Exclude<UserStatus, 'deleted'>,
): Promise<void> {
  await http.post(`/users/${id}/status`, { status })
}

/** 重置密码，返回新的明文密码（只此一次）。 */
export async function resetUserPassword(id: number): Promise<string> {
  const { data } = await http.post<{ password: string }>(`/users/${id}/reset-password`)
  return data.password
}

/**
 * 修改自己的密码。
 *
 * 走 /me/password 而不是 /users/:id/password：后端按 token 里的身份改，
 * 路径里不带 id，前端也就没有「传错 id 改到别人」这条路径。
 *
 * 成功不改本地会话：当前 token 在有效期内继续可用，用户不必重新登录。
 * 这与「停用账号后已签发 token 仍能用满 12 小时」是同一口径的取舍，
 * 要的是「改密不打断正在进行的操作」，代价是其他设备上的旧会话不会立刻失效。
 */
export async function changeOwnPassword(oldPassword: string, newPassword: string): Promise<void> {
  await http.post('/me/password', { old_password: oldPassword, new_password: newPassword })
}

/**
 * 逻辑删除用户。
 *
 * 不是物理删除：历史授权与审批记录保留在其用户 ID 下，
 * 用户名会被改写为 `<原名>#deleted#<ID>`，原名立即可分配给新账号。
 * 不可恢复。
 */
export async function deleteUser(id: number): Promise<void> {
  await http.delete(`/users/${id}`)
}

// ---------- 数据更新工单 ----------

/** 执行类请求的超时：审批通过会在请求内同步等全部语句执行完，回滚同理。 */
const CHANGE_TICKET_HTTP_TIMEOUT_MS = 10 * 60 * 1000

/** 后端一次最多返回的工单条数（见 store.list 的 limit 200）：超出部分不会返回，UI 要明说。 */
export const CHANGE_LIST_LIMIT = 200

/**
 * 提交数据更新工单：一张工单 + N 条语句。
 *
 * `statements` 按执行顺序给出，所有语句属于同一张工单，后端**不拆分**。
 * 后端会先逐条校验语句形态、再确认数据源账号有写权限、再为每条生成回滚语句，
 * 任何一步不过都会以 400 拒绝（指明第几条）并且一张都不建。
 */
export async function createChangeTicket(payload: {
  datasource_id: number
  database: string
  /**
   * PostgreSQL 必填：目标 database 名（迁移 0042）。
   *
   * 与 database 的区别：PG 的 database 是**实例下的库**，而 database 字段在
   * PG 上填的是 schema。其它类型不传。
   */
  db_name?: string
  /** 变更说明：为什么改、改什么、影响范围，一段话写完。 */
  description: string
  /** 只提交变更语句：回滚语句由平台生成，接口不再接收。 */
  statements: { sql_text: string }[]
  /**
   * 定时执行时刻（RFC3339，带时区偏移或 Z）。不传表示立即执行。
   *
   * 传空串与不传等价（后端两种都当立即执行），但提交页**不传**而不是传空：
   * 「缺省」与「空」在语义上是同一件事，只保留一种写法。
   */
  scheduled_at?: string
}): Promise<{ id: number }> {
  // payload 整体 POST：新增的 scheduled_at 随同发出，不需要逐字段搬运。
  const { data } = await http.post<{ id: number }>('/change-tickets', payload)
  return { id: data.id }
}

/** 一张工单的详情（父单 + 全部子单）。申请人本人或 DBA 可查，其余 404。 */
export async function getChangeTicket(id: number): Promise<ChangeTicket> {
  const { data } = await http.get<ChangeTicket>(`/change-tickets/${id}`)
  return data
}

export async function listMyChangeTickets(): Promise<ChangeTicket[]> {
  const { data } = await http.get<{ items: ChangeTicket[] }>('/change-tickets/mine')
  return data.items ?? []
}

/** DBA 按状态查看工单。status 为空表示全部。 */
export async function listChangeTickets(status = 'pending'): Promise<ChangeTicket[]> {
  const { data } = await http.get<{ items: ChangeTicket[] }>('/change-tickets', {
    params: { status },
  })
  return data.items ?? []
}

/**
 * 审批通过。通过即自动执行全部语句，请求会等到跑完为止：
 * 每条语句的上限是 CHANGE_EXEC_TIMEOUT_SEC（默认 300 秒），所以超时按「单条超时 × 条数」给。
 * 超时断开不代表没执行——后端用的是独立 ctx，语句照跑、状态照落库，刷新即可看到进度。
 */
export async function approveChangeTicket(
  id: number,
  comment: string,
  count: number,
): Promise<ChangeTicketResult> {
  const { data } = await http.post<ChangeTicketResult>(`/change-tickets/${id}/approve`, { comment }, {
    timeout: CHANGE_TICKET_HTTP_TIMEOUT_MS * Math.max(1, count),
  })
  return data
}

export async function rejectChangeTicket(id: number, comment: string): Promise<void> {
  await http.post(`/change-tickets/${id}/reject`, { comment })
}

export async function cancelChangeTicket(id: number): Promise<void> {
  await http.post(`/change-tickets/${id}/cancel`)
}

/**
 * 执行整张工单：approved 的首跑，或 failed / partial_failed 的「继续执行」
 * （从失败的那一条重跑，已执行的跳过）。
 */
export async function executeChangeTicket(id: number, count: number): Promise<ChangeTicketResult> {
  const { data } = await http.post<ChangeTicketResult>(`/change-tickets/${id}/execute`, undefined, {
    timeout: CHANGE_TICKET_HTTP_TIMEOUT_MS * Math.max(1, count),
  })
  return data
}

/** 整单逆序回滚：从最后一条生效的开始，遇失败即停。已回滚 / 未生效的跳过，失败的可重试。仅 DBA / 超管。 */
export async function rollbackChangeTicket(id: number, count: number): Promise<ChangeTicketResult> {
  const { data } = await http.post<ChangeTicketResult>(`/change-tickets/${id}/rollback`, undefined, {
    timeout: CHANGE_TICKET_HTTP_TIMEOUT_MS * Math.max(1, count),
  })
  return data
}

/**
 * 把工单里某一条停在「执行中」的语句放回待执行。仅 DBA / 超管。
 * 场景只有一个：语句跑完了、结果没能写进工单表——此时执行、回滚都停在它这里。
 * 推回时后端会在 exec_error 里留言：这条语句可能已经生效，重新执行就是再跑一遍。
 * seq 是工单内的执行顺序（从 1 起）。
 */
export async function recoverChangeItem(
  id: number,
  seq: number,
): Promise<{ ticket_id: number; seq: number; status: ChangeTicketStatus }> {
  const { data } = await http.post(`/change-tickets/${id}/items/${seq}/recover`)
  return data
}

/**
 * 标记工单里某一条语句「前向核实未生效、无需回滚」：仅限前向结果未定的 failed / rollback_failed。
 * 用于回滚语句本来就不适用、卡住整单逆序回滚的语句；note 是 DBA 的核实说明（必填）。
 */
export async function skipItemRollback(
  id: number,
  seq: number,
  note: string,
): Promise<{ ticket_id: number; seq: number; status: ChangeTicketStatus }> {
  const { data } = await http.post(`/change-tickets/${id}/items/${seq}/skip-rollback`, { comment: note })
  return data
}

/** 通知配置（仅超管）。响应不含凭据值，只有「是否已配置」标志。 */
export async function getNotifyConfig(): Promise<NotifyConfig> {
  const { data } = await http.get<NotifyConfig>('/notify/config')
  return data
}

/**
 * 保存通知配置。
 *
 * webhook / secret **留空表示不修改**（与数据源密码同约定）：密钥不回显，
 * 页面上永远是空的，把空当清空会让「只改一下对外地址」抹掉机器人凭据。
 * 真的要清空走 clear: true。
 *
 * base_url 相反：**总是传字符串，空串表示清空**。它不是秘密、页面上回显着，
 * 「把输入框删空」对管理员来说就是「不要这个地址」。用 `|| undefined` 传
 * 会让请求里根本没有这个字段（后端按不修改处理），而界面以为已经清掉。
 */
export async function saveNotifyConfig(input: {
  enabled: boolean
  webhook?: string
  secret?: string
  /** 传空串＝清空；不传＝不修改 */
  base_url?: string
  clear?: boolean
}): Promise<NotifyConfig> {
  const { data } = await http.put<NotifyConfig>('/notify/config', input)
  return data
}

/**
 * 发一条测试消息。同步等结果：点按钮的人要的是「现在到底发不发得出去」，
 * 而不是一个「已提交」。失败时后端把渠道原因（已脱敏）带在 error 里。
 */
export async function testNotifyConfig(input: {
  webhook?: string
  secret?: string
}): Promise<{ ok: boolean }> {
  const { data } = await http.post<{ ok: boolean }>('/notify/test', input)
  return data
}

// ---------- 审计日志（仅超管） ----------

/**
 * 分页查询审计日志。
 *
 * 后端只给 superadmin 开这条路（路由中间件 + handler 内二次校验）：
 * 日志里同时有「谁审批了谁」「谁改了通知配置」「谁被提成超管」，
 * 读取者必须比被审计对象高一档，否则审计只对低权限角色生效。
 *
 * 空字段一律不传（置 undefined 会被 axios 丢掉）：后端把「参数不存在」
 * 解释成「不限」，而传空串进去会让 action = '' 这种条件把结果清空。
 */
export async function listAuditLogs(filter: AuditLogFilter = {}): Promise<AuditLogPage> {
  const { data } = await http.get<AuditLogPage>('/audit-logs', { params: filter })
  return { ...data, items: data.items ?? [] }
}

/**
 * 取审计动作清单（用于过滤下拉）。
 *
 * 从数据里 DISTINCT 出来，不是前端写死的枚举：动作名散落在各 handler，
 * 手维护的清单一定漏项，而漏掉的项表现成「这个动作的记录搜不到」。
 */
export async function listAuditActions(): Promise<string[]> {
  const { data } = await http.get<{ items: string[] }>('/audit-logs/actions')
  return data.items ?? []
}

// ---------- 个人访问令牌 ----------

export async function listMyTokens(): Promise<AccessToken[]> {
  const { data } = await http.get<{ items: AccessToken[] }>('/tokens/mine')
  return data.items ?? []
}

/**
 * 创建令牌。必须带当前密码：令牌是长期凭证（默认 90 天），
 * 仅凭会话就能签发等于「谁短暂拿到过会话，谁就能留一个长期后门」。
 *
 * 密码错误时后端返回 400（不是 401）——401 会被拦截器清会话踢回登录页，
 * 而用户只是输错了密码。
 */
export async function createToken(input: {
  name: string
  ttl_days?: number
  password: string
}): Promise<CreatedAccessToken> {
  const { data } = await http.post<CreatedAccessToken>('/tokens', input)
  return data
}

/**
 * 删除自己的令牌。**物理删除、即时生效**，删掉之后无法恢复，也无法再查看。
 *
 * 别人的 id 一律 404（不是 403）：后端刻意不区分「不存在」与「不是你的」，
 * 而 403 还会被拦截器当成掉线清会话。
 */
export async function deleteToken(id: number): Promise<void> {
  await http.delete(`/tokens/${id}`)
}

/** 全平台令牌（仅超管），用于排查与止血。 */
export async function listAllTokens(): Promise<AccessToken[]> {
  const { data } = await http.get<{ items: AccessToken[] }>('/admin/tokens')
  return data.items ?? []
}

/** 超管禁用 / 启用任意令牌。禁用后客户端立刻失效，但行保留、可再启用。 */
export async function setTokenDisabled(id: number, disabled: boolean): Promise<void> {
  await http.post(`/admin/tokens/${id}/disable`, { disabled })
}

/** 超管删除任意令牌（物理删除，不可恢复）。 */
export async function adminDeleteToken(id: number): Promise<void> {
  await http.delete(`/admin/tokens/${id}`)
}

// ---------- 跨环境工单流转 ----------

/** 流转接口的返回。 */
export interface PromoteTicketResult {
  /** 新工单的 id（已进入待审批）。 */
  id: number
  /** 原单 id。 */
  promoted_from: number
  /** 目标数据源的环境名，用于提示「已流转到生产」。 */
  env_name: string
  /** 目标数据源名字。 */
  datasource: string
  /**
   * false 表示**新单建成了、但流转记录没写上**。
   *
   * 必须按 warning 提示而不是当成功报：原单此时仍显示「可流转」，
   * 再点一次就是在生产上多建一张单。后端刻意回 201 而不是 500——
   * 回 500 会让人以为没成功而重试，那才是真正的危害。
   */
  promotion_recorded?: boolean
  warning?: string
  /**
   * true 表示这张单是并发撞车后**没能撤掉**的残留重复单：另一路已经把
   * 同一张原单流转成功了。它仍然是一张正常的待审批单（库里有记录、能批能执行），
   * 但批准前必须先核实目标库的实际状态，否则同一段变更会被执行两次。
   * 前端据此在成功提示里给强警告，而不是普通的 success。
   */
  duplicate?: boolean
}

/**
 * 把一张**全部语句执行成功且未被回滚**的工单流转到另一个**同类型**的数据源。
 *
 * 目标可以是任意同类型数据源，不要求同环境、同应用或任何配对关系：
 * 「该不该上这个库」由操作人自选、审批人把关，平台不预设归类。
 *
 * 生成的是普通的待审批工单：快照、回滚语句、探写权限都由后端重做一遍
 * （目标库是另一台机器，原单的快照在那边毫无意义）。
 *
 * target_database 留空则继承原单的库名。类型不同、与源是同一个数据源、
 * 已流转过、未执行成功（含部分成功）、已回滚都会以 409 拒绝，
 * 工单不存在或不属于你则以 404（不区分「没有」与「不是你的」）。
 */
export async function promoteChangeTicket(
  id: number,
  payload: {
    target_datasource_id: number
    target_database?: string
    /**
     * PostgreSQL 的目标 database。留空则继承原单的 db_name；
     * 原单是迁移 0042 之前的存量单（没有 db_name）时，后端回 409 要求填写——
     * 它不会替人猜一个库，那会把语句发到没打算改的库上。
     */
    target_db_name?: string
  },
): Promise<PromoteTicketResult> {
  const { data } = await http.post<PromoteTicketResult>(`/change-tickets/${id}/promote`, payload)
  return data
}

/**
 * 校验一批语句是否正确（不执行）。
 *
 * 与 executeSQL 的区别：它**不会**执行语句，可以随用户的输入反复调用。
 * 后端做两层检查——本地形态检查（引号/括号/逗号）与连库检查
 * （把语句交给目标库解析，不执行）；连库检查拿不到连接时
 * 只返回本地结论，此时 probed 为 false。
 *
 * datasource_id 为 0 表示还没选数据源，只做本地检查。
 */
export async function validateSql(payload: {
  datasource_id?: number
  database?: string
  /** PostgreSQL 用的 schema 名。不传时后端只做本地形态检查，不连库。 */
  schema?: string
  statements: string[]
  mode: 'query' | 'change'
}): Promise<SqlValidateResult> {
  const { data } = await http.post<SqlValidateResult>('/sql/validate', payload)
  return data
}
