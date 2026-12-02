/**
 * MongoDB 变更命令的拆分。
 *
 * 与后端 `adapter.SplitMongoStatements` **同一套分隔规则**（两边各有一份实现，
 * 改动时务必同时改）：
 *   - 分隔符是分号与换行，但只在括号与字符串**之外**才算——
 *     命令里的文档是 JSON，字符串值里可能有分号（{"note": "a;b"}），
 *     文档跨行书写也是 mongosh 里的常态；
 *   - `//` 行注释与 `/* *\/` 块注释丢弃。
 *
 * 为什么前端也要拆：MongoDB 命令不像 SQL 那样有统一的「语句」边界，
 * 用户很自然会把两条 insertOne 各写一行。以前前端把整块内容当成**一条语句**
 * 提交，后端 `ParseMongoChange` 只认第一个 `db.<集合>.<操作>(…)`，
 * 第二行既不执行也不回滚——「写两条、只回滚一条」就是这么来的。
 *
 * 现在拆成 N 条后，每条命令是一个子单：分别执行、分别生成回滚，回滚也是逐条还原。
 */

/** 逐字符扫描出的命令片段（含起止偏移，便于调用方报错定位）。 */
interface Segment {
  text: string
  /** 在原串里的起始偏移 */
  from: number
}

/**
 * 把一段 mongosh 命令按分号 / 换行拆成单条命令（已 trim，丢弃空片段与注释）。
 *
 * 不识别反引号模板串与正则字面量：mongosh 的变更命令里不会出现它们，
 * 多认一种语法就要多一套转义规则，收益不成比例。
 */
export function splitMongoCommands(script: string): string[] {
  return scanMongoSegments(script).map((s) => s.text)
}

/** 扫描出所有命令片段，供需要定位偏移的调用方（例如逐条报错）使用。 */
export function scanMongoSegments(script: string): Segment[] {
  const out: Segment[] = []
  let buf = ''
  let start = -1
  let depth = 0
  let quote: string | null = null

  const flush = () => {
    const text = buf.trim()
    buf = ''
    if (text !== '') out.push({ text, from: start })
    start = -1
  }

  for (let i = 0; i < script.length; i++) {
    const c = script[i]

    if (start < 0 && !/\s/.test(c)) start = i

    if (quote) {
      buf += c
      if (c === '\\' && i + 1 < script.length) {
        buf += script[i + 1]
        i++
        continue
      }
      if (c === quote) quote = null
      continue
    }

    if (c === '"' || c === "'") {
      quote = c
      buf += c
      continue
    }
    if (c === '(' || c === '[' || c === '{') {
      depth++
      buf += c
      continue
    }
    if (c === ')' || c === ']' || c === '}') {
      depth--
      buf += c
      continue
    }
    // 注释：整段丢弃（与后端一致，注释不是命令的一部分）
    if (c === '/' && script[i + 1] === '/') {
      while (i < script.length && script[i] !== '\n') i++
      flush()
      continue
    }
    if (c === '/' && script[i + 1] === '*') {
      const end = script.indexOf('*/', i + 2)
      if (end < 0) break
      i = end + 1
      continue
    }
    if (depth === 0 && (c === ';' || c === '\n')) {
      flush()
      continue
    }
    buf += c
  }
  flush()
  return out
}
