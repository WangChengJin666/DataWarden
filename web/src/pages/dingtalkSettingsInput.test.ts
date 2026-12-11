/**
 * 钉钉登录配置「保存 / 清空」入参的口径测试。
 *
 * 这几处写错时**界面上看不出任何异常**：请求照发、后端照收、提示照弹，
 * 只有单测能钉住。两条最容易写反的口径：
 *   - 凭据 `|| undefined`（留空 = 不修改）；写成 `?? undefined` 或直接传空串
 *     就变成「把空当成清空」，管理员只想改回调地址却把凭据抹掉。
 *   - 回调地址 `?? ''`（删空 = 清空）；写成 `|| undefined` 就是「删空想清掉」
 *     的请求里根本没有这个字段，后端按「不修改」处理，界面却显示已清空。
 */
import { describe, expect, it } from 'vitest'
import { buildClearInput, buildSaveInput } from './dingtalkSettingsInput'
import type { SettingsFormValues } from './dingtalkSettingsInput'
import type { DingTalkLoginSettings } from '@/api/types'

const base = {
  enabled: true,
  redirect_uri: 'https://old.example.com/login/dingtalk/callback',
  sync_enabled: true,
  sync_hour: 3,
  has_app_key: true,
  has_app_secret: true,
  active: true,
  last_sync_count: 10,
  baseline_broken: false,
  sync_running: false,
  reset_running: false,
} as DingTalkLoginSettings

describe('buildSaveInput', () => {
  it('凭据留空 = 不修改（**线上形态**里字段必须整个不出现）', () => {
    const out = buildSaveInput({
      enabled: true,
      app_key: '',
      app_secret: '',
      redirect_uri: 'https://x.example.com/cb',
      sync_enabled: true,
      sync_hour: 3,
    })
    // 注意：对象上 `app_key: undefined` 仍然**建了属性**，`'app_key' in out` 为 true。
    // 真正决定后端看到什么的是 JSON 序列化后的形态（undefined 会被丢掉），
    // 所以断言必须打在线上形态上，否则是恒真。
    // ⚠ 这里用 toStrictEqual 与 toEqual **等价**：严格性实际来自 JSON round-trip
    // （undefined 属性已经被丢掉，wire 上只剩普通对象），toStrictEqual 本身
    // 在这条断言上并没有多钉住任何东西——真正被钉住的是「wire 里没有 app_key /
    // app_secret」与四个字段的值。
    const wire = JSON.parse(JSON.stringify(out))
    expect(wire).toStrictEqual({
      enabled: true,
      redirect_uri: 'https://x.example.com/cb',
      sync_enabled: true,
      sync_hour: 3,
    })
  })

  it('凭据只含空白也算留空（trim 之后为空）', () => {
    const out = buildSaveInput({
      enabled: true,
      app_key: '   ',
      app_secret: '\t\n',
      redirect_uri: 'https://x.example.com/cb',
      sync_enabled: true,
      sync_hour: 3,
    })
    expect(out.app_key).toBeUndefined()
    expect(out.app_secret).toBeUndefined()
  })

  it('凭据有值时 trim 后传出去', () => {
    const out = buildSaveInput({
      enabled: true,
      app_key: '  ding123  ',
      app_secret: '  sec  ',
      redirect_uri: 'https://x.example.com/cb',
      sync_enabled: true,
      sync_hour: 3,
    })
    expect(out.app_key).toBe('ding123')
    expect(out.app_secret).toBe('sec')
  })

  it('回调地址删空 = 清空（必须传空串，不能整个字段消失）', () => {
    const out = buildSaveInput({
      enabled: true,
      app_key: '',
      app_secret: '',
      redirect_uri: '',
      sync_enabled: true,
      sync_hour: 3,
    })
    // **这条是变异哨兵**：写成 `|| undefined` 就变成 undefined，
    // 后端按「不修改」处理，界面却显示已清空。
    // （同上：toStrictEqual 与 toEqual 在 wire 上等价，严格性来自 round-trip。）
    const wire = JSON.parse(JSON.stringify(out))
    expect(wire).toStrictEqual({
      enabled: true,
      redirect_uri: '',
      sync_enabled: true,
      sync_hour: 3,
    })
  })

  it('回调地址只含空白同样清空', () => {
    const out = buildSaveInput({
      enabled: true,
      app_key: '',
      app_secret: '',
      redirect_uri: '   ',
      sync_enabled: true,
      sync_hour: 3,
    })
    expect(out.redirect_uri).toBe('')
  })

  it('回调地址两侧空白被 trim', () => {
    const out = buildSaveInput({
      enabled: true,
      app_key: '',
      app_secret: '',
      redirect_uri: '  https://x.example.com/cb  ',
      sync_enabled: true,
      sync_hour: 3,
    })
    expect(out.redirect_uri).toBe('https://x.example.com/cb')
  })

  it('sync_hour 缺失兜底成 0（清空输入框 → 0 点）', () => {
    const out = buildSaveInput({
      enabled: true,
      app_key: '',
      app_secret: '',
      redirect_uri: 'https://x.example.com/cb',
      sync_enabled: true,
    } as SettingsFormValues)
    expect(out.sync_hour).toBe(0)
  })

  it('redirect_uri 缺失兜底成空串（不是 undefined）', () => {
    const out = buildSaveInput({
      enabled: true,
      app_key: '',
      app_secret: '',
      sync_enabled: true,
      sync_hour: 3,
    } as SettingsFormValues)
    expect(out.redirect_uri).toBe('')
  })

  it('其余字段原样透传，且不带 clear', () => {
    const out = buildSaveInput({
      enabled: false,
      app_key: '',
      app_secret: '',
      redirect_uri: 'https://x.example.com/cb',
      sync_enabled: false,
      sync_hour: 0,
    })
    expect(out.enabled).toBe(false)
    expect(out.sync_enabled).toBe(false)
    expect(out.sync_hour).toBe(0)
    expect(out.clear).toBeUndefined()
  })
})

describe('buildClearInput', () => {
  it('总是关掉扫码登录并带 clear', () => {
    const out = buildClearInput({ redirect_uri: 'https://x.example.com/cb' }, base)
    expect(out.enabled).toBe(false)
    expect(out.clear).toBe(true)
  })

  it('按**当前表单**传，而不是照抄 cfg（管理员刚改了还没保存）', () => {
    const out = buildClearInput(
      { redirect_uri: 'https://new.example.com/cb', sync_enabled: false, sync_hour: 7 },
      base,
    )
    expect(out.redirect_uri).toBe('https://new.example.com/cb')
    expect(out.sync_enabled).toBe(false)
    expect(out.sync_hour).toBe(7)
  })

  it('表单字段缺失时才回退到 cfg', () => {
    const out = buildClearInput({}, base)
    expect(out.redirect_uri).toBe(base.redirect_uri)
    expect(out.sync_enabled).toBe(base.sync_enabled)
    expect(out.sync_hour).toBe(base.sync_hour)
  })

  it('表单里把回调地址删空 = 清空（不回退到 cfg）', () => {
    const out = buildClearInput({ redirect_uri: '' }, base)
    expect(out.redirect_uri).toBe('')
  })

  it('清空请求不带凭据字段（线上形态）', () => {
    const wire = JSON.parse(JSON.stringify(buildClearInput({}, base)))
    expect(wire).toStrictEqual({
      enabled: false,
      redirect_uri: base.redirect_uri,
      sync_enabled: base.sync_enabled,
      sync_hour: base.sync_hour,
      clear: true,
    })
  })

  it('cfg 的 sync_hour 缺失时兜底成 0', () => {
    const out = buildClearInput({}, { ...base, sync_hour: undefined } as unknown as DingTalkLoginSettings)
    expect(out.sync_hour).toBe(0)
  })

  it('cfg 的 redirect_uri 缺失时兜底成空串', () => {
    const out = buildClearInput({}, { ...base, redirect_uri: undefined } as unknown as DingTalkLoginSettings)
    expect(out.redirect_uri).toBe('')
  })
})
