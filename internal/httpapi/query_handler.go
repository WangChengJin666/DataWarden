package httpapi

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"strings"
	"log"
)

// AdapterFactory 按数据源 ID 与目标 database 构造 Adapter。
//
// database 参数是多库改造（迁移 0042）的核心：PostgreSQL 一条连接只绑一个
// database，所以「连哪个库」必须在**构造连接时**就定死，而不是让每个方法
// 各自带一个 database 参数——后者一旦某个调用点漏传，就会静默连到引导库上
// 执行用户语句，那正是「改错库」的生产事故。走工厂参数，签名一变，编译器会
// 把全部调用点逐个指出来。
//
// 各类型的语义：
//   - PostgreSQL：目标 database；留空则用数据源的引导库（再空用 postgres）。
//   - MySQL / MongoDB：忽略（用数据源自己配置的默认库）。
//   - Redis：不走这个工厂（它有 RedisTargetFactory，db 号是另一条路径）。
//
// 第二个返回值是**数据源行**：querysvc 拼鉴权对象必须知道数据源类型
// （PG 五段、其它四段，见 querysvc.SQLAuthzObject），而工厂本来就读过这一行。
// 让每个 handler 各自再查一次，等于多一次往返，外加一个「忘了查就猜类型」的口子。
// 成功时它一定非 nil；拿不到行一律走 error。
type AdapterFactory func(datasourceID int64, database string) (adapter.Adapter, *model.Datasource, error)

type QueryHandler struct {
	Service *querysvc.Service
	Factory AdapterFactory
	// Datasrc / Enforcer 只用于**建连之前**的库级预检（见 precheckSQL）。
	//
	// 为什么需要：工厂按请求里的 database 连库，而白名单闸门就在工厂里。
	// 不预检的话，零授权用户能靠两条不同的报错逐个试库名——
	// 「数据源未开放库 X」（不在白名单）vs「no permission」（在白名单）——
	// 把 /datasources/:id/databases 刻意按授权过滤掉的库名泄露出去。
	//
	// 两者任一为 nil 时跳过预检（保持既有行为，测试夹具常不装）。
	Datasrc  DatasourceStore
	Enforcer querysvc.Enforcer
}

// precheckSQL 在建连之前判「这个人能不能碰这个库」。
//
// 返回 false 时响应已写好（并已写审计），调用方直接 return。
//
// ## 为什么状态码是 409 而不是 403
//
// 403 在本项目里专指「你的身份过期了」：web/src/api/client.ts 的全局拦截器对
// 任何未标 skipAuthRedirect 的 403 都 clearSession() + 跳登录。业务性拒绝
// 一律用 409（见 AGENTS.md）。预检是纯业务拒绝，用 403 会把「这个库没授权」
// 变成「被踢下线」，用户重新登录后点查询还是同样结果——死循环。
//
// ## 为什么「读不到数据源」与「没有权限」合并成同一句
//
// datasource_id 是可枚举的整数，分档就等于给出一个存在性探针（与 MCP 侧
// datasourceForTool 同口径）。
//
// 但**读失败必须单独 500**：平台库瞬断不是「你没权限」，把它说成 409 会让
// 用户去核对数据源名甚至找管理员重建，而真相只是数据库连不上。
func (h *QueryHandler) precheckSQL(c *gin.Context, uid int64, username string, dsID int64, database, schema, sqlText string, tables []string) bool {
	if h.Datasrc == nil || h.Enforcer == nil {
		return true
	}
	// GetForEdit 而不是 Get：预检只需要类型与 id，与密码无关。
	// 换错主密钥不该让所有人的查询都变成「无权限」（工厂仍用严格的 Get，
	// 密码解不开照旧在工厂报错，不构成绕过）。
	ds, err := h.Datasrc.GetForEdit(c.Request.Context(), dsID)
	if err != nil {
		// 只有「这行真的不存在」才并进 409 那一句；其它错误（平台库瞬断、
		// 连接池抖动）必须 500——把故障说成「你没权限」会让人去核对数据源名
		// 甚至找管理员重建，而真相只是数据库连不上。
		if !isDatasourceMissing(err) {
			log.Printf("query precheck: read datasource %d: %v", dsID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
			return false
		}
		h.denyPrecheck(c, uid, username, dsID, database, schema, sqlText, tables, "datasource missing")
		return false
	}
	if ds == nil {
		h.denyPrecheck(c, uid, username, dsID, database, schema, sqlText, tables, "datasource missing")
		return false
	}
	// PG 缺 schema：**在这里就回 400**，不能放行到工厂。
	//
	// 放行的话，零授权用户发一个不带 schema 的请求就能区分
	// 「数据源未开放库 X」（白名单外，工厂 400）与「请先选择 schema」（白名单内，
	// querysvc 400）——探测口子在这条路径上原样留着，而且还会真建一次连接。
	// 文案与 querysvc 的 ErrNoSchema 分支逐字相同，两条路径说法一致。
	if ds.Type == model.TypePostgreSQL && strings.TrimSpace(schema) == "" {
		// 先按「schema 段通配」判一次库级权限：无权限的人一律 409，
		// 否则他发一个不带 schema 的请求就能靠 400 探出
		// 「这个 id 存在、而且是 PostgreSQL」。
		if !h.Enforcer.Enforce(SubjectOf(uid),
			querysvc.SQLAuthzObject(ds.ID, ds.Type, database, "*", "*"), "read") {
			h.denyPrecheck(c, uid, username, dsID, database, schema, sqlText, tables, "no grant")
			return false
		}
		h.auditDenied(c, uid, username, dsID, database, schema, sqlText, tables, "no schema declared")
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先选择 schema（schema 字段必填）"})
		return false
	}
	obj := querysvc.SQLAuthzObject(ds.ID, ds.Type, database, schema, "*")
	if !h.Enforcer.Enforce(SubjectOf(uid), obj, "read") {
		h.denyPrecheck(c, uid, username, dsID, database, schema, sqlText, tables, "no grant")
		return false
	}
	return true
}

// denyPrecheck 写一条 query.denied 并回 409。
//
// 审计不能省：querysvc 里的 query.denied 只在它自己拒绝时写，而预检在它**之前**
// 就拦下了——不补这一条的话，被拦下的未授权查询尝试在审计里一条记录都没有，
// 而那正是最需要留痕的一类请求。
func (h *QueryHandler) denyPrecheck(c *gin.Context, uid int64, username string, dsID int64, database, schema, sqlText string, tables []string, reason string) {
	h.auditDenied(c, uid, username, dsID, database, schema, sqlText, tables, reason)
	c.JSON(http.StatusConflict, gin.H{"error": "数据源不存在或无权限"})
}

// auditDenied 写一条与 querysvc 同口径的 query.denied。
//
// **source 写 "web"，不能写 "precheck"**：querysvc 恒写 `source = "web"|"mcp"`
// （入口维度）。预检若写第三个取值 source=precheck，按 source 过滤（「只看 AI 调用的」/
// 「只看网页的」）会静默漏掉全部预检拒绝——而那正是最需要留痕的一类。所以阶段用
// 独立的 stage 键，source 仍按入口写。
//
// 早先这里**完全不写 source**，理由是上面那条担心写错了对象：不写 source 的后果是
// 这条记录在「只看网页」与「只看 AI 调用」两个入口下**都不命中**——同一个
// query.denied action 里，querysvc 写的行有 source、预检写的行没有，
// 「只看网页」会静默漏掉全部网页预检拒绝。
//
// 同时补齐 querysvc 恒写的几个字段，否则审计页的 SQL 列对预检拒绝是空的。
func (h *QueryHandler) auditDenied(c *gin.Context, uid int64, username string, dsID int64, database, schema, sqlText string, tables []string, reason string) {
	detail := map[string]any{
		"reason":        reason,
		"database":      database,
		"schema":        schema,
		"datasource_id": dsID,
		"stage":         "precheck",
		"source":        "web",
	}
	if sqlText != "" {
		detail["sql"] = sqlText
	}
	if len(tables) > 0 {
		detail["tables"] = tables
	}
	auditEvent(c, uid, username, "query.denied", dsID, detail)
}

type sqlQueryRequest struct {
	DatasourceID int64  `json:"datasource_id" binding:"required"`
	Database     string `json:"database" binding:"required"`
	// Schema 是 PostgreSQL 的 schema（迁移 0042）。PG 必填：鉴权对象是五段
	// ds:<id>:<db>:<schema>:<表>，缺了 querysvc 直接拒绝（ErrNoSchema）——
	// 少拼一段不会让判定失败，只会让它在错误的语义下成功。
	// 其它类型留空，不参与鉴权。
	Schema string `json:"schema"`
	// Tables 是本次查询涉及的表，仅用于审计追溯，不参与鉴权。
	// 授权粒度是「数据源 + 库」，因此前端不必再让用户勾表。
	// 字段保留是为了兼容旧客户端与审计明细，传了就记下，没传也合法。
	Tables   []string `json:"tables"`
	SQL      string   `json:"sql" binding:"required"`
	RowLimit int      `json:"row_limit"`
}

// ExecuteSQL 执行受控只读查询。
//
// 鉴权粒度是「数据源 + 库」：只要对该库有 read 权限，库下所有表都能查
// （见 querysvc.ExecuteSQL）。handler 不再需要按角色补表清单——
// 这里唯一的输入就是 datasource_id + database + sql。
//
// Tables 保留原样透传，只进审计，不影响放行与拒绝。
func (h *QueryHandler) ExecuteSQL(c *gin.Context) {
	if h.Service == nil || h.Factory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "query service not configured"})
		return
	}

	var req sqlQueryRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 连接必须在鉴权**之后**才建：先连再判等于让未授权用户也能触发一次目标库
	// 连接，还能借报错探测目标库是否存在 / 某个库是否在白名单里。
	//
	// 鉴权分两段：这里的 precheckSQL 只为堵住「工厂先跑」造成的白名单探测
	// （未授权用户对白名单内外的库会得到两种不同报错）；真正的判定仍在
	// querysvc.ExecuteSQL 里，那里有审计、只读校验与完整的错误分档。
	uid, username, _ := currentUser(c)
	if !h.precheckSQL(c, uid, username, req.DatasourceID, req.Database, req.Schema, req.SQL, req.Tables) {
		return
	}
	ad, ds, err := h.Factory(req.DatasourceID, req.Database)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if ds == nil {
		// 工厂成功却没给数据源行 = 装配缺陷。类型决定鉴权对象的形状
		// （四段 / 五段），猜不出来就不能放行：按 MySQL 猜会把 PG 的
		// 五段判成四段，判定照样「通过」，但语义已经错了。
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据源信息缺失"})
		return
	}
	// 工厂每次新建连接池，用完必须关。多库之后每个请求都可能连不同的库，
	// 不关等于按请求数泄漏连接池。
	defer func() { _ = ad.Close() }()

	res, err := h.Service.ExecuteSQL(c.Request.Context(), querysvc.SQLRequest{
		Subject:      SubjectOf(uid),
		ActorID:      uid,
		ActorRole:    roleOf(c),
		ActorName:    username,
		DatasourceID:   req.DatasourceID,
		DatasourceType: ds.Type,
		Database:       req.Database,
		Schema:         req.Schema,
		Tables:         req.Tables,
		SQL:          req.SQL,
		RowLimit:     req.RowLimit,
		IP:           c.ClientIP(),
		UserAgent:    c.Request.UserAgent(),
	}, ad)

	if err != nil {
		switch {
		case errors.Is(err, querysvc.ErrForbidden):
			// 状态码用 409 而不是 403：全局拦截器对任何 403 都 clearSession() +
			// 跳登录（那个分支的本意是「你的身份过期了」）。预检已经用同一套
			// 判定拦下绝大多数，这里只剩策略重建窗口（SyncGrants 先清后加）里
			// 的漏网之鱼——用 403 会把一次权限抖动变成「被踢下线」。
			// 不提示具体缺什么权限：库级的拒绝已经足够明确，
			// 再说细就等于告诉用户「这个数据源上有哪些库」
			c.JSON(http.StatusConflict, gin.H{"error": "no permission on this database"})
		case errors.Is(err, querysvc.ErrNoDatabase):
			// 前端有「先选库」的前置校验，正常流程走不到这里；
			// 出现说明是直接调接口，提示要能指导对方补什么参数。
			c.JSON(http.StatusBadRequest, gin.H{"error": "请先选择数据库（database 字段必填）"})
		case errors.Is(err, querysvc.ErrNoSchema):
			// 与缺库同一类：参数没给全，直接调接口时才会走到。
			// 文案必须点名缺的是 schema，否则用户会去改 database。
			c.JSON(http.StatusBadRequest, gin.H{"error": "请先选择 schema（schema 字段必填）"})
		case errors.Is(err, querysvc.ErrNotReadOnly):
			c.JSON(http.StatusBadRequest, gin.H{"error": "only read-only statements are allowed"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, res)
}
