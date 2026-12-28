/**
 * isPrivilegedRole 的契约测试。
 *
 * 这个函数现在是 9 处前端角色判断的唯一入口（菜单显隐、路由守卫、页面兜底），
 * 它的边界一旦变了，表现为「某个角色突然进不去页面」或「管理角色看到不该看到的入口」，
 * 而且这些症状分散在不同页面，很难一眼归因。所以把边界钉在这里。
 *
 * 重点不是「dba 返回 true」这种显而易见的，而是 false 的那一半：
 * **空串 / undefined / 未知角色 / 大小写不一致 / 带空格 一律 false**。
 * 调用方据 false 走「低权限」分支，是 fail-closed 的方向；
 * 如果哪天有人把它改成「不是管理角色就拒绝」，这些用例会提醒他代价。
 */
import { describe, expect, it, vi } from 'vitest'
import { AxiosError } from 'axios'
import {
  dingTalkSyncRequestConfig,
  httpClient,
  isPrivilegedRole,
  listSchemas,
  parseJsonBigintSafe,
  syncDingTalkNow,
  toBusinessError,
  withCode,
} from './client'

describe('isPrivilegedRole', () => {
  it('管理角色返回 true', () => {
    expect(isPrivilegedRole('dba')).toBe(true)
    expect(isPrivilegedRole('superadmin')).toBe(true)
  })

  it('普通角色返回 false', () => {
    expect(isPrivilegedRole('developer')).toBe(false)
  })

  it('身份缺失或畸形一律返回 false', () => {
    // localStorage 被清、JSON 解析失败时 getCurrentUser() 返回 null，
    // 调用方会传 undefined 进来
    expect(isPrivilegedRole(null)).toBe(false)
    expect(isPrivilegedRole(undefined)).toBe(false)
    expect(isPrivilegedRole('')).toBe(false)
    // 后端 Role.Valid() 会拒绝这些值，但手改 localStorage 或直接改库
    // 仍可能让它们出现；不能让它们被当成管理角色
    expect(isPrivilegedRole('DBA')).toBe(false)
    expect(isPrivilegedRole(' dba')).toBe(false)
    expect(isPrivilegedRole('dba ')).toBe(false)
    expect(isPrivilegedRole('admin')).toBe(false)
    expect(isPrivilegedRole('*')).toBe(false)
  })
})

/**
 * withCode 的契约测试。
 *
 * 拦截器会把 axios 的 AxiosError 换成一个**新的 Error**，原始 `response` 随之
 * 丢失——调用方能不能拿到 body / status / code 全靠这个函数。它写错时的表现是
 * 「409 与『已停用 N 个』两个分支在生产里根本不可达」，页面上看不出任何异常，
 * 所以边界必须钉在这里。
 */
function fakeAxiosErr(partial: Record<string, unknown>): AxiosError<{ error?: string }> {
  return partial as unknown as AxiosError<{ error?: string }>
}

describe('withCode', () => {
  it('exposeErrorBody 打开时挂上对象形态的后端响应体', () => {
    const e = withCode(
      new Error('x'),
      fakeAxiosErr({
        config: { exposeErrorBody: true },
        response: { status: 409, data: { error: '已有一次离职同步正在进行', disabled: 3 } },
      }),
    )
    expect((e as Error & { data?: unknown }).data).toEqual({
      error: '已有一次离职同步正在进行',
      disabled: 3,
    })
    expect((e as Error & { status?: number }).status).toBe(409)
  })

  it('exposeErrorBody 打开但 body 不是对象（网关 HTML / 二进制）时不挂', () => {
    for (const data of ['<html>502 Bad Gateway</html>', [1, 2, 3], null]) {
      const e = withCode(
        new Error('x'),
        fakeAxiosErr({ config: { exposeErrorBody: true }, response: { status: 502, data } }),
      )
      expect((e as Error & { data?: unknown }).data).toBeUndefined()
    }
  })

  it('没开 exposeErrorBody 时一律不挂 body（后端错误体不扩散给所有调用方）', () => {
    const e = withCode(
      new Error('x'),
      fakeAxiosErr({ config: {}, response: { status: 500, data: { error: '内部字段' } } }),
    )
    expect((e as Error & { data?: unknown }).data).toBeUndefined()
  })

  it('拦截器打下的 authRedirected 标记必须搬到新 Error 上', () => {
    // 拦截器会把 AxiosError 换成一个新 Error，原始 err 上的标记不搬过来，
    // reportError 就永远看不到它 → 页面每次都会多弹一条 toast。
    const e = withCode(new Error('x'), fakeAxiosErr({ config: {}, authRedirected: true }))
    expect((e as Error & { authRedirected?: boolean }).authRedirected).toBe(true)
  })

  it('没有标记时不得凭空造一个', () => {
    const e = withCode(new Error('x'), fakeAxiosErr({ config: {}, response: { status: 403 } }))
    expect((e as Error & { authRedirected?: boolean }).authRedirected).toBeUndefined()
  })

  it('没有响应（超时 / 断网）时带出 axios 的 code', () => {
    const e = withCode(new Error('x'), fakeAxiosErr({ config: {}, code: 'ECONNABORTED' }))
    expect((e as Error & { code?: string }).code).toBe('ECONNABORTED')
    // 没有 response 就没有 status：调用方靠这一点区分「结果未知」与「后端明确拒绝」。
    expect((e as Error & { status?: number }).status).toBeUndefined()
  })
})

describe('dingTalkSyncRequestConfig', () => {
  it('超时必须比后端 10 分钟上限更长，且必须开 exposeErrorBody', () => {
    const cfg = dingTalkSyncRequestConfig()
    // 后端手动同步的独立 ctx 上限是 10 分钟：前端先断会把一次成功的同步报成失败，
    // 而后台照常停用人。
    expect(cfg.timeout).toBeGreaterThan(10 * 60 * 1000)
    // 关掉的话，页面读不到 body 里的「已停用 N 个」，只会显示「同步没有执行」。
    expect(cfg.exposeErrorBody).toBe(true)
  })
})

/**
 * parseJsonBigintSafe 的契约测试：数据查询页 BIGINT 精度丢失的修复点。
 *
 * 后端把 int64/uint64 列序列化成 JSON 数字（如 9007199254740993），浏览器
 * JSON.parse 读成 double 会变成 9007199254740992——页面看着有值，其实已经错了。
 * 这个函数把「double 装不下」的整数按原文保留为字符串。
 *
 * 变异哨兵：
 *   - 去掉 client.ts 里的 transformResponse →「响应链路」那条会红（解析回普通 number 丢精度）；
 *   - 把 reviver 里的安全整数判据换成 `exact === value` 之类只比数值的写法 →
 *     「超过 2^53」那条会红（9007199254740993 会被就近取整成 9007199254740992 的 number 返回）。
 */
describe('parseJsonBigintSafe', () => {
  it('超过 2^53 的整数保留原文为字符串', () => {
    const parsed = parseJsonBigintSafe('{"id":9007199254740993}') as { id: unknown }
    expect(parsed.id).toBe('9007199254740993')
    // 修复前 JSON.parse 会得到 9007199254740992——断言它已不再出现
    expect(typeof parsed.id).toBe('string')
  })

  it('安全整数、负数、0 仍返回 number（不改变原有行为）', () => {
    const parsed = parseJsonBigintSafe('{"a":42,"b":-7,"c":0,"d":9007199254740991}') as Record<
      string,
      unknown
    >
    expect(parsed.a).toBe(42)
    expect(parsed.b).toBe(-7)
    expect(parsed.c).toBe(0)
    expect(parsed.d).toBe(9007199254740991)
    expect(typeof parsed.d).toBe('number')
  })

  it('小数 / 指数 / 对象内数字：安全整数保留 number，其余按原文保留字符串', () => {
    const parsed = parseJsonBigintSafe(
      '{"f":0.1,"e":1.5e300,"nested":{"big":9007199254740995},"arr":[9007199254740997]}',
    ) as Record<string, unknown>
    // 0.1 / 1.5e300 即便 double 能表示，展示层也只做 String(v)，保留原文无副作用
    expect(parsed.f).toBe('0.1')
    expect(parsed.e).toBe('1.5e300')
    expect(parsed.nested).toEqual({ big: '9007199254740995' })
    expect(parsed.arr).toEqual(['9007199254740997'])
  })

  it('嵌套整数与字符串里的数字不被误改写', () => {
    const parsed = parseJsonBigintSafe('{"s":"9007199254740993","n":9007199254740993}') as {
      s: unknown
      n: unknown
    }
    expect(parsed.s).toBe('9007199254740993')
    expect(parsed.n).toBe('9007199254740993')
  })

  it('字符串字面量内的数字 / 转义序列不被误伤', () => {
    const parsed = parseJsonBigintSafe(
      '{"a":"1","b":"q\\"9007199254740993","c":"\\u0031"}',
    ) as Record<string, unknown>
    expect(parsed.a).toBe('1')
    expect(parsed.b).toBe('q"9007199254740993')
    expect(parsed.c).toBe('1')
  })

  it('响应链路：HTTP 返回的 JSON 经 transformResponse 后大整数不丢精度（变异哨兵）', async () => {
    const g = globalThis as unknown as { localStorage?: unknown }
    const prevStorage = g.localStorage
    g.localStorage = { getItem: () => null, setItem: () => {}, removeItem: () => {} }
    const defaults = httpClient.defaults as { adapter?: unknown }
    const prevAdapter = defaults.adapter
    const body = '{"columns":["id"],"rows":[[9007199254740993]],"row_count":1}'
    // transformResponse 是数组式配置：axios 会把 config 里传入的数组**整体覆盖**
    // 默认转换链（见 axios mergeConfig），自定义 adapter 返回的字符串会直接交给
    // 这里这一条，不存在「默认 JSON.parse 先跑一遍」的问题。
    // transformResponse 是数组式配置：axios 会把 config 里传入的数组**整体覆盖**
    // 默认转换链（见 axios mergeConfig），自定义 adapter 返回的字符串会直接交给
    // 这里这一条，不存在「默认 JSON.parse 先跑一遍」的问题。
    defaults.adapter = async (cfg: unknown) => ({
      data: body,
      status: 200,
      statusText: 'OK',
      headers: {},
      config: cfg as never,
      request: {},
    })
    try {
      const res = await httpClient.post('/query/sql', {})
      expect(typeof (res.data as { rows: unknown[][] }).rows[0][0]).toBe('string')
      expect((res.data as { rows: unknown[][] }).rows[0][0]).toBe('9007199254740993')
    } finally {
      defaults.adapter = prevAdapter
      g.localStorage = prevStorage
    }
  })
})

/**
 * toBusinessError 的契约测试。
 *
 * 拦截器的三个分支（403 / 503 / 其它）各自决定用户看到什么文案、调用方拿不拿得到
 * status。写错时的表现不是报错，而是「409 与『已停用 N 个』两个分支在生产里根本
 * 不可达」——页面上看不出任何异常。
 */
describe('toBusinessError', () => {
  it('403 优先用后端的中文文案，并带出 status', () => {
    const e = toBusinessError(
      fakeAxiosErr({ config: {}, response: { status: 403, data: { error: '仅超级管理员可用' } } }),
    )
    expect(e.message).toBe('仅超级管理员可用')
    expect((e as Error & { status?: number }).status).toBe(403)
  })

  it('403 没有后端文案时用通用兜底', () => {
    const e = toBusinessError(fakeAxiosErr({ config: {}, response: { status: 403, data: {} } }))
    expect(e.message).toBe('权限不足或权限已变更，请重新登录')
  })

  it('标了 skipAuthRedirect 的 403 兜底不能说「权限已变更」', () => {
    // 这类 403 说的是「你本来就没有这个资源的授权」，与登录无关；
    // 沿用「权限已变更，请重新登录」会把人引去重登，而重登之后依旧如此。
    const e = toBusinessError(
      fakeAxiosErr({ config: { skipAuthRedirect: true }, response: { status: 403, data: {} } }),
    )
    expect(e.message).toBe('没有该资源的访问权限')
  })

  it('503 优先用后端文案，兜底必须是通用措辞', () => {
    const withMsg = toBusinessError(
      fakeAxiosErr({ config: {}, response: { status: 503, data: { error: '钉钉客户端未装配' } } }),
    )
    expect(withMsg.message).toBe('钉钉客户端未装配')
    const fallback = toBusinessError(
      fakeAxiosErr({ config: {}, response: { status: 503, data: {} } }),
    )
    // 不能写成账号管理语境：钉钉那条路径上它会变成一句与现场无关的误导。
    expect(fallback.message).toBe('服务暂时不可用，请稍后重试')
  })

  it('有响应但没有 error 字段时翻成带状态码的中文', () => {
    const e = toBusinessError(
      fakeAxiosErr({ config: {}, response: { status: 502, data: '<html>Bad Gateway</html>' } }),
    )
    expect(e.message).toBe('请求失败（HTTP 502），请稍后重试')
    expect((e as Error & { status?: number }).status).toBe(502)
  })

  it('没有响应时保留 axios 的 message，并带出 code（调用方据此判「结果未知」）', () => {
    const e = toBusinessError(
      fakeAxiosErr({ config: {}, code: 'ECONNABORTED', message: 'timeout of 660000ms exceeded' }),
    )
    expect(e.message).toBe('timeout of 660000ms exceeded')
    expect((e as Error & { code?: string }).code).toBe('ECONNABORTED')
    expect((e as Error & { status?: number }).status).toBeUndefined()
  })
})

/**
 * 请求接线测试：光测 dingTalkSyncRequestConfig 这个纯函数不够——
 * 它只证明「配置本身对」，证明不了「调用方真的把它发出去了」。
 *
 * 变异哨兵：把 syncDingTalkNow 里的第三个参数（dingTalkSyncRequestConfig()）删掉，
 * 这条会红。
 */
describe('手动同步的请求接线', () => {
  it('真的带上了两个开关，且 409 时调用方拿得到后端响应体', async () => {
    // 请求拦截器要读 localStorage，而 vitest 跑在 node 环境（没有 jsdom）。
    const g = globalThis as unknown as { localStorage?: unknown }
    const prevStorage = g.localStorage
    g.localStorage = {
      getItem: () => null,
      setItem: () => {},
      removeItem: () => {},
    }

    const defaults = httpClient.defaults as { adapter?: unknown }
    const prevAdapter = defaults.adapter
    let seen: Record<string, unknown> | null = null
    // 自定义 adapter 必须自己 settle：内置 adapter 里的 settle() 才会按
    // validateStatus 把非 2xx 变成 reject，这里直接返回 409 会被当成成功。
    defaults.adapter = async (config: unknown) => {
      seen = config as Record<string, unknown>
      throw new AxiosError(
        'Request failed with status code 409',
        'ERR_BAD_REQUEST',
        config as never,
        null,
        {
          status: 409,
          statusText: 'Conflict',
          headers: {},
          config: config as never,
          data: { error: '已有一次离职同步正在进行', disabled: 3 },
        },
      )
    }

    try {
      await expect(syncDingTalkNow()).rejects.toMatchObject({
        status: 409,
        data: { error: '已有一次离职同步正在进行', disabled: 3 },
      })
      expect(seen).not.toBeNull()
      const cfg = seen as unknown as {
        url?: string
        timeout?: number
        exposeErrorBody?: boolean
      }
      expect(cfg.url).toBe('/dingtalk-login/sync')
      // 前端先超时会把一次成功的同步报成失败，而后台照常停用人。
      expect(cfg.timeout).toBeGreaterThan(10 * 60 * 1000)
      // 关掉的话页面读不到 body 里的「已停用 N 个」，只会显示「同步没有执行」。
      expect(cfg.exposeErrorBody).toBe(true)
    } finally {
      defaults.adapter = prevAdapter
      g.localStorage = prevStorage
    }
  })
})

/**
 * listSchemas 的 skipAuthRedirect 接线。
 *
 * 这条是本轮 Critical 的红线：后端对「没有该库权限」回 403，而全局拦截器对
 * 任何未标 skipAuthRedirect 的 403 都 clearSession() + 跳登录——提交工单页的
 * 申请人往往还没有授权，查询页的库名又允许手填。不豁免的话选完数据源一打字
 * 就被踢下线，表单内容全丢。
 *
 * 用 axios adapter 观察真正发出的 config：只断言「函数返回了数据」是抓不到
 * 「标记没写进 config」这种回归的。
 */
describe('listSchemas', () => {
  it('把 skipAuthRedirect 与 db 参数写进 axios config', async () => {
    const spy = vi
      .spyOn(httpClient, 'get')
      .mockResolvedValue({ data: { items: ['public'] } } as never)
    try {
      const items = await listSchemas(1, 'shop', { skipAuthRedirect: true })
      expect(items).toEqual(['public'])
      const cfg = spy.mock.calls[0][1] as { params?: unknown; skipAuthRedirect?: boolean }
      expect(cfg.skipAuthRedirect).toBe(true)
      expect(cfg.params).toEqual({ db: 'shop' })
    } finally {
      spy.mockRestore()
    }
  })

  it('不传 opts 时**不带**该标记（默认仍走全局拦截器）', async () => {
    const spy = vi.spyOn(httpClient, 'get').mockResolvedValue({ data: { items: [] } } as never)
    try {
      await listSchemas(1, 'shop')
      const cfg = spy.mock.calls[0][1] as { skipAuthRedirect?: boolean }
      expect(cfg.skipAuthRedirect).toBeUndefined()
    } finally {
      spy.mockRestore()
    }
  })
})
