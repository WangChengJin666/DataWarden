package httpapi

import (
	"context"
	"errors"
	"fmt"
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
	return appmcp.New(appmcp.Deps{
		ListDatasources: d.listDatasources,
		ListDatabases:   d.listDatabases,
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

func (d *MCPDeps) listTables(ctx context.Context, id appmcp.Identity, dsID int64, database string) ([]string, error) {
	return d.Metadata.tablesForTool(ctx, id.UserID, dsID, database)
}

func (d *MCPDeps) listColumns(ctx context.Context, id appmcp.Identity, dsID int64, database, table string) ([]string, error) {
	return d.Metadata.columnsForTool(ctx, id.UserID, dsID, database, table)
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

// handlerFor 取一个按数据源构造的连接。
func (d *MCPDeps) handlerFor(datasourceID int64) (adapter.Adapter, error) {
	if d.Query == nil || d.Query.Service == nil || d.Query.Factory == nil {
		return nil, fmt.Errorf("query service not configured")
	}
	ad, err := d.Query.Factory(datasourceID)
	if err != nil {
		// 不把构造失败的原文给模型：里面常带 host / port / 账号
		return nil, &toolInputError{"无法连接该数据源"}
	}
	return ad, nil
}

func (d *MCPDeps) querySQL(ctx context.Context, id appmcp.Identity, in appmcp.SQLQuery) (*appmcp.QueryOutput, error) {
	if err := d.ensureVisible(ctx, id.UserID, in.DatasourceID); err != nil {
		return nil, err
	}
	ad, err := d.handlerFor(in.DatasourceID)
	if err != nil {
		return nil, err
	}
	res, err := d.Query.Service.ExecuteSQL(ctx, querysvc.SQLRequest{
		Subject:      SubjectOf(id.UserID),
		ActorID:      id.UserID,
		ActorRole:    string(id.Role),
		ActorName:    id.Username,
		DatasourceID: in.DatasourceID,
		Database:     in.Database,
		SQL:          in.SQL,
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
	col, op, args, err := querysvc.NormalizeMongoInput(in.Collection, in.Filter, "")
	if err != nil {
		return nil, &toolInputError{err.Error()}
	}
	ad, err := d.handlerFor(in.DatasourceID)
	if err != nil {
		return nil, err
	}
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
		Description:  in.Description,
		Statements:   in.Statements,
	})
	if err != nil {
		// createTicket 用 *inputError 标记了「用户能改的问题」，
		// 它实现了 appmcp.UserInputError，mcp 包据此决定是否原样给模型。
		return nil, err
	}
	return &appmcp.TicketResult{
		TicketID:       res.TicketID,
		StatementCount: res.StatementCount,
	}, nil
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
		return &toolInputError{"请指定 database（库名 / schema；Redis 用 db 号）"}
	case errors.Is(err, querysvc.ErrNoCollection):
		return &toolInputError{"请指定 collection"}
	case errors.Is(err, querysvc.ErrNotReadOnly):
		return &toolInputError{"只允许只读语句。写操作请用 submit_change_ticket 提交工单。"}
	}
	return err
}
