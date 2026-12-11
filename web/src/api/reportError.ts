import { message } from 'antd'

/**
 * 统一的错误提示：页面里 catch 到的错误一律走这里，不要再手写
 * `message.error((e as Error).message)`。
 *
 * **判据是「拦截器有没有真的弹过」，不是「状态码是不是 403」**。
 *
 * 拦截器（见 client.ts）对 403 有三种处理：
 *   1. 普通请求 → 弹「你的权限已变更，请重新登录」+ 清会话跳登录。页面再弹
 *      就是两条互相矛盾的 toast，而且跳转之后第二条根本没人看得到 → 跳过。
 *   2. 标了 `skipAuthRedirect` 的请求（元数据补全、环境清单）→ **既不弹也不跳**，
 *      403 只表示「这个人本来就没有这个资源的授权」。此时再按 403 跳过，
 *      页面就彻底静默了：改之前至少还会弹后端文案，改之后一个字都没有。
 *   3. /login 上的 403 → 同样既不弹也不跳（登录页上跳登录没有意义）。
 *
 * 三种里只有第一种该跳过，而它恰好就是「拦截器弹过」的那一种。所以由拦截器
 * 在真的弹过时给错误打上 `authRedirected` 标记，这里只看这个标记——
 * 让页面从「自己猜拦截器的行为」变成「拦截器自己说」。
 *
 * 另：原来散落的写法在 catch 到非 Error（antd 的校验对象、字符串）时会弹出
 * `undefined`；这里统一兜底成可读文本。
 */
export function reportError(e: unknown) {
  const err = e as { message?: string; authRedirected?: boolean } | null | undefined
  if (err?.authRedirected) return
  message.error(err?.message ?? String(e))
}
