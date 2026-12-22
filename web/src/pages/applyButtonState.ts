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

export interface ApplyButtonProps {
  label: string
  disabled: boolean
  tooltip: string
  primary: boolean
}

/**
 * 状态 → 按钮外观。
 *
 * 也抽成纯函数：ApplyPage 里那段 JSX 分支写错（例如 open 忘了 disabled）
 * 不会有任何用例变红，而用户看到的是一个可点、点了却被 409 挡回的按钮。
 * 这里把「置灰」变成可断言的数据。
 */
export function applyButtonProps(state: ApplyButtonState): ApplyButtonProps {
  switch (state) {
    case 'open':
      return {
        label: '无需申请',
        disabled: true,
        tooltip: '该数据源已开启免申请查询，可直接查询，无需申请',
        primary: false,
      }
    case 'applied':
      return {
        label: '已申请',
        disabled: true,
        tooltip: '已持有授权或申请正在审批中，无需再次申请',
        primary: false,
      }
    default:
      return {
        label: '申请授权',
        disabled: false,
        tooltip: '',
        primary: true,
      }
  }
}
