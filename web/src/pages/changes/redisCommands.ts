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
 * 需要加引号的字符集。
 *
 * 除了后端的切分字符（空格 / 制表 / 回车 / 换行）与引号、反斜杠，还包含 JS 与 Go
 * 都不一致的「Unicode 空白」：`\u000b` `\u000c` `\u0085` `\u00a0` `\u2028` `\u2029`。
 *
 * 为什么要包含它们：后端 `ParseRedisScript` 用 `strings.TrimSpace` 去行首尾空白，
 * Go 的 TrimSpace 会把这些按 Unicode 空白处理；而 `SplitArgs` 只按 ` \t\r` 切分。
 * 结果是「首尾带这类字符的值」被静默 Trim 掉——用户存进去的值和读回来的不一样，
 * 而这种偏差在界面上看不出来。加引号后 `SplitArgs` 会原样保留引号内的内容，
 * 值不再被裁。
 */
const NEEDS_QUOTE = /[ \t\r\n"'\\\u000b\u000c\u0085\u00a0\u2028\u2029]/

/**
 * 参数引用：与后端 redisq.quoteArg 必须同构。
 *
 * 含空白、引号、反斜杠或为空串才加双引号；双引号内的 `"` `\` 换行 / 回车 / 制表
 * 用反斜杠转义（后端 SplitArgs 认的正是这几个）。
 */
export function quoteRedisArg(s: string): string {
  if (s === '') return '""'
  if (!NEEDS_QUOTE.test(s)) return s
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

/**
 * list 的「原始列表 → 当前列表」→ 命令。
 *
 * 为什么单独抽成纯函数：LSET 的下标指的是**命令执行完之后**的位置，而 LREM 会让
 * 后面的元素前移。若按「用户操作顺序」累积带下标的命令，多步编辑后下标必然偏移。
 * 所以每次都从原始列表重算一次净变更，并把顺序固定成「先删 → 再改 → 后追加」：
 *   - 删除从尾部往前，删尾部不影响前面元素的下标；
 *   - LSET 放在删除之后，此时列表长度已与最终一致，下标就是最终下标；
 *   - RPUSH 最后做，不影响任何已有下标。
 *
 * truncated 为真（原始列表超过 1000 项被截断）时，尾部还有看不见的元素：
 * 这时不允许按下标改值（会改到看不见的元素），只允许删除看得见的元素与追加。
 */
export function renderListOps(original: string[], current: string[], truncated: boolean): RedisEdit[] {
  const edits: RedisEdit[] = []

  if (truncated) {
    // 只认追加与删除：按值删，不按下标
    for (const v of current.slice(original.length)) {
      if (v.trim()) edits.push({ kind: 'listAppend', value: v, side: 'R' })
    }
    const visible = current.slice(0, original.length)
    for (const v of original) {
      if (v !== '' && !visible.includes(v)) edits.push({ kind: 'listRemove', value: v })
    }
    return edits
  }

  if (original.length === current.length) {
    // 长度不变：逐位比较，改了哪几行就 LSET 哪几行
    current.forEach((v, i) => {
      if (v !== original[i]) edits.push({ kind: 'listSet', index: i, value: v })
    })
    return edits
  }

  // 长度变了：对齐公共前缀 / 后缀，中间那段就是「删掉的 + 新增的」。
  //
  // tail 的上界必须同时减去 head 之后剩下的长度，否则前后缀会重叠：
  // ['a','b','c','d'] → ['a','c','d','x'] 里 head=1（a 对齐），若不设这个上界，
  // tail 会把 d 也算成公共后缀，中间那段看成「b替换成c」，于是发出 LSET k 1 c
  // ——那会把 c 写到下标 1（b 的位置），而用户其实删了 b、在尾部加了 x。
  let head = 0
  while (head < original.length && head < current.length && original[head] === current[head]) head++
  let tail = 0
  while (
    tail < original.length - head &&
    tail < current.length - head &&
    original[original.length - 1 - tail] === current[current.length - 1 - tail]
  ) {
    tail++
  }
  const removed = original.slice(head, original.length - tail)
  const added = current.slice(head, current.length - tail)

  // 先删（尾部往前，不扰动前面的下标）
  for (let i = removed.length - 1; i >= 0; i--) {
    if (removed[i] !== '') edits.push({ kind: 'listRemove', value: removed[i] })
  }
  // 中段的新值一律追加。
  //
  // 为什么不去猜「这一项应该是 LSET 到哪个下标」：长度变化时中段是「删了 N 个又加了 M 个」，
  // 谁替换谁没有唯一解，猜错就是静默改错元素——而 LSET 越界还会让整条命令报错、
  // 前面的 LREM 已经生效，得靠回滚收拾。追加是幂等的、不会改错，代价只是
  // 语义上从「原地替换」变成「删掉旧的、末尾补新的」，对 list 这种有序容器是可接受的。
  //
  // 想原地改值就别增删行（长度不变的分支走 LSET，精确到下标）。
  for (const v of added) {
    if (v.trim()) edits.push({ kind: 'listAppend', value: v, side: 'R' })
  }
  return edits
}
