package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/authz"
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
	// GrantRequests / Applyable 是授权申请四件套（列表 / 提交 / 我的申请 / 撤销）
	// 的持久化与数据源来源，类型与 GrantRequestHandler 上的是**同一组接口**：
	// 两条入口走同一套校验，不会出现「网页拒了、MCP 放过」。
	//
	// 故意不直接把 *GrantRequestHandler 装进来：那个 handler 的方法全是
	// gin 形态（要 *gin.Context 才能发通知与写审计），MCP 侧没有 gin 上下文。
	GrantRequests GrantRequestStore
	Applyable     ApplyableDatasourceLister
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
	if d.GrantRequests == nil || d.Applyable == nil {
		// 缺了不会让服务起不来，但四个授权工具会全部返回「服务未配置」，
		// 而模型会把它当成「没有可申请的数据源」——静默的功能缺失最贵。
		log.Printf("mcp: GrantRequests/Applyable not configured — grant tools (list_applyable_datasources / request_grant / list_grant_requests / cancel_grant_request) will be unavailable")
	}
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
		ListApplyable:      d.listApplyable,
		RequestGrant:       d.requestGrant,
		ListGrantRequests:  d.listGrantRequests,
		CancelGrantRequest: d.cancelGrantRequest,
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

// 元数据四件套的审计与网页侧同口径（metadata_handler.go 的 datasource.databases /
// datasource.schemas）：成功记条数，失败记 error。
//
// 失败分支写 detail.result（mcpMetaResult）：网页侧本轮已补齐，MCP 侧不补的话
// 这 4 条 action 的失败记录在审计页「结果」维度会被归成「成功」，
// DBA「只看被拒绝的」排查越权会得到空结果。
//
// 早先这里写的是「*ForTool 合并了文案，改动面远超本轮」——那是错的：
// 只有 datasourceForTool 合并（防枚举），schemasForTool / columnsForTool 的
// 拒绝文案本来就是可区分的固定串。真正做不到的是「靠 error 文案之外的东西判」
// （驱动错误文案会变），所以 mcpMetaResult 只匹配**本包自己写死的拒绝文案**。
//
// 补它的理由：AI 客户端「看了哪个库的哪张表结构」是数据探查的完整链条，
// 此前只有一条不含库名/表名的 mcp.call——事后答不出它枚举了什么。
func (d *MCPDeps) listDatabases(ctx context.Context, id appmcp.Identity, dsID int64) (appmcp.DatabasesResult, error) {
	names, nonEmpty, scanMaxKeys, isRedis, err := d.Metadata.databasesForTool(ctx, id.UserID, dsID)
	if err != nil {
		d.auditTool(ctx, id, "datasource.databases", dsID, map[string]any{
			"error":  err.Error(),
			"result": mcpMetaResult(err),
		})
		return appmcp.DatabasesResult{}, err
	}
	d.auditTool(ctx, id, "datasource.databases", dsID, map[string]any{"count": len(names)})
	return appmcp.DatabasesResult{
		Items: names, NonEmpty: nonEmpty, ScanMaxKeys: scanMaxKeys, IsRedis: isRedis,
	}, nil
}

func (d *MCPDeps) listSchemas(ctx context.Context, id appmcp.Identity, dsID int64, database string) ([]string, error) {
	names, err := d.Metadata.schemasForTool(ctx, id.UserID, dsID, database)
	if err != nil {
		d.auditTool(ctx, id, "datasource.schemas", dsID, map[string]any{
			"database": database,
			"error":    err.Error(),
			"result":   mcpMetaResult(err),
		})
		return nil, err
	}
	d.auditTool(ctx, id, "datasource.schemas", dsID, map[string]any{
		"database": database,
		"count":    len(names),
	})
	return names, nil
}

func (d *MCPDeps) listTables(ctx context.Context, id appmcp.Identity, dsID int64, database, schema string) ([]string, error) {
	names, granted, err := d.Metadata.tablesForTool(ctx, id.UserID, dsID, database, schema)
	if err != nil {
		d.auditTool(ctx, id, "datasource.tables", dsID, map[string]any{
			"database": database,
			"schema":   schema,
			"error":    err.Error(),
			"result":   mcpMetaResult(err),
		})
		return nil, err
	}
	if !granted {
		// 零授权：与网页侧 /tables 同口径记 denied（响应仍是空清单）。
		// 不记的话 MCP 侧的表枚举探查在审计「结果」维度会被归成成功。
		//
		// ⚠ 这里的 error 刻意**硬编码**成与网页侧同一个英文串，而不是走
		// mcpMetaResult：那条路径按 mcpDeniedTexts 匹配中文拒绝文案，这条分支
		// 没有 err 可喂。别为了「统一」改成走 mcpMetaResult——那会静默降级成
		// failed（该英文串不在 mcpDeniedTexts 里）。
		d.auditTool(ctx, id, "datasource.tables", dsID, map[string]any{
			"database": database,
			"schema":   schema,
			"error":    "no permission on this database",
			"result":   "denied",
		})
		return names, nil
	}
	d.auditTool(ctx, id, "datasource.tables", dsID, map[string]any{
		"database": database,
		"schema":   schema,
		"count":    len(names),
	})
	return names, nil
}

func (d *MCPDeps) listColumns(ctx context.Context, id appmcp.Identity, dsID int64, database, schema, table string) ([]string, error) {
	names, err := d.Metadata.columnsForTool(ctx, id.UserID, dsID, database, schema, table)
	if err != nil {
		d.auditTool(ctx, id, "datasource.columns", dsID, map[string]any{
			"database": database,
			"schema":   schema,
			"table":    table,
			"error":    err.Error(),
			"result":   mcpMetaResult(err),
		})
		return nil, err
	}
	d.auditTool(ctx, id, "datasource.columns", dsID, map[string]any{
		"database": database,
		"schema":   schema,
		"table":    table,
		"count":    len(names),
	})
	return names, nil
}

// mcpDeniedTexts 是**本包自己写死的拒绝文案**（toolInputError 的固定串）。
//
// 刻意不匹配驱动错误文案：它们随驱动版本变化，拿来判会让分档静默漂移。
// 代价是这里的清单必须与各 *ForTool 的文案同步——由 TestMCPMetaResult 钉住。
var mcpDeniedTexts = []string{
	"数据源不存在或无权限",  // datasourceForTool：防枚举，与「不存在」合并
	"你对该库没有查询授权",  // schemasForTool
	"你对这张表没有查询授权", // columnsForTool
}

// mcpMetaResult 给 MCP 元数据工具的失败审计分结果维度：denied / failed。
//
// 未知一律 failed：猜成 denied 会制造假阳性越权告警，猜成 failed 至少不冤枉人
// （与后端 metadataFailedVariant 缺 result 键时的同一取向）。
func mcpMetaResult(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, t := range mcpDeniedTexts {
		if strings.Contains(msg, t) {
			return "denied"
		}
	}
	return "failed"
}

// auditTool 给 MCP 工具写一条业务审计（不是 mcp.call 那条流水）。
//
// 为什么需要它：MCP 侧没有 gin 上下文，身份只能从 Identity 带下来；而且
// **不能复用请求 ctx**——客户端断连 / 超时会让它取消，而审计失败是被吞掉的，
// 表现为「它查过了、审计一条没落」。口径与 RedisHandler.auditTool 一致。
//
// source 固定写 "mcp"：审计页按来源入口筛选是 detail->>'source' 精确匹配，
// 缺键会让这条记录在两个入口下都不命中。
func (d *MCPDeps) auditTool(ctx context.Context, id appmcp.Identity, action string, dsID int64, detail map[string]any) {
	// 写入器必须走显式注入的 d.Audit，**不能**走包级 auditDeps：后者是
	// NewRouter 时才赋值的，而 MCPDeps 在 main 里更早构造、测试里也常绕开
	// NewRouter 直接拼。走包级会让「只装 MCPDeps.Audit」的装配下本函数新增的
	// 全部审计点静默全丢——而 writeTicketAudit / writeGrantCancelAudit 用的是
	// d.Audit，两条路径会行为不一致（那正是 MCPDeps.Audit 注释警告的坑）。
	if d.Audit == nil {
		// 与 writeTicketAudit 同口径：装配漏了必须喊一声。静默返回的话，
		// 「动作生效了、审计一条没落」事后没有任何线索能解释为什么少了这条记录。
		log.Printf("mcp %s: Audit not configured, no audit record (datasource %d)", action, dsID)
		return
	}
	// 拷贝一份再写 source：**不能**直接改调用方传进来的 map。
	// 调用点若复用同一个 map（或之后还要读它），直写会把它污染成带 source 的形态。
	merged := make(map[string]any, len(detail)+1)
	for k, v := range detail {
		merged[k] = v
	}
	merged["source"] = "mcp"
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mcpAuditTimeout)
	defer cancel()
	auditActorEventWith(actx, d.Audit, auditActor{
		ID:   id.UserID,
		Name: id.Username,
		Role: string(id.Role),
		IP:   id.IP,
		UA:   id.UA,
	}, action, dsID, merged)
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

// ensureLibraryVisible 在**建连之前**判「这个身份能不能碰这个库」。
//
// 与 query_handler.precheckSQL 同一理由：工厂按请求里的 database 连库，
// 白名单闸门就在工厂里，不先判的话，有部分授权的调用方能靠两条不同的响应
// 试出库名是否在白名单里（白名单外「无法连接该数据源」，白名单内 querysvc 的
// 无权限文案）——而 list_databases 是刻意按授权过滤掉这些库名的。
//
// 与 ensureVisible 的分工：ensureVisible 判「这个数据源存不存在 / 你看不看得见」
// （数据源级），这里判「这个库你能不能碰」（库级 + 白名单）。
//
// 文案刻意统一成一句：分档就是探测机。
//
// 第二个返回值是**审计用的 reason**。前三个取值与网页侧 precheckSQL 逐字对齐
// （"datasource missing" / "no grant" / "no schema declared"）；后两个是 MCP 独有：
// "datasource read failed"（网页侧读失败回 500 且不写审计）与 "not in whitelist"
// （网页侧由工厂拦下，同样不写审计）。别把注释写成「全部逐字对齐」——
// 后人会以为网页侧也有这两档，去网页侧找不到时以为代码坏了。
//
// 为什么必须单独返回：给模型的错误文案刻意合并成一句（防探测），但审计是给
// DBA 看的——合并之后事后就分不清「真无权限」与「参数没填 schema」，
// 而两者的处置完全不同（前者该申请授权，后者改参数重试即可）。
func (d *MCPDeps) ensureLibraryVisible(ctx context.Context, uid, datasourceID int64, database, schema string) (error, string) {
	if d.Metadata == nil || d.Metadata.Store == nil || d.Metadata.Enforcer == nil {
		return nil, ""
	}
	// GetForEdit：只需要类型与白名单，与密码无关（工厂仍用严格的 Get）。
	ds, err := d.Metadata.Store.GetForEdit(ctx, datasourceID)
	if err != nil {
		// 读失败 ≠ 不存在：平台库瞬断时说成「不存在或无权限」会让模型去核对
		// 数据源名、甚至让用户找 DBA，而真相只是连不上。原文只进日志。
		if !isDatasourceMissing(err) {
			log.Printf("mcp query precheck: read datasource %d: %v", datasourceID, err)
			return errors.New("读取数据源失败"), "datasource read failed"
		}
		return &toolInputError{"数据源不存在或无权限"}, "datasource missing"
	}
	if ds == nil {
		return &toolInputError{"数据源不存在或无权限"}, "datasource missing"
	}
	if ds.Type == model.TypePostgreSQL && strings.TrimSpace(schema) == "" {
		// 缺 schema 先按「schema 段通配」判权限，避免靠不同文案探出类型与存在性
		if !d.Metadata.allowed(uid, ds, database, "*", "*") {
			return &toolInputError{"数据源不存在或无权限"}, "no grant"
		}
		return &toolInputError{"PostgreSQL 需要指定 schema。请先用 list_schemas 查看该库下的 schema。"}, "no schema declared"
	}
	if !d.Metadata.allowed(uid, ds, database, schema, "*") {
		return &toolInputError{"数据源不存在或无权限"}, "no grant"
	}
	// 白名单判定放在**库级授权之后**：
	//
	// 走到这里的调用方已经通过库级授权（整源授权或该库授权），他本来就能用
	// list_databases 看到白名单内的库；此时再把白名单外的库说成「不存在或无权限」
	// 没有防探测收益，只会让模型以为数据源没了而反复重试（网页同场景回的是
	// 400「数据源未开放库 X」）。
	if !ds.AllowsDatabase(database) {
		return &toolInputError{"该数据源未开放库 " + database + "（不在库白名单内）"}, "not in whitelist"
	}
	return nil, ""
}

// errQueryNotConfigured 表示查询侧依赖没装配齐（d.Query / Service / Factory 缺一）。
//
// 单独成哨兵是为了让**审计**能区分「部署缺陷」与「目标库连不上」：两者对 DBA 的
// 处置完全不同（改部署 vs 查网络 / 账号），而 handlerFor 给模型的是同一句
// 「无法连接该数据源」（刻意合并，防探测）。与 queryRedis 的 "not configured" 同口径。
var errQueryNotConfigured = errors.New("query service not configured")

// handlerFor 取一个连到目标 database 的连接，并回传数据源行。
//
// 回传数据源行是必须的：querysvc 拼鉴权对象要知道类型（PG 五段、其它四段）。
func (d *MCPDeps) handlerFor(datasourceID int64, database string) (adapter.Adapter, *model.Datasource, error) {
	if d.Query == nil || d.Query.Service == nil || d.Query.Factory == nil {
		return nil, nil, errQueryNotConfigured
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
	// 早退分支必须自己写审计：这些判定都发生在 querysvc 之前，而语句原文只在
	// querysvc 里落库。网页侧同类预检拒绝写的是 query.denied + sql + stage=precheck
	// （query_handler.go 的 auditDenied），MCP 侧不补的话「AI 试图执行但被拦下的
	// 语句」在审计里只剩一条不含语句的 mcp.call——而那恰恰是最该留痕的一类。
	if err := d.ensureVisible(ctx, id.UserID, in.DatasourceID); err != nil {
		d.auditTool(ctx, id, "query.denied", in.DatasourceID, map[string]any{
			"datasource_id": in.DatasourceID,
			"database":      in.Database,
			"schema":        in.Schema,
			"sql":           in.SQL,
			"stage":         "precheck",
			"reason":        "datasource not visible",
		})
		return nil, err
	}
	// 库级 + 白名单预检必须在建连之前（见 ensureLibraryVisible）。
	if err, reason := d.ensureLibraryVisible(ctx, id.UserID, in.DatasourceID, in.Database, in.Schema); err != nil {
		d.auditTool(ctx, id, "query.denied", in.DatasourceID, map[string]any{
			"datasource_id": in.DatasourceID,
			"database":      in.Database,
			"schema":        in.Schema,
			"sql":           in.SQL,
			"stage":         "precheck",
			"reason":        reason,
		})
		return nil, err
	}
	ad, ds, err := d.handlerFor(in.DatasourceID, in.Database)
	if err != nil {
		// reason 分档：装配缺失（部署缺陷）与目标库连不上是两回事，
		// 合并成 "connect failed" 会把 DBA 引去查网络 / 账号，而真相是没装配。
		reason := "connect failed"
		if errors.Is(err, errQueryNotConfigured) {
			reason = "not configured"
		}
		d.auditTool(ctx, id, "query.failed", in.DatasourceID, map[string]any{
			"datasource_id": in.DatasourceID,
			"database":      in.Database,
			"schema":        in.Schema,
			"sql":           in.SQL,
			"reason":        reason,
		})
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
	// 早退分支补审计，理由同 querySQL。注意此时还没过 NormalizeMongoInput，
	// args 只能记**原始入参**（命令行优先，与归一后的口径一致）。
	rawArgs := in.Command
	if rawArgs == "" {
		rawArgs = in.Filter
	}
	if err := d.ensureVisible(ctx, id.UserID, in.DatasourceID); err != nil {
		d.auditTool(ctx, id, "mongo.denied", in.DatasourceID, map[string]any{
			"datasource_id": in.DatasourceID,
			"database":      in.Database,
			"collection":    in.Collection,
			"args":          rawArgs,
			"stage":         "precheck",
			"reason":        "datasource not visible",
		})
		return nil, err
	}
	// 第三个参数是原生命令（如 db.users.find({}).sort({"_id":-1}).limit(10)）。
	// 此前这里硬传空串，MCP 侧永远只能用「集合+过滤条件」一种形态，
	// 排序/链式调用等只存在于命令里的能力就全被关掉了。
	col, op, args, err := querysvc.NormalizeMongoInput(in.Collection, in.Filter, in.Command)
	if err != nil {
		d.auditTool(ctx, id, "mongo.denied", in.DatasourceID, map[string]any{
			"datasource_id": in.DatasourceID,
			"database":      in.Database,
			"collection":    in.Collection,
			"args":          rawArgs,
			"stage":         "precheck",
			"reason":        "invalid input",
			"error":         err.Error(),
		})
		return nil, &toolInputError{err.Error()}
	}
	// MongoDB 的库随命令传，连接串里的默认库由数据源配置决定：传空串。
	ad, _, err := d.handlerFor(in.DatasourceID, "")
	if err != nil {
		// reason 分档同 querySQL：装配缺失与连不上必须能分开查。
		reason := "connect failed"
		if errors.Is(err, errQueryNotConfigured) {
			reason = "not configured"
		}
		d.auditTool(ctx, id, "mongo.failed", in.DatasourceID, map[string]any{
			"datasource_id": in.DatasourceID,
			"database":      in.Database,
			"collection":    col,
			"op":            op,
			"args":          args,
			"reason":        reason,
		})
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
		// 与 querySQL 同口径：MCP 入口的查询必须能被来源筛选单独捞出来。
		Source: "mcp",
	}, ad)
	if err != nil {
		return nil, mcpQueryError(err)
	}
	return toQueryOutput(res), nil
}

func (d *MCPDeps) queryRedis(ctx context.Context, id appmcp.Identity, in appmcp.RedisQuery) (*appmcp.QueryOutput, error) {
	// 早退分支补审计，理由同 querySQL：queryRedisForTool 的鉴权在它自己内部，
	// 这里拦下的话它一条都不会写。
	if err := d.ensureVisible(ctx, id.UserID, in.DatasourceID); err != nil {
		d.auditTool(ctx, id, "redis.denied", in.DatasourceID, map[string]any{
			"db":      in.DB,
			"key":     in.Key,
			"pattern": in.Pattern,
			"stage":   "precheck",
			"reason":  "datasource not visible",
		})
		return nil, err
	}
	// Redis 的查询逻辑写在 handler 上（要 key 级鉴权 + 连接工厂）。
	// 这里直接调它的共享实现，不重写一份——理由同 Mongo：
	// 两条入口的判定必须同源。
	if d.Redis == nil {
		// 装配缺失也要留痕：与建连失败同口径（redis.failed）。不补的话
		// 「AI 试图查但服务没配好」在审计里一条都没有，而它是部署缺陷，
		// 恰恰最需要事后能查到。
		d.auditTool(ctx, id, "redis.failed", in.DatasourceID, map[string]any{
			"db":      in.DB,
			"key":     in.Key,
			"pattern": in.Pattern,
			"reason":  "not configured",
		})
		return nil, fmt.Errorf("redis query not configured")
	}
	// Username / IP / UA 必须带下去：queryRedisForTool 现在要写审计，
	// 而 MCP 侧没有 gin 上下文，缺了这三样审计里的操作人与来源 IP 就是空的。
	rows, cols, truncated, err := d.Redis.queryRedisForTool(ctx, RedisToolArgs{
		UserID:       id.UserID,
		Role:         id.Role,
		Username:     id.Username,
		IP:           id.IP,
		UA:           id.UA,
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

// ---------- 授权申请四件套 ----------
//
// 与网页（GrantRequestHandler）共用同一组 store 接口，校验顺序也刻意一致：
// 角色 → 数据源是否可读 → 免申请开关 → 是否开放申请 → 天数 → 重复申请 → 落库。
// 顺序本身是语义：open_query 必须排在 apply_enabled 之前，否则
// 「这个源免申请」会被误报成「这个源不开放申请」（见 GrantRequestHandler.Create）。

// grantUnavailableMsg 是「这个数据源不能申请」的统一说法。
//
// 刻意把「不存在」与「不开放申请」**合并成同一句**：其余 MCP 工具统一走
// ensureVisible，对「不存在」与「无权限」给同一句「数据源不存在或无权限」，
// 为的是堵住「按整数 id 枚举数据源」的口子。授权申请这条路径一旦分档
// （不存在 / 不开放 / 可申请），模型就能据此探出「apply_enabled=false 的
// 数据源存在」——而 list_applyable_datasources 只暴露开放申请的那些。
//
// 合并之后仍然可行动：模型的下一步是「换数据源或让用户找 DBA」，
// 两种情况下的处置完全一样，不需要区分。
const grantUnavailableMsg = "该数据源不存在或未开放授权申请"

// grantNotConfigured 是四个授权工具共用的装配缺失提示。
//
// 用 toolInputError 而不是普通 error：模型读到「服务未配置」才知道要改用网页，
// 而脱敏后的通用文案会让它以为「没有可申请的数据源」。
func (d *MCPDeps) grantNotConfigured() error {
	return &toolInputError{"授权申请服务未配置，请到 DataWarden 网页申请授权"}
}

// listApplyable 返回可申请的数据源（已裁剪掉主机 / 端口 / 账号）。
func (d *MCPDeps) listApplyable(ctx context.Context, id appmcp.Identity) ([]appmcp.ApplyableDatasource, error) {
	if id.UserID == 0 {
		return nil, errNoIdentity
	}
	if d.Applyable == nil || d.GrantRequests == nil {
		return nil, d.grantNotConfigured()
	}
	// 管理角色免授权：与 Create 的拒绝同一口径、同一句文案。
	// 列表也拒，而不是给一份「你其实用不上」的清单——模型会照着它去申请，
	// 然后在 request_grant 上被同一句话再拒一次。
	if id.Role.IsPrivileged() {
		return nil, &toolInputError{"当前角色已拥有全部数据源的查询权限，无需提交授权申请"}
	}
	items, err := d.Applyable.ListApplyable(ctx)
	if err != nil {
		// 原文可能带库名 / 密钥指纹，**只进日志**（与网页 ListApplyable 一致）。
		// 这里不能把它包进 error 返回：mcp 包的 redactNativeError 只遮
		// host:port / 裸 IP / 带点号的限定名 / 凭据，遮不住
		// `relation "grant_request"` 这类无点号标识，模型会读到内部结构。
		log.Printf("mcp list_applyable_datasources: %v", err)
		return nil, errors.New("查询可申请数据源失败")
	}
	// 查「已申请」集合失败不整体报错：此时最多是 applied 标记缺失，
	// 真去申请会在 requestGrant 被挡回来——与网页 ListApplyable 同一降级方向。
	applied, err := d.GrantRequests.AppliedDatasourceIDs(ctx, id.UserID)
	if err != nil {
		applied = nil
	}
	out := make([]appmcp.ApplyableDatasource, 0, len(items))
	for _, ds := range items {
		out = append(out, appmcp.ApplyableDatasource{
			ID: ds.ID, Name: ds.Name, Type: string(ds.Type), Description: ds.Description,
			MaxApplyDays: ds.MaxApplyDays,
			Applied:      applied[ds.ID],
			OpenQuery:    ds.OpenQuery,
		})
	}
	return out, nil
}

// requestGrant 提交一张授权申请单。
func (d *MCPDeps) requestGrant(ctx context.Context, id appmcp.Identity, in appmcp.GrantRequestInput) (*appmcp.GrantRequestResult, error) {
	if id.UserID == 0 {
		return nil, errNoIdentity
	}
	if d.Applyable == nil || d.GrantRequests == nil {
		return nil, d.grantNotConfigured()
	}
	if id.Role.IsPrivileged() {
		return nil, &toolInputError{"当前角色已拥有全部数据源的查询权限，无需提交授权申请"}
	}
	// reason 必填。工具层已经查过一次，这里再守一次：deps 是包内可复用的
	// 实现，漏了这条就等于「换个调用点就能提交空理由的单子」。
	if strings.TrimSpace(in.Reason) == "" {
		return nil, &toolInputError{"reason 必填：审批人只看得见这个理由"}
	}

	ds, err := d.Applyable.GetForEdit(ctx, in.DatasourceID)
	if err != nil {
		// 读失败 ≠ 不存在（与网页 Create / promote / createTicket 同一处修正）：
		// 把平台库瞬断报成「数据源不存在」会让人去核对数据源名甚至找管理员重建。
		if !isDatasourceMissing(err) {
			// 原文只进日志（同上：redactNativeError 遮不住内部标识）。
			log.Printf("mcp request_grant: read datasource %d: %v", in.DatasourceID, err)
			return nil, errors.New("读取数据源失败")
		}
		// 不存在：与「不开放申请」**合并成同一句**（见 grantUnavailableMsg）。
		return nil, &toolInputError{grantUnavailableMsg}
	}
	if ds.OpenQuery {
		return nil, &toolInputError{"该数据源已开启免申请查询，无需提交授权申请，可以直接查询"}
	}
	if !ds.ApplyEnabled {
		return nil, &toolInputError{grantUnavailableMsg}
	}
	if in.Days <= 0 || in.Days > ds.MaxApplyDays {
		return nil, &toolInputError{"days 必须在 1 到 " + itoaInt(ds.MaxApplyDays) + " 之间"}
	}
	// 已持有待审申请或生效授权就拒绝重复提交：与网页 Create 用同一个方法判定。
	// 查失败时放行——宁可审批队列里多一条，也不要把「平台库瞬断」变成
	// 「申请提交不了」（网页那边是 `err == nil && applied[...]`，同一口径）。
	applied, err := d.GrantRequests.AppliedDatasourceIDs(ctx, id.UserID)
	if err == nil && applied[in.DatasourceID] {
		return nil, &toolInputError{"该数据源已有待审批的申请或生效中的授权，无需重复申请"}
	}

	reqID, err := d.GrantRequests.Create(ctx, &model.GrantRequest{
		UserID:       id.UserID,
		DatasourceID: in.DatasourceID,
		// 服务端决定，不接受调用方指定（与网页同一理由：旧客户端传的
		// "shop" 会落成只覆盖单库的授权，而界面上两者看起来一样）。
		Scope:     authz.ScopeAllDatabases,
		Days:      in.Days,
		Reason:    in.Reason,
		CanExport: in.CanExport,
	})
	if err != nil {
		log.Printf("mcp request_grant: create for user %d: %v", id.UserID, err)
		return nil, errors.New("提交申请失败")
	}

	// 落库之后才是通知：失败只写日志，绝不让工具报错——
	// 报错会让模型以为没提交成功而重试，重试就是第二张重复申请。
	d.afterGrantRequested(id, reqID, ds, in)

	return &appmcp.GrantRequestResult{
		RequestID:      reqID,
		DatasourceName: ds.Name,
		Days:           in.Days,
		CanExport:      in.CanExport,
	}, nil
}

// afterGrantRequested 给 MCP 提交的申请补上群通知（内含 notify.send 审计）。
func (d *MCPDeps) afterGrantRequested(id appmcp.Identity, reqID int64, ds *model.Datasource, in appmcp.GrantRequestInput) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("mcp request_grant: recover from notify (ignored): %v", r)
		}
	}()
	deliverGrantSubmitted(id.UserID, id.Username, reqID, ds.Name, ds.ID, in.Days, in.CanExport)
}

// listGrantRequests 只返回调用人自己的申请单（与 GET /grant/requests/mine 同源）。
func (d *MCPDeps) listGrantRequests(ctx context.Context, id appmcp.Identity) ([]appmcp.GrantRequestItem, error) {
	if id.UserID == 0 {
		return nil, errNoIdentity
	}
	if d.GrantRequests == nil {
		return nil, d.grantNotConfigured()
	}
	items, err := d.GrantRequests.ListByUser(ctx, id.UserID, 50)
	if err != nil {
		log.Printf("mcp list_grant_requests: %v", err)
		return nil, errors.New("查询申请单失败")
	}
	out := make([]appmcp.GrantRequestItem, 0, len(items))
	for _, r := range items {
		out = append(out, appmcp.GrantRequestItem{
			ID: r.ID, DatasourceID: r.DatasourceID, DatasourceName: r.DatasourceName,
			Days: r.Days, Reason: r.Reason, CanExport: r.CanExport,
			Status: string(r.Status), ReviewComment: r.ReviewComment, CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// cancelGrantRequest 撤销调用人自己的待审申请。
func (d *MCPDeps) cancelGrantRequest(ctx context.Context, id appmcp.Identity, requestID int64) error {
	if id.UserID == 0 {
		return errNoIdentity
	}
	if d.GrantRequests == nil {
		return d.grantNotConfigured()
	}
	if err := d.GrantRequests.Cancel(ctx, requestID, id.UserID); err != nil {
		// 原文只进日志：store 的英文错误带内部 id 格式，而 redactNativeError
		// 遮不住它，模型会读到 `grant request 999 is not pending or not owned by user`。
		log.Printf("mcp cancel_grant_request: cancel %d for user %d: %v", requestID, id.UserID, err)
		// 只在「查得到、且确实属于调用人」时给出可行动的状态文案。
		//
		// 不存在 / 属于别人 / 平台故障一律同一句：grant_request.id 自增，
		// 分档会变成**存在性预言机**——模型据此能枚举出「这个 id 的单子存在
		// 且属于别人」。而且「查不到」既可能是真不存在、也可能是平台库瞬断，
		// 把它说成「不存在」是在谎报（会把人引去核对单号）。
		if r, gerr := d.GrantRequests.Get(ctx, requestID); gerr == nil && r != nil && r.UserID == id.UserID {
			if r.Status != model.RequestPending {
				return &toolInputError{"只有待审批的申请单可以撤销（当前状态：" + string(r.Status) + "）"}
			}
		}
		// 文案要给出下一步：模型拿到一句「无法撤销」很可能换个单号再试一次，
		// 而正确做法是先用 list_grant_requests 核对单号与状态。
		return errors.New("无法撤销该申请单：它可能不存在、不属于你，或暂时无法确认。" +
			"请先用 list_grant_requests 核对自己的申请单号与状态")
	}

	// 撤销已经生效，审计失败不能反过来让工具报错（模型会重试撤销）。
	d.writeGrantCancelAudit(id, requestID)
	return nil
}

// writeGrantCancelAudit 落一条 grant.cancel，字段与网页那条逐一对齐
// （action / datasourceID=0 / detail 只带 request_id），额外加 source=mcp。
func (d *MCPDeps) writeGrantCancelAudit(id appmcp.Identity, requestID int64) {
	if d.Audit == nil {
		log.Printf("mcp cancel_grant_request: Audit not configured, request %d has no audit record", requestID)
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("mcp cancel_grant_request: recover from audit (ignored): %v", r)
		}
	}()
	detail := map[string]any{"request_id": requestID, "source": "mcp"}
	object, objectType, objectID := auditObjectFor(0, detail)
	actx, acancel := context.WithTimeout(context.Background(), changeAuditTimeout)
	defer acancel()
	if err := d.Audit.Record(actx, querysvc.AuditEvent{
		ActorID:    id.UserID,
		ActorName:  id.Username,
		ActorRole:  string(id.Role),
		Action:     "grant.cancel",
		Object:     object,
		ObjectType: objectType,
		ObjectID:   objectID,
		Detail:     detail,
		IP:         id.IP,
		UserAgent:  id.UA,
	}); err != nil {
		log.Printf("mcp cancel_grant_request: audit request %d: %v", requestID, err)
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
