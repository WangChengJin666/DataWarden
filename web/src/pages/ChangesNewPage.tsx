import { Card } from 'antd'
import { useLocation, useNavigate } from 'react-router-dom'
import SubmitTab from './changes/SubmitTab'

/**
 * 提交工单页（/changes/new）。
 *
 * 提交成功后提示去哪里看：原先是同一个页面的 tab，用户提交完顺手切过去；
 * 拆成独立页面后这里要明确给一个「去看我的工单」的入口，否则用户不知道工单在哪。
 *
 * 支持从查询页带着目标跳进来：路由 state 里有 { datasourceId, database, key } 时
 * 自动选中数据源、填好 db，并由 RedisValueEditor 自动取值。
 * 用 state 而不是 query string：Redis key 里可能有 ? & #，编码一次错一次。
 */
export default function NewChangePage() {
  const nav = useNavigate()
  const location = useLocation()
  const initial =
    (location.state as { datasourceId?: number; database?: string; key?: string } | null) ?? undefined

  return (
    <Card title="提交工单">
      <SubmitTab initial={initial} onSubmitted={() => nav('/changes/mine')} />
    </Card>
  )
}
