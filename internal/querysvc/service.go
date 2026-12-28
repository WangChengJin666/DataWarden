package querysvc

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
)

var (
	// ErrForbidden 表示用户对目标库无读权限。
	ErrForbidden = errors.New("forbidden")
	// ErrNoDatabase 表示请求未声明目标库，无法做库级鉴权。
	//
	// 曾经叫 ErrNoTables（逐表鉴权时代的命名）。授权粒度改成「数据源 + 库」
	// 后表清单不再参与鉴权，缺表是合法的、缺库才是错误，故更名。
	ErrNoDatabase = errors.New("no database declared in request")
	// ErrNoSchema 表示 PostgreSQL 请求未声明 schema（迁移 0042）。
	//
	// PG 的鉴权对象是五段 ds:<id>:<db>:<schema>:<表>。缺 schema 时**不能**
	// 退化成四段去判：四段对象对整源授权 ds:<id>:*:*（前缀 ds:<id>:）照样
	// 命中，判定会「通过」，而 SQL 实际连在哪个库、查哪个 schema 都不受约束——
	// 那是鉴权对象与执行目标不一致，正是 ExecuteSQL 开头那段注释说的 fail-closed
	// 要防的事。所以缺 schema 必须拒，而不是少拼一段。
	ErrNoSchema = errors.New("no schema declared in request")
	// ErrNoCollection 表示 MongoDB 查询未指定集合，无法定位查询目标。
	// 这是执行前置条件，不是权限错误。
	ErrNoCollection = errors.New("no collection declared in request")
	// ErrNotReadOnly 表示语句不是只读的。
	ErrNotReadOnly = errors.New("statement is not read-only")
)

// SQLAuthzObject 拼 SQL 类查询的鉴权对象。
//
// PostgreSQL 多库（迁移 0042）之后多一层 schema，是五段：
//
//	ds:<id>:<db>:<schema>:<表>
//
// 其它类型（MySQL / MongoDB）没有 schema 这一层，仍是四段：
//
//	ds:<id>:<db>:<表>
//
// ## 为什么分两个形状而不是统一五段
//
// 统一五段（给非 PG 填 schema="*"）在 keyMatch 的前缀语义下是兼容的——整源
// 授权 ds:<id>:*:* 的前缀只有 ds:<id>:，五段照样命中。但 Redis 的 key 级判定
// 另有一套候选展开（KeyCandidates），改它等于动一条与本次需求无关、且已经
// 被多轮复核钉住的链路。所以这里按类型分形状，把爆炸半径限制在 PG 上。
//
// ## 为什么 PG 缺 schema 直接报错而不是少拼一段
//
// 见 ErrNoSchema 的注释：少拼一段不会让判定失败，只会让它**在错误的语义下
// 成功**，比拒绝危险得多。
func SQLAuthzObject(dsID int64, typ model.DatasourceType, db, schema, table string) string {
	if typ == model.TypePostgreSQL {
		return fmt.Sprintf("ds:%d:%s:%s:%s", dsID, db, schema, table)
	}
	return fmt.Sprintf("ds:%d:%s:%s", dsID, db, table)
}

// Enforcer 是权限判定的最小接口，便于测试替换。
type Enforcer interface {
	Enforce(subject, object, action string) bool
}

// AuditEvent 是一次审计记录。
//
// 新增的几个字段（ActorRole / ObjectType / ObjectID / Subject）是为了让审计
// **按字段可查、可显示**，而不是把一切都塞进 Detail 再由页面去猜：
//
//   - Object 仍是人可读的完整标识（"datasource:14"），保持向后兼容，
//     也方便直接看日志文件；
//   - ObjectType + ObjectID 是它的结构化拆分，供「按对象精确筛选」用。
//     只按 Object 做前缀匹配无法精确查某个 id（"datasource:1" 会命中 14）；
//   - ActorRole 是**操作当时**的角色，不是查库时的当前角色——
//     开发者后来被提成超管，历史记录不能因此变成「超管做的」；
//   - Subject 是主体名快照（数据源名 / 用户名 / 工单号），
//     对象改名或删除后历史记录仍然可读。
//
// 都允许为空：Logger 会按 Action + Object + Detail 尽力推导，
// 推导不出来就留空，由展示层回退。
type AuditEvent struct {
	ActorID   int64
	ActorName string
	// ActorRole 是操作当时的角色。httpapi 从 JWT 里取，querysvc 从 Subject 推。
	ActorRole string
	Action    string
	Object    string
	// ObjectType / ObjectID 是 Object 的结构化拆分，可不填。
	ObjectType string
	ObjectID   int64
	// Subject 是这条记录的主体名快照，可不填。
	Subject   string
	Detail    map[string]any
	IP        string
	UserAgent string
	At        time.Time
}

// Auditor 负责落库审计。
type Auditor interface {
	Record(ctx context.Context, e AuditEvent) error
}

// SQLRequest 是一次受控查询请求。
type SQLRequest struct {
	Subject string // "u:42"
	ActorID int64
	// ActorRole 是操作人**当时**的角色，写进审计后不再随账号变动。
	// 空值合法（内部调用、测试），审计侧按空串落库。
	ActorRole    string
	ActorName    string
	DatasourceID int64
	// DatasourceType 决定鉴权对象的形状：PostgreSQL 五段（含 schema），
	// 其它类型四段（见 SQLAuthzObject）。
	//
	// 它由调用方从数据源行里取，**不要**从 adapter 反推——反推要把
	// adapter 的具体类型暴露给 querysvc，而「权限判定在 querysvc、不在
	// adapter」这条边界要求 querysvc 只依赖接口。
	DatasourceType model.DatasourceType
	// Database 是查询落在哪个 **database**：MySQL / MongoDB 是库名，
	// PostgreSQL 多库改造后也是 database（迁移 0042 之前这里存的是 schema）。
	Database string
	// Schema 是 PostgreSQL 的 schema。PG 必填——缺了直接拒（见 ErrNoSchema）。
	// 其它类型留空，不参与鉴权对象。
	Schema string
	// Tables 是本次查询涉及的表，**不参与鉴权**，只写进审计便于事后追溯。
	// 传空合法：授权粒度是库，用户不需要为了执行一条 SQL 先去勾表。
	Tables    []string
	SQL       string
	RowLimit  int
	IP        string
	UserAgent string
	// Source 标注这次查询来自哪条入口："web"（网页）或 "mcp"（AI 客户端）。
	//
	// 它**只进审计**，不参与任何鉴权判定：两条入口的权限判决必须完全相同。
	// 空值按 "web" 处理——存量调用方不必改，行为与加这个字段之前一致。
	Source string
}

// Service 编排查询流程：鉴权 → 只读校验 → 限行 → 执行 → 结果处理（Rules，当前为空即不脱敏）→ 审计。
type Service struct {
	Enforcer Enforcer
	Auditor  Auditor
	Rules    Rules
	Timeout  time.Duration
	// DefaultRowLimit 为 0 时使用 500。
	DefaultRowLimit int
}

func (s *Service) executeTimeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return 30 * time.Second
}

func (s *Service) rowLimit(req int) int {
	if req > 0 {
		return req
	}
	if s.DefaultRowLimit > 0 {
		return s.DefaultRowLimit
	}
	return 500
}

// ExecuteSQL 执行受控查询。ad 由调用方按数据源构造，便于测试注入。
//
// 授权粒度是「数据源 + 库」：用户对某个库有 read 权限，该库下的所有表
// 都可以查。鉴权因此只需要一次库级判定，不再逐表判定——
//
//	obj := ds:<id>:<库>:*
//
// 为什么不再逐表：一张一张表去勾选，对使用者是纯粹的负担（查一条 JOIN
// 就要把涉及的每张表都记得勾上，漏一张就是 403），对平台也不增加任何
// 安全性——表级 scope 和整库 scope 都由同一条 Casbin 策略表达，
// 区别只在「授权申请时要不要细化」，而现在产品上只申请到库。
//
// 保留 req.Tables 的用途只有审计：记下这次查了哪些表，便于事后追溯，
// 但它不参与鉴权，传空也合法。表名是用户自述的，不能拿来当权限依据——
// 真按它鉴权，用户只要故意少报一张表就能绕过（SQL 实际访问了哪张表
// 由数据库决定，不由请求体决定）。
func (s *Service) ExecuteSQL(ctx context.Context, req SQLRequest, ad adapter.Adapter) (*QueryResult, error) {
	if s.Rules == nil {
		s.Rules = DefaultRules()
	}

	// 1. 库级鉴权：任一库名缺失都无法判定，直接拒绝（fail-closed）
	//
	// 空库名**不是**安全的：拼出的 ds:<id>::* 会被 keyMatch 的 * 后缀
	// 命中管理角色的 ds:*:*:*，而 SQL 实际在哪执行取决于连接——
	// 鉴权对象与执行目标不一致。所以库名必须非空。
	//
	// req.Database 的非空由 handler 保证（httpapi.sqlQueryRequest 上有
	// binding:"required"），这里仍判一次：将来新增内部调用方
	// （批处理、CLI）时不能指望它们遵守 handler 的约束。
	if strings.TrimSpace(req.Database) == "" {
		s.audit(ctx, req, "query.denied", map[string]any{"reason": "no database declared"})
		return nil, ErrNoDatabase
	}

	// PostgreSQL 的 schema 与 database 同为鉴权对象的组成部分，缺了必须拒。
	// 理由见 ErrNoSchema：少拼一段不会让判定失败，只会让它在错误的语义下成功。
	if req.DatasourceType == model.TypePostgreSQL && strings.TrimSpace(req.Schema) == "" {
		s.audit(ctx, req, "query.denied", map[string]any{
			"reason":   "no schema declared",
			"database": req.Database,
		})
		return nil, ErrNoSchema
	}

	obj := SQLAuthzObject(req.DatasourceID, req.DatasourceType, req.Database, req.Schema, "*")
	if !s.Enforcer.Enforce(req.Subject, obj, "read") {
		// 不提示具体缺什么权限：库级的拒绝已经足够明确，
		// 再细说就等于告诉用户「这个数据源上有哪些库」
		s.audit(ctx, req, "query.denied", map[string]any{
			"reason":   "no grant",
			"database": req.Database,
			"schema":   req.Schema,
		})
		return nil, ErrForbidden
	}

	// 2. 只读校验
	if !adapter.IsReadOnlySQL(req.SQL) {
		s.audit(ctx, req, "query.denied", map[string]any{
			"reason":   "not read-only",
			"database": req.Database,
		})
		return nil, ErrNotReadOnly
	}

	// 3. 带超时执行
	//
	// 有库名就用 QueryInDatabase：MySQL 的连接串只带数据源配置的默认库，
	// 用户在查询页选的库从未参与连接，SQL 里写裸表名（补全会主动省掉
	// 库前缀）时直接报 Error 1046 No database selected。其它类型不实现
	// 该方法，走原来的 Query——它们的库名要么在连接串里，要么随命令传。
	//
	// PostgreSQL 属于「库名在连接串里」那一类：多库改造把目标 database
	// 放在**构造适配器时**（AdapterFactory 的第二个参数），所以这里拿到的
	// ad 已经连在 req.Database 上，直接 Query 即可，schema 由语句自己带前缀。
	limit := s.rowLimit(req.RowLimit)
	execCtx, cancel := context.WithTimeout(ctx, s.executeTimeout())
	defer cancel()

	start := time.Now()
	res, err := queryInDatabase(execCtx, ad, req.Database, req.SQL, limit)
	if err != nil {
		s.audit(ctx, req, "query.failed", map[string]any{
			"error":      err.Error(),
			"database":   req.Database,
			"schema":     req.Schema,
			"elapsed_ms": time.Since(start).Milliseconds(),
		})
		return nil, fmt.Errorf("execute query: %w", err)
	}

	// 4. 结果脱敏。Rules 由 DefaultRules 决定：当前为空，等同于不脱敏、
	//    返回原文；MaskResult 在空规则下是 no-op。将来恢复字段级脱敏时
	//    只需在 DefaultRules 补规则，这里不用改。
	s.Rules.MaskResult(res)

	// 5. 审计成功
	s.audit(ctx, req, "query.execute", map[string]any{
		"row_count":  res.RowCount,
		"truncated":  res.Truncated,
		"elapsed_ms": res.ElapsedMs,
	})
	return res, nil
}

// queryInDatabase 在 req 声明的库下执行查询，适配器不支持时退回默认连接。
//
// 这里只做「怎么执行」，不做任何权限判断：库名已经在上一步按
// ds:<id>:<库>:<表> 鉴过权，能走到这里的库名都是用户有权访问的。
func queryInDatabase(ctx context.Context, ad adapter.Adapter, db, sqlText string, limit int) (*adapter.QueryResult, error) {
	if q, ok := ad.(adapter.DatabaseQuerier); ok && db != "" {
		return q.QueryInDatabase(ctx, db, sqlText, limit)
	}
	return ad.Query(ctx, sqlText, limit)
}

// audit 写入审计事件。审计失败只记录日志，不阻断业务
// —— 否则数据库抖动会让所有查询不可用。
func (s *Service) audit(ctx context.Context, req SQLRequest, action string, detail map[string]any) {
	if s.Auditor == nil {
		return
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["sql"] = req.SQL
	detail["datasource_id"] = req.DatasourceID
	detail["database"] = req.Database
	detail["tables"] = req.Tables
	// 来源只用于事后区分「人点的」与「AI 调的」，不参与任何判定
	source := req.Source
	if source == "" {
		source = "web"
	}
	detail["source"] = source

	err := s.Auditor.Record(ctx, AuditEvent{
		ActorID:    req.ActorID,
		ActorName:  req.ActorName,
		ActorRole:  req.ActorRole,
		Action:     action,
		Object:     fmt.Sprintf("datasource:%d", req.DatasourceID),
		ObjectType: "datasource",
		ObjectID:   req.DatasourceID,
		Detail:     detail,
		IP:         req.IP,
		UserAgent:  req.UserAgent,
		At:         time.Now(),
	})
	if err != nil {
		log.Printf("audit write failed (action=%s ds=%d): %v", action, req.DatasourceID, err)
	}
}
