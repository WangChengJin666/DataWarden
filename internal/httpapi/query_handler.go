package httpapi

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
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

	// 连接在鉴权**之后**才建（querysvc 里判）：先连再判等于让未授权用户
	// 也能触发一次目标库连接，还能借报错探测目标库是否存在。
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

	uid, username, _ := currentUser(c)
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
			// 不提示具体缺什么权限：库级的拒绝已经足够明确，
			// 再说细就等于告诉用户「这个数据源上有哪些库」
			c.JSON(http.StatusForbidden, gin.H{"error": "no permission on this database"})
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
