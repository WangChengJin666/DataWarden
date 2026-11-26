// 与后端 model 包对应的类型定义

export type Role = 'developer' | 'dba' | 'superadmin'

export type DatasourceType = 'mysql' | 'postgresql' | 'redis' | 'mongodb'

/** 已废弃：数据源不再配置可申请范围，仅兼容后端返回的旧字段。 */
export interface ApplyScope {
  database: string
  /** 为空表示该库下全部表 */
  tables: string[]
}

export interface Datasource {
  id: number
  name: string
  type: DatasourceType
  host: string
  port: number
  database: string
  /** 连接目标库使用的账号 */
  username: string
  /** 仅 MongoDB：账号所在的认证库（authSource）。留空回落 admin。 */
  auth_source: string
  /**
   * 是否已设置密码。
   * 后端永远不会返回密码本身，无论它在库里是明文还是密文。
   */
  /**
   * 连接高级参数，透传给驱动。
   * MongoDB：replicaSet / tls / tlsCAFile / tlsInsecure / readPreference 等
   * PostgreSQL：sslmode
   */
  options: Record<string, string>
  has_password: boolean
  /**
   * 连接密码明文，只在「DBA 编辑数据源」时由详情接口返回，用于直接填进编辑框。
   * 列表接口不返回该字段。没有配置密码时该字段不存在。
   */
  password?: string
  created_at: string
  apply_enabled: boolean
  max_apply_days: number
  apply_scopes: ApplyScope[]
  description: string
}

/**
 * 「可申请的数据源」列表的一行。
 *
 * 就是 Datasource 加上一个 applied：当前用户在这个数据源上是否
 * **已经不需要再申请**——有待审批的申请单，或者已持有生效中的授权。
 * 为 true 时操作列显示「已申请」并禁用（后端也会以 409 拒绝）。
 *
 * 判定口径以「现在有没有权限」为准，不是「有没有提交过」：
 * 授权到期或被收回后 applied 会重新变回 false，用户才能续期。
 */
export interface ApplyableDatasource extends Datasource {
  applied: boolean
}

export interface DatasourceInput {
  name: string
  type: DatasourceType
  host: string
  port: number
  database: string
  username: string
  /**
   * 新建时必填；编辑时留空表示不修改密码。
   * 平台按明文保存，不会加密。
   */
  password?: string
  /** 仅 MongoDB：账号所在的认证库，留空表示 admin。 */
  auth_source?: string
  /** 连接高级参数，键值透传给驱动（见 Datasource.options）。 */
  options?: Record<string, string>
  apply_enabled: boolean
  max_apply_days: number
  apply_scopes: ApplyScope[]
  description: string
}

export type GrantRequestStatus = 'pending' | 'approved' | 'rejected' | 'canceled'

/** 已生效的授权。与 GrantRequest 不同：这是「现在真的能查」的记录。 */
export interface GrantView {
  id: number
  user_id: number
  username: string
  datasource_id: number
  datasource_name: string
  /**
   * 授权范围。"*" 表示整个数据源（所有库和表）；
   * "<库>:*" 是改口径前审批的库级授权，仍可能出现在存量记录里。
   */
  scope: string
  action: string
  /**
   * 这条授权是否允许导出查询结果。
   *
   * 跟着「单条授权」走：同一个人可能 A 数据源批了导出、B 数据源没批，
   * 那是两次独立审批各自的决定。默认 false（审批时没勾就是不批）。
   */
  can_export: boolean
  expires_at: string
  created_at: string
}

/**
 * 授权范围的结构化形态。
 * 后端已经把 "<库>" / "<库>:*" / "<库>:订单,用户>" 三种写法归一，
 * 前端不需要再解析字符串。
 */
export interface ScopeView {
  /** "*" 表示整个数据源（所有库和表） */
  database: string
  /** 空数组表示整库授权（对应后端的 "shop" 或 "shop:*"） */
  tables: string[]
}

/**
 * 「我能查的数据源」——查询页下拉用。
 *
 * 与 Datasource 的区别：不含 host / port / username，
 * 这些是内网拓扑与账号信息，只该给管理员看。
 */
export interface DatasourceBrief {
  id: number
  name: string
  type: DatasourceType
  description: string
  /** 数据源配置的默认库，用于预填查询表单（Redis 下是 db 号） */
  database: string
  /** 我在这个数据源上的授权范围（已结构化，无需再 split） */
  scopes: ScopeView[]
  /**
   * 我在这个数据源上能否把查询结果导出成 Excel。
   *
   * 后端已按数据源算好（多条授权取「或」；管理角色恒为 true），
   * 前端直接用它控制「导出 Excel」按钮的显隐，不需要自己再判断。
   */
  can_export: boolean
}

export interface GrantRequest {
  id: number
  user_id: number
  username?: string
  datasource_id: number
  datasource_name?: string
  /** 申请范围由后端固化："*" 即整个数据源 */
  scope: string
  days: number
  reason: string
  /** 申请人是否要求导出权限。留痕用，实际权限由审批通过时复制的值决定。 */
  can_export: boolean
  status: GrantRequestStatus
  reviewer_id?: number
  review_comment: string
  reviewed_at?: string
  grant_id?: number
  created_at: string
}

/** 数据更新工单的状态。 */
export type ChangeTicketStatus =
  | 'pending'
  | 'approved'
  | 'executing'
  | 'executed'
  | 'failed'
  | 'rolled_back'
  | 'rollback_failed'
  | 'rejected'
  | 'canceled'

/**
 * 数据更新工单：审批通过后自动执行的一条变更语句。
 *
 * 一张工单一条语句。回滚语句**由平台自动生成**（执行前采集原值 + 按主键还原），
 * 申请人可以在提交时覆盖成手写的；生成不了时（DDL / 无主键的表）才要求手写。
 * 执行成功后 DBA 可以直接回滚（不走审批，仅一次）。
 */
export interface ChangeTicket {
  id: number
  user_id: number
  username?: string
  datasource_id: number
  datasource_name?: string
  /**
   * 目标库。MySQL 是库名；PostgreSQL 是 schema；MongoDB 是库名；Redis 是 db 号。
   */
  database: string
  title: string
  reason: string
  sql_text: string
  rollback_sql: string
  /**
   * 回滚语句来源：
   * - auto：平台按执行前采集的原值自动生成；
   * - manual：申请人 / DBA 手写；
   * - none：暂无（结构变更，或 INSERT 要等执行后才知道主键）。
   */
  rollback_source?: 'auto' | 'manual' | 'none'
  /** 为什么没有自动生成回滚（结构变更 / 表没有主键 / 命中行超限）。 */
  rollback_warning?: string
  status: ChangeTicketStatus
  reviewer_id?: number
  review_comment: string
  reviewed_at?: string
  executed_at?: string
  exec_elapsed_ms: number
  affected_rows: number
  /** 执行失败的原文。后端保留目标库的报错信息，便于排错。 */
  exec_error?: string
  /** 执行超时 / 被取消，没拿到目标库的结果：状态是 failed，但语句可能已生效，这类工单可以回滚。 */
  exec_unknown?: boolean
  rollback_at?: string
  rollback_by?: number
  rollback_affected_rows: number
  rollback_error?: string
  created_at: string
  /** 批次 ID。多条语句一次提交时拆成的多张工单共享同一个批次；单张为空。 */
  batch_id?: string
  /** 批次内的执行顺序，从 1 起。单张工单为 1。 */
  seq: number
}

/** 审批 / 执行 / 回滚接口的返回：操作之后工单的最终状态。 */
export interface ChangeTicketResult {
  ticket_id: number
  seq?: number
  /** 批次里请求级失败（没抢到 / 状态不符）的项没有 status，只有 error。 */
  status?: ChangeTicketStatus
  affected_rows?: number
  elapsed_ms?: number
  error?: string
  /** 语句已在目标库执行，但工单状态没写进去：刷新确认，不要立即重试（重试会再执行一次）。 */
  persist_failed?: boolean
  /** 前向执行结果未定且已落库（status 为 failed）：可以回滚，见 ChangeTicket.exec_unknown。回滚接口不返回它。 */
  exec_unknown?: boolean
  /**
   * 回滚语句超时 / 被取消（status 为 rollback_failed）：撤回可能已生效也可能没有。
   * 与 exec_unknown 分开——它不是「给回滚入口」，而是「再次回滚前先到目标库核实」。
   */
  rollback_unknown?: boolean
  /** 审批已生效但本次没有执行（批次顺序 / 批次被占）：status 为 approved，原因在 error 里。 */
  deferred?: boolean
  /** 批次操作里表示这一张被跳过（已执行 / 已回滚 / 未生效过），没有实际处理。 */
  skipped?: boolean
}

/** 整批通过 / 整批回滚的返回：每张工单的结果 + 是否中途停止。 */
export interface ChangeBatchResult {
  batch_id: string
  /** true 表示遇到失败停下来了，后面的工单没有处理。 */
  stopped: boolean
  message: string
  /** 通过按 seq 升序，回滚按 seq 降序。 */
  results: ChangeTicketResult[]
}

/** 一个批次的全部工单。 */
export interface ChangeBatch {
  batch_id: string
  items: ChangeTicket[]
}

export interface QueryResult {
  columns: string[]
  rows: unknown[][]
  row_count: number
  truncated: boolean
  elapsed_ms: number
}

export interface LoginResponse {
  token: string
  role: Role
}

// Redis 值的展示形态由类型决定，三种承载字段互斥：
//   string        -> value
//   hash          -> fields
//   list/set/zset -> items
//
// 注意：Redis 的 TYPE 只有 string 一种，bitmap / HyperLogLog / Geo 索引在类型上
// 都算 string。这类 key 的内容是二进制，后端不会塞进 value（JSON 会把非法
// UTF-8 换成 \ufffd，等于丢数据），而是给 encoding + hex 让前端换个方式展示。
export interface RedisKeyValue {
  key: string
  type: string
  value?: string
  fields?: Record<string, string>
  items?: string[]
  ttl: number
  /** 仅 string 类型：text / binary / hyperloglog。缺省等价于 text */
  encoding?: 'text' | 'binary' | 'hyperloglog'
  /** 二进制内容的十六进制预览 */
  hex?: string
  /** 二进制内容的原始字节数 */
  size?: number
  /** 疑似位图时置位的总数 */
  bit_count?: number
  /** 疑似位图时前若干个置位下标，形如 "0,3,8" */
  set_bits?: string
}

export interface RedisQueryResult {
  exact: boolean
  items: RedisKeyValue[]
  truncated: boolean
  elapsed_ms: number
}

/** 测试连接的结果。「连不上」用 ok:false 表示，不是 HTTP 错误。 */
export interface TestConnResult {
  ok: boolean
  message: string
  elapsed_ms?: number
}

/**
 * 整库表结构：一张表及其字段名。
 *
 * 查询页的 SQL 编辑器用它解析别名、做 `别名.` 的字段补全。
 * 字段顺序来自 information_schema 的 ordinal_position，即建表顺序，
 * 展示时不要重排——按建表顺序比按字母序更贴近表结构本身。
 */
export interface TableColumns {
  table: string
  columns: string[]
}

/** 账号状态。deleted 是逻辑删除：行保留、用户名被改写、不可恢复。 */
export type UserStatus = 'active' | 'disabled' | 'deleted'

/**
 * 用户组（部门）。
 *
 * 组只做归类，不承载任何数据权限——权限仍由「角色 + 个人授权」决定。
 */
export interface UserGroup {
  id: number
  name: string
  description: string
  /** 组内人数，不含已删除账号 */
  member_count: number
  created_at: string
}

/** 用户管理的列表行。不含 password_hash（后端从不返回）。 */
export interface UserView {
  id: number
  username: string
  email: string
  role: Role
  status: UserStatus
  /** null 表示未分组 */
  group_id: number | null
  /** 空串表示未分组 */
  group_name: string
  created_at: string
}

export interface UserFilter {
  keyword?: string
  role?: Role | ''
  /** 空表示默认（active + disabled）；传 ['deleted'] 才看已删除 */
  status?: UserStatus[]
  group_id?: number | null
  ungrouped?: boolean
}
