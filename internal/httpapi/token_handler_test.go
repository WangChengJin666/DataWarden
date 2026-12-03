package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	appmodel "github.com/opensourceprj/datawarden/internal/model"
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
	req := httptest.NewRequest(http.MethodPost, "/api/v1/login", body)
	req.Header.Set("Content-Type", "application/json")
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

func TestToken_RevokeOthersIs404(t *testing.T) {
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

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tokens/"+itoaInt64(id)+"/revoke", nil)
	req.Header.Set("Authorization", "Bearer "+jwt)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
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
