package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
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

// notifyConfigFixture 起一个只挂通知配置路由的引擎，并注入指定角色。
func notifyConfigFixture(t *testing.T, role model.Role) (*gin.Engine, *memNotifyStore, *notify.Hub) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := newMemNotifyStore()
	hub := notify.NewHub()
	t.Cleanup(hub.Close)

	h := &NotifyConfigHandler{Store: store, Hub: hub}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(1))
		c.Set(ctxUsername, "admin")
		c.Set(ctxRole, string(role))
		c.Next()
	})
	r.GET("/notify/config", requireSuperAdminMiddleware(), h.Get)
	r.PUT("/notify/config", requireSuperAdminMiddleware(), h.Update)
	r.POST("/notify/test", requireSuperAdminMiddleware(), h.Test)
	return r, store, hub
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

	code, resp := doNotify(t, r, http.MethodGet, "/notify/config", "")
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
			{http.MethodGet, "/notify/config", ""},
			{http.MethodPut, "/notify/config", `{"enabled":true}`},
			{http.MethodPost, "/notify/test", `{}`},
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

	code, resp := doNotify(t, r, http.MethodPut, "/notify/config",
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

	code, _ := doNotify(t, r, http.MethodPut, "/notify/config", `{"clear":true}`)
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

	code, resp := doNotify(t, r, http.MethodPut, "/notify/config",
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
	code, resp := doNotify(t, r, http.MethodPut, "/notify/config", `{"enabled":true}`)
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

	code, resp := doNotify(t, r, http.MethodPut, "/notify/config",
		`{"enabled":true,"webhook":"oapi.dingtalk.com/robot/send?access_token=t"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("漏协议头应 400，得到 %d %v", code, resp)
	}
	if !strings.Contains(resp["error"].(string), "机器人地址") {
		t.Errorf("提示应点名是哪一项，得到 %v", resp["error"])
	}

	code, _ = doNotify(t, r, http.MethodPut, "/notify/config",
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
	code, resp := doNotify(t, r, http.MethodPost, "/notify/test",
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
	code, resp := doNotify(t, r, http.MethodPost, "/notify/test",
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

	code, _ := doNotify(t, r, http.MethodPost, "/notify/test",
		`{"webhook":"`+srv.URL+`/?access_token=NEW"}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if hit != "NEW" {
		t.Fatalf("应优先用页面上的值，实际请求了 %q", hit)
	}
}
