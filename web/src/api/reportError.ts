import { message } from 'antd'

/**
 * 统一的错误提示：页面里 catch 到的错误一律走这里，不要再手写
 * `message.error((e as Error).message)`。
 *
 * **403 默认不弹**：统一拦截器（见 client.ts）已经弹过「你的权限已变更，请重新登录」
 * 并正在跳登录页，页面再弹一次会出现两条互相矛盾的 toast（一条说权限变了、
 * 一条说后端这次为什么被拒），而且跳转之后第二条根本没人看得到。
 *
 * 例外是登录页：拦截器在 /login 下**既不弹也不跳**，把 403 吞掉就等于静默失败。
 * 所以这里按拦截器同一把尺子判断——只有「拦截器真的弹过了」才跳过。
 *
 * 另：原来散落的写法在 catch 到非 Error（antd 的校验对象、字符串）时会弹出
 * `undefined`；这里统一兜底成可读文本。
 */
export function reportError(e: unknown) {
  const err = e as { status?: number; message?: string } | null | undefined
  if (err?.status === 403 && !location.pathname.startsWith('/login')) return
  message.error(err?.message ?? String(e))
}
