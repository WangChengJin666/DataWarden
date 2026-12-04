package httpapi

import (
	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/notify"
)

// Deps 汇总路由所需依赖。
type Deps struct {
	Issuer      *auth.TokenIssuer
	AuthHandler *AuthHandler
	Datasource  *DatasourceHandler
	// DatasourceEnv / DSGroup 是数据源的环境与实例组配置，仅 DBA 可维护。
	// 两者都是「数据源的分类维度」，与 Datasource 同权限档。
	DatasourceEnv *DatasourceEnvHandler
	DSGroup       *DSGroupHandler
	// Query 负责 SQL / Mongo / Redis 查询；Export 负责把结果导出成 Excel，
	// 两者共用同一个 querysvc.Service（导出多一道权限闸门）。
	Query    *QueryHandler
	Export   *ExportHandler
	GrantReq *GrantRequestHandler
	Grant    *GrantHandler
	// Change 处理数据更新工单：提交、审批（通过即自动执行）、回滚
	Change   *ChangeTicketHandler
	Metadata *MetadataHandler
	Redis    *RedisHandler
	// Group / User 是账号管理（组与用户），仅 superadmin 可用
	Group *GroupHandler
	User  *UserHandler
	// MCP 是 AI 客户端端点（POST /api/v1/mcp）。MCPDisabled 为 true 时挂一个
	// 404 占位，让「这个功能不在这台机器上」落在路由表里，而不是变成空响应。
	MCP         *MCPHandler
	MCPDisabled bool
	// SelfPassword 是「修改自己的密码」，所有已登录角色都可用，不挂角色中间件
	SelfPassword *SelfPasswordHandler
	// Token 是个人访问令牌管理；TokenAuth 是 MCP 端点的令牌鉴权。
	// 两者分开传：handler 只做管理，中间件只做鉴权，职责不混。
	Token     *TokenHandler
	TokenAuth *auth.TokenAuthenticator
	// Auditor 用于记录数据源管理与审批动作，可为 nil
	Auditor EventRecorder
	// Notifier 是消息通知渠道（授权申请 / 工单的关键事件），可为 nil。
	// 装配时已经包成异步实现：httpapi 这一层只负责「投递 + 记审计」，
	// 渠道是谁、发不发得出去都与请求无关。
	Notifier notify.Notifier
	// NotifyBaseURL 是平台对外地址，用于拼通知里的跳转链接，空则不带链接。
	NotifyBaseURL string
	// NotifyConfig 是通知配置的读写与热替换（仅 superadmin 可访问）。
	NotifyConfig *NotifyConfigHandler
	// Audit 是审计日志的只读查询（仅 superadmin 可访问），可为 nil。
	// 审计一直在写（Auditor），但直到加了这个 handler 才「看得见」——
	// 写进表却没有任何读取入口，等于审计只对能连库的人有效。
	Audit *AuditLogHandler
}

// NewRouter 注册全部路由。公开路由只有登录。
func NewRouter(d Deps) *gin.Engine {
	if d.Auditor != nil {
		SetAuditor(d.Auditor)
		// MCP 的审计走独立路径（标准 context，没有 gin.Context），
		// 但写入的是同一个审计表与同一套 action 语义。
		setMCPRecorder(d.Auditor)
	}
	// 包级变量只在装配时赋值、运行期只读，与 auditDeps 同一形态：
	// 通知是横切关注点，放进 Deps 会让每个 handler 多一个字段、每处调用多一次判空。
	// 一律经 Safe 包一层：通知落在审批请求路径上，任何从渠道里冒出来的 panic
	// 都只能变成日志，绝不能变成 500（审批已经生效，500 会诱发重复操作）。
	// nil 仍然表示不通知，Safe 会原样透传 nil。
	SetNotifier(Safe(d.Notifier), d.NotifyBaseURL)

	r := gin.New()
	r.Use(gin.Recovery())

	v1 := r.Group("/api/v1")
	v1.POST("/login", d.AuthHandler.Login)

	// MCP 端点：独立的鉴权方式（个人访问令牌），所以不放进 authed 组。
	// 它自己挂 TokenAuthMiddleware，不依赖 JWT——两条入口共用同一组
	// context key，因此所有 handler 的 currentUser(c) 对两者都成立。
	mountMCP(v1, d)

	authed := v1.Group("")
	authed.Use(AuthMiddleware(d.Issuer))
	{
		// 数据源管理（仅 DBA / superadmin）
		//
		// List 也必须限权：返回体里有主机、端口、库名、连接账号，
		// 这些是内网拓扑和账号信息，对开发者没有用途（他们用「申请授权」页）。
		// 页面文案写的是「仅 DBA 可管理」，接口就不能对开发者放行，
		// 否则绕开前端直接调 API 就能看到全部数据源清单。
		authed.GET("/datasources", requireDBAMiddleware(), d.Datasource.List)
		// 测试连接：不写库，只验证配置能否连上。
		// 必须放在 /datasources/:id 之前，避免 test 被当成 id 匹配（写在这里更直观）。
		authed.POST("/datasources/test", requireDBAMiddleware(), d.Datasource.TestConnection)
		// Get 会给 DBA 回显密码掩码，绝不能让开发者拿到
		authed.GET("/datasources/:id", requireDBAMiddleware(), d.Datasource.Get)
		authed.POST("/datasources", requireDBAMiddleware(), d.Datasource.Create)
		authed.PUT("/datasources/:id", requireDBAMiddleware(), d.Datasource.Update)
		authed.DELETE("/datasources/:id", requireDBAMiddleware(), d.Datasource.Delete)

		// 环境与实例组：数据源的两个分类维度，仅 DBA 维护。
		//
		// 读接口也限 DBA：环境清单本身不含凭据，但「平台上登记了哪些环境」
		// 属于内网拓扑的一部分（能从环境名与实例组推断出有几套生产集群），
		// 开发者用不到——他只需要数据源下拉里那一个环境名（已随数据源列表带出）。
		if d.DatasourceEnv != nil {
			authed.GET("/datasource-envs", requireDBAMiddleware(), d.DatasourceEnv.List)
			authed.POST("/datasource-envs", requireDBAMiddleware(), d.DatasourceEnv.Create)
			authed.PUT("/datasource-envs/:id", requireDBAMiddleware(), d.DatasourceEnv.Update)
			authed.DELETE("/datasource-envs/:id", requireDBAMiddleware(), d.DatasourceEnv.Delete)
		}
		if d.DSGroup != nil {
			authed.GET("/ds-groups", requireDBAMiddleware(), d.DSGroup.List)
			authed.POST("/ds-groups", requireDBAMiddleware(), d.DSGroup.Create)
			authed.PUT("/ds-groups/:id", requireDBAMiddleware(), d.DSGroup.Update)
			authed.DELETE("/ds-groups/:id", requireDBAMiddleware(), d.DSGroup.Delete)
		}

		// 查询
		authed.POST("/query/sql", d.Query.ExecuteSQL)
		authed.POST("/query/mongo", d.Query.ExecuteMongo)
		if d.Redis != nil {
			authed.POST("/query/redis", d.Redis.Query)
			// 工单「界面编辑值」的取值：只读、精确 key、走同一套 key 级鉴权。
			// 放在 /query 之下而不是 /change-tickets 之下：它不做任何工单操作，
			// 任何能查这个 key 的人都能调，与工单的角色限制无关。
			authed.POST("/redis/key/preview", d.Redis.Preview)
		}
		// 导出：单独的权限闸门（授权记录上的 can_export），
		// 不是「能查就能导」——导出是数据外带，必须由审批单独批过。
		if d.Export != nil {
			authed.POST("/query/export", d.Export.Export)
		}

		// 元数据：查询页的库 / 表下拉与编辑器补全都依赖它。
		// 不限制为 DBA——开发者本来就要选库选表，返回内容已按授权过滤。
		if d.Metadata != nil {
			authed.GET("/datasources/:id/databases", d.Metadata.ListDatabases)
			authed.GET("/datasources/:id/tables", d.Metadata.ListTables)
			authed.GET("/datasources/:id/columns", d.Metadata.Columns)
			// 整库表结构：SQL 编辑器解析出别名后要据此提示 `别名.` 的字段。
			// 逐表调 /columns 一次输入会打出十几个请求，跟不上打字。
			authed.GET("/datasources/:id/schema", d.Metadata.Schema)
		}

		// 授权申请
		if d.GrantReq != nil {
			authed.GET("/grant/applyable", d.GrantReq.ListApplyable)
			authed.POST("/grant/requests", d.GrantReq.Create)
			authed.GET("/grant/requests/mine", d.GrantReq.ListMine)
			authed.GET("/grant/requests", d.GrantReq.ListPending)
			authed.POST("/grant/requests/:id/approve", d.GrantReq.Approve)
			authed.POST("/grant/requests/:id/reject", d.GrantReq.Reject)
			authed.POST("/grant/requests/:id/cancel", d.GrantReq.Cancel)
		}

		// 数据更新工单：所有角色都能提交与看自己的；审批 / 执行 / 回滚在 handler 内限 DBA
		if d.Change != nil {
			authed.POST("/change-tickets", d.Change.Create)
			// /mine 必须在 /:id 之前：否则 mine 会被当成 id。
			authed.GET("/change-tickets/mine", d.Change.ListMine)
			authed.GET("/change-tickets", d.Change.List)
			authed.GET("/change-tickets/:id", d.Change.Get)
			authed.POST("/change-tickets/:id/approve", d.Change.Approve)
			authed.POST("/change-tickets/:id/reject", d.Change.Reject)
			authed.POST("/change-tickets/:id/cancel", d.Change.Cancel)
			// 跨环境流转：把这张单的语句复制到同一实例组的另一个环境，
			// 建出一张新的待审批工单。权限是「申请人本人或 DBA」，在 handler 内判定，
			// 所以不挂 requireDBAMiddleware——开发者把自己的测试单流转到预发是正常操作，
			// 但新单一律待审批，DBA 仍会把关。
			authed.POST("/change-tickets/:id/promote", d.Change.Promote)
			authed.POST("/change-tickets/:id/execute", d.Change.Execute)
			authed.POST("/change-tickets/:id/rollback", d.Change.Rollback)
			// 子单的运维出口：seq 是工单内的执行顺序（从 1 起）。
			authed.POST("/change-tickets/:id/items/:seq/recover", d.Change.RecoverItem)
			authed.POST("/change-tickets/:id/items/:seq/skip-rollback", d.Change.SkipItemRollback)
		}

		// 已生效授权的查看与回收（仅 DBA / superadmin）
		if d.Grant != nil {
			authed.GET("/grants", requireDBAMiddleware(), d.Grant.List)
			authed.POST("/grants/:id/revoke", requireDBAMiddleware(), d.Grant.Revoke)
			// 开关某条授权的导出能力。不改 Casbin 策略，
			// 导出判定在 /query/export 里现查 grant_record.can_export，改完即时生效。
			authed.POST("/grants/:id/export", requireDBAMiddleware(), d.Grant.SetExport)
			// 「我能查哪些数据源」：查询页的下拉用这个，不能给开发者开
			// GET /datasources（那条限 DBA 且含 host/port/username）。
			authed.GET("/grants/mine", d.Grant.ListMine)
		}

		// 账号管理：组与用户。仅 superadmin。
		//
		// 逐个路由挂中间件而不是用一个子 group：/datasources 那一片也是
		// 逐个挂 requireDBAMiddleware，保持一致；子 group 少写几行，
		// 但会让「这条路由到底受不受保护」需要往上翻一层才能确认。
		if d.Group != nil {
			authed.GET("/groups", requireSuperAdminMiddleware(), d.Group.List)
			authed.POST("/groups", requireSuperAdminMiddleware(), d.Group.Create)
			authed.PUT("/groups/:id", requireSuperAdminMiddleware(), d.Group.Update)
			authed.DELETE("/groups/:id", requireSuperAdminMiddleware(), d.Group.Delete)
		}
		if d.User != nil {
			authed.GET("/users", requireSuperAdminMiddleware(), d.User.List)
			authed.POST("/users", requireSuperAdminMiddleware(), d.User.Create)
			authed.PUT("/users/:id", requireSuperAdminMiddleware(), d.User.Update)
			authed.DELETE("/users/:id", requireSuperAdminMiddleware(), d.User.Delete)
			authed.POST("/users/:id/status", requireSuperAdminMiddleware(), d.User.SetStatus)
			authed.POST("/users/:id/reset-password", requireSuperAdminMiddleware(), d.User.ResetPassword)
		}

		// 消息通知配置：只给 superadmin，与账号管理同口径。
		//
		// 能改 webhook 的人等于能决定「待办消息发给谁」——这是审批
		// 必须被看见这条约束的一部分，所以不给 dba（见 NotifyConfigHandler 的注释）。
		if d.NotifyConfig != nil {
			authed.GET("/notify/config", requireSuperAdminMiddleware(), d.NotifyConfig.Get)
			authed.PUT("/notify/config", requireSuperAdminMiddleware(), d.NotifyConfig.Update)
			// 测试消息是同步路径（唯一一个），只给 superadmin 且限流靠人工自觉：
			// 它每点一次就往群里发一条，没有业务价值，不值得为它做限流表。
			authed.POST("/notify/test", requireSuperAdminMiddleware(), d.NotifyConfig.Test)
		}

		// 审计日志：只读，仅 superadmin。
		//
		// 不给 DBA 的理由见 AuditLogHandler 的注释：日志里同时包含
		// 「谁审批了谁」「谁改了通知配置」「谁提了权限」，读取者必须比
		// 被审计对象高一档，否则「审计」只是对开发者生效的约束。
		// handler 内还有第二道 requireSuperAdmin，两层都在。
		if d.Audit != nil {
			authed.GET("/audit-logs", requireSuperAdminMiddleware(), d.Audit.List)
			// 动作清单单独一条路径，放在 /audit-logs/:id 之前（将来若加详情接口）。
			// 现在没有 /:id 路由，但保持「字面量路径在前」的习惯，
			// 免得将来加详情时 /audit-logs/actions 被当成 id。
			authed.GET("/audit-logs/actions", requireSuperAdminMiddleware(), d.Audit.Actions)
		}

		// 修改自己的密码：任何已登录角色都能用，**不要**挂角色中间件。
		// 路径放在 /me 下而不是 /users/:id/password，是为了让「只能改自己」
		// 在 URL 上就成立——带 id 的路径总有人会试着传别人的 id。
		if d.Token != nil {
			authed.GET("/tokens/mine", d.Token.ListMine)
			authed.POST("/tokens", d.Token.Create)
			// 删除是物理删除、即时生效。接口方法用 DELETE：
			// 「删除」这个动作在 URL 上就该说清楚，POST /revoke 那种写法
			// 会让人以为还能恢复（这里不能）。
			authed.DELETE("/tokens/:id", d.Token.DeleteMine)
			// 全平台令牌：排查「谁签了几个令牌」用。超管可以禁用 / 删除
			// **任何人的**令牌——这是「有人把令牌贴到聊天群里」时的止血动作。
			// 路由中间件与 handler 内 requireSuperAdmin 两层都在。
			authed.GET("/admin/tokens", requireSuperAdminMiddleware(), d.Token.ListAll)
			authed.POST("/admin/tokens/:id/disable", requireSuperAdminMiddleware(), d.Token.AdminDisable)
			authed.DELETE("/admin/tokens/:id", requireSuperAdminMiddleware(), d.Token.AdminDelete)
		}
		if d.SelfPassword != nil {
			authed.POST("/me/password", d.SelfPassword.ChangeOwnPassword)
		}
	}
	return r
}
