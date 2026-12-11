/**
 * 响应拦截器里 `authRedirected` 标记的**接线**测试。
 *
 * 单独一个文件是因为要 `vi.mock('antd')`：拦截器在普通 403 上真的会调
 * `message.error`，而 vitest 跑在 node 环境（没有 jsdom），真 antd 在这里不可用。
 *
 * 为什么必须有这个文件：`withCode` 的搬运、`reportError` 的判据都有单测，
 * 但**没有任何一条用例经过 `http.interceptors.response` 本身**。
 * 也就是说「拦截器到底在什么条件下打标记」这一行完全没有覆盖——
 * 把它整行删掉，133 条测试仍全绿，而功能彻底退化：
 *   - 普通 403 页面会双弹两条互相矛盾的 toast；
 *   - 反过来若把条件放宽（给 skipAuthRedirect 或 /login 也打标记），
 *     reportError 会静默吞掉该弹的提示，EnvPage 立刻退回「空白零提示」。
 *
 * 拦截器对 403 有三种处理，这里各钉一条。
 */
import { beforeEach, describe, expect, it, vi } from 'vitest'

const { errorSpy } = vi.hoisted(() => ({ errorSpy: vi.fn() }))
vi.mock('antd', () => ({ message: { error: errorSpy } }))

import { AxiosError } from 'axios'
import { httpClient } from './client'

type Loc = { pathname: string; href: string }

/**
 * href 可以与 pathname 不同，**必须**这样才能测 /login 上的 403：
 * 拦截器在那里不改 href，而 `href` 初值若就是 `/login`，`expect(loc.href).toBe('/login')`
 * 会是一条永远为真的空转断言。
 */
function setLocation(pathname: string, href = pathname): Loc {
  const loc = { pathname, href }
  ;(globalThis as unknown as { location: Loc }).location = loc
  return loc
}

/**
 * 会话清理的观测点。
 *
 * `removeItem` 必须是 spy：项目红线「skipAuthRedirect 的 403 不能清会话」就落在这里，
 * 而此前它是匿名空函数——把 `clearSession()` 提到 `if (status === 403 && !skipAuthRedirect)`
 * 之外，三条用例仍全绿。
 */
const storageSpies = {
  getItem: vi.fn(() => null),
  setItem: vi.fn(),
  removeItem: vi.fn(),
}

function stubStorage() {
  const g = globalThis as unknown as { localStorage?: unknown }
  g.localStorage = storageSpies
}

/** 让下一次请求以指定状态码失败；config 里的 skipAuthRedirect 透传给拦截器。 */
function adapterReturning(status: number, config: Record<string, unknown>) {
  const defaults = httpClient.defaults as { adapter?: unknown }
  const prev = defaults.adapter
  defaults.adapter = async (reqConfig: unknown) => {
    throw new AxiosError(
      `Request failed with status code ${status}`,
      'ERR_BAD_REQUEST',
      { ...(reqConfig as object), ...config } as never,
      null,
      {
        status,
        statusText: 'Error',
        headers: {},
        config: reqConfig as never,
        data: { error: '仅超级管理员可用' },
      } as never,
    )
  }
  return () => {
    defaults.adapter = prev
  }
}

const adapterReturning403 = (config: Record<string, unknown>) => adapterReturning(403, config)

describe('响应拦截器的 authRedirected 标记', () => {
  beforeEach(() => {
    errorSpy.mockReset()
    storageSpies.setItem.mockReset()
    storageSpies.removeItem.mockReset()
    stubStorage()
    setLocation('/settings/dingtalk')
  })

  it('普通 403：拦截器弹 toast + 跳登录，并给错误打上标记', async () => {
    const loc = setLocation('/settings/dingtalk')
    const restore = adapterReturning403({})
    try {
      const e = await httpClient.get('/x').catch((err: unknown) => err)
      expect(errorSpy).toHaveBeenCalledWith('你的权限已变更，请重新登录')
      expect(loc.href).toBe('/login')
      // 身份确实过期：会话必须被清掉，而且**两个键都要清**——
      // 只断言「调用过」不看参数的话，漏删 dw_token（跳了登录页但旧令牌还在）
      // 用例照样绿。
      expect(storageSpies.removeItem).toHaveBeenCalledWith('dw_token')
      expect(storageSpies.removeItem).toHaveBeenCalledWith('dw_user')
      // 页面靠这个标记决定不再弹第二条。
      expect((e as { authRedirected?: boolean }).authRedirected).toBe(true)
      expect((e as { status?: number }).status).toBe(403)
    } finally {
      restore()
    }
  })

  it('标了 skipAuthRedirect 的 403：拦截器既不弹也不跳，也不打标记', async () => {
    const loc = setLocation('/envs')
    const restore = adapterReturning403({ skipAuthRedirect: true })
    try {
      const e = await httpClient.get('/x').catch((err: unknown) => err)
      expect(errorSpy).not.toHaveBeenCalled()
      expect(loc.href).toBe('/envs')
      // **红线**：「本来就没有这个库的授权」不是身份过期，清会话会把没授权的人
      // 反复踢出登录。这条断言的哨兵就是把 clearSession() 提到 if 之外。
      expect(storageSpies.removeItem).not.toHaveBeenCalled()
      // **没有标记**：reportError 必须照常弹后端文案，否则 EnvPage 空白零提示。
      expect((e as { authRedirected?: boolean }).authRedirected).toBeUndefined()
      expect((e as Error).message).toBe('仅超级管理员可用')
    } finally {
      restore()
    }
  })

  it('/login 上的 403：拦截器不弹不跳，也不打标记', async () => {
    // href 初值刻意不等于 `/login`：否则下面的 href 断言是空转的。
    const loc = setLocation('/login', '/login?from=%2Fsettings')
    const restore = adapterReturning403({})
    try {
      const e = await httpClient.get('/x').catch((err: unknown) => err)
      expect(errorSpy).not.toHaveBeenCalled()
      expect(loc.href).toBe('/login?from=%2Fsettings')
      expect((e as { authRedirected?: boolean }).authRedirected).toBeUndefined()
      // `clearSession()` 在 `if (!pathname.startsWith('/login'))` **之外**，
      // 所以登录页上的 403 仍然会清会话——这是有意的（登录页上拿到 403 同样说明
      // 身份已变）。把 clearSession() 挪进内层 if，这条会红。
      expect(storageSpies.removeItem).toHaveBeenCalledWith('dw_token')
      expect(storageSpies.removeItem).toHaveBeenCalledWith('dw_user')
    } finally {
      restore()
    }
  })

  it('401：拦截器清会话并跳登录，不弹 toast', async () => {
    const loc = setLocation('/settings/dingtalk')
    const restore = adapterReturning(401, {})
    try {
      const e = await httpClient.get('/x').catch((err: unknown) => err)
      expect(storageSpies.removeItem).toHaveBeenCalledWith('dw_token')
      expect(storageSpies.removeItem).toHaveBeenCalledWith('dw_user')
      expect(loc.href).toBe('/login')
      // 401 分支刻意不弹 toast：文案交给调用方，拦截器只保留副作用。
      expect(errorSpy).not.toHaveBeenCalled()
      expect((e as { status?: number }).status).toBe(401)
    } finally {
      restore()
    }
  })

  it('/login 上的 401：清会话但**不跳转**', async () => {
    // 回调页 LoginDingTalkCallbackPage 明确依赖「回调页在 /login 下不会自动跳转」，
    // 这条分支此前零覆盖。
    const loc = setLocation('/login', '/login?from=%2Fsettings')
    const restore = adapterReturning(401, {})
    try {
      const e = await httpClient.get('/x').catch((err: unknown) => err)
      expect(storageSpies.removeItem).toHaveBeenCalledWith('dw_token')
      expect(storageSpies.removeItem).toHaveBeenCalledWith('dw_user')
      expect(loc.href).toBe('/login?from=%2Fsettings')
      expect(errorSpy).not.toHaveBeenCalled()
      // 401 分支**从不打 authRedirected 标记**（那是 403 独有的）：
      // 把 `authRedirected = true` 提到 401 分支里，这条会红。
      expect((e as { authRedirected?: boolean }).authRedirected).toBeUndefined()
      expect((e as { status?: number }).status).toBe(401)
    } finally {
      restore()
    }
  })
})
