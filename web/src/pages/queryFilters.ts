// 查询页下拉框的筛选谓词。
//
// 单独抽出来是为了能被单测覆盖：antd AutoComplete 底层是 combobox 模式的
// rc-select，不显式给 filterOption 时默认**不做任何过滤**（候选永远全量渲染），
// 所以这些谓词必须是一等公民、且与调用点用同一份实现，不能各写一份。
//
// 与 changes/SubmitTab.tsx 的提交工单页同口径：
// - 库名 / 集合名：包含匹配，忽略大小写；
// - Redis db 号：前缀匹配；输入框内容是「默认值 / 已选中的 db」时不算搜索词。

/** 库名 / 集合名筛选：包含匹配、忽略大小写；空串（或全空格）时全量放行。 */
export function matchNameOption(input: string, optionValue: unknown): boolean {
  const q = input.trim()
  if (q === '') return true
  return String(optionValue ?? '').toLowerCase().includes(q.toLowerCase())
}

/**
 * Redis db 号筛选：前缀匹配；当输入内容等于当前已选中的 db 号（默认值 "0"）时
 * 不算搜索词、全量放行——否则默认 "0" 会把候选过滤得只剩 "0" 自己。
 *
 * 注意：QueryPage 的 db 下拉是受控的（value={redisDB}，输入会同步回 redisDB），
 * 所以过滤时 input 恒等于 currentDb，这个分支实际总是命中、打开下拉不做前缀过滤。
 * 保留它与改动前的内联逻辑等价；若将来改成非受控搜索框，这里才会真正生效。
 */
export function matchRedisDbOption(
  input: string,
  optionValue: unknown,
  currentDb: string,
): boolean {
  const q = input.trim()
  if (q === '' || q === currentDb.trim()) return true
  return String(optionValue ?? '').startsWith(q)
}

/**
 * PostgreSQL 选完库之后默认落在哪个 schema。
 *
 * 优先 public（绝大多数库的业务表都在那儿）；没有 public 时**只在唯一候选**
 * 时自动选中——自动猜一个错的 schema 比让用户自己选更糟（猜错的表现是
 * 「查到了表，但不是我想查的那批」，而界面上看不出来）。
 *
 * 空列表返回空串：调用方据此不发任何元数据请求。
 */
export function pickDefaultSchema(list: string[]): string {
  if (list.includes('public')) return 'public'
  return list.length === 1 ? list[0] : ''
}
