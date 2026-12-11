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
	"github.com/opensourceprj/datawarden/internal/dingtalk"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

type fakeDTSettings struct {
	cfg model.DingTalkLoginSettings
	err error
}

func (f fakeDTSettings) GetSettings(context.Context) (*model.DingTalkLoginSettings, error) {
	if f.err != nil {
		return nil, f.err
	}
	c := f.cfg
	return &c, nil
}

type fakeDTStates struct {
	state      string
	newErr     error
	consumeErr error
	consumed   []string
}

func (f *fakeDTStates) NewState(context.Context) (string, error) {
	if f.newErr != nil {
		return "", f.newErr
	}
	return f.state, nil
}

func (f *fakeDTStates) ConsumeState(_ context.Context, s string) error {
	f.consumed = append(f.consumed, s)
	return f.consumeErr
}

type fakeDTExchanger struct {
	url      string
	identity *model.DingTalkIdentity
	err      error
}

func (f fakeDTExchanger) AuthorizeURL(redirectURI, state string) string {
	return f.url + "?redirect=" + redirectURI + "&state=" + state
}

func (f fakeDTExchanger) ExchangeCode(context.Context, string) (*model.DingTalkIdentity, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.identity, nil
}

type fakeDTAccounts struct {
	res    *store.DingTalkLoginResult
	err    error
	setOK  bool
	setErr error
	setHit bool
}

func (f *fakeDTAccounts) ResolveLogin(context.Context, model.DingTalkIdentity) (*store.DingTalkLoginResult, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.res, nil
}

func (f *fakeDTAccounts) SetInitialPassword(context.Context, int64, string) (bool, error) {
	f.setHit = true
	return f.setOK, f.setErr
}

func activeDTSettings() model.DingTalkLoginSettings {
	return model.DingTalkLoginSettings{
		Enabled: true, AppKey: "key", AppSecret: "SUPER-SECRET",
		RedirectURI: "https://dw.example.com/login/dingtalk/callback",
	}
}

// newDTRouter 搭一个只挂钉钉登录接口的引擎。
func newDTRouter(h *DingTalkAuthHandler, authed bool) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/v1/auth/dingtalk/config", h.Config)
	r.POST("/api/v1/auth/dingtalk/login", h.Login)
	g := r.Group("/api/v1")
	if authed {
		g.Use(func(c *gin.Context) {
			c.Set(ctxUserID, int64(7))
			c.Set(ctxUsername, "13800000000")
			c.Set(ctxRole, "developer")
			c.Next()
		})
	}
	g.POST("/auth/dingtalk/password", h.SetPassword)
	return r
}

func postDingTalkJSON(t *testing.T, r *gin.Engine, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestDingTalkConfig_DisabledReturnsOnlyFalse 守住「未启用时不渲染二维码」。
func TestDingTalkConfig_DisabledReturnsOnlyFalse(t *testing.T) {
	h := &DingTalkAuthHandler{
		Settings: fakeDTSettings{cfg: model.DingTalkLoginSettings{}},
		States:   &fakeDTStates{state: "s"},
		Issuer:   auth.NewTokenIssuer("secret", time.Hour),
		NewClient: func(string, string) DingTalkExchanger {
			return fakeDTExchanger{url: "https://login.example.com/auth"}
		},
	}
	r := newDTRouter(h, false)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/dingtalk/config", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("code = %d", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["enabled"] != false {
		t.Fatalf("enabled = %v", body["enabled"])
	}
	if _, ok := body["authorize_url"]; ok {
		t.Error("未启用时不应返回授权地址")
	}
	if _, ok := body["state"]; ok {
		t.Error("未启用时不应生成 state")
	}
}

// TestDingTalkConfig_EnabledNeverLeaksSecret 守住凭据不出接口。
//
// 变异哨兵：把 app_secret 拼进响应，这条会红。
func TestDingTalkConfig_EnabledNeverLeaksSecret(t *testing.T) {
	h := &DingTalkAuthHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		States:   &fakeDTStates{state: "state-1"},
		Issuer:   auth.NewTokenIssuer("secret", time.Hour),
		NewClient: func(appKey, appSecret string) DingTalkExchanger {
			if appKey != "key" || appSecret != "SUPER-SECRET" {
				t.Errorf("客户端应拿到库里的凭据，实际 key=%q", appKey)
			}
			return fakeDTExchanger{url: "https://login.example.com/auth"}
		},
	}
	r := newDTRouter(h, false)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/dingtalk/config", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("code = %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "SUPER-SECRET") {
		t.Fatalf("响应泄露了 app_secret：%s", w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["state"] != "state-1" || body["enabled"] != true {
		t.Fatalf("body = %v", body)
	}
}

func newLoginHandler(st *fakeDTStates, ex DingTalkExchanger, acc *fakeDTAccounts) *DingTalkAuthHandler {
	return &DingTalkAuthHandler{
		Settings:  fakeDTSettings{cfg: activeDTSettings()},
		States:    st,
		Accounts:  acc,
		Issuer:    auth.NewTokenIssuer("secret", time.Hour),
		NewClient: func(string, string) DingTalkExchanger { return ex },
	}
}

// TestDingTalkLogin_Success 守住成功路径与 need_set_password。
func TestDingTalkLogin_Success(t *testing.T) {
	acc := &fakeDTAccounts{res: &store.DingTalkLoginResult{
		UserID: 7, Username: "13800000000", Role: "developer", Created: true, PasswordSet: false,
	}}
	h := newLoginHandler(&fakeDTStates{}, fakeDTExchanger{
		identity: &model.DingTalkIdentity{UnionID: "u1", Mobile: "13800000000"},
	}, acc)
	w := postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/login",
		map[string]string{"code": "c", "state": "s"})

	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["token"] == "" || body["role"] != "developer" {
		t.Fatalf("body = %v", body)
	}
	if body["need_set_password"] != true {
		t.Fatalf("新建账号必须引导设置密码，body = %v", body)
	}
	// 变异哨兵：删掉响应里的 username，前端 setSession 拿不到身份，
	// 菜单会坍缩成只有「日常查询」——这是纯前端症状，后端不报错。
	if body["username"] != "13800000000" {
		t.Fatalf("响应必须带 username（扫码登录用户没输过用户名），body = %v", body)
	}
}

// TestDingTalkLogin_ErrorCodes 守住每个分支的状态码，且**绝不出现 403**。
//
// 变异哨兵：把任一分支改成 403，前端会 clearSession() 跳登录页，
// 用户看到的是「刚扫码就被踢出去」。
func TestDingTalkLogin_ErrorCodes(t *testing.T) {
	cases := []struct {
		name     string
		consume  error
		exchange error
		resolve  error
		want     int
	}{
		{"state 无效", model.ErrOAuthStateInvalid, nil, nil, http.StatusBadRequest},
		{"钉钉拒绝", nil, dingtalk.ErrRejected, nil, http.StatusUnauthorized},
		{"钉钉不可用", nil, dingtalk.ErrUnavailable, nil, http.StatusBadGateway},
		{"钉钉响应异常", nil, dingtalk.ErrBadResponse, nil, http.StatusBadGateway},
		{"没有手机号", nil, nil, model.ErrDingTalkMobileRequired, http.StatusConflict},
		{"手机号已绑别人", nil, nil, model.ErrDingTalkMobileBoundToOther, http.StatusConflict},
		{"账号已停用", nil, nil, model.ErrLoginAccountInactive, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := fakeDTExchanger{identity: &model.DingTalkIdentity{UnionID: "u1", Mobile: "138"}}
			if tc.exchange != nil {
				ex.err = tc.exchange
			}
			h := newLoginHandler(&fakeDTStates{consumeErr: tc.consume}, ex,
				&fakeDTAccounts{err: tc.resolve})
			w := postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/login",
				map[string]string{"code": "c", "state": "s"})
			if w.Code != tc.want {
				t.Fatalf("code = %d, want %d (body=%s)", w.Code, tc.want, w.Body.String())
			}
			if w.Code == http.StatusForbidden {
				t.Fatal("登录失败绝不能回 403")
			}
		})
	}
}

// TestDingTalkLogin_ConsumesStateBeforeExchange 守住「state 先消费」。
func TestDingTalkLogin_ConsumesStateBeforeExchange(t *testing.T) {
	st := &fakeDTStates{}
	h := newLoginHandler(st, fakeDTExchanger{
		identity: &model.DingTalkIdentity{UnionID: "u1", Mobile: "138"},
	}, &fakeDTAccounts{res: &store.DingTalkLoginResult{
		UserID: 1, Username: "138", Role: "developer", PasswordSet: true,
	}})
	postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/login",
		map[string]string{"code": "c", "state": "the-state"})
	if len(st.consumed) != 1 || st.consumed[0] != "the-state" {
		t.Fatalf("state 必须被消费一次，实际 %v", st.consumed)
	}
}

// TestDingTalkSetPassword_RequiresIdentity 守住没 JWT 不能设密码。
func TestDingTalkSetPassword_RequiresIdentity(t *testing.T) {
	acc := &fakeDTAccounts{setOK: true}
	h := newLoginHandler(&fakeDTStates{}, fakeDTExchanger{}, acc)
	w := postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/password",
		map[string]string{"new_password": "P@ssw0rd!"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d", w.Code)
	}
	if acc.setHit {
		t.Fatal("未鉴权时不能触碰账号")
	}
}

// TestDingTalkSetPassword_RejectsWhenAlreadySet 守住它不是改密后门。
//
// 变异哨兵：把 store 的哨兵条件去掉（返回 true），这条会红。
func TestDingTalkSetPassword_RejectsWhenAlreadySet(t *testing.T) {
	acc := &fakeDTAccounts{setOK: false}
	h := newLoginHandler(&fakeDTStates{}, fakeDTExchanger{}, acc)
	w := postDingTalkJSON(t, newDTRouter(h, true), "/api/v1/auth/dingtalk/password",
		map[string]string{"new_password": "P@ssw0rd!"})
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
}

// TestDingTalkSetPassword_RejectsWeakPassword 守住长度校验在哈希之前。
func TestDingTalkSetPassword_RejectsWeakPassword(t *testing.T) {
	acc := &fakeDTAccounts{setOK: true}
	h := newLoginHandler(&fakeDTStates{}, fakeDTExchanger{}, acc)
	w := postDingTalkJSON(t, newDTRouter(h, true), "/api/v1/auth/dingtalk/password",
		map[string]string{"new_password": "123"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", w.Code)
	}
	if acc.setHit {
		t.Fatal("弱密码不应写库")
	}
}

// sentinelUsers 让密码登录拿到一个哨兵哈希。
type sentinelUsers struct{}

func (sentinelUsers) FindByUsername(context.Context, string) (int64, string, string, error) {
	return 1, auth.PasswordNotSetSentinel, "developer", nil
}

// TestPasswordLogin_RejectsAccountWithoutPassword 守住「未设密码的账号
// 用密码登录必须失败并给出可执行提示」。
//
// 变异哨兵：去掉 auth.IsPasswordSet 判断，用户会看到「密码错误」
// 并对着一个他从没设过的密码反复重试。
func TestPasswordLogin_RejectsAccountWithoutPassword(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &AuthHandler{Users: sentinelUsers{}, Issuer: auth.NewTokenIssuer("secret", time.Hour)}
	r := gin.New()
	r.POST("/api/v1/login", h.Login)

	w := postDingTalkJSON(t, r, "/api/v1/login", map[string]string{
		"username": "13800000000", "password": "anything",
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401", w.Code)
	}
	if !strings.Contains(w.Body.String(), "未设置密码") {
		t.Fatalf("必须提示未设置密码，实际 %s", w.Body.String())
	}
}
