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
			// 迁移 0042 之后 PG 的库名降级为**引导库**：留空时 adapter 用
			// postgres，只用于测试连接与探库（pg_database 是共享目录，连上
			// 任意一个库就能列出实例上全部库）。查询用哪个库由请求携带，
			// 所以这里不再必填——原来的必填逼着 DBA 为每个库建一条数据源。
			name: "PostgreSQL 允许空库名（引导库）", typ: "postgresql", database: "",
			wantCode: http.StatusCreated,
			why:      "PG 的库名是引导库，可空；查询用哪个 database 由请求携带",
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
// 换错主密钥后，详情接口必须**照常打开**并标记 password_undecryptable：
// DBA 要靠这个弹窗重填密码。若这里 500 或 404，文档承诺的恢复路径就不存在了。
//
// 变异哨兵：把 handler 的 Get 改回严格的 h.Store.Get → 本条红。
func TestGetDatasource_UndecryptableStillOpensForReentry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{
		items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			Host: "h", Port: 5432, Database: "db",
			Username: "readonly", Password: "s3cr3t-prod-pw", HasPassword: true,
		}},
		undecryptable: map[int64]bool{1: true},
	}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources/1", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（解不开也必须能打开编辑弹窗）, body=%s", w.Code, w.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["password_undecryptable"] != true {
		t.Fatalf("必须标记 password_undecryptable：%s", w.Body.String())
	}
	if _, ok := got["password"]; ok {
		t.Fatalf("响应里出现了 password 字段：%s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "s3cr3t-prod-pw") {
		t.Fatalf("响应里出现了明文密码：%s", w.Body.String())
	}
}

// 测试连接回落到库里密码时，解密失败必须回 500 + 通用文案：
// 绝不能报成 404「数据源不存在」（那会让 DBA 去核对 / 重建数据源，
// 而真相是密钥配错），也不能把错误细节（含密钥指纹）吐给前端。
//
// 变异哨兵：把 conn_test_handler 的回落改成 `c.JSON(404, gin.H{"error": err.Error()})`
// → 本条红。
func TestTestConnection_DecryptFailureIs500Not404(t *testing.T) {
	ds := &memDatasources{
		items: []model.Datasource{{
			ID: 7, Name: "shop", Type: model.TypePostgreSQL,
			Host: "h", Port: 5432, Database: "shop", Username: "readonly",
		}},
		undecryptable: map[int64]bool{7: true},
	}
	st := &stubTester{res: &TestConnResult{OK: true}}
	r := testConnRouter(t, "dba", st, ds)

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postTestConn(t, r, tok, map[string]any{
		"type":          "postgresql",
		"host":          "h",
		"port":          5432,
		"database":      "shop",
		"username":      "readonly",
		"datasource_id": 7,
		// 故意不传 password → 走「回落库里密码」这条路径
	})

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500（解不开是故障，不是「不存在」）, body=%s",
			w.Code, w.Body.String())
	}
	out := w.Body.String()
	if strings.Contains(out, "kid") || strings.Contains(out, "decrypt") {
		t.Fatalf("响应泄漏了解密错误细节：%s", out)
	}
	// 方向断言：解不开时**绝不能拿空密码去连目标库**——那会表现为
	// 「账号或密码错误」，管理员会去改目标库的密码，越修越乱。
	if st.call {
		t.Fatal("解密失败时不该调用连接测试器（会拿空密码去连库）")
	}
}
// 换错主密钥后，**保存**必须仍然可用——这是整条恢复路径的终点。
// Update 的前置读只为拿 open_query 旧值，与密码无关；若它用严格的 Get，
// 换错密钥后 DBA 就再也存不进新密码，只能手工改库。
//
// 变异哨兵：把 handler Update 的前置读改回 h.Store.Get → 本条红。
func TestUpdateDatasource_UndecryptableCanBeReentered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{
		items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			Host: "h", Port: 5432, Database: "db",
			Username: "readonly", Password: "s3cr3t-prod-pw", HasPassword: true,
		}},
		undecryptable: map[int64]bool{1: true},
	}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	body, _ := json.Marshal(map[string]any{
		"name": "shop", "type": "postgresql", "host": "h", "port": 5432,
		"database": "db", "username": "readonly", "password": "brand-new-pw",
	})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/datasources/1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（解不开也必须能重填保存）, body=%s",
			w.Code, w.Body.String())
	}
	if len(ds.items) != 1 || ds.items[0].Password != "brand-new-pw" {
		t.Fatalf("新密码没写进去：%+v", ds.items)
	}
}

// 列表查询失败时只给通用文案：底层错误里可能带库名、约束名、密钥指纹。
//
// 变异哨兵：把 List / ListApplyable 的 500 改回 gin.H{"error": err.Error()}
// → 本条红。
func TestListDatasources_FailureDoesNotLeakErrorDetail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{listErr: errors.New(
		"query datasources: password_enc ciphertext kid=deadbeef, detail=secret")}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500, body=%s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	for _, leak := range []string{"kid", "password_enc", "ciphertext"} {
		if strings.Contains(out, leak) {
			t.Fatalf("响应泄漏了底层错误细节（%s）：%s", leak, out)
		}
	}
}
// 申请页列表失败时同样只给通用文案：这个接口对**所有登录用户**开放，
// 底层错误里可能带库名、约束名、密钥指纹，不能吐给普通开发者。
//
// 变异哨兵：把 ListApplyable 的 500 改回 gin.H{"error": err.Error()} → 本条红。
func TestListApplyable_FailureDoesNotLeakErrorDetail(t *testing.T) {
	h := &GrantRequestHandler{
		Requests: &captureRequests{},
		Datasrc: &applyableStub{listErr: errors.New(
			"query datasources: password_enc ciphertext kid=deadbeef, detail=secret")},
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(7))
		c.Set(ctxUsername, "dev")
		c.Set(ctxRole, string(model.RoleDeveloper))
		c.Next()
	})
	r.GET("/grant/applyable", h.ListApplyable)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/grant/applyable", nil))

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500, body=%s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	for _, leak := range []string{"kid", "password_enc", "ciphertext"} {
		if strings.Contains(out, leak) {
			t.Fatalf("响应泄漏了底层错误细节（%s）：%s", leak, out)
		}
	}
}
// 解不开的密码**留空提交必须被拒**（409）：store 把空密码当「不修改」，
// 放过去就等于坏密文原样保留、用户却看到「保存成功」，恢复动作可以无限次空转。
//
// 变异哨兵：去掉 Update 里的 `old.PasswordUndecryptable &&` 那道拦截 → 本条红。
func TestUpdateDatasource_UndecryptableRejectsEmptyPassword(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{
		items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			Host: "h", Port: 5432, Database: "db",
			Username: "readonly", Password: "s3cr3t-prod-pw", HasPassword: true,
		}},
		undecryptable: map[int64]bool{1: true},
	}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	body, _ := json.Marshal(map[string]any{
		"name": "shop", "type": "postgresql", "host": "h", "port": 5432,
		"database": "db", "username": "readonly", // 故意不传 password
	})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/datasources/1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	// 业务性拒绝统一 409：403 会让前端 clearSession 跳登录。
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "必须重新填写") {
		t.Fatalf("文案要说明该怎么做：%s", w.Body.String())
	}
	if len(ds.items) != 1 || ds.items[0].Password != "s3cr3t-prod-pw" {
		t.Fatalf("被拒的请求不该改动任何东西：%+v", ds.items)
	}
}

// 列表必须标记解不开的行（替身与真实 store 同语义），且标记不会让整表失败。
func TestListDatasources_MarksUndecryptableRows(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{
		items: []model.Datasource{
			{ID: 1, Name: "ok", Type: model.TypePostgreSQL, Password: "pw", HasPassword: true},
			{ID: 2, Name: "bad", Type: model.TypePostgreSQL, Password: "pw", HasPassword: true},
		},
		undecryptable: map[int64]bool{2: true},
	}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasources", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("应当返回 2 条，实际 %d", len(resp.Items))
	}
	byName := map[string]map[string]any{}
	for _, it := range resp.Items {
		name, _ := it["name"].(string)
		byName[name] = it
	}
	if byName["bad"]["password_undecryptable"] != true {
		t.Fatalf("坏行必须标记：%v", byName["bad"])
	}
	if _, ok := byName["ok"]["password_undecryptable"]; ok {
		t.Fatalf("好行不该带标记：%v", byName["ok"])
	}
	if _, ok := byName["bad"]["password"]; ok {
		t.Fatalf("任何行都不该带 password 字段：%v", byName["bad"])
	}
}
// 申请页对**所有登录用户**开放，不该带出「这条数据源的密码解不开」这种
// 内部运维状态（管理页才需要它）。
//
// 变异哨兵：去掉 ListApplyable 里清 PasswordUndecryptable 的那道循环 → 本条红。
func TestListApplyable_DoesNotExposeUndecryptableFlag(t *testing.T) {
	h := &GrantRequestHandler{
		Requests: &captureRequests{},
		Datasrc: &memDatasources{
			items: []model.Datasource{{
				ID: 1, Name: "shop", Type: model.TypePostgreSQL,
				ApplyEnabled: true, HasPassword: true,
			}},
			undecryptable: map[int64]bool{1: true},
		},
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(7))
		c.Set(ctxUsername, "dev")
		c.Set(ctxRole, string(model.RoleDeveloper))
		c.Next()
	})
	r.GET("/grant/applyable", h.ListApplyable)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/grant/applyable", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("应当返回 1 条，实际 %d", len(resp.Items))
	}
	if _, ok := resp.Items[0]["password_undecryptable"]; ok {
		t.Fatalf("申请页不该带出 password_undecryptable：%v", resp.Items[0])
	}
	if _, ok := resp.Items[0]["password"]; ok {
		t.Fatalf("任何接口都不该带 password：%v", resp.Items[0])
	}
}
// 判据必须与 store 一致（**不 trim**）：解不开的行提交纯空格密码应被接受并覆盖坏密文。
//
// 变异哨兵：把拦截判据改回 `strings.TrimSpace(req.Password) == ""` → 本条红
// （用户「填了密码却被告知必须重填」，成为无法经界面修复的死角）。
func TestUpdateDatasource_UndecryptableAcceptsWhitespacePassword(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{
		items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			Host: "h", Port: 5432, Database: "db",
			Username: "readonly", Password: "s3cr3t-prod-pw", HasPassword: true,
		}},
		undecryptable: map[int64]bool{1: true},
	}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	body, _ := json.Marshal(map[string]any{
		"name": "shop", "type": "postgresql", "host": "h", "port": 5432,
		"database": "db", "username": "readonly", "password": " ",
	})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/datasources/1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（纯空格密码算「填了」）, body=%s", w.Code, w.Body.String())
	}
	if len(ds.items) != 1 || ds.items[0].Password != " " {
		t.Fatalf("纯空格密码必须原样写入：%+v", ds.items)
	}
}

// 拦截必须在既有校验**之后**：解不开的行若同时 payload 非法（PostgreSQL 缺库名），
// 应先看到真正的 400，而不是被「必须重填密码」误导一次。
//
// 变异哨兵：把这道拦截挪回 `req.toModel()` 之前 → 本条红。
func TestUpdateDatasource_UndecryptableReportsPayloadErrorFirst(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{
		items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			Host: "h", Port: 5432, Database: "db",
			Username: "readonly", Password: "s3cr3t-prod-pw", HasPassword: true,
		}},
		undecryptable: map[int64]bool{1: true},
	}
	r := buildRouterWithStore(t, ds, "dba")

	tok := loginAndGetToken(t, r, "alice", "correct")
	// payload 非法 → validateDatasource 必须先拦。
	//
	// 用的不再是「库名留空」：迁移 0042 之后 PG 的库名是引导库、可空，
	// 它已经不再是 payload 非法了。换成白名单里带通配符——那才是
	// 现在仍然会被 400 拦下的输入（写了 * 之后任何真实库名都不匹配，
	// 等于把整条数据源锁死）。
	body, _ := json.Marshal(map[string]any{
		"name": "shop", "type": "postgresql", "host": "h", "port": 5432,
		"database": "", "username": "readonly",
		"databases": []string{"*"},
	})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/datasources/1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（payload 非法优先于「必须重填密码」）, body=%s",
			w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "必须重新填写") {
		t.Fatalf("不该先报「必须重填密码」：%s", w.Body.String())
	}
}
