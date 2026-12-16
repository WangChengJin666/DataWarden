import { describe, expect, it } from 'vitest'
import { matchNameOption, matchRedisDbOption } from './queryFilters'

describe('matchNameOption', () => {
  it('空串与全空格时全量放行', () => {
    expect(matchNameOption('', 'shop')).toBe(true)
    expect(matchNameOption('   ', 'shop')).toBe(true)
  })

  it('包含匹配、忽略大小写', () => {
    expect(matchNameOption('SH', 'shop')).toBe(true)
    expect(matchNameOption('ho', 'shop')).toBe(true)
    expect(matchNameOption('ops', 'shop')).toBe(false)
  })

  it('值为空或 undefined 时不抛错、不误命中', () => {
    expect(matchNameOption('x', undefined)).toBe(false)
    expect(matchNameOption('x', null)).toBe(false)
    expect(matchNameOption('x', '')).toBe(false)
  })

  it('中文库名按子串匹配', () => {
    expect(matchNameOption('订单', '业务订单库')).toBe(true)
  })
})

describe('matchRedisDbOption', () => {
  it('空串全量放行', () => {
    expect(matchRedisDbOption('', '12', '0')).toBe(true)
  })

  it('输入等于当前已选 db（默认值 0）时全量放行，不把所有候选滤成一个', () => {
    expect(matchRedisDbOption('0', '12', '0')).toBe(true)
    expect(matchRedisDbOption('0', '0', '0')).toBe(true)
  })

  it('普通输入按前缀匹配，不混入 10 / 21', () => {
    expect(matchRedisDbOption('1', '1', '0')).toBe(true)
    expect(matchRedisDbOption('1', '10', '0')).toBe(true)
    expect(matchRedisDbOption('1', '21', '0')).toBe(false)
    expect(matchRedisDbOption('1', '2', '0')).toBe(false)
  })

  it('optionValue 为 undefined 时不抛错、不误命中', () => {
    expect(matchRedisDbOption('1', undefined, '0')).toBe(false)
  })
})
