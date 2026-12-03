/**
 * 查询页 SQL 编辑器（CodeMirror 6）的扩展集合。
 *
 * 目标只有一件事：`别名.` 或 `表名.` 之后提示该表的字段——别名从当前语句的
 * FROM / JOIN 里实时解析。其余位置（SELECT 开头、WHERE、FROM 之后）不再给
 * 表名或字段候选，理由见 makeSchemaCompletion 的注释。
 *
 * 为什么不用 `@codemirror/lang-sql` 自带的 schema 补全：它只在语句语法
 * 完整时才认得出别名，而用户敲到一半（`SELECT t. FROM app_user t` 还在写）
 * 正是最需要提示的时刻——那时 lang-sql 直接返回 null，什么也不提示。
 * 这里用 parse.ts 的容错扫描接管补全来源。
 *
 * 使用方：查询页（QueryPage）与提交工单页（changes/SubmitTab）共用，
 * 各自负责把选中数据源 + 库的 schema 灌进来（buildSchemaMap）。
 */
import {
  autocompletion,
  type Completion,
  type CompletionContext,
  type CompletionResult,
  type CompletionSource,
} from '@codemirror/autocomplete'
import { keywordCompletionSource, type SQLDialect } from '@codemirror/lang-sql'
import { hoverTooltip, type EditorView, type Tooltip } from '@codemirror/view'
import {
  maskLiterals,
  parseTableRefs,
  resolveQueryContext,
  resolveTableByPrefix,
  type TableRef,
} from './parse'

/**
 * 编辑器使用的 schema：表名 → 字段名数组。
 *
 * PostgreSQL 下同一张表可能同时以 `app_user` 和 `public.app_user` 作键，
 * 因为用户在 SQL 里两种写法都会用，补全得都认。
 */
export type SchemaMap = Record<string, string[]>

/**
 * 把「整库表结构」接口的返回整理成编辑器用的 SchemaMap。
 *
 * PostgreSQL 的「库」是 schema，SQL 里常写 `schema.table`，
 * 因此同一张表放两份键（裸表名 + 库名.表名），两种写法都能命中补全。
 *
 * 查询页与提交工单页共用：两边各写一遍的话，改了其中一处就会出现
 * 「查询页能提示、工单页提示不到」这种一半好一半坏的状态。
 */
export function buildSchemaMap(items: { table: string; columns: string[] }[], db: string): SchemaMap {
  const map: SchemaMap = {}
  for (const t of items) {
    map[t.table] = t.columns
    map[`${db}.${t.table}`] = t.columns
  }
  return map
}

/** 候选里最多列多少字段：几千条的下拉反而没法用。 */
const MAX_COLUMN_OPTIONS = 300

/** 候选里最多列多少张表：整库几千张表时下拉会卡，先到先得。 */
const MAX_TABLE_OPTIONS = 500

/** 一段 SQL 语句的范围。别名解析必须限制在当前语句内。 */
function statementRange(doc: string, pos: number): { from: number; to: number } {
  let from = 0
  for (let i = 0; i < pos; i++) {
    if (doc[i] === ';') from = i + 1
  }
  let to = doc.length
  for (let i = pos; i < doc.length; i++) {
    if (doc[i] === ';') {
      to = i
      break
    }
  }
  return { from, to }
}

/** 解析游标所在语句里的 FROM / JOIN 表引用。 */
export function tableRefsAt(doc: string, pos: number): TableRef[] {
  const { from, to } = statementRange(doc, pos)
  const stmt = doc.slice(from, to)
  // 位置修正成文档绝对偏移，悬停提示与排序都依赖它
  return parseTableRefs(maskLiterals(stmt)).map((r) => ({ ...r, from: r.from + from }))
}

/**
 * 游标是否正处在「该写表名」的位置。
 *
 * 只认这几个上下文（都是语法的硬性位置，写错就是语法错误）：
 *   FROM t / JOIN t / UPDATE t / INSERT INTO t / DELETE FROM t / TRUNCATE t
 * 紧跟在关键字（或 `,`）之后即可，允许已输入一部分表名。
 *
 * 不做「整库任意位置都提示表名」：那会在 WHERE 里、字段名后面到处弹表名，
 * 候选几十上百条且大多无关，反而盖掉真正想要的字段。这和「输入表名自动补
 * 全」的直觉不同，但 Navicat / DataGrip 同样是按上下文收窄的。
 *
 * 返回替换起点（当前输入片段的起点）；不在表位置上返回 null。
 */
export function tablePositionAt(doc: string, pos: number): number | null {
  const { from } = statementRange(doc, pos)
  const before = maskLiterals(doc.slice(from, pos))
  // 表名允许 库.表（PG 的 schema.table），所以片段里可以有一个点
  const m = /(?:^|[\s,(])(?:[A-Za-z_][\w$]*\.)?([A-Za-z_][\w$]*)?$/.exec(before)
  if (!m) return null
  const partial = m[1] ?? ''
  // partial 之前那截（已扣掉当前输入）必须正好以「表位置关键字」结尾
  const head = before.slice(0, before.length - partial.length)
  if (!/(?:^|[\s,(])(?:from|join|update|into|truncate)(?:\s+[A-Za-z_][\w$]*\.)?\s*$/i.test(head)) return null
  return pos - partial.length
}

/** 表名候选：detail 里给字段数，方便一眼判断是不是要找的那张表。 */
function tableOptions(schema: SchemaMap): Completion[] {
  const names = Object.keys(schema)
    // 只列裸表名：`库.表` 那份键是给「限定前缀」用的，重复出现只会让候选翻倍
    .filter((k) => !k.includes('.'))
    .slice(0, MAX_TABLE_OPTIONS)
  return names.map((name) => ({
    label: name,
    type: 'class',
    detail: `${schema[name].length} 字段`,
  }))
}

/** 生成字段候选。detail 里带表名，从下拉里一眼能看出字段属于哪张表。 */
function columnOptions(schema: SchemaMap, ref: TableRef): Completion[] {
  const cols = schema[ref.table] ?? []
  if (cols.length === 0) return []
  return cols.slice(0, MAX_COLUMN_OPTIONS).map((name, i) => ({
    label: name,
    type: 'property',
    detail: ref.table,
    info: `${ref.table}.${name}`,
    // 保持建表顺序：boost 递减，靠前的字段排得越前。主键与常用列通常在表头，
    // 这与 Navicat 的排序直觉一致（按字母序反而难找）。
    boost: Math.max(0, 100 - i) / 100,
  }))
}

/**
 * schema 补全来源，两种情形：
 *
 *   1. 「表位置」（FROM / JOIN / UPDATE / INSERT INTO / DELETE FROM / TRUNCATE
 *      之后）→ 提示本库的表名。这是用户最需要的地方：表名拼错一个字母，
 *      后果是「表不存在」或「没有权限」，从报错里看不出区别。
 *   2. 「带点号的限定前缀」（`t.` / `app_user.` / `public.app_user.`）→ 该表字段，
 *      别名从当前语句的 FROM / JOIN 里实时解析。
 *
 * 为什么**不**在「SELECT 之后」「WHERE 里」提示字段：字段候选是整库的并集，
 * 没有 FROM 时只能把每张表的列都列出来，上千条既选不准，也会把真正想要的
 * 表名挤到看不见。只有「用户已经指明了是哪张表」（前缀带点号）或
 * 「语法要求写表名」（表位置）这两种目标唯一的场景才弹。
 *
 * 其余位置返回 null，让给关键字补全。
 */
export function makeSchemaCompletion(getSchema: () => SchemaMap): CompletionSource {
  return (context: CompletionContext): CompletionResult | null => {
    const schema = getSchema()
    const doc = context.state.doc.toString()
    // 没有 schema 时完全让给关键字补全，不做任何臆测
    if (Object.keys(schema).length === 0) return null

    // 表位置优先：`FROM app_us|` 里 `app_us` 也可能被当成限定前缀的一部分，
    // 先判表位置才能给出表名而不是空。
    const tableFrom = tablePositionAt(doc, context.pos)
    if (tableFrom !== null) {
      const options = tableOptions(schema)
      if (options.length > 0) return { from: tableFrom, options, validFor: /^[\w$]*$/ }
      return null
    }

    const { parents, from } = resolveQueryContext(doc, context.pos)
    if (parents.length === 0) return null

    const ref = resolveTableByPrefix(tableRefsAt(doc, context.pos), parents)
    if (!ref) return null

    const options = columnOptions(schema, ref)
    if (options.length === 0) return null
    return { from, options, validFor: /^[\w$]*$/ }
  }
}

/**
 * 悬停提示：把鼠标放在表名或别名上，显示它的字段清单。
 *
 * 与补全共用同一份 schema 与解析结果，所以「能补全的表」也「能悬停」，
 * 不会出现补全拿得到字段、悬停却一片空白这种不一致。
 */
export function makeHoverTooltip(getSchema: () => SchemaMap) {
  return hoverTooltip(
    (view, pos, side): Tooltip | null => {
      const schema = getSchema()
      if (Object.keys(schema).length === 0) return null

      const doc = view.state.doc.toString()
      const refs = tableRefsAt(doc, pos)
      if (refs.length === 0) return null

      // 找出光标所在位置的标识符
      const line = view.state.doc.lineAt(pos)
      const text = line.text
      let start = pos - line.from
      let end = start
      while (start > 0 && /[\w$]/.test(text[start - 1])) start--
      while (end < text.length && /[\w$]/.test(text[end])) end++
      const word = text.slice(start, end)
      if (!word) return null

      const lower = word.toLowerCase()
      const ref = refs.find((r) => r.alias.toLowerCase() === lower) ?? refs.find((r) => r.table.toLowerCase() === lower)
      if (!ref) return null

      const cols = schema[ref.table] ?? []
      const from = line.from + start
      const to = line.from + end
      if (pos < from || pos > to + 1 || side < 0) return null

      return {
        pos: from,
        end: to,
        above: true,
        create: () => {
          const dom = document.createElement('div')
          dom.className = 'dw-sql-hover'
          const head = document.createElement('div')
          head.className = 'dw-sql-hover__head'
          head.textContent = `${ref.table}${ref.alias !== ref.table ? `（别名 ${ref.alias}）` : ''} · ${cols.length} 个字段`
          dom.appendChild(head)
          if (cols.length === 0) {
            const empty = document.createElement('div')
            empty.className = 'dw-sql-hover__empty'
            empty.textContent = '未取到字段，可能是表不存在或没有读取权限'
            dom.appendChild(empty)
          } else {
            const list = document.createElement('div')
            list.className = 'dw-sql-hover__cols'
            for (const c of cols.slice(0, 120)) {
              const item = document.createElement('span')
              item.textContent = c
              list.appendChild(item)
            }
            dom.appendChild(list)
          }
          return { dom }
        },
      }
    },
    { hoverTime: 250 },
  )
}

/**
 * 组装编辑器扩展。
 *
 * override 两个来源：schema 补全在前（更具体），关键字补全在后。
 * 关键字补全用大写，与 `upperCaseKeywords: true` 的惯例一致，
 * 避免同一份 SQL 里 `select` 和 `SELECT` 混着出现。
 *
 * `activateOnTyping: true` 让候选在打字时自动弹出；表位置与 `t.` 之外的
 * 位置仍然只给关键字（见 makeSchemaCompletion 的注释）。
 */
export function buildSqlExtensions(opts: {
  getSchema: () => SchemaMap
  getDialect: () => SQLDialect
}) {
  return [
    autocompletion({
      override: [
        makeSchemaCompletion(opts.getSchema),
        keywordCompletionSource(opts.getDialect(), true),
      ],
      activateOnTyping: true,
      closeOnBlur: true,
    }),
    makeHoverTooltip(opts.getSchema),
  ]
}

export type { EditorView }
