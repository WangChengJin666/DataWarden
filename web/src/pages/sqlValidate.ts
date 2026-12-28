import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { validateSql } from '../api/client'
import type { DatasourceType, SqlValidateIssue } from '../api/types'

/**
 * 语句校验的共用 hook：把用户的输入变成「现在能不能提交 / 执行」。
 *
 * 为什么要有两种来源：
 *   - 本地检查（`localIssues` / `Check` 前端那套）是瞬时的，每次按键都能跑；
 *   - 服务端校验要连一次目标库，一次往返几十毫秒到几百毫秒，不能跟着每次
 *     按键发——打字时每一个字符都发一次请求，既慢又会把中间态的报错闪给用户看。
 *
 * 所以这里做「停顿后才问服务端」：输入停止 `delay` 毫秒后再发。
 * 本地检查仍然是**同步**的（在 useMemo 里算），所以按钮的禁用状态不会有延迟——
 * 用户不会出现「点了才被告知不行」。
 *
 * 编排上还有两条约束：
 *   1. 服务端结果只对**当前这批**语句有效。请求发出后用户又改了内容，
 *      回来的旧结果必须丢掉，否则会把已经改好的语句标成错。
 *   2. 服务端还在路上的时候，不能因为「暂时没问题」就放行——
 *      用 `checking` 暴露给调用方，由调用方决定是否等（提交页等，查询页不等）。
 */

export interface ValidateTarget {
  /** 数据源 ID，0 或不传表示只做本地检查 */
  datasourceId?: number
  database?: string
  /**
   * PostgreSQL 的 schema 名。不传时后端不做连库校验（probed=false），
   * 面板会降级成「未选择 schema，数据库校验未执行」。
   */
  schema?: string
  /** 数据源类型：决定是否走 SQL 校验（Redis / Mongo 不适用） */
  kind?: DatasourceType
  mode: 'query' | 'change'
}

export interface UseSqlValidation {
  /** 服务端返回的问题（本地问题由调用方自己算） */
  remoteIssues: SqlValidateIssue[]
  /** 服务端结果里是否有 error */
  remoteHasError: boolean
  /** 正在等服务端结果 */
  checking: boolean
  /** 服务端是否真的做了连库校验；false 时提示文案要降级 */
  probed: boolean
  /** 没做连库校验的原因 */
  probedReason?: string
  /**
   * 立刻校验一次（提交前点按钮时用，跳过等待）。
   *
   * `override` 用于「校验的必须正是即将执行的那条语句」：编辑器里的光标是
   * 即时状态，而 hook 里的 statements 是上一帧的快照。用户点完另一条语句
   * 立刻执行时，两者会不一致——校验了 A、执行了 B。传入 override 让两者同源。
   *
   * **返回值必须区分三种情况**（不能一律返回数组）：
   *   - 有结论（可能有 error）：正常的 `SqlValidateIssue[]`；
   *   - **结果已过期**：`{ stale: true }`。请求发出后用户又改了语句，
   *     回来的结论对应旧文本。不能当「没问题」放行——那会执行/提交一份与
   *     刚才校验内容无关的语句，面板显示的却是新文本的结论。
   *   - **校验服务故障**：`{ failed: true }`。网络断了 / 500。
   *     此时**放行**（由后端在真正执行时兜底），与「面板显示校验服务暂不可用」
   *     一致。早期版本把它也当成过期返回 null，于是用户看到
   *     「语句已变更，请再次执行」——而问题根本不在语句，点多少次都不会成功。
   */
  checkNow: (override?: string[]) => Promise<CheckNowResult>
}

/**
 * checkNow 的返回值。
 *
 * 用对象而不是 `SqlValidateIssue[] | null`：null 无法区分「过期」与「服务故障」，
 * 而这两者对用户的处置完全相反（一个该重试，一个该放行）。
 */
export interface CheckNowResult {
  /** 有结论时的问题清单（可为空数组 = 没发现问题） */
  issues?: SqlValidateIssue[]
  /** 结果已过期：语句在请求期间被改了 */
  stale?: boolean
  /** 校验服务故障（网络 / 5xx），结论不可得 */
  failed?: boolean
}

/**
 * 把服务端问题按语句下标分组，方便在编辑器里定位。
 */
export function groupIssuesByIndex(issues: SqlValidateIssue[]): Map<number, SqlValidateIssue[]> {
  const map = new Map<number, SqlValidateIssue[]>()
  for (const iss of issues) {
    const list = map.get(iss.index)
    if (list) list.push(iss)
    else map.set(iss.index, [iss])
  }
  return map
}

/**
 * 把一堆问题压成一句给用户看的话（用于 message.warning 这类单行提示）。
 *
 * 只取第一条的 message：把十条问题塞进一个 toast 谁也读不完，
 * 详情交给常驻的提示面板。
 */
export function firstIssueText(issues: SqlValidateIssue[]): string {
  const first = issues.find((i) => i.severity === 'error') ?? issues[0]
  return first?.message ?? ''
}

/**
 * 生成问题描述里的位置前缀：多语句时要说清楚是第几条。
 *
 * 单条时不加前缀——「第 1 条：引号没有闭合」对只有一条语句的人是多餘的噪音。
 */
export function issuePrefix(index: number, total: number): string {
  return total > 1 ? `第 ${index + 1} 条：` : ''
}

export function useSqlValidation(
  statements: string[],
  target: ValidateTarget,
  options?: { delay?: number; enabled?: boolean },
): UseSqlValidation {
  const delay = options?.delay ?? 600
  const enabled = options?.enabled ?? true

  // 调用方大多直接写字面量数组（`[currentStmt || sql]`），每次渲染都是新引用。
  // 若把它直接当 effect 依赖，防抖 timer 会被**每帧重建**：用户只是移动光标、
  // 或任何一个无关 state 变化，都会把已经排好的校验取消掉再重排，
  // 于是「停下来 600ms 就校验」永远等不到——面板一直转圈或停在旧结论。
  // 用内容做 key，只有语句真的变了才重排。
  //
  // 用 '\u0000' 而不是 '\n' 做分隔：语句里本来就可能有多行，
  // 用换行拼会把 ["a\nb"] 与 ["a","b"] 混成同一个 key。
  const stmtsKey = statements.join('\u0000')
  // eslint-disable-next-line react-hooks/exhaustive-deps
  const stableStatements = useMemo(() => statements, [stmtsKey])

  const [remoteIssues, setRemoteIssues] = useState<SqlValidateIssue[]>([])
  const [checking, setChecking] = useState(false)
  const [probed, setProbed] = useState(false)
  const [probedReason, setProbedReason] = useState<string | undefined>()

  // 用一个自增序号标识「当前这批语句」：回调回来时序号对不上就丢弃。
  // 用内容比对不行——用户改回原样时，那次请求的结果本来是对的，
  // 但序号更大的那次请求已经在路上了，内容相同不代表它不会覆盖。
  const seqRef = useRef(0)
  const timerRef = useRef<number | undefined>(undefined)

  // 发起请求的唯一出口。返回这次请求的结果（供 checkNow 同步拿到）。
  //
  // 三态返回见 CheckNowResult 的说明。
  const fire = useCallback(async (override?: string[]): Promise<CheckNowResult> => {
    const seq = ++seqRef.current
    const source = override ?? stableStatements
    const payload = source.map((s) => s).filter((s) => s.trim() !== '')
    if (payload.length === 0) {
      setRemoteIssues([])
      setChecking(false)
      setProbed(false)
      setProbedReason(undefined)
      return { issues: [] }
    }
    setChecking(true)
    try {
      const res = await validateSql({
        datasource_id: target.datasourceId,
        database: target.database,
        schema: target.schema,
        statements: payload,
        mode: target.mode,
      })
      if (seq !== seqRef.current) {
        // 请求发出后语句又变了：这次结果已经过期，丢掉。
        return { stale: true }
      }
      setRemoteIssues(res.issues ?? [])
      setProbed(res.probed)
      setProbedReason(res.probed_reason)
      return { issues: res.issues ?? [] }
    } catch {
      if (seq === seqRef.current) {
        // 校验本身失败（网络、500）不能当成「语句有错」：那样用户会去改一条
        // 正确的语句。清空结论 + 不阻塞提交，由后端在真正执行时兜底。
        setRemoteIssues([])
        setProbed(false)
        setProbedReason('校验服务暂不可用，请在执行 / 提交时再确认')
      }
      // 服务故障返回 failed 而不是 stale：两者对用户的话完全不同。
      // 报成 stale 会让用户看到「语句已变更，请再次执行」，
      // 而服务挂着时他点多少次都不会成功。
      return { failed: true }
    } finally {
      if (seq === seqRef.current) setChecking(false)
    }
  }, [stableStatements, target.datasourceId, target.database, target.schema, target.mode])

  useEffect(() => {
    if (!enabled || target.kind === 'redis' || target.kind === 'mongodb') {
      setRemoteIssues([])
      setProbed(false)
      setProbedReason(undefined)
      // checking 也要清：切到 Redis / Mongo 后不再有任何请求，留着 true
      // 会让「正在检查语句…」的转圈一直挂着。
      setChecking(false)
      return
    }
    const empty = stableStatements.every((s) => s.trim() === '')
    if (empty) {
      setRemoteIssues([])
      setProbed(false)
      setProbedReason(undefined)
      setChecking(false)
      return
    }
    window.clearTimeout(timerRef.current)
    timerRef.current = window.setTimeout(() => {
      void fire()
    }, delay)
    return () => window.clearTimeout(timerRef.current)
  }, [enabled, stableStatements, delay, fire, target.kind])

  const remoteHasError = useMemo(
    () => remoteIssues.some((i) => i.severity === 'error'),
    [remoteIssues],
  )

  return { remoteIssues, remoteHasError, checking, probed, probedReason, checkNow: fire }
}

/** 把服务端问题转成 issueAlerts 能用的形态（含「第 N 条」前缀）。 */
export function toAlertIssues(
  issues: SqlValidateIssue[],
  total: number,
): { level: 'warning' | 'error'; text: string }[] {
  return issues.map((i) => ({
    level: i.severity,
    text: `${issuePrefix(i.index, total)}${i.message}${i.detail ? `（${i.detail}）` : ''}`,
  }))
}
