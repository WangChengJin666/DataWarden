import { describe, expect, it } from 'vitest'
import type { CompletionResult } from '@codemirror/autocomplete'
import { EditorState } from '@codemirror/state'
import { makeSchemaCompletion, type SchemaMap } from './completion'

/**
 * 用真实的 CompletionContext 驱动 makeSchemaCompletion：只测纯函数
 * 容易「测试通过但编辑器里弹不出来」，这里连 CodeMirror 的状态一起跑。
 *
 * 伪造 ctx 只用 state / pos：makeSchemaCompletion 目前只读这两个
 * （`context.state.doc` 与 `context.pos`），**新增对其它成员的读取时
 * 必须补到下面的 ctx 里**，否则测试会拿着 undefined 静默通过。
 */
const schema: SchemaMap = {
  app_user: ['id', 'name', 'email'],
  orders: ['id', 'amount'],
  'public.app_user': ['id', 'name', 'email'],
}

type SchemaSource = ReturnType<typeof makeSchemaCompletion>
type Ctx = Parameters<SchemaSource>[0]

/** 同步调用补全来源，断言它不会返回 Promise（返回 Promise 时测试里的断言全是 undefined）。 */
function schemaComplete(source: SchemaSource, ctx: Ctx): CompletionResult | null {
  const res = source(ctx)
  if (res instanceof Promise) throw new Error('补全来源不应返回 Promise')
  return res
}

function completeWith(s: SchemaMap, doc: string, pos = doc.length): CompletionResult | null {
  const state = EditorState.create({ doc, extensions: [] })
  // 直接构造上下文：CodeMirror 的 autocompletion 内部就是这么调的
  const ctx = {
    state,
    pos,
    aborted: false,
    explicit: false,
    matchBefore(re: RegExp) {
      const text = state.doc.sliceString(Math.max(0, pos - 100), pos)
      const m = text.match(new RegExp('(?:' + re.source + ')$'))
      if (!m) return null
      return { from: pos - m[0].length, to: pos, text: m[0] }
    },
    addCompletionSource: () => () => {},
  } as unknown as Ctx
  return schemaComplete(makeSchemaCompletion(() => s), ctx)
}

const completeAt = (doc: string, pos = doc.length) => completeWith(schema, doc, pos)

/**
 * 判断某个输入片段是否仍属于该补全结果的有效范围。
 *
 * `validFor` 的类型允许是 RegExp 或函数（CodeMirror 两种都支持），
 * 这里只测我们实际返回的 RegExp 形态。
 */
function matchesValidFor(res: CompletionResult, text: string): boolean {
  const v = res.validFor
  if (!v) return false
  if (v instanceof RegExp) return v.test(text)
  return v(text, 0, 0, EditorState.create({ doc: text }))
}

describe('makeSchemaCompletion', () => {
  it('FROM 之后提示表名', () => {
    const res = completeAt('SELECT * FROM ')
    expect(res).not.toBeNull()
    expect(res!.options.map((o) => o.label).sort()).toEqual(['app_user', 'orders'])
  })

  it('FROM 之后已输入一半：从输入起点替换，且只给匹配的表', () => {
    const doc = 'SELECT * FROM app'
    const res = completeAt(doc)
    expect(res).not.toBeNull()
    // 硬编码：`SELECT * FROM ` 共 14 字符，`app` 从第 14 位开始替换
    expect(res!.from).toBe(14)
    expect(res!.options.map((o) => o.label)).toEqual(['app_user'])
  })

  it('表名候选不重复出现「库.表」那种键', () => {
    const res = completeAt('SELECT * FROM ')
    expect(res!.options.map((o) => o.label)).not.toContain('public.app_user')
  })

  it('别名点号之后提示字段', () => {
    const doc = 'SELECT t. FROM app_user t'
    // 光标放在 `t.` 之后（不是文档末尾）：别名解析要能扫到后面 FROM 里的 t
    const res = completeAt(doc, 'SELECT t.'.length)
    expect(res).not.toBeNull()
    expect(res!.options.map((o) => o.label)).toEqual(['id', 'name', 'email'])
  })

  it('表名点号之后提示字段（不经 FROM 别名）', () => {
    const doc = 'SELECT app_user. FROM app_user'
    const res = completeAt(doc, 'SELECT app_user.'.length)
    expect(res).not.toBeNull()
    expect(res!.options.map((o) => o.label)).toEqual(['id', 'name', 'email'])
  })

  it('INSERT INTO 之后提示表名（提工单常见写法）', () => {
    const res = completeAt('INSERT INTO ')
    expect(res!.options.map((o) => o.label).sort()).toEqual(['app_user', 'orders'])
  })

  it('INSERT INTO 列名括号之后不误判成表位置', () => {
    const res = completeAt('INSERT INTO app_user (name) VALUES (1)')
    // 光标在末尾：后面是 `(1)`，不在表位置，也不在限定前缀上
    expect(res).toBeNull()
  })

  it('WHERE 里不提示表名', () => {
    expect(completeAt('SELECT * FROM app_user WHERE ')).toBeNull()
  })

  it('没有 schema 时什么都不返回（让给关键字补全）', () => {
    expect(completeWith({}, 'SELECT * FROM ')).toBeNull()
  })
})

describe('中文表名 / 列名', () => {
  const cn: SchemaMap = { 订单: ['编号', '金额'] }

  it('FROM 之后能提示中文表名', () => {
    const res = completeWith(cn, 'select * from ')
    expect(res!.options.map((o) => o.label)).toEqual(['订单'])
  })

  it('中文表名打到一半仍能替换到位', () => {
    const doc = 'select * from 订'
    const res = completeWith(cn, doc)
    expect(res!.from).toBe(doc.length - 1)
    expect(res!.options.map((o) => o.label)).toEqual(['订单'])
  })

  it('中文表名 + 点号之后能提示中文字段', () => {
    const doc = 'select 订单. from 订单'
    const res = completeWith(cn, doc, 'select 订单.'.length)
    expect(res!.options.map((o) => o.label)).toEqual(['编号', '金额'])
  })

  it('表名与字段两个分支的 validFor 一致（中文都不被切断）', () => {
    const tableRes = completeWith(cn, 'select * from ')
    const colRes = completeWith(cn, 'select 订单. from 订单', 'select 订单.'.length)
    expect(matchesValidFor(tableRes!, '订')).toBe(true)
    expect(matchesValidFor(colRes!, '编')).toBe(true)
  })
})

describe('表名候选的筛选与截断', () => {
  /** 造 n 张表：tbl_0000 … tb1_NNNN，名字按字典序排列，便于验证「排在后面的也能搜到」。 */
  function bigSchema(n: number): SchemaMap {
    const s: SchemaMap = {}
    for (let i = 0; i < n; i++) s[`tbl_${String(i).padStart(4, '0')}`] = ['a']
    return s
  }

  it('表数超过候选上限时，排在后面的表仍能按前缀搜到', () => {
    // 上限是 500：第 700 张表如果先截断后过滤，就永远搜不出来
    const res = completeWith(bigSchema(800), 'SELECT * FROM tbl_0700')
    expect(res).not.toBeNull()
    expect(res!.options.map((o) => o.label)).toEqual(['tbl_0700'])
  })

  it('前缀为空时仍然限量返回（不让下拉一次渲染上千条）', () => {
    const res = completeWith(bigSchema(800), 'SELECT * FROM ')
    expect(res!.options.length).toBe(500)
  })
})
