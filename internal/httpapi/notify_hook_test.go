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
	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// captureNotifier 记录收到的通知，可注入失败。
type captureNotifier struct {
	mu   sync.Mutex
	got  []notify.Event
	fail bool
}

func (c *captureNotifier) Name() string { return "capture" }

func (c *captureNotifier) Notify(_ context.Context, e notify.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, e)
	if c.fail {
		return context.DeadlineExceeded
	}
	return nil
}

func (c *captureNotifier) events() []notify.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]notify.Event, len(c.got))
	copy(out, c.got)
	return out
}

// findEvent 按事件名取第一条，没有就返回 nil。
func (c *captureNotifier) findEvent(typ string) *notify.Event {
	for _, e := range c.events() {
		if e.Type == typ {
			cp := e
			return &cp
		}
	}
	return nil
}

// installNotifier 注入通知器与平台地址，测试结束**还原成装之前的那一份**。
//
// 早先这里固定还原成 nil。串行跑看不出问题，但那是靠「用例顺序恰好合适」
// 撑着：某个用例若没调它，读到的就是上一个用例留下的状态。还原成旧值之后，
// 每个用例看到的都是「自己装了什么」，不再依赖执行顺序。
func installNotifier(t *testing.T, n notify.Notifier, baseURL string) {
	t.Helper()
	prev := notifyDeps.Load()
	SetNotifier(n, baseURL)
	t.Cleanup(func() { notifyDeps.Store(prev) })
}

// 提交工单 → 发 change.submit，链接指向 /changes/review?ticket=<id>。
func TestNotify_ChangeSubmit(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	// 关闭审计无关依赖（auditDeps 为 nil 时只记日志），只验证通知。
	id := seed(f, t, "UPDATE a SET x = 1")

	ev := cap.findEvent("change.submit")
	if ev == nil {
		t.Fatalf("没有发出 change.submit，收到 %v", cap.events())
	}
	if !strings.Contains(ev.URL, "/changes/review?ticket=") {
		t.Errorf("链接不对: %q", ev.URL)
	}
	if !strings.Contains(ev.URL, itoaInt64(id)) {
		t.Errorf("链接里没有工单号 %d: %q", id, ev.URL)
	}
	if ev.Source != "change" {
		t.Errorf("source = %q, want change", ev.Source)
	}
}

// 审批通过 → 发 change.approve + 执行结果事件。
func TestNotify_ChangeApproveAndResult(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	id := seed(f, t, "UPDATE a SET x = 1")
	bob := bobToken(f, t)

	code, resp := f.do(t, bob, http.MethodPost, "/api/v1/change-tickets/"+itoaInt64(id)+"/approve", `{}`)
	if code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, resp)
	}
	if cap.findEvent("change.approve") == nil {
		t.Fatalf("没有发出 change.approve，收到 %v", cap.events())
	}
	// 执行成功 → 有结论，必须有结果通知（群里要看到「做完了」）
	if cap.findEvent("change.executed") == nil {
		t.Fatalf("没有发出 change.executed，收到 %v", cap.events())
	}
}

// 驳回工单 → change.reject；理由不进消息体。
func TestNotify_ChangeReject(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	id := seed(f, t, "UPDATE a SET x = 1")
	bob := bobToken(f, t)

	code, resp := f.do(t, bob, http.MethodPost, "/api/v1/change-tickets/"+itoaInt64(id)+"/reject",
		`{"comment":"影响面太大，先分批"}`)
	if code != http.StatusOK {
		t.Fatalf("reject = %d %v", code, resp)
	}
	ev := cap.findEvent("change.reject")
	if ev == nil {
		t.Fatalf("没有发出 change.reject，收到 %v", cap.events())
	}
	// 驳回原因是审批人的自由文本，可能提到具体的人与行为，不能进群消息
	for _, l := range ev.Lines {
		if strings.Contains(l, "影响面太大") {
			t.Fatalf("驳回理由不应进消息体: %v", ev.Lines)
		}
	}
}

// 网页入口的 change.submit 审计记的是**落库后**的说明（trim 过），
// 与 MCP 那条同源。这条用例拦住「两边各记一份，谁改了另一处不知道」。
func TestNotify_ChangeSubmitAuditUsesTrimmedDescription(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	rec := &memAuditRecorder{}
	installAudit(t, rec)

	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	body := `{"datasource_id":1,"database":"shop","description":"  上线  ",` +
		`"statements":[{"sql_text":"UPDATE a SET x = 1"}]}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", code, resp)
	}

	recs := rec.byAction("change.submit")
	if len(recs) != 1 {
		t.Fatalf("change.submit 条数 = %d, want 1", len(recs))
	}
	if got := recs[0].Detail["description"]; got != "上线" {
		t.Errorf("detail.description = %q, want 上线（落库值，已 trim）", got)
	}
	// 网页那条也带 source，按来源过滤时才不会只剩脚本提的单子
	if got := recs[0].Detail["source"]; got != "web" {
		t.Errorf("detail.source = %v, want web", got)
	}
}

// 通知失败照样写 notify.send 审计（ok=false），且不影响接口返回。
func TestNotify_FailureStillAudited(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{fail: true}
	installNotifier(t, cap, "https://dw.example.com")
	rec := &ctxCheckAuditor{}
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(nil) })

	// 提交要连数据源做快照，用 seed 的完整路径
	id := seed(f, t, "UPDATE a SET x = 1")
	if id == 0 {
		t.Fatal("seed 应返回工单 id")
	}

	var seen *querysvc.AuditEvent
	for i := range rec.events {
		if rec.events[i].Action == "notify.send" {
			seen = &rec.events[i]
			break
		}
	}
	if seen == nil {
		t.Fatalf("没有 notify.send 审计，收到 %+v", rec.events)
	}
	if seen.Detail["ok"] != false {
		t.Errorf("ok 应为 false，得到 %v", seen.Detail["ok"])
	}
	if seen.Detail["event"] != "change.submit" {
		t.Errorf("event = %v, want change.submit", seen.Detail["event"])
	}
	if seen.Detail["error"] == nil {
		t.Error("失败时应记录 error 字段，便于排障")
	}
}

// 没配渠道（nil）时一条通知都不发，也不能 panic。
func TestNotify_DisabledByDefault(t *testing.T) {
	SetNotifier(nil, "")
	t.Cleanup(func() { SetNotifier(nil, "") })
	f := newChangeFixture(t, "developer", false)
	if id := seed(f, t, "UPDATE a SET x = 1"); id == 0 {
		t.Fatal("未配置通知不应影响提交")
	}
}

// 正文只由事件给的行组成：不含 SQL 文本，也不含变更说明。
func TestNotify_ContentStaysMinimal(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	seed(f, t, "UPDATE secret_table SET token = 'abc'")

	ev := cap.findEvent("change.submit")
	if ev == nil {
		t.Fatal("没有发出 change.submit")
	}
	for _, l := range ev.Lines {
		if strings.Contains(l, "secret_table") || strings.Contains(l, "UPDATE") {
			t.Fatalf("SQL 正文不能进消息体: %v", ev.Lines)
		}
	}
	if !strings.Contains(ev.Title, "数据变更") {
		t.Errorf("标题应是人话: %q", ev.Title)
	}
}

// 没有 NOTIFY_BASE_URL 时不带链接（不能发出本机地址）。
func TestNotify_NoBaseURLNoLink(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "")
	seed(f, t, "UPDATE a SET x = 1")

	ev := cap.findEvent("change.submit")
	if ev == nil {
		t.Fatal("没有发出 change.submit")
	}
	if ev.URL != "" {
		t.Fatalf("未配置地址时不应带链接，得到 %q", ev.URL)
	}
	h := notifyTitle("change.submit")
	if h == "" {
		t.Fatal("标题不能为空")
	}
}

// 授权申请提交 → grant.submit，链接 /review?request=<id>。
//
// 沿用工单侧那套 captureNotifier：通知是横切能力，两个来源的事件
// 应该在同一份断言口径下验证（标题是人话、正文不含自由文本、链接可回放）。
func TestNotify_GrantSubmit(t *testing.T) {
	capn := &captureNotifier{}
	installNotifier(t, capn, "https://dw.example.com")

	store := &captureRequests{}
	h := &GrantRequestHandler{
		Requests: store,
		Datasrc: &applyableStub{items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			ApplyEnabled: true, MaxApplyDays: 7,
		}}},
	}
	raw, _ := json.Marshal(map[string]any{
		"datasource_id": 1, "days": 3, "reason": "排查订单超时，涉及客户手机号", "can_export": true,
	})
	if w := doCreate(t, h, raw); w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201, body=%s", w.Code, w.Body.String())
	}

	ev := capn.findEvent("grant.submit")
	if ev == nil {
		t.Fatalf("没有发出 grant.submit，收到 %v", capn.events())
	}
	if !strings.Contains(ev.URL, "/review?request=1") {
		t.Errorf("链接应指向授权审批页: %q", ev.URL)
	}
	body := strings.Join(ev.Lines, "\n")
	// 申请理由是申请人自己写的自由文本，可能带业务背景甚至凭据，不能进群消息
	if strings.Contains(body, "客户手机号") {
		t.Fatalf("申请理由不能进消息体: %v", ev.Lines)
	}
	// 导出诉求必须让审批人看见——它决定数据能不能被带走
	if !strings.Contains(body, "导出") {
		t.Errorf("含导出诉求时应显式提示: %v", ev.Lines)
	}
	if !strings.Contains(body, "数据源：shop") {
		t.Errorf("正文应带数据源名: %v", ev.Lines)
	}
}

// 授权驳回 → grant.reject；审批意见不进消息体。
func TestNotify_GrantReject(t *testing.T) {
	capn := &captureNotifier{}
	installNotifier(t, capn, "https://dw.example.com")

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(9))
		c.Set(ctxUsername, "dba1")
		c.Set(ctxRole, string(model.RoleDBA))
		c.Next()
	})
	h := &GrantRequestHandler{Requests: &captureRequests{selfUser: 7}}
	r.POST("/grant/requests/:id/reject", h.Reject)

	req := httptest.NewRequest(http.MethodPost, "/grant/requests/1/reject",
		strings.NewReader(`{"comment":"申请理由太模糊，说明用途再提"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("reject = %d %s", w.Code, w.Body.String())
	}

	ev := capn.findEvent("grant.reject")
	if ev == nil {
		t.Fatalf("没有发出 grant.reject，收到 %v", capn.events())
	}
	for _, l := range ev.Lines {
		if strings.Contains(l, "太模糊") {
			t.Fatalf("审批意见不能进消息体: %v", ev.Lines)
		}
	}
}

// panicNotifier 模拟「渠道实现有 bug」：Notify 直接 panic。
//
// 这不是假想：通知链路在审批请求路径上，任何一次 nil 解引用 / 类型断言失败
// 都会让 gin.Recovery 把已经生效的审批回成 500——用户看到「报错了」，
// 大概率会再点一次通过。所以这里要锁住「通知 panic 不影响业务响应」。
type panicNotifier struct{}

func (panicNotifier) Name() string { return "panic" }
func (panicNotifier) Notify(context.Context, notify.Event) error {
	panic("boom: notifier bug")
}

// 渠道 panic 时审批仍然 200，且工单真的被执行了。
func TestNotify_PanicDoesNotBreakApprove(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	// 注意是经 Safe 包过的：NewRouter 装配时会这么做
	installNotifier(t, Safe(panicNotifier{}), "https://dw.example.com")
	id := seed(f, t, "UPDATE a SET x = 1")
	bob := bobToken(f, t)

	code, resp := f.do(t, bob, http.MethodPost, "/api/v1/change-tickets/"+itoaInt64(id)+"/approve", `{}`)
	if code != http.StatusOK {
		t.Fatalf("通知 panic 不应影响审批，得到 %d %v", code, resp)
	}
	if st := f.tickets.items[id].Status; st != model.TicketExecuted {
		t.Fatalf("工单应已执行，实际 %s", st)
	}
}

// 审计实现 panic 同样不能影响响应：审批、执行、回滚都是「已经生效之后才写审计」。
func TestAudit_PanicDoesNotBreakApprove(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	SetAuditor(panicAuditor{})
	t.Cleanup(func() { SetAuditor(nil) })
	id := seed(f, t, "UPDATE a SET x = 1")
	bob := bobToken(f, t)

	code, resp := f.do(t, bob, http.MethodPost, "/api/v1/change-tickets/"+itoaInt64(id)+"/approve", `{}`)
	if code != http.StatusOK {
		t.Fatalf("审计 panic 不应影响审批，得到 %d %v", code, resp)
	}
}

type panicAuditor struct{}

func (panicAuditor) Record(context.Context, querysvc.AuditEvent) error {
	panic("boom: auditor bug")
}

// notifyChange 拿到 nil 工单时静默返回，不 panic。
func TestNotifyChange_NilTicketIsNoop(t *testing.T) {
	h := &ChangeTicketHandler{Datasrc: &memDatasources{}}
	h.notifyChange(nil, "change.executed", nil, []string{"工单：#1"})
}

// Safe(nil) 必须原样返回 nil：装配时「没配通知」这条路径不能被改变。
func TestSafe_NilStaysNil(t *testing.T) {
	if Safe(nil) != nil {
		t.Fatal("Safe(nil) 应返回 nil")
	}
}
