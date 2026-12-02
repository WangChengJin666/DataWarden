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

import { MAX_STATEMENTS } from './shared'

export type RedisType = 'string' | 'hash' | 'list' | 'set' | 'zset'

/** 取值接口里编辑器真正用到的字段（不整体透传响应）。 */
export interface RedisKeyState {
  key: string
  type: RedisType
  value?: string
  fields?: Record<string, string>
  /** list / set 为元素；zset 为 `member:score`（按最后一个冒号切） */
  items?: string[]
  /**
   * >0 剩余毫秒、-1 永不过期、-2 key 不存在、**-3 没读到（PTTL 失败）**。
   * -3 时改值必须用 KEEPTTL：不知道有没有 TTL 就发裸 SET，会把真实过期时间清掉。
   */
  ttlMs: number
  /** 元素总数。**-1 表示未知**（计数失败），不能当 0 用 */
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

/**
 * 一张工单最多多少条命令。
 *
 * 直接用 shared 的 MAX_STATEMENTS，不再另写一个 20：
 * 两个常量各自硬编码同一个后端上限（maxChangeBatch），改一个漏一个时
 * 「预览说超限、按钮却可点」这类不一致很难查。
 */
export const MAX_COMMANDS = MAX_STATEMENTS

/**
 * 需要加引号的字符集。
 *
 * 三类字符必须加引号：
 *
 * 1. 后端的切分字符（空格 / 制表 / 回车 / 换行）与引号、反斜杠——不加引号会被拆成多个参数。
 * 2. **`#`**：后端 `stripInlineComment` 把「前面是空白的 `#`」当行注释截断。
 *    `SET k #x` 会被截成 `SET k`，然后 arity 校验报「参数不足」，用户提交一个合法值
 *    却被 400 拒绝。加引号后引号内的 `#` 不被当注释。
 * 3. **Go `strings.TrimSpace` 认作空白的全部字符**：`\u000b` `\u000c` `\u0085`
 *    `\u00a0` `\u1680` `\u2000-\u200a` `\u2028` `\u2029` `\u202f` `\u205f` `\u3000`。
 *    其中 `\u3000`（中文全角空格）在中文输入法下极常见。
 *
 * 第 3 类的原因：`ParseRedisScript` 先对整行 `TrimSpace`，Go 把这些都当空白；
 * 而 `SplitArgs` 只按 ` \t\r` 切分。结果是「首尾带这类字符的值」被静默裁掉——
 * 用户存进去的值和读回来的不一样，界面上还看不出来。加引号后 `SplitArgs`
 * 原样保留引号内的内容，值不再被裁。
 */
const NEEDS_QUOTE = /[ \t\r\n"'#\\\u000b\u000c\u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]/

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

/**
 * 按第一个元素排序的比较器，**必须满足严格弱序**（相等返回 0）。
 *
 * 写成 `a < b ? -1 : 1` 时相等元素恒返回 1，Array.prototype.sort 对不一致的比较器
 * 行为未定义——重复 field 时输出的顺序不确定，同一份输入两次可能给出不同命令。
 * 排序本身不影响正确性（HSET/ZADD 无序），但它承担「输出可复现」的职责。
 */
function cmpByKey(a: [string, string], b: [string, string]): number {
  if (a[0] < b[0]) return -1
  if (a[0] > b[0]) return 1
  return 0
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

  if (setString !== null) {
    // 值改了但用户没动 TTL 时用 KEEPTTL 保住原过期时间。要加的情况：
    //   - 原 TTL > 0：确实有 TTL 要保；
    //   - 原 TTL 未知（-3，PTTL 读失败）：**更要加**——不知道有没有 TTL 时，
    //     `SET k v` 会无条件清掉过期时间，而 KEEPTTL 在「本来没有 TTL」时是 no-op，
    //     在「有 TTL」时保住它。未知时加 KEEPTTL 是唯一安全的选择。
    // 刻意不加的只有两种：
    //   - 原 key 明确永不过期（-1）：没 TTL 可保，加了只是噪音；
    //   - 用户改了 TTL：后面那条 EXPIRE / PERSIST 才是唯一权威。
    const keep = ttlSeconds === null && (c.original.ttlMs > 0 || c.original.ttlMs === -3)
    out.unshift(keep ? joinCmd('SET', [key, setString, 'KEEPTTL']) : joinCmd('SET', [key, setString]))
  }
  if (hashDel.length) out.push(joinCmd('HDEL', [key, ...hashDel]))
  if (hashSet.length) out.push(joinCmd('HSET', [key, ...hashSet]))
  if (setAdd.length) out.push(joinCmd('SADD', [key, ...setAdd]))
  if (setRem.length) out.push(joinCmd('SREM', [key, ...setRem]))
  if (zAdd.length) out.push(joinCmd('ZADD', [key, ...zAdd]))
  if (zRem.length) out.push(joinCmd('ZREM', [key, ...zRem]))

  // TTL 的处理分两种，不要用「SET 之后补 EXPIRE」还原原 TTL：
  //
  //   1) 用户改了值、没动 TTL → `SET k v KEEPTTL`。一条命令保住原过期时间，
  //      **没有毫秒→秒的精度损失**。
  //   2) 用户改了 TTL（或只改 TTL）→ 发 `EXPIRE` / `PERSIST`。
  //
  // 为什么不能「SET 不带 KEEPTTL，再补 EXPIRE 原值」：原 TTL 是毫秒（PTTL），
  // 换算成秒要向下取整。原 TTL 剩 400 毫秒时取整成 0，`EXPIRE k 0` 在 Redis 里
  // **等价于 DEL** —— 用户只想改个值，key 没了。剩 900 毫秒时取整成 0 也一样。
  // 这条路径上任何取整都是错的，KEEPTTL 让它根本不需要取整。
  if (ttlSeconds !== null) {
    out.push(ttlSeconds === 0 ? `PERSIST ${quoteRedisArg(key)}` : `EXPIRE ${quoteRedisArg(key)} ${ttlSeconds}`)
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
      const pairs = (initial as [string, string][]).slice().sort(cmpByKey)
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
      const pairs = (initial as [string, string][]).slice().sort(cmpByKey)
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
export interface ListOpsResult {
  edits: RedisEdit[]
  /**
   * 非空表示「用户想做但没发命令」的原因。
   *
   * 为什么要有这个字段：重复值 / 截断时我们会跳过删除，但界面上那一行确实消失了。
   * 静默跳过会造成「界面说删了、命令里没有」的不一致——用户在「将提交的命令」卡片里
   * 看到少了一条，却不知道是为什么。把原因显式传出去，由编辑器渲染成提示。
   */
  warning?: string
}

export function renderListOps(original: string[], current: string[], truncated: boolean): ListOpsResult {
  const edits: RedisEdit[] = []
  // 有重复值时 LREM 无法定位到用户点的那一个，删除一律跳过并告知
  const duplicated = new Set(original.filter((v, i) => original.indexOf(v) !== i)).size > 0

  if (truncated) {
    // 只认追加与删除：按值删，不按下标
    for (const v of current.slice(original.length)) {
      if (v.trim()) edits.push({ kind: 'listAppend', value: v, side: 'R' })
    }
    const visible = current.slice(0, original.length)
    let dropped = false
    if (!duplicated) {
      for (const v of original) {
        if (v !== '' && !visible.includes(v)) edits.push({ kind: 'listRemove', value: v })
      }
    } else {
      dropped = original.some((v) => v !== '' && !visible.includes(v))
    }
    if (dropped) {
      return {
        edits,
        warning: '列表里有重复元素，删除无法精确定位到第几个，这条改动不会下发。请去重后再试，或切到「高级：直接写命令」。',
      }
    }
    return { edits }
  }

  if (original.length === current.length) {
    // 长度不变：逐位比较，改了哪几行就 LSET 哪几行。
    // 这一步与重复值无关：LSET 按下标，不需要按值定位。
    current.forEach((v, i) => {
      if (v !== original[i]) edits.push({ kind: 'listSet', index: i, value: v })
    })
    return { edits }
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
  //
  // 重复值必须跳过：LREM 是按**值**删的，`LREM k 1 v` 删的永远是第一个 v，
  // 而用户点的是界面上第 N 个。['a','b','a','c'] 里删下标 2 的 a，期望
  // ['a','b','c']，实际会得到 ['b','a','c'] —— 静默删错位置。
  // 这种情况不发命令，让调用方（编辑器）拦下并提示改用命令模式。
  let dropped = false
  for (let i = removed.length - 1; i >= 0; i--) {
    if (removed[i] === '') continue
    if (duplicated) {
      dropped = true
      continue
    }
    edits.push({ kind: 'listRemove', value: removed[i] })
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
  if (dropped) {
    return {
      edits,
      warning: '列表里有重复元素，删除无法精确定位到第几个，这条改动不会下发。请去重后再试，或切到「高级：直接写命令」。',
    }
  }
  return { edits }
}
