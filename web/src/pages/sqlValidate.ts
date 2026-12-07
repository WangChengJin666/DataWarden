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
  /** 立刻校验一次（提交前点按钮时用，跳过等待） */
  checkNow: () => Promise<SqlValidateIssue[]>
}

/** 把服务端问题按语句下标分组，方便在编辑器里定位。 */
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
  const fire = useCallback(async (): Promise<SqlValidateIssue[]> => {
    const seq = ++seqRef.current
    const payload = statements.map((s) => s).filter((s) => s.trim() !== '')
    if (payload.length === 0) {
      setRemoteIssues([])
      setChecking(false)
      setProbed(false)
      setProbedReason(undefined)
      return []
    }
    setChecking(true)
    try {
      const res = await validateSql({
        datasource_id: target.datasourceId,
        database: target.database,
        statements: payload,
        mode: target.mode,
      })
      if (seq !== seqRef.current) {
        // 请求发出后语句又变了：这次结果已经过期，丢掉。
        return []
      }
      setRemoteIssues(res.issues ?? [])
      setProbed(res.probed)
      setProbedReason(res.probed_reason)
      return res.issues ?? []
    } catch {
      if (seq === seqRef.current) {
        // 校验本身失败（网络、500）不能当成「语句有错」：那样用户会去改一条
        // 正确的语句。清空结论 + 不阻塞提交，由后端在真正执行时兜底。
        setRemoteIssues([])
        setProbed(false)
        setProbedReason('校验服务暂不可用，请在执行 / 提交时再确认')
      }
      return []
    } finally {
      if (seq === seqRef.current) setChecking(false)
    }
  }, [statements, target.datasourceId, target.database, target.mode])

  useEffect(() => {
    if (!enabled || target.kind === 'redis' || target.kind === 'mongodb') {
      setRemoteIssues([])
      setProbed(false)
      setProbedReason(undefined)
      return
    }
    const empty = statements.every((s) => s.trim() === '')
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
  }, [enabled, statements, delay, fire, target.kind])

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
