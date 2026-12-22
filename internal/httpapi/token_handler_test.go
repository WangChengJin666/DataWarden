package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	appmcp "github.com/opensourceprj/datawarden/internal/mcp"
	appmodel "github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// buildRouterWithTokens 构造带令牌接口的路由。
func buildRouterWithTokens(t *testing.T) (*gin.Engine, *memTokens) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	tokens := newMemTokens()
	users := &memUsers{passwords: map[string]string{"alice": "correct"}}
	return NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: users, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Token:       &TokenHandler{Store: tokens, Users: users},
	}), tokens
}

func loginAsAlice(t *testing.T, r *gin.Engine) string {
	t.Helper()
	body := bytes.NewBufferString(`{"username":"alice","password":"correct"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login status = %d", w.Code)
	}
	var resp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return resp.Token
}

func TestToken_CreateRequiresPassword(t *testing.T) {
	r, _ := buildRouterWithTokens(t)
	jwt := loginAsAlice(t, r)

	body := bytes.NewBufferString(`{"name":"我的客户端","password":"wrong"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tokens", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	// 必须是 400：401 会让前端拦截器把用户踢回登录页
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
	}
}

func TestToken_CreateReturnsPlaintextOnce(t *testing.T) {
	r, _ := buildRouterWithTokens(t)
	jwt := loginAsAlice(t, r)

	body := bytes.NewBufferString(`{"name":"我的客户端","password":"correct"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tokens", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var created struct {
		ID    int64  `json:"id"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.ID == 0 || created.Token == "" {
		t.Fatalf("response missing id/token: %s", w.Body.String())
	}
	if _, ok := auth.ParseAccessToken(created.Token); !ok {
		t.Errorf("issued token does not parse: %q", created.Token)
	}

	// 列表里绝不能出现明文或哈希
	req = httptest.NewRequest(http.MethodGet, "/api/v1/tokens/mine", nil)
	req.Header.Set("Authorization", "Bearer "+jwt)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d", w.Code)
	}
	if bytes.Contains(w.Body.Bytes(), []byte(created.Token)) {
		t.Error("list response leaked the plaintext token")
	}
	if bytes.Contains(w.Body.Bytes(), []byte("token_hash")) {
		t.Error("list response leaked the hash")
	}
}

func TestToken_DeleteOthersIs404(t *testing.T) {
	r, tokens := buildRouterWithTokens(t)
	jwt := loginAsAlice(t, r)
	// 造一条属于别人（user 99）的令牌
	other := &appmodel.AccessToken{
		UserID: 99, Name: "别人的", Prefix: "abcdefgh", ExpiresAt: time.Now().Add(time.Hour),
	}
	id, err := tokens.Create(context.Background(), other, "deadbeef")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/tokens/"+itoaInt64(id), nil)
	req.Header.Set("Authorization", "Bearer "+jwt)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

// TestToken_AdminListAllCarriesOwner 守住「全平台列表每行自带归属人」。
//
// 变异哨兵：把 handler 里行内的 username / display_name 去掉（退回并列 map 或只回 items），
// 本用例会红。前端曾因只取 items、丢掉并列的 usernames 而把归属人显示成 `#<user_id>`。
func TestToken_AdminListAllCarriesOwner(t *testing.T) {
	r, tokens := buildRouterAsSuperAdmin(t)
	jwt := loginAs(t, r, "root")
	if _, err := tokens.Create(context.Background(), &appmodel.AccessToken{
		UserID: 7, Name: "别人的", Prefix: "abcdefgh", ExpiresAt: time.Now().Add(time.Hour),
	}, "h"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tokens.owners[7] = appmodel.TokenOwner{Username: "13800000000", DisplayName: "张三"}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/tokens", nil)
	req.Header.Set("Authorization", "Bearer "+jwt)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		Items []struct {
			UserID      int64  `json:"user_id"`
			Username    string `json:"username"`
			DisplayName string `json:"display_name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v, body=%s", err, w.Body.String())
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1, body=%s", len(resp.Items), w.Body.String())
	}
	got := resp.Items[0]
	if got.UserID != 7 {
		t.Errorf("user_id = %d, want 7", got.UserID)
	}
	if got.Username != "13800000000" {
		t.Errorf("username = %q, want 13800000000", got.Username)
	}
	if got.DisplayName != "张三" {
		t.Errorf("display_name = %q, want 张三", got.DisplayName)
	}
}

func TestToken_ListAllRequiresSuperAdmin(t *testing.T) {
	r, _ := buildRouterWithTokens(t)
	jwt := loginAsAlice(t, r) // alice 是 developer
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/tokens", nil)
	req.Header.Set("Authorization", "Bearer "+jwt)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
}

// TestToken_EndToEnd_IssuedTokenAuthenticates 是最该有的那条用例，原来却没有：
// 建一条令牌 → 拿它的明文去调受令牌保护的端点，必须成功。
//
// 为什么重要：令牌的「生成」与「解析」是两个函数，只要它们有一处不对称
// （曾经就是因为 base64url 的 `_` 被当成分隔符，约 1/4 的令牌自己验不过），
// 单看生成测试和存储测试都会绿——只有真的拿新令牌打一次接口才会暴露。
func TestToken_EndToEnd_IssuedTokenAuthenticates(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	users := &memUsers{passwords: map[string]string{"alice": "correct"}}
	tokenStore := newMemTokens()

	// 用一个「按哈希查库」的替身，它认识 memTokens 里存的哈希
	lookup := &hashAwareLookup{store: tokenStore}

	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: users, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Token:       &TokenHandler{Store: tokenStore, Users: users},
		TokenAuth:   &auth.TokenAuthenticator{Lookup: lookup},
		MCP:         &MCPHandler{Server: appmcp.New(appmcp.Deps{}, 0)},
	})

	// 1) 登录拿 JWT
	body := bytes.NewBufferString(`{"username":"alice","password":"correct"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login status = %d", w.Code)
	}
	var lr struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &lr)

	// 2) 用 JWT 建一条访问令牌
	body = bytes.NewBufferString(`{"name":"e2e","password":"correct"}`)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/tokens", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+lr.Token)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create token status = %d, body=%s", w.Code, w.Body.String())
	}
	var created struct {
		ID    int64  `json:"id"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)

	// 3) 拿明文令牌打 MCP：必须过鉴权（不是 401）
	req = httptest.NewRequest(http.MethodPost, "/api/v1/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+created.Token)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code == http.StatusUnauthorized {
		t.Fatalf("freshly issued token was rejected by the MCP endpoint: %s", w.Body.String())
	}
	if w.Code != http.StatusOK {
		t.Fatalf("mcp status = %d, body=%s", w.Code, w.Body.String())
	}

	// 4) 删除后再打一次，必须 401（删除即时生效）
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/tokens/"+itoaInt64(created.ID), nil)
	req.Header.Set("Authorization", "Bearer "+lr.Token)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, body=%s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+created.Token)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("deleted token still works: status = %d", w.Code)
	}
}

// buildRouterAsSuperAdmin 构造一个「当前登录人是超管」的路由。
//
// 与 buildRouterWithTokens 的区别只在 memUsers.role：超管中间件与 handler 内的
// requireSuperAdmin 都读 JWT 里的 role，所以只要签发时是 superadmin 即可。
func buildRouterAsSuperAdmin(t *testing.T) (*gin.Engine, *memTokens) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	tokens := newMemTokens()
	users := &memUsers{
		passwords: map[string]string{"root": "correct"},
		role:      string(appmodel.RoleSuperAdmin),
	}
	return NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: users, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Token:       &TokenHandler{Store: tokens, Users: users},
	}), tokens
}

func loginAs(t *testing.T, r *gin.Engine, username string) string {
	t.Helper()
	body := bytes.NewBufferString(`{"username":"` + username + `","password":"correct"}`)
	req := newLoginRequest(t, body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login %s status = %d, body=%s", username, w.Code, w.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return resp.Token
}

// TestToken_AdminDisableBlocksAuthentication 是「禁用」这个功能的核心用例：
// 禁用之后拿原令牌打受保护的端点必须 401。
//
// 只测「接口返回 200」是不够的——setDisabled 写错列、或 FindActiveByHash
// 漏判 disabled_at，接口都会 happily 回 200，而客户端照样能查生产库。
func TestToken_AdminDisableBlocksAuthentication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	users := &memUsers{passwords: map[string]string{"root": "correct"},
		role: string(appmodel.RoleSuperAdmin)}
	tokenStore := newMemTokens()
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: users, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Token:       &TokenHandler{Store: tokenStore, Users: users},
		TokenAuth:   &auth.TokenAuthenticator{Lookup: &hashAwareLookup{store: tokenStore}},
		MCP:         &MCPHandler{Server: appmcp.New(appmcp.Deps{}, 0)},
	})
	jwt := loginAs(t, r, "root")

	// 超管自己没有密码校验之外的限制，直接建一条
	body := bytes.NewBufferString(`{"name":"外挂脚本","password":"correct"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tokens", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body=%s", w.Code, w.Body.String())
	}
	var created struct {
		ID    int64  `json:"id"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)

	mcpCall := func() int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+created.Token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := mcpCall(); code != http.StatusOK {
		t.Fatalf("baseline mcp status = %d", code)
	}

	// 禁用
	body = bytes.NewBufferString(`{"disabled":true}`)
	req = httptest.NewRequest(http.MethodPost,
		"/api/v1/admin/tokens/"+itoaInt64(created.ID)+"/disable", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("disable status = %d, body=%s", w.Code, w.Body.String())
	}
	if code := mcpCall(); code != http.StatusUnauthorized {
		t.Fatalf("disabled token still works: status = %d", code)
	}

	// 列表里必须能看到「被禁用了」，否则本人会以为是配置坏了
	req = httptest.NewRequest(http.MethodGet, "/api/v1/tokens/mine", nil)
	req.Header.Set("Authorization", "Bearer "+jwt)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if !bytes.Contains(w.Body.Bytes(), []byte(`"disabled_at":"`)) {
		t.Errorf("list does not expose disabled_at: %s", w.Body.String())
	}

	// 再启用，令牌恢复可用
	body = bytes.NewBufferString(`{"disabled":false}`)
	req = httptest.NewRequest(http.MethodPost,
		"/api/v1/admin/tokens/"+itoaInt64(created.ID)+"/disable", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("enable status = %d", w.Code)
	}
	if code := mcpCall(); code != http.StatusOK {
		t.Fatalf("re-enabled token rejected: status = %d", code)
	}
}

// TestToken_AdminDisableRequiresExplicitFlag 守住「缺字段被当成启用」这个坑：
// 一次误发的 {} 不能把管理员刚做的禁用悄悄解除。
func TestToken_AdminDisableRequiresExplicitFlag(t *testing.T) {
	r, tokens := buildRouterAsSuperAdmin(t)
	jwt := loginAs(t, r, "root")
	id, err := tokens.Create(context.Background(), &appmodel.AccessToken{
		UserID: 7, Name: "别人的", Prefix: "abcdefgh", ExpiresAt: time.Now().Add(time.Hour),
	}, "h")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := tokens.SetDisabled(context.Background(), id, true); err != nil {
		t.Fatalf("seed disable: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/admin/tokens/"+itoaInt64(id)+"/disable", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (missing disabled must not mean enable)", w.Code)
	}
	if tok, _ := tokens.Get(context.Background(), id, 0); tok == nil || tok.DisabledAt == nil {
		t.Error("token was silently re-enabled by a malformed request")
	}
}

// TestToken_AdminCanDeleteAnyToken 覆盖「管理员删除别人的令牌」。
func TestToken_AdminCanDeleteAnyToken(t *testing.T) {
	r, tokens := buildRouterAsSuperAdmin(t)
	jwt := loginAs(t, r, "root")
	id, err := tokens.Create(context.Background(), &appmodel.AccessToken{
		UserID: 7, Name: "别人的", Prefix: "abcdefgh", ExpiresAt: time.Now().Add(time.Hour),
	}, "h")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/tokens/"+itoaInt64(id), nil)
	req.Header.Set("Authorization", "Bearer "+jwt)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	if _, err := tokens.Get(context.Background(), id, 0); err != store.ErrTokenNotFound {
		t.Fatalf("token still exists after admin delete: %v", err)
	}
	// 行真的没了，再删一次只能 404
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("re-delete status = %d, want 404", w.Code)
	}
}

// TestToken_AdminEndpointsRequireSuperAdmin 守住新增的两个管理接口的鉴权：
// 开发者拿到别人的 token id 也不能禁用或删除。
func TestToken_AdminEndpointsRequireSuperAdmin(t *testing.T) {
	r, tokens := buildRouterWithTokens(t)
	jwt := loginAsAlice(t, r) // alice 是 developer
	id, err := tokens.Create(context.Background(), &appmodel.AccessToken{
		UserID: 99, Name: "别人的", Prefix: "abcdefgh", ExpiresAt: time.Now().Add(time.Hour),
	}, "h")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"disable", http.MethodPost, "/api/v1/admin/tokens/" + itoaInt64(id) + "/disable", `{"disabled":true}`},
		{"delete", http.MethodDelete, "/api/v1/admin/tokens/" + itoaInt64(id), ""},
	} {
		var rd *strings.Reader
		if tc.body != "" {
			rd = strings.NewReader(tc.body)
		} else {
			rd = strings.NewReader("")
		}
		req := httptest.NewRequest(tc.method, tc.path, rd)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwt)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", tc.name, w.Code)
		}
	}
	if tok, _ := tokens.Get(context.Background(), id, 0); tok == nil || tok.DisabledAt != nil {
		t.Error("developer managed to modify someone else's token")
	}
}

// hashAwareLookup 按哈希在 memTokens 里查令牌，行为对齐 store.FindActiveByHash
// 的三个条件（未撤销/未禁用 / 未过期 / 用户 active —— 测试里用户恒 active）。
type hashAwareLookup struct {
	store *memTokens
}

func (h *hashAwareLookup) FindActiveByHash(_ context.Context, hash string) (int64, int64, string, string, error) {
	now := time.Now()
	for id, stored := range h.store.hash {
		if stored != hash {
			continue
		}
		tok := h.store.rows[id]
		if tok == nil || !tok.Active(now) {
			return 0, 0, "", "", nil
		}
		return tok.ID, tok.UserID, "alice", string(appmodel.RoleDeveloper), nil
	}
	return 0, 0, "", "", nil
}

func (h *hashAwareLookup) TouchLastUsed(_ context.Context, _ int64, _ time.Duration) error {
	return nil
}
