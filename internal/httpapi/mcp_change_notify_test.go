package httpapi

import (
	"context"
	"strings"
	"sync"
	"testing"

	appmcp "github.com/opensourceprj/datawarden/internal/mcp"
	appmodel "github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// memAuditRecorder 收集审计事件，用来断言「MCP 建单也留痕了」。
type memAuditRecorder struct {
	mu  sync.Mutex
	got []querysvc.AuditEvent
}

func (m *memAuditRecorder) Record(_ context.Context, e querysvc.AuditEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.got = append(m.got, e)
	return nil
}

func (m *memAuditRecorder) byAction(action string) []querysvc.AuditEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []querysvc.AuditEvent{}
	for _, e := range m.got {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

// installAudit 把审计器同时接到两条路径上：
// MCPDeps.Audit（change.submit 走这里）与包级 auditDeps（notify.send 走
// auditEventCtx，读的是包级变量）。只接一条的话，测试会以为「notify.send
// 没落」是 bug，其实是断言看错了地方。
func installAudit(t *testing.T, rec EventRecorder) {
	t.Helper()
	// 保存/恢复原值（与 withRedisAuditor / withMCPAuditor 同口径）：
	// 包级 auditDeps 是全包共享的，直接置 nil 会让外层已经装了 auditor 的用例
	// 在内层 cleanup 之后静默少写审计——当前没有嵌套，但语义必须一致。
	prev := auditDeps
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(prev) })
}

// mcpChangeDeps 造一套「能走完建单链路」的 MCP 依赖。
//
// ensureVisible 是所有 MCP 工具的统一前置判定，必须给上 Metadata，
// 否则 submitChange 连 createTicket 都进不去（回「元数据服务未配置」）。
func mcpChangeDeps(f *changeFixture, audit EventRecorder) *MCPDeps {
	return &MCPDeps{
		Metadata: &MetadataHandler{
			Store:    &grantStorer{memDatasources: f.datasrc, scopes: []string{"*:*"}},
			Enforcer: &recordingEnforcer{allowed: false},
		},
		Change: f.handler,
		Audit:  audit,
	}
}

// TestMCP_SubmitChangeNotifiesAndAudits 守住这个回归：**通过 MCP 提工单必须发钉钉消息**。
//
// 原来的问题很具体：MCP 的 submitChange 只调 createTicket，而审计与
// notifyEvent 都写在网页的 ChangeTicketHandler.Create 里。于是「工单落库了、
// DBA 群里一条消息都没有」——功能缺失，且没有任何测试会红，
// 因为没有任何一条用例从 MCP 入口走完整条链路。
//
// 断言四件事：
//  1. 通知真的发出去了，正文含工单号与数据源名，且不含 SQL / 变更说明；
//  2. 链接指向审批页，且 ticket 参数正确；
//  3. 审计里有 change.submit，三元组与网页口径一致，且 source=mcp；
//  4. notify.send 审计**也存在**。它走的是 auditEventCtx 那条路，而 MCP
//     没有 gin 上下文——早先那里直接 c.ClientIP()，nil 时 panic 被 recover
//     吞成一行日志：通知发出去了，但审计一条都没落，且没人看得出来。
func TestMCP_SubmitChangeNotifiesAndAudits(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	d := mcpChangeDeps(f, audit)
	id := appmcp.Identity{
		UserID: 42, Username: "alice", Role: appmodel.RoleDeveloper,
		IP: "10.0.0.9", UA: "claude-desktop/1.0",
	}

	out, err := d.submitChange(context.Background(), id, appmcp.CreateTicketInput{
		// 说明带首尾空格：落库与审计都必须用 trim 后的值
		DatasourceID: 1,
		Database:     "shop",
		Description:  "  修数据  ",
		Statements:   []string{"UPDATE t SET x = 1"},
	})
	if err != nil {
		t.Fatalf("submitChange: %v", err)
	}
	if out == nil || out.TicketID == 0 {
		t.Fatalf("no ticket id: %+v", out)
	}

	ev := cap.findEvent("change.submit")
	if ev == nil {
		t.Fatalf("MCP 建单没有发出 change.submit，收到 %v", cap.events())
	}
	if !strings.Contains(ev.URL, "/changes/review?ticket=") ||
		!strings.Contains(ev.URL, itoaInt64(out.TicketID)) {
		t.Errorf("链接不对: %q", ev.URL)
	}
	body := strings.Join(ev.Lines, "\n")
	if !strings.Contains(body, "mysql主库") {
		t.Errorf("正文缺少数据源名: %q", body)
	}
	if !strings.Contains(body, itoaInt64(out.TicketID)) {
		t.Errorf("正文缺少工单号: %q", body)
	}
	// 正文不能带 SQL 与变更说明：群消息会被转发、截图。
	if strings.Contains(body, "UPDATE t") || strings.Contains(body, "修数据") {
		t.Errorf("正文泄漏了 SQL 或变更说明: %q", body)
	}

	// ---- change.submit：与网页那条逐字段等价 ----
	recs := audit.byAction("change.submit")
	if len(recs) != 1 {
		t.Fatalf("审计里 change.submit 条数 = %d, want 1", len(recs))
	}
	r := recs[0]
	if r.Object != "datasource:1" || r.ObjectType != "ticket" || r.ObjectID != out.TicketID {
		t.Errorf("审计主体 = %q / %s/%d, want datasource:1 / ticket/%d",
			r.Object, r.ObjectType, r.ObjectID, out.TicketID)
	}
	if r.ActorID != 42 || r.ActorName != "alice" {
		t.Errorf("操作人 = %d/%s, want 42/alice", r.ActorID, r.ActorName)
	}
	// ActorRole 必须落成角色名。model.Role 与 string 之间少一次转换
	// 就是一段乱码，而编译不会报。
	if r.ActorRole != "developer" {
		t.Errorf("actor_role = %q, want developer", r.ActorRole)
	}
	if r.IP != "10.0.0.9" || r.UserAgent != "claude-desktop/1.0" {
		t.Errorf("来源 = %s / %s，应记令牌调用方的真实来源", r.IP, r.UserAgent)
	}
	if r.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", r.Detail["source"])
	}
	if r.Detail["sql"] != "UPDATE t SET x = 1" {
		t.Errorf("detail.sql = %v（与网页那条同名同义）", r.Detail["sql"])
	}
	// 说明要用落库值（trim 过），否则按说明检索会漏掉 MCP 的单子
	if r.Detail["description"] != "修数据" {
		t.Errorf("detail.description = %q, want 修数据（trim 后的落库值）",
			r.Detail["description"])
	}

	// ---- notify.send：这条走 auditEventCtx，MCP 没有 gin 上下文 ----
	sends := audit.byAction("notify.send")
	if len(sends) != 1 {
		t.Fatalf("notify.send 条数 = %d, want 1（漏了就是 nil ctx 被 panic 吞掉）", len(sends))
	}
	s := sends[0]
	if s.ActorID != 42 || s.ActorName != "alice" {
		t.Errorf("通知审计的操作人 = %d/%s，应与 change.submit 是同一个人",
			s.ActorID, s.ActorName)
	}
	if s.Detail["event"] != "change.submit" || s.Detail["ok"] != true {
		t.Errorf("通知审计明细 = %v", s.Detail)
	}
	if s.Detail["source"] != "mcp" {
		t.Errorf("通知审计 detail.source = %v, want mcp", s.Detail["source"])
	}
	// 带 ticket_id 的通知审计也要提级到 ticket，才能与业务审计串起来
	if s.ObjectType != "ticket" || s.ObjectID != out.TicketID {
		t.Errorf("通知审计主体 = %s/%d, want ticket/%d", s.ObjectType, s.ObjectID, out.TicketID)
	}
	// 没有 gin 上下文：IP/UA 落空串，而不是崩掉或记成别的请求的
	if s.IP != "" || s.UserAgent != "" {
		t.Errorf("nil ctx 下 IP/UA 应为空，得到 %q / %q", s.IP, s.UserAgent)
	}
}

// TestMCP_SubmitChangeNotifyFailureDoesNotFailTool 守住「工单已落库，
// 通知渠道坏了也不能让模型以为没建成」——否则模型重试就是第二张单。
func TestMCP_SubmitChangeNotifyFailureDoesNotFailTool(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{fail: true}
	installNotifier(t, cap, "https://dw.example.com")
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	d := mcpChangeDeps(f, audit)
	_, err := d.submitChange(context.Background(), appmcp.Identity{
		UserID: 42, Username: "alice", Role: appmodel.RoleDeveloper,
	}, appmcp.CreateTicketInput{
		DatasourceID: 1, Database: "shop", Description: "修数据",
		Statements: []string{"UPDATE t SET x = 1"},
	})
	if err != nil {
		t.Fatalf("通知失败不该让工具调用失败: %v", err)
	}
	// 失败也要留痕：这是「渠道挂了但没人知道」的唯一线索
	sends := audit.byAction("notify.send")
	if len(sends) != 1 || sends[0].Detail["ok"] != false {
		t.Fatalf("通知失败时应有 1 条 ok=false 的 notify.send，得到 %+v", sends)
	}
	// 业务审计不受通知失败影响
	if len(audit.byAction("change.submit")) != 1 {
		t.Error("通知失败不该影响 change.submit 审计")
	}
}

// TestMCP_SubmitChangeWithoutAuditStillWorks 守住装配缺失时的降级：
// 没给 Audit 时工单照样能建（只记日志），不影响主流程。
//
// 这是 MCPDeps 里**唯一**允许 nil 的依赖：其余 nil 都是 fail-closed。
// 理由见 writeTicketAudit 的注释——工单已经落库，报错会让模型重试。
func TestMCP_SubmitChangeWithoutAuditStillWorks(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	// 显式声明「本用例不看通知」，不去依赖上一个用例 cleanup 后的包级状态
	installNotifier(t, &captureNotifier{}, "")
	d := mcpChangeDeps(f, nil)
	out, err := d.submitChange(context.Background(), appmcp.Identity{
		UserID: 42, Username: "alice", Role: appmodel.RoleDeveloper,
	}, appmcp.CreateTicketInput{
		DatasourceID: 1, Database: "shop", Description: "修数据",
		Statements: []string{"UPDATE t SET x = 1"},
	})
	if err != nil || out == nil || out.TicketID == 0 {
		t.Fatalf("err=%v out=%+v", err, out)
	}
}

// TestMCP_SubmitChangeFailureSendsNothing 守住反向：建单失败时
// 不该给群里发一条「有新工单待审批」，也不该写 change.submit。
//
// 这条容易漏：两件事都写在 createTicket 之后，而出错分支提前 return 的
// 位置对不对，只有从失败路径进来才看得出。
func TestMCP_SubmitChangeFailureSendsNothing(t *testing.T) {
	f := newChangeFixture(t, "developer", true) // readOnly：探写权限必失败
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	d := mcpChangeDeps(f, audit)
	_, err := d.submitChange(context.Background(), appmcp.Identity{
		UserID: 42, Username: "alice", Role: appmodel.RoleDeveloper,
	}, appmcp.CreateTicketInput{
		DatasourceID: 1, Database: "shop", Description: "修数据",
		Statements: []string{"UPDATE t SET x = 1"},
	})
	if err == nil {
		t.Fatal("只读账号提工单应当失败")
	}
	if ev := cap.findEvent("change.submit"); ev != nil {
		t.Errorf("建单失败却发了通知: %+v", ev)
	}
	if n := len(audit.byAction("change.submit")); n != 0 {
		t.Errorf("建单失败却写了 change.submit 审计（%d 条）", n)
	}
}
