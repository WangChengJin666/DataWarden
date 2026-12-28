package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
)

// grantCaptured 记录授权四件套工具把哪些参数搬给了下层。
type grantCaptured struct {
	applyableCalls int
	gotGrant       GrantRequestInput
	gotCancelID    int64
	events         []CallEvent
}

// grantDeps 在 fakeDeps 之上补齐四个授权能力。
func grantDeps(c *grantCaptured) Deps {
	d := fakeDeps(&captured{})
	d.ListApplyable = func(_ context.Context, _ Identity) ([]ApplyableDatasource, error) {
		c.applyableCalls++
		return []ApplyableDatasource{
			{ID: 3, Name: "订单库", Type: "mysql", MaxApplyDays: 7},
			{ID: 4, Name: "用户库", Type: "postgresql", MaxApplyDays: 3, Applied: true, OpenQuery: true},
		}, nil
	}
	d.RequestGrant = func(_ context.Context, _ Identity, in GrantRequestInput) (*GrantRequestResult, error) {
		c.gotGrant = in
		return &GrantRequestResult{
			RequestID: 11, DatasourceName: "订单库", Days: in.Days, CanExport: in.CanExport,
		}, nil
	}
	d.ListGrantRequests = func(_ context.Context, _ Identity) ([]GrantRequestItem, error) {
		return []GrantRequestItem{{
			ID: 11, DatasourceID: 3, DatasourceName: "订单库", Days: 3,
			Reason: "排查问题", Status: "pending",
			CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		}}, nil
	}
	d.CancelGrantRequest = func(_ context.Context, _ Identity, requestID int64) error {
		c.gotCancelID = requestID
		return nil
	}
	d.Record = func(_ context.Context, _ Identity, ev CallEvent) {
		c.events = append(c.events, ev)
	}
	return d
}

func grantCtx() context.Context {
	return WithIdentity(context.Background(), Identity{UserID: 1, Role: model.RoleDeveloper})
}

// TestGrantTools_PassThrough 断言工具层只做搬运：参数原样交给下层，
// 结果原样带回，且每次调用都留一条 mcp.call 审计。
func TestGrantTools_PassThrough(t *testing.T) {
	c := &grantCaptured{}
	s := New(grantDeps(c), 0)
	ctx := grantCtx()

	_, out, err := s.listApplyable(ctx, nil, listApplyableIn{})
	if err != nil {
		t.Fatalf("listApplyable: %v", err)
	}
	if c.applyableCalls != 1 {
		t.Errorf("下层被调用 %d 次, want 1", c.applyableCalls)
	}
	if len(out.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(out.Items))
	}
	// applied / open_query / max_apply_days 是模型决定「要不要申请、填几天」
	// 的全部依据，必须原样带到结构化输出里。
	if out.Items[1].ID != 4 || !out.Items[1].Applied || !out.Items[1].OpenQuery || out.Items[1].MaxApplyDays != 3 {
		t.Errorf("items[1] = %+v", out.Items[1])
	}
	if !strings.Contains(out.Hint, "request_grant") {
		t.Errorf("hint 必须告诉模型下一步用哪个工具: %q", out.Hint)
	}

	_, gOut, err := s.requestGrant(ctx, nil, requestGrantIn{
		DatasourceID: 3, Days: 5, Reason: "排查问题", CanExport: true,
	})
	if err != nil {
		t.Fatalf("requestGrant: %v", err)
	}
	if c.gotGrant.DatasourceID != 3 || c.gotGrant.Days != 5 ||
		c.gotGrant.Reason != "排查问题" || !c.gotGrant.CanExport {
		t.Errorf("下层收到的入参 = %+v", c.gotGrant)
	}
	if gOut.RequestID != 11 || gOut.Status != "pending" {
		t.Errorf("out = %+v, want request_id 11 / pending", gOut)
	}
	// 不能让模型以为申请提交 = 权限到手。
	if !strings.Contains(gOut.Note, "审批") {
		t.Errorf("note 必须写明还要审批: %q", gOut.Note)
	}

	_, lOut, err := s.listGrantRequests(ctx, nil, listGrantRequestsIn{})
	if err != nil {
		t.Fatalf("listGrantRequests: %v", err)
	}
	if len(lOut.Items) != 1 || lOut.Items[0].ID != 11 || lOut.Items[0].Status != "pending" {
		t.Fatalf("items = %+v", lOut.Items)
	}
	// created_at 必须序列化成非空字符串：留零值会让模型以为「没有时间」。
	if lOut.Items[0].CreatedAt == "" {
		t.Error("created_at 为空")
	}

	_, cOut, err := s.cancelGrantRequest(ctx, nil, cancelGrantRequestIn{RequestID: 11})
	if err != nil {
		t.Fatalf("cancelGrantRequest: %v", err)
	}
	if c.gotCancelID != 11 {
		t.Errorf("下层收到的 request_id = %d, want 11", c.gotCancelID)
	}
	if cOut.Status != "canceled" {
		t.Errorf("out = %+v, want canceled", cOut)
	}
	// 撤销的是「申请」，不是已生效的授权——这句话必须留着，
	// 否则模型会去撤销一张已批的单子来「收回权限」。
	if !strings.Contains(cOut.Note, "DBA") {
		t.Errorf("note 必须写明已批授权只能由 DBA 收回: %q", cOut.Note)
	}

	// 四个工具各留一条 mcp.call 审计：漏掉任何一个，那个工具就是审计盲区。
	if len(c.events) != 4 {
		t.Fatalf("mcp.call 事件 = %d, want 4: %+v", len(c.events), c.events)
	}
	wantTools := []string{
		"list_applyable_datasources", "request_grant", "list_grant_requests", "cancel_grant_request",
	}
	for i, want := range wantTools {
		if c.events[i].Tool != want || !c.events[i].OK {
			t.Errorf("事件[%d] = %+v, want %s 成功", i, c.events[i], want)
		}
	}
}

// TestGrantTools_ParamErrorsAreAudited 守住「参数错误也要留痕」：
// 模型在循环里反复提交空理由 / 不存在的 id，审计里必须看得到。
//
// 同时钉住「校验在 invoke 之内」：把校验挪到 invoke 外面，这些失败调用
// 就会从审计里消失。
func TestGrantTools_ParamErrorsAreAudited(t *testing.T) {
	c := &grantCaptured{}
	s := New(grantDeps(c), 0)
	ctx := grantCtx()

	if _, _, err := s.requestGrant(ctx, nil, requestGrantIn{DatasourceID: 3, Days: 5, Reason: "   "}); err == nil {
		t.Fatal("空 reason 应当失败")
	}
	if _, _, err := s.requestGrant(ctx, nil, requestGrantIn{DatasourceID: 0, Days: 5, Reason: "r"}); err == nil {
		t.Fatal("datasource_id 为 0 应当失败")
	}
	if _, _, err := s.cancelGrantRequest(ctx, nil, cancelGrantRequestIn{RequestID: 0}); err == nil {
		t.Fatal("request_id 为 0 应当失败")
	}
	if c.gotGrant.DatasourceID != 0 || c.gotCancelID != 0 {
		t.Error("参数错误时不该调用下层")
	}
	if len(c.events) != 3 {
		t.Fatalf("事件数 = %d, want 3", len(c.events))
	}
	for _, ev := range c.events {
		if ev.OK || ev.ErrText == "" {
			t.Errorf("失败事件必须带原因: %+v", ev)
		}
	}
}

// TestGrantTools_NilDepsDoNotPanic 守住装配缺失时不 panic。
//
// 四个授权能力是可选注入的（老调用方 / 只测查询的用例不装），工具注册却
// 是无条件的：模型一旦调过来，nil 函数被调用就是 panic。
// 这里要求它变成一条普通错误——mcp 层不重写判定，但也不能崩。
func TestGrantTools_NilDepsDoNotPanic(t *testing.T) {
	s := New(Deps{Record: func(context.Context, Identity, CallEvent) {}}, 0)
	ctx := grantCtx()

	if _, _, err := s.listApplyable(ctx, nil, listApplyableIn{}); err == nil {
		t.Error("ListApplyable 未装配时应当报错而不是 panic")
	}
	if _, _, err := s.requestGrant(ctx, nil, requestGrantIn{DatasourceID: 3, Days: 1, Reason: "r"}); err == nil {
		t.Error("RequestGrant 未装配时应当报错而不是 panic")
	}
	if _, _, err := s.listGrantRequests(ctx, nil, listGrantRequestsIn{}); err == nil {
		t.Error("ListGrantRequests 未装配时应当报错而不是 panic")
	}
	if _, _, err := s.cancelGrantRequest(ctx, nil, cancelGrantRequestIn{RequestID: 1}); err == nil {
		t.Error("CancelGrantRequest 未装配时应当报错而不是 panic")
	}
}
