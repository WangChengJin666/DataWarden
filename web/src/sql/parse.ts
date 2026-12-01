/**
 * SQL 编辑器的轻量解析工具。
 *
 * 为什么不用完整解析器：`@codemirror/lang-sql` 自带的别名识别（getAliases）
 * 只在语句语法**完整**时才生效——输入到 `SELECT t. FROM app_user t` 之前，
 * 语句处于语法错误的中间态，它拿不到别名，`t.` 也就提示不出字段。
 * 而「刚敲完 FROM 就开始写 WHERE t.」恰恰是最常见的输入路径。
 *
 * 所以这里按 Navicat 的做法做**容错扫描**：正则找 FROM / JOIN 后面的
 * 「表名 [AS] 别名」，再按游标位置找出当前正在输入的限定前缀。
 * 正则不追求覆盖全部 SQL 语法（子查询、LATERAL、函数表等），
 * 目标是「正常查询的 90% 能提示对」，解析不出来就退化成不提示，不会给出错提示。
 *
 * 文件内全部是纯函数，便于单测——这部分逻辑最容易出回归。
 */

/** 一处「表引用」：FROM / JOIN 后面的 库.表 或 表，以及它的别名。 */
export interface TableRef {
  /** 库（PostgreSQL 的 schema / MySQL 的 database），未写时为空串 */
  database: string
  table: string
  /** 别名。没写别名时**等于表名**，这样 `app_user.id` 与 `t.id` 都能命中 */
  alias: string
  /** 该表引用在文档里的起始偏移，仅用于提示排序（越靠前越可能相关） */
  from: number
}

/** 游标处的补全上下文。 */
export interface QueryContext {
  /** 限定前缀，如 `t.` 得到 ['t']，`public.app_user.` 得到 ['public','app_user'] */
  parents: string[]
  /** 前缀在文档中的起点：补全替换范围从这里开始 */
  from: number
  /** 前缀后面是否已经跟了字符（用于判断是不是空上下文） */
  empty: boolean
}

// 标识符：普通写法、双引号、反引号、方括号（MSSQL）
const IDENT = String.raw`(?:"[^"]+"|` + '`[^`]+`' + String.raw`|\[[^\]]+\]|[A-Za-z_\u4e00-\u9fa5][\w$\u4e00-\u9fa5]*)`

/** 把 `"orders"` / `` `orders` `` / `[orders]` 还原成裸名。 */
function unquote(raw: string): string {
  const s = raw.trim()
  if (s.length >= 2) {
    const head = s[0]
    if ((head === '"' && s.endsWith('"')) || (head === '`' && s.endsWith('`')) || (head === '[' && s.endsWith(']'))) {
      return s.slice(1, -1)
    }
  }
  return s
}

/**
 * 去掉注释，并把字符串字面量与注释替换成等长空白。
 *
 * 等长是关键：替换后所有下标仍与原文一致，补全范围（from）才不会错位。
 * 不去掉的话，注释里的 `from` 或字符串里的 `t.` 会污染解析结果。
 *
 * `identifiers` 为 true 时连 `"…"` 与 `` `…` `` 也遮掉（见 maskStrings）；
 * 默认保留它们，因为补全要把 `FROM "AppUser" u` 当成表引用来解析。
 */
export interface MaskOptions {
  identifiers?: boolean
  /** 认 MySQL 的 `#` 行注释（仅工单链路、且目标库是 MySQL 时为 true）。 */
  mysqlHash?: boolean
}

export function maskLiterals(sql: string, opts: MaskOptions = {}): string {
  let out = ''
  let i = 0
  const n = sql.length
  const blank = (s: string) => s.replace(/[^\n]/g, ' ')
  // 三种引号都认双写转义。反斜杠转义按方言：MySQL（mysqlHash）的 ' 与 " 字符串认（反引号标识符不认）；
  // PostgreSQL 默认 standard_conforming_strings=on，'a\\' 在它看来是已闭合的串，照 MySQL 规则遮会把
  // 后面的 `, DROP COLUMN b` 一起吞成字符串——与后端 changesvc.maskSQL 同规则，改两边都要改。
  // 反斜杠只在工单链路（identifiers + mysqlHash）下认；补全那条路径一直不认它，不改它的行为。
  const isQuote = (ch: string) => ch === "'" || (opts.identifiers && (ch === '"' || ch === '`'))

  while (i < n) {
    const c = sql[i]
    const next = sql[i + 1]

    // 行注释。MySQL 要求 `--` 后跟空白才是注释，`a--1` 是 a - (-1)：工单链路且目标库是 MySQL 时
    // （mysqlHash，与后端 changesvc.maskLiterals 的 hashComment 同口径）按这条规则判——
    // 否则 `SET a = 1--1 WHERE id = 2; ...` 的后半截被当注释吞掉，前端数的条数与后端不一致。
    // 其他路径（补全、PG）沿用「-- 即注释」：补全只是少提示一点，PG 的 `--` 本就不要求空白。
    // 空白集合与后端 isSpaceByte 一致（空格 / 制表 / 回车 / 换行），不用 \s：它还匹配 \f、
    // 控制字符与 NBSP，而后端不认，前后端会把同一行判成「注释 / 代码」两种结果。
    const dashIsComment =
      c === '-' && next === '-' && !(opts.mysqlHash && i + 2 < n && !/[ \t\r\n]/.test(sql[i + 2]))
    if (dashIsComment) {
      let end = sql.indexOf('\n', i)
      if (end < 0) end = n
      out += blank(sql.slice(i, end))
      i = end
      continue
    }
    // MySQL 的 `#` 行注释：只在工单的条数 / 拆分下、且目标库是 MySQL 时才认
    // （mysqlHash，与后端 changesvc.maskLiterals 的 hashComment 同口径），补全路径行为不变。
    // 不认的话 `UPDATE user SET status = 1 # active\nWHERE ...` 会被按分号拆成两条，
    // 第 1 条在 MySQL 上是不带 WHERE 的全表更新——预览与实际执行不一致。
    // 反过来，PostgreSQL 里 `#` 是操作符（异或、几何、jsonb 的 #-），不能当注释：
    // 当成注释会把 `SET a = 1 # 2; WHERE` 的后半截吞掉。`#>` / `#>>` 两边都不算注释。
    if (opts.mysqlHash && c === '#' && next !== '>') {
      let end = sql.indexOf('\n', i)
      if (end < 0) end = n
      out += blank(sql.slice(i, end))
      i = end
      continue
    }
    // 块注释
    if (c === '/' && next === '*') {
      let end = sql.indexOf('*/', i + 2)
      end = end < 0 ? n : end + 2
      out += blank(sql.slice(i, end))
      i = end
      continue
    }
    // 字符串 '...' 与 $tag$...$tag$（PG 的美元引用）；identifiers 模式下还有 "..." 与 `...`
    if (isQuote(c)) {
      let j = i + 1
      // PG 的 E'...' 字符串另认反斜杠转义（E 紧贴引号、前面不是标识符字符）
      const eString =
        c === "'" && opts.identifiers && !opts.mysqlHash && i > 0 && (sql[i - 1] === 'e' || sql[i - 1] === 'E') &&
        !/[A-Za-z0-9_$]/.test(sql[i - 2] ?? ' ')
      while (j < n) {
        if (opts.identifiers && (opts.mysqlHash ? c !== '`' : eString) && sql[j] === '\\' && j + 1 < n) {
          j += 2
          continue
        }
        if (sql[j] === c) {
          j += 1
          break
        }
        j += 1
      }
      out += blank(sql.slice(i, j))
      i = j
      continue
    }
    // PG 的美元引用 $$…$$ / $tag$…$tag$，常用于函数体。tag 可为空，否则不能以数字开头
    // （$1 是占位符、$user 是变量），与后端 changesvc.dollarTag 同规则。
    if (c === '$') {
      // 美元引用只有 PostgreSQL 有，且 $ 必须处在词首（前面不是标识符字符 / $）：PG 词法把 c$y$z 当成一个
      // 标识符，不是一个美元引用；MySQL 的 $ 是普通字符。与后端 changesvc.maskSQL 同规则。
      // PG 的标识符允许 ≥0x80 的字节（é$tag$ 是一个标识符），高字节也算词中
      const wordStart = i === 0 || !/[A-Za-z0-9_$\u0080-\uffff]/.test(sql[i - 1])
      const m = opts.mysqlHash || !wordStart ? null : /^\$(?:[A-Za-z_][A-Za-z0-9_]*)?\$/.exec(sql.slice(i))
      if (m) {
        const tag = m[0]
        const end = sql.indexOf(tag, i + tag.length)
        const j = end < 0 ? n : end + tag.length
        out += blank(sql.slice(i, j))
        i = j
        continue
      }
    }
    out += c
    i += 1
  }
  return out
}

/**
 * 工单链路的方言：`#` 到行尾是否算注释只对 MySQL 成立（后端 changesvc.Dialect 同口径）。
 */
export type SqlDialect = 'mysql' | 'postgresql'

/**
 * 在 maskLiterals 的基础上，把 `"…"` 与 `` `…` `` 也遮掉。
 *
 * maskLiterals 默认保留这两段：补全要把 `FROM "AppUser" u` 当成表引用来解析。
 * 但工单的条数 / 拆分 / 关键字判断要与后端 changesvc.maskLiterals 对齐
 * （后端三种引号都遮），否则 PostgreSQL 的 `SET note = "a;b"` 会被前端当成两条，
 * 拆成两张残缺的工单提交上去。
 *
 * 走同一个扫描器而不是另写正则：引号成对、双写转义、`\'` 的判定只能有一份，
 * 正则版会把 `"a"";"` 这类切错。
 */
function maskStrings(sql: string, dialect?: SqlDialect): string {
  return maskLiterals(sql, { identifiers: true, mysqlHash: dialect === 'mysql' })
}

/**
 * 统计 SQL 里的语句条数：字符串与注释里的分号不算，末尾多余的分号也不算。
 *
 * 工单提交前用它实时提示；多条时提交页会进入「拆分预览」。后端会用同一套规则
 * 再判每一条（changesvc.CountStatements），这里是展示层的提前提醒。
 */
export function countStatements(sql: string, dialect?: SqlDialect): number {
  return maskStrings(sql, dialect)
    .split(';')
    .filter((part) => part.trim() !== '').length
}

/**
 * 把一段包含多条语句的 SQL 按分号拆开，返回每条语句的**原文**（trim 过）。
 *
 * 只切代码部分的分号：字符串与注释里的不切（靠 maskStrings 遮掉后再找）。
 * 语句前面的注释跟着那条语句走（它位于上一个分号与语句之间）；
 * 只剩注释、没有代码的片段会被丢弃。末尾多一个分号不会多出一条空语句。
 *
 * 工单页用它做「多条语句自动拆成多张工单」的预览，拆分顺序就是用户填写的顺序，
 * 用户可以在预览里调整后再提交。后端不拆分（每张工单仍只能有一条语句）。
 *
 * dialect 决定 `#` 是否算行注释。调用方知道目标库类型时必须传：
 * 按 PG 规则拆 MySQL 语句，注释里 `;` 后面的半截会被当成一条独立语句建出一张工单。
 * 不传按 PG 规则处理（不把 `#` 当注释）。
 */
export function splitStatements(sql: string, dialect?: SqlDialect): string[] {
  const masked = maskStrings(sql, dialect)
  const parts: string[] = []
  let start = 0
  for (let i = 0; i < masked.length; i++) {
    if (masked[i] === ';') {
      parts.push(sql.slice(start, i))
      start = i + 1
    }
  }
  parts.push(sql.slice(start))
  return parts.map((p) => p.trim()).filter((p) => p !== '' && maskStrings(p, dialect).trim() !== '')
}

/**
 * 判断一条 UPDATE / DELETE 语句是否带 WHERE 条件。
 *
 * 只看代码部分（已遮掉字符串、注释与引号标识符），避免 `SET note = 'no where'` 被误判。
 * 判据是「代码部分出现过 WHERE」，**不区分层级**：`UPDATE a SET b = (SELECT 1 FROM t WHERE id = 1)`
 * 的 WHERE 在子查询里，也算「有条件」——只少一条提醒，不会误拦，所以不做括号层级扫描。
 * 工单页用它给出提醒：没有 WHERE 的更新会作用于整张表。
 */
export function isUnconditionalWrite(sql: string, dialect?: SqlDialect): boolean {
  const masked = maskStrings(sql, dialect).trim()
  if (!/^(UPDATE|DELETE)\b/i.test(masked)) return false
  return !/\bWHERE\b/i.test(masked)
}

/**
 * 判断语句是否以某个关键字开头（关键字之间允许任意空白，且后面不能紧跟标识符字符）。
 *
 * `DROP\n  TABLE` 与 `DROP TABLE` 同等对待；表名 `DROP_TABLES` 与 `"DROP TABLE"` 都不会命中。
 */
export function startsWithKeyword(sql: string, keyword: string, dialect?: SqlDialect): boolean {
  const masked = maskStrings(sql, dialect).trim()
  const re = new RegExp('^' + keyword.replace(/\s+/g, '\\s+') + '(?![A-Za-z0-9_])', 'i')
  return re.test(masked)
}

/**
 * FROM / JOIN 后面的表引用。
 *
 * 匹配形态（`t1` 为库或表名）：
 *   FROM app_user t
 *   FROM app_user AS t
 *   FROM public.app_user AS t
 *   JOIN "AppUser" u ON ...
 *   FROM app_user            → alias 取 app_user
 *
 * 不匹配子查询 `FROM (SELECT ...)`：那需要真正解析括号层级，
 * 子查询里的别名由内层自己的 FROM 贡献，顶层拿不到也不该拿。
 */
const TABLE_REF = new RegExp(
  String.raw`\b(?:from|join)\s+(${IDENT}(?:\s*\.\s*${IDENT})?)(?:\s+(?:as\s+)?(${IDENT}))?`,
  'gi',
)

const KEYWORDS_AFTER_TABLE = new Set(
  (
    'where group order having limit offset union intersect except on using ' +
    'inner left right full cross join natural straight_join window fetch for ' +
    'returning lateral sets'
  ).split(' '),
)

/** 从（已 mask 的）SQL 中提取全部表引用及其别名。 */
export function parseTableRefs(masked: string): TableRef[] {
  const refs: TableRef[] = []
  TABLE_REF.lastIndex = 0
  let m: RegExpExecArray | null
  while ((m = TABLE_REF.exec(masked)) !== null) {
    const full = unquote(m[1]).replace(/\s+/g, '')
    const parts = full.split('.')
    const table = parts[parts.length - 1]
    let alias = table

    const candidate = m[2] ? unquote(m[2]) : ''
    // 别名位置上的可能是子句关键字（`FROM t WHERE x`）或另一个表名
    // （`FROM a, b` 的逗号写法不会被这里匹配到，但 `FROM t natural join` 会）
    if (candidate && !KEYWORDS_AFTER_TABLE.has(candidate.toLowerCase())) {
      alias = candidate
    }

    refs.push({
      database: parts.length > 1 ? parts.slice(0, -1).join('.') : '',
      table,
      alias,
      from: m.index,
    })
  }
  return refs
}

/**
 * 判断游标处正在输入什么，返回限定前缀与替换起点。
 *
 * 例：
 *   `SELECT t.|`            → parents ['t'],     from 指向 `t.` 之后
 *   `SELECT t.na|`          → parents ['t'],     from 指向 `na` 起点
 *   `SELECT * FROM a WHERE |` → parents [],     from 为游标
 *   `SELECT 'x.|'`          → parents []（字符串内不提示）
 */
export function resolveQueryContext(doc: string, pos: number): QueryContext {
  const masked = maskLiterals(doc)
  const before = masked.slice(0, pos)

  // 匹配「[限定链] + 当前正在输入的标识符片段」
  // 结尾允许零个字符（刚敲完点号），所以片段部分用 * 而不是 +
  const m = new RegExp(
    String.raw`((?:(?:${IDENT})\s*\.\s*)*)((?:${IDENT})?)$`,
  ).exec(before)

  if (!m) {
    return { parents: [], from: pos, empty: true }
  }

  const chain = m[1] ?? ''
  const partial = m[2] ?? ''
  const parents = chain
    ? chain
        .split('.')
        .map((s) => unquote(s))
        .filter((s) => s !== '')
    : []

  return {
    parents,
    from: pos - partial.length,
    empty: partial.length === 0 && parents.length === 0,
  }
}

/**
 * 把限定前缀（如 ['t'] 或 ['public','app_user']）解析成具体的表。
 *
 * 匹配优先级：别名 → 表名 → 库名.表名。返回 null 表示「前缀指向的东西
 * 不在 FROM/JOIN 里」，此时不该给出任何列提示——否则用户会拿到
 * 一张根本没被查询的表的字段，比不提示更糟。
 */
export function resolveTableByPrefix(refs: TableRef[], parents: string[]): TableRef | null {
  if (parents.length === 0) return null
  const last = parents[parents.length - 1].toLowerCase()
  const parentDb = parents.length > 1 ? parents.slice(0, -1).join('.').toLowerCase() : ''

  const byAlias = refs.find((r) => r.alias.toLowerCase() === last)
  if (byAlias) return byAlias

  const byTable = refs.find(
    (r) => r.table.toLowerCase() === last && (!parentDb || r.database.toLowerCase() === parentDb),
  )
  return byTable ?? null
}
