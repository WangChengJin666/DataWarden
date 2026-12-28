package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opensourceprj/datawarden/internal/adapter"
	appmcp "github.com/opensourceprj/datawarden/internal/mcp"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// MCPHandler 把 MCP SDK 的 Streamable HTTP 处理器挂到 Gin 上。
//
// 为什么挂在主进程而不是另起一个：鉴权、Casbin 策略、querysvc、审计必须
// 与网页完全同一套。另起进程意味着两套 Casbin 实例，授权回收会出现时间差。
type MCPHandler struct {
	Server *appmcp.Server
}

// mountMCP 注册 /api/v1/mcp。
//
// 三条路径：
//   - 没装配（d.MCP == nil）→ 什么都不挂；
//   - 显式关闭（MCPDisabled）→ 挂一个 404 占位，让「功能不在这台机器上」
//     落在路由表里，而不是变成 gin 的默认 404 空响应；
//   - 正常 → 令牌鉴权 → 身份桥 → SDK handler。
func mountMCP(v1 *gin.RouterGroup, d Deps) {
	// 鉴权依赖缺一不可：没有 TokenAuth 就没法验令牌，挂上去也只是个谁都能进的洞
	if d.MCP == nil || d.TokenAuth == nil {
		return
	}
	if d.MCPDisabled {
		v1.POST("/mcp", func(c *gin.Context) {
			c.JSON(http.StatusNotFound, gin.H{"error": "mcp endpoint is disabled"})
		})
		return
	}
	sdk := d.MCP.Server.SDK()
	h := sdkmcp.NewStreamableHTTPHandler(
		func(*http.Request) *sdkmcp.Server { return sdk },
		&sdkmcp.StreamableHTTPOptions{
			// Stateless：每个 POST 独立，不维护会话、不需要会话存储。
			// 代价是服务端主动发起的请求（sampling / elicitation）不可用——
			// 本平台的工具全是「请求-响应」，不需要。
			Stateless: true,
			// 一条 SQL 或一份 Mongo filter 远小于 1 MiB
			MaxRequestBodyBytes: 1 << 20,
		},
	)
	v1.POST("/mcp",
		// 限流必须排在令牌鉴权**之前**：鉴权每个请求都要查一次元数据库
		// （令牌有效时还会 UPDATE last_used_at），而这个端点在没有令牌时
		// 也照样会走到那次查询之前——格式合法的假令牌（dw_ 前缀 + 43 位
		// base64url）就能零成本地把任意 QPS 打到库上。
		mcpRateLimit(),
		TokenAuthMiddleware(d.TokenAuth),
		identityBridge(),
		gin.WrapH(h),
	)
}

// identityBridge 把 gin context 里的身份转成 mcp 包认识的 Identity，
// 通过标准 context 传给工具。
//
// 为什么用中间件而不是在工具里读 HTTP 头：工具拿不到 gin.Context，
// 也不该知道「Authorization 头里是什么」——令牌已经在 TokenAuthMiddleware
// 里验过了，这里只做「搬运」，不再做任何判断。
func identityBridge() gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, username, role := currentUser(c)
		id := appmcp.Identity{
			UserID:   uid,
			Username: username,
			Role:     model.Role(role),
			IP:       c.ClientIP(),
			UA:       c.Request.UserAgent(),
		}
		c.Request = c.Request.WithContext(appmcp.WithIdentity(c.Request.Context(), id))
		c.Next()
	}
}

// MCPDeps 持有 MCP 工具需要的全部真实实现。
//
// 这是唯一一处「把 gin 世界的能力接到 mcp 包」的胶水，集中在一个文件里，
// 便于审查「MCP 到底能做什么」——只要读这个文件，不用翻遍 handler。
type MCPDeps struct {
	Grants   GrantLister
	Metadata *MetadataHandler
	Query    *QueryHandler
	// Redis 与 Metadata 同源：Redis 的查询在 RedisHandler 上
	// （key 级鉴权 + 连接工厂都在那里），MCP 侧只能复用它，不能重写。
	Redis  *RedisHandler
	Change *ChangeTicketHandler
	// Audit 与网页共用同一个审计写入器。
	//
	// 必须显式装进来，不能让 submitChange 内部去读包级 auditDeps：
	// 后者是 NewRouter 时才赋值的，而这个 Deps 在 main 里更早构造，
	// 测试里也常常绕开 NewRouter 直接拼。装配漏了不会有编译错，
	// 只会让「MCP 提的工单在审计里查不到」——最难发现的那类缺失。
	Audit EventRecorder
}

// GrantLister 是「我能查哪些数据源」的来源（与 GET /grants/mine 同源）。
type GrantLister interface {
	MyDatasources(ctx context.Context, userID int64) ([]model.DatasourceBrief, error)
	AllDatasources(ctx context.Context) ([]model.DatasourceBrief, error)
}

// NewMCPServer 用真实依赖构造 MCP Server。
//
// maxRows 来自 config.MCPMaxRows。做成一个显式构造函数而不是让 main.go
// 自己拼 Deps：装配字段漏一个不会报错，只会让某个工具静默不可用。
func NewMCPServer(d *MCPDeps, maxRows int) *appmcp.Server {
	// 装配自检：漏装一律在这里喊一声。写成日志而不是返回 error，
	// 是因为这些字段缺了只影响「某个能力不可用」，不该让整个服务起不来；
	// 但也不能静默——静默的装配缺陷要等第一次用到才暴露，那时已经在生产上。
	if d.Audit == nil {
		// 唯一允许为 nil 的依赖：工单落库后审计失败不能反过来让工具报错。
		// 但 nil 意味着「MCP 提的单子在审计里完全查不到」，必须让人看见。
		log.Printf("mcp: Audit not configured — tickets submitted via MCP will have NO audit record")
	}
	return appmcp.New(appmcp.Deps{
		ListDatasources: d.listDatasources,
		ListDatabases:   d.listDatabases,
		ListSchemas:     d.listSchemas,
		ListTables:      d.listTables,
		ListColumns:     d.listColumns,
		QuerySQL:        d.querySQL,
		QueryMongo:      d.queryMongo,
		QueryRedis:      d.queryRedis,
		SubmitChange:    d.submitChange,
		Record: func(_ context.Context, id appmcp.Identity, ev appmcp.CallEvent) {
			recordMCPCall(id.UserID, id.Username, string(id.Role), ev.Tool,
				ev.OK, ev.ElapsedMs, ev.ErrText, ev.DatasourceID)
		},
	}, maxRows)
}

// errNoIdentity 表示 context 里没有身份。正常路径走不到：
// TokenAuthMiddleware 一定会写入，缺了说明路由装配错了。
var errNoIdentity = errors.New("no identity in context")

func (d *MCPDeps) listDatasources(ctx context.Context, id appmcp.Identity) ([]model.DatasourceBrief, error) {
	if id.UserID == 0 {
		return nil, errNoIdentity
	}
	// 管理角色免授权：与 GET /grants/mine 同一口径，不另写一套
	if id.Role.IsPrivileged() {
		return d.Grants.AllDatasources(ctx)
	}
	return d.Grants.MyDatasources(ctx, id.UserID)
}

func (d *MCPDeps) listDatabases(ctx context.Context, id appmcp.Identity, dsID int64) (appmcp.DatabasesResult, error) {
	names, nonEmpty, scanMaxKeys, isRedis, err := d.Metadata.databasesForTool(ctx, id.UserID, dsID)
	if err != nil {
		return appmcp.DatabasesResult{}, err
	}
	return appmcp.DatabasesResult{
		Items: names, NonEmpty: nonEmpty, ScanMaxKeys: scanMaxKeys, IsRedis: isRedis,
	}, nil
}

func (d *MCPDeps) listSchemas(ctx context.Context, id appmcp.Identity, dsID int64, database string) ([]string, error) {
	return d.Metadata.schemasForTool(ctx, id.UserID, dsID, database)
}

func (d *MCPDeps) listTables(ctx context.Context, id appmcp.Identity, dsID int64, database, schema string) ([]string, error) {
	return d.Metadata.tablesForTool(ctx, id.UserID, dsID, database, schema)
}

func (d *MCPDeps) listColumns(ctx context.Context, id appmcp.Identity, dsID int64, database, schema, table string) ([]string, error) {
	return d.Metadata.columnsForTool(ctx, id.UserID, dsID, database, schema, table)
}

// ensureVisible 是**所有** MCP 工具统一的前置判定：这个身份到底能不能碰这个数据源。
//
// 为什么查询工具也必须过它：原来只有 metadata 三件套走 datasourceForTool，
// 查询工具直接进 querysvc 的库级鉴权。两条路径对「数据源存在性」的答复不同
// （「数据源不存在或无权限」vs「你对目标库没有查询授权」），模型据此能区分
// 「存在但没授权」与「不存在」——那正是 datasourceForTool 想堵的枚举口子。
// 同一批工具对同一件事必须只有一种说法。
func (d *MCPDeps) ensureVisible(ctx context.Context, uid, datasourceID int64) error {
	if d.Metadata == nil {
		return &toolInputError{"元数据服务未配置"}
	}
	_, err := d.Metadata.datasourceForTool(ctx, uid, datasourceID)
	return err
}

// handlerFor 取一个连到目标 database 的连接，并回传数据源行。
//
// 回传数据源行是必须的：querysvc 拼鉴权对象要知道类型（PG 五段、其它四段）。
func (d *MCPDeps) handlerFor(datasourceID int64, database string) (adapter.Adapter, *model.Datasource, error) {
	if d.Query == nil || d.Query.Service == nil || d.Query.Factory == nil {
		return nil, nil, fmt.Errorf("query service not configured")
	}
	ad, ds, err := d.Query.Factory(datasourceID, database)
	if err != nil {
		// 不把构造失败的原文给模型：里面常带 host / port / 账号
		return nil, nil, &toolInputError{"无法连接该数据源"}
	}
	if ds == nil {
		return nil, nil, fmt.Errorf("datasource row missing")
	}
	return ad, ds, nil
}

func (d *MCPDeps) querySQL(ctx context.Context, id appmcp.Identity, in appmcp.SQLQuery) (*appmcp.QueryOutput, error) {
	if err := d.ensureVisible(ctx, id.UserID, in.DatasourceID); err != nil {
		return nil, err
	}
	ad, ds, err := d.handlerFor(in.DatasourceID, in.Database)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ad.Close() }()
	res, err := d.Query.Service.ExecuteSQL(ctx, querysvc.SQLRequest{
		Subject:        SubjectOf(id.UserID),
		ActorID:        id.UserID,
		ActorRole:      string(id.Role),
		ActorName:      id.Username,
		DatasourceID:   in.DatasourceID,
		DatasourceType: ds.Type,
		Database:       in.Database,
		Schema:         in.Schema,
		SQL:            in.SQL,
		RowLimit:     in.RowLimit,
		IP:           id.IP,
		UserAgent:    id.UA,
		Source:       "mcp",
	}, ad)
	if err != nil {
		return nil, mcpQueryError(err)
	}
	return toQueryOutput(res), nil
}

func (d *MCPDeps) queryMongo(ctx context.Context, id appmcp.Identity, in appmcp.MongoQuery) (*appmcp.QueryOutput, error) {
	if err := d.ensureVisible(ctx, id.UserID, in.DatasourceID); err != nil {
		return nil, err
	}
	// 第三个参数是原生命令（如 db.users.find({}).sort({"_id":-1}).limit(10)）。
	// 此前这里硬传空串，MCP 侧永远只能用「集合+过滤条件」一种形态，
	// 排序/链式调用等只存在于命令里的能力就全被关掉了。
	col, op, args, err := querysvc.NormalizeMongoInput(in.Collection, in.Filter, in.Command)
	if err != nil {
		return nil, &toolInputError{err.Error()}
	}
	// MongoDB 的库随命令传，连接串里的默认库由数据源配置决定：传空串。
	ad, _, err := d.handlerFor(in.DatasourceID, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = ad.Close() }()
	res, err := d.Query.Service.ExecuteMongo(ctx, querysvc.MongoRequest{
		Subject:      SubjectOf(id.UserID),
		ActorID:      id.UserID,
		ActorRole:    string(id.Role),
		ActorName:    id.Username,
		DatasourceID: in.DatasourceID,
		Database:     in.Database,
		Collection:   col,
		Op:           op,
		Args:         args,
		RowLimit:     in.RowLimit,
		IP:           id.IP,
		UserAgent:    id.UA,
	}, ad)
	if err != nil {
		return nil, mcpQueryError(err)
	}
	return toQueryOutput(res), nil
}

func (d *MCPDeps) queryRedis(ctx context.Context, id appmcp.Identity, in appmcp.RedisQuery) (*appmcp.QueryOutput, error) {
	if err := d.ensureVisible(ctx, id.UserID, in.DatasourceID); err != nil {
		return nil, err
	}
	// Redis 的查询逻辑写在 handler 上（要 key 级鉴权 + 连接工厂）。
	// 这里直接调它的共享实现，不重写一份——理由同 Mongo：
	// 两条入口的判定必须同源。
	if d.Redis == nil {
		return nil, fmt.Errorf("redis query not configured")
	}
	rows, cols, truncated, err := d.Redis.queryRedisForTool(ctx, RedisToolArgs{
		UserID:       id.UserID,
		Role:         id.Role,
		DatasourceID: in.DatasourceID,
		DB:           in.DB,
		Key:          in.Key,
		Pattern:      in.Pattern,
		RowLimit:     in.RowLimit,
	})
	if err != nil {
		return nil, err
	}
	return &appmcp.QueryOutput{
		Columns:   cols,
		Rows:      rows,
		RowCount:  len(rows),
		Truncated: truncated,
	}, nil
}

func (d *MCPDeps) submitChange(ctx context.Context, id appmcp.Identity, in appmcp.CreateTicketInput) (*appmcp.TicketResult, error) {
	// 同一口径：不存在与无权限给同一句，别让「提工单」成为枚举数据源的探针。
	if err := d.ensureVisible(ctx, id.UserID, in.DatasourceID); err != nil {
		return nil, err
	}
	if d.Change == nil {
		return nil, fmt.Errorf("change service not configured")
	}
	// 复用共享建单编排：探写权限、逐条快照、生成回滚，一样都不少。
	// 这里**不另写一份**：MCP 与网页走的必须是同一条路径，否则
	// 「网页拒了、MCP 放过」（或反过来）只是时间问题。
	res, err := d.Change.createTicket(ctx, Actor{
		UserID:    id.UserID,
		Username:  id.Username,
		Role:      id.Role,
		IP:        id.IP,
		UserAgent: id.UA,
	}, CreateTicketInput{
		DatasourceID: in.DatasourceID,
		Database:     in.Database,
		DBName:       in.DBName,
		Description:  in.Description,
		Statements:   in.Statements,
	})
	if err != nil {
		// createTicket 用 *inputError 标记了「用户能改的问题」，
		// 它实现了 appmcp.UserInputError，mcp 包据此决定是否原样给模型。
		return nil, err
	}

	// 建单成功之后的两件跨切面动作：审计与通知。
	//
	// 网页那条路径（ChangeTicketHandler.Create）一直有这两步，MCP 这条一直没有——
	// 结果就是「通过 MCP 提的单子，DBA 群里收不到任何消息」。工单落库了却没人知道，
	// 只能等审批人自己想起来去刷页面，这是功能缺失，不是配置问题。
	//
	// 放在这里而不是塞进 createTicket 里：createTicket 的语义是「建单编排」，
	// 它不该知道「怎么通知人」；而且两条入口对失败的反应不同——网页能把 500 回给
	// 用户，MCP 只能把错误交给模型。审计与通知在两边都是「落库之后，吞掉错误」。
	//
	// IP / UA 用令牌调用方的真实来源（identityBridge 已经从请求里取出来了），
	// 这样审计里能看出「这次是网页点的还是脚本提的」。
	d.afterTicketCreated(id, res)
	return &appmcp.TicketResult{
		TicketID:       res.TicketID,
		StatementCount: res.StatementCount,
	}, nil
}

// afterTicketCreated 给 MCP 建出来的工单补上审计与通知。
//
// 这两件事在网页那条路径（ChangeTicketHandler.Create）里一直是有的，
// MCP 这条一直缺：工单落库了，DBA 群里收不到任何消息，只能等审批人
// 自己想起来去刷页面。功能缺失，不是配置问题。
//
// 任何一个环节失败都只写日志：工单已经落库，此时让工具调用返回错误，
// 模型会以为没建成而重试——重试就是第二张一模一样的工单。
func (d *MCPDeps) afterTicketCreated(id appmcp.Identity, res *BuildTicketResult) {
	if res == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("mcp submit_change_ticket: recover from audit/notify (ignored): %v", r)
		}
	}()

	// 独立 ctx：令牌调用方经常在拿到响应后立刻断开，
	// 请求 ctx 一取消，这两条本该留痕的记录就都写不进去了。
	actx, acancel := context.WithTimeout(context.Background(), changeAuditTimeout)
	defer acancel()
	d.writeTicketAudit(actx, id, res)

	// 通知 DBA 群。正文口径与网页完全一致：单据号、数据源、目标库、条数，
	// 不含变更说明与 SQL（群消息会被转发、截图，平台管不到）。
	// actor 用真实提交人：notify.send 审计靠它与 change.submit 对上人。
	deliverChangeSubmitted(id.UserID, id.Username, res)
}

// writeTicketAudit 落一条 change.submit。
//
// detail 的字段名与网页那条（ChangeTicketHandler.Create）逐一对齐：
// 审计页按 ticket_id 归集、按 sql 渲染首条语句，字段名不一致就会显示成空白。
// 额外加 source=mcp，用来回答「这张单子是网页点的还是脚本提的」。
func (d *MCPDeps) writeTicketAudit(ctx context.Context, id appmcp.Identity, res *BuildTicketResult) {
	if d.Audit == nil {
		log.Printf("mcp submit_change_ticket: Audit not configured, ticket %d has no audit record", res.TicketID)
		return
	}
	detail := map[string]any{
		"ticket_id":   res.TicketID,
		"database":    res.Database,
		"db_name":     res.DBName,
		// 用 res.Description（已 trim 的落库值），不是入参原文：
		// 网页入口记的就是落库值，两边不一致会让「按说明检索」漏掉 MCP 的单子。
		"description": res.Description,
		"statements":  res.StatementCount,
		"sql_list":    res.SQLList,
		"source":      "mcp",
	}
	// sql 与网页那条同名同义：都取首条。空列表时不写这个键
	// （firstSQL 返回空串也不写，避免审计页显示成一条空语句）。
	if sql := firstSQL(res); sql != "" {
		detail["sql"] = sql
	}
	// 对象三元组用与网页同一条推导函数，不在这里手工拼：
	// 手工拼的那一份不会跟着规则改，分叉后只表现为「审计页按对象查少几条」。
	object, objectType, objectID := auditObjectFor(res.DatasourceID, detail)
	err := d.Audit.Record(ctx, querysvc.AuditEvent{
		ActorID:    id.UserID,
		ActorName:  id.Username,
		ActorRole:  string(id.Role),
		Action:     "change.submit",
		Object:     object,
		ObjectType: objectType,
		ObjectID:   objectID,
		Detail:     detail,
		IP:         id.IP,
		UserAgent:  id.UA,
	})
	if err != nil {
		// 吞掉：工单已经建好了，审计失败不该让模型以为没建成。
		log.Printf("mcp submit_change_ticket: audit ticket %d: %v", res.TicketID, err)
	}
}

// toQueryOutput 把 adapter.QueryResult 转成 mcp 包的结果形态。
//
// 行列直接沿用（[][]interface{} 与 [][]any 是同一类型），
// 不做逐格转换——那只是把同一份数据再复制一遍，大结果集上是纯浪费。
func toQueryOutput(r *adapter.QueryResult) *appmcp.QueryOutput {
	if r == nil {
		return nil
	}
	return &appmcp.QueryOutput{
		Columns: r.Columns, Rows: r.Rows, RowCount: r.RowCount,
		Truncated: r.Truncated, ElapsedMs: r.ElapsedMs,
	}
}

// toolInputError 标记「调用方输入问题」，mcp 侧会把它原样回给模型。
//
// UserActionable 是**跨包**的判定出口：internal/mcp 里用 errors.As 到
// appmcp.UserInputError 接口来判断「这条错误该原样告诉模型，还是脱敏后给」。
// 加这个方法不要省——没有它，「库名拼错」会变成一句笼统的「查询失败」。
type toolInputError struct{ msg string }

func (e *toolInputError) Error() string { return e.msg }

// UserActionable 表示「改参数就能解决」。
func (e *toolInputError) UserActionable() bool { return true }

// mcpQueryError 把 querysvc 的错误翻成模型能读懂的话。
//
// 权限与时长的原因要说清楚（模型据此决定是换库还是收窄），
// 但不暴露「你缺哪个库的权限」之外的任何拓扑信息。
func mcpQueryError(err error) error {
	switch {
	case errors.Is(err, querysvc.ErrForbidden):
		return &toolInputError{"你对目标库没有查询授权。请先用 list_databases 查看有权限的库，或到 DataWarden 网页申请授权。"}
	case errors.Is(err, querysvc.ErrNoDatabase):
		return &toolInputError{"请指定 database（库名；Redis 用 db 号）"}
	case errors.Is(err, querysvc.ErrNoSchema):
		return &toolInputError{"PostgreSQL 需要指定 schema。请先用 list_schemas 查看该库下的 schema。"}
	case errors.Is(err, querysvc.ErrNoCollection):
		return &toolInputError{"请指定 collection"}
	case errors.Is(err, querysvc.ErrNotReadOnly):
		return &toolInputError{"只允许只读语句。写操作请用 submit_change_ticket 提交工单。"}
	}
	// adapter 的解析错误（链式方法不支持、排序方向非法、括号不配对……）已经包了
	// UserInputError：它们改命令就能解决，原样告诉模型。不桥接的话会落进
	// failureOf 的通用分支，被脱敏截断成一句「查询失败：…」，模型无从下手。
	var uie *adapter.UserInputError
	if errors.As(err, &uie) {
		// Err 为 nil 时 Error() 会 panic：兜一句固定文案，别让 500 冒出去。
		if uie.Err == nil {
			return &toolInputError{"命令解析失败，请检查 command 写法"}
		}
		return &toolInputError{uie.Error()}
	}
	return err
}
