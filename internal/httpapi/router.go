package httpapi

import (
	"log"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/notify"
)

// Deps 汇总路由所需依赖。
type Deps struct {
	Issuer      *auth.TokenIssuer
	AuthHandler *AuthHandler
	Datasource  *DatasourceHandler
	// DatasourceEnv 是数据源的环境标签配置，仅 DBA 可维护。
	// 与 Datasource 同权限档；只用于展示与配色，不参与任何判定。
	DatasourceEnv *DatasourceEnvHandler
	// Query 负责 SQL / Mongo / Redis 查询；Export 负责把结果导出成 Excel，
	// 两者共用同一个 querysvc.Service（导出多一道权限闸门）。
	Query    *QueryHandler
	// SQLValidate 是「这条语句写得对不对」的前置校验（不执行、不写审计）。
	SQLValidate *SQLValidateHandler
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
	// Me 是「当前登录者是谁」，所有已登录角色都可用，不挂角色中间件。
	Me *MeHandler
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
	// NotifyUsers 给通知正文补「申请人 / 审批人」的姓名（display_name，
	// 空则回落登录名）。可为 nil：没装时通知不带人名行。
	// 单独一个字段而不是复用 d.User.Store：通知是横切关注点，
	// 它不该因为「账号管理 handler 没装配」就悄悄少两行。
	NotifyUsers NotifyUserLookup
	// NotifyConfig 是通知配置的读写与热替换（仅 superadmin 可访问）。
	NotifyConfig *NotifyConfigHandler
	// DingTalkAuth 是钉钉扫码登录（公开的 config / login 与需鉴权的首次设密码）。
	// 可为 nil：未装配时相关路由不注册，登录页只有密码登录。
	DingTalkAuth *DingTalkAuthHandler
	// DingTalkSettings 是钉钉登录配置与手动同步（仅 superadmin）。
	DingTalkSettings *DingTalkSettingsHandler
	// TrustedProxies 是**被信任的反向代理**网段（CIDR 或 IP），用于取真实客户端 IP。
	//
	// 默认为空 = **不信任任何代理**：gin 的 ClientIP() 只认 RemoteAddr。
	// gin 的出厂默认是「信任所有代理」，也就是无条件采信 X-Forwarded-For——
	// 任何人加一个头就能伪造来源 IP。审计里的 IP 会变成伪造值，
	// 公开接口的 per-IP 限流会被「每个请求换一个头」绕开。
	// 只有真的部署在反代后面时，才把反代的网段填进来。
	TrustedProxies []string
	// Logf 覆盖路由层自己的日志（启动期的受信代理回显、反代不在受信名单里的
	// 限频告警）。nil = log.Printf。抽成字段只是为了测试能捕获这些日志。
	Logf func(format string, args ...any)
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
	// 通知正文里的「申请人 / 审批人」要现查姓名：账号姓名会被超管改、
	// 钉钉建号时也可能是空串，写死在消息里会一直是旧值。
	// 没装配（测试里常见）时清空成 nil → 通知不带人名行，绝不因此报错。
	// 必须**无条件**赋值而不是「非 nil 才设」：包级状态会跨 NewRouter 残留，
	// 只在非 nil 时设会让上一个装配的查询器漏进下一个（测试之间互相污染）。
	SetNotifyUserLookup(d.NotifyUsers)

	r := gin.New()
	r.Use(gin.Recovery())
	// 必须显式设置：gin 默认信任**所有**代理，ClientIP() 会无条件采信
	// X-Forwarded-For。空切片表示不信任任何代理，只用 RemoteAddr。
	// 失败（非法 CIDR）时退回到「不信任任何代理」而不是保留 gin 的出厂默认：
	// 默认值是「信任所有人」，比「一个都不可信」危险得多。
	logf := d.Logf
	if logf == nil {
		logf = log.Printf
	}
	trustedNets := parseTrustedProxyNets(d.TrustedProxies)
	if err := r.SetTrustedProxies(d.TrustedProxies); err != nil {
		logf("router: invalid TRUSTED_PROXIES, falling back to trusting none: %v", err)
		_ = r.SetTrustedProxies(nil)
		// 防御性的一行：两个解析器对同一份配置的结论**必须一致**
		// （都由 TestParseTrustedProxyNets_AgreesWithGin 钉住），所以这里清空的是
		// 一个此刻必然已经为空的切片。留着它是为了：将来若有人把本包的解析改得
		// 比 gin 宽容（例如顺手接受主机名），失败回退也不会留下一个
		// 「gin 不认、我们却信」的网段——那等于把 XFF 伪造面重新打开。
		trustedNets = nil
	}
	if len(trustedNets) == 0 {
		logf("router: TRUSTED_PROXIES 为空，不信任任何反向代理（ClientIP 只认直连方）")
	} else {
		logf("router: TRUSTED_PROXIES = %v", d.TrustedProxies)
	}
	// 「配了但对不上」与「压根没配」一样是静默的，这条中间件把它变成运行时可观测的事实。
	r.Use(warnUntrustedForwardedFor(trustedNets, logf))

	v1 := r.Group("/api/v1")
	// 密码登录同样是**公开无鉴权**，而且每个请求都要跑一次 bcrypt（比钉钉那两条
	// 更贵），是本项目最经典的暴力破解入口，不能只靠「密码够长」。
	// 独立的一只限流器：与钉钉那两只共用的话，刷扫码会把全公司的密码登录一起饿死。
	v1.POST("/login", passwordLoginRateLimit(), d.AuthHandler.Login)

	// 钉钉扫码登录：前两条是公开的（此时还没有平台身份），
	// 第三条要 JWT（首次设置密码必须确认是谁在设）。
	if d.DingTalkAuth != nil {
		// config 是**公开无鉴权**接口，且每次成功调用都往库里写一条一次性 state。
		// 不限流等于把「无限往表里插行」的能力交给任何人。
		v1.GET("/auth/dingtalk/config", dingtalkConfigRateLimit(), d.DingTalkAuth.Config)
		// login 同样是「公开 + 每次至少打两次库」，不能漏掉限流；
		// 但必须是**独立的一只**：与 config 共用的话，刷 config 就能把正常用户的
		// 扫码换码一起饿死。
		v1.POST("/auth/dingtalk/login", dingtalkLoginRateLimit(), d.DingTalkAuth.Login)
	}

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

		// 环境标签：数据源**唯一**的分类维度，仅 DBA 维护。
		//
		// 读接口也限 DBA：环境清单本身不含凭据，但「平台上登记了哪些环境」
		// 属于内网拓扑的一部分（能从环境名推断出有几套生产集群），
		// 开发者用不到——他只需要数据源下拉里那一个环境名（已随数据源列表带出）。
		if d.DatasourceEnv != nil {
			authed.GET("/datasource-envs", requireDBAMiddleware(), d.DatasourceEnv.List)
			authed.POST("/datasource-envs", requireDBAMiddleware(), d.DatasourceEnv.Create)
			authed.PUT("/datasource-envs/:id", requireDBAMiddleware(), d.DatasourceEnv.Update)
			authed.DELETE("/datasource-envs/:id", requireDBAMiddleware(), d.DatasourceEnv.Delete)
		}

		// 查询
		// 语句校验：与 /query/sql 同一档鉴权（已登录即可），但它**不执行**语句。
		// 放在 /query 之外是因为它同时服务于查询页与工单页两个入口，
		// 挂到任一侧都会让另一侧的权限口径变形。
		if d.SQLValidate != nil {
			authed.POST("/sql/validate", d.SQLValidate.Validate)
		}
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
			// PostgreSQL 的第二级：database 之下是 schema（迁移 0042）。
			// 其它类型返回空数组，前端不必为「没有这一层」写分支。
			authed.GET("/datasources/:id/schemas", d.Metadata.ListSchemas)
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
			// 跨数据源流转：把这张单的语句复制到另一个**同类型**的数据源，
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
		if d.DingTalkAuth != nil {
			// 首次设置密码挂在鉴权组里：没有 JWT 就不能设。
			authed.POST("/auth/dingtalk/password", d.DingTalkAuth.SetPassword)
		}

		// 钉钉登录配置与手动同步：只给 superadmin（凭据能换取企业成员身份）。
		if d.DingTalkSettings != nil {
			authed.GET("/dingtalk-login/settings", requireSuperAdminMiddleware(), d.DingTalkSettings.Get)
			authed.PUT("/dingtalk-login/settings", requireSuperAdminMiddleware(), d.DingTalkSettings.Update)
			authed.POST("/dingtalk-login/sync", requireSuperAdminMiddleware(), d.DingTalkSettings.Sync)
			authed.POST("/dingtalk-login/reset-baseline", requireSuperAdminMiddleware(), d.DingTalkSettings.ResetBaseline)
		}

		if d.SelfPassword != nil {
			authed.POST("/me/password", d.SelfPassword.ChangeOwnPassword)
		}
		if d.Me != nil {
			authed.GET("/me", d.Me.Get)
		}
	}
	return r
}
