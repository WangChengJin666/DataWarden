package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
)

// loginRemoteSeq 给每一次登录请求一个**不同的直连方 IP**。
//
// 密码登录挂了 per-IP 限流（见 dingtalk_config_limiter.go）：同一个引擎在测试里
// 会被反复登录十几次，共用 httptest 默认的 192.0.2.1 的话，第 N+1 次会拿到 429，
// 测试报出来的是「login failed: 429」而不是它真正想验证的东西——排查时还会误以为
// 是限流器写错了。限流本身由 TestRouter_PasswordLoginIsRateLimited 单独守，
// 那条用例刻意让所有请求来自同一个 IP。
var loginRemoteSeq atomic.Int64

// newLoginRequest 造一条登录请求，直连方 IP 每次都不同。
func newLoginRequest(t *testing.T, body io.Reader) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/login", body)
	n := loginRemoteSeq.Add(1)
	req.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:1234", byte(n>>16), byte(n>>8), byte(n))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestLogin_RejectsBadCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouter(t, map[string]string{"alice": "correct"})

	body := bytes.NewBufferString(`{"username":"alice","password":"wrong"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
	// 用户名存在但密码不对，提示必须是「密码错误」，
	// 不能是「用户不存在」——否则用户会以为自己账号被删了。
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["error"] != "密码错误" {
		t.Errorf("error = %q, want 密码错误", resp["error"])
	}
}

func TestLogin_RejectsUnknownUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouter(t, map[string]string{"alice": "correct"})

	body := bytes.NewBufferString(`{"username":"nobody","password":"whatever"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
	// 用户名不存在与密码错误的提示必须不同（产品决定允许区分）
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["error"] != "用户不存在" {
		t.Errorf("error = %q, want 用户不存在", resp["error"])
	}
}

func TestLogin_ReturnsToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouter(t, map[string]string{"alice": "correct"})

	body := bytes.NewBufferString(`{"username":"alice","password":"correct"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["token"] == "" {
		t.Error("token should not be empty")
	}
	if resp["role"] != "developer" {
		t.Errorf("role = %q, want developer", resp["role"])
	}
}

func TestLogin_RejectsMissingFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouter(t, map[string]string{"alice": "correct"})

	body := bytes.NewBufferString(`{"username":"alice"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// failingLookup 返回预设错误，用于覆盖「账号停用」与「数据库故障」两条分支。
type failingLookup struct {
	err error
}

func (f *failingLookup) FindByUsername(ctx context.Context, _ string) (int64, string, string, error) {
	return 0, "", "", f.err
}

// 停用账号与「用户不存在」必须是不同提示：否则用户拿着正确密码
// 一直重试，永远不知道是账号被停用了。
func TestLogin_RejectsInactiveAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer: issuer,
		AuthHandler: &AuthHandler{
			Users:  &failingLookup{err: model.ErrLoginAccountInactive},
			Issuer: issuer,
		},
		Datasource: &DatasourceHandler{Store: &memDatasources{}},
		Query:      &QueryHandler{},
	})

	body := bytes.NewBufferString(`{"username":"alice","password":"correct"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !strings.Contains(resp["error"], "停用") {
		t.Errorf("error = %q, want it to mention 停用", resp["error"])
	}
}

// 数据库故障不能被伪装成「凭据错误」：那样用户会一直重试，
// 运维也看不到真实原因。
func TestLogin_StoreFailureIs500(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer: issuer,
		AuthHandler: &AuthHandler{
			Users:  &failingLookup{err: errors.New("connection refused")},
			Issuer: issuer,
		},
		Datasource: &DatasourceHandler{Store: &memDatasources{}},
		Query:      &QueryHandler{},
	})

	body := bytes.NewBufferString(`{"username":"alice","password":"correct"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
}

func TestProtectedRoute_RequiresToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouter(t, map[string]string{"alice": "correct"})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestProtectedRoute_RejectsGarbageToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouter(t, map[string]string{"alice": "correct"})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources", nil)
	req.Header.Set("Authorization", "Bearer not-a-real-token")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

// 有效 token 能通过鉴权中间件。用 dba 身份访问数据源列表：
// 列表接口已对开发者关闭，用 developer 测会被 403 挡住，测不到这里想验证的中间件。
func TestProtectedRoute_AcceptsValidToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouterWithRole(t, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
}

func TestCreateDatasource_RequiresDBA(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouterWithRole(t, "developer")

	tok := loginAndGetToken(t, r, "alice", "correct")
	// body 必须是完整合法的：如果故意留空 database，这个用例会因为
	// 参数校验先于权限校验而失败（或反过来，在顺序调整后仍然"通过"），
	// 那样它测的就不是"非 DBA 被拒"而是"恰好先被别的检查拦了"。
	body := bytes.NewBufferString(`{
		"name":"shop","type":"postgresql","host":"h","port":5432,
		"database":"shop","username":"readonly","password":"pw"
	}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/datasources", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for non-dba, body=%s", w.Code, w.Body.String())
	}
	// 断言错误体含权限文案：仅断言 403 无法区分
	// 「权限拒绝」与「参数校验拒绝返回了 4xx」这两种情况。
	if !strings.Contains(strings.ToLower(w.Body.String()), "dba") {
		t.Errorf("403 应当来自权限检查而非参数校验，body=%s", w.Body.String())
	}
}

func TestCreateDatasource_DBAPasses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouterWithRole(t, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	// database 必填：PostgreSQL 的库名是连接串的 dbname，
	// 留空会连到与用户名同名的库并失败（见 validateDatasource）。
	body := bytes.NewBufferString(`{
		"name":"shop","type":"postgresql","host":"h","port":5432,
		"database":"shop","username":"readonly","password":"pw"
	}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/datasources", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201, body=%s", w.Code, w.Body.String())
	}
}

// validateDatasource 的必填规则必须与 README「各类型对连接字段的要求」一致。
// 只在前端拦是不够的：绕开前端直接调 API 能存进一条必然连不上的数据源，
// 而错误要到用户点查询时才暴露，且是驱动层的含糊报错。
func TestCreateDatasource_DatabaseRequiredByType(t *testing.T) {
	cases := []struct {
		name     string
		typ      string
		database string
		wantCode int
		why      string
	}{
		{
			name: "PostgreSQL 缺库名", typ: "postgresql", database: "",
			wantCode: http.StatusBadRequest,
			why:      "库名是 DSN 的 dbname，留空会连到与用户名同名的库",
		},
		{
			name: "MongoDB 缺默认库", typ: "mongodb", database: "",
			wantCode: http.StatusBadRequest,
			why:      "不知道要查哪个库",
		},
		{
			name: "MySQL 允许空库名", typ: "mysql", database: "",
			wantCode: http.StatusCreated,
			why:      "MySQL 可以「连接但不选库」，查询时写 db.table",
		},
		{
			name: "Redis 允许空库号", typ: "redis", database: "",
			wantCode: http.StatusCreated,
			why:      "Redis 的 db 号留空等于 db 0",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			r := newTestRouterWithRole(t, "dba")
			tok := loginAndGetToken(t, r, "alice", "correct")

			port := map[string]int{"postgresql": 5432, "mongodb": 27017, "mysql": 3306, "redis": 6379}[c.typ]
			body := bytes.NewBufferString(fmt.Sprintf(`{
				"name":"ds-%s","type":%q,"host":"h","port":%d,
				"database":%q,"username":"ro","password":"pw"
			}`, c.typ, c.typ, port, c.database))
			req := httptest.NewRequest(http.MethodPost, "/api/v1/datasources", body)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != c.wantCode {
				t.Fatalf("status = %d, want %d (%s), body=%s",
					w.Code, c.wantCode, c.why, w.Body.String())
			}
		})
	}
}

func loginAndGetToken(t *testing.T, r http.Handler, user, pass string) string {
	t.Helper()
	body := bytes.NewBufferString(`{"username":"` + user + `","password":"` + pass + `"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", w.Code, w.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	return resp["token"]
}

// 开发者不能读数据源列表：返回体里带着主机、端口、库名、连接账号。
func TestListDatasources_RejectsDeveloper(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouterWithRole(t, "developer")

	tok := loginAndGetToken(t, r, "alice", "correct")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for developer, body=%s", w.Code, w.Body.String())
	}
}

// 开发者也不能读单个数据源：Get 会给 DBA 回显密码掩码。
func TestGetDatasource_RejectsDeveloper(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newTestRouterWithRole(t, "developer")

	tok := loginAndGetToken(t, r, "alice", "correct")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources/1", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for developer, body=%s", w.Code, w.Body.String())
	}
}

// 详情接口**对 DBA 也不回显密码**：库里已经是密文，回显明文等于每次打开
// 编辑弹窗都把它经浏览器与网络再传一趟。编辑时密码框留空即「不修改」。
//
// 变异哨兵：给 handler 的 Get 重新加回 ds.WithPlainPassword() 之类的回显，
// 或给 model.Datasource 加回可序列化的密码字段 → 本条红。
func TestGetDatasource_DBA_NeverEchoesPassword(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{items: []model.Datasource{{
		ID: 1, Name: "shop", Type: model.TypePostgreSQL,
		Host: "h", Port: 5432, Database: "db",
		Username: "readonly", Password: "s3cr3t-prod-pw", HasPassword: true,
	}}}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources/1", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "s3cr3t-prod-pw") {
		t.Fatalf("详情接口泄漏了明文密码：%s", body)
	}
	// 必须在**线上形态**（JSON）上断言「字段不出现」：
	// 结构体里留一个 nil 指针字段，序列化后 key 依然可能存在。
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := got["password"]; ok {
		t.Fatalf("响应里出现了 password 字段：%s", body)
	}
	if got["has_password"] != true {
		t.Fatalf("has_password 必须仍为 true，前端靠它提示「已配置」：%s", body)
	}
}

// 列表接口绝不能回显密码：一次响应会把全部数据源的凭据带到前端。
func TestListDatasources_DBA_NeverEchoesPassword(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{items: []model.Datasource{{
		ID: 1, Name: "shop", Type: model.TypePostgreSQL,
		Host: "h", Port: 5432, Database: "db",
		Username: "readonly", Password: "s3cr3t-prod-pw", HasPassword: true,
	}}}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "s3cr3t-prod-pw") {
		t.Fatalf("list must not leak password: %s", body)
	}
	if strings.Contains(body, `"password"`) {
		t.Fatalf("list must not carry a password key: %s", body)
	}
	if !strings.Contains(body, `"has_password":true`) {
		t.Fatalf("list should still report has_password: %s", body)
	}
}

// 编辑时不改密码（提交空串），原密码必须保留。
func TestUpdateDatasource_EmptyPasswordKeepsExisting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{items: []model.Datasource{{
		ID: 1, Name: "shop", Type: model.TypePostgreSQL,
		Host: "h", Port: 5432, Database: "db",
		Username: "readonly", Password: "s3cr3t-prod-pw", HasPassword: true,
	}}}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	body := bytes.NewBufferString(`{
		"name":"shop","type":"postgresql","host":"h","port":5432,
		"database":"db","username":"readonly","password":""
	}`)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/datasources/1", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	// 空密码交给 store 表示「不修改」，原有明文必须还在
	if got := ds.items[0].Password; got != "s3cr3t-prod-pw" {
		t.Fatalf("password = %q, empty submit must not clear it", got)
	}
}

// 编辑时改了密码，新密码必须写进去。
func TestUpdateDatasource_NewPasswordIsSaved(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{items: []model.Datasource{{
		ID: 1, Name: "shop", Type: model.TypePostgreSQL,
		Host: "h", Port: 5432, Database: "db",
		Username: "readonly", Password: "s3cr3t-prod-pw", HasPassword: true,
	}}}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	body := bytes.NewBufferString(`{
		"name":"shop","type":"postgresql","host":"h","port":5432,
		"database":"db","username":"readonly","password":"brand-new-pw"
	}`)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/datasources/1", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if got := ds.items[0].Password; got != "brand-new-pw" {
		t.Fatalf("password = %q, want new value saved", got)
	}
}
