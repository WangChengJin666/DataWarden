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
import { describe, expect, it } from 'vitest'
import { AxiosError } from 'axios'
import {
  dingTalkSyncRequestConfig,
  httpClient,
  isPrivilegedRole,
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
