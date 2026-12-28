import { useCallback, useEffect, useRef, useState } from 'react'
import { useSearchParams } from 'react-router-dom'
import { Modal, message } from 'antd'
import {
  approveChangeTicket,
  cancelChangeTicket,
  executeChangeTicket,
  getChangeTicket,
  getCurrentUser,
  isPrivilegedRole,
  listChangeTickets,
  listMyChangeTickets,
  promoteChangeTicket,
  recoverChangeItem,
  rejectChangeTicket,
  rollbackChangeTicket,
  skipItemRollback,
} from '@/api/client'
import type { ChangeTicket, ChangeTicketItem } from '@/api/types'
import { isNoResponse, noResponseWarning, recoveredMessage, showRunResult } from './shared'
import { reportError } from '@/api/reportError'

/**
 * 工单列表的数据与操作。三个页面（提交 / 我的工单 / 工单审批）共用：
 *
 * - 列表：`mine` 恒拉（提交成功后要能立刻在「我的工单」看到），`all` 只在 withAll 且是 DBA 时拉。
 * - 操作：审批 / 执行 / 继续执行 / 回滚 / 撤销 / 重置子单 / 无需回滚，执行完统一 `load()` 刷新。
 * - 弹窗状态（详情、审批、回滚、无需回滚）也放在这里，避免每个页面各写一套 setState。
 *
 * 拉列表时顺手把打开着的详情用新数据替换：操作之后详情里的状态、执行明细
 * 与按钮不能还是打开时的快照。
 */
export function useTickets(opts: { withAll?: boolean } = {}) {
  const { withAll = false } = opts
  const me = getCurrentUser()
  const isDBA = isPrivilegedRole(me?.role)

  const [mine, setMine] = useState<ChangeTicket[]>([])
  const [all, setAll] = useState<ChangeTicket[]>([])
  const [allStatus, setAllStatus] = useState<string>('pending')
  const [loading, setLoading] = useState(false)

  const [detail, setDetail] = useState<ChangeTicket | null>(null)
  const [review, setReview] = useState<{ ticket: ChangeTicket; action: 'approve' | 'reject' } | null>(null)
  const [comment, setComment] = useState('')
  const [rollbackTarget, setRollbackTarget] = useState<ChangeTicket | null>(null)
  // 「无需回滚」的确认弹窗：目标工单 + 目标子单 + 必填的核实说明
  const [skipTarget, setSkipTarget] = useState<{ ticket: ChangeTicket; item: ChangeTicketItem } | null>(null)
  const [skipNote, setSkipNote] = useState('')
  const [skipError, setSkipError] = useState('')
  // 流转弹窗：目标工单 + 提交中的错误（409 要留在弹窗里说明）
  const [promoteTarget, setPromoteTarget] = useState<ChangeTicket | null>(null)
  const [promoteError, setPromoteError] = useState('')
  const [busy, setBusy] = useState(false)

  // 列表请求的序号：切换筛选后先发的请求可能后到，过期响应直接丢弃
  const loadSeq = useRef(0)
  const load = useCallback(async () => {
    const seq = ++loadSeq.current
    setLoading(true)
    try {
      const [m, a] = await Promise.all([
        listMyChangeTickets(),
        withAll && isDBA ? listChangeTickets(allStatus) : Promise.resolve([] as ChangeTicket[]),
      ])
      if (seq !== loadSeq.current) return
      setMine(m)
      setAll(a)
      // 开着详情时用新数据替换：内容没变就保留原对象，避免表格白重渲染。
      setDetail((cur) => {
        if (!cur) return cur
        const row = a.find((t) => t.id === cur.id) ?? m.find((t) => t.id === cur.id)
        return !row || JSON.stringify(row) === JSON.stringify(cur) ? cur : row
      })
    } catch (e) {
      if (seq === loadSeq.current) reportError(e)
    } finally {
      if (seq === loadSeq.current) setLoading(false)
    }
  }, [isDBA, allStatus, withAll])

  useEffect(() => {
    void load()
  }, [load])

  // 通知链接直达：/changes/review?ticket=12 一进来就把 12 的详情打开。
  //
  // 通知里只能放一个链接，不能要求人「先找到那张单子再点查看」——群里点进来
  // 多半是为了立刻审批，多两步就变成「晚点再看」。
  //
  // 这里**不走列表匹配**：列表按状态筛选，待审批的单子可能不在当前筛选里
  // （且 mine / all 都只返回有限条数）。直接查详情接口，权限由后端保证
  // （不是自己的单子或不存在时 404，这里只提示一句）。
  //
  // 参数用过就从地址栏去掉：详情关闭后刷新页面又弹出来会很奇怪，
  // 而人可能正想复制当前地址发给别人。
  const [params, setParams] = useSearchParams()
  const ticketParam = params.get('ticket')
  useEffect(() => {
    if (!ticketParam) return
    const id = Number(ticketParam)
    // 先校验再清参数：非法 id 直接清掉的话，用户刷新就回不到这个链接，
    // 也没法把地址复制给别人排查。非法值留着，让人看到自己点的是什么。
    if (!Number.isInteger(id) || id <= 0) return
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev)
        next.delete('ticket')
        return next
      },
      { replace: true },
    )
    let alive = true
    void (async () => {
      try {
        const t = await getChangeTicket(id)
        if (alive) setDetail(t)
      } catch (e) {
        if (alive) reportError(e)
      }
    })()
    return () => {
      alive = false
    }
    // setParams 每次渲染都是同一个引用，不放进依赖避免无谓重跑
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [ticketParam])

  /** 执行类请求的公共收尾：成功弹结果表，失败区分「没响应」与「被拒绝」。 */
  const runAction = async (
    label: string,
    call: () => Promise<void>,
    extra: { closeOnError?: () => void; noResponseLabel?: string } = {},
  ) => {
    setBusy(true)
    try {
      await call()
    } catch (e) {
      if (isNoResponse(e)) {
        // 后端用的是独立 ctx，浏览器超时 / 断网时语句仍会继续执行。
        // 关掉弹窗：留着「确定」按钮会让人再点一次（对不幂等的回滚会改坏数据）
        extra.closeOnError?.()
        noResponseWarning(extra.noResponseLabel ?? label)
      } else {
        reportError(e)
      }
      void load()
    } finally {
      setBusy(false)
    }
  }

  const doReview = async () => {
    if (!review) return
    if (review.action === 'reject' && !comment.trim()) return
    const { ticket, action } = review
    const count = Math.max(1, ticket.items.length)
    // 定时单不能叫「通过并执行」：这张单通过后一行语句都不会跑，
    // 而下面 showRunResult 的标题就是从这个名字来的。改成「通过」，
    // 后端的 deferred 正文会自己说清「什么时候、由谁执行」。
    const approveLabel = ticket.scheduled_at ? '通过' : '通过并执行'
    await runAction(
      action === 'approve' ? approveLabel : '驳回',
      async () => {
        if (action === 'reject') {
          await rejectChangeTicket(ticket.id, comment)
          message.success('已驳回')
        } else {
          // 立即执行的单「通过即自动执行全部语句」：请求会等到跑完为止，
          // 超时按「单条上限 × 条数」给。定时单不会等——后端审批完就返回
          // deferred，语句要到计划时间才由调度器跑。
          const res = await approveChangeTicket(ticket.id, comment, count)
          // scheduled 显式传：deferred 弹窗标题据此区分
          // 「本来就不该现在跑」与「该跑没跑」，不靠 label 字面去猜。
          showRunResult(
            ticket.scheduled_at ? '审批通过（定时）' : '审批通过并执行',
            res,
            !!ticket.scheduled_at,
          )
        }
        setReview(null)
        setComment('')
        void load()
      },
      {
        closeOnError: () => {
          setReview(null)
          setComment('')
        },
      },
    )
  }

  /** 执行（approved 首跑）与「继续执行」（failed / partial_failed 从断点续跑）是同一个接口。 */
  const doExecute = (t: ChangeTicket) =>
    runAction(t.status === 'approved' ? '执行' : '继续执行', async () => {
      const res = await executeChangeTicket(t.id, Math.max(1, t.items.length))
      showRunResult(t.status === 'approved' ? '执行' : '继续执行', res)
      void load()
    })

  const doRollback = async () => {
    if (!rollbackTarget) return
    const target = rollbackTarget
    await runAction(
      '回滚',
      async () => {
        const res = await rollbackChangeTicket(target.id, Math.max(1, target.items.length))
        showRunResult('回滚', res)
        setRollbackTarget(null)
        void load()
      },
      { closeOnError: () => setRollbackTarget(null) },
    )
  }

  const doCancel = async (t: ChangeTicket) => {
    try {
      await cancelChangeTicket(t.id)
    } catch (e) {
      reportError(e)
    }
    void load()
  }

  /**
   * 流转到其他数据源：在目标数据源上建一张**待审批**的新单。
   *
   * 不复用 runAction：那条路径的收尾语义是「执行类请求」——超时要提醒
   * 「可能已执行」，失败了要刷新列表。流转只是建单，目标库一个字节都没改，
   * 超时最多建出两张待审批单（DBA 看得见、可以驳回），不需要那套告警。
   *
   * 两种「新建的单没落成流转记录」都用 warning，不用 success：
   * 新单**已经建成**了，但原单那边没记上，会继续显示「可流转」。当成功报的
   * 话，人会再点一次——那就是在生产上多出一张单。
   *
   * 具体分支顺序（`duplicate` 必须最先判）写在下面的 doPromote 函数体里，
   * 因为那是实现细节，改的时候只该看一处。
   */
  const doPromote = async (payload: {
    target_datasource_id: number
    target_database?: string
    /**
     * PostgreSQL 的目标 database（迁移 0042）。留空则继承原单的 db_name。
     *
     * 类型上必须显式声明：调用点是用条件展开塞进来的，TS 的多余属性检查
     * 对带展开的对象字面量不生效——漏了这个字段不会有编译错，只会在
     * 有人给 doPromote 换签名时把 target_db_name 悄悄丢掉。
     */
    target_db_name?: string
  }) => {
    if (!promoteTarget) return
    const src = promoteTarget
    setBusy(true)
    try {
      const res = await promoteChangeTicket(src.id, payload)
      // duplicate 必须**先于** promotion_recorded 判。
      //
      // 并发撞车且撤不掉时，后端两个字段同时为真（Recorded=false + Duplicate=true）：
      // 「本次没写成记录」是真的，但库里**有**指向源单的记录（另一路写的）。
      // 先判 promotion_recorded 会弹出「流转记录没有写入」——这句话在撞车场景
      // 是错的，而且会把人的注意力引向「记录丢了、原单还能再流转」，
      // 真正的处置是「去把那张重复单撤掉」。
      if (res.duplicate) {
        Modal.warning({
          title: `工单 #${res.id} 已创建，但可能是一张重复单`,
          content:
            res.warning ??
            `这张工单刚刚已被另一个人流转过；本次误建的 #${res.id} 未能自动撤销` +
              `（它可能已经在目标库执行过）。请立刻到工单列表核实：` +
              `#${res.id} 与那张已成功的流转单只能保留一张。`,
        })
      } else if (res.promotion_recorded === false) {
        Modal.warning({
          title: `已创建工单 #${res.id}，但流转记录没有写入`,
          content:
            res.warning ??
            '请到「我的工单」确认这张新单；如果原工单仍显示可以流转，请不要重复操作，并联系管理员。',
        })
      } else {
        message.success(
          // 空环境名回落成「未设置环境」，与后端说明/通知里的措辞一致。
          // 用「未知」会让人以为出错了——真相是这个数据源本来就没打环境标签。
          `已创建工单 #${res.id}（目标环境：${res.env_name || '未设置环境'}），等待审批`,
        )
      }
      setPromoteTarget(null)
      setPromoteError('')
      void load()
    } catch (e) {
      // 409（类型不符 / 已流转 / 已回滚 / 有未成功语句）要留在弹窗里说明：
      // 只闪一条 toast 的话，人还得重新打开弹窗才知道该换哪个目标。
      setPromoteError((e as Error).message)
      // 状态已被别人改过时列表还是旧快照，顺手刷新
      void load()
    } finally {
      setBusy(false)
    }
  }

  /** 把一条停在「执行中」的语句放回待执行：仅用于「语句跑完了、结果没记上」且没人在执行的情况。 */
  const doRecover = async (t: ChangeTicket, it: ChangeTicketItem) => {
    setBusy(true)
    try {
      await recoverChangeItem(t.id, it.seq)
      recoveredMessage(t, it)
      void load()
    } catch (e) {
      reportError(e)
      void load()
    } finally {
      setBusy(false)
    }
  }

  const doSkipRollback = async () => {
    if (!skipTarget) return
    setBusy(true)
    try {
      await skipItemRollback(skipTarget.ticket.id, skipTarget.item.seq, skipNote.trim())
      message.success(`工单 #${skipTarget.ticket.id} 第 ${skipTarget.item.seq} 条已标记为无需回滚`)
      setSkipTarget(null)
      setSkipNote('')
      setSkipError('')
      void load()
    } catch (e) {
      // 业务拒绝（400 长度超限 / 409 状态已变）：弹窗是唯一能说明「为什么」的地方，
      // 用 Alert 留在弹窗里，不要只闪一条 toast。
      setSkipError((e as Error).message)
      // 409（状态已被别人改过）时列表/详情还是旧快照，弹窗里留着错误的同时刷新底层数据。
      void load()
    } finally {
      setBusy(false)
    }
  }

  return {
    me,
    isDBA,
    mine,
    all,
    allStatus,
    setAllStatus,
    loading,
    load,
    detail,
    setDetail,
    review,
    setReview,
    comment,
    setComment,
    rollbackTarget,
    setRollbackTarget,
    skipTarget,
    setSkipTarget,
    skipNote,
    setSkipNote,
    skipError,
    setSkipError,
    promoteTarget,
    setPromoteTarget,
    promoteError,
    setPromoteError,
    busy,
    doReview,
    doExecute,
    doRollback,
    doCancel,
    doPromote,
    doRecover,
    doSkipRollback,
  }
}

export type TicketOps = ReturnType<typeof useTickets>

/** 已成功的语句数。 */
export const executedCount = (t: ChangeTicket) => t.items.filter((i) => i.status === 'executed').length

/** 各子单影响行数合计（没执行的不算）。 */
export const affectedSum = (t: ChangeTicket) =>
  t.items.reduce((n, i) => n + (i.executed_at ? i.affected_rows : 0), 0)
