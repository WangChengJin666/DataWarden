/**
 * reportError 的契约测试。
 *
 * 这个函数现在是十几个页面共用的错误提示入口，它唯一的行为就是「弹不弹」。
 * 两条边界一旦写反，后果都不是报错而是**静默**：
 *   - 该弹的不弹（标了 skipAuthRedirect 的 403 被吞掉）：用户点了没反应，
 *     日志里也没有；
 *   - 不该弹的弹了（拦截器已经弹过并跳登录，页面再弹一条）：两条互相矛盾的
 *     toast，跳转之后第二条根本没人看得到。
 *
 * 判据必须是拦截器打下的 `authRedirected` 标记，**不能**是 `status === 403`：
 * 403 在拦截器里有三种处理，只有一种弹过。
 */
import { beforeEach, describe, expect, it, vi } from 'vitest'

const { errorSpy } = vi.hoisted(() => ({ errorSpy: vi.fn() }))
vi.mock('antd', () => ({ message: { error: errorSpy } }))

import { reportError } from './reportError'

describe('reportError', () => {
  beforeEach(() => {
    errorSpy.mockReset()
  })

  it('拦截器已经弹过并正在跳转（authRedirected）：页面不再弹第二条', () => {
    reportError(
      Object.assign(new Error('仅超级管理员可用'), { status: 403, authRedirected: true }),
    )
    expect(errorSpy).not.toHaveBeenCalled()
  })

  it('没有标记的 403 必须照常弹：skipAuthRedirect 与 /login 上拦截器既不弹也不跳', () => {
    reportError(Object.assign(new Error('仅 DBA 可管理数据源'), { status: 403 }))
    expect(errorSpy).toHaveBeenCalledWith('仅 DBA 可管理数据源')
  })

  it('其它错误照常弹出后端文案', () => {
    reportError(Object.assign(new Error('已有一次离职同步正在进行'), { status: 409 }))
    expect(errorSpy).toHaveBeenCalledWith('已有一次离职同步正在进行')
  })

  it('catch 到非 Error 时不能弹出 undefined', () => {
    reportError('字符串错误')
    expect(errorSpy).toHaveBeenCalledWith('字符串错误')
    errorSpy.mockReset()
    reportError({ errorFields: [] })
    expect(errorSpy).toHaveBeenCalledWith('[object Object]')
  })

  it('null / undefined 也不能让页面崩', () => {
    reportError(null)
    expect(errorSpy).toHaveBeenCalledWith('null')
    errorSpy.mockReset()
    reportError(undefined)
    expect(errorSpy).toHaveBeenCalledWith('undefined')
  })
})
