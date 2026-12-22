import { describe, expect, it } from 'vitest'
import { applyButtonState } from './applyButtonState'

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
})
