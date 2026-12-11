package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/dingtalk"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/store"
)

type fakeDTUpdater struct {
	updated *model.DingTalkLoginSettings
	cleared bool
	// clearedCfg 记录清空时一并传下去的非凭据字段：漏传就是「静默回滚」。
	clearedCfg *model.DingTalkLoginSettings
	err        error
	// resetBy 记录「重置同步基线」被谁调用过；没调用就是 0。
	resetBy  int64
	resetErr error
}

func (f *fakeDTUpdater) ResetSyncBaseline(_ context.Context, by int64) error {
	if f.resetErr != nil {
		return f.resetErr
	}
	f.resetBy = by
	return nil
}

func (f *fakeDTUpdater) UpdateSettings(_ context.Context, cfg *model.DingTalkLoginSettings, _ int64) error {
	if f.err != nil {
		return f.err
	}
	c := *cfg
	f.updated = &c
	return nil
}

func (f *fakeDTUpdater) ClearCredentials(_ context.Context, cfg *model.DingTalkLoginSettings, _ int64) error {
	if f.err != nil {
		return f.err
	}
	c := *cfg
	f.cleared, f.clearedCfg = true, &c
	return nil
}

type fakeDTSyncer struct {
	res    dingtalk.SyncResult
	err    error
	called bool
	// waitCtx 为真时等 ctx 结束再返回 ctx.Err()：模拟「同步自己的 ctx 已经超时」。
	// 这条路径上审计最容易丢——同步的 ctx 已 DeadlineExceeded，拿它写审计必然失败。
	waitCtx bool
	// running / startedAt 让替身能回答 SyncRunning()。
	running   bool
	startedAt time.Time
	// resetting 为真表示「running 的那个 true 是重置占着锁」。
	resetting bool
}

func (f *fakeDTSyncer) RunNow(ctx context.Context) (dingtalk.SyncResult, error) {
	f.called = true
	if f.waitCtx {
		<-ctx.Done()
		return f.res, ctx.Err()
	}
	return f.res, f.err
}

func (f *fakeDTSyncer) SyncRunning() (bool, time.Time) { return f.running, f.startedAt }

// Resetting 让替身能回答「锁是被一次基线重置占着的」。
//
// 与 running 分开：SyncRunning 对同步与重置都回答 true，handler 靠这个方法
// 决定文案与 reset_running 字段。
func (f *fakeDTSyncer) Resetting() bool { return f.resetting }

// ResetBaseline 复刻 Syncer 的语义：running 时报忙，否则执行回调。
//
// 不实现这个方法，handler 就会退化到「先查 SyncRunning 再写库」那条
// check-then-act 路径上，而持锁执行这条新路径在测试里根本走不到。
func (f *fakeDTSyncer) ResetBaseline(ctx context.Context, reset func(context.Context) error) error {
	if f.running {
		return dingtalk.ErrSyncBusy
	}
	return reset(ctx)
}

// syncedDTSettings 是「上次成功同步过、基线正常」的配置。
func syncedDTSettings() model.DingTalkLoginSettings {
	c := activeDTSettings()
	at := time.Date(2026, 12, 10, 2, 0, 0, 0, time.Local)
	c.LastSyncAt = &at
	c.LastSyncCount = 120
	return c
}

// dtAuditRecorder 捕获审计事件，用来断言「凭据绝不进审计」。
type dtAuditRecorder struct {
	events []querysvc.AuditEvent
	// ctxErrs 与 events 一一对应，记录写审计那一刻 ctx 的状态。
	// 手动同步跑的是独立 ctx，它的审计必须用同一个独立 ctx：用请求 ctx 的话，
	// 管理员一关页面 / 网关一超时，同步照常跑完、账号照常被停用，
	// 唯独「这次同步发生过」这条记录被静默丢掉（auditAccountEvent 用 `_ =` 吞错）。
	ctxErrs []error
}

func (r *dtAuditRecorder) Record(ctx context.Context, e querysvc.AuditEvent) error {
	r.events = append(r.events, e)
	r.ctxErrs = append(r.ctxErrs, ctx.Err())
	return nil
}

// withDTAuditor 临时装上捕获器，结束后还原（auditDeps 是包级变量）。
func withDTAuditor(t *testing.T) *dtAuditRecorder {
	t.Helper()
	rec := &dtAuditRecorder{}
	prev := auditDeps
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(prev) })
	return rec
}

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
	g.POST("/dingtalk-login/reset-baseline", h.ResetBaseline)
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

// TestDingTalkSettings_ClearCredentials 守住清空走独立入口，**并且**同请求的
// 非凭据字段必须一并传下去。
//
// 变异哨兵：把 handler 里 ClearCredentials 的 cfg 参数去掉（只传 uid），
// 这条会红——页面上「清空凭据」发的是完整表单，只清凭据会把管理员刚改过的
// 回调地址与同步配置静默回滚，而接口照样回 200。
func TestDingTalkSettings_ClearCredentials(t *testing.T) {
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{Settings: fakeDTSettings{cfg: activeDTSettings()}, Updater: up}
	w := putDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/settings", map[string]any{
			"clear": true, "redirect_uri": "https://moved.example.com/cb",
			"sync_enabled": true, "sync_hour": 5,
		})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if !up.cleared || up.updated != nil {
		t.Fatalf("应走 ClearCredentials：cleared=%v updated=%+v", up.cleared, up.updated)
	}
	if up.clearedCfg == nil || up.clearedCfg.RedirectURI != "https://moved.example.com/cb" ||
		up.clearedCfg.SyncHour != 5 || !up.clearedCfg.SyncEnabled {
		t.Fatalf("同请求的非凭据字段必须一并传下去：%+v", up.clearedCfg)
	}
	// 清空与写入凭据互斥：同时发来时按清空执行，绝不能「以为清掉了其实又写进去了」。
	if up.clearedCfg.AppKey != "" || up.clearedCfg.AppSecret != "" {
		t.Fatalf("清空分支不应携带凭据：%+v", up.clearedCfg)
	}
}

// TestDingTalkSettings_ClearIgnoresSubmittedCredentials 守住清空优先。
//
// 变异哨兵：让清空分支同时把 req.AppKey 传下去，接口会「清空后又写进去」。
func TestDingTalkSettings_ClearIgnoresSubmittedCredentials(t *testing.T) {
	rec := withDTAuditor(t)
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{Settings: fakeDTSettings{cfg: activeDTSettings()}, Updater: up}
	w := putDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/settings", map[string]any{
			"clear": true, "app_key": "new-key", "app_secret": "new-secret",
			"redirect_uri": "https://x/cb", "sync_hour": 2,
		})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if up.clearedCfg.AppKey != "" || up.clearedCfg.AppSecret != "" {
		t.Fatalf("清空必须优先：%+v", up.clearedCfg)
	}
	// 审计里也不能把它记成「凭据有变更」——那是一条不存在的凭据变更记录。
	if len(rec.events) != 1 {
		t.Fatalf("应恰好一条审计，实际 %d", len(rec.events))
	}
	d := rec.events[0].Detail
	if d["app_key_changed"] != false || d["app_secret_changed"] != false || d["cleared"] != true {
		t.Fatalf("清空分支的审计判据不对：%+v", d)
	}
}

// TestDingTalkSettings_AuditNeverCarriesCredentials 守住「凭据绝不进审计」。
//
// 变异哨兵：往 audit detail 里加一个 app_secret 键，这条会红。审计日志的
// 读取者比配置页宽得多（所有超管 + 导出报表），一条密钥写进去就再也收不回来。
func TestDingTalkSettings_AuditNeverCarriesCredentials(t *testing.T) {
	rec := withDTAuditor(t)
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{Settings: fakeDTSettings{cfg: activeDTSettings()}, Updater: up}
	w := putDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/settings", map[string]any{
			"enabled": true, "app_key": "SUPER-SECRET-KEY", "app_secret": "SUPER-SECRET-VALUE",
			"redirect_uri": "https://x/cb", "sync_enabled": true, "sync_hour": 2,
		})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if len(rec.events) != 1 {
		t.Fatalf("应恰好一条审计，实际 %d", len(rec.events))
	}
	raw, _ := json.Marshal(rec.events[0].Detail)
	if strings.Contains(string(raw), "SUPER-SECRET") {
		t.Fatalf("审计里出现了凭据：%s", raw)
	}
	for _, k := range []string{"app_key", "app_secret"} {
		if _, ok := rec.events[0].Detail[k]; ok {
			t.Fatalf("审计 detail 不应有 %s 键：%+v", k, rec.events[0].Detail)
		}
	}
	// 键名必须是 login_active：沿用 active 会让这条记录在前端读成通知语义。
	if _, ok := rec.events[0].Detail["login_active"]; !ok {
		t.Fatalf("缺少 login_active：%+v", rec.events[0].Detail)
	}
}

// TestDingTalkSettings_WriteRequiresSuperAdmin 守住写路径的权限档位。
//
// 与 GET 那条分开：写路径能改凭据、能触发全组织拉取，只守 GET 是不够的。
func TestDingTalkSettings_WriteRequiresSuperAdmin(t *testing.T) {
	for _, role := range []string{"dba", "developer"} {
		t.Run(role, func(t *testing.T) {
			up := &fakeDTUpdater{}
			sy := &fakeDTSyncer{}
			h := &DingTalkSettingsHandler{
				Settings: fakeDTSettings{cfg: activeDTSettings()}, Updater: up, Syncer: sy,
			}
			r := newDTSettingsRouter(h, role)

			w := putDingTalkJSON(t, r, "/api/v1/dingtalk-login/settings", map[string]any{
				"enabled": true, "redirect_uri": "https://x/cb", "sync_hour": 2,
			})
			if w.Code != http.StatusForbidden {
				t.Fatalf("PUT code = %d, want 403", w.Code)
			}
			if up.updated != nil || up.cleared {
				t.Fatal("被拒的请求不应写库")
			}

			w = postDingTalkJSON(t, r, "/api/v1/dingtalk-login/sync", map[string]any{})
			if w.Code != http.StatusForbidden {
				t.Fatalf("POST code = %d, want 403", w.Code)
			}
			if sy.called {
				t.Fatal("被拒的请求不应触发同步")
			}
		})
	}
}

// TestDingTalkSettings_SyncWithoutSyncer 守住「没装配同步器」不是假成功。
//
// 变异哨兵：去掉 `h.Syncer == nil` 的判断，nil 接口调用会 panic 被 gin 的
// Recovery 兜成 500；更糟的是若改成直接回 200 {"disabled":0}，
// 管理员会以为「配置已验证通过」。
func TestDingTalkSettings_SyncWithoutSyncer(t *testing.T) {
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503", w.Code)
	}
}

// TestDingTalkSettings_Sync 守住手动触发的成功与失败分档。
func TestDingTalkSettings_Sync(t *testing.T) {
	rec := withDTAuditor(t)
	sy := &fakeDTSyncer{res: dingtalk.SyncResult{Disabled: 3, ActiveCount: 120}}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
		Syncer:   sy,
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if !sy.called {
		t.Fatal("必须真的触发同步")
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["disabled"] != float64(3) || body["active_count"] != float64(120) || body["first_sync"] != false {
		t.Fatalf("body = %v", body)
	}
	// active_count 必须进审计：首次同步时 disabled 恒为 0，光看「停用 0」与
	// 「真的没人离职」无法区分，而响应体里的 first_sync 不会留在审计里。
	//
	// 变异哨兵：把 detail 里的 "active_count" 去掉，这条会因为取不到 int 而红。
	// **必须按真实类型取**：handler 放进去的是 int，写成 float64 断言会恒不成立，
	// 整条判据变成永远绿的死代码。
	if len(rec.events) != 1 || rec.events[0].Action != "dingtalk.sync" {
		t.Fatalf("应恰好一条 dingtalk.sync 审计：%+v", rec.events)
	}
	if v, ok := rec.events[0].Detail["active_count"].(int); !ok || v != 120 {
		t.Fatalf("active_count 必须进审计：%+v", rec.events[0].Detail)
	}
	if v, ok := rec.events[0].Detail["disabled"].(int); !ok || v != 3 {
		t.Fatalf("disabled 必须进审计：%+v", rec.events[0].Detail)
	}

	// 首次同步：一个账号都不停用，响应必须如实说明，而不是让前端读成「没人离职」。
	sy = &fakeDTSyncer{res: dingtalk.SyncResult{FirstRun: true, ActiveCount: 7}}
	h.Syncer = sy
	w = postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["first_sync"] != true || body["disabled"] != float64(0) || body["active_count"] != float64(7) {
		t.Fatalf("首次同步响应 = %v", body)
	}
}

// TestDingTalkSettings_SyncFailureHidesRawError 守住「原始错误不回前端」。
//
// 变异哨兵：把 classifySyncError 换回 err.Error()，这条会红——pgx 的列名与
// 钉钉的 errmsg 会原样出现在响应里。
func TestDingTalkSettings_SyncFailureHidesRawError(t *testing.T) {
	rec := withDTAuditor(t)
	boom := errors.New(`ERROR: column "app_secret" of relation "dingtalk_login_settings" does not exist (SQLSTATE 42703)`)
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
		// 失败时可能已经停用了一部分人：disabled 必须如实进审计，
		// 否则事后没人说得清这一刀停到了哪里。
		Syncer: &fakeDTSyncer{res: dingtalk.SyncResult{Disabled: 2}, err: boom},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	// 平台内部错误必须回 500 而不是 502：运维按 502 会去查钉钉的凭据与权限，
	// 而真正的原因在服务端日志里。
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("内部错误应回 500，实际 %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "SQLSTATE") || strings.Contains(w.Body.String(), "app_secret") {
		t.Fatalf("响应泄露了内部细节：%s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "平台内部错误") {
		t.Fatalf("未知错误应归类成固定文案：%s", w.Body.String())
	}
	if len(rec.events) != 1 || rec.events[0].Action != "dingtalk.sync_failed" {
		t.Fatalf("失败必须单独一个 action：%+v", rec.events)
	}
	if rec.events[0].Detail["reason"] != "平台内部错误，请查看服务端日志" {
		t.Fatalf("审计里的 reason 也必须是分类后的文案：%+v", rec.events[0].Detail)
	}
	// 变异哨兵：把 detail 里的 "disabled" 去掉，这条会因为取不到 int 而红。
	if v, ok := rec.events[0].Detail["disabled"].(int); !ok || v != 2 {
		t.Fatalf("失败时已停用的人数必须进审计：%+v", rec.events[0].Detail)
	}
}

// TestDingTalkSettings_SyncSuspiciousClassified 守住名单异常的分档文案。
func TestDingTalkSettings_SyncSuspiciousClassified(t *testing.T) {
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
		Syncer:   &fakeDTSyncer{err: fmt.Errorf("%w：名单为空", dingtalk.ErrSyncSuspicious)},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusBadGateway {
		t.Fatalf("code = %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "在职名单异常") {
		t.Fatalf("body = %s", w.Body.String())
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

// TestDingTalkSettings_UpdateReadBackFailureKeepsCredentials 守住「落库成功但读不回来」
// 时兜底视图的凭据口径：留空 = 不修改，兜底必须沿用 before 的存在性。
//
// 变异哨兵：把兜底里 `if appKey == "" { after.AppKey = before.AppKey }` 去掉，
// 响应会显示「未配置 / 不可用」，而库里凭据其实还在——管理员会以为把凭据弄丢了。
func TestDingTalkSettings_UpdateReadBackFailureKeepsCredentials(t *testing.T) {
	n := 0
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings(), calls: &n, failAfter: 1},
		Updater:  up,
	}
	w := putDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/settings", map[string]any{
			"enabled": true, "redirect_uri": "https://new.example.com/cb",
			"sync_enabled": true, "sync_hour": 4,
		})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	// 必须真的走进了兜底分支：Update 读两次配置（before / after），第二次失败。
	// 少了这条断言，替身一旦不失败，用例就会在「真实读回来」这条路上恒绿。
	if n != 2 {
		t.Fatalf("应读两次配置（before / after），实际 %d 次", n)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	// 兜底视图的判据：回调地址来自请求（替身库里还是旧值），凭据沿用 before。
	if body["redirect_uri"] != "https://new.example.com/cb" {
		t.Fatalf("兜底视图应按请求回填，实际 %v", body)
	}
	if body["has_app_key"] != true || body["has_app_secret"] != true || body["active"] != true {
		t.Fatalf("凭据留空 = 不修改，兜底必须沿用 before 的存在性：%v", body)
	}
}

// TestDingTalkSettings_ClearReadBackFailureReportsNoCredential 守住清空分支的兜底：
// 凭据确实没了，绝不能沿用 before，也绝不能把同请求带来的 app_key 当成结果。
//
// 变异哨兵：把兜底里 `if req.Clear { after.Enabled, after.AppKey, after.AppSecret = false, "", "" }`
// 整段删掉，这条会红——响应会显示「凭据已配置」，而库里刚被清空。
func TestDingTalkSettings_ClearReadBackFailureReportsNoCredential(t *testing.T) {
	n := 0
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings(), calls: &n, failAfter: 1},
		Updater:  up,
	}
	w := putDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/settings", map[string]any{
			// 刻意同时带凭据：清空优先，兜底视图里一个都不能留下。
			"clear": true, "app_key": "new-key", "app_secret": "new-secret",
			"redirect_uri": "https://moved.example.com/cb",
			"sync_enabled": true, "sync_hour": 5,
		})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if !up.cleared {
		t.Fatal("必须走 ClearCredentials")
	}
	if n != 2 {
		t.Fatalf("应读两次配置（before / after），实际 %d 次", n)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["has_app_key"] != false || body["has_app_secret"] != false ||
		body["enabled"] != false || body["active"] != false {
		t.Fatalf("清空分支的兜底绝不能带上请求里的凭据：%v", body)
	}
	if body["redirect_uri"] != "https://moved.example.com/cb" {
		t.Fatalf("同请求的非凭据字段仍要回填：%v", body)
	}
}

// TestDingTalkSettings_SyncRejectsConcurrent 守住「已有同步在跑时回 409 且不写审计」。
//
// 互斥本身下沉在 Syncer.run()（手动 vs 定时才是唯一会自动发生的并发组合，
// 只锁手动入口管不到定时那一轮）。这里钉住 handler 那一侧：必须把 ErrSyncBusy
// 翻成 409，并且**不写** sync_failed 审计——什么都没有发生，写一条失败记录
// 只会让「按失败筛选」多出一条不存在的失败。
//
// 变异哨兵：把 `errors.Is(err, dingtalk.ErrSyncBusy)` 那个分支去掉，
// 这条会因为拿到 500 而红。
func TestDingTalkSettings_SyncRejectsConcurrent(t *testing.T) {
	rec := withDTAuditor(t)
	sy := &fakeDTSyncer{err: dingtalk.ErrSyncBusy}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
		Syncer:   sy,
	}

	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("已有同步在跑时应回 409，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	if len(rec.events) != 0 {
		t.Fatalf("忙的时候什么都没发生，不该写审计：%+v", rec.events)
	}
}

// TestDingTalkSettings_SyncAuditSurvivesCanceledRequest 守住审计用独立 ctx。
//
// 手动同步的设计前提就是「管理员可能已经关掉页面 / 网关可能已经超时」。
// 那时请求 ctx 已取消：同步照常跑完、账号照常被停用，但用请求 ctx 写的审计
// 必然失败，而 auditAccountEvent 用 `_ =` 吞掉错误——表现是「账号被停用了，
// 却没有任何一条记录说明这次同步发生过」。越耗时（上限 10 分钟）越容易丢。
//
// 变异哨兵：把 Sync 里的 auditAccountEventCtx 改回 auditAccountEvent（请求 ctx），
// 这条会红。
func TestDingTalkSettings_SyncAuditSurvivesCanceledRequest(t *testing.T) {
	rec := withDTAuditor(t)
	sy := &fakeDTSyncer{res: dingtalk.SyncResult{Disabled: 2, ActiveCount: 9}}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
		Syncer:   sy,
	}
	r := newDTSettingsRouter(h, "superadmin")

	raw, _ := json.Marshal(map[string]any{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/dingtalk-login/sync", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	// 管理员关掉了页面：请求 ctx 已取消。
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if len(rec.events) != 1 || rec.events[0].Action != "dingtalk.sync" {
		t.Fatalf("应恰好一条 dingtalk.sync 审计：%+v", rec.events)
	}
	if rec.ctxErrs[0] != nil {
		t.Fatalf("审计必须用独立 ctx，实际写审计时 ctx 已取消：%v", rec.ctxErrs[0])
	}
	if v, ok := rec.events[0].Detail["active_count"].(int); !ok || v != 9 {
		t.Fatalf("active_count 必须进审计：%+v", rec.events[0].Detail)
	}
}

// TestDingTalkSettings_SyncFailureReportsDisabled 守住「响应体与审计同口径」。
//
// 中途失败时可能已经停用了一部分人：审计里记了「停用了 N 个」，接口若只说
// 「同步未执行」，管理员会认为一个账号都没动过而不再排查——库里却已经停了一批。
//
// 变异哨兵：把 502/500 体里的 "disabled" 去掉，或把文案改回「同步未执行」，
// 这条会红。
func TestDingTalkSettings_SyncFailureReportsDisabled(t *testing.T) {
	rec := withDTAuditor(t)
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()},
		Updater:  &fakeDTUpdater{},
		Syncer: &fakeDTSyncer{
			res: dingtalk.SyncResult{Disabled: 2, ActiveCount: 9},
			err: errors.New("db down"),
		},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["disabled"] != float64(2) || body["active_count"] != float64(9) {
		t.Fatalf("失败响应必须带上已停用人数：%v", body)
	}
	if !strings.Contains(w.Body.String(), "已停用 2 个账号") {
		t.Fatalf("文案必须如实说明已停用：%s", w.Body.String())
	}
	if len(rec.events) != 1 || rec.events[0].Action != "dingtalk.sync_failed" {
		t.Fatalf("应恰好一条 dingtalk.sync_failed：%+v", rec.events)
	}
	if v, ok := rec.events[0].Detail["active_count"].(int); !ok || v != 9 {
		t.Fatalf("active_count 必须进审计：%+v", rec.events[0].Detail)
	}
}

// TestDingTalkSettings_SyncAuditSurvivesExpiredSyncContext 守住「同步自己的 ctx
// 已经超时」时审计仍然写得进去。
//
// 与 TestDingTalkSettings_SyncAuditSurvivesCanceledRequest 的区别：那条覆盖
// 「请求 ctx 被取消」，这条覆盖**同步自己的 10 分钟 deadline 触发**——
// 失败路径上最常见、也最需要留痕的那一次。拿同步的 ctx 写审计必然失败，
// 而 auditAccountEventCtx 用 `_ =` 吞掉错误，表现为「停了人却没有任何记录」。
//
// 变异哨兵：把 Sync 里写审计的 auditCtx 换回同步的 ctx，这条会红。
func TestDingTalkSettings_SyncAuditSurvivesExpiredSyncContext(t *testing.T) {
	rec := withDTAuditor(t)
	sy := &fakeDTSyncer{res: dingtalk.SyncResult{Disabled: 1, ActiveCount: 5}, waitCtx: true}
	h := &DingTalkSettingsHandler{
		Settings:    fakeDTSettings{cfg: activeDTSettings()},
		Updater:     &fakeDTUpdater{},
		Syncer:      sy,
		SyncTimeout: 30 * time.Millisecond,
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("同步超时属内部错误，应回 500，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	if len(rec.events) != 1 || rec.events[0].Action != "dingtalk.sync_failed" {
		t.Fatalf("应恰好一条 dingtalk.sync_failed：%+v", rec.events)
	}
	if rec.ctxErrs[0] != nil {
		t.Fatalf("同步自己的 ctx 已超时，审计必须另起 ctx：%v", rec.ctxErrs[0])
	}
	if v, ok := rec.events[0].Detail["disabled"].(int); !ok || v != 1 {
		t.Fatalf("已停用人数必须进审计：%+v", rec.events[0].Detail)
	}
}

// TestDingTalkSettings_ResetBaseline 守住「判据失效」之后唯一受支持的恢复路径。
//
// 没有它，同步会永久停摆：SaveSyncResult 只在成功时写 last_sync_*，而判据失效与
// 名单骤降这两条路径永远不成功，管理员只能手工连库 UPDATE。
//
// 变异哨兵：把 ResetBaseline 里的 h.Updater.ResetSyncBaseline 去掉，这条会红。
func TestDingTalkSettings_ResetBaseline(t *testing.T) {
	rec := withDTAuditor(t)
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: syncedDTSettings()},
		Updater:  up,
		Syncer:   &fakeDTSyncer{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if up.resetBy != 1 {
		t.Fatalf("必须真的调用 ResetSyncBaseline，实际 resetBy=%d", up.resetBy)
	}
	if len(rec.events) != 1 || rec.events[0].Action != "dingtalk.baseline_reset" {
		t.Fatalf("应恰好一条 dingtalk.baseline_reset：%+v", rec.events)
	}
	if v, ok := rec.events[0].Detail["previous_count"].(int); !ok || v != 120 {
		t.Fatalf("previous_count 必须进审计：%+v", rec.events[0].Detail)
	}
}

// TestDingTalkSettings_ResetBaselineReadBackFailureClearsBaseline 守住「重置已落库
// 但读不回来」时的兜底：绝不能把 before 的 last_sync_* 带出去，否则页面会显示
// 「基线还在」，管理员以为重置没生效。
//
// 变异哨兵：把兜底里的 `fallback.LastSyncAt, fallback.LastSyncCount = nil, 0`
// 去掉，这条会红。
func TestDingTalkSettings_ResetBaselineReadBackFailureClearsBaseline(t *testing.T) {
	n := 0
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: syncedDTSettings(), calls: &n, failAfter: 1},
		Updater:  up,
		Syncer:   &fakeDTSyncer{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if n != 2 {
		t.Fatalf("应读两次配置（before / after），实际 %d 次", n)
	}
	if up.resetBy != 1 {
		t.Fatalf("必须真的调用 ResetSyncBaseline，实际 resetBy=%d", up.resetBy)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, ok := body["last_sync_at"]; ok {
		t.Fatalf("重置后不应再回 last_sync_at：%v", body)
	}
	if body["last_sync_count"] != float64(0) || body["baseline_broken"] != false {
		t.Fatalf("重置后的视图不对：%v", body)
	}
	// 其它字段仍要沿用 before：兜底不能把整份配置清成零值。
	if body["redirect_uri"] != "https://dw.example.com/login/dingtalk/callback" {
		t.Fatalf("兜底不应丢掉其它字段：%v", body)
	}
}

// TestDingTalkSettings_ResetBaselineRejectsWhileRunning 守住「有同步在跑时不许重置」。
//
// 重置与那一轮写 last_sync_* 会互相覆盖：重置完那一轮又把旧基线写回去，
// 管理员会以为重置成功了。
func TestDingTalkSettings_ResetBaselineRejectsWhileRunning(t *testing.T) {
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: syncedDTSettings()},
		Updater:  up,
		Syncer:   &fakeDTSyncer{running: true, startedAt: time.Now()},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("有同步在跑时应回 409，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	if up.resetBy != 0 {
		t.Fatal("有同步在跑时不能重置基线")
	}
}

// resetBusySyncer 让 ResetBaseline 直接回 ErrResetBusy（另一个重置正在持锁）。
type resetBusySyncer struct{ fakeDTSyncer }

func (f *resetBusySyncer) ResetBaseline(context.Context, func(context.Context) error) error {
	return dingtalk.ErrResetBusy
}

// TestDingTalkSettings_ResetBaselineReportsResetBusy 守住「锁被另一个重置占着」
// 不会被说成「已有一次离职同步正在进行」。
//
// 两者给管理员的指引完全不同：同步在跑要「等它结束」，重置在跑只要「稍后重试」。
// 说成同步会让他去审计里找一条根本不存在的同步记录。
//
// 变异哨兵：把 handler 里 `errors.Is(resetErr, dingtalk.ErrResetBusy)` 那个分支
// 删掉（或把它放到 ErrSyncBusy 之后），这条会因为文案里出现「离职同步」而红。
func TestDingTalkSettings_ResetBaselineReportsResetBusy(t *testing.T) {
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: syncedDTSettings()},
		Updater:  up,
		Syncer:   &resetBusySyncer{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("另一个重置在跑时应回 409，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "离职同步正在进行") {
		t.Fatalf("重置忙不能被说成同步在跑：%s", body)
	}
	if !strings.Contains(body, "基线重置") {
		t.Fatalf("必须说明是另一个重置在跑：%s", body)
	}
	if up.resetBy != 0 {
		t.Fatal("被拒的请求不该写库")
	}
}

// rowProbeSettings 额外实现「配置种子行在不在」的探针。
type rowProbeSettings struct {
	fakeDTSettings
	exists    bool
	probeErr  error
	probeCall int
}

func (f *rowProbeSettings) SettingsRowExists(context.Context) (bool, error) {
	f.probeCall++
	return f.exists, f.probeErr
}

// TestDingTalkSettings_ResetBaselineReportsMissingSeedRow 守住「配置种子行缺失」
// 不会被报成「当前没有同步基线，无需重置」。
//
// 读路径对缺失的行是容忍的（回全关闭的默认值），所以 handler 读到的 before
// 与「从未同步过」一模一样。报成「无需重置」会让管理员以为一切正常，
// 而配置行根本不在——之后的保存与同步都会失败。
//
// 变异哨兵：把 handler 里那个 dingtalkSettingsRowProbe 前置检查删掉，
// 这条会因为拿到 409 而红。
func TestDingTalkSettings_ResetBaselineReportsMissingSeedRow(t *testing.T) {
	up := &fakeDTUpdater{}
	probe := &rowProbeSettings{fakeDTSettings: fakeDTSettings{cfg: syncedDTSettings()}, exists: false}
	h := &DingTalkSettingsHandler{
		Settings: probe,
		Updater:  up,
		Syncer:   &fakeDTSyncer{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("种子行缺失是数据问题，应回 500，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "种子行缺失") {
		t.Fatalf("必须说明是种子行缺失：%s", w.Body.String())
	}
	if up.resetBy != 0 {
		t.Fatal("种子行缺失时不该写库")
	}
	if probe.probeCall != 1 {
		t.Fatalf("必须真的问一次行在不在：probeCall=%d", probe.probeCall)
	}
}

// TestDingTalkSettings_ResetBaselineProbeErrorIs500 守住探针本身报错时不放行。
//
// 查环境本身报错必须回 500，不能当「不存在」放行——放行会写出一次假的重置。
func TestDingTalkSettings_ResetBaselineProbeErrorIs500(t *testing.T) {
	up := &fakeDTUpdater{}
	probe := &rowProbeSettings{
		fakeDTSettings: fakeDTSettings{cfg: syncedDTSettings()},
		probeErr:       errors.New("db down"),
	}
	h := &DingTalkSettingsHandler{
		Settings: probe,
		Updater:  up,
		Syncer:   &fakeDTSyncer{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("探针报错应回 500，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	if up.resetBy != 0 {
		t.Fatal("探针报错时不该写库")
	}
}

// TestDingTalkSettings_ResetBaselineRequiresSuperAdmin 守住写路径的权限档位。
func TestDingTalkSettings_ResetBaselineRequiresSuperAdmin(t *testing.T) {
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: syncedDTSettings()},
		Updater:  up,
		Syncer:   &fakeDTSyncer{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "dba"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403", w.Code)
	}
	if up.resetBy != 0 {
		t.Fatal("被拒的请求不应写库")
	}
}

// TestDingTalkSettings_GetExposesBaselineBroken 守住 GET 如实暴露「判据已失效」。
//
// 不暴露的话，页面永远显示「上次同步 0 人」而没有任何提示，管理员只会反复点
// 「立即同步」拿同一条错误。
//
// 变异哨兵：把 dingtalkSettingsView 里的 BaselineBroken 恒置 false，这条会红。
func TestDingTalkSettings_GetExposesBaselineBroken(t *testing.T) {
	broken := syncedDTSettings()
	broken.LastSyncCount = 0

	for _, tc := range []struct {
		name string
		cfg  model.DingTalkLoginSettings
		want bool
	}{{"判据失效", broken, true}, {"基线正常", syncedDTSettings(), false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := &DingTalkSettingsHandler{
				Settings: fakeDTSettings{cfg: tc.cfg},
				Updater:  &fakeDTUpdater{},
				Syncer:   &fakeDTSyncer{},
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/dingtalk-login/settings", nil)
			w := httptest.NewRecorder()
			newDTSettingsRouter(h, "superadmin").ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d", w.Code)
			}
			var body map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if body["baseline_broken"] != tc.want {
				t.Fatalf("baseline_broken = %v, want %v（body=%v）", body["baseline_broken"], tc.want, body)
			}
		})
	}
}

// TestDingTalkSettings_UpdateReadBackFailureKeepsSyncState 守住兜底视图不丢同步状态。
//
// last_sync_* 不在这次请求的表单里，兜底若丢掉，页面会把「上次同步 120 人」
// 显示成「从未同步 / 0 人」——管理员据此判断「基线还在不在」就错了。
//
// 变异哨兵：把兜底里的 LastSyncAt / LastSyncCount 继承去掉，这条会红。
func TestDingTalkSettings_UpdateReadBackFailureKeepsSyncState(t *testing.T) {
	n := 0
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: syncedDTSettings(), calls: &n, failAfter: 1},
		Updater:  &fakeDTUpdater{},
	}
	w := putDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/settings", map[string]any{
			"enabled": true, "redirect_uri": "https://new.example.com/cb",
			"sync_enabled": true, "sync_hour": 4,
		})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if n != 2 {
		t.Fatalf("应读两次配置（before / after），实际 %d 次", n)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["last_sync_count"] != float64(120) {
		t.Fatalf("兜底视图必须沿用 before 的同步状态：%v", body)
	}
	if _, ok := body["last_sync_at"]; !ok {
		t.Fatalf("兜底视图丢了 last_sync_at：%v", body)
	}
}

// fakeDTResetPair 同时充当 Settings 与 Updater，并且**真的落库**。
//
// 早先的 happy path 用例里 Settings 替身是值接收者、不落库，读回来的 after 仍是
// 未重置的旧配置，body 断言只能挪去「读不回来」那条用例——happy path 因此没有
// 任何哨兵（替身不守 store 语义，上层断言就是空转）。
type fakeDTResetPair struct {
	cfg model.DingTalkLoginSettings
	by  int64
	err error
	// raceNoBaseline 模拟「handler 读 before 时基线还在，落到 store 时已经没了」
	// 之外的另一种并发形态：store 侧守卫命中 0 行。替身必须守 store 语义，
	// 否则 handler 里那条 errors.Is(ErrDingTalkBaselineMissing) 永远走不到。
	raceNoBaseline bool
}

func (f *fakeDTResetPair) GetSettings(context.Context) (*model.DingTalkLoginSettings, error) {
	c := f.cfg
	return &c, nil
}

func (f *fakeDTResetPair) ResetSyncBaseline(_ context.Context, by int64) error {
	if f.err != nil {
		return f.err
	}
	if f.raceNoBaseline || f.cfg.LastSyncAt == nil {
		return store.ErrDingTalkBaselineMissing
	}
	f.by = by
	f.cfg.LastSyncAt, f.cfg.LastSyncCount = nil, 0
	return nil
}

func (f *fakeDTResetPair) UpdateSettings(_ context.Context, cfg *model.DingTalkLoginSettings, _ int64) error {
	f.cfg = *cfg
	return nil
}

func (f *fakeDTResetPair) ClearCredentials(_ context.Context, cfg *model.DingTalkLoginSettings, _ int64) error {
	f.cfg = *cfg
	return nil
}

// TestDingTalkSettings_ResetBaselineClearsView 守住 happy path 的响应体。
//
// 变异哨兵：把 handler 里「读回 after」那一步换成直接用 before，
// 这条会因为 last_sync_at 还在而红。
func TestDingTalkSettings_ResetBaselineClearsView(t *testing.T) {
	rec := withDTAuditor(t)
	pair := &fakeDTResetPair{cfg: syncedDTSettings()}
	h := &DingTalkSettingsHandler{
		Settings: pair,
		Updater:  pair,
		Syncer:   &fakeDTSyncer{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if pair.by != 1 {
		t.Fatalf("必须真的调用 ResetSyncBaseline，实际 by=%d", pair.by)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, ok := body["last_sync_at"]; ok {
		t.Fatalf("重置后不应再回 last_sync_at：%v", body)
	}
	if body["last_sync_count"] != float64(0) || body["baseline_broken"] != false {
		t.Fatalf("重置后的视图不对：%v", body)
	}
	if len(rec.events) != 1 || rec.events[0].Action != "dingtalk.baseline_reset" {
		t.Fatalf("应恰好一条 dingtalk.baseline_reset：%+v", rec.events)
	}
}

// TestDingTalkSettings_ResetBaselineRejectsWhenNoBaseline 守住「没有基线就不必重置」。
//
// 没有基线时下一轮本来就按首次同步处理；照样放行会让审计里多出一条
// 「重置基线 · 原在职 0 人」，而它并不对应任何一次真实的恢复动作。
//
// 变异哨兵：把 `before.LastSyncAt == nil` 那个分支去掉，这条会红。
func TestDingTalkSettings_ResetBaselineRejectsWhenNoBaseline(t *testing.T) {
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: activeDTSettings()}, // 从未同步过
		Updater:  up,
		Syncer:   &fakeDTSyncer{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("没有基线时应回 409，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	if up.resetBy != 0 {
		t.Fatal("没有基线时不该写库")
	}
}

// TestDingTalkSettings_GetExposesSyncRunning 守住 GET 如实回答「后台还有没有在跑」。
//
// 手动同步用的是独立 ctx，前端超时断开并不会取消它。没有这两个字段，第二个管理员
// 只会拿到 409「已有同步正在进行」，而他看到的界面是「没在跑」。
//
// 变异哨兵：把 fillSyncState 整个删掉（或把 SyncRunning 恒置 false），这条会红。
func TestDingTalkSettings_GetExposesSyncRunning(t *testing.T) {
	at := time.Date(2026, 12, 11, 2, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		name    string
		running bool
		wantAt  bool
	}{
		{"后台在跑", true, true},
		{"后台没在跑", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &DingTalkSettingsHandler{
				Settings: fakeDTSettings{cfg: activeDTSettings()},
				Updater:  &fakeDTUpdater{},
				Syncer:   &fakeDTSyncer{running: tc.running, startedAt: at},
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/dingtalk-login/settings", nil)
			w := httptest.NewRecorder()
			newDTSettingsRouter(h, "superadmin").ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d", w.Code)
			}
			var body map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if body["sync_running"] != tc.running {
				t.Fatalf("sync_running = %v, want %v（body=%v）", body["sync_running"], tc.running, body)
			}
			if _, has := body["sync_started_at"]; has != tc.wantAt {
				t.Fatalf("sync_started_at 存在性 = %v, want %v（body=%v）", has, tc.wantAt, body)
			}
		})
	}
}

// failingAuditRecorder 让 Record 一定失败。
type failingAuditRecorder struct{ calls int }

func (r *failingAuditRecorder) Record(context.Context, querysvc.AuditEvent) error {
	r.calls++
	return errors.New("audit table is down")
}

// TestAuditAccountEventCtx_LogsRecordFailure 守住审计写失败不会彻底静默。
//
// `_ = auditDeps.Record(...)` 会把错误完全吞掉：表现是「动作生效了、审计一条没落」，
// 而事后没有任何线索能解释为什么少了这条记录。审计不能阻断请求，但必须留一行日志。
//
// 变异哨兵：把 auditAccountEventCtx 里的 `if err := ...; err != nil { log.Printf }`
// 改回 `_ =`，这条会红。
func TestAuditAccountEventCtx_LogsRecordFailure(t *testing.T) {
	var buf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	rec := &failingAuditRecorder{}
	prev := auditDeps
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(prev) })

	auditAccountEventCtx(context.Background(), nil, 1, "admin",
		"dingtalk.sync", "dingtalk:1", map[string]any{"disabled": 1})

	if rec.calls != 1 {
		t.Fatalf("应调用一次 Record，实际 %d", rec.calls)
	}
	if !strings.Contains(buf.String(), "record failed") {
		t.Fatalf("写审计失败必须留日志，实际日志：%q", buf.String())
	}
}

// TestDingTalkSettings_ResetBaselineWithoutSyncer 守住「没装配同步任务」时回 503。
//
// 没有 Syncer 就没有锁可持，handler 会退化成完全无互斥的「先查再写」——
// 而那正是 ResetBaseline 存在的理由要挡住的东西。宁可 503，也不能静默写库。
//
// 变异哨兵：把 handler 里的 `h.Syncer == nil` 守卫去掉，这条会因为拿到 200 而红。
func TestDingTalkSettings_ResetBaselineWithoutSyncer(t *testing.T) {
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: syncedDTSettings()},
		Updater:  up,
		Syncer:   nil,
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if up.resetBy != 0 {
		t.Fatal("没装配同步任务时绝不能写库（那会退化成完全无互斥的先查再写）")
	}
}

// TestDingTalkSettings_ResetBaselineAuditSurvivesCanceledRequest 守住重置的审计
// 不随请求 ctx 一起消失。
//
// 重置此刻已经提交：客户端一断开（关页面 / 网关超时）请求 ctx 就被取消，用它写
// 审计必然失败，而 auditAccountEventCtx 吞掉错误——「谁重置了基线」这条记录静默
// 丢掉，事后没人能解释为什么同步又按首次处理。
//
// 变异哨兵：把 ResetBaseline 的审计改回 auditAccountEvent（用请求 ctx），这条会红：
// rec.ctxErrs[0] 会是 context.Canceled。
func TestDingTalkSettings_ResetBaselineAuditSurvivesCanceledRequest(t *testing.T) {
	rec := withDTAuditor(t)
	pair := &fakeDTResetPair{cfg: syncedDTSettings()}
	h := &DingTalkSettingsHandler{
		Settings: pair,
		Updater:  pair,
		Syncer:   &fakeDTSyncer{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/dingtalk-login/reset-baseline",
		strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	newDTSettingsRouter(h, "superadmin").ServeHTTP(w, req)

	if pair.by != 1 {
		t.Fatalf("重置必须真的落库（否则这条用例测不到审计）：by=%d", pair.by)
	}
	if len(rec.events) != 1 || rec.events[0].Action != "dingtalk.baseline_reset" {
		t.Fatalf("重置已提交，审计必须落库：%+v", rec.events)
	}
	if rec.ctxErrs[0] != nil {
		t.Fatalf("审计必须另起 ctx（请求 ctx 已取消）：%v", rec.ctxErrs[0])
	}
}

// TestDingTalkSettings_ResetBaselineStoreGuardRejects 守住「store 侧判定」这条独立路径。
//
// handler 的前置检查是在锁外读 before 再决定；并发窗口里基线可能刚好被写没（或
// 刚好被写入），此时只有 store 的 WHERE 能给出正确结论。
//
// 变异哨兵：把 handler 里 errors.Is(resetErr, store.ErrDingTalkBaselineMissing)
// 那个分支去掉，这条会因为拿到 500 而红。
func TestDingTalkSettings_ResetBaselineStoreGuardRejects(t *testing.T) {
	rec := withDTAuditor(t)
	pair := &fakeDTResetPair{cfg: syncedDTSettings(), raceNoBaseline: true}
	h := &DingTalkSettingsHandler{
		Settings: pair,
		Updater:  pair,
		Syncer:   &fakeDTSyncer{},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if pair.cfg.LastSyncAt == nil {
		t.Fatal("被拒的请求不该清掉基线")
	}
	if len(rec.events) != 0 {
		t.Fatalf("没重置成功就不该写审计：%+v", rec.events)
	}
}

// degradeSyncer 只实现 RunNow / SyncRunning / Resetting，**不实现** ResetBaseline：
// 让 handler 走「先查再写」那条退化路径，同时又能回答「锁是被重置占着的」。
type degradeSyncer struct {
	running   bool
	startedAt time.Time
	resetting bool
	res       dingtalk.SyncResult
	err       error
}

func (f *degradeSyncer) RunNow(context.Context) (dingtalk.SyncResult, error) {
	return f.res, f.err
}

func (f *degradeSyncer) SyncRunning() (bool, time.Time) { return f.running, f.startedAt }

func (f *degradeSyncer) Resetting() bool { return f.resetting }

// TestDingTalkSettings_GetExposesResetRunning 守住 GET 能区分「在跑的是同步」与
// 「在跑的是基线重置」。
//
// 两者对按钮的禁用效果一样，但给管理员的指引完全不同：说成同步会让他去审计里
// 找一条根本不存在的同步记录。
//
// 变异哨兵：把 fillSyncState 里的 `v.ResetRunning = running && rs.Resetting()`
// 去掉（或去掉 `running &&`），这条会红。
func TestDingTalkSettings_GetExposesResetRunning(t *testing.T) {
	at := time.Date(2026, 12, 11, 2, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		name      string
		running   bool
		resetting bool
		want      bool
	}{
		{"重置占着锁", true, true, true},
		{"同步占着锁", true, false, false},
		// 没在跑时 resetting 不该单独把字段点亮：它只在持锁期间为真，
		// 出现「没在跑却在重置」的状态只会让页面自相矛盾。
		{"没在跑", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &DingTalkSettingsHandler{
				Settings: fakeDTSettings{cfg: activeDTSettings()},
				Updater:  &fakeDTUpdater{},
				Syncer:   &fakeDTSyncer{running: tc.running, startedAt: at, resetting: tc.resetting},
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/dingtalk-login/settings", nil)
			w := httptest.NewRecorder()
			newDTSettingsRouter(h, "superadmin").ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d", w.Code)
			}
			var body map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			// 必须是 bool：只判「字段存在」的话，值写成字符串 / null 都测不出来。
			got, ok := body["reset_running"].(bool)
			if !ok {
				t.Fatalf("reset_running 必须是布尔值，实际 %T（body=%v）", body["reset_running"], body)
			}
			if got != tc.want {
				t.Fatalf("reset_running = %v, want %v（body=%v）", got, tc.want, body)
			}
		})
	}
}

// TestDingTalkSettings_ResetBaselineDegradedPathSaysReset 守住退化路径（替身没实现
// ResetBaseline）上，「锁被重置占着」也不会被说成「已有一次离职同步正在进行」。
//
// 变异哨兵：把 handler 退化路径里 `rs.Resetting()` 那个分支去掉，这条会红。
func TestDingTalkSettings_ResetBaselineDegradedPathSaysReset(t *testing.T) {
	up := &fakeDTUpdater{}
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: syncedDTSettings()},
		Updater:  up,
		Syncer:   &degradeSyncer{running: true, startedAt: time.Now(), resetting: true},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/reset-baseline", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("重置在跑时应回 409，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "离职同步正在进行") {
		t.Fatalf("重置忙不能被说成同步在跑：%s", body)
	}
	if !strings.Contains(body, "基线重置") {
		t.Fatalf("必须说明是另一个重置在跑：%s", body)
	}
	if up.resetBy != 0 {
		t.Fatal("有重置在跑时不能写库")
	}
}

// TestDingTalkSettings_SyncBusyDueToResetSaysReset 守住手动同步被「重置占着锁」
// 挡住时，文案不把重置说成同步。
//
// 变异哨兵：把 Sync 里 `rs.Resetting()` 那个分支去掉，这条会红。
func TestDingTalkSettings_SyncBusyDueToResetSaysReset(t *testing.T) {
	h := &DingTalkSettingsHandler{
		Settings: fakeDTSettings{cfg: syncedDTSettings()},
		Updater:  &fakeDTUpdater{},
		Syncer: &fakeDTSyncer{
			err:       dingtalk.ErrSyncBusy,
			running:   true,
			startedAt: time.Now(),
			resetting: true,
		},
	}
	w := postDingTalkJSON(t, newDTSettingsRouter(h, "superadmin"),
		"/api/v1/dingtalk-login/sync", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("锁被重置占着时应回 409，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "离职同步正在进行") {
		t.Fatalf("重置占着锁不能被说成同步在跑：%s", body)
	}
	if !strings.Contains(body, "基线") {
		t.Fatalf("必须说明是基线重置挡住了：%s", body)
	}
}
