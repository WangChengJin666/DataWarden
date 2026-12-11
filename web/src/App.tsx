import { Navigate, Route, Routes } from 'react-router-dom'
import AppLayout from './AppLayout'
import LoginPage from './pages/LoginPage'
import LoginDingTalkCallbackPage from './pages/LoginDingTalkCallbackPage'
import DingTalkLoginSettingsPage from './pages/DingTalkLoginSettingsPage'
import QueryPage from './pages/QueryPage'
import ApplyPage from './pages/ApplyPage'
import ChangesPage from './pages/ChangesPage'
import ChangesNewPage from './pages/ChangesNewPage'
import ChangeReviewPage from './pages/ChangeReviewPage'
import DatasourcePage from './pages/DatasourcePage'
import EnvPage from './pages/EnvPage'
import ReviewPage from './pages/ReviewPage'
import GrantsPage from './pages/GrantsPage'
import GroupsPage from './pages/GroupsPage'
import UsersPage from './pages/UsersPage'
import NotifySettingsPage from './pages/NotifySettingsPage'
import AuditLogPage from './pages/AuditLogPage'
import TokensPage from './pages/TokensPage'
import { getCurrentUser, getToken, isPrivilegedRole } from './api/client'

// RequireAuth 同时要求 token 与本地身份都在。
//
// 只判 token 是不够的：所有守卫与菜单都靠 `getCurrentUser()` 的 role 决定
// 显示什么，而它来自 localStorage。若 dw_user 丢了（换设备、手工清缓存、
// 隐私模式策略差异）而 token 还在，role 会坍缩成空串——菜单只剩「日常查询」，
// 所有管理入口消失，看起来像「权限被收回了」。这对齐登录页比放行更诚实。
function RequireAuth({ children }: { children: React.ReactNode }) {
  if (!getToken() || !getCurrentUser()) {
    return <Navigate to="/login" replace />
  }
  return <>{children}</>
}

// RequireDBA 拦住开发者直接输入 /datasources 这类地址。
// 菜单里已经隐藏了入口，这里是第二道：后端接口同样只对 DBA 开放，
// 前端拦不拦都不影响安全，但能让用户看到一句明确的话而不是一片报错。
//
// redirectTo 默认 '/apply'（历史行为：开发者撞上数据源管理页时，
// 把他引导去「申请授权」是合理的下一步）。但审批类页面不适用——
// 用户想看的是待审批列表，把他送到「给自己申请」的页面纯属误导，
// 那里显式传 '/query'。
function RequireDBA({
  children,
  redirectTo = '/apply',
}: {
  children: React.ReactNode
  redirectTo?: string
}) {
  const role = getCurrentUser()?.role ?? ''
  if (!isPrivilegedRole(role)) {
    return <Navigate to={redirectTo} replace />
  }
  return <>{children}</>
}

// RequireDeveloper 拦住 dba / superadmin 进入 /apply。
//
// 管理角色对所有数据源本来就免授权（后端内置策略 ds:*:*:*），申请授权
// 对他们没有任何意义：可申请列表点进去也提交不了（Create 会 409）。
// 菜单里已经把这一项隐藏，这里是第二道——直接输地址或点老书签
// 会被送回数据查询，而不是看到一个自己没法用的页面。
//
// 写成**白名单**（只认 'developer'）而不是「排除 dba/superadmin」的黑名单：
// 黑名单在 role 为空串或未知值时会放行，而这正是 RequireAuth 之外
// 最可能出现的脏状态。RequireDBA / RequireSuperAdmin 都是白名单，
// 这里保持一致，四个守卫的失败方向才一致（一律拦，不一律放）。
function RequireDeveloper({ children }: { children: React.ReactNode }) {
  const role = getCurrentUser()?.role ?? ''
  if (role !== 'developer') {
    return <Navigate to="/query" replace />
  }
  return <>{children}</>
}

// RequireSuperAdmin 拦住直接输入 /users、/groups 地址的非超管。
// 菜单里已经隐藏了入口，这里是第二道：后端接口同样只对超管开放，
// 前端拦不拦都不影响安全，但能让用户看到明确的重定向而不是一片报错。
function RequireSuperAdmin({ children }: { children: React.ReactNode }) {
  const role = getCurrentUser()?.role ?? ''
  if (role !== 'superadmin') {
    return <Navigate to="/query" replace />
  }
  return <>{children}</>
}

export default function App() {
  return (
    <Routes>
      <Route path="/login" element={<LoginPage />} />
      {/* 钉钉扫码回调：必须在 RequireAuth 之外——此刻还没有令牌，
          放进受保护路由会被守卫直接送回 /login，code 与 state 就白拿了。 */}
      <Route path="/login/dingtalk/callback" element={<LoginDingTalkCallbackPage />} />
      <Route
        path="/"
        element={
          <RequireAuth>
            <AppLayout />
          </RequireAuth>
        }
      >
        <Route index element={<Navigate to="/query" replace />} />
        <Route path="query" element={<QueryPage />} />
        {/* 申请授权只对开发者开放：管理角色本来就免授权，见 RequireDeveloper。 */}
        <Route
          path="apply"
          element={
            <RequireDeveloper>
              <ApplyPage />
            </RequireDeveloper>
          }
        />
        {/* 数据变更拆成三页：提交 / 我的工单 / 工单审批（审批仅 DBA）。
            旧地址 /changes 指向「我的工单」，避免老书签失效。 */}
        <Route path="changes" element={<Navigate to="/changes/mine" replace />} />
        <Route path="changes/new" element={<ChangesNewPage />} />
        <Route path="changes/mine" element={<ChangesPage />} />
        {/* 两个审批页都用 redirectTo="/query"：非 DBA 想看的是待办列表，
            送到「给自己申请授权」的页面是误导（/apply 入口也不再对 DBA 外的
            任何人意味着「审批」）。数据源 / 授权管理保持默认的 /apply。 */}
        <Route
          path="changes/review"
          element={
            <RequireDBA redirectTo="/query">
              <ChangeReviewPage />
            </RequireDBA>
          }
        />
        <Route
          path="datasources"
          element={
            <RequireDBA>
              <DatasourcePage />
            </RequireDBA>
          }
        />
        {/* 环境标签是数据源的分类维度（先有环境，才能在数据源上选），
            权限档与数据源管理相同：仅 DBA / 超管。 */}
        <Route
          path="envs"
          element={
            <RequireDBA>
              <EnvPage />
            </RequireDBA>
          }
        />
        {/* 授权审批：与数据源管理、授权管理同在「安全管控」下，
            守卫保持一致。页面内本来也会对非 DBA 显示提示，
            但菜单已经只剩 DBA 可见，多一道守卫省掉一次无效请求。 */}
        <Route
          path="review"
          element={
            <RequireDBA redirectTo="/query">
              <ReviewPage />
            </RequireDBA>
          }
        />
        <Route
          path="grants"
          element={
            <RequireDBA>
              <GrantsPage />
            </RequireDBA>
          }
        />
        <Route
          path="groups"
          element={
            <RequireSuperAdmin>
              <GroupsPage />
            </RequireSuperAdmin>
          }
        />
        <Route
          path="users"
          element={
            <RequireSuperAdmin>
              <UsersPage />
            </RequireSuperAdmin>
          }
        />
        {/* 消息通知配置：能改 webhook 的人决定「待办消息发给谁」，
            所以和账号管理同口径，仅超管。 */}
        <Route
          path="settings/notify"
          element={
            <RequireSuperAdmin>
              <NotifySettingsPage />
            </RequireSuperAdmin>
          }
        />
        {/* 钉钉登录配置：凭据能直接换取企业成员身份，比群机器人 webhook 更敏感，
            与账号管理、通知配置同口径，仅超管。 */}
        <Route
          path="settings/dingtalk"
          element={
            <RequireSuperAdmin>
              <DingTalkLoginSettingsPage />
            </RequireSuperAdmin>
          }
        />
        {/* 审计日志：只读，仅超管。dba 也能看到这里的话，「谁审批了谁」
            「谁改了通知配置」就落不到「读取者必须比被审计者高」这条上，
            审计会退化成只约束开发者的工具。后端接口同口径。 */}
        <Route
          path="audit-logs"
          element={
            <RequireSuperAdmin>
              <AuditLogPage />
            </RequireSuperAdmin>
          }
        />
        {/* 访问令牌：所有人管理自己的（AI 客户端 / 脚本用）。
            不挂 RequireSuperAdmin——令牌是个人凭证，不是平台配置。 */}
        <Route path="tokens" element={<TokensPage />} />
      </Route>
      <Route path="*" element={<Navigate to="/" replace />} />
    </Routes>
  )
}
