import { Navigate, Route, Routes } from 'react-router-dom'
import AppLayout from './AppLayout'
import LoginPage from './pages/LoginPage'
import QueryPage from './pages/QueryPage'
import ApplyPage from './pages/ApplyPage'
import ChangesPage from './pages/ChangesPage'
import ChangesNewPage from './pages/ChangesNewPage'
import ChangeReviewPage from './pages/ChangeReviewPage'
import DatasourcePage from './pages/DatasourcePage'
import ReviewPage from './pages/ReviewPage'
import GrantsPage from './pages/GrantsPage'
import GroupsPage from './pages/GroupsPage'
import UsersPage from './pages/UsersPage'
import { getCurrentUser, getToken } from './api/client'

function RequireAuth({ children }: { children: React.ReactNode }) {
  if (!getToken()) {
    return <Navigate to="/login" replace />
  }
  return <>{children}</>
}

// RequireDBA 拦住开发者直接输入 /datasources 这类地址。
// 菜单里已经隐藏了入口，这里是第二道：后端接口同样只对 DBA 开放，
// 前端拦不拦都不影响安全，但能让用户看到一句明确的话而不是一片报错。
function RequireDBA({ children }: { children: React.ReactNode }) {
  const role = getCurrentUser()?.role ?? ''
  if (!['dba', 'superadmin'].includes(role)) {
    return <Navigate to="/apply" replace />
  }
  return <>{children}</>
}

// RequireDeveloper 拦住 dba / superadmin 进入 /apply。
//
// 管理角色对所有数据源本来就免授权（后端内置策略 ds:*:*:*），申请授权
// 对他们没有任何意义：可申请列表点进去也提交不了（Create 会 403）。
// 菜单里已经把这一项隐藏，这里是第二道——直接输地址或点老书签
// 会被送回数据查询，而不是看到一个自己没法用的页面。
function RequireDeveloper({ children }: { children: React.ReactNode }) {
  const role = getCurrentUser()?.role ?? ''
  if (['dba', 'superadmin'].includes(role)) {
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
        <Route
          path="changes/review"
          element={
            <RequireDBA>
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
        {/* 授权审批：与数据源管理、授权管理同在「安全管控」下，
            守卫保持一致。页面内本来也会对非 DBA 显示提示，
            但菜单已经只剩 DBA 可见，多一道守卫省掉一次无效请求。 */}
        <Route
          path="review"
          element={
            <RequireDBA>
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
      </Route>
      <Route path="*" element={<Navigate to="/" replace />} />
    </Routes>
  )
}
