import { describe, expect, it } from 'vitest'
import { applyButtonProps, applyButtonState } from './applyButtonState'

describe('applyButtonState', () => {
  it('免申请数据源置灰，即使 applied 为 false', () => {
    expect(applyButtonState({ open_query: true, applied: false })).toBe('open')
  })

  it('免申请优先于已申请', () => {
    expect(applyButtonState({ open_query: true, applied: true })).toBe('open')
  })

  it('已申请置灰', () => {
    expect(applyButtonState({ open_query: false, applied: true })).toBe('applied')
  })

  it('都没有时可提交', () => {
    expect(applyButtonState({ open_query: false, applied: false })).toBe('apply')
  })

  // open_query 缺失（后端旧版本 / 字段被改名）时必须退回「需要申请」，
  // 不能因为 undefined 而误判成免申请。
  it('字段缺失时不误判为免申请', () => {
    expect(applyButtonState({ applied: false })).toBe('apply')
    expect(applyButtonState({ open_query: undefined, applied: false })).toBe('apply')
  })

  // 严格判 === true：后端若哪天把布尔序列化成了字符串 "true"，
  // 不能当成免申请放行（那会让按钮灰掉而后端其实拒绝，或反之）。
  it('非布尔真值不当作免申请', () => {
    expect(
      applyButtonState({ open_query: 'true' as unknown as boolean, applied: false }),
    ).toBe('apply')
  })
})

describe('applyButtonProps', () => {
  it('免申请：置灰且文案为「无需申请」', () => {
    const p = applyButtonProps('open')
    expect(p.disabled).toBe(true)
    expect(p.label).toBe('无需申请')
    expect(p.primary).toBe(false)
  })

  it('已申请：置灰且文案为「已申请」', () => {
    const p = applyButtonProps('applied')
    expect(p.disabled).toBe(true)
    expect(p.label).toBe('已申请')
  })

  it('可申请：可点且为主按钮', () => {
    const p = applyButtonProps('apply')
    expect(p.disabled).toBe(false)
    expect(p.primary).toBe(true)
    expect(p.label).toBe('申请授权')
  })

  // 两种置灰状态的文案不能相同：用户要能分清「我申请过了」与「这源不用申请」。
  it('两种置灰状态的文案不同', () => {
    expect(applyButtonProps('open').label).not.toBe(applyButtonProps('applied').label)
  })
})
