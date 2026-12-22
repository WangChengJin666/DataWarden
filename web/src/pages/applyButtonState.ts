/**
 * 申请页操作列的按钮状态。
 *
 * 抽成纯函数是为了能直接测：按钮是否置灰是「用户能不能提交」的展示层口径，
 * 与后端 `POST /grant/requests` 的两道闸门必须一一对应——
 *   - open    → 后端 409（数据源开了免申请查询），前端置灰
 *   - applied → 后端 409（已有待审申请或生效授权），前端置灰
 *   - apply   → 可提交
 *
 * open 必须判在 applied 之前：免申请数据源没有 grant_record，applied 恒为 false，
 * 只判 applied 会让按钮一直可点，点进去提交才被 409 挡回。
 */
export type ApplyButtonState = 'open' | 'applied' | 'apply'

export function applyButtonState(r: { open_query?: boolean; applied: boolean }): ApplyButtonState {
  if (r.open_query === true) return 'open'
  if (r.applied) return 'applied'
  return 'apply'
}
