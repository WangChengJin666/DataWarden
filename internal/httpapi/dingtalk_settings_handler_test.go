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
	"github.com/opensourceprj/datawarden/internal/model"
)

type fakeDTUpdater struct {
	updated *model.DingTalkLoginSettings
	cleared bool
	err     error
}

func (f *fakeDTUpdater) UpdateSettings(_ context.Context, cfg *model.DingTalkLoginSettings, _ int64) error {
	if f.err != nil {
		return f.err
	}
	c := *cfg
	f.updated = &c
	return nil
}

func (f *fakeDTUpdater) ClearCredentials(context.Context, int64) error {
	if f.err != nil {
		return f.err
	}
	f.cleared = true
	return nil
}

type fakeDTSyncer struct {
	n   int
	err error
}

func (f fakeDTSyncer) RunOnce(context.Context) (int, error) { return f.n, f.err }

func newDTSettingsRouter(h *DingTalkSettingsHandler, role string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1")
	g.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(1))
		c.Set(ctxUsername, "admin")
		c.Set(ctxRole, role)
		c.Next()
	})
	g.GET("/dingtalk-login/settings", h.Get)
	g.PUT("/dingtalk-login/settings", h.Update)
	g.POST("/dingtalk-login/sync", h.Sync)
	return r
}

// TestDingTalkSettings_GetMasksCredentials 守住凭据不出接口。
//
// 变异哨兵：把 view 里的 HasAppKey 换成 AppKey 值，这条会红。
func TestDingTalkSettings_GetMasksCredentials(t *testing.T) {
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
	}
	r := newDTSettingsRouter(h, "superadmin")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/dingtalk-login/settings", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("code = %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "SUPER-SECRET") || strings.Contains(w.Body.String(), `"key"`) {
		t.Fatalf("响应泄露了凭据：%s", w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["has_app_key"] != true || body["has_app_secret"] != true || body["active"] != true {
		t.Fatalf("body = %v", body)
	}
}

// TestDingTalkSettings_NonSuperAdminRejected 守住权限档位。
func TestDingTalkSettings_NonSuperAdminRejected(t *testing.T) {
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
	}
	r := newDTSettingsRouter(h, "dba")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/dingtalk-login/settings", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403", w.Code)
	}
}

// TestDingTalkSettings_UpdatePassesEmptyCredentialThrough 守住「留空 = 不修改」
// 是靠 store 的 CASE WHEN 实现的，handler 不做清空。
func TestDingTalkSettings_UpdatePassesEmptyCredentialThrough(t *testing.T) {
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{Settings: fakeDTSettings{cfg: activeDTSettings()}, Updater: up}
	r := newDTSettingsRouter(h, "superadmin")

	w := putDingTalkJSON(t, r, "/api/v1/dingtalk-login/settings", map[string]any{
		"enabled": true, "redirect_uri": "https://new.example.com/cb",
		"sync_enabled": true, "sync_hour": 4,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if up.updated == nil || up.updated.AppKey != "" || up.updated.AppSecret != "" {
		t.Fatalf("handler 不应自行填充凭据：%+v", up.updated)
	}
	if up.updated.SyncHour != 4 || !up.updated.SyncEnabled {
		t.Fatalf("同步配置未透传：%+v", up.updated)
	}
}

// TestDingTalkSettings_UpdateRejectsBadInput 守住落库前校验。
func TestDingTalkSettings_UpdateRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
	}{
		{"非法回调地址", map[string]any{"enabled": true, "redirect_uri": "ftp://x", "sync_hour": 2}},
		{"小时越界", map[string]any{"enabled": true, "redirect_uri": "", "sync_hour": 24}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &fakeDTUpdater{}
			h := &DingTalkSettingsHandler{Settings: fakeDTSettings{cfg: activeDTSettings()}, Updater: up}
			w := putDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
				"/api/v1/dingtalk-login/settings", tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("code = %d, want 400", w.Code)
			}
			if up.updated != nil {
				t.Fatal("校验失败不应写库")
			}
		})
	}
}

// TestDingTalkSettings_ClearCredentials 守住清空走独立入口。
func TestDingTalkSettings_ClearCredentials(t *testing.T) {
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{Settings: fakeDTSettings{cfg: activeDTSettings()}, Updater: up}
	w := putDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/settings", map[string]any{"clear": true, "sync_hour": 2})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if !up.cleared || up.updated != nil {
		t.Fatalf("应走 ClearCredentials：cleared=%v updated=%+v", up.cleared, up.updated)
	}
}

// TestDingTalkSettings_Sync 守住手动触发的成功与失败分档。
func TestDingTalkSettings_Sync(t *testing.T) {
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
		Syncer:   fakeDTSyncer{n: 3},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"disabled":3`) {
		t.Fatalf("body = %s", w.Body.String())
	}

	h.Syncer = fakeDTSyncer{err: errors.New("钉钉服务暂时不可用")}
	w = postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusBadGateway {
		t.Fatalf("同步失败应回 502，实际 %d", w.Code)
	}
}

func putDingTalkJSON(t *testing.T, r *gin.Engine, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}
