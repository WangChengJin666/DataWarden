import type { DingTalkLoginSettings, DingTalkLoginSettingsInput } from '@/api/types'

/** 钉钉扫码登录配置表单的字段。 */
export interface SettingsFormValues {
  enabled: boolean
  app_key: string
  app_secret: string
  redirect_uri: string
  sync_enabled: boolean
  sync_hour: number
}

/**
 * 「保存」请求的入参。
 *
 * 抽成纯函数是因为这几处一旦写错，**界面上看不出任何异常**，只有单测能钉住：
 *   - 凭据必须 `|| undefined`（留空 = 不修改）。写成 `?? undefined` 或直接传空串，
 *     就变成「把空当成清空」——管理员只想改回调地址，却把凭据抹掉了。
 *   - 回调地址必须 `?? ''`（删空 = 清空）。写成 `|| undefined` 就是「删空想清掉」
 *     的请求里根本没有这个字段，后端按「不修改」处理，界面却显示已清空，
 *     管理员被静默误导。
 *   - sync_hour 用 `?? 0`（清空输入框 → 0 点）。表单侧另有 required 规则兜着。
 */
export function buildSaveInput(v: SettingsFormValues): DingTalkLoginSettingsInput {
  return {
    enabled: v.enabled,
    app_key: v.app_key?.trim() || undefined,
    app_secret: v.app_secret?.trim() || undefined,
    redirect_uri: v.redirect_uri?.trim() ?? '',
    sync_enabled: v.sync_enabled,
    sync_hour: v.sync_hour ?? 0,
  }
}

/**
 * 「清空凭据」请求的入参。
 *
 * 后端会把同请求的非凭据字段一起落库（回调地址 / 同步开关 / 同步小时），
 * 所以这里必须按**当前表单**传，而不是照抄 cfg：管理员可能刚改了还没保存。
 * 表单字段缺失（undefined）时才回退到 cfg。
 */
export function buildClearInput(
  v: Partial<SettingsFormValues>,
  cfg: DingTalkLoginSettings,
): DingTalkLoginSettingsInput {
  return {
    enabled: false,
    redirect_uri: v.redirect_uri?.trim() ?? cfg.redirect_uri ?? '',
    sync_enabled: v.sync_enabled ?? cfg.sync_enabled,
    sync_hour: v.sync_hour ?? cfg.sync_hour ?? 0,
    clear: true,
  }
}

/**
 * 读取钉钉登录配置失败时，界面上给管理员看的文案。
 *
 * 抽成纯函数是因为它必须与 `reportError` 同口径（`reportError.test.ts` 钉着
 * 「null / undefined 也不能让页面崩」）：`(e as Error).message` 在 `e` 本身是
 * null / undefined 时会抛 TypeError，而调用点在 catch 里、排在 `reportError(e)`
 * **之前**——抛出去就是「没有原因、也没有恢复入口」的死界面，正是它要防的那件事。
 *
 * 返回空串同样不行：页面把「重新加载」按钮嵌在 `{loadErr && …}` 里，
 * 空串等于把唯一的恢复入口渲染掉。
 *
 * 走全局响应拦截器时 `e` 一定是被 `withCode` 归一过的 Error（`client.ts` 的
 * `toBusinessError` 末尾还有 `|| '请求失败'` 兜底），所以非 Error 的兜底实际
 * **不可达**；保留它只是为了不依赖「拦截器一定会归一」这个前提。
 *
 * 变异哨兵：把 `?.` 去掉（改回 `(e as Error).message`），null / undefined 两条
 * 用例会因 TypeError 变红；把 `typeof raw === 'string' && raw` 去掉，
 * 「message 为空串 / 非字符串」几条会红。
 */
export function toLoadErrorMessage(e: unknown): string {
  const raw = (e as { message?: unknown } | null | undefined)?.message
  return typeof raw === 'string' && raw ? raw : '读取钉钉登录配置失败'
}
