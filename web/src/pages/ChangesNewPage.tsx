import { Card } from 'antd'
import { useNavigate } from 'react-router-dom'
import SubmitTab from './changes/SubmitTab'

/**
 * 提交工单页（/changes/new）：一个编辑器 + 提交按钮。
 *
 * 提交成功后提示去哪里看：原先是同一个页面的 tab，用户提交完顺手切过去；
 * 拆成独立页面后这里要明确给一个「去看我的工单」的入口，否则用户不知道工单在哪。
 */
export default function NewChangePage() {
  const nav = useNavigate()
  return (
    <Card title="提交工单">
      <SubmitTab onSubmitted={() => nav('/changes/mine')} />
    </Card>
  )
}
