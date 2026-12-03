import { describe, expect, it } from 'vitest'
import { completeFromList, type CompletionResult } from '@codemirror/autocomplete'
import { EditorState } from '@codemirror/state'
import { makeSchemaCompletion, tablePositionAt, type SchemaMap } from './completion'

/**
 * 用真实的 CompletionContext 驱动 makeSchemaCompletion：只测纯函数
 * 容易「测试通过但编辑器里弹不出来」，这里连 CodeMirror 的状态一起跑。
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

function completeAt(doc: string, pos = doc.length): CompletionResult | null {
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

  return schemaComplete(makeSchemaCompletion(() => schema), ctx)
}

describe('makeSchemaCompletion', () => {
  it('FROM 之后提示表名', () => {
    const res = completeAt('SELECT * FROM ')
    expect(res).not.toBeNull()
    expect(res!.options.map((o) => o.label).sort()).toEqual(['app_user', 'orders'])
  })

  it('FROM 之后已输入一半：从输入起点替换', () => {
    const doc = 'SELECT * FROM app'
    const res = completeAt(doc)
    expect(res).not.toBeNull()
    expect(res!.from).toBe(doc.length - 3)
    expect(res!.options.map((o) => o.label)).toContain('app_user')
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

  it('WHERE 里不提示表名', () => {
    expect(completeAt('SELECT * FROM app_user WHERE ')).toBeNull()
  })

  it('没有 schema 时什么都不返回（让给关键字补全）', () => {
    const state = EditorState.create({ doc: 'SELECT * FROM ' })
    const ctx = {
      state,
      pos: state.doc.length,
      aborted: false,
      explicit: false,
      matchBefore: () => null,
      addCompletionSource: () => () => {},
    } as unknown as Ctx
    expect(schemaComplete(makeSchemaCompletion(() => ({})), ctx)).toBeNull()
  })
})

describe('tablePositionAt 与补全的联动', () => {
  it('表位置的 from 与补全起点一致', () => {
    const doc = 'UPDATE ord'
    const res = completeAt(doc)
    expect(res!.from).toBe(tablePositionAt(doc, doc.length))
  })
})

// 保证测试用的完整来源能被 autocompletion 接受（避免类型跑偏）
void completeFromList
