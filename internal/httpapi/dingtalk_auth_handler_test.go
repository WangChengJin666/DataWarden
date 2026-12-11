package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	// calls / failAfter 模拟「落库成功但读不回来」：Update 会读两次配置
	// （before / after），第二次失败时走兜底分支。值接收者改不了自身，
	// 所以用指针计数。
	calls     *int
	failAfter int
}

func (f fakeDTSettings) GetSettings(context.Context) (*model.DingTalkLoginSettings, error) {
	if f.calls != nil {
		*f.calls = *f.calls + 1
		if f.failAfter > 0 && *f.calls > f.failAfter {
			return nil, errors.New("read back failed")
		}
	}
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
	// order 与 exchanger 共用一条调用序列，用来验证「state 先于换码被消费」。
	order *[]string
	// newCalls 记 NewState 被调了几次：Config 在客户端工厂返回 nil 时不该白生成
	// 一条 state（/auth/dingtalk/config 是公开无鉴权接口，能循环调用把表撑爆）。
	newCalls int
}

func (f *fakeDTStates) NewState(context.Context) (string, error) {
	f.newCalls++
	if f.newErr != nil {
		return "", f.newErr
	}
	return f.state, nil
}

func (f *fakeDTStates) ConsumeState(_ context.Context, s string) error {
	f.consumed = append(f.consumed, s)
	if f.order != nil {
		*f.order = append(*f.order, "consume")
	}
	return f.consumeErr
}

type fakeDTExchanger struct {
	url      string
	identity *model.DingTalkIdentity
	err      error
	order    *[]string
}

func (f fakeDTExchanger) AuthorizeURL(redirectURI, state string) string {
	return f.url + "?redirect=" + redirectURI + "&state=" + state
}

func (f fakeDTExchanger) ExchangeCode(context.Context, string) (*model.DingTalkIdentity, error) {
	if f.order != nil {
		*f.order = append(*f.order, "exchange")
	}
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
	// 必须按真实类型取：body["token"] == "" 在键缺失时是 nil != ""，恒不成立，
	// 断言会变成永远绿的死代码。
	tok, ok := body["token"].(string)
	if !ok || tok == "" {
		t.Fatalf("响应必须带非空 token，body = %v", body)
	}
	if body["role"] != "developer" {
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
		{"没有 unionId", nil, nil, model.ErrDingTalkUnionIDRequired, http.StatusConflict},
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
			// 403 的守卫必须排在状态码断言**之前**：写在 Fatalf 后面永远执行不到，
			// 等于没有守卫。
			if w.Code == http.StatusForbidden {
				t.Fatal("登录失败绝不能回 403")
			}
			if w.Code != tc.want {
				t.Fatalf("code = %d, want %d (body=%s)", w.Code, tc.want, w.Body.String())
			}
		})
	}
}

// TestDingTalkLogin_ConsumesStateBeforeExchange 守住「state 先消费」。
//
// 变异哨兵：把 handler 里 ConsumeState 挪到 ExchangeCode 之后，这条会红。
// 顺序反了意味着：换一个已经用过的 state 也能走到换码——一次性 state 形同虚设，
// 而攻击者只要拿到任意一个未过期的 state 就能反复重放授权码。
// 只断言「消费了几次」守不住顺序，必须看调用序列。
func TestDingTalkLogin_ConsumesStateBeforeExchange(t *testing.T) {
	var order []string
	st := &fakeDTStates{order: &order}
	h := newLoginHandler(st, fakeDTExchanger{
		identity: &model.DingTalkIdentity{UnionID: "u1", Mobile: "138"},
		order:    &order,
	}, &fakeDTAccounts{res: &store.DingTalkLoginResult{
		UserID: 1, Username: "138", Role: "developer", PasswordSet: true,
	}})
	postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/login",
		map[string]string{"code": "c", "state": "the-state"})
	if len(st.consumed) != 1 || st.consumed[0] != "the-state" {
		t.Fatalf("state 必须被消费一次，实际 %v", st.consumed)
	}
	if len(order) != 2 || order[0] != "consume" || order[1] != "exchange" {
		t.Fatalf("必须先消费 state 再换码，实际调用序列 %v", order)
	}
}

// TestDingTalkLogin_StateRejectedBeforeExchange 守住 state 无效时**一个请求都不发出去**。
//
// 变异哨兵：把 ConsumeState 的错误分支改成继续换码，这条会红——
// 无效 state 仍然会去钉钉换一次授权码。
func TestDingTalkLogin_StateRejectedBeforeExchange(t *testing.T) {
	var order []string
	st := &fakeDTStates{consumeErr: model.ErrOAuthStateInvalid, order: &order}
	h := newLoginHandler(st, fakeDTExchanger{
		identity: &model.DingTalkIdentity{UnionID: "u1", Mobile: "138"},
		order:    &order,
	}, &fakeDTAccounts{res: &store.DingTalkLoginResult{
		UserID: 1, Username: "138", Role: "developer", PasswordSet: true,
	}})
	w := postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/login",
		map[string]string{"code": "c", "state": "bad"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", w.Code)
	}
	if len(order) != 1 || order[0] != "consume" {
		t.Fatalf("state 无效时不应换码，实际调用序列 %v", order)
	}
}

// TestDingTalkLogin_NotEnabled 守住「配置不可用时回 409 而不是 403/500」。
//
// 变异哨兵：把这里的 409 改成 403，前端会 clearSession() 跳登录页，
// 用户看到的是「刚扫码就被踢出去」；改成 500 则会把「没开这个功能」
// 报成服务端故障。
func TestDingTalkLogin_NotEnabled(t *testing.T) {
	h := &DingTalkAuthHandler{
		Settings: fakeDTSettings{cfg: model.DingTalkLoginSettings{}}, // 未启用
		States:   &fakeDTStates{},
		Accounts: &fakeDTAccounts{},
		Issuer:   auth.NewTokenIssuer("secret", time.Hour),
		NewClient: func(string, string) DingTalkExchanger {
			return fakeDTExchanger{identity: &model.DingTalkIdentity{UnionID: "u1", Mobile: "138"}}
		},
	}
	st := &fakeDTStates{}
	h.States = st
	w := postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/login",
		map[string]string{"code": "c", "state": "s"})
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	// 未启用时连一次性 state 都不该消费：它是一次性的，白白烧掉
	// 只会让「刷新二维码」这条路也一起失效。
	if len(st.consumed) != 0 {
		t.Fatalf("未启用时不该消费一次性 state：%v", st.consumed)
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
// 变异哨兵：让替身返回 true（等价于 store 去掉了 `password_hash = 哨兵` 条件），
// 这条会红。真实 store 的 WHERE 条件另有 store 层的用例守；这里守的是
// 「命中 0 行必须翻成 409，而不是当成成功」。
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

// TestDingTalkLogin_NewClientNotWired 守住「配置可用但客户端工厂没装配」这条独立路径。
//
// 与 TestDingTalkLogin_NotEnabled 分开：那条覆盖 `!cfg.Active()`，这条覆盖
// `h.NewClient == nil`。共用一条的话，删掉其中一个条件另一条仍然绿。
//
// 状态码必须是 **503 而不是 409**：装配缺失是「功能暂时不可用」，混进「未启用」
// 里会让管理员去查钉钉后台，而不是查装配。（500 也曾用过，但那会把「装配缺失」
// 与「这次请求处理失败」混在同一档里，运维按 5xx 分档时分不出来。）
func TestDingTalkLogin_NewClientNotWired(t *testing.T) {
	st := &fakeDTStates{}
	h := &DingTalkAuthHandler{
		Settings:  fakeDTSettings{cfg: activeDTSettings()}, // 配置完全可用
		States:    st,
		Accounts:  &fakeDTAccounts{},
		Issuer:    auth.NewTokenIssuer("secret", time.Hour),
		NewClient: nil, // 唯独没装配
	}
	w := postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/login",
		map[string]string{"code": "c", "state": "s"})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if len(st.consumed) != 0 {
		t.Fatalf("装配缺失时不该消费一次性 state：%v", st.consumed)
	}
}

// TestDingTalkConfig_ClientFactoryReturnsNil 守住「工厂返回 nil 接口」这条独立路径。
//
// 与 `h.NewClient == nil` 分开：那是「没装配工厂」，这是「工厂装配了但返回 nil」。
// 不判空就是登录页照常显示二维码、扫完必然失败，而配置页一切正常——
// 没人知道该去看装配。
//
// 变异哨兵：把 Config 里的 `if client == nil` 去掉，这条会因为 panic / 500 之外
// 的形态而红；`newCalls` 那条则钉住「判空要在生成 state **之前**」。
func TestDingTalkConfig_ClientFactoryReturnsNil(t *testing.T) {
	st := &fakeDTStates{state: "s"}
	h := &DingTalkAuthHandler{
		Settings:  fakeDTSettings{cfg: activeDTSettings()},
		States:    st,
		Issuer:    auth.NewTokenIssuer("secret", time.Hour),
		NewClient: func(string, string) DingTalkExchanger { return nil },
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/dingtalk/config", nil)
	w := httptest.NewRecorder()
	newDTRouter(h, false).ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if st.newCalls != 0 {
		t.Fatalf("客户端都拼不出来，就不该白生成一次性 state：newCalls=%d", st.newCalls)
	}
}

// TestDingTalkLogin_ClientFactoryReturnsNil 守住 Login 侧同一处判空。
//
// 变异哨兵：把 Login 里的 `if client == nil` 去掉，nil 接口上的方法调用会 panic。
func TestDingTalkLogin_ClientFactoryReturnsNil(t *testing.T) {
	st := &fakeDTStates{}
	h := &DingTalkAuthHandler{
		Settings:  fakeDTSettings{cfg: activeDTSettings()},
		States:    st,
		Accounts:  &fakeDTAccounts{},
		Issuer:    auth.NewTokenIssuer("secret", time.Hour),
		NewClient: func(string, string) DingTalkExchanger { return nil },
	}
	w := postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/login",
		map[string]string{"code": "c", "state": "s"})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	// 客户端构造已经提到 ConsumeState 之前：判空失败时**不该白烧一次性 state**。
	if len(st.consumed) != 0 {
		t.Fatalf("客户端拼不出来时不该消费一次性 state：%v", st.consumed)
	}
}

// TestDingTalkLogin_TypedNilClient 守住 Login 侧对「带类型的 nil 指针」的判空。
//
// 与 Config 侧那条对称：Login 是公开接口，工厂返回 `(*impl)(nil)` 时接口里带着
// 类型信息，`client == nil` 判不出来，随后调用方法会 panic——被 gin.Recovery
// 兜成 500，但那条**一次性 state 已经被烧掉了**，用户刷新二维码也没用。
//
// 变异哨兵：把 Login 里的 isNilExchanger 换回 `client == nil`，这条会红
// （newDTRouter 用的是 gin.New()，没有 Recovery，变异后直接 panic）。
func TestDingTalkLogin_TypedNilClient(t *testing.T) {
	st := &fakeDTStates{}
	h := &DingTalkAuthHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		States:   st,
		Accounts: &fakeDTAccounts{},
		Issuer:   auth.NewTokenIssuer("secret", time.Hour),
		NewClient: func(string, string) DingTalkExchanger {
			var p *fakeDTExchanger
			return p
		},
	}
	w := postDingTalkJSON(t, newDTRouter(h, false), "/api/v1/auth/dingtalk/login",
		map[string]string{"code": "c", "state": "s"})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if len(st.consumed) != 0 {
		t.Fatalf("客户端拼不出来时不该消费一次性 state：%v", st.consumed)
	}
}

// TestDingTalkConfig_NewClientNotWired 守住 Config 侧「工厂没装配」这条独立路径。
//
// 与 Login 侧同口径：装配缺失一律 503。回 200 {enabled:false} 会让登录页安静地
// 不渲染二维码，管理员以为是自己没配好，去配置页反复检查，而真正的原因在装配里。
//
// 变异哨兵：把 Config 里 `h.NewClient == nil` 那个分支去掉，这条会因为拿到 200 而红。
func TestDingTalkConfig_NewClientNotWired(t *testing.T) {
	st := &fakeDTStates{state: "s"}
	h := &DingTalkAuthHandler{
		Settings:  fakeDTSettings{cfg: activeDTSettings()},
		States:    st,
		Issuer:    auth.NewTokenIssuer("secret", time.Hour),
		NewClient: nil,
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/dingtalk/config", nil)
	w := httptest.NewRecorder()
	newDTRouter(h, false).ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if st.newCalls != 0 {
		t.Fatalf("装配缺失时不该生成一次性 state：newCalls=%d", st.newCalls)
	}
}

// TestDingTalkConfig_TypedNilClient 守住「带类型的 nil 指针」。
//
// `client == nil` 只对**接口本身**为 nil 成立；工厂返回 `(*impl)(nil)` 时接口里带着
// 类型信息，比较结果是非 nil，随后调用方法会 panic——被 gin.Recovery 兜成 500，
// 但那条一次性 state 已经白烧了。newDTRouter 用的是 gin.New()（没有 Recovery），
// 所以变异后这里会直接 panic 而不是静默通过。
//
// 变异哨兵：把 Config 里的 isNilExchanger 换回 `client == nil`，这条会红。
func TestDingTalkConfig_TypedNilClient(t *testing.T) {
	st := &fakeDTStates{state: "s"}
	h := &DingTalkAuthHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		States:   st,
		Issuer:   auth.NewTokenIssuer("secret", time.Hour),
		NewClient: func(string, string) DingTalkExchanger {
			var p *fakeDTExchanger
			return p
		},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/dingtalk/config", nil)
	w := httptest.NewRecorder()
	newDTRouter(h, false).ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if st.newCalls != 0 {
		t.Fatalf("客户端拼不出来就不该白生成一次性 state：newCalls=%d", st.newCalls)
	}
}
