package mcp

import (
	"context"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// serverVersion 是 MCP 客户端看到的「服务能力版本」。
// 只在**工具集合变化时**手动改，不跟平台发版号联动：
// 客户端会把它当作能力缓存依据，跟着每次发版跳变没有意义。
const serverVersion = "0.5.0"

// Server 持有工具实现所需的依赖。
type Server struct {
	deps Deps
	sdk  *sdkmcp.Server
	// maxRows 是查询工具的行数上限（来自 config.MCPMaxRows）。
	maxRows int
}

// New 构造 MCP Server 并注册全部工具。
//
// maxRows <= 0 时用 defaultMaxToolRows。调用方必须把 config.MCPMaxRows 传进来：
// 漏传不会报错，只会让 .env 里的配置静默失效。
func New(deps Deps, maxRows int) *Server {
	if maxRows <= 0 {
		maxRows = defaultMaxToolRows
	}
	s := &Server{deps: deps, maxRows: maxRows}
	sdk := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    "datawarden",
		Version: serverVersion,
	}, &sdkmcp.ServerOptions{
		Instructions: "DataWarden 是受控数据查询平台。所有查询都在调用人本人的授权范围内，" +
			"每次调用都会记入审计。写操作只能通过 submit_change_ticket 提交工单，" +
			"审批与执行由 DBA 在平台上完成——你没有审批权限，也不应假设工单会被执行。" +
			"查询被拒（没有授权）时可以用 request_grant 提交授权申请，同样需要 DBA 审批。",
	})

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "list_datasources",
		Description: "列出当前令牌持有人有权查询的数据源（不含主机、端口、连接账号）。" +
			"开始任何查询前先调它拿到 datasource_id，并按 type 选择对应的查询工具。",
	}, s.listDatasources)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "list_databases",
		Description: "列出某个数据源上你有权访问的库（PostgreSQL 是 database；Redis 返回 db 号）。" +
			"只返回有权限的库名，看不到的库就是没授权。",
	}, s.listDatabases)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "list_schemas",
		Description: "列出 PostgreSQL 某个 database 下的 schema。" +
			"PostgreSQL 是 database → schema → table 三层，query_sql / list_tables / describe_table 都要带 schema。" +
			"没有该库授权时会被拒绝（对所有类型都适用，与网页侧同口径）。" +
			"其它类型没有 schema 这一层，有授权时返回空列表。",
	}, s.listSchemas)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name:        "list_tables",
		Description: "列出某个库下的表名（PostgreSQL 必须同时给 database 与 schema）。" +
			"表清单已按你的授权裁剪，只含你有权读的表。",
	}, s.listTables)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name:        "describe_table",
		Description: "返回一张表的字段名清单（按定义顺序；PostgreSQL 必须同时给 database 与 schema）。" +
			"写 SQL 前先调它确认字段名拼写。",
	}, s.describeTable)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "query_sql",
		Description: "在 MySQL / PostgreSQL 上执行**单条只读**语句（SELECT / SHOW / EXPLAIN 等）。" +
			"写语句会被拒绝。查询结果不做脱敏，字段按原文返回（明文可见）。" +
			"PostgreSQL 必须同时给 database 与 schema。" +
			"返回行数有上限，请用 WHERE / LIMIT 收窄。",
	}, s.querySQL)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "query_mongo",
		Description: "在 MongoDB 的某个集合上执行只读查询。两种写法二选一：" +
			"(1) 结构化：传 collection + filter（JSON 对象形式，省略等价于 {}）；" +
			"(2) 原生命令 command：传 mongosh 写法，如 db.users.find({\"status\":\"active\"}).sort({\"_id\":-1}).limit(10)，" +
			"支持 find / findOne / countDocuments / distinct / aggregate；" +
			"链式支持 .sort(...) / .limit(...) / .skip(...) / .batchSize(...) / .comment(...) / .hint(...) / .allowDiskUse(...)，" +
			"以及 .pretty() / .toArray() / .noCursorTimeout() 等壳式辅助方法（识别但忽略）；" +
			".explain() / .collation() / .maxTimeMS() 会改变结果语义，平台未支持、会报错。" +
			"count* 只接受过滤条件（链式 sort/limit/skip 会报错）；" +
			"distinct 也接受链式 sort/limit/skip；aggregate 的管道后可跟链式 sort/limit/skip（追加为管道末尾阶段）。" +
			"要按某字段排序取最新若干条时，请用 command 写 .sort({字段:-1}).limit(n)，仅传 filter 无法指定排序。" +
			"查询结果不做脱敏，字段按原文返回（明文可见）。" +
			"返回文档数有上限，链式 limit 超过 row_limit 时按上限截断。",
	}, s.queryMongo)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "query_redis",
		Description: "读取 Redis 的 key：给 key 为精确查询，给 pattern 为 SCAN 模糊匹配（不会用 KEYS）。" +
			"两者至少给一个，都给时按 key 处理。db 号从 0 开始。",
	}, s.queryRedis)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "submit_change_ticket",
		Description: "提交一张数据更新工单，1..20 条语句，与你在网页上提交等价。" +
			"**这不是执行**：工单会进入待审批队列，由 DBA 审批通过后平台才自动执行。" +
			"回滚语句由平台按提交时的数据快照自动生成，不要自己编写。" +
			"提交前请先用 query_* 确认影响范围。",
	}, s.submitChange)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "list_applyable_datasources",
		Description: "列出**开放授权申请**的数据源（不含主机、端口、账号）。" +
			"当 query_* 返回「没有查询授权」时用它找到可以申请的数据源，再用 request_grant 提交申请。" +
			"applied=true 的表示你已经申请过或已持有授权，open_query=true 的免申请、直接可查。",
	}, s.listApplyable)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "request_grant",
		Description: "为某个数据源提交一张授权申请单，等价于在网页上提交。" +
			"**这不是授权**：申请进入待审批队列，由 DBA 在平台上审批通过后你才能查询。" +
			"申请粒度是整个数据源（不需要指定库或表），回滚与执行都与你无关。" +
			"days 不能超过该数据源的 max_apply_days；reason 是审批人唯一的判断依据，必填。",
	}, s.requestGrant)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name:        "list_grant_requests",
		Description: "列出你自己提交过的授权申请单及其状态（pending / approved / rejected / canceled）。",
	}, s.listGrantRequests)

	sdkmcp.AddTool(sdk, &sdkmcp.Tool{
		Name: "cancel_grant_request",
		Description: "撤销你自己一张**待审批**的授权申请单。" +
			"只能撤销自己的、且仍处于 pending 的单子；已批准的授权不能由此收回，那需要 DBA 在网页上操作。",
	}, s.cancelGrantRequest)

	s.sdk = sdk
	return s
}

// SDK 返回底层 *sdkmcp.Server，供 httpapi 装配传输层。
func (s *Server) SDK() *sdkmcp.Server { return s.sdk }

// invoke 是**所有工具的公共外衣**：计时 + 写 mcp.call 审计。
//
// 为什么统一裹在这里，而不是让每个工具自己调 deps.Record：
// 8 个工具各写一遍，漏一个是必然的，而漏掉的那个工具就会变成审计盲区——
// 「这个令牌调了 list_datasources 却查不到记录」正是审计最不该有的洞。
//
// dsID 由调用方给（工具知道自己在碰哪个数据源；不碰数据源的工具传 0）。
// fn 返回的错误同时用于工具结果和审计：ok = (err == nil)。
func (s *Server) invoke(ctx context.Context, tool string, dsID int64, fn func() error) error {
	id := identityOf(ctx)
	start := time.Now()
	err := fn()
	elapsed := time.Since(start).Milliseconds()
	if s.deps.Record == nil {
		return err
	}
	errText := ""
	if err != nil {
		errText = truncate(redactNativeError(err.Error()), 200)
	}
	s.deps.Record(ctx, id, CallEvent{
		Tool:         tool,
		OK:           err == nil,
		ElapsedMs:    elapsed,
		ErrText:      errText,
		DatasourceID: dsID,
	})
	return err
}

// identityOf 从 **context** 取身份。
//
// 身份**只能来自令牌鉴权**（httpapi 的 TokenAuthMiddleware 验过之后放进 context），
// 绝不能用工具参数里的任何字段——工具参数是模型填的。
//
// 不用 *sdkmcp.CallToolRequest 取：它只暴露 Extra（HTTP 头），
// 从那里取意味着每个工具都要自己解析 Authorization 头，等于把鉴权散成 7 份。
func identityOf(ctx context.Context) Identity {
	if ctx == nil {
		return Identity{}
	}
	if id, ok := ctx.Value(identityCtxKey{}).(Identity); ok {
		return id
	}
	return Identity{}
}

// identityCtxKey 是放进标准 context 的身份。用私有类型避免与其它包的
// context key（字符串）冲突——两个不同的包用同一个字符串 key 是经典事故。
type identityCtxKey struct{}

// WithIdentity 把身份放进 context。由 httpapi 的 MCP 处理器在调用前设置。
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityCtxKey{}, id)
}
