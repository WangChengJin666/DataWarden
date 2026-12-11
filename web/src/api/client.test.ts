/**
 * isPrivilegedRole 的契约测试。
 *
 * 这个函数现在是 9 处前端角色判断的唯一入口（菜单显隐、路由守卫、页面兜底），
 * 它的边界一旦变了，表现为「某个角色突然进不去页面」或「管理角色看到不该看到的入口」，
 * 而且这些症状分散在不同页面，很难一眼归因。所以把边界钉在这里。
 *
 * 重点不是「dba 返回 true」这种显而易见的，而是 false 的那一半：
 * **空串 / undefined / 未知角色 / 大小写不一致 / 带空格 一律 false**。
 * 调用方据 false 走「低权限」分支，是 fail-closed 的方向；
 * 如果哪天有人把它改成「不是管理角色就拒绝」，这些用例会提醒他代价。
 */
import { describe, expect, it } from 'vitest'
import type { AxiosError } from 'axios'
import { dingTalkSyncRequestConfig, isPrivilegedRole, withCode } from './client'

describe('isPrivilegedRole', () => {
  it('管理角色返回 true', () => {
    expect(isPrivilegedRole('dba')).toBe(true)
    expect(isPrivilegedRole('superadmin')).toBe(true)
  })

  it('普通角色返回 false', () => {
    expect(isPrivilegedRole('developer')).toBe(false)
  })

  it('身份缺失或畸形一律返回 false', () => {
    // localStorage 被清、JSON 解析失败时 getCurrentUser() 返回 null，
    // 调用方会传 undefined 进来
    expect(isPrivilegedRole(null)).toBe(false)
    expect(isPrivilegedRole(undefined)).toBe(false)
    expect(isPrivilegedRole('')).toBe(false)
    // 后端 Role.Valid() 会拒绝这些值，但手改 localStorage 或直接改库
    // 仍可能让它们出现；不能让它们被当成管理角色
    expect(isPrivilegedRole('DBA')).toBe(false)
    expect(isPrivilegedRole(' dba')).toBe(false)
    expect(isPrivilegedRole('dba ')).toBe(false)
    expect(isPrivilegedRole('admin')).toBe(false)
    expect(isPrivilegedRole('*')).toBe(false)
  })
})

/**
 * withCode 的契约测试。
 *
 * 拦截器会把 axios 的 AxiosError 换成一个**新的 Error**，原始 `response` 随之
 * 丢失——调用方能不能拿到 body / status / code 全靠这个函数。它写错时的表现是
 * 「409 与『已停用 N 个』两个分支在生产里根本不可达」，页面上看不出任何异常，
 * 所以边界必须钉在这里。
 */
function fakeAxiosErr(partial: Record<string, unknown>): AxiosError {
  return partial as unknown as AxiosError
}

describe('withCode', () => {
  it('exposeErrorBody 打开时挂上对象形态的后端响应体', () => {
    const e = withCode(
      new Error('x'),
      fakeAxiosErr({
        config: { exposeErrorBody: true },
        response: { status: 409, data: { error: '已有一次离职同步正在进行', disabled: 3 } },
      }),
    )
    expect((e as Error & { data?: unknown }).data).toEqual({
      error: '已有一次离职同步正在进行',
      disabled: 3,
    })
    expect((e as Error & { status?: number }).status).toBe(409)
  })

  it('exposeErrorBody 打开但 body 不是对象（网关 HTML / 二进制）时不挂', () => {
    for (const data of ['<html>502 Bad Gateway</html>', [1, 2, 3], null]) {
      const e = withCode(
        new Error('x'),
        fakeAxiosErr({ config: { exposeErrorBody: true }, response: { status: 502, data } }),
      )
      expect((e as Error & { data?: unknown }).data).toBeUndefined()
    }
  })

  it('没开 exposeErrorBody 时一律不挂 body（后端错误体不扩散给所有调用方）', () => {
    const e = withCode(
      new Error('x'),
      fakeAxiosErr({ config: {}, response: { status: 500, data: { error: '内部字段' } } }),
    )
    expect((e as Error & { data?: unknown }).data).toBeUndefined()
  })

  it('没有响应（超时 / 断网）时带出 axios 的 code', () => {
    const e = withCode(new Error('x'), fakeAxiosErr({ config: {}, code: 'ECONNABORTED' }))
    expect((e as Error & { code?: string }).code).toBe('ECONNABORTED')
    // 没有 response 就没有 status：调用方靠这一点区分「结果未知」与「后端明确拒绝」。
    expect((e as Error & { status?: number }).status).toBeUndefined()
  })
})

describe('dingTalkSyncRequestConfig', () => {
  it('超时必须比后端 10 分钟上限更长，且必须开 exposeErrorBody', () => {
    const cfg = dingTalkSyncRequestConfig()
    // 后端手动同步的独立 ctx 上限是 10 分钟：前端先断会把一次成功的同步报成失败，
    // 而后台照常停用人。
    expect(cfg.timeout).toBeGreaterThan(10 * 60 * 1000)
    // 关掉的话，页面读不到 body 里的「已停用 N 个」，只会显示「同步没有执行」。
    expect(cfg.exposeErrorBody).toBe(true)
  })
})
