import { describe, expect, it } from 'vitest'
import { quoteRedisArg, renderCommands, renderListOps, tooManyCommands } from './redisCommands'
import type { RedisChange, RedisEdit, RedisKeyState, RedisType } from './redisCommands'

const QUOTE = quoteRedisArg

/** 造一个「已存在的 key」，只覆盖用例关心的字段。 */
function update(key: string, patch: Partial<RedisKeyState> & { type: RedisType }, edits: RedisEdit[]): RedisChange {
  return {
    mode: 'update',
    key,
    original: { key, ttlMs: -1, elementCount: 0, ...patch },
    edits,
  }
}

describe('quoteRedisArg', () => {
  it('简单参数不加引号', () => {
    expect(QUOTE('abc')).toBe('abc')
    expect(QUOTE('user:1:name')).toBe('user:1:name')
  })

  it('空串加引号', () => {
    expect(QUOTE('')).toBe('""')
  })

  it('含空白 / 引号 / 反斜杠时用双引号并转义', () => {
    expect(QUOTE('a b')).toBe('"a b"')
    expect(QUOTE('say "hi"')).toBe('"say \\"hi\\""')
    expect(QUOTE('a\\b')).toBe('"a\\\\b"')
    expect(QUOTE('l1\nl2')).toBe('"l1\\nl2"')
    expect(QUOTE('t\ttab')).toBe('"t\\ttab"')
  })

  it('中文不加引号（按字符判断，不考虑 locale）', () => {
    expect(QUOTE('张三')).toBe('张三')
  })

  it('# 必须加引号：否则后端把它当行注释，值被截断后报参数不足', () => {
    // SET k #x 会被 stripInlineComment 截成 "SET k"，然后 arity 校验失败
    expect(QUOTE('#x')).toBe('"#x"')
    expect(QUOTE('a#b')).toBe('"a#b"')
  })

  it('全角空格等 Go TrimSpace 认的空白也要加引号', () => {
    // \u3000 在中文输入法下极常见，后端 TrimSpace 会裁掉
    expect(QUOTE('x\u3000')).toBe('"x\u3000"')
    expect(QUOTE('\u3000x')).toBe('"\u3000x"')
    expect(QUOTE('a\u2003b')).toBe('"a\u2003b"')
  })

  it('Unicode 空白也加引号：否则后端 TrimSpace 会把值裁掉', () => {
    // Go 的 strings.TrimSpace 把 \u00a0 / \u2028 等当空白，而 SplitArgs 不切它们。
    // 不加引号的话首尾这类字符会被静默裁掉，值存进去和读回来不一致。
    expect(QUOTE('a\u00a0')).toBe('"a\u00a0"')
    expect(QUOTE('\u2028b')).toBe('"\u2028b"')
    expect(QUOTE('x\u0085y')).toBe('"x\u0085y"')
    expect(QUOTE('v\u000b')).toBe('"v\u000b"')
  })
})

describe('renderCommands 新建', () => {
  it('新建 string 带 TTL', () => {
    const c: RedisChange = { mode: 'create', key: 'k', type: 'string', initial: 'v', ttlSeconds: 60 }
    expect(renderCommands(c)).toEqual(['SET k v', 'EXPIRE k 60'])
  })

  it('新建 hash 按 field 排序', () => {
    const c: RedisChange = {
      mode: 'create',
      key: 'k',
      type: 'hash',
      initial: [['b', '2'], ['a', '1']],
      ttlSeconds: 0,
    }
    expect(renderCommands(c)).toEqual(['HSET k a 1 b 2'])
  })

  it('新建 list 用 RPUSH，保持顺序', () => {
    const c: RedisChange = { mode: 'create', key: 'k', type: 'list', initial: ['x', 'y'], ttlSeconds: 0 }
    expect(renderCommands(c)).toEqual(['RPUSH k x y'])
  })

  it('新建 zset 按 member 排序、score 在前', () => {
    const c: RedisChange = {
      mode: 'create',
      key: 'k',
      type: 'zset',
      initial: [['b', '2'], ['a', '1']],
      ttlSeconds: 0,
    }
    expect(renderCommands(c)).toEqual(['ZADD k 1 a 2 b'])
  })
})

describe('renderCommands 改已存在的 key', () => {
  it('只改 string 值、原无 TTL：只发 SET', () => {
    const c = update('k', { type: 'string', ttlMs: -1 }, [{ kind: 'setString', value: 'v2' }])
    expect(renderCommands(c)).toEqual(['SET k v2'])
  })

  it('改 string 值但原有 TTL：用 KEEPTTL，不补 EXPIRE', () => {
    // 不用「SET + EXPIRE 原值」还原 TTL：原 TTL 是毫秒，换算成秒要向下取整，
    // 剩 400ms 时取整成 0，而 EXPIRE k 0 在 Redis 里等价于 DEL —— 改个值把 key 删了。
    // KEEPTTL 让这条路径根本不需要取整。
    const c = update('k', { type: 'string', ttlMs: 600000 }, [{ kind: 'setString', value: 'v2' }])
    expect(renderCommands(c)).toEqual(['SET k v2 KEEPTTL'])
  })

  it('原 TTL 未知（-3，PTTL 失败）时改值：也加 KEEPTTL，否则会清掉真实 TTL', () => {
    // 不知道有没有 TTL 时，SET 不带 KEEPTTL 会无条件清掉过期时间；
    // KEEPTTL 在「本来没有 TTL」时是 no-op，所以未知时它是唯一安全选择。
    const c = update('k', { type: 'string', ttlMs: -3 }, [{ kind: 'setString', value: 'v2' }])
    expect(renderCommands(c)).toEqual(['SET k v2 KEEPTTL'])
  })

  it('原 TTL 明确为 -1（永不过期）时改值：不加 KEEPTTL（没 TTL 可保）', () => {
    const c = update('k', { type: 'string', ttlMs: -1 }, [{ kind: 'setString', value: 'v2' }])
    expect(renderCommands(c)).toEqual(['SET k v2'])
  })

  it('原 TTL 不足 1 秒时改值：仍然 KEEPTTL，绝不发 EXPIRE 0', () => {
    const c = update('k', { type: 'string', ttlMs: 400 }, [{ kind: 'setString', value: 'v2' }])
    const lines = renderCommands(c)
    expect(lines).toEqual(['SET k v2 KEEPTTL'])
    // 显式的护栏：任何时刻都不许出现 EXPIRE 0（等价 DEL）
    expect(lines.some((l) => /^EXPIRE .* 0$/.test(l))).toBe(false)
  })

  it('改值同时改 TTL：SET 不带 KEEPTTL，EXPIRE 是唯一权威', () => {
    const c = update('k', { type: 'string', ttlMs: 600000 }, [
      { kind: 'setString', value: 'v2' },
      { kind: 'ttl', seconds: 120 },
    ])
    expect(renderCommands(c)).toEqual(['SET k v2', 'EXPIRE k 120'])
  })

  it('只把 TTL 改成 0（永不过期）：发 PERSIST', () => {
    const c = update('k', { type: 'string', ttlMs: 600000 }, [{ kind: 'ttl', seconds: 0 }])
    expect(renderCommands(c)).toEqual(['PERSIST k'])
  })

  it('只改 TTL：发 EXPIRE', () => {
    const c = update('k', { type: 'string', ttlMs: -1 }, [{ kind: 'ttl', seconds: 120 }])
    expect(renderCommands(c)).toEqual(['EXPIRE k 120'])
  })

  it('批量删 hash field 合并成一行 HDEL', () => {
    const c = update('k', { type: 'hash' }, [
      { kind: 'hashField', field: 'a', value: null },
      { kind: 'hashField', field: 'b', value: null },
      { kind: 'hashField', field: 'c', value: '3' },
    ])
    expect(renderCommands(c)).toEqual(['HDEL k a b', 'HSET k c 3'])
  })

  it('删 list 元素用 LREM 1', () => {
    const c = update('k', { type: 'list' }, [{ kind: 'listRemove', value: 'x' }])
    expect(renderCommands(c)).toEqual(['LREM k 1 x'])
  })

  it('改 list 指定位置用 LSET', () => {
    const c = update('k', { type: 'list' }, [{ kind: 'listSet', index: 2, value: 'z' }])
    expect(renderCommands(c)).toEqual(['LSET k 2 z'])
  })

  it('set 成员增删合并', () => {
    const c = update('k', { type: 'set' }, [
      { kind: 'setMember', member: 'a', add: true },
      { kind: 'setMember', member: 'b', add: true },
      { kind: 'setMember', member: 'c', add: false },
    ])
    expect(renderCommands(c)).toEqual(['SADD k a b', 'SREM k c'])
  })

  it('改 zset score 时 score 用原串，不经过 Number', () => {
    const c = update('k', { type: 'zset' }, [{ kind: 'zsetMember', member: 'm', score: '1e3' }])
    expect(renderCommands(c)).toEqual(['ZADD k 1e3 m'])
  })

  it('删整个 key 只发 DEL', () => {
    const c = update('k', { type: 'string' }, [{ kind: 'deleteKey' }])
    expect(renderCommands(c)).toEqual(['DEL k'])
  })

  it('没有任何编辑时返回空数组', () => {
    const c = update('k', { type: 'string' }, [])
    expect(renderCommands(c)).toEqual([])
  })

  it('值里带空格时整体加引号', () => {
    const c = update('k', { type: 'string' }, [{ kind: 'setString', value: 'a b' }])
    expect(renderCommands(c)).toEqual(['SET k "a b"'])
  })
})

describe('tooManyCommands', () => {
  it('超过 20 条判为超限', () => {
    expect(tooManyCommands(Array.from({ length: 21 }, (_, i) => `SET k${i} v`))).toBe(true)
    expect(tooManyCommands(['SET k v'])).toBe(false)
  })
})

describe('renderListOps', () => {
  it('长度不变：按下标 LSET', () => {
    expect(renderListOps(['a', 'b', 'c'], ['a', 'x', 'c'], false).edits).toEqual([
      { kind: 'listSet', index: 1, value: 'x' },
    ])
  })

  it('删中间一个：只发一条 LREM', () => {
    expect(renderListOps(['a', 'b', 'c'], ['a', 'c'], false).edits).toEqual([
      { kind: 'listRemove', value: 'b' },
    ])
  })

  it('删尾部一个：只发一条 LREM', () => {
    expect(renderListOps(['a', 'b', 'c'], ['a', 'b'], false).edits).toEqual([
      { kind: 'listRemove', value: 'c' },
    ])
  })

  it('尾部追加：RPUSH', () => {
    expect(renderListOps(['a', 'b'], ['a', 'b', 'c'], false).edits).toEqual([
      { kind: 'listAppend', value: 'c', side: 'R' },
    ])
  })

  it('删中间 + 改值（长度变化）：先删后追加，不按下标改', () => {
    // ['a','b','c'] → ['a','X']：公共前缀只有 a，中段 replaced 的是 b、c
    // 长度变了就一律「删 + 追加」，避免 LSET 下标漂移改错元素
    expect(renderListOps(['a', 'b', 'c'], ['a', 'X'], false).edits).toEqual([
      { kind: 'listRemove', value: 'c' },
      { kind: 'listRemove', value: 'b' },
      { kind: 'listAppend', value: 'X', side: 'R' },
    ])
  })

  it('删两个：从尾部往前删（顺序稳定，便于断言）', () => {
    expect(renderListOps(['a', 'b', 'c'], ['a'], false).edits).toEqual([
      { kind: 'listRemove', value: 'c' },
      { kind: 'listRemove', value: 'b' },
    ])
  })

  it('删掉空占位行：不发命令', () => {
    expect(renderListOps(['a', 'b'], ['a', 'b'], false).edits).toEqual([])
  })

  it('截断时不按下标改，只认追加', () => {
    const orig = Array.from({ length: 1000 }, (_, i) => `e${i}`)
    const cur = [...orig, 'new']
    expect(renderListOps(orig, cur, true).edits).toEqual([{ kind: 'listAppend', value: 'new', side: 'R' }])
  })

  it('截断且删除可见元素：按值 LREM', () => {
    const orig = ['a', 'b', 'c']
    expect(renderListOps(orig, ['a', 'c'], true).edits).toEqual([{ kind: 'listRemove', value: 'b' }])
  })

  it('没有任何改动：返回空数组', () => {
    expect(renderListOps(['a', 'b'], ['a', 'b'], false).edits).toEqual([])
  })

  it('有重复元素时不发 LREM：按值删会删错位置', () => {
    // ['a','b','a','c'] 删下标 2 的 a → 期望 ['a','b','c']，
    // 但 LREM k 1 a 删的是下标 0 的 a，实际得到 ['b','a','c']。
    // 宁可不发命令（编辑器会拦下并提示），也不要静默删错。
    expect(renderListOps(['a', 'b', 'a', 'c'], ['a', 'b', 'c'], false).edits).toEqual([])
  })

  it('有重复元素时被丢弃的删除必须带 warning（不能静默）', () => {
    const r = renderListOps(['a', 'b', 'a', 'c'], ['a', 'b', 'c'], false)
    expect(r.edits).toEqual([])
    expect(r.warning).toBeTruthy()
    expect(r.warning).toContain('重复')
  })

  it('截断时被丢弃的删除也带 warning', () => {
    const r = renderListOps(['a', 'b', 'a'], ['a', 'a'], true)
    expect(r.warning).toBeTruthy()
  })

  it('没有丢弃删除时不带 warning', () => {
    const r = renderListOps(['a', 'b', 'c'], ['a', 'c'], false)
    expect(r.warning).toBeUndefined()
  })

  it('有重复元素但只是改值：LSET 仍可用（按下标，不涉及删除）', () => {
    expect(renderListOps(['a', 'a'], ['a', 'X'], false).edits).toEqual([{ kind: 'listSet', index: 1, value: 'X' }])
  })
})

describe('renderCommands 与 renderListOps 联动', () => {
  it('长度不变：逐位 LSET，结果与目标列表一致', () => {
    // [a,b,c,d] → [a,c,d,x] 长度相同，逐位 LSET 得到的就是目标列表。
    // 语义上是「改值」而不是「删 b 加 x」，但结果正确、命令条数固定、不会越界。
    const ops = renderListOps(['a', 'b', 'c', 'd'], ['a', 'c', 'd', 'x'], false)
    const lines = renderCommands(update('k', { type: 'list' }, ops.edits))
    expect(lines).toEqual(['LSET k 1 c', 'LSET k 2 d', 'LSET k 3 x'])
  })

  it('长度变短：只发 LREM，删除在 LSET 之前', () => {
    const ops = renderListOps(['a', 'b', 'c', 'd'], ['a', 'd'], false)
    const lines = renderCommands(update('k', { type: 'list' }, ops.edits))
    // 中间 b、c 被删；a、d 是公共前后缀，不产生 LSET
    expect(lines).toEqual(['LREM k 1 c', 'LREM k 1 b'])
    expect(lines.some((l) => l.startsWith('LSET'))).toBe(false)
  })

  it('长度变长：只发 RPUSH', () => {
    const ops = renderListOps(['a', 'b'], ['a', 'b', 'c', 'd'], false)
    const lines = renderCommands(update('k', { type: 'list' }, ops.edits))
    expect(lines).toEqual(['RPUSH k c', 'RPUSH k d'])
  })
})
