package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/authz"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

// errRedisNotConfigured：没装配 Redis 连接工厂，或工厂返回的 Queryer 不能列 db。
// 调用方回 503 而不是空列表（见 ListDatabases 的注释：空列表必须能确定表达「没有」）。
var errRedisNotConfigured = errors.New("redis metadata not configured")

// MetadataHandler 暴露库 / 表 / 字段元数据，供查询页做下拉与编辑器补全。
//
// 为什么之前没有：adapter.Adapter 早就定义了 ListDatabases / ListTables，
// 但没有任何路由把它们接出来，于是前端只能让用户手打库名和表名。
// 这不只是「不好用」——SQL 查询的鉴权是按前端提交的 tables 逐表判定的，
// 手打字拼错一个字母的后果是 403「no permission on one or more tables」，
// 用户根本分不清是「打错了」还是「真的没权限」。
type MetadataHandler struct {
	Store DatasourceStore
	// Factory 按数据源 ID 构造 Adapter。
	Factory AdapterFactory
	// Enforcer 用于过滤：只返回当前用户有读权限的库表。
	// 为 nil 时不作过滤（仅用于测试）。
	Enforcer querysvcEnforcer
	// RedisFactory 按「数据源 + db 号」构造 Redis 目标；只给 Redis 数据源列 db 号用。
	// Redis 不走 Adapter.Factory，所以单独注入。
	RedisFactory RedisTargetFactory
}

// redisDBLister 是 Redis 目标列出 db 的最小接口，便于在测试里注入替身。
// 生产环境由 *redisq.QueryService 实现。
type redisDBLister interface {
	ListDBs(ctx context.Context) (*redisq.DBInfo, error)
}

// querysvcEnforcer 是权限判定的最小接口，避免此处依赖整个 querysvc 包的类型。
type querysvcEnforcer interface {
	Enforce(subject, object, action string) bool
}

// catalogTimeout 限制元数据查询耗时：目标库不可达时不能把前端挂住。
const catalogTimeout = 8 * time.Second

// metaAuditTimeout 是写一条元数据审计的预算（与 mcpAuditTimeout 同量级）。
const metaAuditTimeout = 3 * time.Second

// auditMetaEvent 与 auditEvent 同口径，但用**脱离请求**的 ctx 写审计。
//
// 为什么不能直接用请求 ctx：元数据接口的审计写在最多 catalogTimeout（8s）的
// 目标库往返**之后**。客户端断连或网关超时（nginx proxy_read_timeout）会取消
// 请求 ctx，表现为「数据已经拉走、审计一条没落」——而越是大库、越容易超时的
// 那一次越容易丢。口径与 MCP 侧 auditTool（WithoutCancel + 独立超时）一致。
//
// 403 / 404 这些不连库的分支也走它：全文件只有一条审计路径，免得将来有人给
// 某个分支换回请求 ctx 时没人发现。
//
// 两条已知的代价，别当缺陷重提：
//   - **不可取消**：客户端断连后 handler 仍会为审计阻塞至多 metaAuditTimeout。
//     404 枚举路径任何登录用户都能无成本触发，审计库慢时 goroutine 与审计库
//     连接会被放大占用（没有异步队列、没有并发上限）。取舍理由是「数据已经拉走
//     而审计没落」比「多占一个 goroutine 3 秒」更糟；要改就是引入有界 worker。
//   - **3s 上界不可省**：WithoutCancel 去掉父 ctx 的取消与 deadline 之后，
//     WithTimeout 是唯一的保险丝，去掉它等于让审计写入既不可取消也无上界。
//     由 TestMetadata_AuditTimeout 钉住。
func auditMetaEvent(c *gin.Context, actorID int64, actorName, action string, datasourceID int64, detail map[string]any) {
	// c.Request 必须判空：与 auditEventCtx 的契约一致（那边注释写明手工
	// CreateTestContext 或极早期中间件里可能是 nil）。这里若直接解引用，panic
	// 发生在 auditEventCtx 那个 recover **之前**，代价是整个请求 500，
	// 而不是它刻意换来的「审计静默丢失」。
	var base context.Context = context.Background()
	if c != nil && c.Request != nil {
		base = c.Request.Context()
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(base), metaAuditTimeout)
	defer cancel()
	auditEventCtx(actx, c, actorID, actorName, action, datasourceID, detail)
}

// datasourceReadError 给「数据源读不出来」的审计一个不泄漏内部结构的说法。
//
// 必须区分「不存在」与「读失败」：响应两种情况都是 404（既有行为，本轮不改），
// 但审计要能分开——前者是有人在枚举数据源 id，后者是平台库瞬断，处置完全不同。
// 原文（可能带 SQLSTATE / 表名）不进 detail。
func datasourceReadError(err error) string {
	if isDatasourceMissing(err) {
		// 与查询侧 precheckSQL / MCP ensureLibraryVisible 的 reason 逐字对齐
		// （"datasource missing"）：同一件事在两个 action 下两种写法，跨 action
		// 检索会对不上。响应体文案另算，那句不必改（前端与既有行为绑定）。
		return "datasource missing"
	}
	return "datasource read failed"
}

// ListDatabases 列出数据源上可见的库。
//
// 返回的是「用户有权访问的库」：对每个库判断 ds:<id>:<db>:* 是否放行。
// 不过滤的话，一个只有 shop 库权限的用户也能看到全部库名——
// 库名本身就是内网信息（payments / user_center 这类名字足够说明业务）。
//
// dba / superadmin 命中内置策略 ds:*:*:*，因此这里对他们是全量放行。
// 这不是特例分支：放行范围完全由 Casbin 策略表决定，
// 加角色分支反而会出现「策略说能、代码说不」的第二套事实。
//
// Redis 数据源返回的是实例上全部 db 号（"0" / "1" …，见 redisq.DBInfo），
// **不按授权过滤**——理由见 redisDatabasesFor；响应多一个 non_empty。
func (h *MetadataHandler) ListDatabases(c *gin.Context) {
	if h.Factory == nil {
		// 刻意不写审计：装配缺陷，此时连 id 都还没解析出来；NewRouter 的装配自检已覆盖。
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "metadata not configured"})
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	uid, username, _ := currentUser(c)

	ds, err := h.Store.Get(c.Request.Context(), id)
	if err != nil {
		// 404 也要留痕：任何登录用户都能用任意整数 id 试「这个数据源存不存在」，
		// 此前这条路径一条记录都不写——枚举完全无痕迹。
		auditMetaEvent(c, uid, username, "datasource.databases", id, map[string]any{
			"error":  datasourceReadError(err),
			"source": "web",
			"result": "failed",
		})
		c.JSON(http.StatusNotFound, gin.H{"error": "datasource not found"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), catalogTimeout)
	defer cancel()

	// 库列表失败一律报 502，不做「权限类降级成空列表」。
	//
	// 为什么不能降级：「空且 200」必须能确定表达「确实一个库都没有」。
	// 一旦把权限失败也变成空列表，这两种情况就再也分不开——
	// 用户看到空下拉时无从判断是没授权、账号权限被回收，
	// 还是配置写错了。让它在出错时报错，是唯一能保住这个语义的做法。
	// Redis 没有「库」的概念，列表是 db 号（字符串），单独一条路径。
	var names, nonEmpty []string
	var scanMaxKeys int
	if ds.Type == model.TypeRedis {
		names, nonEmpty, scanMaxKeys, err = h.redisDatabasesFor(ctx, ds)
	} else {
		names, err = h.databasesFor(ctx, ds, uid)
	}
	if err != nil {
		if errors.Is(err, errRedisNotConfigured) {
			// 装配缺失也要留痕：与 MCP 侧 redis.failed reason="not configured" 同口径。
			// 不写的话「网页与 AI 都列不出 Redis 的 db」在审计里什么都没有，
			// 而它恰恰是部署缺陷——最需要事后能查到的那一类。
			auditMetaEvent(c, uid, username, "datasource.databases", id, map[string]any{
				"error":  err.Error(),
				"source": "web",
				"result": "failed",
			})
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
		auditMetaEvent(c, uid, username, "datasource.databases", id, map[string]any{
			"error":  err.Error(),
			"source": "web",
			"result": "failed",
		})
		c.JSON(http.StatusBadGateway, gin.H{
			"error": "无法列出库：" + err.Error(),
		})
		return
	}

	auditMetaEvent(c, uid, username, "datasource.databases", id, map[string]any{
		"count":  len(names),
		"source": "web",
	})
	body := gin.H{"items": names}
	if ds.Type == model.TypeRedis {
		// non_empty：当前有数据的 db 号，前端用来标注「有数据」；
		// scan_max_keys：模糊查询最多返回多少 key，前端据此给「限 N 行」设上限。
		body["non_empty"] = nonEmpty
		body["scan_max_keys"] = scanMaxKeys
	}
	c.JSON(http.StatusOK, body)
}

// ListSchemas 列出 PostgreSQL 指定 database 下的 schema（迁移 0042 的第二级）。
//
// 只有 PG 有这一层：MySQL / MongoDB / Redis 返回空数组而不是报错——调用方
// （前端下拉、MCP）不必为「这个类型没有 schema」写分支，与 ListTables 对
// Redis 的处理一致。
//
// 与 ListDatabases 一样按授权过滤：schema 名同样是内网信息
// （pay / hr / billing 足以说明业务），没有该库权限的人不该看到。
// 库级闸门对**所有类型**生效（不只是 PG）：否则零授权用户能靠「403 还是 200」
// 区分数据源类型，配合 404 与否还能探出存在性。
func (h *MetadataHandler) ListSchemas(c *gin.Context) {
	if h.Factory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "metadata not configured"})
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	db := strings.TrimSpace(c.Query("db"))
	if !requireConcreteDB(c, db) {
		return
	}

	// 身份必须在读数据源**之前**取：404 分支也要留痕。
	uid, username, _ := currentUser(c)

	ds, err := h.Store.Get(c.Request.Context(), id)
	if err != nil {
		auditMetaEvent(c, uid, username, "datasource.schemas", id, map[string]any{
			"database": db,
			"error":    datasourceReadError(err),
			"source":   "web",
			"result":   "failed",
		})
		c.JSON(http.StatusNotFound, gin.H{"error": "datasource not found"})
		return
	}

	// 库级闸门对**所有类型**一致（早先只有 PG 走它，非 PG 直接回 200 空清单）：
	//
	// ⚠ 代价：只授到**表级**（策略 ds:<id>:<库>:<表>）的用户会被 403，因为请求
	// 对象是 ds:<id>:<库>:*，而 keyMatch 只在**模式串**含 * 时做前缀匹配，表级
	// 策略里没有 *，要求精确相等。PG 的 ListSchemas 早就是这个行为（非 PG 之前
	// 回 200 空清单只是漏判），本轮把口径拉齐——列 schema 清单本来就是库级能力，
	// 只授到表的用户不该拿到。403 写的是「没有该库的库级权限」，对这类用户是
	// 准确表述，不是假阳性越权告警。
	//
	// 为什么要扩：早先只有 PG 走闸门，非 PG 直接回 200 空清单——那样零授权用户
	// 能靠「403 还是 200」区分数据源类型，再配合 404 与否探出存在性，
	// 一个白送的类型 / 存在性探针。
	//
	// 前端两个调用点（查询页、提交工单页）都标了 skipAuthRedirect，403 只会
	// 降级成「手填库名 / schema」，不会触发 clearSession 跳登录。
	if !h.allowed(uid, ds, db, "*", "*") {
		// 被拒也必须留痕：枚举「这个库有哪些 schema」本身就是探查行为，
		// 而此前这条 403 一条记录都不写——事后答不出谁试过。
		//
		// 拒绝与故障**共用 error 键**（摘要读作「拉取失败」，具体原因在
		// detail.error），刻意不另开 *_denied action：action 是审计检索的主键，
		// 同一个动作出现在两个检索词下会让「按动作统计」失真。
		auditMetaEvent(c, uid, username, "datasource.schemas", id, map[string]any{
			"database": db,
			"error":    "no permission on this database",
			"source":   "web",
			"result":   "denied",
		})
		c.JSON(http.StatusForbidden, gin.H{"error": "no permission on this database"})
		return
	}
	if ds.Type != model.TypePostgreSQL {
		// 非 PG 没有 schema 这一层：给空数组而不是报错。刻意**不写审计**：
		// 不连库、返回空清单，没有可留痕的暴露面；写一条 `count: 0` 会与
		// 「真的列出了 0 个 schema」混在一起，让「按条数看谁拉走最多」失真。
		c.JSON(http.StatusOK, gin.H{"items": []string{}})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), catalogTimeout)
	defer cancel()

	names, err := h.schemasFor(ctx, ds, uid, db)
	if err != nil {
		auditMetaEvent(c, uid, username, "datasource.schemas", id, map[string]any{
			"database": db,
			"error":    err.Error(),
			"source":   "web",
			"result":   "failed",
		})
		// 与库列表同一口径：失败必须报错，不能降级成空列表——
		// 「空且 200」必须能确定表达「确实一个 schema 都没有」。
		c.JSON(http.StatusBadGateway, gin.H{"error": "无法列出 schema：" + err.Error()})
		return
	}
	auditMetaEvent(c, uid, username, "datasource.schemas", id, map[string]any{
		"database": db,
		"count":    len(names),
		"source":   "web",
	})
	c.JSON(http.StatusOK, gin.H{"items": names})
}

// requireConcreteDB 校验 db 查询参数是一个具体的库名。
//
// 通配字符不是合法的库名：`?db=*` 会让 allowed(uid, ds, "*", "*") 命中整源授权，
// 进而拿 "*" 去连库 / 查 information_schema——查不到任何东西，但语义上
// 「库名是通配」是不该被接受的外部输入，而且会白白建一次连接。
//
// 抽成公共函数是因为 /schemas、/tables、/columns、/schema 四处都要判：
// 早先只有 /schema 判了，另外三处会把 `?db=*` 一路带到工厂，
// 表现成 502「无法列出…」而不是 400。
func requireConcreteDB(c *gin.Context, db string) bool {
	if db == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "db query parameter is required"})
		return false
	}
	if strings.ContainsAny(db, "*%") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "db query parameter must be a concrete database name"})
		return false
	}
	return true
}

// requirePGSchema 校验 PostgreSQL 请求带了具体的 schema。
//
// 返回 false 时响应已写好，调用方直接 return。其它类型恒为 true：
// 它们没有 schema 这一层，不该因为缺参数被拒。
//
// 拒绝通配字符与 ListDatabases / Schema 对 db 的处理同源：`schema=*` 会让
// 鉴权对象退化成库级通配，而拿 "*" 去 information_schema 里查表结构
// 查不到任何东西——语义上「schema 名是通配」不该被接受。
func requirePGSchema(c *gin.Context, ds *model.Datasource, schema string) bool {
	if ds.Type != model.TypePostgreSQL {
		return true
	}
	if schema == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "schema query parameter is required for postgresql"})
		return false
	}
	if strings.ContainsAny(schema, "*%") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "schema query parameter must be a concrete schema name"})
		return false
	}
	return true
}

// redisDatabasesFor 列出 Redis 实例上全部可用的 db 号，以及其中非空的。
//
// 候选 = 0..Count-1（实例配置的数量；CONFIG 不可用时由 SELECT 探测得出），
// **不按授权过滤**，与 SQL 的库列表不同，理由：
//   - db 号只是一个 0..N 的小整数，不是库名，泄露不了业务信息；
//   - 「按授权过滤」在 Redis 上的实际效果是：旧口径授权 ds:<id>:0:* 的人
//     只看得到 db 0，候选列表等于没有；而工单页的申请人根本还没授权，
//     列表永远为空——恰恰是最需要它来选 db 的人看不到。
//   - 真正的闸门在查询 / 导出 / 工单提交时按 ds:<id>:<db>:* 判，这里只是辅助选择。
//
// 连接用 db 0：INFO / CONFIG 是实例级命令，与 SELECT 到哪个 db 无关，
// 拿 db 0 的连接正好命中查询页默认连接的缓存。
func (h *MetadataHandler) redisDatabasesFor(ctx context.Context, ds *model.Datasource) ([]string, []string, int, error) {
	if h.RedisFactory == nil {
		return nil, nil, 0, errRedisNotConfigured
	}
	target, err := h.RedisFactory(ctx, ds.ID, 0)
	if err != nil {
		return nil, nil, 0, err
	}
	lister, ok := target.Query.(redisDBLister)
	if !ok {
		return nil, nil, 0, errRedisNotConfigured
	}
	info, err := lister.ListDBs(ctx)
	if err != nil {
		return nil, nil, 0, err
	}

	items := make([]string, 0, info.Count)
	for n := 0; n < info.Count; n++ {
		items = append(items, strconv.Itoa(n))
	}
	nonEmpty := make([]string, 0, len(info.NonEmpty))
	for _, n := range info.NonEmpty {
		// 非空 db 一定在 0..Count-1 内（ListDBs 已保证），越界的丢弃而不是补进候选
		if n < info.Count {
			nonEmpty = append(nonEmpty, strconv.Itoa(n))
		}
	}
	return items, nonEmpty, info.ScanMaxKeys, nil
}

// ListTables 列出指定库下的表 / 集合。
//
// 同样按权限过滤。Redis 没有表的概念，直接返回空数组而不是报错：
// 前端的调用是统一的，不该让调用方为「这个类型没有表」写分支。
func (h *MetadataHandler) ListTables(c *gin.Context) {
	if h.Factory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "metadata not configured"})
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	db := strings.TrimSpace(c.Query("db"))
	if !requireConcreteDB(c, db) {
		return
	}
	// schema 只有 PG 用（迁移 0042 的第二级）；其它类型传什么都忽略。
	schema := strings.TrimSpace(c.Query("schema"))

	// 身份必须在读数据源**之前**取：404 分支也要留痕。
	uid, username, _ := currentUser(c)

	ds, err := h.Store.Get(c.Request.Context(), id)
	if err != nil {
		auditMetaEvent(c, uid, username, "datasource.tables", id, map[string]any{
			"database": db,
			"schema":   schema,
			"error":    datasourceReadError(err),
			"source":   "web",
			"result":   "failed",
		})
		c.JSON(http.StatusNotFound, gin.H{"error": "datasource not found"})
		return
	}
	if ds.Type == model.TypeRedis {
		// Redis 没有表的概念：这里不连库、返回空清单，没有可留痕的暴露面，
		// 所以**有权限时刻意不写审计**（写一条 `count: 0` 会与「真的列出了
		// 0 张表」混在一起）。
		//
		// 但**零授权必须留痕**：否则任意登录用户枚举 Redis 数据源的 /tables
		// 是零痕迹的，比「记成成功」更差。响应仍是 200 空清单（不构成类型探针，
		// 与其它类型在无授权时同形）。
		if !h.allowed(uid, ds, db, "*", "*") {
			auditMetaEvent(c, uid, username, "datasource.tables", id, map[string]any{
				"database": db,
				"schema":   schema,
				"error":    "no permission on this database",
				"source":   "web",
				"result":   "denied",
			})
		}
		c.JSON(http.StatusOK, gin.H{"items": []string{}})
		return
	}
	if !requirePGSchema(c, ds, schema) {
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), catalogTimeout)
	defer cancel()

	// 表列表的失败不做「权限类忽略」处理：
	// 能走到这里说明 db 通配权限已经通过，ListTables 仍失败只可能是
	// 故障（连接断了、账号被回收、库被删）。吞成空数组会让用户
	// 以为「这个库没表」，而实际是连不上。
	tables, granted, err := h.tablesFor(ctx, ds, uid, db, schema)
	if err != nil {
		auditMetaEvent(c, uid, username, "datasource.tables", id, map[string]any{
			"database": db,
			"schema":   schema,
			"error":    err.Error(),
			"source":   "web",
			"result":   "failed",
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": "无法列出表：" + err.Error()})
		return
	}
	if !granted {
		// 零授权：响应**保持 200 空清单**（见 tablesFor 的注释：403 会把用户踢进
		// 登录死循环），但审计必须记成 denied —— 与 /schemas /columns /schema
		// 同场景的口径一致。
		auditMetaEvent(c, uid, username, "datasource.tables", id, map[string]any{
			"database": db,
			"schema":   schema,
			"error":    "no permission on this database",
			"source":   "web",
			"result":   "denied",
		})
		c.JSON(http.StatusOK, gin.H{"items": []string{}})
		return
	}
	// 表名清单是数据探查的完整链条：此前网页侧枚举表**零留痕**，
	// 只有 MCP 侧有审计。用户在页面上翻过哪些表事后完全查不到。
	auditMetaEvent(c, uid, username, "datasource.tables", id, map[string]any{
		"database": db,
		"schema":   schema,
		"count":    len(tables),
		"source":   "web",
	})
	c.JSON(http.StatusOK, gin.H{"items": tables})
}

// Columns 返回表 / 集合的字段名，供补全使用。
//
// 用各库自己的 information_schema / 元数据命令，而不是解析 SELECT 的结果：
// 后者要求先跑一次查询，代价高且对空表无能为力。
func (h *MetadataHandler) Columns(c *gin.Context) {
	if h.Factory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "metadata not configured"})
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	db := strings.TrimSpace(c.Query("db"))
	table := strings.TrimSpace(c.Query("table"))
	schema := strings.TrimSpace(c.Query("schema"))
	if db == "" || table == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "db and table query parameters are required"})
		return
	}
	// db 必须是具体库名（通配符会让鉴权退化成整源通配，并拿 "*" 去查元数据）。
	if !requireConcreteDB(c, db) {
		return
	}

	// 身份必须在读数据源**之前**取：404 分支也要留痕。
	uid, username, _ := currentUser(c)

	ds, err := h.Store.Get(c.Request.Context(), id)
	if err != nil {
		auditMetaEvent(c, uid, username, "datasource.columns", id, map[string]any{
			"database": db,
			"schema":   schema,
			"table":    table,
			"error":    datasourceReadError(err),
			"source":   "web",
			"result":   "failed",
		})
		c.JSON(http.StatusNotFound, gin.H{"error": "datasource not found"})
		return
	}
	if !requirePGSchema(c, ds, schema) {
		return
	}

	// 字段级也要鉴权：没读过这张表的人不需要知道它的列名
	if !h.allowed(uid, ds, db, schema, table) {
		// 同 ListSchemas 的 403：试图看一张没授权的表的列名，是最典型的越权
		// 探查形态，被拒也必须留痕（此前这条 403 零记录）。
		auditMetaEvent(c, uid, username, "datasource.columns", id, map[string]any{
			"database": db,
			"schema":   schema,
			"table":    table,
			"error":    "no permission on this table",
			"source":   "web",
			"result":   "denied",
		})
		c.JSON(http.StatusForbidden, gin.H{"error": "no permission on this table"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), catalogTimeout)
	defer cancel()

	cols, err := h.columnsFor(ctx, ds, db, schema, table)
	if err != nil {
		auditMetaEvent(c, uid, username, "datasource.columns", id, map[string]any{
			"database": db,
			"schema":   schema,
			"table":    table,
			"error":    err.Error(),
			"source":   "web",
			"result":   "failed",
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	// 「谁看了哪张表的结构」此前网页侧零留痕（只有 MCP 侧有）。
	auditMetaEvent(c, uid, username, "datasource.columns", id, map[string]any{
		"database": db,
		"schema":   schema,
		"table":    table,
		"count":    len(cols),
		"source":   "web",
	})
	c.JSON(http.StatusOK, gin.H{"items": cols})
}

// Schema 一次性返回整库的表与字段，供 SQL 编辑器做 `别名.` 字段补全。
//
// 为什么需要批量接口：编辑器要提示 `t.` 之后的字段时，必须先知道 `t`
// 是 FROM 子句里的哪张表。别名是随 SQL 改的，无法预先告知后端，
// 所以把整个库的字段一次取回本地，由前端解析别名后查表。
// 逐表调 /columns 也行，但一次输入会打出十几个请求，且每敲一个字母都要等。
//
// 与 /columns 一样按表过滤，但**不能**像一开始那样「整库无权限就 403」：
//
//   - 提交工单页（/changes/new）也要字段提示，而申请人往往还没拿到该库授权。
//     前端 client.ts 对任何 403 都 clearSession() 跳登录，于是申请人一选数据源
//     就被踢出登录——这是把「没授权」当成「登录失效」的误报。
//   - 授权粒度是「数据源 + 库」（ds:<id>:<库>:*）且通常由授权申请整源授予，
//     所以「有 read 权限的人」本来就等于「能查这个库下所有表」，边界并没有放宽。
//
// 所以现在的口径是：整库（或整数据源）已授权 → 连库拉全量结构；
// 只有部分表授权 → 不连库，只按授权 scope 里的表名逐表取字段；
// 一张都没授到 → 仍然 403（不连库，也不泄露任何表名）。
func (h *MetadataHandler) Schema(c *gin.Context) {
	if h.Factory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "metadata not configured"})
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	db := strings.TrimSpace(c.Query("db"))
	// 与 /schemas、/tables、/columns 共用同一份校验：四处各写一遍的话，
	// 将来改口径必然漏一处（早先就是只有这里判了通配符）。
	if !requireConcreteDB(c, db) {
		return
	}
	schema := strings.TrimSpace(c.Query("schema"))

	// 身份必须在读数据源**之前**取：404 分支也要留痕。
	uid, username, _ := currentUser(c)

	ds, err := h.Store.Get(c.Request.Context(), id)
	if err != nil {
		auditMetaEvent(c, uid, username, "datasource.schema", id, map[string]any{
			"database": db,
			"schema":   schema,
			"error":    datasourceReadError(err),
			"source":   "web",
			"result":   "failed",
		})
		c.JSON(http.StatusNotFound, gin.H{"error": "datasource not found"})
		return
	}
	if !requirePGSchema(c, ds, schema) {
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), catalogTimeout)
	defer cancel()

	// wholeDB：整库（含整数据源）授权。为 false 只可能是「只授了部分表」，
	// 此时不连库、不列全库表名——那等于泄露用户无权看到的表存在性。
	wholeDB := h.allowed(uid, ds, db, schema, "*")
	// 整源授权（grant_record 里 scope 整串 `*`）在 Casbin 策略刷新窗口内 wholeDB
	// 会是 false：那时 grantedTables 返回空、下面回 403 + denied —— 那是**用户可见
	// 的假拒绝**（比 /tables 只是审计假阳性更严重）。这里按原始 scope 复查一次。
	//
	// 同样只认整串 `*`：`*:*` / `*:shop` 是 NormalizeScope 拒绝、SyncGrants 不生成
	// 策略的脏数据，放行等于把零有效授权当成整源授权。
	if !wholeDB {
		if whole, werr := h.hasWholeSourceScope(ctx, uid, ds.ID); werr == nil && whole {
			wholeDB = true
		}
	}
	granted, err := h.grantedTables(ctx, uid, ds.ID, db, wholeDB)
	if err != nil {
		// 装配缺陷（Store 没实现 GrantScopes）：回 502 而不是静默给空结构，
		// 空结构会让补全「看起来好好的、就是不提示」，无从排查。
		auditMetaEvent(c, uid, username, "datasource.schema", id, map[string]any{
			"database": db,
			"schema":   schema,
			"error":    err.Error(),
			"source":   "web",
			"result":   "failed",
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": "无法确认表授权：" + err.Error()})
		return
	}
	if !wholeDB && len(granted) == 0 {
		// 「试图拉整库结构但一张表都没授到」必须留痕：这是最典型的越权探查形态。
		auditMetaEvent(c, uid, username, "datasource.schema", id, map[string]any{
			"database": db,
			"schema":   schema,
			"error":    "no permission on this database",
			"source":   "web",
			"result":   "denied",
		})
		c.JSON(http.StatusForbidden, gin.H{"error": "no permission on this database"})
		return
	}

	// PG 必须连到目标 database 才能读到它的表结构（schema 清单与表都是每库一份）。
	ad, _, err := h.Factory(ds.ID, db)
	if err != nil {
		// 建连失败也要留痕：这一口是「整库表与字段」，与下面读取失败同口径。
		// 只在成功时写审计的话，「谁试图把整库结构拉走但没连上」事后查不到。
		auditMetaEvent(c, uid, username, "datasource.schema", id, map[string]any{
			"database": db,
			"schema":   schema,
			"error":    err.Error(),
			"source":   "web",
			"result":   "failed",
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": "无法读取表结构：" + err.Error()})
		return
	}
	defer ad.Close()

	// 不支持批量能力的适配器（Mongo / Redis）不报错，返回空清单：
	// 调用方（编辑器补全）本就不依赖它，报错只会让前端弹无意义的提示。
	sr, ok := ad.(adapter.SchemaReader)
	if !ok {
		// 刻意**不写审计**：这条路径一个字节的元数据都没返回（空清单），
		// 没有可留痕的暴露面。写一条 `count: 0` 反而会与「真的拉到了 0 张表」
		// 混在一起，让「按条数看谁拉走最多」失真。
		c.JSON(http.StatusOK, gin.H{"items": []adapter.TableColumns{}})
		return
	}

	// 表结构按「schema 段」取：PG 是 schema，其它类型是库名。
	scope := metadataTableScope(ds.Type, db, schema)
	var tables []adapter.TableColumns
	if wholeDB {
		tables, err = sr.ListSchema(ctx, scope)
	} else {
		tables, err = listGrantedSchema(ctx, sr, scope, granted)
	}
	if err != nil {
		// 与库 / 表列表同理：这是故障（连不上、账号被回收），不是「没有表」，
		// 吞成空清单会让补全静默失效且无从排查。
		auditMetaEvent(c, uid, username, "datasource.schema", id, map[string]any{
			"database": db,
			"schema":   schema,
			"error":    err.Error(),
			"source":   "web",
			"result":   "failed",
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": "无法读取表结构：" + err.Error()})
		return
	}

	// 逐表再判一次：整库通配权限已通过时理论上表级也通过，但授权粒度将来若
	// 细化到表，裁剪逻辑必须已经就位。部分表授权分支也要过这一道——
	// scope 里写的表名与实际表名可能只差大小写或引号，判定以 Casbin 为准。
	out := make([]adapter.TableColumns, 0, len(tables))
	for _, t := range tables {
		if h.allowed(uid, ds, db, schema, t.Table) {
			out = append(out, t)
		}
	}
	// 这个接口一次拉走**整库**的表与字段，是所有元数据接口里最大的一口。
	// 此前完全没有审计：谁在什么时候把哪个库的完整结构拉走了，事后无从查证。
	// 与 datasource.columns（单表）刻意分成两个 action：两者代价与暴露面差一个量级，
	// 混在一起会让「按动作统计」失真。
	auditMetaEvent(c, uid, username, "datasource.schema", id, map[string]any{
		"database": db,
		"schema":   schema,
		"count":    len(out),
		"source":   "web",
	})
	c.JSON(http.StatusOK, gin.H{"items": out})
}

// hasWholeSourceScope 判断 grant_record 里是否有**整串** `*` 的整源授权。
//
// 与策略层判定互补：策略层在刷新窗口内会暂时为 false，而 grant_record 是真相。
// 读失败（werr != nil）时返回 false —— 让调用方按既有「策略层说不」的口径走，
// 不因为一次读失败就放行整库。
//
// ⚠ 这是**方向性的 fail-open**，只有 /schema 一处这样做，是有意的取舍：
//   - 它不比策略层更宽：GrantScopes 与策略层数据源 ActiveGrants 的过滤条件完全
//     一致（revoked / expired / status<>'deleted'，都不排除 disabled），授权记录
//     派生的 p 段策略对停用账号本来就生效。
//   - 它换掉的是「整源授权用户在策略刷新窗口（≤AUTHZ_REFRESH_SEC）内被 403
//     假拒绝」——用户可见的功能性缺陷，而窗口是自愈的瞬时状态。
//   - **没有**推广到 ListSchemas / Columns / schemasForTool / columnsForTool：
//     再复制 4 处会把 fail-open 面扩大，而那四处的假拒绝同样只在窗口内出现。
//     要推广需先定口径。
//   - 双向用例钉住：整源 + 策略窗口 → 200；脏 `*:*` / `*:shop` → 仍 403。
func (h *MetadataHandler) hasWholeSourceScope(ctx context.Context, uid, dsID int64) (bool, error) {
	lister, ok := h.Store.(scopeLister)
	if !ok {
		return false, nil
	}
	scopes, err := lister.GrantScopes(ctx, uid, dsID)
	if err != nil {
		return false, err
	}
	for _, sc := range scopes {
		if sc == authz.ScopeAllDatabases {
			return true, nil
		}
	}
	return false, nil
}

// grantedTables 返回用户在指定库上被明确授予的表名（按名字排序）。
//
// wholeDB 为 true 时不需要逐个列出（调用方会直接连库取全量），
// 此时不查 grant_record，省掉一次往返。
func (h *MetadataHandler) grantedTables(ctx context.Context, uid, dsID int64, db string, wholeDB bool) ([]string, error) {
	if wholeDB {
		return nil, nil
	}
	// 断言失败必须报错而不是返回空列表：Store 没实现 scopeLister
	// 说明装配漏了，是部署缺陷（与 tablesFor 同一口径）。
	lister, ok := h.Store.(scopeLister)
	if !ok {
		return nil, fmt.Errorf("metadata store 未实现 GrantScopes，无法按部分表授权取表结构")
	}
	scopes, err := lister.GrantScopes(ctx, uid, dsID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []string{}
	for _, sc := range scopes {
		sdb, tables := splitScope(sc)
		if sdb != db {
			continue
		}
		for _, t := range tables {
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// listGrantedSchema 只为授权清单里的表取字段，不调用 ListSchema（那会连库列出全库表）。
//
// 「表查不到」跳过，「一张都查不到」报错。两者必须分开：
//
//   - 单张表拿不到（被改名 / 删除、权限被回收）是历史授权快照的常态，
//     不该让整包补全失败；
//   - **全部**失败则几乎一定是故障（连不上、账号被回收、ctx 超时），
//     这时返回空清单会让用户看到「这个库没有表信息」，把故障伪装成
//     「没有数据」——与 databasesFor 里反复强调的口径相反。
//
// 调用方已把 ctx 设了 catalogTimeout，这里不再设超时；表名可能来自手工改库的
// 脏数据，逐个查也不会拼进 SQL——全部走占位符参数。
func listGrantedSchema(ctx context.Context, sr adapter.SchemaReader, db string, tables []string) ([]adapter.TableColumns, error) {
	out := make([]adapter.TableColumns, 0, len(tables))
	var firstErr error
	for _, name := range tables {
		cols, err := sr.ListTableSchema(ctx, db, name)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if len(cols) == 0 {
			continue
		}
		out = append(out, adapter.TableColumns{Table: name, Columns: cols})
	}
	// 有表取到了字段就不算故障：个别表缺失是正常的
	if len(out) > 0 {
		return out, nil
	}
	// 一张都没取到，且至少有一次是错误（而不是「表都不存在」）→ 当作故障上报
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// --- 内部实现 ---

// databasesFor 返回用户可见的库名，按名称排序。
//
// 返回 error 而不是一律吞成空数组：前端需要区分两种情况。
//   - 成功但为空：确实一个库都看不到（无授权 / 账号无权限），
//     此时前端退回手填是合理降级
//   - 失败：连不上、配置错、驱动报错——这必须让用户看到，
//     否则现象是「下拉永远是空的」，而原因是密码错了还是网络不通
//     完全无法判断。之前这里把所有错误都变成空数组，
//     等于把最需要排查信息的一类故障伪装成「没有数据」。
func (h *MetadataHandler) databasesFor(ctx context.Context, ds *model.Datasource, uid int64) ([]string, error) {
	// PostgreSQL 配了库白名单（迁移 0042）就**不再连库探测**：白名单是 DBA
	// 手工维护的清单，比 pg_database 更权威，连上去还可能因为引导库不可达
	// 而整个下拉失败。授权过滤照做——白名单不代替鉴权。
	if ds.Type == model.TypePostgreSQL && len(ds.Databases) > 0 {
		out := make([]string, 0, len(ds.Databases))
		for _, n := range ds.Databases {
			if h.allowed(uid, ds, n, "*", "*") {
				out = append(out, n)
			}
		}
		sort.Strings(out)
		return out, nil
	}

	// 探库用引导库连接（第二个参数传空串）：pg_database 是共享目录，
	// 连上任意一个库都能列出实例上全部库，与查询落在哪个库无关。
	ad, _, err := h.Factory(ds.ID, "")
	if err != nil {
		return nil, err
	}
	defer ad.Close()

	names, err := ad.ListDatabases(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]string, 0, len(names))
	for _, n := range names {
		if h.allowed(uid, ds, n, "*", "*") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// schemasFor 返回指定 database 下用户可见的 schema（仅 PostgreSQL）。
//
// 连接必须落在 db 上：schema 清单是**每个 database 各一份**的，
// 在 A 库上查不到 B 库的 schema，这不是缺陷。
func (h *MetadataHandler) schemasFor(ctx context.Context, ds *model.Datasource, uid int64, db string) ([]string, error) {
	if ds.Type != model.TypePostgreSQL {
		return []string{}, nil
	}
	ad, _, err := h.Factory(ds.ID, db)
	if err != nil {
		return nil, err
	}
	defer ad.Close()

	lister, ok := ad.(adapter.SchemaLister)
	if !ok {
		// 只有 PG 适配器实现 SchemaLister。走到这里说明适配器被换成了别的实现，
		// 属于装配缺陷：报出来，而不是静默给一个空下拉。
		return nil, fmt.Errorf("该数据源不支持列出 schema")
	}
	names, err := lister.ListSchemas(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]string, 0, len(names))
	for _, n := range names {
		if h.allowed(uid, ds, db, n, "*") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// metadataTableScope 决定「表 / 表结构」这一层按什么过滤。
//
// PostgreSQL 多库之后这一层是 schema（迁移 0042）；其它类型仍是库名。
// 单独抽成函数：ListTables / Schema / columnsFor 三处都要用，各写一遍
// 迟早只改一处，表现是「PG 的表下拉查不到表」。
func metadataTableScope(t model.DatasourceType, db, schema string) string {
	if t == model.TypePostgreSQL {
		return schema
	}
	return db
}

// tablesFor 返回用户在指定库下可见的表名。
//
// 整数据源授权（`ds:<id>:*:*`）不需要在这里特殊处理：
// 它命中库级通配判定 `h.allowed(uid, dsID, db, "*")`（keyMatch 前缀匹配），
// 直接走 listAllTables。曾在此处加过一条 isAllDatabasesScope 分支，
// 但它永远不可达——不可达的「防护」只会让人误以为这里已经考虑过整源授权，
// 反而掩盖真正的判定位置（Casbin 策略表）。
// 第二个返回值 granted 回答「这个库用户到底有没有授到任何表」。
//
// 为什么必须单独回传：调用方要靠它区分「库里真的 0 张表」与「一张都没授到」。
// 两者响应都是 200 空清单（不能回 403——listTables 的调用点没标 skipAuthRedirect，
// 403 会让前端 clearSession() 把用户踢进登录死循环），但**审计必须记成 denied**：
// 否则这类表清单探查在「结果」维度被归成成功，DBA 用「只看被拒绝的」筛不出来，
// 而 /schemas /columns /schema 同场景都是 denied。
func (h *MetadataHandler) tablesFor(ctx context.Context, ds *model.Datasource, uid int64, db, schema string) ([]string, bool, error) {
	// 整库通配授权（db:*）：可以直接列全部表
	if !h.allowed(uid, ds, db, schema, "*") {
		// 只授权了部分表：不能拿 ListTables（那会列出整个库的表名，
		// 等于泄露用户无权看到的表存在性），改为从授权 scope 里取明确授予的表。
		//
		// 断言失败必须报错而不是返回空列表：Store 没实现 scopeLister
		// 说明装配漏了，是部署缺陷；静默返回空会让「部分表授权」的用户
		// 看到空下拉，而排查方向会被引向权限配置本身。
		lister, ok := h.Store.(scopeLister)
		if !ok {
			return nil, false, fmt.Errorf("metadata store 未实现 GrantScopes，无法按部分表授权列出表名")
		}
		scopes, err := lister.GrantScopes(ctx, uid, ds.ID)
		if err != nil {
			return nil, false, err
		}
		out := []string{}
		granted := false
		for _, sc := range scopes {
			sdb, tables := splitScope(sc)
			// 整源授权只认**整串** `*`（authz.ScopeAllDatabases）：审批落库的 scope
			// 固定是它，所以新数据只有这一种形态。
			//
			// 不能放宽成「splitScope 的首段是 `*`」：那会把 `*:*` / `*:shop` 这类脏
			// 数据一起放行 —— NormalizeScope 拒绝一切以 `*` 开头或含 `*:` 的写法、
			// SyncGrants 对它们 skipped 不生成任何策略（grant_store 注释确认 `*:*`
			// 是「显示得对、实际不生效」的存量）。放行它们会把零有效授权的枚举从
			// denied 降级成 success，`*:shop` 还会把 "shop" 当成本库可见表名回出去。
			if sc == authz.ScopeAllDatabases {
				granted = true
				continue
			}
			if sdb != db {
				continue
			}
			// splitScope 把 `shop:*` / `shop:` 的 `*` 与空表清单都吃掉 → tables 为空，
			// 但那仍是整库授权（只是策略还没生效）。append 空切片之后照样置 granted。
			out = append(out, tables...)
			granted = true
		}
		sort.Strings(out)
		// 空切片 + granted=false = 该库一张表都没授到（授的是别的库）。
		// scope 只有 `db:tables` 两段、**不含 schema**，所以「授了本库但不在这个
		// schema 下」这种情形在数据模型里不存在，别按那个语义读。
		// 这与「库里真的没有表」在响应上同形，靠 granted 区分。
		return out, granted, nil
	}

	out, err := h.listAllTables(ctx, ds, db, schema)
	return out, true, err
}

// listAllTables 连库列出指定库（PG 是指定 database 下的指定 schema）下的全部表名。
// 调用前提：调用方已经确认用户对该库（或整个数据源）有读权限。
func (h *MetadataHandler) listAllTables(ctx context.Context, ds *model.Datasource, db, schema string) ([]string, error) {
	// PG 必须连到目标 database：表清单是每库一份的。
	ad, _, err := h.Factory(ds.ID, db)
	if err != nil {
		return nil, err
	}
	defer ad.Close()

	names, err := ad.ListTables(ctx, metadataTableScope(ds.Type, db, schema))
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// columnsFor 按类型取字段名。
//
// db 是 database（PG 多库之后连接落在它上面），schema 只有 PG 用。
func (h *MetadataHandler) columnsFor(ctx context.Context, ds *model.Datasource, db, schema, table string) ([]string, error) {
	switch ds.Type {
	case model.TypeMongoDB:
		// MongoDB 自己建连接（采样要走 aggregate），不与下面共用。
		return mongoFieldNames(ctx, h.Factory, ds.ID, db, table)
	case model.TypePostgreSQL, model.TypeMySQL:
		ad, _, err := h.Factory(ds.ID, db)
		if err != nil {
			return nil, err
		}
		defer ad.Close()

		if ds.Type == model.TypePostgreSQL {
			return queryColumnNames(ctx, ad, connQuery{
				// PG 必须按 table_schema 过滤（迁移 0042 之前这里传的是「库」，
				// 那时它其实就是 schema）。只按 table_name 过滤时，两个 schema
				// 下都有 orders 会把两套列名合并返回——补全列表里出现重复项，
				// 更严重的是泄露了用户无权访问的另一个 schema 的同名表的列名。
				SQL: `SELECT column_name FROM information_schema.columns
				      WHERE table_schema = $1 AND table_name = $2
				      ORDER BY ordinal_position`,
				Args: []any{schema, table},
			})
		}
		return queryColumnNames(ctx, ad, connQuery{
			SQL: `SELECT column_name FROM information_schema.columns
			      WHERE table_schema = ? AND table_name = ? ORDER BY ordinal_position`,
			Args: []any{db, table},
		})
	default:
		return []string{}, nil
	}
}

// connQuery 描述一次取列名的查询。
type connQuery struct {
	SQL  string
	Args []any
}

// queryColumnNames 执行取列名查询并整理成字符串切片。
func queryColumnNames(ctx context.Context, ad adapter.Adapter, q connQuery) ([]string, error) {
	res, err := ad.QueryWithArgs(ctx, q.SQL, q.Args, 2000)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(res.Rows))
	for _, row := range res.Rows {
		if len(row) == 0 {
			continue
		}
		if s, ok := row[0].(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

// mongoFieldNames 采样若干文档，把键名当作字段名。
//
// MongoDB 是无 schema 的：没有「列」的定义，只能采样。
//
// 用 $sample 而不是 find({}).limit(N)：
//   - find 从集合头部顺序取文档，若前几条恰好字段稀疏（比如刚插入的
//     骨架文档），补全会缺一大堆字段
//   - $sample 走随机采样，用 20 条能把「实际存在的字段」覆盖得比较全
//
// 采样条数控制在 20：这是补全，不是数据探查，没必要取更多；
// 而 $sample 对超大集合也是走随机游标，不会全表扫描。
func mongoFieldNames(ctx context.Context, factory AdapterFactory, dsID int64, db, coll string) ([]string, error) {
	// MongoDB 的库随命令传，连接串里的默认库由数据源配置决定：传空串。
	ad, _, err := factory(dsID, "")
	if err != nil {
		return nil, err
	}
	defer ad.Close()

	const sampleSize = 20
	res, err := adapter.QueryMongo(ctx, ad, adapter.MongoQueryRequest{
		Database:   db,
		Collection: coll,
		Op:         "aggregate",
		Args:       fmt.Sprintf(`([{"$sample":{"size":%d}}])`, sampleSize),
		Limit:      sampleSize,
	})
	if err != nil {
		return nil, err
	}
	// 结果的 Columns 就是这些文档键的并集
	out := res.Columns
	// 空集合的 $sample 返回空文档集，Columns 会退化成 {"_id"}。
	// 那不算「有字段」，但也比报错好——前端会显示「无字段」。
	return out, nil
}

// allowed 判断用户对 db/schema/table 是否有读权限。
//
// 鉴权对象的形状由数据源类型决定（见 querysvc.SQLAuthzObject）：PG 是五段
// ds:<id>:<db>:<schema>:<表>，其它类型是四段。这里**必须**与 querysvc 用同一条
// 拼装函数——两边各拼一份，改一处漏一处就会变成「查询能过、元数据说没权限」，
// 而那种不一致只会表现为补全列表空着，极难定位。
func (h *MetadataHandler) allowed(uid int64, ds *model.Datasource, db, schema, table string) bool {
	if h.Enforcer == nil {
		return true
	}
	obj := querysvc.SQLAuthzObject(ds.ID, ds.Type, db, schema, table)
	return h.Enforcer.Enforce(SubjectOf(uid), obj, "read")
}

// scopeLister 是可选的存储能力：按用户列出授权 scope。
// 定义成接口而不是直接加进 DatasourceStore，是为了不强迫所有实现都支持它。
type scopeLister interface {
	GrantScopes(ctx context.Context, userID, datasourceID int64) ([]string, error)
}

// databasesForTool / tablesForTool / columnsForTool 是 MCP 侧的元数据入口。
//
// 它们**不复制逻辑**，而是调 ListDatabases / ListTables / Columns 用的同一批
// 私有方法（databasesFor / redisDatabasesFor / tablesFor / allowed + columnsFor）。
// 两处各写一份的话，Redis 的「不按授权过滤」这类有意为之的特例迟早只在
// 一边实现，表现为「网页看得到、AI 看不到」（或反过来）。
// datasourceForTool 取数据源，并在「这个身份完全碰不到它」时给出与「不存在」
// **完全相同**的错误文案。
//
// 为什么并成一句：MCP 的 datasource_id 是模型（或用户）随手填的整数。
// 若「不存在」与「存在但你无权」能区分，就等于给了一个数据源 ID 枚举 Oracle ——
// 而 MCP 面向的正是会自动遍历参数的调用方（网页侧是带 id 的 URL，枚举成本高得多）。
//
// 判定口径与列表一致：管理角色免授权；其它角色要求至少有一条生效授权。
func (h *MetadataHandler) datasourceForTool(ctx context.Context, uid, datasourceID int64) (*model.Datasource, error) {
	ds, err := h.Store.Get(ctx, datasourceID)
	if err != nil {
		// 读失败 ≠ 不存在：平台库瞬断 / 密码解不开都说成「不存在或无权限」，
		// 会让模型去核对数据源名、让用户找 DBA，而真相只是连不上。
		// 原文只进日志（store 错误常带表名与 SQLSTATE）。
		if !isDatasourceMissing(err) {
			log.Printf("mcp datasourceForTool: read datasource %d: %v", datasourceID, err)
			return nil, errors.New("读取数据源失败")
		}
		return nil, &toolInputError{"数据源不存在或无权限"}
	}
	// 管理角色对所有数据源免授权（内置策略 ds:*:*:*），与 grants/mine 口径一致。
	//
	// 免申请查询的数据源（迁移 0040）：放行条件是**策略层已经授予整源**
	// （authz.AddOpenDatasourcePolicies 生成的 ds:<id>:*:*），而不是读
	// ds.OpenQuery 这一列。读列会绕过账号状态与角色：免申请策略靠 g 段生效，
	// 而 AllRoles 只取 active 用户、策略只发给 developer——停用账号（token
	// 12 小时内仍有效）就能经 MCP 枚举开放数据源的存在与 Redis 的全部 db 号
	// （databasesForTool 的 Redis 分支明确不做权限过滤）。
	//
	// 下面那段判「是不是管理角色」的 Enforce 必须继续用 ds:*:*:*：
	// 换成 ds:<id>:*:* 会让「零授权」判定失效（整源授权的开发者会命中它），
	// 于是「先 Enforce 整源、再查 GrantScopes」变成多余；而这里把整源 Enforce
	// 当作**额外放行条件**是安全的——它与授权判定同形，不引入第二套事实。
	//
	// 注意 `h.Enforcer != nil` 这个短路：Enforcer 为 nil 时**本函数不鉴权**，
	// 任意身份都能拿到数据源。这是既有行为（生产装配在 main 里一定会装 Enforcer），
	// 与本文件其它 fail-closed 注释并不一致；别把它当成「nil = 拒绝」。
	if h.Enforcer != nil && h.Enforcer.Enforce(SubjectOf(uid), fmt.Sprintf("ds:%d:%s", datasourceID, authz.ScopeDatabaseAll), "read") {
		return ds, nil
	}
	// 这里必须判 **ds:*:*:*** 这个管理角色专用的对象，不能判 ds:<id>:*:*：
	// 后者会被「整源授权」的普通开发者命中，于是「零授权」判定失效，
	// 一个还没拿到任何授权的开发者就能列出该数据源的全部库名。
	if h.Enforcer != nil && !h.Enforcer.Enforce(SubjectOf(uid), authz.BuiltinPolicyObject, "read") {
		st, ok := h.Store.(scopeLister)
		if !ok {
			// 断言失败 = 装配缺失。必须 fail-closed：放行的话，
			// 「store 不支持 scope 查询」会静默退化成「任何数据源都能列」，
			// 与 tablesFor / grantedTables 里对同一件事的处理口径相反。
			return nil, &toolInputError{"元数据服务未配置"}
		}
		scopes, serr := st.GrantScopes(ctx, uid, datasourceID)
		if serr != nil {
			// 授权查询失败同样拒绝：把故障当成「有授权」是越权，
			// 而且失败方向必须与 Casbin 的 fail-closed 一致。
			return nil, &toolInputError{"无法确认数据源权限，请稍后重试"}
		}
		if len(scopes) == 0 {
			return nil, &toolInputError{"数据源不存在或无权限"}
		}
	}
	return ds, nil
}

func (h *MetadataHandler) databasesForTool(ctx context.Context, uid, datasourceID int64) (
	names, nonEmpty []string, scanMaxKeys int, isRedis bool, err error) {
	if h.Factory == nil {
		return nil, nil, 0, false, &toolInputError{"元数据服务未配置"}
	}
	ds, gerr := h.datasourceForTool(ctx, uid, datasourceID)
	if gerr != nil {
		return nil, nil, 0, false, gerr
	}
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	if ds.Type == model.TypeRedis {
		names, nonEmpty, scanMaxKeys, err = h.redisDatabasesFor(ctx, ds)
		return names, nonEmpty, scanMaxKeys, true, err
	}
	names, err = h.databasesFor(ctx, ds, uid)
	return names, nil, 0, false, err
}

func (h *MetadataHandler) schemasForTool(ctx context.Context, uid, datasourceID int64, database string) ([]string, error) {
	if h.Factory == nil {
		return nil, &toolInputError{"元数据服务未配置"}
	}
	ds, err := h.datasourceForTool(ctx, uid, datasourceID)
	if err != nil {
		return nil, err
	}
	// 库级闸门与 /schemas 一致，且必须**在类型判断之前**：
	// 网页侧 ListSchemas 本轮把闸门扩到了所有类型（堵「403 还是 200」的类型探针），
	// MCP 侧若仍「非 PG 直接回空清单」，同一件事就出现两种答复——web 403、
	// MCP 200 空数组——那正是 mcp_handler「同一批工具对同一件事必须只有一种说法」
	// 要防的分叉。
	//
	// 空 database 在这里拿到 `ds:<id>::*` 去判：整源授权（ds:<id>:*:*，模式串含 *
	// 做前缀匹配）通过，库级授权（ds:<id>:<库>:*）不匹配 → 拒绝。
	if !h.allowed(uid, ds, database, "*", "*") {
		return nil, &toolInputError{"你对该库没有查询授权"}
	}
	// 非 PG 没有 schema 这一层：给空列表而不是报错，模型据此知道直接用库名。
	if ds.Type != model.TypePostgreSQL {
		return []string{}, nil
	}
	if strings.TrimSpace(database) == "" {
		return nil, &toolInputError{"请指定 database（PostgreSQL 的库名）"}
	}
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	return h.schemasFor(ctx, ds, uid, database)
}

// 第三个返回值 granted 与 tablesFor 同义：调用方靠它区分「库里真的没有表」
// 与「一张都没授到」，后者必须记成 denied（否则 MCP 侧的表枚举探查在审计
// 「结果」维度会被归成成功）。
func (h *MetadataHandler) tablesForTool(ctx context.Context, uid, datasourceID int64, database, schema string) ([]string, bool, error) {
	if h.Factory == nil {
		return nil, false, &toolInputError{"元数据服务未配置"}
	}
	ds, err := h.datasourceForTool(ctx, uid, datasourceID)
	if err != nil {
		return nil, false, err
	}
	// Redis 没有表：给空列表而不是报错，模型据此知道该改用 query_redis。
	//
	// 但**零授权必须 granted=false**（与网页侧 ListTables 的 Redis 早退同口径）：
	// 完全零授权已被 datasourceForTool 拦下，这里补的是「有源授权、无该 db 授权」
	// ——不判的话网页记 denied、MCP 记成功，分叉仍在。
	// database 必须校验。缺了它，审计里会落下 `database: ""`，而摘要模板的
	// 「库 {database}」段取不到值会被整段丢掉，记录退化成「共 12 个」——
	// 恰好抹掉「它枚举了哪个库」这条最该留下的信息。
	//
	// 与 schemasForTool 的差别是**有意的**，别去「统一」：那边只有 PG 需要
	// database（非 PG 没有 schema 这一层，database 不适用，传空也只是回空清单，
	// 没有任何东西被枚举）；这里对所有非 Redis 类型都必须校验，因为表名
	// 确实是按库取的。Redis 在上面提前返回空清单（它没有表的概念）。
	if strings.TrimSpace(database) == "" {
		return nil, false, &toolInputError{"请指定 database（库名）"}
	}
	// Redis 没有表：给空列表而不是报错，模型据此知道该改用 query_redis。
	//
	// 放在 database 校验**之后**（与网页侧 ListTables 的 requireConcreteDB 同序）：
	// 放前面的话空 database 会让鉴权对象变成 `ds:<id>::*`，库级策略不命中 →
	// 库级授权用户被记成 denied，而网页侧同场景是 400 且不写 denied；附带审计
	// detail 落 `database: ""` 会让摘要丢掉「库 {database}」段。
	//
	// 零授权必须 granted=false（与网页侧 Redis 早退同口径）：完全零授权已被
	// datasourceForTool 拦下，这里补的是「有源授权、无该 db 授权」。
	if ds.Type == model.TypeRedis {
		if !h.allowed(uid, ds, database, "*", "*") {
			return []string{}, false, nil
		}
		return []string{}, true, nil
	}
	if ds.Type == model.TypePostgreSQL && strings.TrimSpace(schema) == "" {
		return nil, false, &toolInputError{"PostgreSQL 需要指定 schema（先用 list_schemas 查看）"}
	}
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	return h.tablesFor(ctx, ds, uid, database, schema)
}

func (h *MetadataHandler) columnsForTool(ctx context.Context, uid, datasourceID int64, database, schema, table string) ([]string, error) {
	if h.Factory == nil {
		return nil, &toolInputError{"元数据服务未配置"}
	}
	ds, err := h.datasourceForTool(ctx, uid, datasourceID)
	if err != nil {
		return nil, err
	}
	if ds.Type == model.TypePostgreSQL && strings.TrimSpace(schema) == "" {
		return nil, &toolInputError{"PostgreSQL 需要指定 schema（先用 list_schemas 查看）"}
	}
	// database / table 必须校验：同 tablesForTool 的理由——空值会让摘要模板的
	// 「库 {database}」「表 {table}」整段被丢掉，审计退化成「共 0 个」，
	// 恰好抹掉本次提交最想留下的「它看了哪张表」。Redis 没有列的概念，不校验。
	if ds.Type != model.TypeRedis {
		if strings.TrimSpace(database) == "" {
			return nil, &toolInputError{"请指定 database（库名）"}
		}
		if strings.TrimSpace(table) == "" {
			return nil, &toolInputError{"请指定 table（表名）"}
		}
	}
	// 表级鉴权与 /columns 完全一致：没读过这张表的人不需要知道它的列名
	if !h.allowed(uid, ds, database, schema, table) {
		return nil, &toolInputError{"你对这张表没有查询授权"}
	}
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	return h.columnsFor(ctx, ds, database, schema, table)
}
