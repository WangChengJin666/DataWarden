import { describe, expect, it } from 'vitest'
import { splitMongoCommands } from './mongo'

describe('splitMongoCommands', () => {
  it('单条命令原样返回', () => {
    expect(splitMongoCommands(`db.orders.insertOne({"_id": 1})`)).toEqual([`db.orders.insertOne({"_id": 1})`])
  })

  it('两行 insertOne 拆成两条（用户报的形态）', () => {
    const script = `db.orders.insertOne({"_id": NumberLong("9007199254740993"), "order_no": "SO-big"})
db.orders.insertOne({"_id": {"tenant": 1, "no": 2}, "order_no": "SO-comp"})`
    const got = splitMongoCommands(script)
    expect(got).toHaveLength(2)
    expect(got[0]).toContain('SO-big')
    expect(got[1]).toContain('SO-comp')
    // 每条都能独立解析成一条完整命令（以 insertOne( 开头、以 ) 结尾）
    for (const cmd of got) {
      expect(cmd.startsWith('db.orders.insertOne(')).toBe(true)
      expect(cmd.endsWith(')')).toBe(true)
    }
  })

  it('分号也能分隔', () => {
    expect(splitMongoCommands(`db.a.deleteOne({"_id": 1});db.a.deleteOne({"_id": 2})`)).toEqual([
      `db.a.deleteOne({"_id": 1})`,
      `db.a.deleteOne({"_id": 2})`,
    ])
  })

  it('字符串里的分号与换行不是分隔符', () => {
    const cmd = `db.a.insertOne({"_id": 1, "note": "a;b\\nc"})`
    expect(splitMongoCommands(cmd)).toEqual([cmd])
  })

  it('跨行书写的文档算同一条', () => {
    const script = `db.a.updateOne({"_id": 1},
  {"$set": {"v": 2}})`
    const got = splitMongoCommands(script)
    expect(got).toHaveLength(1)
    expect(got[0]).toContain('$set')
  })

  it('丢弃行注释与块注释', () => {
    expect(splitMongoCommands('// 回滚\ndb.a.deleteOne({"_id": 1})\n')).toEqual([`db.a.deleteOne({"_id": 1})`])
    expect(splitMongoCommands('/* x;y */ db.a.deleteOne({"_id": 1})')).toEqual([`db.a.deleteOne({"_id": 1})`])
  })

  it('空内容返回空数组', () => {
    expect(splitMongoCommands('')).toEqual([])
    expect(splitMongoCommands('  \n ; \n')).toEqual([])
  })

  it('insertMany 的文档数组不被拆开', () => {
    const script = `db.orders.insertMany([{"_id": 1, "a": "x"}, {"_id": 2, "a": "y"}])`
    expect(splitMongoCommands(script)).toEqual([script])
  })

  // createIndex 的两个参数里都有逗号和花括号：拆分规则靠「括号内不切」把它保住。
  // 一旦有人把 depth 判断简化掉，这里会先红——而不是等用户提交后被后端判成两条命令。
  it('createIndex 的键定义与选项参数不被逗号拆开', () => {
    const cmd = `db.users.createIndex({"a": 1}, {"name": "idx_a"})`
    expect(splitMongoCommands(cmd)).toEqual([cmd])
  })

  it('createIndex 键与选项同层的单个参数也能原样返回', () => {
    const cmd = `db.users.createIndex({"a": 1, "name": "idx_a"})`
    expect(splitMongoCommands(cmd)).toEqual([cmd])
  })

  it('createIndex 的 partialFilterExpression 里的嵌套文档不被拆开', () => {
    const cmd = `db.users.createIndex({"a": 1}, {"name": "idx_a", "partialFilterExpression": {"x": {"$gt": 1}}})`
    expect(splitMongoCommands(cmd)).toEqual([cmd])
  })

  it('两条 createIndex 按换行 / 分号拆成两条', () => {
    const a = `db.users.createIndex({"a": 1}, {"name": "idx_a"})`
    const b = `db.users.createIndex({"b": 1}, {"name": "idx_b"})`
    expect(splitMongoCommands(`${a}\n${b}`)).toEqual([a, b])
    expect(splitMongoCommands(`${a};${b}`)).toEqual([a, b])
  })
})
