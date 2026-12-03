package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/notify"
)

// memNotifyStore 是通知配置的内存存储，语义与 store.NotifySettingsStore 一致：
// **Webhook / Secret 为空表示不修改**。替身如果实现成「整体覆盖」，
// 就测不出「改一下对外地址会不会把凭据抹掉」这条最容易踩的规则。
type memNotifyStore struct {
	mu sync.Mutex
	s  model.NotifySettings
}

func newMemNotifyStore() *memNotifyStore {
	return &memNotifyStore{}
}

func (m *memNotifyStore) Get(context.Context) (*model.NotifySettings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := m.s
	return &cp, nil
}

func (m *memNotifyStore) Update(_ context.Context, cfg *model.NotifySettings, by int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.s.Enabled = cfg.Enabled
	m.s.BaseURL = cfg.BaseURL
	if cfg.Webhook != "" {
		m.s.Webhook = cfg.Webhook
	}
	if cfg.Secret != "" {
		m.s.Secret = cfg.Secret
	}
	m.s.UpdatedBy = &by
	return nil
}

func (m *memNotifyStore) ClearCredentials(_ context.Context, _ int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.s.Webhook = ""
	m.s.Secret = ""
	m.s.Enabled = false
	return nil
}

func (m *memNotifyStore) snapshot() model.NotifySettings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.s
}

// notifyConfigFixture 用**真实的 NewRouter** 装配，并带一个真实签发的令牌。
//
// 刻意不复用「自己 gin.New() 再挂三条路由」的写法：那样 router.go 里漏注册、
// 前缀挂错、中间件顺序调乱，这组测试依然全绿。测试要守住的是「上线后的
// 真实链路」——包括 `/api/v1` 前缀、AuthMiddleware 与 requireSuperAdminMiddleware。
func notifyConfigFixture(t *testing.T, role model.Role) (*gin.Engine, *memNotifyStore, *notify.Hub) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := newMemNotifyStore()
	hub := notify.NewHub()
	t.Cleanup(hub.Close)

	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:       issuer,
		AuthHandler:  &AuthHandler{Users: &changeUsers{passwords: map[string]string{"admin": "pw"}, role: string(role)}, Issuer: issuer},
		NotifyConfig: &NotifyConfigHandler{Store: store, Hub: hub},
	})
	// 带一个真实令牌：角色由 changeUsers 决定，与生产路径完全一致
	// （不是伪造 context 跳过中间件——那样会绕开角色中间件本身）。
	token := loginAndGetToken(t, r, "admin", "pw")
	return withToken(r, token), store, hub
}

// withToken 给每个请求自动带上令牌，省得每个用例写一遍 header。
func withToken(r *gin.Engine, token string) *gin.Engine {
	outer := gin.New()
	outer.Use(func(c *gin.Context) {
		c.Request.Header.Set("Authorization", "Bearer "+token)
		c.Next()
	})
	outer.Any("/*path", func(c *gin.Context) {
		r.ServeHTTP(c.Writer, c.Request)
		c.Abort()
	})
	return outer
}

func doNotify(t *testing.T, r *gin.Engine, method, path, body string) (int, map[string]any) {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// 凭据永不回显：接口只给「有没有配」。
//
// 这条是本次改动的安全底线——配置入口从「机器的 env」搬到「网页」之后，
// 任何一次 GET 都不该把 access_token 带给浏览器（浏览器插件、截图、转发）。
func TestNotifyConfig_GetNeverReturnsCredentials(t *testing.T) {
	r, store, _ := notifyConfigFixture(t, model.RoleSuperAdmin)
	store.s = model.NotifySettings{
		Enabled: true,
		Webhook: "https://oapi.dingtalk.com/robot/send?access_token=SUPERSECRET",
		Secret:  "SECtopsecret",
		BaseURL: "https://dw.example.com",
	}

	code, resp := doNotify(t, r, http.MethodGet, "/api/v1/notify/config", "")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	raw, _ := json.Marshal(resp)
	if strings.Contains(string(raw), "SUPERSECRET") || strings.Contains(string(raw), "SECtopsecret") {
		t.Fatalf("响应泄露了凭据: %s", raw)
	}
	if resp["has_webhook"] != true || resp["has_secret"] != true {
		t.Errorf("应标记凭据已配置，得到 %v", resp)
	}
	if resp["base_url"] != "https://dw.example.com" {
		t.Errorf("base_url 不是凭据，应回显，得到 %v", resp["base_url"])
	}
	if resp["active"] != true {
		t.Errorf("启用且有 webhook 时 active 应为 true，得到 %v", resp["active"])
	}
}

// 非 superadmin 一律拒绝——包括 dba。
//
// dba 能审批、能改数据源，但「谁能收到通知」不该由他决定：
// 把 webhook 指向自己的群，等于让待办消息只落到一个人手里。
func TestNotifyConfig_OnlySuperAdmin(t *testing.T) {
	for _, role := range []model.Role{model.RoleDBA, model.RoleDeveloper} {
		r, _, _ := notifyConfigFixture(t, role)
		for _, tc := range []struct{ method, path, body string }{
			{http.MethodGet, "/api/v1/notify/config", ""},
			{http.MethodPut, "/api/v1/notify/config", `{"enabled":true}`},
			{http.MethodPost, "/api/v1/notify/test", `{}`},
		} {
			if code, _ := doNotify(t, r, tc.method, tc.path, tc.body); code != http.StatusForbidden {
				t.Errorf("%s %s as %s = %d, want 403", tc.method, tc.path, role, code)
			}
		}
	}
}

// 空凭据 = 不修改：改对外地址不能把机器人配置抹掉。
//
// 这是页面设计的直接后果——密钥输入框永远是空的（不回显），
// 如果空值当清空，管理员每次改地址都要重新去钉钉复制一遍 webhook。
func TestNotifyConfig_UpdateKeepsBlankCredentials(t *testing.T) {
	r, store, _ := notifyConfigFixture(t, model.RoleSuperAdmin)
	prev := model.NotifySettings{
		Enabled: true,
		Webhook: "https://hook.example.com/?access_token=t",
		Secret:  "SECabc",
		BaseURL: "https://old.example.com",
	}
	store.s = prev

	code, resp := doNotify(t, r, http.MethodPut, "/api/v1/notify/config",
		`{"enabled":true,"base_url":"https://new.example.com"}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d %v", code, resp)
	}
	got := store.snapshot()
	if got.Webhook != prev.Webhook || got.Secret != prev.Secret {
		t.Fatalf("留空不应清空凭据，得到 %+v", got)
	}
	if got.BaseURL != "https://new.example.com" {
		t.Errorf("base_url 应被更新，得到 %q", got.BaseURL)
	}
}

// Clear 才真的清空，并且顺带关掉开关。
func TestNotifyConfig_ClearCredentials(t *testing.T) {
	r, store, hub := notifyConfigFixture(t, model.RoleSuperAdmin)
	store.s = model.NotifySettings{Enabled: true, Webhook: "https://hook/x", Secret: "s", BaseURL: "https://dw"}

	code, _ := doNotify(t, r, http.MethodPut, "/api/v1/notify/config", `{"clear":true}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	got := store.snapshot()
	if got.Webhook != "" || got.Secret != "" {
		t.Fatalf("Clear 应清空凭据，得到 %+v", got)
	}
	if got.Enabled {
		t.Error("清空凭据后开关应关闭")
	}
	if hub.Enabled() {
		t.Error("清空后 Hub 不应仍有生效渠道")
	}
}

// 保存后立刻热替换：不需要重启就能生效。
func TestNotifyConfig_SaveInstallsHot(t *testing.T) {
	r, _, hub := notifyConfigFixture(t, model.RoleSuperAdmin)
	if hub.Enabled() {
		t.Fatal("初始应为未启用")
	}

	code, resp := doNotify(t, r, http.MethodPut, "/api/v1/notify/config",
		`{"enabled":true,"webhook":"https://hook.example.com/?access_token=t","secret":"SECabc","base_url":"https://dw.example.com"}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d %v", code, resp)
	}
	if !hub.Enabled() {
		t.Fatal("保存后应立即生效（Hub 里装上真实渠道）")
	}
	if resp["active"] != true {
		t.Errorf("应回 active=true，得到 %v", resp["active"])
	}
}

// 开关打开但没填 webhook：允许保存，但 active 必须是 false——
// 页面据此提示「配置已保存但不会发送」，避免「开了却没发」的困惑。
func TestNotifyConfig_EnabledWithoutWebhookIsInactive(t *testing.T) {
	r, _, hub := notifyConfigFixture(t, model.RoleSuperAdmin)
	code, resp := doNotify(t, r, http.MethodPut, "/api/v1/notify/config", `{"enabled":true}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d %v", code, resp)
	}
	if resp["active"] != false {
		t.Errorf("没有 webhook 时 active 应为 false，得到 %v", resp["active"])
	}
	if hub.Enabled() {
		t.Error("没有 webhook 时不应装上真实渠道")
	}
}

// 非法地址在保存时就被拒，而不是「保存成功、发送时 310000」。
func TestNotifyConfig_RejectsBadURL(t *testing.T) {
	r, store, _ := notifyConfigFixture(t, model.RoleSuperAdmin)

	code, resp := doNotify(t, r, http.MethodPut, "/api/v1/notify/config",
		`{"enabled":true,"webhook":"oapi.dingtalk.com/robot/send?access_token=t"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("漏协议头应 400，得到 %d %v", code, resp)
	}
	if !strings.Contains(resp["error"].(string), "机器人地址") {
		t.Errorf("提示应点名是哪一项，得到 %v", resp["error"])
	}

	code, _ = doNotify(t, r, http.MethodPut, "/api/v1/notify/config",
		`{"enabled":true,"base_url":"dw.example.com"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("平台地址不合法应 400，得到 %d", code)
	}
	if store.snapshot().Webhook != "" {
		t.Error("校验失败不应落库")
	}
}

// 测试消息：能发出去就 200，发不出去把原因带回给管理员。
func TestNotifyConfig_TestMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	r, _, _ := notifyConfigFixture(t, model.RoleSuperAdmin)
	code, resp := doNotify(t, r, http.MethodPost, "/api/v1/notify/test",
		`{"webhook":"`+srv.URL+`/?access_token=t"}`)
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("status = %d %v", code, resp)
	}
}

func TestNotifyConfig_TestMessageFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":310000,"errmsg":"sign not match"}`))
	}))
	defer srv.Close()

	r, _, _ := notifyConfigFixture(t, model.RoleSuperAdmin)
	code, resp := doNotify(t, r, http.MethodPost, "/api/v1/notify/test",
		`{"webhook":"`+srv.URL+`/?access_token=t","secret":"SECwrong"}`)
	if code != http.StatusBadGateway {
		t.Fatalf("status = %d %v", code, resp)
	}
	if !strings.Contains(resp["error"].(string), "310000") {
		t.Errorf("应把渠道错误带回给管理员，得到 %v", resp["error"])
	}
}

// 测试消息优先用页面上填的值，没填才回落库里存的。
// 管理员常常填了一半就点测试，这时要测的是他刚要保存的那套。
func TestNotifyConfig_TestUsesFormValueFirst(t *testing.T) {
	var hit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = r.URL.Query().Get("access_token")
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	r, store, _ := notifyConfigFixture(t, model.RoleSuperAdmin)
	store.s = model.NotifySettings{
		Enabled: true, Webhook: "https://stale.example.com/?access_token=OLD",
	}

	code, _ := doNotify(t, r, http.MethodPost, "/api/v1/notify/test",
		`{"webhook":"`+srv.URL+`/?access_token=NEW"}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if hit != "NEW" {
		t.Fatalf("应优先用页面上的值，实际请求了 %q", hit)
	}
}

// base_url 是三态的：不传＝不改、传空＝清空、传值＝覆盖。
//
// 早先后端无条件覆盖、前端传 `|| undefined`（字段整个消失），
// 语义恰好相反，靠「碰巧」工作：用户删空地址后保存，界面显示已清空，
// 实际请求里根本没有这个字段。这条用例锁住三态本身。
func TestNotifyConfig_BaseURLThreeStates(t *testing.T) {
	r, store, _ := notifyConfigFixture(t, model.RoleSuperAdmin)
	store.s = model.NotifySettings{Enabled: true, BaseURL: "https://old.example.com"}

	// 1) 不传：保持原值（老客户端 / 只改开关）
	if code, resp := doNotify(t, r, http.MethodPut, "/api/v1/notify/config", `{"enabled":true}`); code != http.StatusOK {
		t.Fatalf("status = %d %v", code, resp)
	}
	if got := store.snapshot().BaseURL; got != "https://old.example.com" {
		t.Fatalf("不传 base_url 时不应改动，得到 %q", got)
	}

	// 2) 传空串：清空
	if code, resp := doNotify(t, r, http.MethodPut, "/api/v1/notify/config", `{"enabled":true,"base_url":""}`); code != http.StatusOK {
		t.Fatalf("status = %d %v", code, resp)
	}
	if got := store.snapshot().BaseURL; got != "" {
		t.Fatalf("传空串应清空对外地址，得到 %q", got)
	}

	// 3) 传值：覆盖，且末尾斜杠被吃掉
	if code, _ := doNotify(t, r, http.MethodPut, "/api/v1/notify/config", `{"enabled":true,"base_url":"https://new.example.com/"}`); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if got := store.snapshot().BaseURL; got != "https://new.example.com" {
		t.Fatalf("应写入新地址并去掉末尾斜杠，得到 %q", got)
	}
}

// 保存校验失败时要点名是哪一项，且不落库。
func TestNotifyConfig_RejectsBadBaseURLWithoutSaving(t *testing.T) {
	r, store, _ := notifyConfigFixture(t, model.RoleSuperAdmin)
	store.s = model.NotifySettings{Enabled: true, BaseURL: "https://keep.example.com"}

	code, resp := doNotify(t, r, http.MethodPut, "/api/v1/notify/config", `{"enabled":true,"base_url":"javascript:alert(1)"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("非法 scheme 应 400，得到 %d %v", code, resp)
	}
	if got := store.snapshot().BaseURL; got != "https://keep.example.com" {
		t.Fatalf("校验失败不应改动已存值，得到 %q", got)
	}
}

// 只有 http:// 没有 host 的地址要拒绝：存进去之后每次发送都失败，
// 而错误会以「发送失败」的形式出现，不是「地址不合法」，很难查。
func TestNotifyConfig_RejectsSchemeOnlyURL(t *testing.T) {
	r, _, _ := notifyConfigFixture(t, model.RoleSuperAdmin)
	code, resp := doNotify(t, r, http.MethodPut, "/api/v1/notify/config", `{"enabled":true,"webhook":"https://"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("只有 scheme 没有 host 应 400，得到 %d %v", code, resp)
	}
}
