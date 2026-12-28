import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Alert, Button, Collapse, Form, Input, Modal, Select, Table, Typography } from 'antd'
import dayjs from 'dayjs'
import { listMyDatasources } from '@/api/client'
import type { ChangeTicketItem, DatasourceBrief } from '@/api/types'
import { affectedSum, executedCount } from './useTickets'
import type { TicketOps } from './useTickets'
import {
  canPromote,
  hasTrouble,
  issueAlerts,
  itemColumns,
  localIssues,
  rollbackText,
  rollbackTitle,
  scheduledHint,
  SqlBlock,
} from './shared'

const { Text } = Typography

/**
 * 工单详情弹窗：上半是工单本身，下半是「执行明细」。
 * 我的工单与工单审批两个页面共用——统计口径（成功条数、影响行数）从这里统一取。
 */
export function ChangeDetailModal({ ops }: { ops: TicketOps }) {
  const { detail: ticket, busy } = ops

  const openSkip = (it: ChangeTicketItem) => {
    if (!ticket) return
    ops.setSkipTarget({ ticket, item: it })
    ops.setSkipNote('')
    ops.setSkipError('')
  }

  return (
    <Modal
      title={`工单 #${ticket?.id ?? ''}`}
      open={!!ticket}
      footer={null}
      width={1000}
      onCancel={() => ops.setDetail(null)}
    >
      {ticket && (
        <>
          <Text type="secondary">
            {ticket.username} · {ticket.datasource_name} / <Text code>{ticket.database}</Text> ·{' '}
            {dayjs(ticket.created_at).format('YYYY-MM-DD HH:mm')}
          </Text>
          <p style={{ margin: '8px 0', whiteSpace: 'pre-wrap' }}>
            <Text type="secondary">变更说明：</Text>
            {ticket.description}
          </p>
          <SqlBlock
            title="变更语句（整段原文）"
            value={ticket.sql_text}
            datasourceType={ticket.datasource_type}
          />
          {/* 定时单的计划时间必须在详情里能看到：列表标签只给状态，
              「什么时候动生产库」要看这里。已触发但还没开跑时单独说明，
              免得 DBA 以为还没到点又去点「执行」。
              已触发还要再分两档：fired_at 非空既可能是「认领成功、正要跑」，
              也可能是 MarkScheduleMissed 写的「确认漏跑」。一律说「正在执行」
              会把漏跑单说成在跑，DBA 就坐着等一个永远不会来的结果。
              认领那一档也不说「正在执行」：认领与开跑之间进程可能崩掉，
              这张单会停在原处等 ReleaseStaleClaims 回收。「已接管」既如实，
              又与后端的 deferredScheduledFired 同一口径。 */}
          {ticket.scheduled_at ? (
            <p style={{ margin: '8px 0' }}>
              <Text type="secondary">执行时间：</Text>
              定时 {dayjs(ticket.scheduled_at).format('YYYY-MM-DD HH:mm')}
              {scheduledHint(ticket)}
            </p>
          ) : null}
          {ticket.review_comment ? <p>审批意见：{ticket.review_comment}</p> : null}

          {ops.isDBA && ticket.status === 'executing' ? (
            <Alert
              style={{ marginTop: 8 }}
              type="warning"
              showIcon
              message="停在「执行中」：审批、继续执行、回滚、撤销都会被拒绝。"
              description="在下方「执行明细」里找到停在「执行中」的那一条。如果确认没有人在执行它（语句跑完了、结果没记上），对它点「重置为待执行」，再决定是否继续执行。"
            />
          ) : null}
          {ticket.status === 'partial_failed' ? (
            <Alert
              style={{ marginTop: 8 }}
              type="warning"
              showIcon
              message="部分语句没有成功"
              description="前面的语句已经生效。修正后可在列表里点「继续执行」（从失败的那一条重跑，已成功的不会重跑），或者整单回滚。"
            />
          ) : null}
          {ticket.items.some((i) => i.executed_at) && ticket.status !== 'rolled_back' ? (
            <Alert
              style={{ marginTop: 8 }}
              type={ticket.status === 'executed' ? 'success' : 'warning'}
              showIcon
              message={`执行：${executedCount(ticket)} / ${ticket.items.length} 条成功，合计影响 ${affectedSum(ticket)} 行`}
            />
          ) : null}
          {ticket.rollback_at && (
            <Alert
              style={{ marginTop: 8 }}
              type={ticket.rollback_error ? 'error' : 'success'}
              showIcon
              message={`回滚${ticket.rollback_error ? '失败' : '成功'}：合计影响 ${ticket.rollback_affected_rows} 行`}
              description={
                ticket.rollback_error ? (
                  <pre style={{ whiteSpace: 'pre-wrap', margin: 0 }}>{ticket.rollback_error}</pre>
                ) : undefined
              }
            />
          )}

          {/* 流转入口在详情里也放一份：列表里的按钮在「操作」列，而人看详情
              确认完执行结果之后往往就想直接往下走，不该被要求关掉弹窗再点一次。 */}
          {canPromote(ticket) ? (
            <Button
              style={{ marginTop: 12 }}
              onClick={() => {
                ops.setDetail(null)
                ops.setPromoteError('')
                ops.setPromoteTarget(ticket)
              }}
            >
              流转到其他数据源
            </Button>
          ) : null}
          {ticket.promoted_from_ticket_id ? (
            <Alert
              style={{ marginTop: 8 }}
              type="info"
              showIcon
              message={`这张单由工单 #${ticket.promoted_from_ticket_id} 流转而来`}
              description="语句与说明照搬自原单；回滚语句已在本环境重新采集生成。原单的审批与执行记录在它自己那张单上。"
            />
          ) : null}
          {ticket.promoted_to_ticket_id ? (
            <Alert
              style={{ marginTop: 8 }}
              type="success"
              showIcon
              message={`这张单已流转到工单 #${ticket.promoted_to_ticket_id}`}
              description="一张工单只能流转一次。要再往下一个环境走，请到新单上操作。"
            />
          ) : null}

          {/* 全部成功时默认收起；有失败 / 结果未定 / 卡在执行中时默认展开。
              key 绑定工单 id：切换工单时重新按它的状态决定展开与否 */}
          <Collapse
            key={ticket.id}
            style={{ marginTop: 16 }}
            defaultActiveKey={hasTrouble(ticket) ? ['items'] : []}
            items={[
              {
                key: 'items',
                label: `执行明细（${ticket.items.length} 条）`,
                children: (
                  <Table
                    rowKey="id"
                    size="small"
                    pagination={false}
                    scroll={{ x: 1000 }}
                    columns={itemColumns({
                      isDBA: ops.isDBA,
                      busy,
                      onRecover: (it) => void ops.doRecover(ticket, it),
                      onSkip: openSkip,
                    })}
                    dataSource={ticket.items}
                    // 需要人处理的行（执行中 / 失败 / 回滚失败）铺一层浅黄，和成功的行区分开
                    onRow={(r) => ({
                      style:
                        r.status === 'executing' || r.status === 'failed' || r.status === 'rollback_failed'
                          ? { background: '#fffbe6' }
                          : undefined,
                    })}
                  />
                ),
              },
            ]}
          />
        </>
      )}
    </Modal>
  )
}

/**
 * 审批 / 无需回滚 / 回滚三个确认弹窗。只改状态、不依赖列表列，
 * 因此从原来的单页里整段搬出来，供任意工单页面复用。
 */
export function ChangeActionModals({ ops }: { ops: TicketOps }) {
  const { review, rollbackTarget, skipTarget } = ops

  return (
    <>
      {/* 审批弹窗：整段原文 + 每条语句的自动回滚预览，确认后通过即执行。
          定时单的标题/按钮不能说「并执行」：点下去这一刻它不执行，
          文案与下面那条 Alert 必须一致，否则就是设计文档最担心的「以为在立刻执行」。 */}
      <Modal
        title={
          review?.action === 'approve'
            ? review.ticket.scheduled_at
              ? '通过定时工单'
              : '通过并执行'
            : '驳回工单'
        }
        open={!!review}
        onCancel={() => ops.setReview(null)}
        onOk={ops.doReview}
        confirmLoading={ops.busy}
        okText={
          review?.action === 'approve'
            ? review.ticket.scheduled_at
              ? '确认通过（到点执行）'
              : '确认通过并执行'
            : '确认驳回'
        }
        okButtonProps={{
          danger: review?.action === 'reject',
          disabled: review?.action === 'reject' && !ops.comment.trim(),
        }}
        width={860}
        maskClosable={false}
      >
        {review && (
          <>
            {/* 主 Alert 分三种，不能只按 action 分两路：定时单的「通过」二字
                不含任何执行语义，照抄立即执行那句「通过后会立即按顺序执行」
                就是当面说谎，而设计文档最担心的正是「以为在立刻执行」。
                定时这一档**不复述**「会在计划时间执行」：计划时间可能早已
                出了补跑窗口（平台已放弃这一轮），复述一次就与下面那条
                「更早的不会自动执行」当面矛盾。执行时机只由下面那条按
                实际状态给，这里只说「不会立刻执行」。 */}
            <Alert
              type={review.action === 'approve' ? 'warning' : 'info'}
              showIcon
              style={{ marginBottom: 12 }}
              message={
                review.action !== 'approve'
                  ? '驳回必须填写原因，申请人会看到。'
                  : review.ticket.scheduled_at
                    ? `这是定时工单：通过后不会立刻执行。${review.ticket.items.length} 条语句按计划执行（某一条失败则停止），具体时机见下方提示。`
                    : `通过后会立即按顺序执行全部 ${review.ticket.items.length} 条语句，并等待执行结束（某一条失败则停止）。执行结果会记录在工单上。`
              }
            />
            {/* 定时单必须单独说一句：上面那条对定时语义不够具体，
                读完等着看结果、结果几小时后才跑，或者以为没生效再点一次，
                都是这句缺失的代价。
                已过点的定时单要改口径：说「平台会在 X 自动执行」是假的——
                后端只补跑 24 小时以内的，更早的单永远不会自动执行。 */}
            {review.action === 'approve' && review.ticket.scheduled_at && (
              <Alert
                type="info"
                showIcon
                style={{ marginBottom: 12 }}
                message={
                  dayjs(review.ticket.scheduled_at).isAfter(dayjs())
                    ? `计划执行时间：${dayjs(review.ticket.scheduled_at).format('YYYY-MM-DD HH:mm')}。到点由平台自动执行，无需再回来点「执行」。`
                    : `计划执行时间 ${dayjs(review.ticket.scheduled_at).format('YYYY-MM-DD HH:mm')} 已过。平台只会补跑 24 小时以内过点的单，更早的不会自动执行；通过后请到工单里点「执行」。`
                }
              />
            )}
            <Text type="secondary">
              {review.ticket.username} · {review.ticket.datasource_name} / <Text code>{review.ticket.database}</Text>
            </Text>
            <p style={{ margin: '8px 0', whiteSpace: 'pre-wrap' }}>
              <Text type="secondary">变更说明：</Text>
              {review.ticket.description}
            </p>
            <SqlBlock
              title="变更语句（整段原文）"
              value={review.ticket.sql_text}
              datasourceType={review.ticket.datasource_type}
            />
            {review.action === 'approve' &&
              review.ticket.items.map((it) => (
                <div key={it.id} style={{ marginBottom: 12 }}>
                  <Text strong>
                    第 {it.seq} 条 · 回滚语句{it.rollback_source === 'auto' ? '（平台按执行前的原值自动生成）' : ''}
                  </Text>
                  <pre style={{ whiteSpace: 'pre-wrap', margin: '4px 0', fontSize: 13 }}>{rollbackText(it)}</pre>
                  {issueAlerts(localIssues(it.sql_text))}
                </div>
              ))}
            <Input.TextArea
              rows={3}
              placeholder={review.action === 'reject' ? '驳回原因（必填）' : '审批意见（可选）'}
              value={ops.comment}
              onChange={(e) => ops.setComment(e.target.value)}
            />
          </>
        )}
      </Modal>

      {/* 无需回滚：不碰目标库，只改这一条子单的状态，用来解开「回滚语句不适用」卡住的整单回滚 */}
      <Modal
        title={`标记无需回滚 · 工单 #${skipTarget?.ticket.id ?? ''} · 第 ${skipTarget?.item.seq ?? ''} 条`}
        open={!!skipTarget}
        onCancel={() => {
          ops.setSkipTarget(null)
          ops.setSkipError('')
        }}
        onOk={ops.doSkipRollback}
        confirmLoading={ops.busy}
        okText="确认无需回滚"
        okButtonProps={{ disabled: !ops.skipNote.trim() }}
        width={760}
      >
        {skipTarget && (
          <>
            <Alert
              type="warning"
              showIcon
              style={{ marginBottom: 12 }}
              message="这条语句的执行结果未定。只有在到目标库核实过、确认变更没有生效时才标记：它会记为「已回滚」，但不会执行回滚语句。"
            />
            <SqlBlock
              title="变更语句（可能没有生效）"
              value={skipTarget.item.sql_text}
              datasourceType={skipTarget.ticket.datasource_type}
            />
            <SqlBlock
              title="回滚语句（不会执行）"
              value={rollbackText(skipTarget.item)}
              datasourceType={skipTarget.ticket.datasource_type}
            />
            {skipTarget.item.rollback_error ? (
              <Alert
                type="error"
                style={{ marginBottom: 12 }}
                showIcon
                message="上次回滚失败"
                description={<pre style={{ whiteSpace: 'pre-wrap', margin: 0 }}>{skipTarget.item.rollback_error}</pre>}
              />
            ) : null}
            {ops.skipError ? <Alert type="error" showIcon style={{ marginBottom: 12 }} message={ops.skipError} /> : null}
            <Input.TextArea
              rows={3}
              maxLength={2000}
              showCount
              placeholder="核实说明（必填）：到目标库查了什么、为什么确认变更没有生效"
              value={ops.skipNote}
              onChange={(e) => ops.setSkipNote(e.target.value)}
            />
          </>
        )}
      </Modal>

      {/* 回滚确认：回滚没有审批，点下去就执行，所以要多确认一次 */}
      <Modal
        title={`回滚工单 #${rollbackTarget?.id ?? ''}`}
        open={!!rollbackTarget}
        onCancel={() => ops.setRollbackTarget(null)}
        onOk={ops.doRollback}
        confirmLoading={ops.busy}
        okText="确认回滚"
        okButtonProps={{ danger: true }}
        width={860}
        maskClosable={false}
      >
        {rollbackTarget && (
          <>
            {rollbackTarget.status === 'failed' ? (
              <Alert
                type="warning"
                showIcon
                style={{ marginBottom: 12 }}
                message="这张工单有语句执行超时、没有拿到目标库的结果：改动可能已经生效，也可能没有。"
                description="请先到目标库核实。只有确认改动已经生效、并且确实需要撤回时才回滚——变更语句没生效的话，回滚语句可能改坏原有的数据。"
              />
            ) : null}
            <Alert
              type="warning"
              showIcon
              style={{ marginBottom: 12 }}
              message="回滚立即执行、不走审批，且整张工单只能回滚一次。将从最后一条生效的开始逆序回滚；某一条失败则停止，回滚失败的可重试。"
            />
            {[...rollbackTarget.items].reverse().map((it) => (
              <div
                key={it.id}
                style={{ marginBottom: 12, opacity: it.status === 'rolled_back' || it.status === 'canceled' ? 0.5 : 1 }}
              >
                <Text strong>
                  第 {it.seq} 条{it.status === 'rolled_back' ? '（已回滚，跳过）' : ''}
                </Text>
                <pre style={{ whiteSpace: 'pre-wrap', margin: '4px 0', fontSize: 13 }}>{it.sql_text}</pre>
                <Text type="secondary">{rollbackTitle(it)}</Text>
                <pre style={{ whiteSpace: 'pre-wrap', margin: '4px 0', fontSize: 13 }}>{rollbackText(it)}</pre>
              </div>
            ))}
          </>
        )}
      </Modal>

      <PromoteModal ops={ops} />
    </>
  )
}

/**
 * 流转到其他数据源的确认弹窗。
 *
 * 目标候选是「除源数据源之外的全部数据源」，唯一硬约束是**类型一致**：
 * 把 MySQL 的语句和平台生成的 MySQL 形态回滚发到 PostgreSQL 目标库，
 * 语法与回滚形态都跑不通。除此之外不预设任何配对规则——不按实例组、
 * 不按环境名相似、也不按库名相同去推断。一个环境里有两个同名库是常态，
 * 按名字配对会把 order 库的测试单流转到另一个团队的 order 生产库；
 * 「该不该往那台库走」由操作人判断、由审批人把关，平台不代替谁去猜。
 *
 * 候选取自 `listMyDatasources()`（开发者看得见的那些），而不是
 * `listDatasources()`（仅 DBA）：发起流转的人**必须是能看见目标环境的人**，
 * 否则他无从判断要往哪走；后端也会独立校验目标库的查询授权。
 * DBA 在这条接口上拿到全量，所以两种角色共用一套代码。
 */
export function PromoteModal({ ops }: { ops: TicketOps }) {
  const { promoteTarget, busy } = ops
  const [sources, setSources] = useState<DatasourceBrief[]>([])
  const [targetDS, setTargetDS] = useState<number | undefined>(undefined)
  const [database, setDatabase] = useState('')
  // PostgreSQL 的目标 database（迁移 0042）。留空 = 继承原单的 db_name；
  // 原单是存量单（没有 db_name）时后端会 409 要求填写。
  const [targetDBName, setTargetDBName] = useState('')
  const [loadingSources, setLoadingSources] = useState(false)
  // sourcesFailed 区分「确实看不到这个数据源」与「列表根本没取到」：
  // 两者的处置完全不同（找 DBA / 刷新重试），不能共用一句提示。
  const [sourcesFailed, setSourcesFailed] = useState(false)

  // 拉取候选列表。抽成函数是因为「列表失败」的告警里也要有「重新加载」，
  // 两处逐字重复十行的话，改一处忘一处就会走岔（例如只在一处清 sourcesFailed）。
  //
  // reqSeq 是「只认最后一次请求」的序号。三种场景都靠它：
  //   - 连点两次「重新加载」：先发的后到，会用旧结果盖掉新结果。
  //   - 打开 A → 关掉 → 打开 B：A 的在飞请求会在弹窗关闭时被作废
  //     （见下面 effect 的关闭分支：那里也 ++reqSeq），否则它会把 A 的
  //     sourcesFailed 写进来，B 一打开就先显示 A 的「加载失败」。
  //   - 打开 A → 关掉 → 再打开 A：同理，A 的那次请求已被作废，会重新发。
  const reqSeq = useRef(0)
  const reload = useCallback(() => {
    const seq = ++reqSeq.current
    setLoadingSources(true)
    setSourcesFailed(false)
    void listMyDatasources()
      .then((list) => {
        if (seq !== reqSeq.current) return
        setSources(list)
        setSourcesFailed(false)
      })
      .catch(() => {
        if (seq !== reqSeq.current) return
        // 静默清空会让下面的「看不到原单的数据源」变成一句**谎**：
        // 那句话说的是「已被删除或授权被收回」，而真相可能是网络抖了一下。
        // 两条错误指向完全不同的下一步（找 DBA / 重新加载），必须分开说。
        setSources([])
        setSourcesFailed(true)
      })
      .finally(() => {
        // loading 同理：被丢弃的请求不能把 loading 关掉（新请求还在飞），
        // 否则下拉会先显示「加载中…」再跳成「没有可流转的目标数据源」。
        if (seq !== reqSeq.current) return
        setLoadingSources(false)
      })
  }, [])

  // 只在「打开的那张单」变化时重置：上一次选的目标不该带到下一条工单上，
  // 但每次渲染都重置会让下拉自己弹回去。
  const openId = promoteTarget?.id
  useEffect(() => {
    if (!openId || !promoteTarget) {
      // 关闭时清空已选目标与库名。不清的话「打开 A → 改库名 → 关掉 → 再打开 A」
      // 会保留上次输入：openId 没变，上面的初始化不会跑，
      // 而用户以为看到的是原单的库名——点下去就改了目标库。
      setTargetDS(undefined)
      setDatabase('')
      setTargetDBName('')
      // 关闭时也要作废在飞的请求。不做的话「打开 A → 关掉 → A 的响应到达」
      // 这条链路上 seq 没变过，A 的数据（包括 sourcesFailed）会照写进来；
      // 紧接着打开 B 时，B 的弹窗在它自己的请求回来之前会先显示 A 的状态。
      // 递增一下就行：没人会再读这几个 state，直到下一次 reload 重新赋值。
      reqSeq.current++
      setLoadingSources(false)
      setSourcesFailed(false)
      return
    }
    setTargetDS(undefined)
    setDatabase(promoteTarget.database)
    // PG 的目标 database 默认继承原单；留空提交即「继承」
    setTargetDBName(promoteTarget.db_name ?? '')
    reload()
    // promoteTarget.database 只用于初始化输入框，不随每次渲染重跑
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [openId])

  const srcDS = useMemo(
    () => sources.find((d) => d.id === promoteTarget?.datasource_id),
    [sources, promoteTarget],
  )

  const candidates = useMemo(() => {
    if (!promoteTarget) return []
    // 候选就是「除源数据源之外的全部数据源」，不再按实例组过滤。
    //
    // 流转的唯一硬约束是**类型一致**（后端也这么判）：把 MySQL 的语句发到
    // PostgreSQL 目标库，语法与回滚形态都不同，必然失败。至于「要不要流转到
    // 那台库」属于操作人与审批人的判断，平台不预设归类。
    //
    // 类型不一致的项**照列但不让选**：直接过滤掉的话，人会以为「没有别的数据源」，
    // 而真相是「有，但类型不对」——后者要去找谁改，是完全不同的下一步。
    return sources.filter((d) => d.id !== promoteTarget.datasource_id)
  }, [sources, promoteTarget])

  // 同类型排前面：能选的那几项必须第一眼看到。
  const optionGroups = useMemo(() => {
    const same = srcDS?.type
    const pickable: typeof candidates = []
    const blocked: typeof candidates = []
    for (const d of candidates) {
      // 灰掉的项要写清「为什么不能选」：候选现在是「全部数据源」，
      // 类型不一致的会很多，光置灰而不给原因，人会以为系统坏了。
      if (!same || d.type === same) pickable.push(d)
      else blocked.push(d)
    }
    const label = (d: DatasourceBrief, mismatch: boolean) =>
      `${d.env_name || '未设置环境'} · ${d.name}（${d.type}）` +
      (mismatch ? ' — 类型不同，不可选' : '')
    const groups: {
      label: string
      options: { value: number; label: string; disabled?: boolean }[]
    }[] = []
    if (pickable.length) {
      groups.push({
        label: '同类型（可流转）',
        options: pickable.map((d) => ({ value: d.id, label: label(d, false) })),
      })
    }
    if (blocked.length) {
      groups.push({
        label: '类型不同（不可选）',
        options: blocked.map((d) => ({
          value: d.id,
          label: label(d, true),
          disabled: true,
        })),
      })
    }
    return groups
  }, [candidates, srcDS])

  const picked = candidates.find((d) => d.id === targetDS)
  const typeMismatch = !!picked && !!srcDS && picked.type !== srcDS.type
  // 源数据源读不到时，类型校验在前端**整体失效**（typeMismatch 恒 false）：
  // 那时任何目标都能选中并提交，用户填完才吃后端 409「源数据源不存在」。
  // 更糟的是他本来就没有这个数据源的授权，让它挑一个生产库再被拒，
  // 等于在引导他「换个目标试试」。这里直接拦在按钮上。
  const srcUnknown = !loadingSources && !srcDS

  const submit = () => {
    if (!targetDS) {
      ops.setPromoteError('请选择目标数据源')
      return
    }
    if (srcUnknown) {
      // 按钮已置灰，这里是纵深防御（回车提交等旁路）。
      ops.setPromoteError('看不到原单的数据源，无法判断类型是否一致，不能流转')
      return
    }
    if (typeMismatch) {
      // 同理：typeMismatch 时按钮已置灰，这里是保底。
      ops.setPromoteError('目标数据源与原单的数据源类型不同，不能流转')
      return
    }
    void ops.doPromote({
      target_datasource_id: targetDS,
      target_database: database.trim() || undefined,
      // 只有 PostgreSQL 需要：其它类型带这个字段没有意义
      ...(srcDS?.type === 'postgresql'
        ? { target_db_name: targetDBName.trim() || undefined }
        : {}),
    })
  }

  return (
    <Modal
      title={`流转工单 #${promoteTarget?.id ?? ''} 到其他数据源`}
      open={!!promoteTarget}
      onCancel={() => ops.setPromoteTarget(null)}
      confirmLoading={busy}
      onOk={submit}
      okText="创建目标工单"
      okButtonProps={{ disabled: !targetDS || typeMismatch || srcUnknown }}
      width={760}
      // 点遮罩就关会丢掉已填的目标库；这张单建出来后是不可撤销的待审批单，
      // 值得多一次确认动作。
      maskClosable={false}
    >
      {promoteTarget && (
        <>
          <Alert
            type="info"
            showIcon
            style={{ marginBottom: 12 }}
            message="这会在目标数据源上创建一张「待审批」工单，不会立即执行。"
            description="语句与变更说明（含来源行）会照搬到新单上；回滚语句会在目标库上重新采集生成。新单仍需审批通过才会执行。"
          />
          <Text type="secondary">
            {/* 环境名只有**确实取到了**才敢说「未设置环境」：
                列表拉失败**或**列表成功但里面没有源单那个数据源（数据源已被
                删除 / 授权被收回）时，srcDS 都是 undefined——两种情况下写
                「未设置环境」都是在断言一件我们不知道的事，而下方 Alert 正说着
                「看不到原单的数据源」，两句话会互相打脸。都用「—」占位，
                把原因交给 Alert。 */}
            当前：
            {sourcesFailed || !srcDS ? '—' : srcDS.env_name || '未设置环境'} ·{' '}
            {promoteTarget.datasource_name} /{' '}
            <Text code>{promoteTarget.database}</Text>
          </Text>
          {srcUnknown ? (
            // 源数据源读不到（被删掉，或当前账号对它的授权已收回——
            // listMyDatasources 只返回有授权的数据源）。不单独说明的话，
            // 用户会看到「没有可选的数据源」而去反复刷新，
            // 而真正的原因是权限/数据源本身没了。
            // 列表请求本身失败时又是另一回事，两种原因必须分开说。
            <Alert
              type={sourcesFailed ? 'error' : 'warning'}
              showIcon
              style={{ margin: '12px 0' }}
              message={
                sourcesFailed ? '数据源列表加载失败。' : '看不到原单的数据源。'
              }
              description={
                sourcesFailed
                  ? '可能是网络或服务异常，点「重新加载」再试一次；仍然失败请联系 DBA。'
                  : '它可能已被删除，或者你对它的授权已被收回。点「重新加载」再试一次；仍然不行请联系 DBA。'
              }
              action={
                // 两支都给按钮：原来只有「列表失败」那支有，另一支却叫人「刷新重试」——
                // 而弹窗里根本没有刷新入口，人只能关掉重开。列表失败与授权被收回
                // 恰恰都可能是一次性的（网络抖动 / 授权刚补上），都值得再试一次。
                <Button
                  size="small"
                  loading={loadingSources}
                  onClick={reload}
                >
                  重新加载
                </Button>
              }
            />
          ) : null}
          <Form layout="vertical" style={{ marginTop: 12 }}>
            <Form.Item label="目标数据源" required>
              <Select
                placeholder="选择目标数据源"
                value={targetDS}
                loading={loadingSources}
                onChange={(v) => {
                  setTargetDS(v)
                  ops.setPromoteError('')
                }}
                // 分组：取消实例组后候选是**全部**数据源，类型不同的会占多数。
                // 不分组的话下拉里一大片灰项排在同类型项前面，人要滚很远才找到能选的。
                options={optionGroups}
                notFoundContent={
                  // srcUnknown 时下拉里什么都不说：那时候选为空是因为**列表里没有
                  // 原单的数据源**，而「没有可流转的目标数据源」这句话是错的
                  // （目标可能有一堆，只是我们判断不了类型是否一致）。
                  // 原因已由上方 Alert 说明，这里再塞一句只会互相矛盾。
                  srcUnknown
                    ? null
                    : loadingSources
                      ? '加载中…'
                      : '没有可流转的目标数据源：可能还没登记同类数据源，或你对它们没有授权'
                }
              />
            </Form.Item>
            {typeMismatch ? (
              <Alert
                type="error"
                showIcon
                style={{ marginBottom: 12 }}
                message={`目标数据源是 ${picked?.type}，原单是 ${srcDS?.type}：跨类型流转的语法与回滚形态都不同，不能执行。`}
              />
            ) : null}
            <Form.Item
              label={srcDS?.type === 'postgresql' ? '目标 schema' : '目标库'}
              extra="默认继承原单的库名；测试与生产库名不同时在这里改。"
            >
              <Input
                value={database}
                onChange={(e) => setDatabase(e.target.value)}
                placeholder="例如 shop"
              />
            </Form.Item>
            {srcDS?.type === 'postgresql' ? (
              // PG 多一层：一条连接只绑定一个 database，流转后的新单必须知道
              // 自己落在哪个库上。留空继承原单；原单是迁移 0042 之前的存量单
              // （没有 db_name）时后端会 409 要求填写——它不会替人猜一个库。
              <Form.Item
                label="目标 database"
                extra={
                  promoteTarget.db_name
                    ? 'PostgreSQL 实例下的库名。留空则沿用原单的目标 database。'
                    : // 存量单（迁移 0042 之前）没有 db_name：留空会被后端 409 拒绝，
                      // 界面必须先说清楚，别让人填完才吃报错。
                      '原单没有记录目标 database（迁移 0042 之前提交的存量工单），必须在这里填写。'
                }
              >
                <Input
                  value={targetDBName}
                  onChange={(e) => setTargetDBName(e.target.value)}
                  placeholder="例如 shop"
                />
              </Form.Item>
            ) : null}
          </Form>
          {picked && !typeMismatch ? (
            <Text type="secondary">
              将创建：{picked.env_name || '未设置环境'} · {picked.name} /{' '}
              {picked.type === 'postgresql' ? (
                <>
                  <Text code>{targetDBName.trim() || '（沿用原单）'}</Text> /{' '}
                </>
              ) : null}
              <Text code>{database.trim() || '（未填）'}</Text>
            </Text>
          ) : null}
          {ops.promoteError ? (
            <Alert type="error" showIcon style={{ marginTop: 12 }} message={ops.promoteError} />
          ) : null}
        </>
      )}
    </Modal>
  )
}
