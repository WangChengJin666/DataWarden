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
	"github.com/opensourceprj/datawarden/internal/model"
)

// validateStubStore 只实现 Get：校验 handler 只用得到它。
// 其余方法返回零值，谁依赖了别的就读到空——会被测试立刻发现。
type validateStubStore struct {
	ds  *model.Datasource
	err error
}

func (s validateStubStore) List(context.Context) ([]model.Datasource, error) { return nil, nil }
func (s validateStubStore) Get(context.Context, int64) (*model.Datasource, error) {
	return s.ds, s.err
}
func (s validateStubStore) GetForEdit(context.Context, int64) (*model.Datasource, error) {
	return s.ds, s.err
}
func (s validateStubStore) Create(context.Context, *model.Datasource) (int64, error) { return 0, nil }
func (s validateStubStore) Update(context.Context, *model.Datasource) error          { return nil }
func (s validateStubStore) Delete(context.Context, int64) error                      { return nil }

// validateProbeAdapter 是「连库校验永远通过」的替身。
type validateProbeAdapter struct{}

func (validateProbeAdapter) Ping(context.Context) error                           { return nil }
func (validateProbeAdapter) ListDatabases(context.Context) ([]string, error)      { return nil, nil }
func (validateProbeAdapter) ListTables(context.Context, string) ([]string, error) { return nil, nil }
func (validateProbeAdapter) Query(context.Context, string, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (validateProbeAdapter) QueryWithArgs(context.Context, string, []any, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (validateProbeAdapter) Close() error { return nil }
func (validateProbeAdapter) ProbeSyntax(context.Context, string, string) error {
	return nil
}

// allowEnforcer / denyEnforcer 是授权判定的两个极端。
//
// 必须分开构造：只写 allow 的用例时，把鉴权整段删掉也不会有任何用例变红，
// 那正好是本功能最危险的回归方向（越权探测）。
type allowEnforcer struct{}

func (allowEnforcer) Enforce(string, string, string) bool { return true }

type denyEnforcer struct{ callCount *int }

func (d denyEnforcer) Enforce(string, string, string) bool {
	if d.callCount != nil {
		*d.callCount++
	}
	return false
}

// countingFactory 记录 Factory 被调用的次数。
//
// 「没有授权时绝不能连库」这条判据只能靠计数断言：如果只是断言 probed=false，
// 把鉴权删掉、只让连库失败，结论看起来一样，测试却不会红。
type countingFactory struct {
	n   *int
	ad  adapter.Adapter
	err error
}

func (f countingFactory) make(int64) (adapter.Adapter, error) {
	*f.n++
	return f.ad, f.err
}

// doValidate 跑一次 handler，返回状态码与解析后的响应。
func doValidate(t *testing.T, h *SQLValidateHandler, body string) (int, sqlValidateResponse) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/sql/validate", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.Validate(c)

	var out sqlValidateResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("解析响应失败: %v，原文 %s", err, rec.Body.String())
		}
	}
	return rec.Code, out
}

// TestSQLValidate_OfflineIssueIsReported 是主路径：写错一条语句要报出来，
// 且 offset 能定位到出错处。
func TestSQLValidate_OfflineIssueIsReported(t *testing.T) {
	h := &SQLValidateHandler{Logf: func(string, ...any) {}}
	code, out := doValidate(t, h, `{"statements":["SELECT id, name, FROM app_user"],"mode":"query"}`)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", code)
	}
	if len(out.Issues) != 1 {
		t.Fatalf("应报 1 条问题，实际 %+v", out.Issues)
	}
	iss := out.Issues[0]
	if iss.Severity != "error" || !strings.Contains(iss.Message, "逗号后面缺少内容") {
		t.Errorf("问题内容不对：%+v", iss)
	}
	if iss.Offset <= 0 {
		t.Errorf("offset 应指向多余逗号，实际 %d", iss.Offset)
	}
	if out.Probed {
		t.Error("离线检查就失败时不应声称做过连库校验")
	}
}

// TestSQLValidate_DatasourceReadErrorIsNot404 钉住「读库失败 ≠ 数据源不存在」。
//
// 把 store 的读失败报成 404，用户会以为数据源被删了并去重建；
// 真相是平台连不上元数据库，重试就好。两者必须分开。
func TestSQLValidate_DatasourceReadErrorIsNot404(t *testing.T) {
	h := &SQLValidateHandler{
		Datasrc: validateStubStore{err: errors.New("connection refused")},
		Logf:    func(string, ...any) {},
	}
	code, _ := doValidate(t, h, `{"datasource_id":7,"statements":["SELECT 1"]}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("读库失败应回 500，实际 %d", code)
	}

	// 真的不存在才是 404
	h2 := &SQLValidateHandler{Datasrc: validateStubStore{ds: nil}, Logf: func(string, ...any) {}}
	code2, _ := doValidate(t, h2, `{"datasource_id":7,"statements":["SELECT 1"]}`)
	if code2 != http.StatusNotFound {
		t.Fatalf("数据源不存在应回 404，实际 %d", code2)
	}
}

// TestSQLValidate_ProbesWhenAdapterAvailable 钉住「能拿连接就做连库校验」。
//
// 这条与下面「工厂失败」的用例是一对：只写其中一条时，
// 把 Factory 整段删掉也不会有用例变红。
func TestSQLValidate_ProbesWhenAdapterAvailable(t *testing.T) {
	h := &SQLValidateHandler{
		Datasrc:  validateStubStore{ds: &model.Datasource{ID: 7, Type: model.TypePostgreSQL}},
		Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return validateProbeAdapter{}, nil }),
		Enforcer: allowEnforcer{},
		Logf:     func(string, ...any) {},
	}
	// 必须给 database：连库校验要以「对该库有 read 授权」为前提，
	// 没选库时按设计就不连库（见 TestSQLValidate_EmptyDatabaseNeverConnects）。
	// PostgreSQL 必须同时给 database 与 schema（迁移 0042）：缺 schema 拼不出
	// 五段鉴权对象，连库校验会降级成「未执行」。
	code, out := doValidate(t, h, `{"datasource_id":7,"database":"shop","schema":"public","statements":["UPDATE app_user SET name = 'x'"],"mode":"change"}`)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d", code)
	}
	if !out.Probed {
		t.Fatalf("应做过连库校验，实际 %+v", out)
	}
	if len(out.Issues) != 0 {
		t.Errorf("不应有问题：%+v", out.Issues)
	}
}

// TestSQLValidate_FactoryFailureIsNotError 钉住「连不上数据源 ≠ 语句错」。
func TestSQLValidate_FactoryFailureIsNotError(t *testing.T) {
	h := &SQLValidateHandler{
		Datasrc:  validateStubStore{ds: &model.Datasource{ID: 7, Type: model.TypeMySQL}},
		Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return nil, errors.New("dial tcp: timeout") }),
		Enforcer: allowEnforcer{},
		Logf:     func(string, ...any) {},
	}
	code, out := doValidate(t, h, `{"datasource_id":7,"statements":["UPDATE t SET a = 1"],"mode":"change"}`)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", code)
	}
	if out.Probed {
		t.Error("连接失败时 Probed 应为 false")
	}
	if !strings.Contains(out.ProbedReason, "数据库校验未执行") {
		t.Errorf("应说明未做连库校验，实际 %q", out.ProbedReason)
	}
	if len(out.Issues) != 0 {
		t.Errorf("连接失败不该报成语句错误：%+v", out.Issues)
	}
}

// TestSQLValidate_ModeMismatch 钉住两个 mode 各自的语义。
// 两侧都必须单独测：只测 query 侧时把 change 侧判反了也不会红。
func TestSQLValidate_ModeMismatch(t *testing.T) {
	h := &SQLValidateHandler{Logf: func(string, ...any) {}}

	code, out := doValidate(t, h, `{"statements":["DELETE FROM app_user"],"mode":"query"}`)
	if code != http.StatusOK || len(out.Issues) == 0 {
		t.Fatalf("查询页应拒绝写语句，实际 %d %+v", code, out)
	}
	if !strings.Contains(out.Issues[0].Message, "只读") {
		t.Errorf("提示要看得出是只读要求：%+v", out.Issues[0])
	}

	code, out = doValidate(t, h, `{"statements":["SELECT * FROM app_user"],"mode":"change"}`)
	if code != http.StatusOK || len(out.Issues) == 0 {
		t.Fatalf("工单页应拒绝查询语句，实际 %d %+v", code, out)
	}
	if !strings.Contains(out.Issues[0].Message, "变更") {
		t.Errorf("提示要看得出是变更要求：%+v", out.Issues[0])
	}
}

// TestSQLValidate_EmptyStatements 钉住「没有语句时回空列表而不是 null」。
//
// 前端拿到 null 会渲染成 undefined.length 崩掉，空数组才是安全的默认。
func TestSQLValidate_EmptyStatements(t *testing.T) {
	h := &SQLValidateHandler{Logf: func(string, ...any) {}}
	code, out := doValidate(t, h, `{"statements":["   ",""]}`)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d", code)
	}
	if out.Issues == nil {
		t.Error("issues 不能是 null，应为空数组")
	}
	if len(out.Issues) != 0 {
		t.Errorf("空白语句不应报错：%+v", out.Issues)
	}
}

// TestSQLValidate_NoGrantNeverConnects 是**越权探测的唯一防线**。
//
// 连库校验会让目标库解析语句，而数据库的错误原文能区分「表不存在」与
// 「语法错误」——没有鉴权时，任何登录用户只要枚举 datasource_id，
// 就能把任意库的表名、列名试探出来。这条用例断言两件事：
//  1. 没有 read 授权时不连库（Factory 一次都不能被调用）；
//  2. 结论降级成本地检查，而不是报错挡住用户打字。
//
// 用计数 Factory 而不是只断言 probed=false：只断言 probed 时，
// 把鉴权整段删掉、仅让连库失败，输出看起来一样，用例不会红。
func TestSQLValidate_NoGrantNeverConnects(t *testing.T) {
	calls := 0
	h := &SQLValidateHandler{
		Datasrc:  validateStubStore{ds: &model.Datasource{ID: 7, Type: model.TypeMySQL}},
		Factory:  legacyFactory(countingFactory{n: &calls, ad: validateProbeAdapter{}}.make),
		Enforcer: denyEnforcer{},
		Logf:     func(string, ...any) {},
	}
	code, out := doValidate(t, h, `{"datasource_id":7,"database":"payments","statements":["UPDATE orders SET a = 1"],"mode":"change"}`)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", code)
	}
	if calls != 0 {
		t.Fatalf("没有授权时绝不能连库，Factory 被调用了 %d 次", calls)
	}
	if out.Probed {
		t.Error("没有授权时 Probed 必须为 false")
	}
	if !strings.Contains(out.ProbedReason, "授权") {
		t.Errorf("应说明因缺授权未校验，实际 %q", out.ProbedReason)
	}
	if len(out.Issues) != 0 {
		t.Errorf("缺授权不是语句错误，不应报 error：%+v", out.Issues)
	}
}

// TestSQLValidate_NilEnforcerNeverConnects 钉住「没装配鉴权也不连库」。
//
// fail-closed：装配漏了 Enforcer 时，宁可不做连库校验，也不能默认放行。
func TestSQLValidate_NilEnforcerNeverConnects(t *testing.T) {
	calls := 0
	h := &SQLValidateHandler{
		Datasrc: validateStubStore{ds: &model.Datasource{ID: 7, Type: model.TypePostgreSQL}},
		Factory: legacyFactory(countingFactory{n: &calls, ad: validateProbeAdapter{}}.make),
		Logf:    func(string, ...any) {},
	}
	_, out := doValidate(t, h, `{"datasource_id":7,"database":"shop","statements":["UPDATE t SET a = 1"],"mode":"change"}`)
	if calls != 0 {
		t.Fatalf("未装配 Enforcer 时不能连库，Factory 被调用了 %d 次", calls)
	}
	if out.Probed {
		t.Error("未装配 Enforcer 时 Probed 必须为 false")
	}
}

// TestSQLValidate_EmptyDatabaseNeverConnects 钉住「没选库不连库」。
//
// MySQL 没有目标库时裸表名解析必然失败，报出来的错与语句对错无关；
// 那种错误会被展示成「数据库拒绝了这条语句」，把用户引到错误方向。
func TestSQLValidate_EmptyDatabaseNeverConnects(t *testing.T) {
	calls := 0
	h := &SQLValidateHandler{
		Datasrc:  validateStubStore{ds: &model.Datasource{ID: 7, Type: model.TypeMySQL}},
		Factory:  legacyFactory(countingFactory{n: &calls, ad: validateProbeAdapter{}}.make),
		Enforcer: allowEnforcer{},
		Logf:     func(string, ...any) {},
	}
	_, out := doValidate(t, h, `{"datasource_id":7,"statements":["UPDATE t SET a = 1"],"mode":"change"}`)
	if calls != 0 {
		t.Fatalf("没选库时不该连库，Factory 被调用了 %d 次", calls)
	}
	if out.Probed {
		t.Error("没选库时 Probed 必须为 false")
	}
}

// TestSQLValidate_RejectsTooManyStatements 钉住「一次请求能送多少条语句」的上限。
//
// 为什么必须有：连库校验是**每条语句一次建连 + 一次往返**，
// 连接由 Factory 之后由 adapter 自己新建。不设上限时，一个几百字节的
// 请求体就能让服务端去建上千条连接——这是最容易被利用的放大点。
// 前端一次最多送 20 条（工单页的 maxChangeBatch），100 条留有充分余量。
func TestSQLValidate_RejectsTooManyStatements(t *testing.T) {
	calls := 0
	h := &SQLValidateHandler{
		Datasrc:  validateStubStore{ds: &model.Datasource{ID: 7, Type: model.TypeMySQL}},
		Factory:  legacyFactory(countingFactory{n: &calls, ad: validateProbeAdapter{}}.make),
		Enforcer: allowEnforcer{},
		Logf:     func(string, ...any) {},
	}
	stmts := make([]string, 0, maxValidateStatements+1)
	for i := 0; i <= maxValidateStatements; i++ {
		stmts = append(stmts, "SELECT 1")
	}
	body, err := json.Marshal(map[string]any{
		"datasource_id": 7,
		"database":      "shop",
		"statements":    stmts,
		"mode":          "query",
	})
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}
	code, _ := doValidate(t, h, string(body))
	if code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400", code)
	}
	if calls != 0 {
		t.Fatalf("超过上限的请求不能连库，Factory 被调用了 %d 次", calls)
	}
}

// TestSQLValidate_RejectsOverlongStatement 钉住单条语句的长度上限。
func TestSQLValidate_RejectsOverlongStatement(t *testing.T) {
	calls := 0
	h := &SQLValidateHandler{
		Datasrc:  validateStubStore{ds: &model.Datasource{ID: 7, Type: model.TypeMySQL}},
		Factory:  legacyFactory(countingFactory{n: &calls, ad: validateProbeAdapter{}}.make),
		Enforcer: allowEnforcer{},
		Logf:     func(string, ...any) {},
	}
	long := "SELECT '" + strings.Repeat("x", maxValidateStatementLen) + "'"
	body, err := json.Marshal(map[string]any{
		"datasource_id": 7,
		"database":      "shop",
		"statements":    []string{long},
		"mode":          "query",
	})
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}
	if code, _ := doValidate(t, h, string(body)); code != http.StatusBadRequest {
		t.Fatalf("超长语句应返回 400，得到 %d", code)
	}
	if calls != 0 {
		t.Fatalf("超长语句不能连库，Factory 被调用了 %d 次", calls)
	}
}
