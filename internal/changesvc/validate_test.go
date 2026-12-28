package changesvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
)

// probeAdapter 是「只关心连库校验」的替身：其他能力一律返回零值。
//
// 单独造一个而不是复用 adapter 包里的 baseAdapter（那是包内私有的）：
// ValidateStatements 只碰 ProbeSyntax，让替身只实现这一处，
// 其他方法谁调了都会拿到无意义的值——被别处偷偷依赖时就会暴露出来。
type probeAdapter struct{}

func (probeAdapter) Ping(context.Context) error                           { return nil }
func (probeAdapter) ListDatabases(context.Context) ([]string, error)      { return nil, nil }
func (probeAdapter) ListTables(context.Context, string) ([]string, error) { return nil, nil }
func (probeAdapter) Query(context.Context, string, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (probeAdapter) QueryWithArgs(context.Context, string, []any, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (probeAdapter) Close() error { return nil }

// probeStub 记录收到的语句，并按预设的错误序列返回。
type probeStub struct {
	probeAdapter
	// failAt 是第几条语句失败（0 起）；-1 表示全通过。
	failAt int
	err    error
	got    []string
}

func (p *probeStub) ProbeSyntax(_ context.Context, _, sqlText string) error {
	if p.failAt >= 0 && len(p.got) == p.failAt {
		p.got = append(p.got, sqlText)
		return p.err
	}
	p.got = append(p.got, sqlText)
	return nil
}

// TestValidateStatements_OfflineErrorSkipsProbe 钉住「离线检查有错就不连库」。
//
// 这条不是性能优化，而是提示质量：`SELECT id, name, FROM t` 交给 PG 解析，
// 用户看到的是 "syntax error at or near \"FROM\""，中文提示反倒被盖住了。
func TestValidateStatements_OfflineErrorSkipsProbe(t *testing.T) {
	st := &probeStub{failAt: -1}
	res := ValidateStatements(context.Background(), st, "shop", ValidateOptions{
		Statements: []string{"SELECT id, name, FROM app_user"},
		Kind:       model.TypePostgreSQL,
		Dialect:    DialectGeneric,
		Mode:       ValidateQuery,
	})
	if !res.HasError() {
		t.Fatalf("应报离线错误：%+v", res)
	}
	if res.Probed {
		t.Error("离线检查有错时不应连库校验")
	}
	if len(st.got) != 0 {
		t.Errorf("不应把语句送去连库校验，实际送了 %v", st.got)
	}
	if !strings.Contains(res.Issues[0].Message, "逗号后面缺少内容") {
		t.Errorf("提示不该被数据库原文覆盖，实际 %q", res.Issues[0].Message)
	}
}

// TestValidateStatements_ConnectionFailureIsNotSyntaxError 钉住「连不上 ≠ 语句错」。
//
// 这是本次改动最容易写错的分支：把 ErrTargetDatabase 报成 error，
// 用户会去反复修改一条本来正确的语句。
// 用「错的对象」做替身（adapter 不支持）与「错误原因」都要分开测。
func TestValidateStatements_ConnectionFailureIsNotSyntaxError(t *testing.T) {
	// ① 连不上目标库：不能报 error，要走 ProbedReason
	st := &probeStub{failAt: 0, err: fmt.Errorf("%w: dial tcp timeout", adapter.ErrTargetDatabase)}
	res := ValidateStatements(context.Background(), st, "shop", ValidateOptions{
		Statements: []string{"UPDATE app_user SET name = 'x'"},
		Kind:       model.TypeMySQL,
		Dialect:    DialectMySQL,
		Mode:       ValidateChange,
	})
	if res.HasError() {
		t.Fatalf("连不上目标库不应报成语句错误：%+v", res.Issues)
	}
	if res.Probed {
		t.Error("连不上时 Probed 应为 false")
	}
	if !strings.Contains(res.ProbedReason, "无法连接目标库") {
		t.Errorf("ProbedReason 应说明连接失败，实际 %q", res.ProbedReason)
	}

	// ② 数据源类型不支持：同样不能报 error
	res2 := ValidateStatements(context.Background(), &probeStub{failAt: -1}, "0", ValidateOptions{
		Statements: []string{"SET k v"},
		Kind:       model.TypeRedis,
		Mode:       ValidateChange,
	})
	if res2.HasError() {
		t.Fatalf("Redis 不支持连库校验，不应报 error：%+v", res2.Issues)
	}
	if res2.ProbedReason == "" {
		t.Error("应说明为什么没做连库校验")
	}
}

// TestValidateStatements_DatabaseRejectionIsError 钉住「数据库拒绝 → error 且带原文」。
//
// 用户要看到表名写错这类具体信息，所以 Detail 必须是数据库原文，
// 而 Message 是概括——两个分开，前端才能既给标题又给详情。
func TestValidateStatements_DatabaseRejectionIsError(t *testing.T) {
	st := &probeStub{failAt: 1, err: errors.New(`ERROR: relation "app_usr" does not exist (SQLSTATE 42P01)`)}
	res := ValidateStatements(context.Background(), st, "", ValidateOptions{
		Statements: []string{"UPDATE app_user SET name = 'x'", "UPDATE app_usr SET name = 'y'"},
		Kind:       model.TypePostgreSQL,
		Dialect:    DialectGeneric,
		Mode:       ValidateChange,
	})
	if !res.Probed {
		t.Fatal("应标记为做过连库校验")
	}
	if !res.HasError() {
		t.Fatalf("数据库拒绝应报 error：%+v", res.Issues)
	}
	iss := res.Issues[0]
	if iss.Index != 1 {
		t.Errorf("问题应指向第 2 条语句（index=1），实际 %d", iss.Index)
	}
	if !strings.Contains(iss.Detail, "app_usr") {
		t.Errorf("Detail 应保留数据库原文，实际 %q", iss.Detail)
	}
}

// TestValidateStatements_Mode 钉住「查询页只放只读、工单页只放写」。
//
// 这两条判据各有独立用例：只测其中一侧时，另一侧的判反了也不会有任何用例变红。
func TestValidateStatements_Mode(t *testing.T) {
	// 查询页收到写语句
	res := ValidateStatements(context.Background(), nil, "shop", ValidateOptions{
		Statements: []string{"DELETE FROM app_user WHERE id = 1"},
		Kind:       model.TypeMySQL,
		Dialect:    DialectMySQL,
		Mode:       ValidateQuery,
	})
	if !res.HasError() || !strings.Contains(res.Issues[0].Message, "只读") {
		t.Fatalf("查询页应拒绝写语句：%+v", res.Issues)
	}

	// 工单页收到查询语句
	res = ValidateStatements(context.Background(), nil, "shop", ValidateOptions{
		Statements: []string{"SELECT * FROM app_user"},
		Kind:       model.TypeMySQL,
		Dialect:    DialectMySQL,
		Mode:       ValidateChange,
	})
	if !res.HasError() || !strings.Contains(res.Issues[0].Message, "变更") {
		t.Fatalf("工单页应拒绝查询语句：%+v", res.Issues)
	}

	// 正常方向：查询页收 SELECT、工单页收 UPDATE，都不报
	if res := ValidateStatements(context.Background(), nil, "shop", ValidateOptions{
		Statements: []string{"SELECT 1"},
		Kind:       model.TypeMySQL,
		Dialect:    DialectMySQL,
		Mode:       ValidateQuery,
	}); res.HasError() {
		t.Fatalf("查询页不应拒绝 SELECT：%+v", res.Issues)
	}
	if res := ValidateStatements(context.Background(), nil, "shop", ValidateOptions{
		Statements: []string{"UPDATE t SET a = 1 WHERE id = 2"},
		Kind:       model.TypeMySQL,
		Dialect:    DialectMySQL,
		Mode:       ValidateChange,
	}); res.HasError() {
		t.Fatalf("工单页不应拒绝 UPDATE：%+v", res.Issues)
	}
}

// TestValidateStatements_NilAdapterSkipsProbe 钉住「拿不到连接就只做离线检查」。
//
// 前端在查询页初次输入时还没有选库，这时传 nil 是常态；
// 不能因为 ad 为 nil 就 panic，也不能把它报成错误。
func TestValidateStatements_NilAdapterSkipsProbe(t *testing.T) {
	res := ValidateStatements(context.Background(), nil, "", ValidateOptions{
		Statements: []string{"SELECT * FROM app_user"},
		Kind:       model.TypePostgreSQL,
		Dialect:    DialectGeneric,
		Mode:       ValidateQuery,
	})
	if res.HasError() {
		t.Fatalf("不应报错：%+v", res.Issues)
	}
	if res.Probed {
		t.Error("ad 为 nil 时不应声称做过连库校验")
	}
}

// schemaProbeStub 实现 SchemaSyntaxProber：记录收到的 schema，证明
// ValidateStatements 在给了 opts.Schema 时确实走了带 schema 的那条路。
//
// 变异哨兵：把 validate.go 里的 `adapter.ProbeScriptInSchema` 改回
// `adapter.ProbeScript`（或把 `ssp != nil && schema != ""` 判掉）→ 这条用例会红。
type schemaProbeStub struct {
	probeAdapter
	gotSchemas []string
	gotStmts   []string
}

func (s *schemaProbeStub) ProbeSyntax(_ context.Context, _, sqlText string) error {
	s.gotStmts = append(s.gotStmts, sqlText)
	return nil
}

func (s *schemaProbeStub) ProbeSyntaxInSchema(_ context.Context, schema, sqlText string) error {
	s.gotSchemas = append(s.gotSchemas, schema)
	s.gotStmts = append(s.gotStmts, sqlText)
	return nil
}

// TestValidateStatements_UsesSchemaProber 守住「PG 校验要落在目标 schema 上」。
//
// 不带 schema 的话，PREPARE 在连接的默认 search_path（通常只有 public）上
// 解析裸表名：用户在非 public schema 上写的合法语句会被判成「数据库拒绝了
// 这条语句」，直接挡住提交 / 执行。
func TestValidateStatements_UsesSchemaProber(t *testing.T) {
	st := &schemaProbeStub{}
	res := ValidateStatements(context.Background(), st, "shop", ValidateOptions{
		Statements: []string{"SELECT id FROM orders"},
		Kind:       model.TypePostgreSQL,
		Dialect:    DialectGeneric,
		Mode:       ValidateQuery,
		Schema:     "audit",
	})
	if res.HasError() {
		t.Fatalf("不应报错：%+v", res)
	}
	if len(st.gotSchemas) != 1 || st.gotSchemas[0] != "audit" {
		t.Fatalf("应当按目标 schema 探测，实际 schema = %v", st.gotSchemas)
	}
	if len(st.gotStmts) != 1 || st.gotStmts[0] != "SELECT id FROM orders" {
		t.Errorf("语句应原样送检：%v", st.gotStmts)
	}

	// 没给 schema 时回落普通探测（保持既有行为）
	st2 := &schemaProbeStub{}
	ValidateStatements(context.Background(), st2, "shop", ValidateOptions{
		Statements: []string{"SELECT id FROM orders"},
		Kind:       model.TypePostgreSQL,
		Dialect:    DialectGeneric,
		Mode:       ValidateQuery,
	})
	if len(st2.gotSchemas) != 0 || len(st2.gotStmts) != 1 {
		t.Errorf("无 schema 时应走普通探测：schemas=%v stmts=%v", st2.gotSchemas, st2.gotStmts)
	}
}

// batchSchemaStub 同时实现 SchemaBatchProber 与 SchemaSyntaxProber：
// 断言给了 schema 时**优先走批量**。
//
// 逐条走单条路径的话，每条语句都要 ensureSchemaUsable + set_config + RESET
// 各一次往返，100 条 = 600 次；probeScriptBudget 只有 6s，RTT 稍高就耗尽 →
// 整批降级为「没验成」且没有 error，前端显示「基础检查通过」放行提交
// ——连库校验静默消失（fail-open）。
type batchSchemaStub struct {
	probeAdapter
	batchCalls  int
	singleCalls int
}

func (b *batchSchemaStub) ProbeSyntax(_ context.Context, _, _ string) error {
	b.singleCalls++
	return nil
}

func (b *batchSchemaStub) ProbeSyntaxInSchema(_ context.Context, _, _ string) error {
	b.singleCalls++
	return nil
}

func (b *batchSchemaStub) ProbeScriptInSchema(_ context.Context, _ string, stmts []string) (int, error) {
	b.batchCalls++
	return -1, nil
}

func TestValidateStatements_PrefersBatchProber(t *testing.T) {
	st := &batchSchemaStub{}
	stmts := []string{"SELECT 1", "SELECT 2", "SELECT 3"}
	res := ValidateStatements(context.Background(), st, "shop", ValidateOptions{
		Statements: stmts,
		Kind:       model.TypePostgreSQL,
		Dialect:    DialectGeneric,
		Mode:       ValidateQuery,
		Schema:     "audit",
	})
	if res.HasError() {
		t.Fatalf("不应报错：%+v", res)
	}
	if st.batchCalls != 1 {
		t.Errorf("应当走一次批量探测，batchCalls = %d", st.batchCalls)
	}
	if st.singleCalls != 0 {
		t.Errorf("给了 schema 时不该逐条走单条路径，singleCalls = %d", st.singleCalls)
	}

	// 没给 schema 时回落单条路径（保持既有行为）
	st2 := &batchSchemaStub{}
	ValidateStatements(context.Background(), st2, "shop", ValidateOptions{
		Statements: stmts,
		Kind:       model.TypePostgreSQL,
		Dialect:    DialectGeneric,
		Mode:       ValidateQuery,
	})
	if st2.batchCalls != 0 || st2.singleCalls != len(stmts) {
		t.Errorf("无 schema 时应逐条探测：batch=%d single=%d", st2.batchCalls, st2.singleCalls)
	}
}
