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

function setLocation(pathname: string): Loc {
  const loc = { pathname, href: pathname }
  ;(globalThis as unknown as { location: Loc }).location = loc
  return loc
}

function stubStorage() {
  const g = globalThis as unknown as { localStorage?: unknown }
  g.localStorage = {
    getItem: () => null,
    setItem: () => {},
    removeItem: () => {},
  }
}

/** 让下一次请求以 403 失败；config 里的 skipAuthRedirect 透传给拦截器。 */
function adapterReturning403(config: Record<string, unknown>) {
  const defaults = httpClient.defaults as { adapter?: unknown }
  const prev = defaults.adapter
  defaults.adapter = async (reqConfig: unknown) => {
    throw new AxiosError('Request failed with status code 403', 'ERR_BAD_REQUEST', {
      ...(reqConfig as object),
      ...config,
    } as never, null, {
      status: 403,
      statusText: 'Forbidden',
      headers: {},
      config: reqConfig as never,
      data: { error: '仅超级管理员可用' },
    } as never)
  }
  return () => {
    defaults.adapter = prev
  }
}

describe('响应拦截器的 authRedirected 标记', () => {
  beforeEach(() => {
    errorSpy.mockReset()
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
      // **没有标记**：reportError 必须照常弹后端文案，否则 EnvPage 空白零提示。
      expect((e as { authRedirected?: boolean }).authRedirected).toBeUndefined()
      expect((e as Error).message).toBe('仅超级管理员可用')
    } finally {
      restore()
    }
  })

  it('/login 上的 403：拦截器不弹不跳，也不打标记', async () => {
    const loc = setLocation('/login')
    const restore = adapterReturning403({})
    try {
      const e = await httpClient.get('/x').catch((err: unknown) => err)
      expect(errorSpy).not.toHaveBeenCalled()
      expect(loc.href).toBe('/login')
      expect((e as { authRedirected?: boolean }).authRedirected).toBeUndefined()
    } finally {
      restore()
    }
  })
})
