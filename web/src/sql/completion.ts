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
 * 候选几十上百条且大多无关，反而盖掉真正想要的字段。
 *
 * 返回 null 表示不在表位置；否则返回替换起点与已输入的片段（供候选预筛）。
 */
export function tablePositionAt(doc: string, pos: number): { from: number; partial: string } | null {
  const { from } = statementRange(doc, pos)
  const rawBefore = doc.slice(from, pos)
  // 遮罩会把未闭合的 `"App` 一起遮成空白（maskLiterals 认所有引号），
  // 那样正在输入的表名就看不见了。所以**片段切分走原文**，只在判断关键字时
  // 用遮罩结果排除「字符串里的 from」。
  const before = maskLiterals(rawBefore)

  // 一段标识符：闭合的 "..." / `...`、未闭合到行尾的 "..." / `...`、普通或中文名
  const SEG = String.raw`"[^"]*"?|` + '`[^`]*`?' + String.raw`|[A-Za-z_\u4e00-\u9fa5][\w$\u4e00-\u9fa5]*`
  // 从末尾剥掉**一段**标识符（可以是空的：刚敲完 `FROM ` 时末尾没有片段）。
  // 不用「可选组」一次匹配整条链：那样正则会把 `public.` 整段吃进可选的
  // 限定段里，$1 变成空、head 退回全文，判断就失效了。
  const tail = new RegExp(String.raw`(${SEG})$`).exec(rawBefore)
  const raw = tail ? tail[1] : ''
  const head = rawBefore.slice(0, rawBefore.length - raw.length)
  const headMasked = before.slice(0, before.length - raw.length)

  // head 必须以表位置关键字结尾；关键字后面允许已写完的 `库.` 限定段。
  // 两边都判：原文匹配得上、遮罩后也匹配得上，才排除 `'from '` 这类字符串内容。
  if (!endsWithTableKeyword(head) || !endsWithTableKeyword(headMasked)) return null

  const partial = raw.replace(/^["`]/, '').replace(/["`]$/, '')
  return { from: pos - raw.length, partial }
}

/** 表位置关键字：出现在它们**后面**的位置才该提示表名。 */
const TABLE_KEYWORDS = ['from', 'join', 'update', 'into', 'truncate']

/**
 * 会「结束」表列表的子句关键字。
 *
 * 从表位置关键字之后到当前逗号之间出现这些词，说明逗号已经不在表列表里了
 * （`FROM a WHERE x IN (1, ` 的逗号属于 IN 列表）。`join` 不算终结：`FROM a JOIN b, c`
 * 是合法的 MySQL 写法，join 之后仍可以跟逗号分隔的表。
 */
const CLAUSE_KEYWORDS = new Set([
  'where',
  'on',
  'using',
  'group',
  'order',
  'having',
  'limit',
  'offset',
  'set',
  'values',
  'value',
  'select',
  'union',
  'returning',
  'window',
  'for',
])

/**
 * 补全期间「正在输入的标识符」的形态，供 `validFor` 使用。
 *
 * 必须包含中文：parse.ts 的 IDENT 认 `\u4e00-\u9fa5`，库里也有中文表名 / 列名。
 * 两处候选（表名、字段）必须用同一个正则，否则会出现「表名能补中文、字段不能」。
 */
const IDENT_VALID_FOR = /^[\w$\u4e00-\u9fa5]*$/

/** 文本里的「词」（标识符的一部分），用于子句关键字检测。 */
const IDENT_WORD_RE = /[A-Za-z_][\w$]*/g

/**
 * text 是否以「表位置关键字 [表] [库.]」结尾。
 *
 * 三种合法形态：
 *   `FROM `            → 关键字后直接是空白
 *   `FROM a, `         → FROM 列表里逗号后的下一张表（多表关联的常见写法）
 *   `FROM public.`     → 已写完库名，下一段是表名
 *
 * 不用一条大正则做这件事：`(?:from|join|...)(?:\s+标识符\s*\.)?\s*$` 这种写法在
 * `FROM public.` 上会回溯错位（`public` 被当成分隔符后的限定段、`.` 又要求
 * 后面紧跟结尾），实测判不出来。改成「剥末尾 → 取最后一个词 → 比对」的逐步形式。
 */
function endsWithTableKeyword(text: string): boolean {
  let s = text.replace(/\s+$/, '')
  // 1) 末尾是逗号：只允许出现在 FROM / JOIN 之后的表列表里（`FROM a, `）
  if (s.endsWith(',')) {
    return hasOpenTableList(s.slice(0, -1))
  }
  // 2) 末尾是一个或多个已写好的限定段（`FROM public.` / `FROM db.public.`）。
  // 循环剥而不是剥一次：三段名 `db.schema.` 只剥一段会剩 `FROM db.schema`，
  // 最后一个词变成 schema，就匹配不上关键字了。
  //
  // 正则必须只认「一段标识符 + 点」（不含前置分隔符）：`a.b.` 里 `b` 前面是点，
  // 要求前置分隔符的写法根本匹配不上，循环一次都不进。
  const dot = /("[^"]*"|`[^`]*`|[^\s,.(]+)\s*\.\s*$/
  let m = dot.exec(s)
  while (m) {
    s = s.slice(0, m.index).replace(/\s+$/, '')
    m = dot.exec(s)
  }
  // 3) 取文本里最后一个词，比对表位置关键字
  m = /(?:^|[\s,(])([A-Za-z_]+)\s*$/.exec(s)
  return !!m && TABLE_KEYWORDS.includes(m[1].toLowerCase())
}

/**
 * 逗号前那截是否处在「还没结束的表列表」里。
 *
 * 判法：取**最后一个**表位置关键字（from/join/update/into/truncate，含它自己的
 * 位置），看从它之后到逗号为止这段里有没有「结束表列表」的迹象：
 *   - 出现 `(`       → 已经进了列名列表 / 函数参数 / 子查询
 *   - 出现子句关键字（where / on / group / set …）→ 表列表已经结束
 *
 * 为什么不能只看「最近的关键字是不是 from」：`FROM a WHERE b, ` 里最近的关键字
 * 确实是 from，但 where 已经结束了表列表——那样会把 WHERE 里的逗号误判成表位置，
 * 在 `WHERE id IN (1, ` 后面弹一堆表名。
 *
 * 也**不对词数设上限**：`from a, b, c,`、`from a as t1,`、`from orders o as o1,`
 * 都是合法表列表，按词数判会在三张表 / 带 AS 别名时失效（这两个都实测踩过）。
 */
function hasOpenTableList(beforeComma: string): boolean {
  // 从后往前找最后一个表位置关键字
  const kwRe = new RegExp(String.raw`(?:^|[\s,(])(${TABLE_KEYWORDS.join('|')})\b`, 'gi')
  let last: RegExpExecArray | null = null
  let m: RegExpExecArray | null
  while ((m = kwRe.exec(beforeComma)) !== null) {
    // `update` 只有出现在**语句开头**时才是「UPDATE 表名」；`FOR UPDATE` 是
    // 行锁子句，`SELECT ... FROM t WHERE x = 1 FOR UPDATE, ` 里的逗号不属于表列表。
    if (m[1].toLowerCase() === 'update' && m.index > 0) continue
    last = m
  }
  if (!last) return false

  const after = beforeComma.slice(last.index + last[0].length)
  // 出现了左括号就说明已经进了列表 / 子查询：`INSERT INTO t (a, ` 的逗号是列名分隔，
  // `FROM (SELECT ...)` 的子查询也是。表列表里不会出现 `(`。
  if (after.includes('(')) return false
  // 按逗号切成若干「表引用段」。每段是「表名 [别名] [AS 别名]」这类写法，
  // 词数不可靠（`orders o as o1` 有 4 个词却完全合法），所以**不对词数设硬上限**：
  // 真正的判据是下面两条——段内出现 `(`（进了列表 / 子查询）、或出现子句关键字
  // （where / on / group / set …，说明表列表已经结束）。
  //
  // 曾经的写法是「总词数 ≤ 2」，它把三张表以上的 `from a, b, c, ` 全判成非表位置；
  // 改成「每段 ≤ 2 词」后又漏了带 AS 别名的 `from a as t1, `。结论：词数不是判据。
  for (const seg of after.split(',')) {
    if (seg.includes('(')) return false
    const words = seg.match(IDENT_WORD_RE) ?? []
    if (words.some((w) => CLAUSE_KEYWORDS.has(w.toLowerCase()))) return false
  }
  return true
}

/**
 * 表名候选：detail 里给字段数，方便一眼判断是不是要找的那张表。
 *
 * `prefix` 是用户已输入的片段。**必须先按前缀筛再截断**：
 * CodeMirror 的 `validFor` 只在候选生成之后做过滤，如果先 slice 到 500 张、
 * 让它去筛，排在 500 之后（大写开头的表、按建表顺序靠后的业务表）的表
 * 就永远搜不到了——用户看着「明明有这张表，就是不提示」。
 */
function tableOptions(schema: SchemaMap, prefix = ''): Completion[] {
  const q = prefix.toLowerCase()
  const names = Object.keys(schema)
    // 只列裸表名：`库.表` 那份键是给「限定前缀」用的，重复出现只会让候选翻倍
    .filter((k) => !k.includes('.'))
    .filter((k) => q === '' || k.toLowerCase().startsWith(q))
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
    const tableAt = tablePositionAt(doc, context.pos)
    if (tableAt !== null) {
      const options = tableOptions(schema, tableAt.partial)
      if (options.length > 0) {
        return { from: tableAt.from, options, validFor: IDENT_VALID_FOR }
      }
      return null
    }

    const { parents, from } = resolveQueryContext(doc, context.pos)
    if (parents.length === 0) return null

    const ref = resolveTableByPrefix(tableRefsAt(doc, context.pos), parents)
    if (!ref) return null

    const options = columnOptions(schema, ref)
    if (options.length === 0) return null
    // 标识符允许中文（parse.ts 的 IDENT 也是这么定义的），validFor 必须一致：
    // 只写 [\w$] 时中文列名打到一半候选就消失了
    return { from, options, validFor: IDENT_VALID_FOR }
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
