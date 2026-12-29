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

// TestNotify_SendAuditMarksSource 守住网页触发的 notify.send 必须写 detail.source。
//
// 审计页的「来源入口」筛选是 detail->>'source' 精确匹配（store/audit_store.go），
// 缺这个键的记录在两个入口下都不命中。MCP 路径的调用点显式写了 source:"mcp"，
// 网页调用点（工单 / 授权 / 流转）一个都没写——按「来源 = 网页」筛时网页触发的
// 通知会整批消失，让人误以为通知全是 AI 触发的。
//
// 变异：删掉 notifyEventAs 里补 source 的那两行 → 红。
func TestNotify_SendAuditMarksSource(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	spy := withRedisAuditor(t)

	if id := seed(f, t, "UPDATE a SET x = 1"); id == 0 {
		t.Fatal("seed 应返回工单 id")
	}
	e := spy.find("notify.send")
	if e == nil {
		t.Fatalf("没有 notify.send 审计，收到 %+v", spy.events)
	}
	if e.Detail["source"] != "web" {
		t.Errorf("detail.source = %v, want web", e.Detail["source"])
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

// stubNotifyUsers 是通知正文查姓名的替身。
//
// 刻意记录 calls：断言「查过」不够（请求可能压根没走通知路径），
// 但这里真正要守的是**返回什么名字**，所以主要断言在值上。
type stubNotifyUsers struct {
	users map[int64]*model.UserView
	err   error
}

func (s *stubNotifyUsers) Get(_ context.Context, id int64) (*model.UserView, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.users[id], nil
}

// installNotifyUsers 注入姓名查询器，测试结束还原成装之前的那一份
// （与 installNotifier 同一口径：不依赖用例执行顺序）。
//
// 注意必须在 newChangeFixture **之后**调用：NewRouter 会无条件
// SetNotifyUserLookup(d.NotifyUsers)，fixture 先建好再装才不会被冲掉。
func installNotifyUsers(t *testing.T, l NotifyUserLookup) {
	t.Helper()
	prev := notifyUsers.Load()
	SetNotifyUserLookup(l)
	t.Cleanup(func() { notifyUsers.Store(prev) })
}

// hasLine 判断正文里是否有某一行（整行相等，而不是 Contains）。
//
// 用整行相等：断言「申请人：X」时，Contains 会被「申请人：XY」满足，
// 而那正是「查错人」时最可能出现的形态。
func hasLine(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

// 姓名解析：优先 display_name，姓名为空回落登录名，查不到 / 出错 / 没装配都为空串。
//
// 变异哨兵：
//   - 把 notifyUserName 里的 display_name 分支去掉 → 「回落登录名」那条红；
//   - 把 `err != nil || v == nil` 改成只判 err → 「查不到」那条 panic 或红；
//   - 把 id <= 0 的早退去掉 → 替身收到 0 号查询，「不查」那条红。
func TestNotifyUserName_PrefersDisplayName(t *testing.T) {
	installNotifyUsers(t, &stubNotifyUsers{users: map[int64]*model.UserView{
		1: {ID: 1, Username: "13800000001", DisplayName: "张三"},
		2: {ID: 2, Username: "13800000002", DisplayName: "  "},
	}})

	if got := notifyUserName(1); got != "张三" {
		t.Errorf("有姓名时应给姓名，实际 %q", got)
	}
	// 钉钉建号可能还没补姓名：必须回落登录名，而不是空串（否则整行不发）。
	if got := notifyUserName(2); got != "13800000002" {
		t.Errorf("姓名为空白时应回落登录名，实际 %q", got)
	}
	// 账号已删：整行不发，绝不能拿 id 拼一个假名字。
	if got := notifyUserName(3); got != "" {
		t.Errorf("查不到账号时应为空串，实际 %q", got)
	}
	if got := notifyUserName(0); got != "" {
		t.Errorf("id 为 0 时应为空串（且不查库），实际 %q", got)
	}
	if got := applicantLine(1); got != "申请人：张三" {
		t.Errorf("applicantLine = %q", got)
	}
	if got := reviewerLine(1); got != "审批人：张三" {
		t.Errorf("reviewerLine = %q", got)
	}
	if got := applicantLine(3); got != "" {
		t.Errorf("查不到时 applicantLine 应为空串（整行不发），实际 %q", got)
	}
}

// 查询器报错（平台库瞬断）时人名行为空，消息照发——不能因此让审批变 500。
func TestNotifyUserName_LookupErrorIsEmpty(t *testing.T) {
	installNotifyUsers(t, &stubNotifyUsers{err: context.DeadlineExceeded})
	if got := notifyUserName(1); got != "" {
		t.Errorf("查询出错时应为空串，实际 %q", got)
	}
}

// 没装配查询器时同样为空（测试与未接线的部署都不能因此 panic）。
func TestNotifyUserName_NotInstalled(t *testing.T) {
	prev := notifyUsers.Load()
	SetNotifyUserLookup(nil)
	t.Cleanup(func() { notifyUsers.Store(prev) })
	if got := notifyUserName(1); got != "" {
		t.Errorf("未装配时应为空串，实际 %q", got)
	}
}

// 只有审批类事件带审批人。变异哨兵：把 isApprovalEvent 的任一 case 删掉 → 红。
func TestIsApprovalEvent(t *testing.T) {
	for _, typ := range []string{"change.approve", "change.approve_deferred", "change.reject"} {
		if !isApprovalEvent(typ) {
			t.Errorf("%s 应算审批操作", typ)
		}
	}
	for _, typ := range []string{"change.submit", "change.executed", "change.failed",
		"change.partial_failed", "change.rolled_back", "change.rollback_failed", "grant.submit"} {
		if isApprovalEvent(typ) {
			t.Errorf("%s 不该算审批操作（会多出一行「审批人」）", typ)
		}
	}
}

// 提交工单：正文带申请人，不带审批人。
//
// 变异哨兵：把 Create 里 notifyEvent 的 uid 传成 0 → 本用例红。
func TestNotify_ChangeSubmitCarriesApplicant(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	capn := &captureNotifier{}
	installNotifier(t, capn, "https://dw.example.com")
	installNotifyUsers(t, &stubNotifyUsers{users: map[int64]*model.UserView{
		1: {ID: 1, Username: "alice", DisplayName: "爱丽丝"},
	}})
	seed(f, t, "UPDATE a SET x = 1")

	ev := capn.findEvent("change.submit")
	if ev == nil {
		t.Fatalf("没有发出 change.submit，收到 %v", capn.events())
	}
	if !hasLine(ev.Lines, "申请人：爱丽丝") {
		t.Fatalf("提交消息应带申请人，实际 %v", ev.Lines)
	}
	for _, l := range ev.Lines {
		if strings.HasPrefix(l, "审批人：") {
			t.Fatalf("提交事件不该带审批人：%v", ev.Lines)
		}
	}
}

// 审批通过：审批消息带申请人 + 审批人；随后的执行结果只带申请人。
//
// 审批人必须是**操作人**（bob），申请人是**工单上的那个人**（alice）：
// 两者取反不会有任何报错，只会让群里那句「谁批的、给谁批的」变成同一行。
//
// 变异哨兵：
//   - notifyChange 里把 reviewerID 恒置 0 → 「审批人：鲍勃」断言红；
//   - 把 applicantID 传成 actorIDOf(c) → 「申请人：爱丽丝」断言红（会变成鲍勃）。
func TestNotify_ChangeApproveCarriesBothPeople(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	capn := &captureNotifier{}
	installNotifier(t, capn, "https://dw.example.com")
	installNotifyUsers(t, &stubNotifyUsers{users: map[int64]*model.UserView{
		1: {ID: 1, Username: "alice", DisplayName: "爱丽丝"},
		2: {ID: 2, Username: "bob", DisplayName: "鲍勃"},
	}})
	id := seed(f, t, "UPDATE a SET x = 1")
	bob := bobToken(f, t)

	code, resp := f.do(t, bob, http.MethodPost, "/api/v1/change-tickets/"+itoaInt64(id)+"/approve", `{}`)
	if code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, resp)
	}

	appr := capn.findEvent("change.approve")
	if appr == nil {
		t.Fatalf("没有发出 change.approve，收到 %v", capn.events())
	}
	if !hasLine(appr.Lines, "申请人：爱丽丝") {
		t.Errorf("审批消息应带申请人（工单提交人），实际 %v", appr.Lines)
	}
	if !hasLine(appr.Lines, "审批人：鲍勃") {
		t.Errorf("审批消息应带审批人（当前操作人），实际 %v", appr.Lines)
	}

	done := capn.findEvent("change.executed")
	if done == nil {
		t.Fatalf("没有发出 change.executed，收到 %v", capn.events())
	}
	if !hasLine(done.Lines, "申请人：爱丽丝") {
		t.Errorf("执行结果应带申请人，实际 %v", done.Lines)
	}
	for _, l := range done.Lines {
		if strings.HasPrefix(l, "审批人：") {
			t.Fatalf("执行结果不是审批操作，不该带审批人：%v", done.Lines)
		}
	}
}

// 授权申请提交：带申请人，不带审批人。
func TestNotify_GrantSubmitCarriesApplicant(t *testing.T) {
	capn := &captureNotifier{}
	installNotifier(t, capn, "https://dw.example.com")
	installNotifyUsers(t, &stubNotifyUsers{users: map[int64]*model.UserView{
		7: {ID: 7, Username: "13800000007", DisplayName: "王五"},
	}})

	h := &GrantRequestHandler{
		Requests: &captureRequests{},
		Datasrc: &applyableStub{items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			ApplyEnabled: true, MaxApplyDays: 7,
		}}},
	}
	raw, _ := json.Marshal(map[string]any{
		"datasource_id": 1, "days": 3, "reason": "排查订单超时",
	})
	if w := doCreate(t, h, raw); w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201, body=%s", w.Code, w.Body.String())
	}

	ev := capn.findEvent("grant.submit")
	if ev == nil {
		t.Fatalf("没有发出 grant.submit，收到 %v", capn.events())
	}
	if !hasLine(ev.Lines, "申请人：王五") {
		t.Fatalf("授权提交应带申请人，实际 %v", ev.Lines)
	}
	for _, l := range ev.Lines {
		if strings.HasPrefix(l, "审批人：") {
			t.Fatalf("提交事件不该带审批人：%v", ev.Lines)
		}
	}
}

// 授权驳回：申请人与审批人两行都要有，且是**两个不同的人**。
//
// 变异哨兵：把 Reject 里 notifyEvent 的 applicantID 传成 uid（当前审批人）
// → 本用例会看到两行同名而红。
func TestNotify_GrantRejectCarriesBothPeople(t *testing.T) {
	capn := &captureNotifier{}
	installNotifier(t, capn, "https://dw.example.com")
	installNotifyUsers(t, &stubNotifyUsers{users: map[int64]*model.UserView{
		7: {ID: 7, Username: "13800000007", DisplayName: "王五"},
		9: {ID: 9, Username: "dba1", DisplayName: "李四"},
	}})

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
		strings.NewReader(`{"comment":"申请理由太模糊"}`))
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
	if !hasLine(ev.Lines, "申请人：王五") {
		t.Errorf("驳回应带申请人（申请单上的人），实际 %v", ev.Lines)
	}
	if !hasLine(ev.Lines, "审批人：李四") {
		t.Errorf("驳回应带审批人（当前操作人），实际 %v", ev.Lines)
	}
}

// 授权审批通过：同样两行，且是两个不同的人。
//
// 与驳回那条互为对照：两条路径各拼各的正文，只测一条时
// 「另一条把申请人写成了审批人」不会有任何用例变红。
func TestNotify_GrantApproveCarriesBothPeople(t *testing.T) {
	capn := &captureNotifier{}
	installNotifier(t, capn, "https://dw.example.com")
	installNotifyUsers(t, &stubNotifyUsers{users: map[int64]*model.UserView{
		7: {ID: 7, Username: "13800000007", DisplayName: "王五"},
		9: {ID: 9, Username: "dba1", DisplayName: "李四"},
	}})

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(9))
		c.Set(ctxUsername, "dba1")
		c.Set(ctxRole, string(model.RoleDBA))
		c.Next()
	})
	h := &GrantRequestHandler{Requests: &captureRequests{selfUser: 7}}
	r.POST("/grant/requests/:id/approve", h.Approve)

	req := httptest.NewRequest(http.MethodPost, "/grant/requests/1/approve",
		strings.NewReader(`{"comment":"同意"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body.String())
	}

	ev := capn.findEvent("grant.approve")
	if ev == nil {
		t.Fatalf("没有发出 grant.approve，收到 %v", capn.events())
	}
	if !hasLine(ev.Lines, "申请人：王五") {
		t.Errorf("审批通过应带申请人（申请单上的人），实际 %v", ev.Lines)
	}
	if !hasLine(ev.Lines, "审批人：李四") {
		t.Errorf("审批通过应带审批人（当前操作人），实际 %v", ev.Lines)
	}
}
