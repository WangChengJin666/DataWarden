import { useEffect, useMemo, useState } from 'react'
import { Layout, Menu, Dropdown, Avatar, Space, Tag, Typography } from 'antd'
import type { MenuProps } from 'antd'
import {
  DatabaseOutlined,
  FileDoneOutlined,
  FileProtectOutlined,
  FileSearchOutlined,
  FormOutlined,
  KeyOutlined,
  LogoutOutlined,
  NotificationOutlined,
  QrcodeOutlined,
  SearchOutlined,
  TagOutlined,
  UserOutlined,
  AuditOutlined,
  SafetyCertificateOutlined,
  SettingOutlined,
  TeamOutlined,
  UsergroupAddOutlined,
} from '@ant-design/icons'
import { Link, Outlet, useLocation, useNavigate } from 'react-router-dom'
import { clearSession, getCurrentUser, getMe, isPrivilegedRole } from '@/api/client'
import PasswordChangeModal from '@/components/PasswordChangeModal'

const { Header, Sider, Content } = Layout
const { Text } = Typography

const roleLabels: Record<string, { label: string; color: string }> = {
  developer: { label: '开发者', color: 'default' },
  dba: { label: 'DBA', color: 'blue' },
  superadmin: { label: '超级管理员', color: 'red' },
}

// 一级菜单（父级）与二级页面路径的映射。用于在路由变化时自动展开所属父级，
// 否则通过链接（比如授权过期后跳到 /apply）进来时父级是收起的，看不到当前项。
// 一级节点自身的 key 以 `group:` 前缀区分，避免与页面路径撞 key。
const groupOfPath: Record<string, string> = {
  '/query': 'group:query',
  '/apply': 'group:query',
  '/changes/new': 'group:changes',
  '/changes/mine': 'group:changes',
  '/changes/review': 'group:changes',
  '/datasources': 'group:security',
  '/envs': 'group:security',
  '/grants': 'group:security',
  '/review': 'group:security',
  '/users': 'group:system',
  '/groups': 'group:system',
  '/settings/notify': 'group:system',
  '/settings/dingtalk': 'group:system',
  '/audit-logs': 'group:system',
  '/tokens': 'group:system',
}

export default function AppLayout() {
  const nav = useNavigate()
  const loc = useLocation()
  const user = getCurrentUser()
  const isDBA = isPrivilegedRole(user?.role)
  // 姓名现查而不是读本地会话：超管改了名字后要立刻生效，
  // 登录时写进 localStorage 的那份会一直旧到下次登录。
  // 取不到就回落显示用户名——顶栏少个名字不影响任何功能，不该为此报错。
  const [displayName, setDisplayName] = useState('')
  useEffect(() => {
    let alive = true
    getMe()
      .then((me) => {
        if (alive) setDisplayName(me.display_name ?? '')
      })
      .catch(() => {
        if (alive) setDisplayName('')
      })
    return () => {
      alive = false
    }
  }, [])
  // 账号管理单独一档权限：dba 不能管账号，否则能把自己提成 superadmin
  const isSuperAdmin = user?.role === 'superadmin'
  // 改密码弹窗的开关。放在顶栏而不是菜单里：这不是一个「页面」，
  // 而是一个随时可能要用的账号操作，且所有角色都得能进。
  const [passwordOpen, setPasswordOpen] = useState(false)

  const items = useMemo(() => {
    // 菜单固定为「一级分类 + 二级页面」两层。分类按使用场景划分，不再按角色堆平铺项：
    //   日常查询    —— 所有角色都有；「申请授权」只对开发者显示，
    //                 dba / 超管本来就免授权，用不到这一页
    //   数据变更    —— 所有角色都能进（提工单）；「工单审批」置顶且仅 DBA 可见
    //   安全管控    —— 授权审批 / 授权管理 / 数据源管理，仅 DBA / 超管
    //   系统管理    —— 用户 + 组，仅超管（dba 拿不到，避免自我提权）
    //
    // 显式声明为 MenuProps['items']：让「带 children 的子菜单」与
    // 「带 icon 的叶子项」能放进同一个数组，避免 TS 把元素类型锁死。
    const base: MenuProps['items'] = [
      {
        key: 'group:query',
        icon: <SearchOutlined />,
        label: '日常查询',
        children: [
          { key: '/query', icon: <SearchOutlined />, label: <Link to="/query">数据查询</Link> },
          // 「申请授权」只对开发者开放：dba / superadmin 对所有数据源本来就免授权
          // （后端内置策略 ds:*:*:*），这一页对他们只有一串提交不了的数据源，
          // 留着反而会让人怀疑「是不是还要走一遍申请」。后端 Create 同样会 403。
          ...(isDBA
            ? []
            : [
                {
                  key: '/apply',
                  icon: <FileProtectOutlined />,
                  label: <Link to="/apply">申请授权</Link>,
                },
              ]),
        ],
      },
      {
        key: 'group:changes',
        icon: <FormOutlined />,
        label: '数据变更',
        children: [
          // 顺序是「先看审批，再看自己提过什么，最后才是提交」：
          // DBA 进这个分类绝大多数是来审批的，把它沉在最后每次都要多扫两眼。
          // 非 DBA 时这一段整体消失，开发者看到的仍是「提交工单 / 我的工单」。
          ...(isDBA
            ? [
                {
                  key: '/changes/review',
                  icon: <AuditOutlined />,
                  label: <Link to="/changes/review">工单审批</Link>,
                },
              ]
            : []),
          // 提交工单与我的工单拆成两个二级菜单：提交是一次性动作，
          // 我的工单是常看的列表，混在一个页面的 tab 里每次都要多切一次。
          { key: '/changes/new', icon: <FormOutlined />, label: <Link to="/changes/new">提交工单</Link> },
          {
            key: '/changes/mine',
            icon: <FileDoneOutlined />,
            label: <Link to="/changes/mine">我的工单</Link>,
          },
        ],
      },
    ]
    if (isDBA) {
      base.push({
        key: 'group:security',
        icon: <SafetyCertificateOutlined />,
        label: '安全管控',
        children: [
          // 顺序：授权审批 → 授权管理 → 数据源管理。
          // 前两项是日常入口（待办审批 → 已生效授权），数据源是低频的配置页，
          // 放在最后。
          //
          // 授权审批入口曾经漏在这里：/review 页面本身一直存在、后端接口
          // 也一直可用，但侧边栏没有任何链接指向它——DBA 提交完申请后
          // 在界面上找不到审批的地方，表现就是「看不到待审批的数据」。
          {
            key: '/review',
            icon: <AuditOutlined />,
            label: <Link to="/review">授权审批</Link>,
          },
          // 授权管理是「已生效授权」的查看与回收；授权申请的审批在上一条
          // （/review），两者不是同一个页面，别当成重复项删掉。
          {
            key: '/grants',
            icon: <SafetyCertificateOutlined />,
            label: <Link to="/grants">授权管理</Link>,
          },
          // 数据源管理里是主机、端口、库名、连接账号与密码配置，
          // 开发者用不到也不该看到，因此整个分类只对 DBA / 超管展示。
          {
            key: '/datasources',
            icon: <DatabaseOutlined />,
            label: <Link to="/datasources">数据源管理</Link>,
          },
          // 环境标签是数据源的分类维度，属于「配置数据源」的一部分：
          // 先有环境，才能在数据源上选它。所以排在数据源管理之后
          // 而不是之前——按用户实际的动作顺序排，不按概念上的依赖顺序排。
          // 只对 DBA 开放，与数据源管理同权限档。
          {
            key: '/envs',
            icon: <TagOutlined />,
            label: <Link to="/envs">环境管理</Link>,
          },
        ],
      })
    }
    // 系统管理：**对所有角色都可见**，因为「访问令牌」是每个人都要管的东西，
    // 而 AI 客户端 / 脚本是所有人都会用的。组内其余四项（用户 / 组 / 通知 / 审计）
    // 仍然只对超管渲染。
    //
    // 这里不能沿用「整组按 isSuperAdmin 决定要不要 push」的老写法：那样开发者与
    // dba 根本看不到这个组，令牌页就只有超管能进——页面对所有人开放、菜单却藏起来，
    // 是 a3851d3 把「授权审批」入口弄丢的同一类事故。
    base.push({
      key: 'group:system',
      icon: <SettingOutlined />,
      label: '系统管理',
      children: [
        {
          key: '/tokens',
          icon: <KeyOutlined />,
          label: <Link to="/tokens">访问令牌</Link>,
        },
        ...(isSuperAdmin
          ? [
              { key: '/users', icon: <UsergroupAddOutlined />, label: <Link to="/users">用户管理</Link> },
              { key: '/groups', icon: <TeamOutlined />, label: <Link to="/groups">组管理</Link> },
              {
                key: '/settings/notify',
                icon: <NotificationOutlined />,
                label: <Link to="/settings/notify">消息通知</Link>,
              },
              {
                key: '/settings/dingtalk',
                icon: <QrcodeOutlined />,
                label: <Link to="/settings/dingtalk">钉钉登录</Link>,
              },
              // 审计日志放在最后：它是排查 / 追责用的低频页，不是日常入口。
              // 只给超管——日志里含「谁审批了谁」「谁改了通知配置」，
              // 读取者必须比被审计对象高一档，dba 看到它等于知道谁在查自己。
              {
                key: '/audit-logs',
                icon: <FileSearchOutlined />,
                label: <Link to="/audit-logs">审计日志</Link>,
              },
            ]
          : []),
      ],
    })
    return base
  }, [isDBA, isSuperAdmin])

  const logout = () => {
    clearSession()
    nav('/login', { replace: true })
  }

  // 手风琴：同一时间只展开一个父级，避免侧边栏被全部展开的长列表撑满。
  // 用户手动点击父级时以用户的选择为准，路由变化时再跟随到当前页所在分类。
  const [openKeys, setOpenKeys] = useState<string[]>(() =>
    groupOfPath[loc.pathname] ? [groupOfPath[loc.pathname]] : ['group:query'],
  )

  useEffect(() => {
    const g = groupOfPath[loc.pathname]
    if (g && !openKeys.includes(g)) {
      setOpenKeys([g])
    }
    // openKeys 不进依赖：只在路径变化时纠正，不覆盖用户手动展开的其他分类
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loc.pathname])

  return (
    <Layout style={{ minHeight: '100vh' }}>
      <Sider theme="light" width={208} style={{ borderRight: '1px solid #f0f0f0' }}>
        <div
          style={{
            height: 56,
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'center',
            fontWeight: 600,
            fontSize: 16,
            borderBottom: '1px solid #f0f0f0',
          }}
        >
          DataWarden
        </div>
        <Menu
          mode="inline"
          selectedKeys={[loc.pathname]}
          openKeys={openKeys}
          onOpenChange={(keys) => setOpenKeys(keys as string[])}
          items={items}
          style={{ border: 0 }}
        />
      </Sider>
      <Layout>
        <Header
          style={{
            background: '#fff',
            padding: '0 24px',
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'flex-end',
            borderBottom: '1px solid #f0f0f0',
            height: 56,
          }}
        >
          <Dropdown
            menu={{
              items: [
                {
                  key: 'tokens',
                  icon: <KeyOutlined />,
                  label: '访问令牌',
                  onClick: () => nav('/tokens'),
                },
                {
                  key: 'password',
                  icon: <KeyOutlined />,
                  label: '修改密码',
                  onClick: () => setPasswordOpen(true),
                },
                { type: 'divider' },
                { key: 'logout', icon: <LogoutOutlined />, label: '退出登录', onClick: logout },
              ],
            }}
          >
            <Space style={{ cursor: 'pointer' }}>
              <Avatar size="small" icon={<UserOutlined />} />
              <Text>{displayName || user?.username || '未登录'}</Text>
              <Tag color={roleLabels[user?.role ?? '']?.color ?? 'default'}>
                {roleLabels[user?.role ?? '']?.label ?? user?.role}
              </Tag>
            </Space>
          </Dropdown>
          <PasswordChangeModal open={passwordOpen} onClose={() => setPasswordOpen(false)} />
        </Header>
        <Content style={{ padding: 24, background: '#f5f5f5' }}>
          <Outlet />
        </Content>
      </Layout>
    </Layout>
  )
}
