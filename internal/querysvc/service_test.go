package querysvc

import (
	"context"
	"errors"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
)

// stubAdapter 返回固定结果，用于隔离数据库依赖。
type stubAdapter struct {
	result *adapter.QueryResult
	err    error
	called bool
	gotSQL string
	gotLim int
}

func (s *stubAdapter) Ping(ctx context.Context) error { return nil }

// Close 是 adapter.Adapter 接口的一部分。替身也要实现，
// 否则接口不匹配——真实适配器会释放连接池，替身没有资源可释放。
func (s *stubAdapter) Close() error { return nil }
func (s *stubAdapter) ListDatabases(ctx context.Context) ([]string, error) {
	return []string{"shop"}, nil
}
func (s *stubAdapter) ListTables(ctx context.Context, db string) ([]string, error) {
	return []string{"orders"}, nil
}
func (s *stubAdapter) Query(ctx context.Context, sql string, limit int) (*adapter.QueryResult, error) {
	s.called = true
	s.gotSQL = sql
	s.gotLim = limit
	// 模拟真实 adapter 的行为：负责计算 RowCount
	if s.result != nil && s.err == nil {
		s.result.RowCount = len(s.result.Rows)
	}
	return s.result, s.err
}

// QueryWithArgs 只给元数据接口用，业务查询永远不会走到这里。
// 实现成同样的行为，保证替身完整实现 adapter.Adapter。
func (s *stubAdapter) QueryWithArgs(ctx context.Context, sql string, args []any, limit int) (*adapter.QueryResult, error) {
	return s.Query(ctx, sql, limit)
}

type recordingEnforcer struct {
	allowed bool
	lastObj string
}

func (r *recordingEnforcer) Enforce(subject, object, action string) bool {
	r.lastObj = object
	return r.allowed
}

// tableScopedEnforcer 按对象精确判定，用于多表场景测试。
type tableScopedEnforcer struct {
	allowed map[string]bool
	checked []string
}

func (t *tableScopedEnforcer) Enforce(subject, object, action string) bool {
	t.checked = append(t.checked, object)
	return t.allowed[object]
}

type recordingAuditor struct {
	events []AuditEvent
}

func (r *recordingAuditor) Record(ctx context.Context, e AuditEvent) error {
	r.events = append(r.events, e)
	return nil
}

func TestExecuteSQL_DeniedWhenNoGrant(t *testing.T) {
	enforcer := &recordingEnforcer{allowed: false}
	auditor := &recordingAuditor{}
	svc := &Service{Enforcer: enforcer, Auditor: auditor}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		Tables:       []string{"orders"},
		SQL:          "SELECT * FROM orders",
	}, &stubAdapter{result: &adapter.QueryResult{}})

	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}
	if len(auditor.events) != 1 || auditor.events[0].Action != "query.denied" {
		t.Errorf("denied query must be audited, got %+v", auditor.events)
	}
}

// 有库级授权时，任何表都可以查——不需要事先声明表清单。
//
// 这是「只选数据源和库、不选表」的产品需求的回归测试：
// 鉴权对象必须是 ds:<id>:<库>:*，且一次就够。
func TestExecuteSQL_LibraryGrantAllowsAnyTable(t *testing.T) {
	enforcer := &tableScopedEnforcer{allowed: map[string]bool{"ds:7:shop:*": true}}
	svc := &Service{Enforcer: enforcer, Auditor: &recordingAuditor{}}
	stub := &stubAdapter{result: &adapter.QueryResult{}}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		Tables:       nil, // 没选表
		SQL:          "SELECT * FROM orders JOIN users ON 1=1",
	}, stub)

	if err != nil {
		t.Fatalf("库级授权下应当允许查询任意表，实际错误: %v", err)
	}
	if !stub.called {
		t.Error("adapter should be called when database grant exists")
	}
	if len(enforcer.checked) != 1 || enforcer.checked[0] != "ds:7:shop:*" {
		t.Errorf("鉴权对象 = %v，期望只做一次库级判定 ds:7:shop:*", enforcer.checked)
	}
}

// 没有该库的授权必须拒绝，且不能因为「表清单为空」就把请求放过去。
func TestExecuteSQL_DeniedWhenNoDatabaseGrant(t *testing.T) {
	enforcer := &tableScopedEnforcer{allowed: map[string]bool{"ds:7:other:*": true}}
	svc := &Service{Enforcer: enforcer, Auditor: &recordingAuditor{}}
	stub := &stubAdapter{result: &adapter.QueryResult{}}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		SQL:          "SELECT * FROM orders",
	}, stub)

	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}
	if stub.called {
		t.Error("adapter must not be called when authorization fails")
	}
}

// 表清单不参与鉴权：只授了 orders 的用户查 users 也放行（口径是库）。
//
// 这条测试是把「曾经的逐表语义」明确钉死成「现在是库级」，
// 避免以后有人看到请求里有 tables 就想当然地按表判定。
func TestExecuteSQL_TablesDoNotAffectAuthz(t *testing.T) {
	enforcer := &tableScopedEnforcer{allowed: map[string]bool{"ds:7:shop:*": true}}
	svc := &Service{Enforcer: enforcer, Auditor: &recordingAuditor{}}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		Tables:       []string{"orders"},
		SQL:          "SELECT * FROM users",
	}, &stubAdapter{result: &adapter.QueryResult{}})

	if err != nil {
		t.Fatalf("鉴权只按库判定，表清单不应影响结果: %v", err)
	}
}

// 缺库是错误（fail-closed），因为空库名会拼出 ds:<id>::*，
// 与「鉴权对象」和「实际执行位置」脱节。
func TestExecuteSQL_EmptyDatabaseRejected(t *testing.T) {
	svc := &Service{Enforcer: &recordingEnforcer{allowed: true}, Auditor: &recordingAuditor{}}
	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "  ",
		SQL:          "SELECT * FROM orders",
	}, &stubAdapter{result: &adapter.QueryResult{}})

	if !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("expected ErrNoDatabase, got %v", err)
	}
}

func TestExecuteSQL_RejectsWriteStatement(t *testing.T) {
	svc := &Service{Enforcer: &recordingEnforcer{allowed: true}, Auditor: &recordingAuditor{}}
	stub := &stubAdapter{result: &adapter.QueryResult{}}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		Tables:       []string{"orders"},
		SQL:          "UPDATE orders SET a=1",
	}, stub)

	if !errors.Is(err, ErrNotReadOnly) {
		t.Fatalf("expected ErrNotReadOnly, got %v", err)
	}
	if stub.called {
		t.Error("adapter must not be called for write statement")
	}
}

// databaseAwareAdapter 实现 DatabaseQuerier，记录被调用时拿到的库名。
//
// 这是 No database selected 的回归测试用的替身：MySQL 的连接串只带
// 数据源默认库，用户在查询页选的库必须通过 QueryInDatabase 传下去，
// 否则裸表名查询永远报 1046。
type databaseAwareAdapter struct {
	stubAdapter
	gotDB       string
	dbQueryCall int
}

// 不内嵌 stubAdapter 的 Query：内嵌后 QueryInDatabase 里调 a.Query
// 会走回这个计数方法，测出来的「调用了普通 Query」是假象。
func (a *databaseAwareAdapter) QueryInDatabase(ctx context.Context, db, sql string, limit int) (*adapter.QueryResult, error) {
	a.dbQueryCall++
	a.gotDB = db
	return a.stubAdapter.Query(ctx, sql, limit)
}

// 若这条路被走到，说明 querysvc 没有选 QueryInDatabase。
func (a *databaseAwareAdapter) Query(ctx context.Context, sql string, limit int) (*adapter.QueryResult, error) {
	return nil, errors.New("plain Query must not be used for database-aware adapters")
}

// 请求里声明的库必须传导到适配器，而不是被连接串里的默认库顶掉。
func TestExecuteSQL_PassesDatabaseToAdapter(t *testing.T) {
	svc := &Service{Enforcer: &recordingEnforcer{allowed: true}, Auditor: &recordingAuditor{}}
	ad := &databaseAwareAdapter{stubAdapter: stubAdapter{result: &adapter.QueryResult{}}}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		Tables:       []string{"orders"},
		SQL:          "SELECT * FROM orders",
	}, ad)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ad.dbQueryCall != 1 {
		t.Fatalf("QueryInDatabase called %d times, want 1", ad.dbQueryCall)
	}
	if ad.gotDB != "shop" {
		t.Errorf("database passed to adapter = %q, want shop", ad.gotDB)
	}
}

// 不支持 QueryInDatabase 的适配器（PG / Mongo / 测试替身）走原路径，
// 不能被这次改动带崩。
func TestExecuteSQL_FallsBackToPlainQuery(t *testing.T) {
	svc := &Service{Enforcer: &recordingEnforcer{allowed: true}, Auditor: &recordingAuditor{}}
	stub := &stubAdapter{result: &adapter.QueryResult{}}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "public",
		Tables:       []string{"orders"},
		SQL:          "SELECT 1",
	}, stub)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !stub.called {
		t.Error("plain Query should be used when adapter has no QueryInDatabase")
	}
}

func TestExecuteSQL_SuccessPathKeepsOriginalsAndAudits(t *testing.T) {
	enforcer := &recordingEnforcer{allowed: true}
	auditor := &recordingAuditor{}
	svc := &Service{Enforcer: enforcer, Auditor: auditor, Rules: DefaultRules()}

	stub := &stubAdapter{result: &adapter.QueryResult{
		Columns: []string{"id", "phone"},
		Rows:    [][]interface{}{{int64(1), "13812345678"}},
	}}

	res, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		Tables:       []string{"orders"},
		SQL:          "SELECT id, phone FROM orders",
		RowLimit:     50,
	}, stub)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 变异哨兵：DefaultRules 恢复脱敏规则后，phone 会被改成 138****5678，这里会红。
	if got := res.Rows[0][1]; got != "13812345678" {
		t.Errorf("phone should be returned as-is (no masking), got %v", got)
	}
	if stub.gotLim != 50 {
		t.Errorf("adapter limit = %d, want 50", stub.gotLim)
	}
	if len(auditor.events) != 1 {
		t.Fatalf("expected 1 audit event, got %d", len(auditor.events))
	}
	if auditor.events[0].Action != "query.execute" {
		t.Errorf("audit action = %q", auditor.events[0].Action)
	}
	if enforcer.lastObj != "ds:7:shop:*" {
		t.Errorf("enforce object = %q", enforcer.lastObj)
	}
}

func TestExecuteSQL_DefaultRowLimitApplied(t *testing.T) {
	svc := &Service{Enforcer: &recordingEnforcer{allowed: true}, Auditor: &recordingAuditor{}}
	stub := &stubAdapter{result: &adapter.QueryResult{}}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		Tables:       []string{"orders"},
		SQL:          "SELECT 1",
	}, stub)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stub.gotLim != 500 {
		t.Errorf("default limit = %d, want 500", stub.gotLim)
	}
}

func TestExecuteSQL_AuditsOnFailure(t *testing.T) {
	auditor := &recordingAuditor{}
	svc := &Service{
		Enforcer: &recordingEnforcer{allowed: true},
		Auditor:  auditor,
		Rules:    DefaultRules(),
	}
	stub := &stubAdapter{err: errors.New("table not found")}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		Tables:       []string{"orders"},
		SQL:          "SELECT * FROM orders",
	}, stub)

	if err == nil {
		t.Fatal("expected error from adapter")
	}
	if len(auditor.events) != 1 {
		t.Fatalf("failure must also be audited, got %d events", len(auditor.events))
	}
	if auditor.events[0].Action != "query.failed" {
		t.Errorf("audit action = %q", auditor.events[0].Action)
	}
}

// 审计失败不能导致查询结果丢失，但必须可感知：Service 返回结果，同时把审计错误暴露。
func TestExecuteSQL_AuditErrorDoesNotBlockQuery(t *testing.T) {
	svc := &Service{
		Enforcer: &recordingEnforcer{allowed: true},
		Auditor:  failingAuditor{},
		Rules:    DefaultRules(),
	}
	stub := &stubAdapter{result: &adapter.QueryResult{
		Columns: []string{"id"},
		Rows:    [][]interface{}{{int64(1)}},
	}}

	res, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:      "u:1",
		DatasourceID: 7,
		Database:     "shop",
		Tables:       []string{"orders"},
		SQL:          "SELECT id FROM orders",
	}, stub)

	if err != nil {
		t.Fatalf("audit failure should not block query: %v", err)
	}
	if res.RowCount != 1 {
		t.Errorf("result should be returned, got %d rows", res.RowCount)
	}
}

type failingAuditor struct{}

func (failingAuditor) Record(ctx context.Context, e AuditEvent) error {
	return errors.New("audit db down")
}

// TestSQLAuthzObject_Shape 钉住两种形状：PG 五段、其它四段。
//
// 形状不是风格问题：casbin 的 keyMatch 取**策略侧**第一个 `*` 之前的部分作前缀，
// 整源授权 ds:<id>:*:* 的前缀是 "ds:<id>:"，五段与四段请求都能命中它；
// 而四段**策略**对五段请求不匹配（fail-closed）。所以形状一旦写错，
// 要么存量授权全失效，要么少拼一段让判定在错误语义下成功。
func TestSQLAuthzObject_Shape(t *testing.T) {
	if got := SQLAuthzObject(7, model.TypePostgreSQL, "shop", "public", "orders"); got != "ds:7:shop:public:orders" {
		t.Errorf("PG = %q, want ds:7:shop:public:orders", got)
	}
	if got := SQLAuthzObject(7, model.TypeMySQL, "shop", "public", "orders"); got != "ds:7:shop:orders" {
		t.Errorf("MySQL = %q, want ds:7:shop:orders（schema 不参与，PG 之外没有这一层）", got)
	}
	if got := SQLAuthzObject(7, model.TypeMongoDB, "shop", "", "users"); got != "ds:7:shop:users" {
		t.Errorf("Mongo = %q, want ds:7:shop:users", got)
	}
}

// TestExecuteSQL_PGMissingSchemaIsRejected 守住「PG 缺 schema 一律拒」。
//
// 少拼一段不会让判定失败，只会让它**在错误的语义下成功**（例如落到别的
// schema 上执行），比拒绝危险得多。所以必须在鉴权之前就拒，并且**不能**
// 已经问过 Enforcer——那会把一次错误的判定留在审计里。
func TestExecuteSQL_PGMissingSchemaIsRejected(t *testing.T) {
	enforcer := &recordingEnforcer{allowed: true}
	svc := &Service{Enforcer: enforcer, Auditor: &recordingAuditor{}}
	stub := &stubAdapter{result: &adapter.QueryResult{}}

	_, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:        "u:1",
		DatasourceID:   7,
		DatasourceType: model.TypePostgreSQL,
		Database:       "shop",
		Schema:         "  ", // 纯空格按缺处理
		SQL:            "SELECT 1",
	}, stub)

	if !errors.Is(err, ErrNoSchema) {
		t.Fatalf("err = %v, want ErrNoSchema", err)
	}
	if enforcer.lastObj != "" {
		t.Errorf("缺 schema 时不该问 Enforcer（实际对象 %q）", enforcer.lastObj)
	}
	if stub.called {
		t.Error("缺 schema 时不该执行语句")
	}
}

// TestExecuteSQL_NonPGDoesNotRequireSchema：只有 PG 有 schema 这一层，
// MySQL / Mongo 不传 schema 必须照常放行（否则会把非 PG 的路全堵死）。
func TestExecuteSQL_NonPGDoesNotRequireSchema(t *testing.T) {
	enforcer := &recordingEnforcer{allowed: true}
	svc := &Service{Enforcer: enforcer, Auditor: &recordingAuditor{}}
	stub := &stubAdapter{result: &adapter.QueryResult{}}

	if _, err := svc.ExecuteSQL(context.Background(), SQLRequest{
		Subject:        "u:1",
		DatasourceID:   7,
		DatasourceType: model.TypeMySQL,
		Database:       "shop",
		SQL:            "SELECT 1",
	}, stub); err != nil {
		t.Fatalf("MySQL 不该要求 schema: %v", err)
	}
	if enforcer.lastObj != "ds:7:shop:*" {
		t.Errorf("鉴权对象 = %q, want ds:7:shop:*", enforcer.lastObj)
	}
}
