package httpapi

import (
	"context"
	"sync"
	"testing"
	"time"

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

// TestMCP_SubmitChangeNotifiesAndAudits 守住这个回归：**通过 MCP 提工单必须发钉钉消息**。
//
// 原来的问题很具体：MCP 的 submitChange 只调 createTicket，而审计与
// notifyEvent 都写在网页的 ChangeTicketHandler.Create 里。于是「工单落库了、
// DBA 群里一条消息都没有」——功能缺失，且没有任何测试会红，
// 因为没有任何一条用例从 MCP 入口走完整条链路。
//
// 断言三件事：
//  1. 通知真的发出去了，正文含工单号与数据源名；
//  2. 链接指向审批页，且 ticket 参数正确；
//  3. 审计里有 change.submit，且 source=mcp（回答「这单是脚本提的还是网页点的」）。
func TestMCP_SubmitChangeNotifiesAndAudits(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	audit := &memAuditRecorder{}

	// MCP 侧直接调工具函数：这条路径不经过 gin，正是它漏掉通知的原因。
	// ensureVisible 是所有 MCP 工具的统一前置判定，必须给上 Metadata，
	// 否则 submitChange 连 createTicket 都进不去（回「元数据服务未配置」）。
	d := &MCPDeps{Metadata: visibleMetadata(f.datasrc), Change: f.handler, Audit: audit}
	id := appmcp.Identity{UserID: 42, Username: "alice", Role: appmodel.RoleDeveloper}

	out, err := d.submitChange(context.Background(), id, appmcp.CreateTicketInput{
		DatasourceID: 1,
		Database:     "shop",
		Description:  "修数据",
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
	if ev.URL == "" || !contains(ev.URL, itoaInt64(out.TicketID)) {
		t.Errorf("链接里没有工单号 %d: %q", out.TicketID, ev.URL)
	}
	body := ""
	for _, l := range ev.Lines {
		body += l + "\n"
	}
	if !contains(body, "mysql主库") {
		t.Errorf("正文缺少数据源名: %q", body)
	}
	if !contains(body, itoaInt64(out.TicketID)) {
		t.Errorf("正文缺少工单号: %q", body)
	}
	// 正文不能带 SQL 与变更说明：群消息会被转发、截图。
	if contains(body, "UPDATE t") || contains(body, "修数据") {
		t.Errorf("正文泄漏了 SQL 或变更说明: %q", body)
	}

	recs := audit.byAction("change.submit")
	if len(recs) != 1 {
		t.Fatalf("审计里 change.submit 条数 = %d, want 1", len(recs))
	}
	r := recs[0]
	if r.ObjectType != "ticket" || r.ObjectID != out.TicketID {
		t.Errorf("审计主体 = %s/%d, want ticket/%d", r.ObjectType, r.ObjectID, out.TicketID)
	}
	if r.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", r.Detail["source"])
	}
	if r.Detail["sql"] != "UPDATE t SET x = 1" {
		t.Errorf("detail.sql = %v（与网页那条同名同义）", r.Detail["sql"])
	}
	if r.ActorID != 42 || r.ActorName != "alice" {
		t.Errorf("操作人 = %d/%s, want 42/alice", r.ActorID, r.ActorName)
	}
}

// TestMCP_SubmitChangeNotifyFailureDoesNotFailTool 守住「工单已落库，
// 通知渠道坏了也不能让模型以为没建成」——否则模型重试就是第二张单。
func TestMCP_SubmitChangeNotifyFailureDoesNotFailTool(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	cap := &captureNotifier{fail: true}
	installNotifier(t, cap, "https://dw.example.com")

	d := &MCPDeps{Metadata: visibleMetadata(f.datasrc), Change: f.handler}
	_, err := d.submitChange(context.Background(), appmcp.Identity{
		UserID: 42, Username: "alice", Role: appmodel.RoleDeveloper,
	}, appmcp.CreateTicketInput{
		DatasourceID: 1, Database: "shop", Description: "修数据",
		Statements: []string{"UPDATE t SET x = 1"},
	})
	if err != nil {
		t.Fatalf("通知失败不该让工具调用失败: %v", err)
	}
}

// TestMCP_SubmitChangeWithoutAuditStillWorks 守住装配缺失时的降级：
// 没给 Audit 时工单照样能建（只记日志），不影响主流程。
func TestMCP_SubmitChangeWithoutAuditStillWorks(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	d := &MCPDeps{Metadata: visibleMetadata(f.datasrc), Change: f.handler} // Audit 故意留 nil
	out, err := d.submitChange(context.Background(), appmcp.Identity{
		UserID: 42, Username: "alice", Role: appmodel.RoleDeveloper,
	}, appmcp.CreateTicketInput{
		DatasourceID: 1, Database: "shop", Description: "修数据",
		Statements: []string{"UPDATE t SET x = 1"},
	})
	if err != nil || out == nil || out.TicketID == 0 {
		t.Fatalf("err=%v out=%+v", err, out)
	}
	// 等一小会儿，确保异步通知（如果有）不会在测试结束后才写审计
	time.Sleep(10 * time.Millisecond)
}

// visibleMetadata 造一个「任何身份都能看见任何一个数据源」的 MetadataHandler，
// 把测试的注意力留在通知与审计上（可见性本身另有专门用例）。
func visibleMetadata(ds *memDatasources) *MetadataHandler {
	return &MetadataHandler{
		Store:    &grantStorer{memDatasources: ds, scopes: []string{"*:*"}},
		Enforcer: &recordingEnforcer{allowed: false},
	}
}

func contains(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
