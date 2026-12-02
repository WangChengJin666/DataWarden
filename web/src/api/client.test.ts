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
import { isPrivilegedRole } from './client'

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
