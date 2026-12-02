/**
 * Redis 工单「界面编辑值」→ 命令文本的翻译层。
 *
 * 全是纯函数，不碰 React、不发请求：这样能用 vitest 直接单测，
 * 也能把产物喂给后端 redisq.ParseRedisScript 做跨语言对拍
 * （见 internal/redisq/testdata/frontend_commands.json）。
 *
 * 只生成 redisq.write.go 白名单里的命令。前端不复制白名单做预校验——
 * 那会变成两套规则、迟早漂移；拼错的命令由后端 400 兜住。
 */

export type RedisType = 'string' | 'hash' | 'list' | 'set' | 'zset'

/** 取值接口里编辑器真正用到的字段（不整体透传响应）。 */
export interface RedisKeyState {
  key: string
  type: RedisType
  value?: string
  fields?: Record<string, string>
  /** list / set 为元素；zset 为 `member:score`（按最后一个冒号切） */
  items?: string[]
  /** -1 永不过期，>0 剩余毫秒 */
  ttlMs: number
  elementCount: number
}

export type RedisEdit =
  | { kind: 'setString'; value: string }
  | { kind: 'hashField'; field: string; value: string | null }
  | { kind: 'listSet'; index: number; value: string }
  | { kind: 'listAppend'; value: string; side: 'L' | 'R' }
  | { kind: 'listRemove'; value: string }
  | { kind: 'setMember'; member: string; add: boolean }
  | { kind: 'zsetMember'; member: string; score: string | null }
  | { kind: 'ttl'; seconds: number }
  | { kind: 'deleteKey' }

export type RedisInitial = string | [string, string][] | string[]

export type RedisChange =
  | { mode: 'create'; key: string; type: RedisType; initial: RedisInitial; ttlSeconds: number }
  | { mode: 'update'; key: string; original: RedisKeyState; edits: RedisEdit[] }

/** 一张工单最多多少条命令，与后端 maxChangeBatch 一致。 */
export const MAX_COMMANDS = 20

/**
 * 参数引用：与后端 redisq.quoteArg 必须同构。
 *
 * 含空白、引号、反斜杠或为空串才加双引号；双引号内的 `"` `\` 换行 / 回车 / 制表
 * 用反斜杠转义（后端 SplitArgs 认的正是这几个）。
 */
export function quoteRedisArg(s: string): string {
  if (s === '') return '""'
  if (!/[ \t\r\n"'\\]/.test(s)) return s
  let out = '"'
  for (const ch of s) {
    switch (ch) {
      case '"':
        out += '\\"'
        break
      case '\\':
        out += '\\\\'
        break
      case '\n':
        out += '\\n'
        break
      case '\r':
        out += '\\r'
        break
      case '\t':
        out += '\\t'
        break
      default:
        out += ch
    }
  }
  return `${out}"`
}

/** TTL 毫秒 → 界面上的「秒」。向下取整：宁可早一点，也不要凭空延长过期时间。 */
export function ttlMsToSeconds(ttlMs: number): number {
  if (ttlMs <= 0) return 0 // -1 永不过期 / -2 不存在，都按 0 展示
  return Math.floor(ttlMs / 1000)
}

// 把同一命令的多个参数合并成一行：白名单里 HDEL / SADD / SREM / ZREM / DEL
// 都接受多参数，合并能避开 maxChangeBatch（20 条）的浪费。
function joinCmd(name: string, args: string[]): string {
  return [name, ...args.map(quoteRedisArg)].join(' ')
}

export function renderCommands(c: RedisChange): string[] {
  if (c.mode === 'create') return renderCreate(c)

  const key = c.key
  const out: string[] = []
  const hashDel: string[] = []
  const hashSet: string[] = []
  const setAdd: string[] = []
  const setRem: string[] = []
  const zAdd: string[] = []
  const zRem: string[] = []
  let setString: string | null = null
  let ttlSeconds: number | null = null
  let deleteKey = false

  for (const e of c.edits) {
    switch (e.kind) {
      case 'setString':
        setString = e.value
        break
      case 'hashField':
        if (e.value === null) hashDel.push(e.field)
        else hashSet.push(e.field, e.value)
        break
      case 'listSet':
        out.push(`LSET ${quoteRedisArg(key)} ${e.index} ${quoteRedisArg(e.value)}`)
        break
      case 'listAppend':
        out.push(`${e.side === 'L' ? 'LPUSH' : 'RPUSH'} ${quoteRedisArg(key)} ${quoteRedisArg(e.value)}`)
        break
      case 'listRemove':
        // count=1：只删第一个匹配项（已知取舍，界面会警告重复值的情况）
        out.push(`LREM ${quoteRedisArg(key)} 1 ${quoteRedisArg(e.value)}`)
        break
      case 'setMember':
        ;(e.add ? setAdd : setRem).push(e.member)
        break
      case 'zsetMember':
        if (e.score === null) zRem.push(e.member)
        else zAdd.push(e.score, e.member)
        break
      case 'ttl':
        ttlSeconds = e.seconds
        break
      case 'deleteKey':
        deleteKey = true
        break
    }
  }

  if (deleteKey) {
    // 删 key 与其他编辑并存时只发 DEL：后面的命令会把 key 重建出来，
    // 与用户「删掉这个 key」的意图相悖。真删就只发 DEL。
    return [`DEL ${quoteRedisArg(key)}`]
  }

  if (setString !== null) out.unshift(joinCmd('SET', [key, setString]))
  if (hashDel.length) out.push(joinCmd('HDEL', [key, ...hashDel]))
  if (hashSet.length) out.push(joinCmd('HSET', [key, ...hashSet]))
  if (setAdd.length) out.push(joinCmd('SADD', [key, ...setAdd]))
  if (setRem.length) out.push(joinCmd('SREM', [key, ...setRem]))
  if (zAdd.length) out.push(joinCmd('ZADD', [key, ...zAdd]))
  if (zRem.length) out.push(joinCmd('ZREM', [key, ...zRem]))

  // TTL 必须在 SET 之后：SET 不带 KEEPTTL 会清掉过期时间。
  if (ttlSeconds !== null) {
    out.push(ttlSeconds === 0 ? `PERSIST ${quoteRedisArg(key)}` : `EXPIRE ${quoteRedisArg(key)} ${ttlSeconds}`)
  } else if (setString !== null && c.original.ttlMs > 0) {
    // 用户只改了值、没动 TTL：补一条 EXPIRE 还原原 TTL，
    // 否则这个 key 会从「10 分钟后过期」变成「永不过期」。
    out.push(`EXPIRE ${quoteRedisArg(key)} ${ttlMsToSeconds(c.original.ttlMs)}`)
  }
  return out
}

function renderCreate(c: Extract<RedisChange, { mode: 'create' }>): string[] {
  const { key, type, initial, ttlSeconds } = c
  const out: string[] = []
  switch (type) {
    case 'string':
      out.push(joinCmd('SET', [key, String(initial ?? '')]))
      break
    case 'hash': {
      const pairs = (initial as [string, string][]).slice().sort((a, b) => (a[0] < b[0] ? -1 : 1))
      if (pairs.length) out.push(joinCmd('HSET', [key, ...pairs.flatMap(([f, v]) => [f, v])]))
      break
    }
    case 'list':
    case 'set': {
      const items = initial as string[]
      if (items.length) out.push(joinCmd(type === 'list' ? 'RPUSH' : 'SADD', [key, ...items]))
      break
    }
    case 'zset': {
      const pairs = (initial as [string, string][]).slice().sort((a, b) => (a[0] < b[0] ? -1 : 1))
      if (pairs.length) out.push(joinCmd('ZADD', [key, ...pairs.flatMap(([m, s]) => [s, m])]))
      break
    }
  }
  if (ttlSeconds > 0 && out.length) out.push(`EXPIRE ${quoteRedisArg(key)} ${ttlSeconds}`)
  return out
}

/** 是否超过一张工单能带的命令条数。 */
export function tooManyCommands(lines: string[]): boolean {
  return lines.length > MAX_COMMANDS
}
