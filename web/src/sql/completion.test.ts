import { describe, expect, it } from 'vitest'
import { tablePositionAt } from './completion'

/**
 * tablePositionAt 决定「光标处要不要提示表名」。
 *
 * 规则：只有 FROM / JOIN / UPDATE / INSERT INTO / DELETE FROM / TRUNCATE
 * 之后（或之后已输入一半表名时）才算表位置。多一个位置就会在 WHERE、
 * 字段名后面到处弹表名，反倒把用户要找的东西盖住。
 */
const at = (doc: string, pos = doc.length) => tablePositionAt(doc, pos)

describe('tablePositionAt', () => {
  it('FROM 之后', () => {
    const doc = 'SELECT * FROM '
    expect(at(doc)).toEqual({ from: doc.length, partial: '' })
  })

  it('FROM 之后已输入一半表名：返回替换起点与片段', () => {
    const doc = 'SELECT * FROM app_us'
    expect(at(doc)).toEqual({ from: doc.length - 6, partial: 'app_us' })
  })

  it('JOIN 之后（含 LEFT JOIN）', () => {
    const doc = 'select * from a left join ord'
    expect(at(doc)).toEqual({ from: doc.length - 3, partial: 'ord' })
  })

  it('UPDATE 之后', () => {
    const doc = 'UPDATE app_user SET name = 1'
    // 光标在 SET 之前算表位置
    expect(at(doc, 'UPDATE '.length)).toEqual({ from: 'UPDATE '.length, partial: '' })
    // 光标在 SET 之后不算
    expect(at(doc, doc.length)).toBeNull()
  })

  it('INSERT INTO 之后', () => {
    const doc = 'INSERT INTO '
    expect(at(doc)).toEqual({ from: doc.length, partial: '' })
  })

  it('DELETE FROM 之后', () => {
    const doc = 'DELETE FROM '
    expect(at(doc)).toEqual({ from: doc.length, partial: '' })
  })

  it('TRUNCATE 之后', () => {
    const doc = 'TRUNCATE '
    expect(at(doc)).toEqual({ from: doc.length, partial: '' })
  })

  it('库名/表名的点前缀之后仍是表位置', () => {
    const doc = 'SELECT * FROM public.'
    expect(at(doc)).toEqual({ from: doc.length, partial: '' })
  })

  it('库名 + 半截表名', () => {
    const doc = 'SELECT * FROM public.app'
    expect(at(doc)).toEqual({ from: doc.length - 3, partial: 'app' })
  })

  it('三段名（db.schema.）之后仍是表位置', () => {
    expect(at('select * from a.b.')).toEqual({ from: 18, partial: '' })
  })

  it('引号标识符：FROM "AppUser" 之前的半截也要提示', () => {
    const doc = 'SELECT * FROM "App'
    // 替换起点含引号（"App 共 4 字符），partial 不含引号
    expect(at(doc)).toEqual({ from: doc.length - 4, partial: 'App' })
  })

  it('反引号标识符', () => {
    const doc = 'SELECT * FROM `app_us'
    // `app_us 共 7 字符
    expect(at(doc)).toEqual({ from: doc.length - 7, partial: 'app_us' })
  })

  it('中文表名', () => {
    const doc = 'select * from 订单'
    expect(at(doc)).toEqual({ from: doc.length - 2, partial: '订单' })
  })

  it('WHERE 之后不是表位置', () => {
    const doc = 'select * from app_user where '
    expect(at(doc)).toBeNull()
  })

  it('SELECT 之后不是表位置（字段候选太泛，不弹）', () => {
    const doc = 'SELECT '
    expect(at(doc)).toBeNull()
  })

  it('字符串里出现的 from 不算', () => {
    const doc = "select * from app_user where note = 'from '"
    expect(at(doc)).toBeNull()
  })

  it('分号之后的语句各自判断', () => {
    const doc = 'select 1; select * from '
    expect(at(doc)).toEqual({ from: doc.length, partial: '' })
  })

  it('表名写完后（空格之后）不再是表位置', () => {
    const doc = 'select * from app_user '
    expect(at(doc)).toBeNull()
  })

  it('INSERT INTO 列名括号之后不是表位置', () => {
    const doc = 'INSERT INTO app_user (name) VALUES ('
    expect(at(doc)).toBeNull()
  })

  it('多表逗号：FROM a, 之后是表位置', () => {
    expect(at('select * from a, ')).toEqual({ from: 17, partial: '' })
  })

  it('多表逗号：带别名的 FROM a t1, 之后也是表位置', () => {
    expect(at('select * from a t1, ')).toEqual({ from: 20, partial: '' })
  })

  it('多表逗号：连续两张表之后再逗号', () => {
    expect(at('select * from a, b, ')).toEqual({ from: 20, partial: '' })
  })

  // 三张表以上必须仍然成立：按「总词数 ≤ 2」判会把多表查询全判成非表位置
  it('多表逗号：三张表、四张表、带别名链都成立', () => {
    expect(at('select * from a, b, c, ')).toEqual({ from: 23, partial: '' })
    expect(at('select * from a, b, c, d, ')).toEqual({ from: 26, partial: '' })
    expect(at('select * from a t1, b t2, ')).toEqual({ from: 26, partial: '' })
  })

  // AS 别名不是「多出来的词」：按词数判会把这几条全判成非表位置
  it('多表逗号：带 AS 别名 / 别名+AS 也成立', () => {
    expect(at('select * from a as t1, ')).not.toBeNull()
    expect(at('select * from orders o as o1, ')).not.toBeNull()
    expect(at('select * from a inner join b on a.x=b.y, ')).toBeNull() // on 已结束表列表
  })

  // 逗号在**非**表位置时绝不能弹表名，否则 SELECT 列表、IN 列表里会乱弹
  it.each([
    ['select 1, ', 10],
    ['select * from a where x in (1, ', 29],
    ['select * from a order by a, ', 27],
    ['select * from a where b, ', 23],
    ['select * from a group by x, ', 27],
    ['select * from a left join b on a.x = b.y, ', 40],
    ['select * from t where x = 1, ', 27],
    ['insert into t (a, ', 20],
    // UPDATE 的逗号是列赋值分隔，不是表列表
    ['update t set a = 1, ', 20],
    // FOR UPDATE 是行锁子句，不是「UPDATE 表名」
    ['SELECT x FROM t WHERE a = 1 FOR UPDATE, ', 40],
  ])('非表位置的逗号不提示：%s', (doc: string, pos: number) => {
    expect(at(doc, pos)).toBeNull()
  })
})
