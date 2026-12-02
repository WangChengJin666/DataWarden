import { describe, expect, it } from 'vitest'
import { quoteRedisArg, renderCommands, tooManyCommands } from './redisCommands'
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

  it('改 string 值但原有 TTL：必须补 EXPIRE，否则 TTL 被 SET 清掉', () => {
    const c = update('k', { type: 'string', ttlMs: 600000 }, [{ kind: 'setString', value: 'v2' }])
    expect(renderCommands(c)).toEqual(['SET k v2', 'EXPIRE k 600'])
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
