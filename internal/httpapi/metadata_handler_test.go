package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/authz"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

// --- 测试替身 ---

// errAdapter 的所有元数据方法都失败，用于验证错误被如实报出。
type errAdapter struct {
	err error
}

func (e *errAdapter) Ping(ctx context.Context) error                        { return e.err }
func (e *errAdapter) ListDatabases(ctx context.Context) ([]string, error)   { return nil, e.err }
func (e *errAdapter) ListTables(ctx context.Context, db string) ([]string, error) {
	return nil, e.err
}
func (e *errAdapter) Query(ctx context.Context, sql string, limit int) (*adapter.QueryResult, error) {
	return nil, e.err
}
func (e *errAdapter) QueryWithArgs(ctx context.Context, sql string, args []any, limit int) (*adapter.QueryResult, error) {
	return nil, e.err
}
func (e *errAdapter) Close() error { return nil }

// okAdapter 返回固定元数据，用于验证成功路径。
type okAdapter struct {
	databases []string
	tables    []string
	// argRows 是 QueryWithArgs 的返回行。columnsFor 走它取列名——
	// 不注入就恒为空，datasource.columns 的 count 断言会失去区分力
	//（把实现改成硬编码 count: 0 也照样绿）。零值保持既有行为。
	argRows [][]any
}

func (a *okAdapter) Ping(ctx context.Context) error                      { return nil }
func (a *okAdapter) ListDatabases(ctx context.Context) ([]string, error) { return a.databases, nil }
func (a *okAdapter) ListTables(ctx context.Context, db string) ([]string, error) {
	return a.tables, nil
}
func (a *okAdapter) Query(ctx context.Context, sql string, limit int) (*adapter.QueryResult, error) {
	return &adapter.QueryResult{}, nil
}
func (a *okAdapter) QueryWithArgs(ctx context.Context, sql string, args []any, limit int) (*adapter.QueryResult, error) {
	return &adapter.QueryResult{Rows: a.argRows}, nil
}
func (a *okAdapter) Close() error { return nil }

// grantStorer 在 memDatasources 基础上实现 scopeLister。
type grantStorer struct {
	*memDatasources
	scopes []string
	err    error
}

func (g *grantStorer) GrantScopes(ctx context.Context, userID, dsID int64) ([]string, error) {
	return g.scopes, g.err
}

// plainStorer 故意不实现 scopeLister，用于验证断言失败时不再静默。
type plainStorer struct {
	*memDatasources
}

// allowAll 放行一切，便于单独验证错误处理路径。
type allowAll struct{}

func (allowAll) Enforce(subject, obj, action string) bool { return true }

// denyAll 拒绝一切，用于验证权限过滤。
type denyAll struct{}

func (denyAll) Enforce(subject, obj, action string) bool { return false }

// newMetadataRouter 构造只挂元数据路由的测试引擎。
func newMetadataRouter(t *testing.T, h *MetadataHandler) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// 直接注入身份，绕开 JWT：本文件只测 handler 的错误处理与权限过滤
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(1))
		c.Set(ctxUsername, "alice")
		c.Set(ctxRole, string(model.RoleDeveloper))
		c.Next()
	})
	g := r.Group("/datasources/:id")
	g.GET("/databases", h.ListDatabases)
	g.GET("/schemas", h.ListSchemas)
	g.GET("/tables", h.ListTables)
	g.GET("/columns", h.Columns)
	g.GET("/schema", h.Schema)
	return r
}

func seedDS() *memDatasources {
	return &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "pg", Type: model.TypePostgreSQL, Database: "shop"},
		{ID: 2, Name: "redis", Type: model.TypeRedis},
	}}
}

// TestMetadata_ListDatabases_ErrorIs502 是「元数据吞错」的回归测试。
//
// 之前所有错误都被吞成 200 + 空数组，导致「账号没权限」与
// 「库连不上」在接口层无法区分，用户看到空下拉却查不出原因。
func TestMetadata_ListDatabases_ErrorIs502(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &errAdapter{err: errors.New("connection refused")}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/databases", nil))

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502；错误必须报出而不是吞成空数组，body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "connection refused") {
		t.Errorf("响应应包含原始错误信息，body=%s", w.Body.String())
	}
}

// Factory 构造失败同样是故障，必须 502。
func TestMetadata_ListDatabases_FactoryErrorIs502(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return nil, errors.New("bad tls config") }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/databases", nil))

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
	}
}

// 成功但为空时必须是 200 + 空数组：
// 前端靠这个区分「确实没有可见的库」（可退回手填）与「故障」（该报错）。
func TestMetadata_ListDatabases_EmptyIs200(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &okAdapter{databases: nil}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/databases", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Errorf("空结果应序列化为 []，body=%s", w.Body.String())
	}
}

func TestMetadata_ListTables_ErrorIs502(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &errAdapter{err: errors.New("timeout")}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/tables?db=shop&schema=public", nil))

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
	}
}

// Redis 没有表的概念，直接 200 + 空数组，不去连库。
func TestMetadata_ListTables_RedisReturnsEmpty(t *testing.T) {
	called := false
	h := &MetadataHandler{
		Store: seedDS(),
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			called = true
			return &okAdapter{}, nil
		}),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/2/tables?db=0", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if called {
		t.Error("Redis 不应构造 adapter")
	}
}

// 只授权部分表时走 GrantScopes 分支，不能去 ListTables
// （那会泄露用户无权看到的表存在性）。
func TestMetadata_ListTables_UsesGrantScopesWhenPartiallyAuthorized(t *testing.T) {
	store := &grantStorer{
		memDatasources: seedDS(),
		scopes:         []string{"shop:orders", "shop:users", "other:payments"},
	}
	called := false
	h := &MetadataHandler{
		Store: store,
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			called = true
			return &okAdapter{tables: []string{"secret_table"}}, nil
		}),
		// 先拒绝 db 通配，走 scope 分支
		Enforcer: partialAuthz{allowObj: "ds:1:shop:public:orders"},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/tables?db=shop&schema=public", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if called {
		t.Error("部分授权时不应调用 ListTables：会列出整个库的表名")
	}
	body := w.Body.String()
	if !strings.Contains(body, "orders") || !strings.Contains(body, "users") {
		t.Errorf("应返回授权范围内的表，body=%s", body)
	}
	if strings.Contains(body, "payments") {
		t.Errorf("不应包含其他库的表，body=%s", body)
	}
}

// partialAuthz 只放行指定 object，其余拒绝。
type partialAuthz struct{ allowObj string }

func (p partialAuthz) Enforce(subject, obj, action string) bool { return obj == p.allowObj }

// 整数据源授权（scope = "*"）的用户必须能列出表。
//
// 这条用**真实 Casbin**（而不用 allowAll / denyAll 替身）来验证，
// 因为整源授权能列出表，靠的不是 tablesFor 里的某个特判分支，
// 而是 `ds:<id>:*:*` 策略经 keyMatch 命中 `ds:<id>:<库>:*` 判定。
// 用替身伪造「只放行库级通配」会让测试歪打正着地通过，
// 却掩盖了真实的判定路径——第一版测试就是这样写错的：
// 它配 denyAll + scopes=["*"]，走的是后来被确认不可达的死分支。
//
// 若将来有人把策略拼错（例如落成 `ds:<id>:*` 少一段），
// 这里会直接失败。
func TestMetadata_ListTables_AllDatabasesScopeListsTables(t *testing.T) {
	enforcer, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	// 与 SyncGrants 对 ScopeAllDatabases 的处理保持一致：拼成 ds:<id>:*:*
	if err := enforcer.SyncGrants([]authz.GrantPolicy{
		{UserID: 1, DatasourceID: 1, Scope: authz.ScopeAllDatabases, Action: "read"},
	}); err != nil {
		t.Fatalf("sync grants: %v", err)
	}

	store := &grantStorer{
		memDatasources: seedDS(),
		scopes:         []string{authz.ScopeAllDatabases},
	}
	h := &MetadataHandler{
		Store: store,
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			return &okAdapter{tables: []string{"users", "orders"}}, nil
		}),
		Enforcer: enforcer,
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/tables?db=shop&schema=public", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "orders") || !strings.Contains(body, "users") {
		t.Errorf("整数据源授权应能列出全部表，body=%s", body)
	}
}

// 整源授权下，换成另一个库也必须能列出表——这是「所有库」的实际含义。
func TestMetadata_ListTables_AllDatabasesScopeCoversEveryDatabase(t *testing.T) {
	enforcer, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	if err := enforcer.SyncGrants([]authz.GrantPolicy{
		{UserID: 1, DatasourceID: 1, Scope: authz.ScopeAllDatabases, Action: "read"},
	}); err != nil {
		t.Fatalf("sync grants: %v", err)
	}
	h := &MetadataHandler{
		Store: &grantStorer{
			memDatasources: seedDS(),
			scopes:         []string{authz.ScopeAllDatabases},
		},
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			return &okAdapter{tables: []string{"trades"}}, nil
		}),
		Enforcer: enforcer,
	}
	r := newMetadataRouter(t, h)

	// payment 库从未出现在任何 scope 里，整源授权下同样可列
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/tables?db=payment&schema=public", nil))

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "trades") {
		t.Fatalf("整数据源授权应覆盖任意库，status=%d body=%s", w.Code, w.Body.String())
	}
}

// 别的数据源不能被整源授权覆盖：核对策略里数据源 ID 是钉死的。
func TestMetadata_ListTables_AllDatabasesScopeIsPerDatasource(t *testing.T) {
	enforcer, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	if err := enforcer.SyncGrants([]authz.GrantPolicy{
		{UserID: 1, DatasourceID: 1, Scope: authz.ScopeAllDatabases, Action: "read"},
	}); err != nil {
		t.Fatalf("sync grants: %v", err)
	}
	h := &MetadataHandler{
		Store: &grantStorer{
			memDatasources: &memDatasources{items: []model.Datasource{
				{ID: 2, Name: "other", Type: model.TypePostgreSQL, Database: "shop"},
			}},
			scopes: []string{authz.ScopeAllDatabases},
		},
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			return &okAdapter{tables: []string{"should_not_leak"}}, nil
		}),
		Enforcer: enforcer,
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/2/tables?db=shop&schema=public", nil))

	if strings.Contains(w.Body.String(), "should_not_leak") {
		t.Errorf("数据源 1 的整源授权不能覆盖数据源 2，body=%s", w.Body.String())
	}
}

// 只授了部分表、且没有整源授权时，仍然只列授权表（不能因为放宽口径
// 就把所有有库权限的人当成本库全表可见）。
func TestMetadata_ListTables_PartialScopeStillFiltered(t *testing.T) {
	store := &grantStorer{
		memDatasources: seedDS(),
		scopes:         []string{"shop:orders"},
	}
	h := &MetadataHandler{
		Store: store,
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			return &okAdapter{tables: []string{"orders", "users", "secrets"}}, nil
		}),
		Enforcer: denyAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/tables?db=shop&schema=public", nil))

	body := w.Body.String()
	if !strings.Contains(body, "orders") {
		t.Errorf("应包含受权的 orders，body=%s", body)
	}
	if strings.Contains(body, "secrets") {
		t.Errorf("不应包含未受权的 secrets，body=%s", body)
	}
}

// scopeLister 断言失败必须报错而不是返回空数组：
// Store 没实现 GrantScopes 说明装配漏了，是部署缺陷。
func TestMetadata_ListTables_MissingScopeListerIs502(t *testing.T) {
	store := &plainStorer{memDatasources: seedDS()}
	h := &MetadataHandler{
		Store:    store,
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
		Enforcer: denyAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/tables?db=shop&schema=public", nil))

	if w.Code == http.StatusOK && strings.Contains(w.Body.String(), `"items":[]`) {
		t.Fatal("Store 未实现 GrantScopes 时不能静默返回空数组——那是部署缺陷，不是「没有表」")
	}
}

// Columns 的表级鉴权是唯一阻止列名泄露的关卡，必须有测试。
func TestMetadata_Columns_ForbiddenWithoutGrant(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
		Enforcer: denyAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/columns?db=shop&schema=public&table=orders", nil))

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（无表权限不能拿列名）, body=%s", w.Code, w.Body.String())
	}
}

func TestMetadata_Columns_MissingParamsIs400(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	for _, path := range []string{
		"/datasources/1/columns",
		"/datasources/1/columns?db=shop",
		"/datasources/1/columns?table=orders",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", path, w.Code)
		}
	}
}

// schemaAdapter 在 okAdapter 基础上实现 adapter.SchemaReader，
// 用于验证整库表结构的返回与按表裁剪。
type schemaAdapter struct {
	*okAdapter
	tables []adapter.TableColumns
	err    error
	// oneByOne 记录 ListTableSchema 被请求过的表名，用于验证
	// 「部分表授权」分支不去列全库表
	oneByOne []string
}

func (s *schemaAdapter) ListSchema(ctx context.Context, db string) ([]adapter.TableColumns, error) {
	return s.tables, s.err
}

func (s *schemaAdapter) ListTableSchema(ctx context.Context, db, table string) ([]string, error) {
	s.oneByOne = append(s.oneByOne, table)
	for _, t := range s.tables {
		if t.Table == table {
			return t.Columns, nil
		}
	}
	// 与真实实现一致：表不存在给空切片 + nil，不报错
	return []string{}, nil
}

// Schema 是把 `别名.` 补全所需的数据一次性交给前端的接口，
// 成功路径要保证字段顺序保持建表顺序（前端直接按顺序展示）。
func TestMetadata_Schema_ReturnsColumns(t *testing.T) {
	h := &MetadataHandler{
		Store: seedDS(),
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			return &schemaAdapter{
				okAdapter: &okAdapter{},
				tables: []adapter.TableColumns{
					{Table: "app_user", Columns: []string{"id", "name", "email"}},
				},
			}, nil
		}),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/schema?db=shop&schema=public", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "app_user") || !strings.Contains(body, `"email"`) {
		t.Errorf("应返回表名与字段名，body=%s", body)
	}
}

// 不支持批量能力的适配器（Mongo / Redis）返回 200 + 空清单，
// 让前端的补全逻辑统一降级，不必为数据源类型写分支。
func TestMetadata_Schema_UnsupportedAdapterIsEmpty(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/schema?db=shop&schema=public", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Errorf("不支持时应返回空清单，body=%s", w.Body.String())
	}
}

// 没有该库权限时直接 403，不连库：能列出表结构本身就是信息泄露。
func TestMetadata_Schema_ForbiddenWithoutGrant(t *testing.T) {
	h := &MetadataHandler{
		Store: &grantStorer{memDatasources: seedDS()},
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			return &schemaAdapter{okAdapter: &okAdapter{}}, nil
		}),
		Enforcer: denyAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/schema?db=shop&schema=public", nil))

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
	}
}

// 只授了部分表（有表级 read 但无库级通配）时，必须 200 且只返回受权表的字段，
// 并且**不能**调 ListSchema（那会把整个库的表名从目标库读进进程）。
//
// 这条对应「申请人要能拿到字段提示」：提交工单页对部分授权的号也要能补全，
// 而不是整库无通配就 403——前端对 403 一律跳登录，会把没授权误报成登录失效。
func TestMetadata_Schema_PartialTablesOnlyReturnsGranted(t *testing.T) {
	store := &grantStorer{
		memDatasources: seedDS(),
		scopes:         []string{"shop:orders", "other:payments"},
	}
	listedWholeDB := false
	ad := &schemaAdapter{
		okAdapter: &okAdapter{},
		tables: []adapter.TableColumns{
			{Table: "orders", Columns: []string{"id", "amount"}},
			{Table: "secrets", Columns: []string{"token"}},
		},
	}
	h := &MetadataHandler{
		Store: store,
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			return &schemaCountingAdapter{schemaAdapter: ad, onListSchema: func() { listedWholeDB = true }}, nil
		}),
		// 只放行 orders 这张表
		Enforcer: partialAuthz{allowObj: "ds:1:shop:public:orders"},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/schema?db=shop&schema=public", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if listedWholeDB {
		t.Error("部分表授权时不应调用 ListSchema：会把整个库的表名读进进程")
	}
	body := w.Body.String()
	if !strings.Contains(body, "orders") || !strings.Contains(body, `"amount"`) {
		t.Errorf("应返回受权表的字段，body=%s", body)
	}
	if strings.Contains(body, "secrets") || strings.Contains(body, "token") {
		t.Errorf("不应包含未受权表的字段，body=%s", body)
	}
	// 只问了受权的表：other 库的表不该被问，secrets 也不该被问
	for _, asked := range ad.oneByOne {
		if asked != "orders" {
			t.Errorf("只该向目标库问受权的表，却问了 %q", asked)
		}
	}
}

// 整数据源授权（scope = "*"）的用户也要能拿到字段提示：这是开发者申请
// 授权后的常态，走 ListSchema 全量路径（与查询页一致）。
func TestMetadata_Schema_AllDatabasesScopeListsWholeDB(t *testing.T) {
	enforcer, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	if err := enforcer.SyncGrants([]authz.GrantPolicy{
		{UserID: 1, DatasourceID: 1, Scope: authz.ScopeAllDatabases, Action: "read"},
	}); err != nil {
		t.Fatalf("sync grants: %v", err)
	}
	ad := &schemaAdapter{
		okAdapter: &okAdapter{},
		tables: []adapter.TableColumns{
			{Table: "orders", Columns: []string{"id", "amount"}},
			{Table: "users", Columns: []string{"id", "name"}},
		},
	}
	h := &MetadataHandler{
		Store:    &grantStorer{memDatasources: seedDS(), scopes: []string{authz.ScopeAllDatabases}},
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return ad, nil }),
		Enforcer: enforcer,
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/schema?db=shop&schema=public", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "orders") || !strings.Contains(body, "users") {
		t.Errorf("整源授权应返回整库结构，body=%s", body)
	}
}

// schemaCountingAdapter 记录是否走了 ListSchema 全量路径。
type schemaCountingAdapter struct {
	*schemaAdapter
	onListSchema func()
}

func (s *schemaCountingAdapter) ListSchema(ctx context.Context, db string) ([]adapter.TableColumns, error) {
	if s.onListSchema != nil {
		s.onListSchema()
	}
	return s.schemaAdapter.ListSchema(ctx, db)
}

// Store 没实现 GrantScopes 且又需要按部分表裁剪时，必须报错（502），
// 不能静默返回空结构——那会让补全「看着正常就是不提示」。
func TestMetadata_Schema_MissingScopeListerIs502(t *testing.T) {
	h := &MetadataHandler{
		Store:    &plainStorer{memDatasources: seedDS()},
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &schemaAdapter{okAdapter: &okAdapter{}}, nil }),
		Enforcer: denyAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/schema?db=shop&schema=public", nil))

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
	}
}

// db 参数只接受具体库名：`?db=*` 会经 keyMatch 命中整源授权，
// 从而把通配符当库名送进 information_schema。必须 400。
func TestMetadata_Schema_WildcardDBIs400(t *testing.T) {
	h := &MetadataHandler{
		Store:    &grantStorer{memDatasources: seedDS(), scopes: []string{"*"}},
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &schemaAdapter{okAdapter: &okAdapter{}}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	for _, db := range []string{"*", "%", "sh*op"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/schema?db="+db, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("db=%q: status = %d, want 400, body=%s", db, w.Code, w.Body.String())
		}
	}
}

// 部分表授权下，如果**每一张表**都查不到（连不上 / 账号被回收），
// 必须报 502 而不是 200 + 空清单：空清单会被前端显示成「这个库没有表信息」，
// 把故障伪装成「没有数据」。
func TestMetadata_Schema_PartialAllFailIs502(t *testing.T) {
	store := &grantStorer{
		memDatasources: seedDS(),
		scopes:         []string{"shop:orders", "shop:users"},
	}
	h := &MetadataHandler{
		Store: store,
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			return &failingTableSchemaAdapter{schemaAdapter: &schemaAdapter{okAdapter: &okAdapter{}}}, nil
		}),
		Enforcer: partialAuthz{allowObj: "ds:1:shop:public:orders"},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/schema?db=shop&schema=public", nil))

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502（全表读取失败是故障，不能当成空库）, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "connection reset") {
		t.Errorf("响应应带上原始错误，body=%s", w.Body.String())
	}
}

// 部分表授权下，个别表取不到（被删 / 改名）但其余正常：正常返回，不算故障。
func TestMetadata_Schema_PartialSomeMissingIs200(t *testing.T) {
	store := &grantStorer{
		memDatasources: seedDS(),
		scopes:         []string{"shop:orders", "shop:gone_table"},
	}
	ad := &schemaAdapter{
		okAdapter: &okAdapter{},
		tables:    []adapter.TableColumns{{Table: "orders", Columns: []string{"id"}}},
	}
	h := &MetadataHandler{
		Store:    store,
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return ad, nil }),
		Enforcer: partialAuthz{allowObj: "ds:1:shop:public:orders"},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/schema?db=shop&schema=public", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "orders") {
		t.Errorf("应返回能取到的那张表，body=%s", body)
	}
	if strings.Contains(body, "gone_table") {
		t.Errorf("取不到的表不该出现在结果里，body=%s", body)
	}
}

// failingTableSchemaAdapter 让每张表的字段查询都失败，用于验证「全失败 = 故障」。
type failingTableSchemaAdapter struct {
	*schemaAdapter
}

func (f *failingTableSchemaAdapter) ListTableSchema(ctx context.Context, db, table string) ([]string, error) {
	return nil, errors.New("connection reset")
}

// 数据源不存在时 404，不应穿透成 500。
func TestMetadata_UnknownDatasourceIs404(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(id int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/999/databases", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404, body=%s", w.Code, w.Body.String())
	}
}

// stubDBLister 是 Redis 目标的替身：既能当 Queryer，也能给出固定的 db 探测结果。
type stubDBLister struct {
	info   *redisq.DBInfo
	err    error
	called int
}

func (s *stubDBLister) Query(context.Context, redisq.QueryRequest) (*redisq.QueryResponse, error) {
	return nil, errors.New("not used")
}

func (s *stubDBLister) FetchKey(context.Context, string) (*redisq.KeyValue, int64, int64, error) {
	return &redisq.KeyValue{Type: "none"}, -2, 0, nil
}

func (s *stubDBLister) ListDBs(context.Context) (*redisq.DBInfo, error) {
	s.called++
	return s.info, s.err
}

// redisMetadataHandler 装配 Redis 数据源（id=2）的元数据链路：
// Adapter 工厂一被调用就失败（Redis 列 db 不该走它）。
func redisMetadataHandler(lister *stubDBLister, enf querysvcEnforcer, factoryErr error) (*MetadataHandler, *[]int) {
	gotDBs := &[]int{}
	h := &MetadataHandler{
		Store:    seedDS(),
		Enforcer: enf,
		Factory: legacyFactory(func(id int64) (adapter.Adapter, error) {
			return nil, errors.New("adapter factory must not be called for redis")
		}),
	}
	if factoryErr == nil && lister != nil {
		h.RedisFactory = func(_ context.Context, _ int64, db int) (*RedisTarget, error) {
			*gotDBs = append(*gotDBs, db)
			return &RedisTarget{Query: lister, Database: db}, nil
		}
	} else if factoryErr != nil {
		h.RedisFactory = func(context.Context, int64, int) (*RedisTarget, error) {
			return nil, factoryErr
		}
	}
	return h, gotDBs
}

type dbListResp struct {
	Items       []string `json:"items"`
	NonEmpty    []string `json:"non_empty"`
	ScanMaxKeys int      `json:"scan_max_keys"`
}

func getRedisDatabases(t *testing.T, h *MetadataHandler) (int, dbListResp) {
	t.Helper()
	w := httptest.NewRecorder()
	newMetadataRouter(t, h).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/2/databases", nil))
	var resp dbListResp
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Items == nil {
		resp.Items = []string{}
	}
	if resp.NonEmpty == nil {
		resp.NonEmpty = []string{}
	}
	return w.Code, resp
}

// Redis 数据源列出的是 db 号：CONFIG 给出的 0..N-1 全列，非空的单独标出。
//
// 用 16 个 db 是为了验证数值排序："10" 必须排在 "2" 之后，字符串排序会反过来。
func TestMetadata_ListDatabases_RedisListsDbNumbers(t *testing.T) {
	h, gotDBs := redisMetadataHandler(&stubDBLister{info: &redisq.DBInfo{
		Count: 16, NonEmpty: []int{0, 3, 10}, ScanMaxKeys: 200,
	}}, allowAll{}, nil)

	code, resp := getRedisDatabases(t, h)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(resp.Items) != 16 || resp.Items[0] != "0" || resp.Items[15] != "15" {
		t.Fatalf("items = %v, want 0..15", resp.Items)
	}
	if strings.Join(resp.Items[2:11], ",") != "2,3,4,5,6,7,8,9,10" {
		t.Errorf("db 号必须按数值排序，实际 %v", resp.Items)
	}
	if strings.Join(resp.NonEmpty, ",") != "0,3,10" {
		t.Errorf("non_empty = %v, want [0 3 10]", resp.NonEmpty)
	}
	if resp.ScanMaxKeys != 200 {
		t.Errorf("scan_max_keys = %d, want 200（前端据此给「限 N 行」设上限）", resp.ScanMaxKeys)
	}
	// INFO / CONFIG 是实例级命令，用 db 0 的连接即可（也正好命中默认连接的缓存）
	if len(*gotDBs) != 1 || (*gotDBs)[0] != 0 {
		t.Errorf("工厂应以 db 0 被调用一次，实际 %v", *gotDBs)
	}
}

// Redis 的 db 候选**不按授权过滤**：只批了 db 0（或还没授权）的人也要能看到全部 db，
// 否则候选列表等于没有。真正的闸门在查询 / 导出 / 提交时。
//
// 用**真实 Casbin** 配一条库级策略 `ds:<id>:0:*`，验证它不会再把列表裁成只剩 0
// ——第一版就是这样裁的，用户只看得到 db 0。
func TestMetadata_ListDatabases_RedisNotFilteredByGrant(t *testing.T) {
	enforcer, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	if err := enforcer.SyncGrants([]authz.GrantPolicy{
		{UserID: 1, DatasourceID: 2, Scope: "0:*", Action: "read"},
	}); err != nil {
		t.Fatalf("sync grants: %v", err)
	}
	h, _ := redisMetadataHandler(&stubDBLister{info: &redisq.DBInfo{
		Count: 16, NonEmpty: []int{0, 3},
	}}, enforcer, nil)

	code, resp := getRedisDatabases(t, h)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(resp.Items) != 16 || resp.Items[15] != "15" {
		t.Fatalf("只批 db 0 时也应列出全部 db，实际 %v", resp.Items)
	}
	if strings.Join(resp.NonEmpty, ",") != "0,3" {
		t.Errorf("non_empty = %v, want [0 3]", resp.NonEmpty)
	}

	// 完全没授权（工单页申请人的常态）同样全量
	h.Enforcer = denyAll{}
	if _, resp = getRedisDatabases(t, h); len(resp.Items) != 16 {
		t.Errorf("无授权时也应列出全部 db，实际 %v", resp.Items)
	}
}

// CONFIG 被禁时 Count 来自 SELECT 探测（见 redisq.probeDBCount），列表仍是全量；
// 非空 db 超出 Count 的部分丢弃而不是补进候选（Count 才是「可用」的权威答案）。
func TestMetadata_ListDatabases_RedisConfigDeniedStillListsAll(t *testing.T) {
	h, _ := redisMetadataHandler(&stubDBLister{info: &redisq.DBInfo{
		ConfigDenied: true, Count: 40, NonEmpty: []int{2, 37, 99},
	}}, allowAll{}, nil)

	code, resp := getRedisDatabases(t, h)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(resp.Items) != 40 || resp.Items[39] != "39" {
		t.Fatalf("探测出 40 个 db 应全部列出，实际 %d 个：%v", len(resp.Items), resp.Items)
	}
	if strings.Join(resp.NonEmpty, ",") != "2,37" {
		t.Errorf("non_empty = %v, want [2 37]（99 越界应丢弃）", resp.NonEmpty)
	}
}

// 集群实例只有 db 0。
func TestMetadata_ListDatabases_RedisClusterOnlyDbZero(t *testing.T) {
	h, _ := redisMetadataHandler(&stubDBLister{info: &redisq.DBInfo{
		Cluster: true, Count: 1, NonEmpty: []int{0},
	}}, allowAll{}, nil)

	code, resp := getRedisDatabases(t, h)
	if code != http.StatusOK || strings.Join(resp.Items, ",") != "0" {
		t.Fatalf("status = %d, items = %v, want [0]", code, resp.Items)
	}
}

// 没装配 / 工厂失败 / 探测失败 / 工厂返回的 Queryer 不能列 db：
// 都是故障，必须报错而不是空列表（空列表要能确定表达「没有」）。
func TestMetadata_ListDatabases_RedisFailuresAreReported(t *testing.T) {
	cases := []struct {
		name       string
		lister     *stubDBLister
		factoryErr error
		want       int
	}{
		{"未装配", nil, nil, http.StatusServiceUnavailable},
		{"工厂失败", &stubDBLister{}, errors.New("dial tcp: connection refused"), http.StatusBadGateway},
		{"探测失败", &stubDBLister{err: errors.New("NOPERM INFO")}, nil, http.StatusBadGateway},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var h *MetadataHandler
			if c.name == "未装配" {
				h = &MetadataHandler{Store: seedDS(), Enforcer: allowAll{}}
			} else {
				h, _ = redisMetadataHandler(c.lister, allowAll{}, c.factoryErr)
			}
			code, resp := getRedisDatabases(t, h)
			if code != c.want {
				t.Fatalf("status = %d, want %d", code, c.want)
			}
			if len(resp.Items) != 0 {
				t.Errorf("出错时不该返回任何 db，实际 %v", resp.Items)
			}
		})
	}

	// 工厂返回的 Queryer 不是 QueryService（测试替身 / 装配错误）→ 503
	h := &MetadataHandler{
		Store: seedDS(), Enforcer: allowAll{},
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
		RedisFactory: func(context.Context, int64, int) (*RedisTarget, error) {
			return &RedisTarget{Query: &stubRedisQueryer{}}, nil
		},
	}
	if code, _ := getRedisDatabases(t, h); code != http.StatusServiceUnavailable {
		t.Errorf("Queryer 不能列 db 时 status = %d, want 503", code)
	}
}

// TestMetadataTool_ZeroGrantDoesNotLeakExistence 守住一条 MCP 特有的边界：
//
// datasource_id 是模型可以随便填的整数。如果「数据源不存在」与「存在但你无权」
// 返回不同文案，就等于给了个数据源 ID 枚举 Oracle —— 而 MCP 客户端会自动遍历参数。
// 两种情况的错误必须完全相同。
func TestMetadataTool_ZeroGrantDoesNotLeakExistence(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "shop", Type: model.TypeMySQL, Database: "shop"},
	}}
	// 该用户对 ds:1 没有任何 scope：grantStorer.scopes 为空切片
	m := &MetadataHandler{
		Store:    &grantStorer{memDatasources: ds},
		Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return nil, errors.New("should not connect") }),
		Enforcer: &recordingEnforcer{allowed: false},
	}

	_, _, _, _, errExist := m.databasesForTool(context.Background(), 7, 1)
	_, _, _, _, errMissing := m.databasesForTool(context.Background(), 7, 999)

	if errExist == nil {
		t.Fatal("零授权的数据源不应返回库列表（那会连目标库并枚举库名）")
	}
	if errMissing == nil {
		t.Fatal("不存在的数据源应当报错")
	}
	if errExist.Error() != errMissing.Error() {
		t.Errorf("两种情况的文案不同，构成存在性 Oracle：存在但无权 = %q；不存在 = %q",
			errExist.Error(), errMissing.Error())
	}
}
