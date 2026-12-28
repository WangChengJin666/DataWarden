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
  /**
   * 默认库。语义按类型不同：
   *   - PostgreSQL：**引导库**（可空）。只用于测试连接与探库，查询用哪个
   *     database 由请求携带（见 databases 白名单与 db_name）。
   *   - MySQL / MongoDB：默认库。
   *   - Redis：不绑定 db，恒为空串。
   */
  database: string
  /**
   * PostgreSQL 的**库白名单**（迁移 0042）。
   *
   * 留空 = 自动发现实例上该账号可 CONNECT 的全部库；非空 = 只允许这些库，
   * 不再连库探测。其它类型恒为空数组。
   */
  databases?: string[]
  /** 连接目标库使用的账号 */
  username: string
  /** 仅 MongoDB：账号所在的认证库（authSource）。留空回落 admin。 */
  auth_source: string
  /**
   * 是否已设置密码。
   * 后端**永远不返回密码本身**（库里是 AES-256-GCM 密文），
   * 详情接口对 DBA 也不回显；编辑时留空即表示不修改。
   */
  /**
   * 连接高级参数，透传给驱动。
   * MongoDB：replicaSet / tls / tlsCAFile / tlsInsecure / readPreference 等
   * PostgreSQL：sslmode
   */
  options: Record<string, string>
  has_password: boolean
  /**
   * 库里存着密文、但当前主密钥解不开它（换过 DATAWARDEN_MASTER_KEY 或密文损坏）。
   *
   * 只在管理与展示路径出现：列表与编辑弹窗必须能打开，DBA 才能重填密码。
   * 执行路径（查询 / 工单 / 测试连接）遇到它会直接报错，不会拿空密码去连库。
   * 前端应醒目提示「请重新填写密码」，否则用户只会看到「账号或密码错误」。
   */
  password_undecryptable?: boolean
  created_at: string
  apply_enabled: boolean
  max_apply_days: number
  apply_scopes: ApplyScope[]
  /**
   * 免申请查询开关：true 时所有开发者无需申请即可查询该数据源，
   * 效果等同「拿到该数据源的整源授权」（含元数据、提交变更工单、结果导出）。
   * 只影响开发者，dba / superadmin 本来就免授权。
   */
  open_query: boolean
  description: string
  /**
   * 环境标签 id。
   *
   * 迁移会把存量数据源回填到内置的「未分类」，所以正常不会为空；
   * 类型上保留可空只是为了兼容手工改库的行与测试替身——
   * **判断逻辑不要依赖它一定非空**，要按 env_name 是否有值来展示。
   */
  env_id?: number
  /** 环境名，后端联表带出；空串或全空格表示未设置。列表列回落「—」，句子/弹窗里回落「未设置环境」。 */
  env_name: string
}

/** 数据源的环境标签（测试 / 预发 / 生产…），值由 DBA 自定义。 */
export interface DatasourceEnv {
  id: number
  name: string
  /**
   * 只决定下拉与列表的排序，**不参与任何校验**。
   * 平台不判断「哪个环境该先上」，别拿它当流转方向或权限判断。
   */
  sort: number
  /** 内置的「未分类」：不可改名、不可删除，但可以改排序。 */
  builtin: boolean
  /** 有多少个数据源在用（列表接口填充），删除前提示用。 */
  datasource_count: number
  created_at: string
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
  /**
   * PostgreSQL 的库白名单。留空 = 自动发现该账号可 CONNECT 的全部库；
   * 非空 = 只允许这些库。**缺省即不改**（后端按「没传就不动」处理，
   * 旧版前端 / curl 的一次 PUT 不会静默清空白名单）。
   */
  databases?: string[]
  username: string
  /**
   * 新建时必填；编辑时留空表示不修改密码。
   * 平台以 AES-256-GCM 密文保存（主密钥为必填环境变量 DATAWARDEN_MASTER_KEY），
   * **任何接口都不会回显它**——包括 DBA 的详情接口。
   */
  password?: string
  /** 仅 MongoDB：账号所在的认证库，留空表示 admin。 */
  auth_source?: string
  /** 连接高级参数，键值透传给驱动（见 Datasource.options）。 */
  options?: Record<string, string>
  apply_enabled: boolean
  max_apply_days: number
  apply_scopes: ApplyScope[]
  /**
   * 免申请查询开关。缺省时后端按 false（需要申请）处理，
   * 与加这个字段之前的行为完全一致。
   */
  open_query?: boolean
  description: string
  /**
   * 环境标签 id。新建时前端强制选一个（后端缺省会落到内置「未分类」，
   * 但那意味着「这张单以后不能按环境筛选」，等于白录）。
   */
  env_id?: number
}

export type GrantRequestStatus = 'pending' | 'approved' | 'rejected' | 'canceled'

/** 已生效的授权。与 GrantRequest 不同：这是「现在真的能查」的记录。 */
export interface GrantView {
  id: number
  user_id: number
  /** 用户登录名。用于对账号与追责，不要用它当展示名。 */
  username: string
  /**
   * 用户**当前**的姓名（联表带出）。只是展示名，不参与任何判定；
   * 空串表示老账号没有姓名来源，界面回落显示 username。
   */
  display_name?: string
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
  /** 环境名：查询页与提交页的下拉要标出来，避免把测试库当生产库查 */
  env_id?: number
  env_name: string
  /** 我在这个数据源上的授权范围（已结构化，无需再 split） */
  scopes: ScopeView[]
  /**
   * 我在这个数据源上能否把查询结果导出成 Excel。
   *
   * 后端已按数据源算好（多条授权取「或」；管理角色恒为 true），
   * 前端直接用它控制「导出 Excel」按钮的显隐，不需要自己再判断。
   */
  can_export: boolean
  /**
   * 这个数据源开了「免申请查询」开关：当前用户并没有一条授权记录，
   * 权限来自数据源自身的属性。仅用于展示标注，不参与任何判定。
   */
  open?: boolean
}

export interface GrantRequest {
  id: number
  user_id: number
  /** 申请人的登录名。用于对账号与追责，不要用它当展示名。 */
  username?: string
  /**
   * 申请人的**当前**姓名（联表带出）。只是展示名，不参与任何判定；
   * 空串表示老账号没有姓名来源，界面回落显示 username。
   * 追责口径仍是 username / user_id。
   */
  display_name?: string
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

/** 数据更新工单的状态。父单多一个 partial_failed（部分成功）；子单不会出现 rejected / canceled 之外的父单专属状态。 */
export type ChangeTicketStatus =
  | 'pending'
  | 'approved'
  | 'executing'
  | 'executed'
  | 'partial_failed'
  | 'failed'
  | 'rolled_back'
  | 'rollback_failed'
  | 'rejected'
  | 'canceled'

/**
 * 工单的一条语句（子单）：执行 / 快照 / 回滚的粒度都是它。
 *
 * 用户眼里只有一张工单；子单只在详情的「执行明细」里可见。
 */
export interface ChangeTicketItem {
  id: number
  ticket_id: number
  /** 工单内的执行顺序，从 1 起。 */
  seq: number
  sql_text: string
  /**
   * 回滚语句完全由平台自动生成（执行前采集原值 + 按主键还原），申请人不需要也无法填写。
   * rollback_source：auto 平台生成 / none 暂无（INSERT 要等执行后才知道主键）/ manual 仅历史数据。
   */
  rollback_sql: string
  rollback_source?: 'auto' | 'manual' | 'none'
  /** 为什么暂时还没有回滚语句（例如 INSERT 要等执行后读回主键）。 */
  rollback_warning?: string
  status: ChangeTicketStatus
  executed_at?: string
  exec_elapsed_ms: number
  affected_rows: number
  /** 执行失败的原文。后端保留目标库的报错信息，便于排错。 */
  exec_error?: string
  /** 执行超时 / 被取消，没拿到目标库的结果：状态是 failed，但语句可能已生效，这类子单可以回滚。 */
  exec_unknown?: boolean
  rollback_at?: string
  rollback_by?: number
  rollback_affected_rows: number
  rollback_error?: string
}

/**
 * 数据更新工单（父单）：用户眼里的那一张单子。
 *
 * 一次提交多条语句时，每条语句是 items 里的一行，按 seq 顺序执行；
 * 单语句工单也是「父 + 1 子」。审批一次、回滚一次（整单逆序）。
 * 回滚语句由平台自动生成；执行成功后 DBA 可以直接回滚（不走审批，仅一次）。
 */
export interface ChangeTicket {
  id: number
  user_id: number
  username?: string
  datasource_id: number
  datasource_name?: string
  /** 数据源类型：详情 / 审批页据此决定按 Redis 命令渲染还是原样展示 */
  datasource_type?: DatasourceType
  /** 目标数据源的环境名（后端联表带出）。空串表示未设置或已删除。 */
  env_name?: string
  /** 目标库。MySQL 是库名；PostgreSQL 是 schema；MongoDB 是库名；Redis 是 db 号。 */
  database: string
  /**
   * PostgreSQL 的目标 database（迁移 0042）。
   *
   * PG 一条连接只绑定一个 database，所以工单必须记下它。**存量工单为空**：
   * 后端执行时按「没有执行」拒绝并提示重新提交，绝不回落引导库。
   * 其它类型为空。
   */
  db_name?: string
  /** 申请人填写的变更说明（为什么改、改什么、影响范围）。早先拆成标题 + 原因两栏。 */
  description: string
  /**
   * 说明的首行，仅列表展示用（平台从 description 推导，不是用户另填的一栏）。
   * 历史工单由迁移 0017 从旧说明补齐。
   */
  title: string
  /** 用户提交的整段原文；执行的是 items[i].sql_text。 */
  sql_text: string
  status: ChangeTicketStatus
  reviewer_id?: number
  review_comment: string
  reviewed_at?: string
  /** 整单回滚的结果：rollback_affected_rows 是各子单合计。 */
  rollback_at?: string
  rollback_by?: number
  rollback_affected_rows: number
  rollback_error?: string
  created_at: string
  /**
   * 非空表示这张单是跨数据源流转来的（旧名「跨环境流转」），值是原单 id。详情页据此显示「↑ 来自 #12」。
   * 后端写这条标记与写 change_ticket_promotion 是两处，前者用于展示，
   * 后者（UNIQUE source_ticket_id）才是防重复流转的事实。
   */
  promoted_from_ticket_id?: number
  /**
   * 非空表示这张单已经流转出去了，值是流转出来的新单 id（后端反查填充）。
   *
   * 前端据此禁用「流转」按钮；后端也会以 409 拒绝重复流转，两者是
   * 「少点一次」与「点了也不会重复」的关系，缺一不可。
   */
  promoted_to_ticket_id?: number
  /** 计划执行时刻（RFC3339）。非空表示这是定时单，审批通过后由平台到点执行。 */
  scheduled_at?: string
  /**
   * 非空表示这一轮定时执行已有结论：认领成功（准备跑 / 已跑完），或确认漏跑。
   *
   * **不能**当成「正在执行」：漏跑的单也有值（MarkScheduleMissed 同样写这一列）。
   * 区分要靠 scheduled_at 是否落在 24 小时窗口内 —— 早于窗口就是漏跑，平台不会再执行。
   */
  scheduled_fired_at?: string
  /** 子单（按 seq 升序）。列表与详情都带。 */
  items: ChangeTicketItem[]
}

/** 一条子单的执行 / 回滚结果。 */
export interface ChangeItemResult {
  item_id?: number
  seq?: number
  /** 请求级失败（没抢到 / 状态不符）的项没有 status 变化，只有 error。 */
  status?: ChangeTicketStatus
  affected_rows?: number
  elapsed_ms?: number
  error?: string
  /** 语句已在目标库执行，但子单状态没写进去：刷新确认，不要立即重试（重试会再执行一次）。 */
  persist_failed?: boolean
  /** 前向执行结果未定且已落库（status 为 failed）：可以回滚。 */
  exec_unknown?: boolean
  /**
   * 回滚语句超时 / 被取消（status 为 rollback_failed）：撤回可能已生效也可能没有。
   * 它不是「给回滚入口」，而是「再次回滚前先到目标库核实」。
   */
  rollback_unknown?: boolean
  /** 这一条被跳过（已执行 / 已回滚 / 未生效过），没有实际处理。 */
  skipped?: boolean
  /**
   * 这一行是「执行失败后平台自动回滚」的结果，不是申请人点的整单回滚：
   * 同一条 seq 会同时有执行行与自动回滚行。
   */
  auto_rollback?: boolean
}

/** 审批 / 执行 / 回滚接口的返回：整张工单的结果。 */
export interface ChangeTicketResult {
  ticket_id: number
  /** 操作之后父单的最终状态（deferred 时为 approved）。 */
  status?: ChangeTicketStatus
  /** true 表示遇到失败停下来了，后面的语句没有处理。 */
  stopped: boolean
  message: string
  /** 执行按 seq 升序，回滚按 seq 降序。 */
  results: ChangeItemResult[]
  /** 各子单影响行数合计。 */
  affected_rows?: number
  /** 父单状态没有记上：刷新确认，不要立即重试。 */
  persist_failed?: boolean
  /** 有一条子单的回滚结果未定：再次回滚前先到目标库核实。 */
  rollback_unknown?: boolean
  /** 执行失败后平台自动回滚了此前已生效的语句（results 里带 auto_rollback 的行）。 */
  auto_rollback?: boolean
  /** 审批已生效但本次没有执行（工单被占）：status 为 approved，原因在 error 里。 */
  deferred?: boolean
  error?: string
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

// ---------- 钉钉扫码登录 ----------

/**
 * GET /auth/dingtalk/config 的响应（公开接口，此时还没有身份）。
 *
 * 未启用时**只有** `enabled: false`，其余字段都不存在——所以除 enabled 外
 * 一律可选，调用方必须先判 enabled 再用 authorize_url。
 *
 * `state` 是一次性的（库里存 5 分钟、回调时即删），所以不能在页面挂载时
 * 取一次就放着：用户隔几分钟再点「扫码登录」必然拿到失效的 state。
 * 正确用法是**点击那一刻**才调这个接口拿新 state。
 */
export interface DingTalkLoginConfig {
  enabled: boolean
  authorize_url?: string
  state?: string
}

/** POST /auth/dingtalk/login 的响应。 */
export interface DingTalkLoginResponse {
  token: string
  /** 平台账号名（钉钉手机号）。扫码登录时用户没输过用户名，只能由后端给。 */
  username: string
  role: Role
  /** 钉钉建出来的账号还没设过密码：登录后要引导设置，否则只能用钉钉登录。 */
  need_set_password: boolean
}

/**
 * 钉钉登录配置（仅超管可读写）。
 *
 * 与 NotifyConfig 同一套约定：**不含凭据值**。app_key / app_secret 只在保存时
 * 提交，后端永不回显，页面上的输入框永远是空的，留空表示「不修改」。
 */
export interface DingTalkLoginSettings {
  enabled: boolean
  /** 钉钉回调地址。不是秘密，页面上回显着。 */
  redirect_uri: string
  sync_enabled: boolean
  /** 每天几点同步离职状态，0-23。 */
  sync_hour: number
  has_app_key: boolean
  has_app_secret: boolean
  /** 已启用且凭据齐全——此刻真的能扫码登录。 */
  active: boolean
  last_sync_at?: string
  /** 上次成功同步时的在职人数。名单骤降一半以内才会真的执行停用。 */
  last_sync_count: number
  /**
   * 「骤降一半」这条 fail-safe 的判据已失效（last_sync_at 有值而人数 <= 0）。
   * 此时同步会**一直**被拒，页面必须给出「重置同步基线」这个出口。
   */
  baseline_broken: boolean
  /**
   * 后台是否还有一轮同步在跑。
   *
   * 手动同步用的是后端独立 ctx，前端超时断开并不会取消它。没有这个字段，
   * 第二个管理员只会拿到 409「已有同步正在进行」，而他看到的界面是「没在跑」。
   */
  sync_running: boolean
  /** 正在跑的那一轮的起始时间（仅 sync_running 为真时有值）。 */
  sync_started_at?: string
  /**
   * sync_running 的那个 true 是不是**基线重置**占着锁（重置与同步共用一把锁）。
   *
   * 两者对按钮的禁用效果一样，但给管理员的指引不同：说成「正在执行一次离职同步」
   * 会让他去审计日志里找一条根本不存在的同步记录。
   */
  reset_running: boolean
  /** 配置行被手工删掉时后端不返回这个字段（omitempty）。 */
  updated_at?: string
}

/** PUT /dingtalk-login/settings 的请求体。凭据留空 = 不修改。 */
export interface DingTalkLoginSettingsInput {
  enabled: boolean
  app_key?: string
  app_secret?: string
  /** 总是传字符串，空串表示清空（它不是秘密，页面上回显着）。 */
  redirect_uri: string
  sync_enabled: boolean
  sync_hour: number
  /** true = 清空凭据并关闭扫码登录。 */
  clear?: boolean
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
  /** 这次查询实际落在的 db 号（后端回填），结果卡片据此标明数据来自哪个库 */
  db?: number
}

/**
 * 工单「界面编辑值」的取值结果（POST /redis/key/preview）。
 *
 * 与 RedisKeyValue 的区别：多出 exists / ttl_ms / element_count 三个判定值。
 * ttl_ms 不复用 RedisKeyValue.ttl（秒）：秒级 0 无法区分「马上过期」与「永不过期」。
 */
export interface RedisKeyPreview {
  /** 这次取值实际落在的 db 号（后端回填），界面据此标明数据来自哪个库 */
  db: number
  key: string
  /** false 表示 key 不存在，界面切到「新建」模式 */
  exists: boolean
  type: string
  value?: string
  fields?: Record<string, string>
  /** list / set 为元素；zset 为 `member:score`（按最后一个冒号切） */
  items?: string[]
  /** 仅 string 类型：text / binary / hyperloglog */
  encoding?: string
  /** 二进制内容的十六进制预览 */
  hex?: string
  /** 二进制内容的原始字节数 */
  size?: number
  /**
   * >0 剩余毫秒、-1 永不过期、-2 key 不存在、**-3 没读到（PTTL 失败）**。
   * -3 与 -1 必须分开：前者是读失败，界面不能显示成「永不过期」，
   * 改值时也要保守地用 KEEPTTL（否则会把真实的过期时间清掉）。
   */
  ttl_ms: number
  /**
   * 元素总数。list/set/zset 走 LLEN/SCARD/ZCARD，不受 1000 截断影响。
   * **-1 表示未知**（计数命令失败）——不是 0，界面要区分「空集合」与「读不到」。
   */
  element_count: number
  /** 非空表示这个 key 存在但类型改不了（stream / geo 等）。不是错误，界面据此引导用户切到命令模式 */
  unsupported_type?: string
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
  /** 展示用姓名。空串表示没有姓名来源，界面回落显示 username。 */
  display_name: string
  email: string
  role: Role
  status: UserStatus
  /** null 表示未分组 */
  group_id: number | null
  /** 空串表示未分组 */
  group_name: string
  created_at: string
}

/** 当前登录者（GET /me）。姓名会随后台修改而变，所以现查现用。 */
export interface MeProfile {
  id: number
  username: string
  /** 展示用姓名，空串表示没有。 */
  display_name: string
  // 刻意没有 role：鉴权在后端每一处判定里，菜单按登录时写进本地会话的角色渲染。
  // 在这里再给一个「库里当前角色」会造出第二个口径，而它与 token 里的角色
  // 可能不同（超管刚把人降级），看不出哪个才是菜单该用的。
}

export interface UserFilter {
  keyword?: string
  role?: Role | ''
  /** 空表示默认（active + disabled）；传 ['deleted'] 才看已删除 */
  status?: UserStatus[]
  group_id?: number | null
  ungrouped?: boolean
}

/**
 * 消息通知配置（仅超管可读写）。
 *
 * **不含凭据值**：webhook 与加签密钥只在保存时提交，后端永不回显。
 * 因此 has_webhook / has_secret 是「是否已配置」的标志，
 * 页面上的输入框永远是空的，留空表示「不修改」。
 */
export interface NotifyConfig {
  enabled: boolean
  /** 平台对外地址，用于拼通知里的跳转链接。不是凭据，可以回显。 */
  base_url: string
  has_webhook: boolean
  has_secret: boolean
  /** 已启用且凭据齐全——此刻真的会发送。 */
  active: boolean
  updated_at?: string
}

/**
 * 一条审计日志（仅超管可读）。
 *
 * detail 是后端写入时自己决定的自由结构（各 action 内容不同），
 * 这里保持 unknown 而不是具体接口：给了具体类型就等于承诺了
 * 「所有 action 的 detail 都长这样」，而实际上它就是给人看的上下文。
 */
export interface AuditLogEntry {
  id: number
  actor_id: number
  actor_name: string
  /**
   * 操作人**当前**的姓名（列表联表带出，仅供辨认）。
   *
   * actor_name 是写入那一刻的 username 快照、永不变化；这里会随后续改名而变，
   * 账号被删后为空。追责只认 actor_name。
   */
  actor_display_name: string
  /** 操作当时的角色。空串表示历史记录（迁移 0021 之前写入）。 */
  actor_role: Role | ''
  /** 动作名，形如 change.execute / query.execute / user.update */
  action: string
  /** 对象标识，形如 datasource:3 / user:7 / notify:1 / system */
  object: string
  /** 对象类型（datasource / user / group / ticket / notify / system），历史记录为空 */
  object_type: string
  /** 对象编号，0 表示无编号或历史记录 */
  object_id: number
  /** 主体名快照（数据源名 / 用户名），对象改名或删除后仍然保留 */
  subject: string
  /**
   * 写入时生成的一句话描述（如「工单 #42 · 库 shop · 影响 3 行」）。
   * 空串表示是迁移前的历史记录，需要前端按 action + detail 现算。
   */
  summary: string
  detail: Record<string, unknown> | null
  ip: string
  user_agent: string
  created_at: string
}

/** 审计日志的一页。total 是符合条件的总数，用于分页器。 */
export interface AuditLogPage {
  items: AuditLogEntry[]
  total: number
  /** 服务端实际生效的页大小：可能被上限裁剪，以它为准算页码 */
  limit: number
  offset: number
  /**
   * 数据源 id → 名称，随每页一起下发。
   *
   * 用来把 object 里的 `datasource:14` 显示成「数据源 #14（订单库）」。
   * 查不到的 id 表示数据源已被删除——那是要看见的历史，不该藏起来。
   */
  datasource_names: Record<number, string>
}

/** 审计日志的查询条件，空字段表示不限。 */
export interface AuditLogFilter {
  action?: string
  actor?: string
  /**
   * 对象条件，三种写法：
   * - `datasource:14` —— 精确到编号
   * - `datasource:`    —— 该类型下全部对象（前缀）
   * - `订单库`         —— 按主体名 / detail 文本包含匹配
   */
  object?: string
  /** 来源入口：web（网页）/ mcp（AI 客户端）。取 detail.source，精确匹配。 */
  source?: 'web' | 'mcp'
  /** 结果维度：success / failed / denied（按动作名后缀归类，服务端判定）。 */
  result?: 'success' | 'failed' | 'denied'
  keyword?: string
  /** 来源 IP 前缀匹配（IPv6 含冒号、IPv4 含点均可，也接受完整值）。 */
  ip?: string
  /** RFC3339，含端点 */
  since?: string
  /** RFC3339，不含端点 */
  until?: string
  limit?: number
  offset?: number
}

// ---------- 个人访问令牌（AI 客户端 / 脚本用） ----------

/** 令牌的元数据。**不含明文与哈希**：明文只在创建响应里出现一次。 */
export interface AccessToken {
  id: number
  user_id: number
  name: string
  /** 明文前 8 位，仅用于辨认 */
  prefix: string
  created_at: string
  last_used_at: string | null
  expires_at: string
  /** 被管理员禁用的时间。非空 = 本人不能用了，但行还在，管理员可再启用。 */
  disabled_at: string | null
  /** 删除时间。删除是物理删除，正常查不到这类行；保留字段只为兼容旧数据。 */
  deleted_at: string | null
  /** 旧版「撤销」列，存量数据可能非空，展示层当作「已删除」。 */
  revoked_at: string | null
  /** 仅全平台列表（/admin/tokens）返回：归属人登录名，用于对账号与追责。 */
  username?: string
  /**
   * 仅全平台列表返回：归属人**当前**的姓名（联表带出）。只是展示名，不参与任何判定；
   * 空串 / 缺省表示老账号没有姓名来源，界面回落显示 username。
   */
  display_name?: string
}

/** 创建令牌的响应。token 字段此后永远拿不到，必须当场提示用户保存。 */
export interface CreatedAccessToken {
  id: number
  name: string
  prefix: string
  token: string
  expires_at: string
}

/** 一处语句校验问题。severity 为 error 时不能提交 / 执行。 */
export interface SqlValidateIssue {
  /** 第几条语句（从 0 起），前端按它定位到对应的语句块 */
  index: number
  severity: 'error' | 'warning'
  /** 给用户看的中文说明 */
  message: string
  /** 数据库原文（连库校验失败时），比 message 更具体 */
  detail?: string
  /** 问题在该条语句里的字节偏移；-1 表示没有具体位置 */
  offset: number
}

/** POST /sql/validate 的响应。 */
export interface SqlValidateResult {
  issues: SqlValidateIssue[]
  /**
   * 是否真的做了连库校验。
   *
   * false 时只有本地检查的结论，提示文案必须区分开：
   * 「校验通过」与「基础检查通过（数据库校验未执行）」对用户的承诺不同。
   */
  probed: boolean
  /** 没做连库校验的原因，probed 为 false 时有值 */
  probed_reason?: string
}
