import { describe, expect, it } from 'vitest'
import { tablePositionAt } from './completion'

/**
 * tablePositionAt 决定「光标处要不要提示表名」。
 *
 * 规则：只有 FROM / JOIN / UPDATE / INSERT INTO / DELETE FROM / TRUNCATE
 * 之后（或之后已输入一半表名时）才算表位置。多一个位置就会在 WHERE、
 * 字段名后面到处弹表名，反倒把用户要找的东西盖住。
 */
describe('tablePositionAt', () => {
  it('FROM 之后', () => {
    const doc = 'SELECT * FROM '
    expect(tablePositionAt(doc, doc.length)).toBe(doc.length)
  })

  it('FROM 之后已输入一半表名：返回替换起点', () => {
    const doc = 'SELECT * FROM app_us'
    expect(tablePositionAt(doc, doc.length)).toBe(doc.length - 'app_us'.length)
  })

  it('JOIN 之后（含 LEFT JOIN）', () => {
    const doc = 'select * from a left join ord'
    expect(tablePositionAt(doc, doc.length)).toBe(doc.length - 3)
  })

  it('UPDATE 之后', () => {
    const doc = 'UPDATE app_user SET name = 1'
    // 光标在 SET 之前不算表位置
    expect(tablePositionAt(doc, 'UPDATE '.length)).toBe('UPDATE '.length)
  })

  it('INSERT INTO 之后', () => {
    const doc = 'INSERT INTO '
    expect(tablePositionAt(doc, doc.length)).toBe(doc.length)
  })

  it('DELETE FROM 之后', () => {
    const doc = 'DELETE FROM '
    expect(tablePositionAt(doc, doc.length)).toBe(doc.length)
  })

  it('TRUNCATE 之后', () => {
    const doc = 'TRUNCATE '
    expect(tablePositionAt(doc, doc.length)).toBe(doc.length)
  })

  it('库名/表名的点前缀之后仍是表位置', () => {
    const doc = 'SELECT * FROM public.'
    expect(tablePositionAt(doc, doc.length)).toBe(doc.length)
  })

  it('WHERE 之后不是表位置', () => {
    const doc = 'select * from app_user where '
    expect(tablePositionAt(doc, doc.length)).toBeNull()
  })

  it('SELECT 之后不是表位置（字段候选太泛，不弹）', () => {
    const doc = 'SELECT '
    expect(tablePositionAt(doc, doc.length)).toBeNull()
  })

  it('字符串里出现的 from 不算', () => {
    const doc = "select * from app_user where note = 'from '"
    expect(tablePositionAt(doc, doc.length)).toBeNull()
  })

  it('分号之后的语句各自判断', () => {
    const doc = 'select 1; select * from '
    expect(tablePositionAt(doc, doc.length)).toBe(doc.length)
  })

  it('表名写完后（空格之后）不再是表位置', () => {
    const doc = 'select * from app_user '
    expect(tablePositionAt(doc, doc.length)).toBeNull()
  })
})
