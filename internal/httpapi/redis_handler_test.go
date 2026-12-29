package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

// stubRedisQueryer 返回固定结果，并记录被调用的请求。
type stubRedisQueryer struct {
	res    *redisq.QueryResponse
	err    error
	called bool
	got    redisq.QueryRequest
	// 供 /redis/key/preview 的测试用
	previewCalled bool
	gotPreviewKey string
	// 类型不支持时 FetchKey 应带回真实类型名（生产里它单独 TYPE 一次）
	unsupportedT string
}

func (s *stubRedisQueryer) Query(ctx context.Context, req redisq.QueryRequest) (*redisq.QueryResponse, error) {
	s.called = true
	s.got = req
	return s.res, s.err
}

func (s *stubRedisQueryer) FetchKey(ctx context.Context, key string) (*redisq.KeyValue, int64, int64, error) {
	s.previewCalled = true
	s.gotPreviewKey = key
	if s.err != nil {
		// 类型不支持时也要把类型名带回来，与生产的 FetchKey 行为一致
		return &redisq.KeyValue{Key: key, Type: s.unsupportedT}, -2, 0, s.err
	}
	return &redisq.KeyValue{Key: key, Type: "string", Value: "v"}, -1, 0, nil
}

// stubRedisFactory 返回固定的 target，并原样回传请求里的 db 号。
//
// db 号现在来自请求而不是数据源配置：替身必须把它带进 RedisTarget.Database，
// 否则鉴权对象里永远是 0，测不出「请求的 db 有没有进鉴权」。
func stubRedisFactory(q redisq.Queryer) RedisTargetFactory {
	return func(ctx context.Context, id int64, db int) (*RedisTarget, error) {
		return &RedisTarget{Query: q, Database: db}, nil
	}
}

func redisRouter(t *testing.T, enforcerAllow bool, q redisq.Queryer) *gin.Engine {
	return redisRouterWithEnforcer(t, &recordingEnforcer{allowed: enforcerAllow}, q)
}

// redisRouterWithEnforcer 只把 enforcer 抽成参数，Deps 其余字段与 redisRouter 一致。
// redisRouterWithEnforcer 允许注入自定义 enforcer（用来验证 key 级候选而不是精确匹配）。
// q 不能是 nil：stubRedisFactory 会把它塞进 RedisTarget.Query，handler 调
// target.Query.FetchKey 时会对 nil 接口值解引用。要测「鉴权前就拒绝」的用例，
// 传一个空的 &stubRedisQueryer{} 即可——断言放在 previewCalled 上。
func redisRouterWithEnforcer(t *testing.T, enf ExportDenier, q redisq.Queryer) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	return NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Redis: &RedisHandler{
			Enforcer: enf,
			Factory:  stubRedisFactory(q),
		},
	})
}

func postRedis(t *testing.T, r http.Handler, token string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/query/redis", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestRedisQuery_RequiresAuth(t *testing.T) {
	r := redisRouter(t, true, &stubRedisQueryer{res: &redisq.QueryResponse{}})
	w := postRedis(t, r, "", map[string]any{"datasource_id": 1, "key": "a:b"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestRedisQuery_DeniedWithoutPermission(t *testing.T) {
	q := &stubRedisQueryer{res: &redisq.QueryResponse{}}
	r := redisRouter(t, false, q)

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{
		"datasource_id": 1,
		"key":           "user:1:name",
	})

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
	}
	if q.called {
		t.Error("queryer must not be called when authorization fails")
	}
}

func TestRedisQuery_ExactKeySuccess(t *testing.T) {
	q := &stubRedisQueryer{res: &redisq.QueryResponse{
		Exact: true,
		Items: []*redisq.KeyValue{{Key: "user:1:name", Type: "string", Value: "alice"}},
	}}
	r := redisRouter(t, true, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedis(t, r, tok, map[string]any{
		"datasource_id": 1,
		"key":           "user:1:name",
	})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if !q.called {
		t.Fatal("queryer should be called")
	}
	if q.got.Key != "user:1:name" {
		t.Errorf("key = %q", q.got.Key)
	}
}

func TestRedisQuery_PatternSuccess(t *testing.T) {
	q := &stubRedisQueryer{res: &redisq.QueryResponse{
		Exact: false,
		Items: []*redisq.KeyValue{{Key: "order:1:a", Type: "string"}},
	}}
	r := redisRouter(t, true, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedis(t, r, tok, map[string]any{
		"datasource_id": 1,
		"pattern":       "order:1:*",
		"row_limit":     10,
	})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if q.got.Pattern != "order:1:*" {
		t.Errorf("pattern = %q", q.got.Pattern)
	}
}

func TestRedisQuery_RejectsEmptySubject(t *testing.T) {
	r := redisRouter(t, true, &stubRedisQueryer{res: &redisq.QueryResponse{}})
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedis(t, r, tok, map[string]any{"datasource_id": 1})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

func TestRedisQuery_BroadPatternIsBadRequest(t *testing.T) {
	q := &stubRedisQueryer{err: redisq.ErrPatternTooBroad}
	r := redisRouter(t, true, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedis(t, r, tok, map[string]any{
		"datasource_id": 1,
		"pattern":       "*",
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
	}
}

// 鉴权 object 必须包含请求里选的 db 号。
//
// 数据源不绑定 db，db 只能来自请求：这一条测的就是「请求的 db 有没有进鉴权对象」。
// 进不去的话所有 Redis 查询都会按 db 0 鉴权，拿到 db 3 授权的人查不了 db 3，
// 而只有 db 0 授权的人反而能查任意 db。
func TestRedisQuery_AuthObjectIncludesRequestDb(t *testing.T) {
	enforcer := &recordingEnforcer{allowed: true}
	q := &stubRedisQueryer{res: &redisq.QueryResponse{}}

	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Redis: &RedisHandler{
			Enforcer: enforcer,
			Factory:  stubRedisFactory(q),
		},
	})

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 37, "key": "user:1:name"})

	want := "ds:5:37:user:1:name"
	if enforcer.lastObj != want {
		t.Errorf("auth object = %q, want %q", enforcer.lastObj, want)
	}
	// 响应要回带实际使用的 db，结果卡片据此标明数据来自哪个库
	var res redisq.QueryResponse
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("响应不是合法 JSON: %v, body=%s", err, w.Body.String())
	}
	if res.DB != 37 {
		t.Errorf("response db = %d, want 37", res.DB)
	}
}

// 不带 db 的旧调用方按 db 0 处理，不能因为缺字段而 400。
func TestRedisQuery_DbDefaultsToZero(t *testing.T) {
	enforcer := &recordingEnforcer{allowed: true}
	q := &stubRedisQueryer{res: &redisq.QueryResponse{}}
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Redis:       &RedisHandler{Enforcer: enforcer, Factory: stubRedisFactory(q)},
	})

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "key": "user:1:name"})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if want := "ds:5:0:user:1:name"; enforcer.lastObj != want {
		t.Errorf("auth object = %q, want %q", enforcer.lastObj, want)
	}
}

// 负数 db 是参数错误：400，且不能走到连接与权限判定。
func TestRedisQuery_NegativeDbIsBadRequest(t *testing.T) {
	q := &stubRedisQueryer{res: &redisq.QueryResponse{}}
	r := redisRouter(t, true, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": -1, "key": "user:1:name"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
	}
	if q.called {
		t.Error("参数非法时不应执行查询")
	}
}

// KeyCandidates 必须由具体到宽泛展开，这是前缀授权能生效的前提。
func TestKeyCandidates(t *testing.T) {
	got := KeyCandidates("user:1001:name")
	want := []string{
		"user:1001:name",
		"user:1001:*",
		"user:1001",
		"user:*",
		"user",
		"*",
	}
	if len(got) != len(want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("candidates[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// 带通配符的 pattern 必须先截取字面前缀，否则 * 会被当成层级的一部分。
func TestKeyCandidates_WildcardPattern(t *testing.T) {
	got := KeyCandidates("order:1:*")
	if got[0] != "order:1" {
		t.Errorf("first candidate = %q, want %q", got[0], "order:1")
	}
}

// prefixEnforcer 只在 object 命中指定策略时放行，模拟真实 Casbin 行为。
type prefixEnforcer struct {
	policy  string
	lastObj string
	calls   []string
}

func (p *prefixEnforcer) Enforce(subject, object, action string) bool {
	p.lastObj = object
	p.calls = append(p.calls, object)
	return object == p.policy
}

// 授权 user:1001 后，查询 user:1001:name 必须放行。
func TestRedisQuery_PrefixGrantAllowsChildKey(t *testing.T) {
	enforcer := &prefixEnforcer{policy: "ds:5:37:user:1001:*"}
	q := &stubRedisQueryer{res: &redisq.QueryResponse{}}

	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Redis: &RedisHandler{
			Enforcer: enforcer,
			Factory:  stubRedisFactory(q),
		},
	})

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 37, "key": "user:1001:name"})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if !q.called {
		t.Error("queryer should be called after prefix grant")
	}
}

// 授权 user:1001 后，查询 user:1002:name 必须拒绝，不能越界。
func TestRedisQuery_PrefixGrantDoesNotLeakSibling(t *testing.T) {
	enforcer := &prefixEnforcer{policy: "ds:5:37:user:1001:*"}
	q := &stubRedisQueryer{res: &redisq.QueryResponse{}}

	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Redis: &RedisHandler{
			Enforcer: enforcer,
			Factory:  stubRedisFactory(q),
		},
	})

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 37, "key": "user:1002:name"})

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
	}
	if q.called {
		t.Error("queryer must not be called for unauthorized sibling key")
	}
}

// db 级授权不能串库：策略只给了 db 37，换到 db 36 查同一个 key 必须拒绝。
//
// 数据源不绑定 db 之后，这是「按 db 授权」还成立与否的唯一保证——
// 鉴权对象里的 db 若不是请求里的那个，持有 db 37 授权的人就能查遍整个实例。
func TestRedisQuery_DbScopedGrantDoesNotLeakOtherDb(t *testing.T) {
	enforcer := &prefixEnforcer{policy: "ds:5:37:user:1001:*"}
	q := &stubRedisQueryer{res: &redisq.QueryResponse{}}
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Redis:       &RedisHandler{Enforcer: enforcer, Factory: stubRedisFactory(q)},
	})

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 36, "key": "user:1001:name"})

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
	}
	if q.called {
		t.Error("没有该 db 的授权时不应执行查询")
	}
	// 候选里不应出现 db 37：鉴权必须按请求的 db 拼，不能回落到别的 db
	for _, obj := range enforcer.calls {
		if strings.HasPrefix(obj, "ds:5:37:") {
			t.Errorf("鉴权对象用了别的 db：%q", obj)
		}
	}

	// 对照：同一个 enforcer、同一个 key，换回 db 37 必须放行。
	// 没有这一半，「所有请求一律 403」的实现也能通过上面的断言。
	enforcer.calls = nil
	w = postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 37, "key": "user:1001:name"})
	if w.Code != http.StatusOK {
		t.Fatalf("持有 db 37 授权查 db 37 应放行，status = %d, body=%s", w.Code, w.Body.String())
	}
	if !q.called {
		t.Error("db 37 放行后应执行查询")
	}
}

// 未授权的请求不能触发建连：鉴权在工厂之前。
//
// 顺序反过来的话，任何登录用户都能让服务端对任意数据源、任意 db 发起连接，
// 并从驱动报错（"DB index is out of range" 与 "no permission" 可区分）里
// 推断出实例的 db 数量。
func TestRedisQuery_DeniedDoesNotOpenConnection(t *testing.T) {
	factoryCalled := false
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Redis: &RedisHandler{
			Enforcer: &recordingEnforcer{allowed: false},
			Factory: func(context.Context, int64, int) (*RedisTarget, error) {
				factoryCalled = true
				return &RedisTarget{Query: &stubRedisQueryer{res: &redisq.QueryResponse{}}}, nil
			},
		},
	})

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 3, "key": "user:1:name"})

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
	}
	if factoryCalled {
		t.Error("鉴权失败时不应构造 Redis 连接")
	}
}

// 工厂返回的 db 必须与请求一致：拿着 db A 的授权去连 db B 是串库，宁可 500。
func TestRedisQuery_FactoryDbMismatchIsServerError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Redis: &RedisHandler{
			Enforcer: &recordingEnforcer{allowed: true},
			// 鉴权按请求 db 37 放行，工厂却连到了 db 0
			Factory: func(context.Context, int64, int) (*RedisTarget, error) {
				return &RedisTarget{Query: &stubRedisQueryer{res: &redisq.QueryResponse{}}}, nil
			},
		},
	})

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 37, "key": "user:1:name"})

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500, body=%s", w.Code, w.Body.String())
	}
	// 前端弹的是 body 里的 error 文案（axios 拦截器取 response.data.error），
	// 只断状态码会让「消息为空 / 不可读」这类问题漏过去
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	msg, _ := got["error"].(string)
	if msg == "" {
		t.Error("500 必须带可读的 error 文案，前端直接展示它")
	}
}

// Queryer 是可替换接口：替身 / 未来的实现返回 (nil, nil) 时 handler 不能
// 因为给 res.DB 赋值而 panic——gin 的 Recovery 会把它变成 500，但那说明
// 我们没自己处理；而且审计里会留下一条 panic 而不是明确的原因。
func TestRedisQuery_NilResultIsServerError(t *testing.T) {
	r := redisRouter(t, true, &stubRedisQueryer{})
	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "key": "user:1:name"})

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "no result") {
		t.Errorf("应返回明确的「没有结果」错误，实际 %s", w.Body.String())
	}
}

// preview 的请求体与 query 不同（没有 pattern / row_limit），单开一个辅助。
func postRedisPreview(t *testing.T, r http.Handler, token string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/redis/key/preview", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestRedisPreview_DeniedWithoutPermission(t *testing.T) {
	q := &stubRedisQueryer{}
	r := redisRouter(t, false, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedisPreview(t, r, tok, map[string]any{"datasource_id": 1, "db": 0, "key": "user:1:name"})

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
	}
	if q.previewCalled {
		t.Error("取值必须在鉴权通过之后，无权限时不能连目标库")
	}
}

func TestRedisPreview_RejectsWildcardKey(t *testing.T) {
	q := &stubRedisQueryer{}
	r := redisRouter(t, true, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedisPreview(t, r, tok, map[string]any{"datasource_id": 1, "db": 0, "key": "user:*"})

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
	}
	if q.previewCalled {
		t.Error("通配符 key 不该下到目标库")
	}
}

func TestRedisPreview_RejectsNegativeDB(t *testing.T) {
	q := &stubRedisQueryer{}
	r := redisRouter(t, true, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedisPreview(t, r, tok, map[string]any{"datasource_id": 1, "db": -1, "key": "a"})

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	// 负数 db 在鉴权与建连之前就拒：否则会拿一个非法 db 去判权限
	if q.previewCalled {
		t.Error("负数 db 不该下到目标库")
	}
}

func TestRedisPreview_SuccessCarriesTTLAndCount(t *testing.T) {
	q := &stubRedisQueryer{}
	r := redisRouter(t, true, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedisPreview(t, r, tok, map[string]any{"datasource_id": 1, "db": 3, "key": "user:1:name"})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if !q.previewCalled || q.gotPreviewKey != "user:1:name" {
		t.Fatalf("previewCalled=%v key=%q", q.previewCalled, q.gotPreviewKey)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// 回填的 db 必须是真正连上的那个，前端结果卡片据此标注
	if got["db"] != float64(3) {
		t.Errorf("db = %v, want 3", got["db"])
	}
	if got["exists"] != true {
		t.Errorf("exists = %v, want true", got["exists"])
	}
	if got["ttl_ms"] != float64(-1) {
		t.Errorf("ttl_ms = %v, want -1", got["ttl_ms"])
	}
}

// 鉴权必须复用查询那套候选：只授权了 ds:1:0:user:* 时，
// 详细 key user:1001:name 也要能取值，否则「查得到、改不了」。
func TestRedisPreview_UsesPrefixCandidate(t *testing.T) {
	enf := &prefixEnforcer{policy: "ds:1:0:user:*"}
	q := &stubRedisQueryer{}
	r := redisRouterWithEnforcer(t, enf, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedisPreview(t, r, tok, map[string]any{"datasource_id": 1, "db": 0, "key": "user:1001:name"})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
}

// stream / geo 这类类型 Fetch 读不出值。它属于「界面改不了」，不是服务端故障：
// 必须回 200 + 类型名，前端才能给出「请切到命令模式」的引导。
// 回 500 的话前端只会弹一句 unsupported redis type，用户不知道该怎么办。
func TestRedisPreview_UnsupportedTypeIsNotAnError(t *testing.T) {
	// stub 要在「类型不支持」时也把真实类型带回来（生产里 FetchKey 会单独 TYPE 一次）
	q := &stubRedisQueryer{
		err:          fmt.Errorf("%w: type \"stream\" for key k", redisq.ErrUnsupportedValueType),
		unsupportedT: "stream",
	}
	r := redisRouter(t, true, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedisPreview(t, r, tok, map[string]any{"datasource_id": 1, "db": 0, "key": "k"})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["unsupported_type"] == nil || got["unsupported_type"] == "" {
		t.Errorf("unsupported_type = %v, want a type name", got["unsupported_type"])
	}
	// 没有可编辑的值：exists 为真但界面不能当普通值渲染
	if got["type"] == "" || got["type"] == nil {
		t.Errorf("type 应带上真实类型，got %v", got["type"])
	}
}

// 类型名拿不到（二次 TYPE 失败 / 未知）时必须回 500，不能回 200 + unsupported_type。
//
// 回 200 的话前端会把 exists 判成 false 切到「新建」模式，用户在那里写值
// 等于用一个 SET 覆盖掉 stream/geo —— 恰好是这套界面想避免的事。
func TestRedisPreview_UnknownTypeIsServerError(t *testing.T) {
	// unsupportedT 留空：模拟「类型名没取到」
	q := &stubRedisQueryer{err: fmt.Errorf("%w: unknown", redisq.ErrUnsupportedValueType)}
	r := redisRouter(t, true, q)
	tok := loginAndGetToken(t, r, "alice", "pw")

	w := postRedisPreview(t, r, tok, map[string]any{"datasource_id": 1, "db": 0, "key": "k"})

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500, body=%s", w.Code, w.Body.String())
	}
}

// TestRedisTool_FlattensKeyValue 守住一个「只在 MCP 侧才暴露」的坑：
//
// redisq.QueryResponse.Items 是 []*KeyValue，不是 []string。曾经的实现直接把它
// 当成 rows 塞进结果，模型收到的是整个 KeyValue 结构体（含 value / fields / hex），
// 既超量，也可能把不该展开的值带进对话。这里断言输出被压成
// (key, type, value) 三列，并且 value 只出现在第三列。
func TestRedisTool_FlattensKeyValue(t *testing.T) {
	q := &stubRedisQueryer{res: &redisq.QueryResponse{
		Exact: true,
		Items: []*redisq.KeyValue{
			{Key: "user:1:name", Type: "string", Value: "alice"},
			{Key: "user:1:h", Type: "hash", Fields: map[string]string{"a": "1", "b": "2"}},
			{Key: "user:1:l", Type: "list", Items: []string{"x", "y", "z"}},
		},
	}}
	h := &RedisHandler{Enforcer: &recordingEnforcer{allowed: true}, Factory: stubRedisFactory(q)}

	rows, cols, truncated, err := h.queryRedisForTool(context.Background(), RedisToolArgs{
		UserID: 1, DatasourceID: 5, DB: 0, Key: "user:1:*", RowLimit: 10,
	})
	if err != nil {
		t.Fatalf("queryRedisForTool: %v", err)
	}
	if truncated {
		t.Error("truncated should be false")
	}
	if len(cols) != 3 || cols[0] != "key" || cols[1] != "type" || cols[2] != "value" {
		t.Fatalf("columns = %v, want [key type value]", cols)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	for i, row := range rows {
		if len(row) != 3 {
			t.Fatalf("row %d has %d cells, want 3: %v", i, len(row), row)
		}
		// 每一格都必须是标量；出现 map/slice 说明又把结构体摊进来了
		for j, cell := range row {
			switch cell.(type) {
			case string, nil:
			default:
				t.Errorf("row %d cell %d is %T, want string", i, j, cell)
			}
		}
	}
	if rows[0][0] != "user:1:name" || rows[0][2] != "alice" {
		t.Errorf("string key row = %v", rows[0])
	}
	// hash / list 只给摘要，不把整个 map / slice 交给模型
	if s, _ := rows[1][2].(string); !strings.Contains(s, "2 个字段") {
		t.Errorf("hash summary = %v, want 含 2 个字段", rows[1][2])
	}
	if s, _ := rows[2][2].(string); !strings.Contains(s, "3 个元素") {
		t.Errorf("list summary = %v, want 含 3 个元素", rows[2][2])
	}
}

// ---- Redis 查询的审计（变异哨兵） ----
//
// 每个用例都**单独**让某一条审计路径失效：只断言「成功那条写了」的话，
// 删掉 denied / failed 分支的审计调用照样全绿——那正是这个 bug 最初的样子
// （MCP 侧整个函数一条审计都没有，而测试只看返回的 rows）。
//
// 判据一律带方向：审计是「已经发生的事」，只看「有没有调用」不够，
// 必须验 action 名与 detail 里的 key / pattern / db / source / error。

// redisAuditSpy 收集 Redis 路径写出的审计事件。
//
// **拒绝已取消的 ctx**：真实 pgx 在 ctx 取消时会返回 context canceled，
// 审计随之被吞掉。替身必须守这个语义，否则「客户端断连后审计仍要落」
// 这条永远测不出来（见 TestRedisTool_AuditsAfterClientDisconnect）。
type redisAuditSpy struct {
	events []querysvc.AuditEvent
}

func (s *redisAuditSpy) Record(ctx context.Context, e querysvc.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.events = append(s.events, e)
	return nil
}

func (s *redisAuditSpy) find(action string) *querysvc.AuditEvent {
	for i := range s.events {
		if s.events[i].Action == action {
			return &s.events[i]
		}
	}
	return nil
}

// withRedisAuditor 装上 spy 并在用例结束后恢复原值。
//
// **必须保存/恢复而不是直接置 nil**：包级 auditDeps 是全包共享的，
// 置 nil 会让后面没装 auditor 的用例静默少写审计。
//
// **必须写在建路由之后**：NewRouter 会 SetAuditor(d.Auditor)（router.go），
// 先装 spy 再建路由会被静默覆盖成 router 自己那份，用例只会报
// 「没有 redis.execute 审计」，很难定位。
func withRedisAuditor(t *testing.T) *redisAuditSpy {
	t.Helper()
	spy := &redisAuditSpy{}
	prev := auditDeps
	SetAuditor(spy)
	t.Cleanup(func() { SetAuditor(prev) })
	return spy
}

// mcpRedisArgs 造一份 MCP 侧入参，减少各用例的重复。
func mcpRedisArgs() RedisToolArgs {
	return RedisToolArgs{
		UserID: 7, Role: model.RoleDeveloper, Username: "alice",
		IP: "10.0.0.9", UA: "mcp-client/1",
		DatasourceID: 5, DB: 3, Key: "user:1:name", RowLimit: 10,
	}
}

// TestRedisTool_AuditsSuccessfulQuery 守住「MCP 查 Redis 必须留下 key」这条。
//
// 变异：删掉 queryRedisForTool 末尾的 auditTool("redis.execute") → 红。
func TestRedisTool_AuditsSuccessfulQuery(t *testing.T) {
	q := &stubRedisQueryer{res: &redisq.QueryResponse{
		Exact: true,
		Items: []*redisq.KeyValue{{Key: "user:1:name", Type: "string", Value: "alice"}},
	}}
	h := &RedisHandler{Enforcer: &recordingEnforcer{allowed: true}, Factory: stubRedisFactory(q)}
	spy := withRedisAuditor(t)

	if _, _, _, err := h.queryRedisForTool(context.Background(), mcpRedisArgs()); err != nil {
		t.Fatalf("queryRedisForTool: %v", err)
	}

	e := spy.find("redis.execute")
	if e == nil {
		t.Fatalf("MCP Redis 查询成功却没有 redis.execute 审计，events = %+v", spy.events)
	}
	// 身份三件套：MCP 侧没有 gin 上下文，全靠调用方带下来。
	// 缺了 Username 就答不出「谁查的」，缺了 IP 就答不出「从哪查的」。
	if e.ActorID != 7 || e.ActorName != "alice" || e.ActorRole != string(model.RoleDeveloper) {
		t.Errorf("actor = (%d,%q,%q), want (7,alice,developer)", e.ActorID, e.ActorName, e.ActorRole)
	}
	if e.IP != "10.0.0.9" || e.UserAgent != "mcp-client/1" {
		t.Errorf("ip/ua = (%q,%q), want (10.0.0.9,mcp-client/1)", e.IP, e.UserAgent)
	}
	// 对象必须是数据源：按数据源筛审计时要能捞到这条。
	if e.ObjectType != "datasource" || e.ObjectID != 5 {
		t.Errorf("object = %s/%d, want datasource/5", e.ObjectType, e.ObjectID)
	}
	// 关键：查的是哪个 key。没有它，审计只知道「有人查过 Redis」。
	if e.Detail["key"] != "user:1:name" {
		t.Errorf("detail.key = %v, want user:1:name", e.Detail["key"])
	}
	// db 号必须落库：同一个 key 在不同 db 下是两回事。
	if got, ok := e.Detail["db"].(int); !ok || got != 3 {
		t.Errorf("detail.db = %#v, want int 3", e.Detail["db"])
	}
	// source 必须是 mcp：审计页按来源入口筛选要能把 AI 客户端的行为单独捞出来。
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
	if got, ok := e.Detail["row_count"].(int); !ok || got != 1 {
		t.Errorf("detail.row_count = %#v, want int 1", e.Detail["row_count"])
	}
}

// TestRedisTool_AuditsDeniedQuery 守住拒绝分支也要留痕，且先鉴权后建连。
//
// 变异：删掉鉴权失败处的 auditTool("redis.denied") → 红。
// 「谁在试图查自己没有权限的 key」是审计最该回答的问题之一，
// 只有成功记录的话，越权尝试在审计里等于没发生过。
func TestRedisTool_AuditsDeniedQuery(t *testing.T) {
	q := &stubRedisQueryer{}
	// 工厂被调过就置位：q.called 只能证明「Queryer 没被调」，区分不了
	// 「工厂没被调」与「工厂被调但没执行查询」——顺序反了也照样绿。
	factoryCalled := false
	factory := func(_ context.Context, _ int64, db int) (*RedisTarget, error) {
		factoryCalled = true
		return &RedisTarget{Query: q, Database: db}, nil
	}
	h := &RedisHandler{Enforcer: &recordingEnforcer{allowed: false}, Factory: factory}
	spy := withRedisAuditor(t)

	a := mcpRedisArgs()
	a.Key, a.Pattern, a.DB = "", "user:*", 0
	_, _, _, err := h.queryRedisForTool(context.Background(), a)
	if err == nil {
		t.Fatal("无权限时应当报错")
	}
	// 先鉴权、后建连：反过来的话任何登录用户都能让服务端对任意数据源、
	// 任意 db 发起连接。
	if factoryCalled {
		t.Error("鉴权失败后不应建立连接")
	}
	if q.called {
		t.Error("鉴权失败后不应执行查询")
	}
	e := spy.find("redis.denied")
	if e == nil {
		t.Fatalf("MCP Redis 查询被拒却没有 redis.denied 审计，events = %+v", spy.events)
	}
	if e.Detail["pattern"] != "user:*" {
		t.Errorf("detail.pattern = %v, want user:*", e.Detail["pattern"])
	}
	// 越权尝试落在哪个 db 也是审计要回答的。
	if got, ok := e.Detail["db"].(int); !ok || got != 0 {
		t.Errorf("detail.db = %#v, want int 0", e.Detail["db"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
	// 拒绝不能同时写一条成功记录：两条并存会让「按结果维度筛选」把
	// 越权尝试算进成功里。
	if spy.find("redis.execute") != nil {
		t.Error("被拒的查询不应产生 redis.execute")
	}
}

// TestRedisTool_AuditsQueryFailure 守住「执行失败」这条。
//
// 变异：删掉 Query 报错处的 auditTool("redis.failed") → 红。
// 用户报「AI 客户端查 Redis 报错了」时，审计里必须能找到这一次，
// 否则只能靠猜是根本没发起还是发起后失败。
func TestRedisTool_AuditsQueryFailure(t *testing.T) {
	q := &stubRedisQueryer{err: errors.New("connection reset")}
	h := &RedisHandler{Enforcer: &recordingEnforcer{allowed: true}, Factory: stubRedisFactory(q)}
	spy := withRedisAuditor(t)

	if _, _, _, err := h.queryRedisForTool(context.Background(), mcpRedisArgs()); err == nil {
		t.Fatal("Queryer 报错时应当返回错误")
	}
	e := spy.find("redis.failed")
	if e == nil {
		t.Fatalf("MCP Redis 查询失败却没有 redis.failed 审计，events = %+v", spy.events)
	}
	if e.Detail["key"] != "user:1:name" {
		t.Errorf("detail.key = %v, want user:1:name", e.Detail["key"])
	}
	// 错误原文要带上：否则只知道「失败了」，不知道为什么失败。
	if msg, _ := e.Detail["error"].(string); !strings.Contains(msg, "connection reset") {
		t.Errorf("detail.error = %v, want 含 connection reset", e.Detail["error"])
	}
	if spy.find("redis.execute") != nil {
		t.Error("失败的查询不应产生 redis.execute")
	}
}

// TestRedisTool_AuditsFactoryFailure 守住「建连失败」这条。
//
// 变异：删掉工厂报错处的 auditTool("redis.failed") → 红。
// 数据源配错在生产里很常见，缺了这条就只剩一句「无法连接该数据源」，
// 事后无从追溯是哪一次、哪个 db。
func TestRedisTool_AuditsFactoryFailure(t *testing.T) {
	h := &RedisHandler{
		Enforcer: &recordingEnforcer{allowed: true},
		Factory: func(context.Context, int64, int) (*RedisTarget, error) {
			return nil, errors.New("dial tcp 10.0.0.1:6379: connect: connection refused")
		},
	}
	spy := withRedisAuditor(t)

	if _, _, _, err := h.queryRedisForTool(context.Background(), mcpRedisArgs()); err == nil {
		t.Fatal("建连失败时应当返回错误")
	}
	e := spy.find("redis.failed")
	if e == nil {
		t.Fatalf("建连失败却没有 redis.failed 审计，events = %+v", spy.events)
	}
	if msg, _ := e.Detail["error"].(string); !strings.Contains(msg, "connection refused") {
		t.Errorf("detail.error = %v, want 含 connection refused", e.Detail["error"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
	if spy.find("redis.execute") != nil {
		t.Error("建连失败不应产生 redis.execute")
	}
}

// TestRedisTool_AuditsDbMismatch 守住「鉴权按 db A 判、实际连上 db B」这条。
//
// 变异：删掉 mismatch 处的 auditTool("redis.failed") → 红；
// 或把 detail["db"] 写成 target.Database（未被授权的那个）→ 断言红。
//
// db 必须记**鉴权依据** a.DB，target_db 记工厂实际连上的库：这一分支没有
// 执行任何查询，写 target.Database 会让摘要读起来像「db N 被查了」，
// 而 N 恰恰是未被授权的那个库。
func TestRedisTool_AuditsDbMismatch(t *testing.T) {
	q := &stubRedisQueryer{res: &redisq.QueryResponse{}}
	h := &RedisHandler{
		Enforcer: &recordingEnforcer{allowed: true},
		Factory: func(context.Context, int64, int) (*RedisTarget, error) {
			return &RedisTarget{Query: q, Database: 9}, nil // 请求的是 db 3
		},
	}
	spy := withRedisAuditor(t)

	if _, _, _, err := h.queryRedisForTool(context.Background(), mcpRedisArgs()); err == nil {
		t.Fatal("db 不匹配时应当返回错误")
	}
	if q.called {
		t.Error("db 不匹配时不应执行查询")
	}
	e := spy.find("redis.failed")
	if e == nil {
		t.Fatalf("db 不匹配却没有 redis.failed 审计，events = %+v", spy.events)
	}
	if got, ok := e.Detail["db"].(int); !ok || got != 3 {
		t.Errorf("detail.db = %#v, want int 3（鉴权依据）", e.Detail["db"])
	}
	if got, ok := e.Detail["target_db"].(int); !ok || got != 9 {
		t.Errorf("detail.target_db = %#v, want int 9（工厂实际连上的库）", e.Detail["target_db"])
	}
}

// TestRedisTool_AuditsNilResult 守住「Queryer 返回 (nil, nil)」这条。
//
// 变异：删掉 res == nil 处的 auditTool("redis.failed") → 红。
func TestRedisTool_AuditsNilResult(t *testing.T) {
	q := &stubRedisQueryer{} // res 与 err 都是 nil
	h := &RedisHandler{Enforcer: &recordingEnforcer{allowed: true}, Factory: stubRedisFactory(q)}
	spy := withRedisAuditor(t)

	if _, _, _, err := h.queryRedisForTool(context.Background(), mcpRedisArgs()); err == nil {
		t.Fatal("Queryer 返回 nil 结果时应当返回错误")
	}
	e := spy.find("redis.failed")
	if e == nil {
		t.Fatalf("nil 结果却没有 redis.failed 审计，events = %+v", spy.events)
	}
	if e.Detail["key"] != "user:1:name" {
		t.Errorf("detail.key = %v, want user:1:name", e.Detail["key"])
	}
}

// TestRedisTool_AuditsAfterClientDisconnect 守住「MCP 客户端断连后审计仍要落」。
//
// 审计失败是被吞掉的，所以 ctx 取消的表现是「查过了、审计一条没落」，
// 而且越容易断连的场景（客户端等不及就关连接）越容易丢——redis.denied
// 恰恰是最该留痕的那类。替身拒绝已取消的 ctx（与 pgx 同语义）。
//
// 变异：把 auditTool 里的 context.WithoutCancel(ctx) 改回直接用 ctx → 红。
func TestRedisTool_AuditsAfterClientDisconnect(t *testing.T) {
	q := &stubRedisQueryer{}
	h := &RedisHandler{Enforcer: &recordingEnforcer{allowed: false}, Factory: stubRedisFactory(q)}
	spy := withRedisAuditor(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 客户端已断连

	a := mcpRedisArgs()
	a.Key, a.Pattern = "", "user:*"
	if _, _, _, err := h.queryRedisForTool(ctx, a); err == nil {
		t.Fatal("无权限时应当报错")
	}
	if spy.find("redis.denied") == nil {
		t.Fatalf("客户端断连后 redis.denied 审计丢失，events = %+v", spy.events)
	}
}

// TestRedisQuery_WebAuditMarksSource 守住网页侧写 source=web。
//
// 与 MCP 侧那条配对：审计页的「来源入口」筛选是取 detail->>'source'
// 精确匹配的，两边都缺这个键的话，按来源筛选会把 Redis 记录整批漏掉。
// 变异：删掉网页侧 Query 里 redis.execute 的 "source": "web" → 红。
func TestRedisQuery_WebAuditMarksSource(t *testing.T) {
	gin.SetMode(gin.TestMode)
	q := &stubRedisQueryer{res: &redisq.QueryResponse{
		Exact: true,
		Items: []*redisq.KeyValue{{Key: "user:1:name", Type: "string", Value: "alice"}},
	}}
	r := redisRouter(t, true, q)
	// 必须建完路由再装 spy：NewRouter 会 SetAuditor 覆盖包级 auditor。
	spy := withRedisAuditor(t)

	tok := loginAndGetToken(t, r, "alice", "pw")
	w := postRedis(t, r, tok, map[string]any{
		"datasource_id": 5, "db": 2, "key": "user:1:name",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	e := spy.find("redis.execute")
	if e == nil {
		t.Fatalf("网页 Redis 查询没有 redis.execute 审计，events = %+v", spy.events)
	}
	if e.Detail["source"] != "web" {
		t.Errorf("detail.source = %v, want web", e.Detail["source"])
	}
}

// TestRedisQuery_WebAuditsFailureBranches 守住网页侧三个失败分支也写审计。
//
// 与 MCP 侧同款三分支对齐：同一故障，AI 客户端查得到审计、网页用户查不到
// 是不可接受的——用户报「网页查 Redis 报错」时无从追溯。
//
// 变异：删掉任一分支的 auditEvent(..., "redis.failed", ...) → 对应子用例红。
func TestRedisQuery_WebAuditsFailureBranches(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newRouter := func(factory RedisTargetFactory) *gin.Engine {
		issuer := auth.NewTokenIssuer("test-secret", time.Hour)
		return NewRouter(Deps{
			Issuer:      issuer,
			AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
			Datasource:  &DatasourceHandler{Store: &memDatasources{}},
			Query:       &QueryHandler{},
			Redis:       &RedisHandler{Enforcer: &recordingEnforcer{allowed: true}, Factory: factory},
		})
	}

	t.Run("建连失败", func(t *testing.T) {
		r := newRouter(func(context.Context, int64, int) (*RedisTarget, error) {
			return nil, errors.New("dial tcp 10.0.0.1:6379: connect: connection refused")
		})
		spy := withRedisAuditor(t)
		tok := loginAndGetToken(t, r, "alice", "pw")
		w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 2, "key": "user:1:name"})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
		}
		e := spy.find("redis.failed")
		if e == nil {
			t.Fatalf("建连失败没有 redis.failed 审计，events = %+v", spy.events)
		}
		if e.Detail["source"] != "web" {
			t.Errorf("detail.source = %v, want web", e.Detail["source"])
		}
		if msg, _ := e.Detail["error"].(string); !strings.Contains(msg, "connection refused") {
			t.Errorf("detail.error = %v, want 含 connection refused", e.Detail["error"])
		}
	})

	t.Run("db 不匹配", func(t *testing.T) {
		q := &stubRedisQueryer{res: &redisq.QueryResponse{}}
		r := newRouter(func(context.Context, int64, int) (*RedisTarget, error) {
			return &RedisTarget{Query: q, Database: 9}, nil // 请求的是 db 2
		})
		spy := withRedisAuditor(t)
		tok := loginAndGetToken(t, r, "alice", "pw")
		w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 2, "key": "user:1:name"})
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500, body=%s", w.Code, w.Body.String())
		}
		if q.called {
			t.Error("db 不匹配时不应执行查询")
		}
		e := spy.find("redis.failed")
		if e == nil {
			t.Fatalf("db 不匹配没有 redis.failed 审计，events = %+v", spy.events)
		}
		if got, ok := e.Detail["db"].(int); !ok || got != 2 {
			t.Errorf("detail.db = %#v, want int 2（鉴权依据）", e.Detail["db"])
		}
		if got, ok := e.Detail["target_db"].(int); !ok || got != 9 {
			t.Errorf("detail.target_db = %#v, want int 9", e.Detail["target_db"])
		}
	})

	t.Run("Query 报错", func(t *testing.T) {
		q := &stubRedisQueryer{err: errors.New("connection reset")}
		r := newRouter(stubRedisFactory(q))
		spy := withRedisAuditor(t)
		tok := loginAndGetToken(t, r, "alice", "pw")
		w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 2, "key": "user:1:name"})
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500, body=%s", w.Code, w.Body.String())
		}
		e := spy.find("redis.failed")
		if e == nil {
			t.Fatalf("Query 报错没有 redis.failed 审计，events = %+v", spy.events)
		}
		if msg, _ := e.Detail["error"].(string); !strings.Contains(msg, "connection reset") {
			t.Errorf("detail.error = %v, want 含 connection reset", e.Detail["error"])
		}
		if e.Detail["source"] != "web" {
			t.Errorf("detail.source = %v, want web", e.Detail["source"])
		}
	})

	t.Run("pattern 过宽", func(t *testing.T) {
		// ErrPatternTooBroad 走 400 而不是 500，但审计口径必须一致。
		q := &stubRedisQueryer{err: redisq.ErrPatternTooBroad}
		r := newRouter(stubRedisFactory(q))
		spy := withRedisAuditor(t)
		tok := loginAndGetToken(t, r, "alice", "pw")
		w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 2, "pattern": "user:*"})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
		}
		e := spy.find("redis.failed")
		if e == nil {
			t.Fatalf("pattern 过宽没有 redis.failed 审计，events = %+v", spy.events)
		}
		if e.Detail["pattern"] != "user:*" {
			t.Errorf("detail.pattern = %v, want user:*", e.Detail["pattern"])
		}
	})

	t.Run("结果为 nil", func(t *testing.T) {
		r := newRouter(stubRedisFactory(&stubRedisQueryer{})) // res 与 err 都 nil
		spy := withRedisAuditor(t)
		tok := loginAndGetToken(t, r, "alice", "pw")
		w := postRedis(t, r, tok, map[string]any{"datasource_id": 5, "db": 2, "key": "user:1:name"})
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500, body=%s", w.Code, w.Body.String())
		}
		e := spy.find("redis.failed")
		if e == nil {
			t.Fatalf("nil 结果没有 redis.failed 审计，events = %+v", spy.events)
		}
		if e.Detail["key"] != "user:1:name" {
			t.Errorf("detail.key = %v, want user:1:name", e.Detail["key"])
		}
	})
}

// TestAuditEventCtx_RecoversActorPanic 守住「身份提取 panic 不得冒泡」。
//
// 这条守的是本次重构最容易悄悄丢掉的东西：把落库逻辑抽到 auditActorEventCtx
// 之后，roleOf / ClientIP / UserAgent 三行落到了那个 recover 的**保护范围之外**——
// 一旦 panic 会冒泡到业务 handler（工单审批 / 执行 / 回滚 / 流转都调这里），
// 而这些调用点无一例外是「业务已生效」之后才写审计的，回 500 会让操作人重试，
// 对回滚类工单重试是让语句再跑一遍。
//
// 构造方式：手工 &gin.Context{} 的 engine 为 nil，而 gin 的 ClientIP() 第一行就
// 读 c.engine.TrustedPlatform → nil 指针 panic。
//
// 变异：删掉 auditEventCtx 顶部那段 defer recover → 红（panic 逃出）。
func TestAuditEventCtx_RecoversActorPanic(t *testing.T) {
	spy := withRedisAuditor(t)

	c := &gin.Context{Request: httptest.NewRequest(http.MethodPost, "/api/v1/query/redis", nil)}

	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("身份提取 panic 冒泡到了调用方：%v", r)
			}
		}()
		auditEventCtx(context.Background(), c, 7, "alice", "redis.execute", 5, map[string]any{"key": "user:1"})
	}()

	// 这条路径上事件确实丢了（panic 发生在写库之前），但**不能**让业务 500。
	// 这里只断言不冒泡；「丢一条审计」与「让操作人重试一条回滚」之间的取舍
	// 就是当初把 recover 放在这一层的原因。
	_ = spy
}

// TestRedisPreview_AuditMarksSource 守住工单界面取值的三类审计也写 source。
//
// 与 Query 同类：审计页「来源入口」是 detail->>'source' 精确匹配，缺键 = 两个
// 入口下都不命中。这三条恰恰是「有人在工单界面读了哪个 key」的直接留痕。
//
// 变异：删掉任一处 preview 审计的 "source": "web" → 对应子用例红。
func TestRedisPreview_AuditMarksSource(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	newRouter := func(q redisq.Queryer) *gin.Engine {
		return NewRouter(Deps{
			Issuer:      issuer,
			AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
			Datasource:  &DatasourceHandler{Store: &memDatasources{}},
			Query:       &QueryHandler{},
			Redis:       &RedisHandler{Enforcer: &recordingEnforcer{allowed: true}, Factory: stubRedisFactory(q)},
		})
	}

	t.Run("取值成功", func(t *testing.T) {
		r := newRouter(&stubRedisQueryer{})
		spy := withRedisAuditor(t)
		tok := loginAndGetToken(t, r, "alice", "pw")
		w := postRedisPreview(t, r, tok, map[string]any{"datasource_id": 5, "db": 2, "key": "user:1:name"})
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		e := spy.find("redis.change_preview")
		if e == nil {
			t.Fatalf("没有 redis.change_preview 审计，events = %+v", spy.events)
		}
		if e.Detail["source"] != "web" {
			t.Errorf("detail.source = %v, want web", e.Detail["source"])
		}
	})

	t.Run("无权限", func(t *testing.T) {
		r := NewRouter(Deps{
			Issuer:      issuer,
			AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
			Datasource:  &DatasourceHandler{Store: &memDatasources{}},
			Query:       &QueryHandler{},
			Redis:       &RedisHandler{Enforcer: &recordingEnforcer{allowed: false}, Factory: stubRedisFactory(&stubRedisQueryer{})},
		})
		spy := withRedisAuditor(t)
		tok := loginAndGetToken(t, r, "alice", "pw")
		w := postRedisPreview(t, r, tok, map[string]any{"datasource_id": 5, "db": 2, "key": "user:1:name"})
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
		}
		e := spy.find("redis.change_preview_denied")
		if e == nil {
			t.Fatalf("没有 redis.change_preview_denied 审计，events = %+v", spy.events)
		}
		if e.Detail["source"] != "web" {
			t.Errorf("detail.source = %v, want web", e.Detail["source"])
		}
	})
}

// TestRedisQuery_WebAuditSurvivesRequestCancel 守住「网页客户端断连后审计仍要落」。
//
// 与 MCP 侧的 TestRedisTool_AuditsAfterClientDisconnect 同口径：审计失败是被吞掉的，
// 所以请求 ctx 取消的表现是「查过了、审计一条没落」——同一故障不能因为入口不同
// 就一个留痕一个丢。替身拒绝已取消的 ctx（与 pgx 同语义）。
//
// 变异：把 auditWeb 里的 context.WithoutCancel 去掉 → 红。
func TestRedisQuery_WebAuditSurvivesRequestCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	q := &stubRedisQueryer{res: &redisq.QueryResponse{
		Exact: true,
		Items: []*redisq.KeyValue{{Key: "user:1:name", Type: "string", Value: "alice"}},
	}}
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "pw"}}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Redis:       &RedisHandler{Enforcer: &recordingEnforcer{allowed: true}, Factory: stubRedisFactory(q)},
	})
	spy := withRedisAuditor(t)
	tok := loginAndGetToken(t, r, "alice", "pw")

	// 请求一进来 ctx 就已取消（客户端断连 / 网关超时）。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body, _ := json.Marshal(map[string]any{"datasource_id": 5, "db": 2, "key": "user:1:name"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/query/redis", bytes.NewReader(body)).
		WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if spy.find("redis.execute") == nil {
		t.Fatalf("客户端断连后 redis.execute 审计丢失，events = %+v", spy.events)
	}
}
