package model

import (
	"encoding/json"
	"errors"
	"time"
)

// Role 是用户角色。审批权限绑定在 dba 上，不引入独立流程引擎。
type Role string

const (
	RoleDeveloper  Role = "developer"
	RoleDBA        Role = "dba"
	RoleSuperAdmin Role = "superadmin"
)

// IsPrivileged 判断该角色是否属于「平台管理侧」，即是否需要走授权申请流程。
//
// dba / superadmin 不参与授权：他们本身负责审批与回收授权，
// 再让他们给自己申请一条授权才能查数据，是把审批人放进了被审批的位置——
// 实际操作中只能靠「先批自己一条」绕过，等于流程空转。
//
// 所有判断「是不是管理角色」的地方都应该调这个函数，而不是各自
// 再写一遍 role == "dba" || role == "superadmin"：
// 漏写一处就会出现「下拉框看得到全量数据源、执行时却 403」
// 这种前后不一致的现象，而且很难从界面现象倒推出是哪个环节漏了。
func (r Role) IsPrivileged() bool {
	return r == RoleDBA || r == RoleSuperAdmin
}

// Valid 判断角色值是否属于内置角色。
//
// 账号管理接口必须用它校验入参：role 会直接进 SyncRoles 生成 g 段绑定，
// 接受任意字符串就可能出现一个叫 "*" 或空串的角色。空串在 SyncRoles 里
// 会被跳过（表现为「设了角色却没有权限」），而 "*" 之类的值会安静地留在
// 策略表里，排查时没人会想到去看一个不存在的角色名。
func (r Role) Valid() bool {
	switch r {
	case RoleDeveloper, RoleDBA, RoleSuperAdmin:
		return true
	}
	return false
}

// MaxDisplayNameLen 是展示名的长度上限（按 rune）。
//
// 后端两处共用同一份：账号管理接口超过就 400；钉钉建号时超长则截断
// （钉钉侧的昵称不由我们控制，拒掉登录比截断更糟）。
const MaxDisplayNameLen = 64

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	// DisplayName 是展示用的姓名，不参与登录与鉴权。
	// 空串表示没有姓名来源（老账号），界面回落显示 Username。
	DisplayName  string     `json:"display_name"`
	Email        string     `json:"email"`
	PasswordHash string     `json:"-"` // 绝不序列化到响应
	Role         Role       `json:"role"`
	Status       UserStatus `json:"status"`
	// GroupID 为 nil 表示未分组。用指针而不是 0：
	// 0 会被当成「组 id 是 0」这种不存在的组，而 nil 明确表示「没有归属」。
	GroupID   *int64    `json:"group_id"`
	CreatedAt time.Time `json:"created_at"`
}

// UserStatus 是账号状态。用字符串类型而不是裸 string，
// 是为了让「哪些值是合法的」有一个统一入口，不必在每个 handler 里重复 switch。
type UserStatus string

const (
	StatusActive   UserStatus = "active"
	StatusDisabled UserStatus = "disabled"
	// StatusDeleted 是逻辑删除标记：行保留、授权与单据保留、用户名被改写。
	//
	// 为什么用 status 的一个取值，而不是新增 deleted_at 列：
	// 除了登录链路，所有身份查询（AllRoles、List、Get）都写成
	// status = 'active' 或显式指定状态集合，新增一个取值天然被排除。
	// 若新增独立列，每条查询都要补 deleted_at IS NULL，漏一处就是
	// 「已删账号还能登录、还能查数据」，而且不会有任何报错提示。
	//
	// 登录的 FindByUsername 是例外：它要区分「用户不存在」与「账号已停用」，
	// 因此改为按用户名查、再判断状态是否 active，不再依赖 SQL 过滤。
	StatusDeleted UserStatus = "deleted"
)

// Valid 判断状态值是否合法（含 deleted，用于读取侧校验）。
func (s UserStatus) Valid() bool {
	switch s {
	case StatusActive, StatusDisabled, StatusDeleted:
		return true
	}
	return false
}

// Assignable 判断该状态能否由「新建用户」或「修改状态」接口写入。
//
// deleted 只能由删除接口产生：如果允许调用方直接设成 deleted，
// 「删除」就退化成一个名字很吓人的停用，而它其实还改写了用户名、不可恢复。
func (s UserStatus) Assignable() bool {
	return s == StatusActive || s == StatusDisabled
}

// UserGroup 是用户所属的组，语义等同部门。
//
// 组只做归类，不承载任何数据权限：授权仍由「用户角色 + 个人授权」决定。
// 若哪天要在组上挂授权，必须同时改 querysvc 的鉴权与 SyncGrants，
// 否则会出现「组里加人却不生效」的静默错误。
type UserGroup struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// MemberCount 是该组下的用户数（含已停用，不含已删除）。
	// 列表页要显示「几人」，单独发一个计数请求会变成 N+1。
	MemberCount int       `json:"member_count"`
	CreatedAt   time.Time `json:"created_at"`
}

// UserView 是用户管理的列表 / 详情视图：在 User 之上补组名。
//
// 不直接复用 User：User 是登录链路用的模型，给它塞联表结果会让
// 「登录时多查一次组」这种无意义的开销渗进去。列表还要展示组名，
// 只有 group_id 没法用。
type UserView struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	// DisplayName 是展示用姓名，空串表示没有（界面回落显示 Username）。
	DisplayName string     `json:"display_name"`
	Email       string     `json:"email"`
	Role        Role       `json:"role"`
	Status      UserStatus `json:"status"`
	GroupID     *int64     `json:"group_id"`
	GroupName   string     `json:"group_name"`
	CreatedAt   time.Time  `json:"created_at"`
}

// DatasourceType 决定用哪个 Adapter 实现。
type DatasourceType string

const (
	TypeMySQL      DatasourceType = "mysql"
	TypePostgreSQL DatasourceType = "postgresql"
	TypeRedis      DatasourceType = "redis"
	TypeMongoDB    DatasourceType = "mongodb"
)

// DatasourceEnv 是数据源的环境标签（测试 / 预发 / 生产…），值由 DBA 自定义。
//
// Sort 只决定下拉与列表里的排序，**不参与任何校验**：流转目标由操作人自选，
// 平台不判断「哪个环境更该先上」。把它当权限或流程判断用是**错的**——
// 它只是一个可改的显示序号。
type DatasourceEnv struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Sort    int    `json:"sort"`
	Builtin bool   `json:"builtin"`
	// DatasourceCount 只在列表接口填充（删除前提示「还有 N 个数据源在用」）。
	DatasourceCount int       `json:"datasource_count"`
	CreatedAt       time.Time `json:"created_at"`
}

// ChangeTicketPromotion 是一次跨数据源流转（旧名「跨环境流转」）的记录。
//
// 一张工单只能被流转一次（source_ticket_id UNIQUE）。这个唯一约束是防重复
// 流转的**唯一事实**：先查再插有竞态窗口，两个人同时点（或一个人双击），
// 两次都会查到「没流转过」，然后建出两张相同的生产单。
type ChangeTicketPromotion struct {
	ID             int64  `json:"id"`
	SourceTicketID int64  `json:"source_ticket_id"`
	TargetTicketID int64  `json:"target_ticket_id"`
	FromEnvID      *int64 `json:"from_env_id"`
	ToEnvID        *int64 `json:"to_env_id"`
	// FromEnvName / ToEnvName 是环境名快照：环境后来被改名（测试 → QA）时，
	// 历史流转记录仍应保留「当时是从哪到哪」，与审计的 ActorRole 同一口径。
	FromEnvName    string    `json:"from_env_name"`
	ToEnvName      string    `json:"to_env_name"`
	PromotedBy     int64     `json:"promoted_by"`
	PromotedByName string    `json:"promoted_by_name,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// ApplyScope 是数据源允许申请的一个库表范围。
//
// 已废弃（仅作结构保留）：数据源不再配置「允许申请的库表范围」，
// 登记时不填范围 = 该数据源下的库/表都可以申请。授权粒度是
// 「数据源 + 库」（Casbin object ds:<id>:<库>:*），表不参与鉴权，
// 逐库逐表的白名单既没人维护，也给不出比库级鉴权更强的保证。
//
// 前端与申请校验都已不再读写它；留着类型是为了不让旧接口
// 字段变成编译错误，新增代码不要再引用。
type ApplyScope struct {
	Database string   `json:"database"`
	Tables   []string `json:"tables"` // 为空表示该库下全部表
}

type Datasource struct {
	ID       int64          `json:"id"`
	Name     string         `json:"name"`
	Type     DatasourceType `json:"type"`
	Host string `json:"host"`
	Port int    `json:"port"`
	// Database 的语义按数据源类型而不同：
	//   - PostgreSQL：**引导库**，可空（留空时 adapter 用 postgres）。只用于
	//     测试连接与探库——pg_database 是共享目录，连上任意一个库就能列出实例
	//     上全部库——**不参与查询语义**，查询用哪个 database 由请求携带。
	//   - MySQL：默认库，可空。留空即「连接但不选库」，语句里写 db.table。
	//   - MongoDB：默认库，必填。
	//   - Redis：不绑定 db，一律存空串，db 号在查询 / 导出 / 工单时指定。
	Database string `json:"database"`

	// Databases 是 PostgreSQL 的**库白名单**（迁移 0042）。
	//
	// 留空 = 自动发现实例上该账号可 CONNECT 的全部库
	//（pg_database + has_database_privilege(..., 'CONNECT')）；
	// 非空 = 只允许这些库，不再连库探测。
	//
	// 其它数据源类型忽略此字段（恒为空）。
	Databases []string `json:"databases"`

	// EnvID 是环境标签的 id。迁移后不应为 nil（存量回填到「未分类」），
	// 允许 nil 只是为了兼容手工改库的行与测试替身——判定逻辑**不能**依赖它非空。
	EnvID *int64 `json:"env_id"`
	// EnvName 是联表取出的环境名，非表字段。为空表示该数据源没有环境标签
	// （新建时允许不选）。后端在说明书 / 通知正文里必须回落（httpapi 的
	// envDisplayName 给「未设置环境」）——**不要**把空串直接拼进「从「」流转而来」。
	// 前端有两种展示：列表列里回落到「—」（列宽有限，占位符足够），
	// 句子/弹窗里回落到「未设置环境」（那里说“—”读不通）。
	EnvName string `json:"env_name"`

	// 连接目标库使用的账号。每个数据源独立配置，便于按库分配最小权限账号。
	Username string `json:"username"`
	// AuthSource 仅 MongoDB 使用：账号所在的认证库。
	//
	// MongoDB 的账号归属于某个库：建在 admin 的是全局管理员，
	// 建在业务库的只对该库有效。连接时用错认证库会直接报 AuthenticationFailed，
	// 表现为「密码错误」，极难自查，所以必须显式配置。
	// 留空表示与 Database 相同（mongosh 的默认行为）。
	AuthSource string `json:"auth_source"`
	// Password 是**解密后**的明文密码，只在进程内存里存在，
	// 交给驱动去连目标库。库里存的是 password_enc 列的 AES-256-GCM 密文
	// （见 internal/secret 与迁移 0041），加解密收口在 store 层。
	//
	// 安全边界：加密防得住元数据库被只读访问 / 备份泄露 / 拖库；
	// 防不住拿到服务器进程权限的人（主密钥与数据库同机，内存里有明文）。
	//
	// 本字段永不序列化（json:"-"）：**任何接口都不吐密码**，
	// 包括 DBA 的详情接口——回显明文会让它经浏览器与网络再走一趟，
	// 把「库里是密文」这点收益又还回去一半。前端编辑时留空即表示不修改。
	Password string `json:"-"`

	// Options 是连接高级参数，透传给驱动（由 adapter 做白名单校验）。
	//
	// MongoDB：replicaSet / tls / tlsCAFile / tlsInsecure / readPreference /
	//          directConnection / authMechanism / appName
	// PostgreSQL：sslmode（云实例基本强制 require）
	//
	// 用 map 而不是一组固定字段：不同库支持的参数差异大，穷举字段会让结构膨胀，
	// 而且每加一个参数都要改迁移。落 JSONB 后扩展不需要动表结构。
	Options map[string]string `json:"options"`

	CreatedAt time.Time `json:"created_at"`

	// 可申请配置。管理员决定该数据源是否对开发者开放申请。
	ApplyEnabled bool         `json:"apply_enabled"`
	MaxApplyDays int          `json:"max_apply_days"`
	ApplyScopes  []ApplyScope `json:"apply_scopes"`
	Description  string       `json:"description"`

	// OpenQuery 是「免申请查询」开关（迁移 0040）。
	//
	// true 时所有 developer 无需申请即可查询该数据源，效果与拿到该数据源的
	// 整源授权完全等价（查询 / 元数据 / 提交变更工单 / 结果导出都放行）。
	//
	// 它**不写 grant_record**：授权表仍然只记录「审批通过」这一种来源。
	// 实现上落成一条按 developer 角色授予的 Casbin 策略
	// （authz.OpenDatasourcePolicy），因此与普通授权在判定层走同一条路径，
	// 不存在第二套事实；开关关掉后策略不再生成，立即失效。
	//
	// 只影响 developer：dba / superadmin 本来就靠内置策略免授权。
	OpenQuery bool `json:"open_query"`
	// HasPassword 供前端判断是否已设置密码。它按**存储形态**判定
	// （密文列或遗留明文列非空），不是按解密结果——见 store.scanDatasource。
	HasPassword bool `json:"has_password"`

	// PasswordUndecryptable 表示库里存着密文、但当前主密钥解不开它
	// （换错密钥 / 密文被篡改）。
	//
	// **只出现在管理与展示路径**（列表、详情、编辑前置读）：这些路径必须能
	// 打开，否则 DBA 连「在界面上重填密码」这条自救路径都走不到——
	// 一次误换 DATAWARDEN_MASTER_KEY 就会让所有数据源永久不可用。
	//
	// **执行路径**（查询 / 工单 / 测试连接 / MCP）仍然硬报错，
	// 绝不拿空密码去连目标库——那会表现为「账号或密码错误」。
	PasswordUndecryptable bool `json:"password_undecryptable,omitempty"`
}

// AllowsDatabase 判断 PostgreSQL 的库白名单（Databases，迁移 0042）是否放行 db。
//
// 留空白名单 = 自动发现 = 全部放行：真正的限制来自 PG 账号自身的 CONNECT 权限
// 与平台的 Casbin 授权，白名单不重复设卡。
//
// 非空白名单 = 只放行列表里的库，多一个都不行。这是 DBA 主动收窄的口子，
// **不能**因为「账号本来就能连上」而绕过——那正是白名单想防的事：
// 一个为了查 A 库而配的账号，实例上还能连 B 库（工资库、人事库）。
//
// 只对 PostgreSQL 有意义：其它类型没有 database 这一层的白名单，一律返回 true。
func (d *Datasource) AllowsDatabase(db string) bool {
	if d.Type != TypePostgreSQL || len(d.Databases) == 0 {
		return true
	}
	for _, name := range d.Databases {
		if name == db {
			return true
		}
	}
	return false
}

// Grant 是生效中的数据源查询授权。Casbin 策略由此表重新生成。
//
// Scope 现取值两种：authz.ScopeAllDatabases（"*"，整个数据源，
// 申请审批通过后落这种）以及历史的 "<库>:*"（改口径前审批产生的）。
// 两者都能被 NormalizeScope 归一，鉴权侧不需要感知差异。
type Grant struct {
	ID           int64  `json:"id"`
	UserID       int64  `json:"user_id"`
	DatasourceID int64  `json:"datasource_id"`
	Scope        string `json:"scope"`
	Action       string `json:"action"` // 目前只支持 read
	// CanExport 表示这条授权是否允许把查询结果导出成 Excel。
	//
	// 它跟着「单条授权」走，而不是跟着用户或组走：同一个人完全可能
	// A 数据源批了导出、B 数据源没批，那是两次独立审批各自的决定。
	// 导出**不进 Casbin**（act 段只有 read），判定在 httpapi 的导出接口；
	// 理由见迁移 0010 的注释。
	CanExport bool       `json:"can_export"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

// GrantView 是授权的展示形态：在 Grant 基础上补上用户名与数据源名。
//
// 管理页要回答「现在谁能查哪个库」，只有 user_id / datasource_id 没法用，
// 所以单独建一个视图结构，而不是给 Grant 加可选字段——
// Grant 是落库模型，不该为了前端展示塞入联表结果。
type GrantView struct {
	ID       int64  `json:"id"`
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
	// DisplayName 是该用户**当前**的姓名，由列表联表带出，仅供辨认。
	//
	// 口径同 GrantRequest.DisplayName / AuditLog.ActorDisplayName：登录名
	// 才是对账号与追责的依据；姓名只是让人认得出号码式的登录名。
	// 空串表示老账号没有姓名来源，前端回落显示 Username。
	DisplayName    string `json:"display_name,omitempty"`
	DatasourceID   int64  `json:"datasource_id"`
	DatasourceName string `json:"datasource_name"`
	Scope          string `json:"scope"`
	Action         string `json:"action"`
	// CanExport 见 Grant.CanExport：该用户在这个数据源上能否导出查询结果。
	CanExport bool      `json:"can_export"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// ScopeView 是授权范围的结构化形态，供前端直接渲染权限提示。
//
// 为什么不在 DatasourceBrief 里直接放原始 scope 字符串：
// 原始形态有 "*"、"shop"、"shop:*"、"shop:orders,users" 几种写法，
// 前端要自己解析才能显示出「整个数据源 / 整个 shop 库 / 指定表」——
// 一旦解析逻辑写错，就会重演「整库授权显示成一张叫 * 的表」那类问题。
// 后端已经知道语义，就在这里一次性拆好。
type ScopeView struct {
	// Database 为 "*" 表示**整个数据源**（所有库、所有表），
	// 对应审批通过时落的 scope。其它取值都是具体的库名。
	Database string `json:"database"`
	// Tables 为 nil（或空数组）表示**整库授权**，与 "shop"、"shop:*" 两种写法等价。
	//
	// 这个 nil 语义是整个链路共用的隐式约定：
	//   store.parseScopes 合并同库多条授权时用它判断整库
	//   httpapi.splitScope 拆分时也依赖它
	//   httpapi.tablesFor 据此决定「走 ListTables 列全表」还是「只列授权表」
	// 因此绝不能把 nil 改成 ["*"]，否则界面上会多出一项叫 "*" 的表，
	// 且「整库」与「指定表清单」两种语义会被混在一起。
	Tables []string `json:"tables"`
}

// DatasourceBrief 是给「可查询的数据源」下拉用的精简视图。
//
// 为什么不能直接复用 Datasource：完整结构里有 host、port、username——
// 这些是内网拓扑与账号信息，只该给管理员看。开发者只需要知道
// 「哪个数据源我可以查、能查哪些库表」，所以单独定义一个不含敏感字段的结构。
type DatasourceBrief struct {
	ID          int64          `json:"id"`
	Name        string         `json:"name"`
	Type        DatasourceType `json:"type"`
	Description string         `json:"description"`

	// EnvID / EnvName 用于在提交页与查询页的下拉里标出环境。
	EnvID   *int64 `json:"env_id"`
	EnvName string `json:"env_name"`

	// Database 是数据源配置的默认库，用于帮用户预填查询表单。
	// 对 Redis 而言它是 db 号。
	Database string `json:"database"`
	// Scopes 是该用户在这个数据源上的授权范围（已结构化）。
	Scopes []ScopeView `json:"scopes"`
	// CanExport 只是**展示层的提示**：这个数据源上是否存在「批了导出」的授权。
	//
	// 放在这里是为了让查询页能提前把按钮藏起来，不必让用户点一次
	// 才收到 403。但它**不是授权判定**，真正的闸门是
	// store.CanExportDatabase（按库逐条匹配）。
	//
	// 两者为什么必须分开：一个数据源下有 shop、crm 两个库，
	// shop 那条批了导出、crm 那条没批，按数据源聚合只能得到 true，
	// 拿它放行就等于把 shop 的许可借给了 crm。这个字段只回答
	// "要不要显示按钮"，用户切到 crm 后点导出，后端会按库拒绝。
	//
	// 取值口径：
	//   - 开发者：该数据源上存在任一生效且 can_export=true 的授权（取「或」）；
	//   - 管理角色（dba / superadmin）恒为 true，与免授权查询同一口径。
	CanExport bool `json:"can_export"`
	// Open 标注这个数据源是「免申请查询」开关打开的（迁移 0040），
	// 即当前用户并没有一条 grant_record，权限来自数据源自身的属性。
	//
	// 只用于展示（查询页下拉标注「免授权」），**不参与任何判定**：
	// 真正的放行仍然由 Casbin 策略与导出闸门决定。
	Open bool `json:"open"`
}

// AuditLog 是一条审计记录。
//
// 字段分两代：Action / Object / Detail 是最初的形态（Detail 是自由结构，
// Object 是 "datasource:14" 这种字符串）；迁移 0021 起新增
// ActorRole / ObjectType / ObjectID / Subject / Summary——
// 让记录能按「对象」精确筛选、并且写库时就带上一句人话，
// 不必依赖前端从 Detail 里现捞。两代字段并存，历史记录的新列为空。
type AuditLog struct {
	ID        int64  `json:"id"`
	ActorID   int64  `json:"actor_id"`
	ActorName string `json:"actor_name"`
	// ActorDisplayName 是操作人**当前**的姓名，由列表联表带出，仅供辨认。
	//
	// 与 ActorName 的区别是口径：ActorName 是写入那一刻的 username 快照，
	// 永不随后续变化；这里取的是现在的姓名，账号改名后会跟着变。
	//
	// ⚠ 账号被**软删除**后并不会变空：SoftDelete 不清 display_name，
	// 而列表的 LEFT JOIN 也不按 status 过滤，所以已删账号仍会带出删除前的姓名。
	// 只有行真的不在了（物理删除、或 actor_id 指向一个从不存在的账号）才是空串。
	// 审计的「谁做的」仍然只认 ActorName，姓名只是让人认得出号码式的登录名。
	ActorDisplayName string `json:"actor_display_name"`
	// ActorRole 是操作**当时**的角色，不随账号后续改角色而变。
	ActorRole string `json:"actor_role"`
	Action    string `json:"action"`
	Object    string `json:"object"`
	// ObjectType / ObjectID 是 Object 的结构化拆分（datasource / user / ticket…）。
	// 历史记录为空，前端据此回退到解析 Object 字符串。
	ObjectType string `json:"object_type"`
	ObjectID   int64  `json:"object_id"`
	// Subject 是主体名快照（数据源名 / 用户名 / 工单号）。
	Subject string `json:"subject"`
	// Summary 是写入时生成的一句话描述。为空表示是迁移前的历史记录。
	Summary   string    `json:"summary"`
	// Detail 必须是 json.RawMessage，**不能**是 []byte。
	//
	// Go 的 encoding/json 会把 []byte 序列化成 **base64 字符串**，前端拿到的
	// 是 "eyJzcWwiOiJzZWxlY3QgMSJ9" 而不是对象——于是 `detail.sql` 之类全部
	// 取不到值，审计页的「语句 / 条件」列、摘要回退与详情面板会一起静默失效
	// （表现为整列显示「—」、展开行说「这条记录没有附加详情」）。
	//
	// RawMessage 原样输出 JSON，pgx 扫 jsonb 同样可用。
	Detail    json.RawMessage `json:"detail"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"user_agent"`
	CreatedAt time.Time `json:"created_at"`
}

// GrantRequestStatus 是申请单状态。
type GrantRequestStatus string

const (
	RequestPending  GrantRequestStatus = "pending"
	RequestApproved GrantRequestStatus = "approved"
	RequestRejected GrantRequestStatus = "rejected"
	RequestCanceled GrantRequestStatus = "canceled"
)

// GrantRequest 是开发者提交的数据源授权申请。
// 审批通过后生成一条 Grant（生效授权），并在本记录上回填 grant_id。
//
// Scope 不再由申请人填写：申请粒度就是数据源本身，
// 落库固定为 authz.ScopeAllDatabases（整个数据源的库与表）。
type GrantRequest struct {
	ID     int64  `json:"id"`
	UserID int64  `json:"user_id"`
	// Username 是申请人的登录名，用于对账号与追责。
	Username string `json:"username,omitempty"` // 列表展示用，非表字段
	// DisplayName 是申请人的**当前**姓名，由列表联表带出，仅供辨认。
	//
	// 口径同 AuditLog.ActorDisplayName：登录名用于对账号/追责，
	// 姓名只是让人认得出号码式的登录名。空串表示老账号没有姓名来源，
	// 前端回落显示 Username；**不要**拿它参与任何判定。
	DisplayName    string `json:"display_name,omitempty"` // 列表展示用，非表字段
	DatasourceID   int64  `json:"datasource_id"`
	DatasourceName string `json:"datasource_name,omitempty"`
	Scope          string `json:"scope"`
	Days           int    `json:"days"`
	Reason         string `json:"reason"`
	// CanExport 是申请人的诉求：是否要求把查询结果导出成 Excel。
	//
	// 只是留痕，实际权限由审批通过时复制到 grant_record.can_export 的那份决定。
	// 不直接生效是刻意的：否则申请人在审批前改一下勾选就等于自己给自己
	// 加了导出，审批人所看到的与最终生效的就不是同一件事。
	CanExport     bool               `json:"can_export"`
	Status        GrantRequestStatus `json:"status"`
	ReviewerID    *int64             `json:"reviewer_id,omitempty"`
	ReviewComment string             `json:"review_comment"`
	ReviewedAt    *time.Time         `json:"reviewed_at,omitempty"`
	GrantID       *int64             `json:"grant_id,omitempty"`
	CreatedAt     time.Time          `json:"created_at"`
}

// ChangeTicketStatus 是数据更新工单（父单）与子单共用的状态集。
//
// 父单多一个 partial_failed：至少一条语句生效、且有语句未成功。
// 子单的状态集与单语句时代完全相同。
type ChangeTicketStatus string

const (
	TicketPending        ChangeTicketStatus = "pending"
	TicketApproved       ChangeTicketStatus = "approved"
	TicketExecuting      ChangeTicketStatus = "executing"
	TicketExecuted       ChangeTicketStatus = "executed"
	TicketPartialFailed  ChangeTicketStatus = "partial_failed"
	TicketFailed         ChangeTicketStatus = "failed"
	TicketRolledBack     ChangeTicketStatus = "rolled_back"
	TicketRollbackFailed ChangeTicketStatus = "rollback_failed"
	TicketRejected       ChangeTicketStatus = "rejected"
	TicketCanceled       ChangeTicketStatus = "canceled"
)

// 回滚语句的来源。前端据此决定「回滚」入口怎么提示。
const (
	// RollbackAuto 表示由平台按执行前采集的原值自动生成。
	RollbackAuto = "auto"
	// RollbackManual 表示手工填写——**仅历史数据**：回滚语句现在一律由平台生成，
	// 接口已不再接收用户输入，保留这个取值是为了正确展示旧工单。
	RollbackManual = "manual"
	// RollbackNone 表示当前没有回滚语句（DDL，或 INSERT 要等执行后才知道主键）。
	RollbackNone = "none"
)

// Valid 判断状态值是否合法（列表按状态筛选用）。
func (s ChangeTicketStatus) Valid() bool {
	switch s {
	case TicketPending, TicketApproved, TicketExecuting, TicketExecuted, TicketPartialFailed,
		TicketFailed, TicketRolledBack, TicketRollbackFailed, TicketRejected, TicketCanceled:
		return true
	}
	return false
}

// ChangeTicket 是一张数据更新工单（父单）：用户眼里的那一张单子。
//
// 一次提交多条语句时，每条语句是 Items 里的一行（ChangeTicketItem），按 Seq 顺序执行。
// 单语句工单也是「父 + 1 子」——代码里没有单语句 / 多语句两个分支。
type ChangeTicket struct {
	ID             int64  `json:"id"`
	UserID         int64  `json:"user_id"`
	Username       string `json:"username,omitempty"` // 列表展示用，非表字段
	DatasourceID   int64  `json:"datasource_id"`
	DatasourceName string `json:"datasource_name,omitempty"`
	// DatasourceType 决定详情 / 审批页怎么渲染变更语句（Redis 的命令按行高亮命令名）。
	// 不是 change_ticket 的列：来自 select 里 JOIN 出来的 datasource.type。
	DatasourceType DatasourceType `json:"datasource_type,omitempty"`
	// EnvName 是目标数据源的环境名（JOIN datasource_env 得到），非表字段。
	EnvName string `json:"env_name,omitempty"`
	// Database 是目标库。MySQL 用它在专用连接上 USE；PostgreSQL 的这个值
	// 是 schema，只用于鉴权，SQL 里的表名需要自己带 schema 前缀。
	Database string `json:"database"`
	// DBName 是 PostgreSQL 的目标 database（迁移 0042）。
	//
	// PG 一条连接只绑定一个 database，所以工单必须记下它：审批通过后由平台
	// 自动执行，执行时才知道该连哪个库。**存量工单此列为空**，执行时按
	// 「没有执行」拒绝并提示重新提交——绝不回落引导库，那会把语句落在
	// 建单时根本没打算改的库上。
	//
	// 其它数据源类型为空：MySQL / MongoDB 的 Database 已经包含库维度，
	// Redis 的 Database 是 db 号。
	DBName string `json:"db_name"`
	// Description 是变更说明：申请人写的「为什么改、改什么、影响范围」。
	// 早先拆成 title / reason 两栏，提交页合并成一栏后由它承载。
	Description   string             `json:"description"`
	SQLText       string             `json:"sql_text"`
	Status        ChangeTicketStatus `json:"status"`
	ReviewerID    *int64             `json:"reviewer_id,omitempty"`
	ReviewComment string             `json:"review_comment"`
	ReviewedAt    *time.Time         `json:"reviewed_at,omitempty"`
	// 回滚结果
	RollbackAt           *time.Time `json:"rollback_at,omitempty"`
	RollbackBy           *int64     `json:"rollback_by,omitempty"`
	RollbackAffectedRows int64      `json:"rollback_affected_rows"`
	RollbackError        string     `json:"rollback_error,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	// PromotedFromTicketID 非空表示这张单是从别环境的工单流转来的（表字段）。
	PromotedFromTicketID *int64 `json:"promoted_from_ticket_id,omitempty"`
	// PromotedToTicketID 非空表示这张单已经被流转出去过了。**非表字段**：
	// 由 change_ticket_promotion 反查填充（列表与详情都要填，否则详情弹窗里
	// 已流转的工单还显示「流转」按钮，点下去才吃 409）。
	PromotedToTicketID *int64 `json:"promoted_to_ticket_id,omitempty"`

	// ScheduledAt 非空表示这张单是定时执行的：审批通过后由后台调度器到点执行。
	// NULL 表示立即执行（存量单全部为 NULL）。
	ScheduledAt *time.Time `json:"scheduled_at,omitempty"`
	// ScheduledFiredAt 非空表示这次定时执行已经有结论了：认领成功（准备跑或已跑完），
	// **或者**确认漏跑（超出 24 小时窗口、平台不再自动执行，MarkScheduleMissed 写的）。
	// 两种情况共用一列，因为语义都是「平台对这一轮定时执行已经表过态」。
	//
	// 因此**不能**用「fired_at 非空」判定「正在执行」：一张漏跑的单 fired_at 也非空，
	// 但它已经不会被执行了，标成「执行中」会让 DBA 一直等一个不会发生的事。
	// 区分靠 scheduled_at：落在 24 小时窗口内 = 认领；早于窗口 = 漏跑。
	//
	// 注意：**漏跑时这里的值不是「标记时刻」而是哨兵**（scheduled_at + 补跑窗口
	// + 1 秒，由 MarkScheduleMissed 写入）。认领写的是 now()，漏跑写哨兵，
	// ReleaseStaleClaims 据此做结构性区分（前者可救回，后者绝不释放，否则漏跑
	// 告警会每 grace 刷一遍）。所以不要把这个字段当「什么时候判的漏跑」展示给
	// 用户；目前下游只用它判「有没有结论」与配合 scheduled_at 判窗口位置。
	ScheduledFiredAt *time.Time `json:"scheduled_fired_at,omitempty"`

	// Items 是子单（按 Seq 升序）。列表与详情都带；Snapshot 不序列化。
	Items []ChangeTicketItem `json:"items"`
}

// ChangeTicketItem 是工单的一条语句（子单）：执行 / 快照 / 回滚的粒度都是它。
type ChangeTicketItem struct {
	ID          int64  `json:"id"`
	TicketID    int64  `json:"ticket_id"`
	Seq         int    `json:"seq"`
	SQLText     string `json:"sql_text"`
	RollbackSQL string `json:"rollback_sql"`
	// RollbackSource 说明回滚语句从哪来：auto（平台自动生成）/ none（暂无，
	// 例如 INSERT 要等执行后才知道主键）/ manual（历史数据）。
	RollbackSource string `json:"rollback_source"`
	// RollbackWarning 说明为什么没有自动生成回滚（DDL / 无主键 / 命中行超限）。
	// 前端在提交页与详情里展示，告诉用户「这条需要你手写」。
	RollbackWarning string `json:"rollback_warning,omitempty"`
	// Snapshot 是执行前采集的前置状态（JSONB）。不序列化给前端：
	// 它是回滚推导的中间产物，条目可能上千行，展示既无意义也拖慢列表。
	Snapshot json.RawMessage    `json:"-"`
	Status   ChangeTicketStatus `json:"status"`
	// 执行结果
	ExecutedAt    *time.Time `json:"executed_at,omitempty"`
	ExecElapsedMs int64      `json:"exec_elapsed_ms"`
	AffectedRows  int64      `json:"affected_rows"`
	ExecError     string     `json:"exec_error,omitempty"`
	// ExecUnknown：执行超时 / 被取消，语句可能已在目标库生效（状态仍是 failed）。这类子单允许回滚。
	ExecUnknown bool `json:"exec_unknown,omitempty"`
	// 回滚结果
	RollbackAt           *time.Time `json:"rollback_at,omitempty"`
	RollbackBy           *int64     `json:"rollback_by,omitempty"`
	RollbackAffectedRows int64      `json:"rollback_affected_rows"`
	RollbackError        string     `json:"rollback_error,omitempty"`
}

// 登录失败的分类错误。
//
// 放在 model 而不是 store：httpapi 通过接口依赖数据层，不能反过来 import store
// （会成环），而它又必须能区分这几种失败给出不同提示。model 是两边都已依赖的
// 唯一公共位置，错误语义本身也确实是领域概念。
//
// 这里有意的取舍：允许用户名枚举。产品要求「密码错了就说是密码错」，
// 而不是笼统回「invalid credentials」——后者让停用账号的用户对着正确密码
// 反复重试，也分不清是记错密码还是账号被停。
var (
	// ErrLoginUserNotFound 表示用户名不存在。
	ErrLoginUserNotFound = errors.New("login user not found")
	// ErrLoginAccountInactive 表示用户名存在但账号已停用或已删除。
	ErrLoginAccountInactive = errors.New("login account is inactive")
	// ErrWrongPassword 表示用户名存在、账号可用，但密码不匹配。
	//
	// 由 handler 在 bcrypt 校验失败时返回，不由 store 产生：
	// store 只负责取哈希，密码学上的判定属于 auth/handler 层。
	ErrWrongPassword = errors.New("wrong password")
)

// NotifySettings 是消息通知的全局配置（单行表 notify_settings，id 恒为 1）。
//
// 它是「平台的对外发声通道」而不是业务数据：开关、钉钉机器人凭据、对外地址
// 一起决定「有没有通知、往哪发、链接指向哪」，所以整体保存、整体生效，
// 不拆成 key-value（拆开后「开关已开、凭据还是旧的」这种中间态没法避免）。
//
// 凭据以明文存放，理由见迁移 0019 的注释：平台需要原值去签名，
// 应用层加密挡不住拿到整机权限的人，只是多一个会丢的密钥。
// 因此**本结构永不带凭据值出接口**：接口只回 HasWebhook / HasSecret，
// 明文只在保存时进入、签名时读取。
type NotifySettings struct {
	// Enabled 是总开关。关闭时即便凭据齐全也不发送——运维要能一键止血。
	Enabled bool `json:"enabled"`
	// Webhook 是钉钉群机器人地址（含 access_token）。json:"-"，永不出接口。
	Webhook string `json:"-"`
	// Secret 是加签密钥，空表示该机器人未开启加签。json:"-"，永不出接口。
	Secret string `json:"-"`
	// BaseURL 是平台对外地址，用于拼通知里的跳转链接，空则不带链接。
	BaseURL string `json:"base_url"`
	// 下面两个是给页面看的「是否已设置」标志，不落库。
	HasWebhook bool `json:"has_webhook"`
	HasSecret  bool `json:"has_secret"`
	// UpdatedAt / UpdatedBy 是最后一次修改的留痕（页面上显示「谁在什么时候改的」）。
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy *int64    `json:"updated_by,omitempty"`
}

// Mask 返回只含「是否已配置」的展示形态：凭据值一律不出接口。
//
// 与加载路径区分开而不是在 Get 里直接丢掉：存储层要拿明文去签名，
// handler 要只用掩码版本。两个方法各有各的调用点，谁误用一眼能看出来。
func (s NotifySettings) Mask() NotifySettings {
	out := s
	out.HasWebhook = s.Webhook != ""
	out.HasSecret = s.Secret != ""
	out.Webhook = ""
	out.Secret = ""
	return out
}

// DingTalkIdentity 是钉钉返回的扫码用户身份。
type DingTalkIdentity struct {
	// UnionID 是绑定键：同一企业内稳定、不会复用。
	// 不用手机号当绑定键的理由见迁移 0029 的头注释（号码会被二次放号）。
	UnionID string
	// Mobile 只用于生成初始 username，之后不跟随钉钉变化。
	Mobile string
	Name   string
}

// DingTalkLoginSettings 是钉钉扫码登录的单行配置（id 恒为 1）。
type DingTalkLoginSettings struct {
	Enabled     bool
	AppKey      string
	AppSecret   string
	RedirectURI string
	SyncEnabled bool
	SyncHour    int
	// LastSyncAt / LastSyncCount 是上次**成功**同步的时间与在职人数。
	// LastSyncCount 不是展示字段，而是「名单骤降」那条 fail-safe 的判据。
	LastSyncAt    *time.Time
	LastSyncCount int
	UpdatedAt     time.Time
	UpdatedBy     *int64
}

// Active 判断此刻是否真的能扫码登录：开关打开且凭据与回调地址齐全。
func (s DingTalkLoginSettings) Active() bool {
	return s.Enabled && s.AppKey != "" && s.AppSecret != "" && s.RedirectURI != ""
}

// 钉钉登录链路的分类错误。放在 model 的理由与 ErrLoginUserNotFound 相同：
// httpapi 与 store 都要用，放 store 会成环。
var (
	// ErrDingTalkMobileRequired 表示钉钉没有返回手机号，无法生成账号名。
	ErrDingTalkMobileRequired = errors.New("dingtalk mobile required")
	// ErrDingTalkUnionIDRequired 表示钉钉没有返回 unionId。
	//
	// 与手机号缺失**分开**：两者的修法完全不同——手机号要单独申请**字段权限**
	// 「个人手机号信息」（Contact.User.mobile），unionId 则随接口权限
	// 「通讯录个人信息读权限」一起返回，它缺失意味着钉钉没给出身份或企业不返回该字段。
	// 共用一个哨兵会让管理员照着错误的提示去钉钉后台排查。
	ErrDingTalkUnionIDRequired = errors.New("dingtalk union id required")
	// ErrDingTalkMobileBoundToOther 表示该手机号对应的账号已绑定另一个钉钉身份。
	ErrDingTalkMobileBoundToOther = errors.New("dingtalk mobile bound to another union id")
	// ErrOAuthStateInvalid 表示 state 不存在、已过期或已被消费。
	ErrOAuthStateInvalid = errors.New("oauth state invalid")
)
