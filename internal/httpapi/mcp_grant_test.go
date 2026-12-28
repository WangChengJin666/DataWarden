package httpapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/authz"
	appmcp "github.com/opensourceprj/datawarden/internal/mcp"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// mcpGrantStore 是授权申请 store 的替身，覆盖 MCP 四个授权工具会走到的每个方法。
//
// 刻意不复用 grant_request_handler_test.go 里的 captureRequests：那个替身的
// Cancel 恒返回 nil、Get 只在自审用例下返回非 nil，用它测「撤销失败后要归因」
// 这条路径会永远走不到归因分支——替身不守语义，测试就是空转。
type mcpGrantStore struct {
	got []model.GrantRequest
	// applied 模拟「当前用户在这些数据源上已有待审申请或生效授权」。
	applied    map[int64]bool
	appliedErr error
	createErr  error
	cancelErr  error
	// get / getErr 控制撤销失败后的归因查询。
	get    *model.GrantRequest
	getErr error

	listByUser []model.GrantRequest
	listErr    error

	nextID int64

	// 记录每次调用收到的 userID：这两个方法**按用户收窄**是越权防线本身，
	// 替身把它们丢掉的话，「把 id.UserID 改成 0 或常量」这类缺陷不会有任何
	// 用例变红（实测：本文件原先三个方法都写成 `_`，OnlyMine 那条用例是空转）。
	lastListUserID    int64
	lastAppliedUserID int64
	lastCancelUserID  int64
}

func (m *mcpGrantStore) Create(_ context.Context, r *model.GrantRequest) (int64, error) {
	if m.createErr != nil {
		return 0, m.createErr
	}
	m.got = append(m.got, *r)
	if m.nextID == 0 {
		m.nextID = 1
	}
	return m.nextID, nil
}

func (m *mcpGrantStore) Get(_ context.Context, id int64) (*model.GrantRequest, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	if m.get == nil {
		return nil, errors.New("grant request not found")
	}
	return m.get, nil
}

func (m *mcpGrantStore) ListByStatus(_ context.Context, _ string, _ int) ([]model.GrantRequest, error) {
	return nil, nil
}

func (m *mcpGrantStore) ListByUser(_ context.Context, userID int64, _ int) ([]model.GrantRequest, error) {
	m.lastListUserID = userID
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.listByUser, nil
}

func (m *mcpGrantStore) AppliedDatasourceIDs(_ context.Context, userID int64) (map[int64]bool, error) {
	m.lastAppliedUserID = userID
	if m.appliedErr != nil {
		return nil, m.appliedErr
	}
	if m.applied == nil {
		return map[int64]bool{}, nil
	}
	return m.applied, nil
}

func (m *mcpGrantStore) Approve(_ context.Context, _, _ int64, _ string) (*model.Grant, error) {
	return nil, errors.New("not used")
}

func (m *mcpGrantStore) Reject(_ context.Context, _, _ int64, _ string) error { return nil }

func (m *mcpGrantStore) Cancel(_ context.Context, _ int64, userID int64) error {
	m.lastCancelUserID = userID
	return m.cancelErr
}

// actionable 判断一条错误是否「模型改参数就能解决」。
func actionable(err error) bool {
	var uie appmcp.UserInputError
	return errors.As(err, &uie) && uie.UserActionable()
}

func grantDeps(st GrantRequestStore, ds ApplyableDatasourceLister, audit EventRecorder) *MCPDeps {
	return &MCPDeps{GrantRequests: st, Applyable: ds, Audit: audit}
}

func devIdentity() appmcp.Identity {
	return appmcp.Identity{UserID: 42, Username: "alice", Role: model.RoleDeveloper, IP: "10.0.0.9", UA: "claude/1.0"}
}

// TestMCP_RequestGrant_LandsAndNotifies 走一次成功的申请提交，断言四件事：
//  1. 落库口径与网页一致（scope 固定为整数据源、user_id 来自令牌身份）；
//  2. 群通知真的发出去了，正文含单号与数据源名，**不含申请理由**；
//  3. 链接指向审批页且带 request 参数；
//  4. notify.send 审计落库（它走 auditEventCtx，MCP 没有 gin 上下文）。
//
// 变异哨兵：把 afterGrantRequested 删掉 → 第 2/3/4 条红；
// 把 Scope 改成调用方可控 → 第 1 条红。
func TestMCP_RequestGrant_LandsAndNotifies(t *testing.T) {
	st := &mcpGrantStore{}
	ds := &applyableStub{items: []model.Datasource{{
		ID: 1, Name: "订单库", Type: model.TypeMySQL,
		ApplyEnabled: true, MaxApplyDays: 7,
	}}}
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	d := grantDeps(st, ds, audit)
	out, err := d.requestGrant(context.Background(), devIdentity(), appmcp.GrantRequestInput{
		DatasourceID: 1, Days: 3, Reason: "排查线上订单状态不一致", CanExport: true,
	})
	if err != nil {
		t.Fatalf("requestGrant: %v", err)
	}
	if out == nil || out.RequestID != 1 {
		t.Fatalf("out = %+v, want RequestID 1", out)
	}
	if len(st.got) != 1 {
		t.Fatalf("应当落库 1 条申请，实际 %d 条", len(st.got))
	}
	got := st.got[0]
	if got.Scope != authz.ScopeAllDatabases {
		t.Errorf("落库 scope = %q, want %q（申请粒度是数据源）", got.Scope, authz.ScopeAllDatabases)
	}
	if got.UserID != 42 {
		t.Errorf("落库 user_id = %d, want 42（身份必须来自令牌，不是参数）", got.UserID)
	}
	if got.Days != 3 || !got.CanExport || got.Reason != "排查线上订单状态不一致" {
		t.Errorf("落库内容 = %+v, want days=3 can_export=true 原理由", got)
	}

	ev := cap.findEvent("grant.submit")
	if ev == nil {
		t.Fatalf("MCP 申请没有发出 grant.submit，收到 %v", cap.events())
	}
	if !strings.Contains(ev.URL, "/review?request=1") {
		t.Errorf("链接不对: %q", ev.URL)
	}
	body := strings.Join(ev.Lines, "\n")
	if !strings.Contains(body, "订单库") || !strings.Contains(body, "#1") {
		t.Errorf("正文缺少数据源名或单号: %q", body)
	}
	// 申请理由是自由文本（可能带业务背景甚至账号），绝不能进群消息。
	if strings.Contains(body, "订单状态不一致") {
		t.Errorf("群消息泄露了申请理由: %q", body)
	}
	// 导出是数据外带能力，审批人必须看见。
	if !strings.Contains(body, "导出") {
		t.Errorf("申请了导出权限，正文却没写: %q", body)
	}

	sends := audit.byAction("notify.send")
	if len(sends) != 1 {
		t.Fatalf("notify.send 审计 = %d 条, want 1（c=nil 时 auditEventCtx 必须不 panic）", len(sends))
	}
	if sends[0].Detail["source"] != "mcp" {
		t.Errorf("notify.send detail.source = %v, want mcp", sends[0].Detail["source"])
	}
	// 与网页 Create 同口径：提交申请不写 grant.* 业务审计（只有 notify.send）。
	if n := len(audit.byAction("grant.submit")); n != 0 {
		t.Errorf("多写了 grant.submit 业务审计 %d 条（网页入口没有，两边口径必须一致）", n)
	}
}

// TestMCP_RequestGrant_Rejections 逐条钉住拒绝文案。
//
// 每条都断言**具体文案**而不是「非 nil」：这些都是 409 语义的业务拒绝，
// 模型完全靠文案决定下一步（换数据源 / 改天数 / 直接去查），文案被改坏
// 不会有任何编译错。
//
// 同时断言「一条都没落库」——校验顺序写反时，容易出现「先落库再校验」的
// 情况，那会往审批队列里塞一张 DBA 没法处理的单子。
func TestMCP_RequestGrant_Rejections(t *testing.T) {
	base := func() *applyableStub {
		return &applyableStub{items: []model.Datasource{{
			ID: 1, Name: "订单库", Type: model.TypeMySQL,
			ApplyEnabled: true, MaxApplyDays: 7,
		}}}
	}
	cases := []struct {
		name     string
		mutate   func(st *mcpGrantStore, ds *applyableStub)
		role     model.Role
		in       appmcp.GrantRequestInput
		wantText string
		// internal 表示这条必须是**内部故障**（脱敏给模型），不能被当成
		// 「改参数就能解决」——把平台库瞬断报成「数据源不存在」会把人
		// 引去核对数据源名甚至找管理员重建。
		internal bool
	}{
		{
			name:     "管理角色无需申请",
			role:     model.RoleDBA,
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 3, Reason: "r"},
			wantText: "当前角色已拥有全部数据源的查询权限，无需提交授权申请",
		},
		{
			name:     "免申请数据源",
			mutate:   func(_ *mcpGrantStore, ds *applyableStub) { ds.items[0].OpenQuery = true },
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 3, Reason: "r"},
			wantText: "该数据源已开启免申请查询，无需提交授权申请，可以直接查询",
		},
		{
			// 顺序哨兵：open_query 必须排在 apply_enabled 之前。
			// 两者同时为真时若先判 apply_enabled，模型会被告知「不开放申请」，
			// 而真相是「免申请、直接可查」。
			name: "免申请优先于不开放申请",
			mutate: func(_ *mcpGrantStore, ds *applyableStub) {
				ds.items[0].OpenQuery = true
				ds.items[0].ApplyEnabled = false
			},
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 3, Reason: "r"},
			wantText: "该数据源已开启免申请查询，无需提交授权申请，可以直接查询",
		},
		{
			// 与「不存在」**同一句**：分档会让模型按 id 枚举出
			// 「apply_enabled=false 的数据源存在」（其余 MCP 工具靠
			// ensureVisible 堵的就是这个口子）。
			name:     "不开放申请",
			mutate:   func(_ *mcpGrantStore, ds *applyableStub) { ds.items[0].ApplyEnabled = false },
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 3, Reason: "r"},
			wantText: "该数据源不存在或未开放授权申请",
		},
		{
			name:     "天数为 0",
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 0, Reason: "r"},
			wantText: "days 必须在 1 到 7 之间",
		},
		{
			name:     "天数超上限",
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 8, Reason: "r"},
			wantText: "days 必须在 1 到 7 之间",
		},
		{
			name:     "重复申请",
			mutate:   func(st *mcpGrantStore, _ *applyableStub) { st.applied = map[int64]bool{1: true} },
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 3, Reason: "r"},
			wantText: "该数据源已有待审批的申请或生效中的授权，无需重复申请",
		},
		{
			name:     "理由为空",
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 3, Reason: "   "},
			wantText: "reason 必填：审批人只看得见这个理由",
		},
		{
			name:     "数据源不存在",
			in:       appmcp.GrantRequestInput{DatasourceID: 999, Days: 3, Reason: "r"},
			wantText: "该数据源不存在或未开放授权申请",
		},
		{
			name:     "读数据源失败",
			mutate:   func(_ *mcpGrantStore, ds *applyableStub) { ds.getErr = errors.New("connection reset") },
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 3, Reason: "r"},
			internal: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := &mcpGrantStore{}
			ds := base()
			if c.mutate != nil {
				c.mutate(st, ds)
			}
			d := grantDeps(st, ds, nil)
			id := devIdentity()
			if c.role != "" {
				id.Role = c.role
			}
			_, err := d.requestGrant(context.Background(), id, c.in)
			if err == nil {
				t.Fatal("应当被拒绝，实际成功")
			}
			if c.internal {
				if actionable(err) {
					t.Errorf("平台库故障被当成了用户可解决的问题: %v", err)
				}
				// 原文只进日志：redactNativeError 遮不住 `relation "grant_request"`
				// 这类无点号标识，回给模型等于把内部结构写进对话记录。
				if strings.Contains(err.Error(), "connection reset") {
					t.Errorf("内部错误原文漏给模型: %v", err)
				}
			} else {
				if err.Error() != c.wantText {
					t.Errorf("文案 = %q, want %q", err.Error(), c.wantText)
				}
				if !actionable(err) {
					t.Errorf("业务拒绝必须实现 UserActionable，否则会被脱敏成一句「查询失败」: %v", err)
				}
			}
			if len(st.got) != 0 {
				t.Errorf("被拒的申请不该落库，实际落了 %d 条", len(st.got))
			}
		})
	}
}

// TestMCP_RequestGrant_AppliedLookupFailureStillCreates 钉住降级方向：
// 「已申请」集合查不到时**放行**（与网页 `err == nil && applied[...]` 同口径）。
// 反过来做（查失败就拒）会把平台库瞬断变成「申请提交不了」。
func TestMCP_RequestGrant_AppliedLookupFailureStillCreates(t *testing.T) {
	st := &mcpGrantStore{appliedErr: errors.New("connection reset")}
	ds := &applyableStub{items: []model.Datasource{{
		ID: 1, Name: "订单库", Type: model.TypeMySQL, ApplyEnabled: true, MaxApplyDays: 7,
	}}}
	d := grantDeps(st, ds, nil)
	if _, err := d.requestGrant(context.Background(), devIdentity(), appmcp.GrantRequestInput{
		DatasourceID: 1, Days: 3, Reason: "r",
	}); err != nil {
		t.Fatalf("查不到已申请集合时应当放行: %v", err)
	}
	if len(st.got) != 1 {
		t.Errorf("应当落库 1 条，实际 %d 条", len(st.got))
	}
	if st.lastAppliedUserID != 42 {
		t.Errorf("AppliedDatasourceIDs 收到的 userID = %d, want 42", st.lastAppliedUserID)
	}
}

// TestMCP_ListApplyable 断言列表的三个信息：applied 标记、open_query、max_apply_days。
//
// 这三个字段是模型决定「要不要申请 / 填几天」的全部依据，缺一个它就会
// 提交一张必然被拒的单子。
func TestMCP_ListApplyable(t *testing.T) {
	st := &mcpGrantStore{applied: map[int64]bool{2: true}}
	ds := &applyableStub{items: []model.Datasource{
		{ID: 1, Name: "订单库", Type: model.TypeMySQL, ApplyEnabled: true, MaxApplyDays: 7,
			Host: "10.1.2.3", Port: 3306, Username: "dw_ro",
			// Description 里故意带上 host：MCP 的返回结构编译期就不含
			// Host/Port/Username，但 Description 是唯一可能被塞进连接信息的出口，
			// stub 不带值的话下面那条断言恒真。
			Description: "只读账号 dw_ro@10.1.2.3:3306"},
		{ID: 2, Name: "用户库", Type: model.TypePostgreSQL, ApplyEnabled: true, MaxApplyDays: 3,
			OpenQuery: true},
	}}
	d := grantDeps(st, ds, nil)
	items, err := d.listApplyable(context.Background(), devIdentity())
	if err != nil {
		t.Fatalf("listApplyable: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	if items[0].MaxApplyDays != 7 || items[0].Applied || items[0].OpenQuery {
		t.Errorf("items[0] = %+v, want max=7 applied=false open=false", items[0])
	}
	if !items[1].Applied || !items[1].OpenQuery || items[1].MaxApplyDays != 3 {
		t.Errorf("items[1] = %+v, want applied=true open=true max=3", items[1])
	}
	// Description 原样带出，与网页申请页同口径——它是管理员写的自由文本，
	// 平台**不做清洗**（网页同样原样返回给所有登录用户，所以这里不是新增泄露面）。
	// 真正要守的是 host / port / username / password **不作为结构字段出现**，
	// 那由 appmcp.ApplyableDatasource 的字段集在编译期保证。
	if items[0].Description != "只读账号 dw_ro@10.1.2.3:3306" {
		t.Errorf("Description = %q, want 原样带出（与网页同口径）", items[0].Description)
	}

	// 管理角色：列表也要拒，否则模型会照着清单去申请、然后在提交时被同一句拒。
	id := devIdentity()
	id.Role = model.RoleSuperAdmin
	if _, err := d.listApplyable(context.Background(), id); err == nil ||
		err.Error() != "当前角色已拥有全部数据源的查询权限，无需提交授权申请" {
		t.Errorf("管理角色列表 = %v, want 免授权提示", err)
	}
}

// TestMCP_CancelGrantRequest 覆盖撤销的三条归因路径。
//
// Cancel 的失败原因有四种（不存在 / 不是你的 / 已非待审 / 平台故障），store 只给
// 一句英文错误。handler 必须再查一次把前三种翻译成模型能行动的话，
// 第四种必须原样当内部故障——把平台故障说成「只能撤销自己的单」会让人
// 以为权限出了问题。
func TestMCP_CancelGrantRequest(t *testing.T) {
	t.Run("成功", func(t *testing.T) {
		st := &mcpGrantStore{}
		audit := &memAuditRecorder{}
		d := grantDeps(st, nil, audit)
		if err := d.cancelGrantRequest(context.Background(), devIdentity(), 7); err != nil {
			t.Fatalf("cancelGrantRequest: %v", err)
		}
		// 撤销按 user_id 收窄是 store 的 WHERE 条件，替身必须让它可观测：
		// 传错 userID 等于「谁都能撤别人的单」。
		if st.lastCancelUserID != 42 {
			t.Errorf("Cancel 收到的 userID = %d, want 42", st.lastCancelUserID)
		}
		evs := audit.byAction("grant.cancel")
		if len(evs) != 1 {
			t.Fatalf("grant.cancel 审计 = %d 条, want 1", len(evs))
		}
		ev := evs[0]
		if ev.Detail["request_id"] != int64(7) {
			t.Errorf("detail.request_id = %v, want 7", ev.Detail["request_id"])
		}
		if ev.Detail["source"] != "mcp" {
			t.Errorf("detail.source = %v, want mcp", ev.Detail["source"])
		}
		// 与网页那条同口径：datasourceID 传 0 → object 落到 system。
		if ev.Object != "system" || ev.ActorID != 42 {
			t.Errorf("object/actor = %q/%d, want system/42", ev.Object, ev.ActorID)
		}
	})

	t.Run("别人的单", func(t *testing.T) {
		st := &mcpGrantStore{
			cancelErr: errors.New("grant request 7 is not pending or not owned by user"),
			get:       &model.GrantRequest{ID: 7, UserID: 99, Status: model.RequestPending},
		}
		d := grantDeps(st, nil, nil)
		err := d.cancelGrantRequest(context.Background(), devIdentity(), 7)
		if err == nil {
			t.Fatal("应当报错")
		}
		// 与「不存在」「平台故障」**同一句**：grant_request.id 自增，
		// 分档会变成存在性预言机（模型能枚举出「这个 id 的单子存在且属于别人」）。
		if !strings.HasPrefix(err.Error(), "无法撤销该申请单") {
			t.Errorf("err = %v, want 以「无法撤销该申请单」开头", err)
		}
		// 文案必须给出下一步，否则模型会换个单号再试一次。
		if !strings.Contains(err.Error(), "list_grant_requests") {
			t.Errorf("文案必须引导模型先核对单号与状态: %v", err)
		}
		// 不能带 store 原文：英文 + 内部 id 格式，redactNativeError 遮不住。
		if strings.Contains(err.Error(), "not owned by user") {
			t.Errorf("store 原文漏给模型: %v", err)
		}
	})

	t.Run("已非待审", func(t *testing.T) {
		st := &mcpGrantStore{
			cancelErr: errors.New("grant request 7 is not pending or not owned by user"),
			get:       &model.GrantRequest{ID: 7, UserID: 42, Status: model.RequestApproved},
		}
		d := grantDeps(st, nil, nil)
		err := d.cancelGrantRequest(context.Background(), devIdentity(), 7)
		if err == nil || !strings.Contains(err.Error(), string(model.RequestApproved)) {
			t.Fatalf("err = %v, want 文案里带当前状态", err)
		}
		if !actionable(err) {
			t.Error("归因出来的业务拒绝必须实现 UserActionable")
		}
	})

	t.Run("平台故障", func(t *testing.T) {
		st := &mcpGrantStore{
			cancelErr: errors.New("cancel grant request: connection reset"),
			getErr:    errors.New("connection reset"),
		}
		audit := &memAuditRecorder{}
		d := grantDeps(st, nil, audit)
		err := d.cancelGrantRequest(context.Background(), devIdentity(), 7)
		if err == nil {
			t.Fatal("应当报错")
		}
		if actionable(err) {
			t.Errorf("平台故障被当成了用户可解决的问题: %v", err)
		}
		if strings.Contains(err.Error(), "connection reset") {
			t.Errorf("内部错误原文漏给模型: %v", err)
		}
		if len(audit.byAction("grant.cancel")) != 0 {
			t.Error("撤销失败不该写 grant.cancel 审计")
		}
	})
}

// TestMCP_ListGrantRequests_OnlyMine 断言只按调用人自己的 id 查，且字段照搬。
func TestMCP_ListGrantRequests_OnlyMine(t *testing.T) {
	st := &mcpGrantStore{listByUser: []model.GrantRequest{{
		ID: 7, UserID: 42, DatasourceID: 1, DatasourceName: "订单库",
		Days: 3, Reason: "r", CanExport: true,
		Status: model.RequestPending, ReviewComment: "",
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}}}
	d := grantDeps(st, nil, nil)
	items, err := d.listGrantRequests(context.Background(), devIdentity())
	if err != nil {
		t.Fatalf("listGrantRequests: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	got := items[0]
	if got.ID != 7 || got.DatasourceName != "订单库" || got.Status != string(model.RequestPending) ||
		!got.CanExport || got.Days != 3 {
		t.Errorf("item = %+v", got)
	}
	if got.CreatedAt.IsZero() {
		t.Error("created_at 没带出来")
	}
	// 「只列自己的」是越权防线本身：必须断言真的按调用人 id 查，
	// 只断言返回内容的话，把 id.UserID 换成常量也照样绿。
	if st.lastListUserID != 42 {
		t.Errorf("ListByUser 收到的 userID = %d, want 42（身份必须来自令牌）", st.lastListUserID)
	}

	st.listErr = errors.New("connection reset")
	if _, err := d.listGrantRequests(context.Background(), devIdentity()); err == nil || actionable(err) {
		t.Errorf("列表故障必须当内部错误: %v", err)
	}
}

// TestMCP_GrantTools_NotConfigured 守住装配缺失时的说法。
//
// 缺 GrantRequests / Applyable 时若回一句脱敏的通用错误，模型会理解成
// 「没有可申请的数据源」——静默的功能缺失比直接报错贵得多。
func TestMCP_GrantTools_NotConfigured(t *testing.T) {
	d := &MCPDeps{}
	const want = "授权申请服务未配置，请到 DataWarden 网页申请授权"
	for name, fn := range map[string]func() error{
		"list_applyable_datasources": func() error {
			_, err := d.listApplyable(context.Background(), devIdentity())
			return err
		},
		"request_grant": func() error {
			_, err := d.requestGrant(context.Background(), devIdentity(), appmcp.GrantRequestInput{DatasourceID: 1})
			return err
		},
		"list_grant_requests": func() error {
			_, err := d.listGrantRequests(context.Background(), devIdentity())
			return err
		},
		"cancel_grant_request": func() error {
			return d.cancelGrantRequest(context.Background(), devIdentity(), 7)
		},
	} {
		err := fn()
		if err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
		if err != nil && !actionable(err) {
			t.Errorf("%s: 必须实现 UserActionable", name)
		}
	}
}

// TestMCP_GrantTools_RequireIdentity 守住「没有身份就什么都不做」。
//
// 正常路径走不到（TokenAuthMiddleware 一定写身份），但一旦路由装配错了，
// 零值 Identity 会被当成「用户 0」去查库、写申请单——那是一张查不到主人的单子。
func TestMCP_GrantTools_RequireIdentity(t *testing.T) {
	st := &mcpGrantStore{}
	d := grantDeps(st, &applyableStub{}, nil)
	none := appmcp.Identity{}
	if _, err := d.listApplyable(context.Background(), none); !errors.Is(err, errNoIdentity) {
		t.Errorf("listApplyable: err = %v, want errNoIdentity", err)
	}
	if _, err := d.requestGrant(context.Background(), none, appmcp.GrantRequestInput{DatasourceID: 1, Days: 1, Reason: "r"}); !errors.Is(err, errNoIdentity) {
		t.Errorf("requestGrant: err = %v, want errNoIdentity", err)
	}
	if _, err := d.listGrantRequests(context.Background(), none); !errors.Is(err, errNoIdentity) {
		t.Errorf("listGrantRequests: err = %v, want errNoIdentity", err)
	}
	if err := d.cancelGrantRequest(context.Background(), none, 7); !errors.Is(err, errNoIdentity) {
		t.Errorf("cancelGrantRequest: err = %v, want errNoIdentity", err)
	}
	if len(st.got) != 0 {
		t.Errorf("无身份不该落库，实际 %d 条", len(st.got))
	}
}

// 编译期确认替身与接口对得上（改了接口签名这里会先红）。
var (
	_ GrantRequestStore         = (*mcpGrantStore)(nil)
	_ ApplyableDatasourceLister = (*applyableStub)(nil)
	_ EventRecorder             = (*memAuditRecorder)(nil)
	_ querysvc.Auditor          = (*memAuditRecorder)(nil)
)

// TestMCP_GrantTools_InternalErrorsHideDetail 守住「内部故障不回原文」。
//
// mcp 包的 redactNativeError 只遮 host:port / 裸 IP / 带点号的限定名 / 凭据，
// 遮不住 `relation "grant_request"`、`constraint "grant_request_pkey"` 这类
// 无点号标识；truncate 也只是截断。而网页同路径只回 "internal error"。
// 原文必须只进日志——模型会把上下文写进对话记录。
//
// 变异哨兵：把四处 errors.New(...) 改回 fmt.Errorf("...: %w", err) → 这条红。
func TestMCP_GrantTools_InternalErrorsHideDetail(t *testing.T) {
	const secret = `query failed: relation "grant_request" does not exist (constraint "grant_request_pkey")`
	cases := []struct {
		name string
		run  func(d *MCPDeps) error
	}{
		{
			name: "list_applyable_datasources",
			run: func(d *MCPDeps) error {
				_, err := d.listApplyable(context.Background(), devIdentity())
				return err
			},
		},
		{
			name: "request_grant 读数据源",
			run: func(d *MCPDeps) error {
				_, err := d.requestGrant(context.Background(), devIdentity(), appmcp.GrantRequestInput{
					DatasourceID: 1, Days: 3, Reason: "r",
				})
				return err
			},
		},
		{
			name: "request_grant 落库",
			run: func(d *MCPDeps) error {
				_, err := d.requestGrant(context.Background(), devIdentity(), appmcp.GrantRequestInput{
					DatasourceID: 1, Days: 3, Reason: "r",
				})
				return err
			},
		},
		{
			name: "list_grant_requests",
			run: func(d *MCPDeps) error {
				_, err := d.listGrantRequests(context.Background(), devIdentity())
				return err
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := &mcpGrantStore{}
			ds := &applyableStub{
				items:   []model.Datasource{{ID: 1, Name: "订单库", Type: model.TypeMySQL, ApplyEnabled: true, MaxApplyDays: 7}},
				getErr:  errors.New(secret),
				listErr: errors.New(secret),
			}
			switch c.name {
			case "list_applyable_datasources":
				ds.getErr = nil
				ds.listErr = errors.New(secret)
			case "request_grant 落库":
				ds.getErr = nil
				st.createErr = errors.New(secret)
			case "list_grant_requests":
				ds.getErr = nil
				ds.listErr = nil
				st.listErr = errors.New(secret)
			}
			d := grantDeps(st, ds, nil)
			err := c.run(d)
			if err == nil {
				t.Fatal("应当报错")
			}
			if actionable(err) {
				t.Errorf("内部故障被当成了用户可解决的问题: %v", err)
			}
			if strings.Contains(err.Error(), "grant_request") || strings.Contains(err.Error(), "constraint") {
				t.Errorf("内部错误原文漏给模型: %v", err)
			}
		})
	}
}

// TestMCP_QuerySQL_PrecheckBeforeConnect 守住 MCP 侧的库级 + 白名单预检。
//
// 与 query_handler.precheckSQL 同一理由：工厂按请求里的 database 连库，
// 白名单闸门就在工厂里。有**部分授权**的调用方（ensureVisible 放行）若不先判库级，
// 就能靠两条不同的响应试出库名是否在白名单里：
// 白名单外「无法连接该数据源」、白名单内 querysvc 的无权限文案。
// 而 list_databases 是刻意按授权过滤掉这些库名的。
func TestMCP_QuerySQL_PrecheckBeforeConnect(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{{
		ID: 1, Name: "pg", Type: model.TypePostgreSQL,
		Databases: []string{"shop"}, // 白名单：salary 不在其中
	}}}
	// Store 必须实现 scopeLister（grantStorer）：datasourceForTool 在 Enforcer
	// 拒绝时会去查 GrantScopes，用裸 memDatasources 会先撞「元数据服务未配置」。
	newDeps := func(enf querysvcEnforcer) (*MCPDeps, *reviewCountingFactory) {
		f := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL}}
		return &MCPDeps{
			Metadata: &MetadataHandler{
				Store:    &grantStorer{memDatasources: ds, scopes: []string{}},
				Enforcer: enf,
			},
			// Service 必须带 Enforcer：预检放行后还要过 querysvc 自己的鉴权
			Query: &QueryHandler{Service: &querysvc.Service{Enforcer: enf}, Factory: f.make},
		}, f
	}
	id := devIdentity()

	// 1) 白名单外的库（但库级授权通过）→ 明确的「未开放库」文案，且**不建连**。
	//
	//    白名单判定刻意排在库级授权**之后**：走到这里的调用方本来就能用
	//    list_databases 看到白名单内的库，把白名单外的库说成「不存在或无权限」
	//    没有防探测收益，只会让模型以为数据源没了而反复重试（网页同场景回 400
	//    「数据源未开放库 X」）。
	d, f := newDeps(allowAll{})
	_, err := d.querySQL(context.Background(), id, appmcp.SQLQuery{
		DatasourceID: 1, Database: "salary", Schema: "public", SQL: "SELECT 1",
	})
	if err == nil || !strings.Contains(err.Error(), "未开放库") {
		t.Fatalf("白名单外的库应回「未开放库」文案，实际 %v", err)
	}
	if f.calls != 0 {
		t.Errorf("白名单外的库不该建连，工厂被调用 %d 次", f.calls)
	}

	// 2) 无库权限 → **同一句**（不能靠文案区分白名单内外）
	d2, f2 := newDeps(denyAll{})
	_, err2 := d2.querySQL(context.Background(), id, appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", Schema: "public", SQL: "SELECT 1",
	})
	if err2 == nil || err2.Error() != "数据源不存在或无权限" {
		t.Fatalf("无库权限应回同一句，实际 %v", err2)
	}
	if f2.calls != 0 {
		t.Errorf("无库权限时不该建连，工厂被调用 %d 次", f2.calls)
	}

	// 3) PG 缺 schema + 无权限 → 仍是同一句（不能靠 400 探出「存在且是 PG」）
	d3, f3 := newDeps(denyAll{})
	_, err3 := d3.querySQL(context.Background(), id, appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", SQL: "SELECT 1",
	})
	if err3 == nil || err3.Error() != "数据源不存在或无权限" {
		t.Fatalf("无权限 + 缺 schema 应回同一句，实际 %v", err3)
	}
	if f3.calls != 0 {
		t.Errorf("不该建连，工厂被调用 %d 次", f3.calls)
	}

	// 3b) **有部分授权**（ensureVisible 放行）但该库无权限 → 仍是同一句。
	//
	//     这条才是库级预检真正生效的场景：denyAll 那几条会被 ensureVisible
	//     提前拦下，删掉库级判定它们照样绿（实测过），所以必须有一条
	//     「数据源可见、但这个库没授权」的用例钉住它。
	partial := &MCPDeps{
		Metadata: &MetadataHandler{
			// 有 other 库的授权 → datasourceForTool 放行
			Store:    &grantStorer{memDatasources: ds, scopes: []string{"other:*"}},
			Enforcer: partialAuthz{allowObj: "ds:1:other:*"},
		},
		Query: &QueryHandler{Service: &querysvc.Service{}, Factory: (&reviewCountingFactory{
			ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL},
		}).make},
	}
	fPartial := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL}}
	partial.Query = &QueryHandler{Service: &querysvc.Service{}, Factory: fPartial.make}
	_, errP := partial.querySQL(context.Background(), id, appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", Schema: "public", SQL: "SELECT 1",
	})
	if errP == nil || errP.Error() != "数据源不存在或无权限" {
		t.Fatalf("有部分授权但该库无权限应回统一文案，实际 %v", errP)
	}
	if fPartial.calls != 0 {
		t.Errorf("库级无权限时不该建连，工厂被调用 %d 次", fPartial.calls)
	}
	// 同样场景 + 缺 schema：也必须是同一句（不能靠 400 探出类型）
	fPartial2 := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL}}
	partial.Query = &QueryHandler{Service: &querysvc.Service{}, Factory: fPartial2.make}
	_, errP2 := partial.querySQL(context.Background(), id, appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", SQL: "SELECT 1",
	})
	if errP2 == nil || errP2.Error() != "数据源不存在或无权限" {
		t.Fatalf("有部分授权 + 缺 schema + 该库无权限应回同一句，实际 %v", errP2)
	}

	// 4) 有权限 + 白名单内 + 带 schema → 放行到工厂
	d4, f4 := newDeps(allowAll{})
	_, _ = d4.querySQL(context.Background(), id, appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", Schema: "public", SQL: "SELECT 1",
	})
	if f4.calls != 1 {
		t.Errorf("有权限且在白名单内应放行到工厂，calls = %d", f4.calls)
	}
}

// TestMCP_QuerySQL_PrecheckReadFailureIsInternal 守住「读失败 ≠ 不存在」。
//
// 平台库瞬断时说成「数据源不存在或无权限」会让模型去核对数据源名、
// 甚至让用户找 DBA，而真相只是连不上。原文只进日志，不回给模型。
func TestMCP_QuerySQL_PrecheckReadFailureIsInternal(t *testing.T) {
	ds := &memDatasources{
		items:  []model.Datasource{{ID: 1, Name: "pg", Type: model.TypePostgreSQL}},
		getErr: map[int64]error{1: errors.New(`query failed: relation "datasource" does not exist`)},
	}
	f := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL}}
	d := &MCPDeps{
		Metadata: &MetadataHandler{
			Store:    &grantStorer{memDatasources: ds, scopes: []string{"*:*"}},
			Enforcer: allowAll{},
		},
		Query: &QueryHandler{Service: &querysvc.Service{Enforcer: allowAll{}}, Factory: f.make},
	}
	_, err := d.querySQL(context.Background(), devIdentity(), appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", Schema: "public", SQL: "SELECT 1",
	})
	if err == nil {
		t.Fatal("应当报错")
	}
	if actionable(err) {
		t.Errorf("读失败被当成了用户可解决的问题: %v", err)
	}
	if err.Error() != "读取数据源失败" {
		t.Errorf("err = %v, want 固定的「读取数据源失败」", err)
	}
	if strings.Contains(err.Error(), "relation") {
		t.Errorf("内部错误原文漏给模型: %v", err)
	}
	if f.calls != 0 {
		t.Errorf("读失败时不该建连，工厂被调用 %d 次", f.calls)
	}
}

// editFailStorer 只让 **GetForEdit** 失败，Get 照常成功。
//
// 为什么需要它：`querySQL` 先走 `ensureVisible`（datasourceForTool 用 `Get`），
// 再走 `ensureLibraryVisible`（用 `GetForEdit`）。若替身让两者一起失败，
// 第一道就在 `datasourceForTool` 返回了，`ensureLibraryVisible` 的读失败分支
// **不可达**——把那段判定整个删掉，用例照样绿（实测过）。
type editFailStorer struct {
	*grantStorer
	editErr error
}

func (e *editFailStorer) GetForEdit(_ context.Context, _ int64) (*model.Datasource, error) {
	return nil, e.editErr
}

// TestMCP_QuerySQL_LibraryPrecheckReadFailureIsInternal 单独钉住
// `ensureLibraryVisible` 的「读失败 ≠ 不存在」分档。
func TestMCP_QuerySQL_LibraryPrecheckReadFailureIsInternal(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{{ID: 1, Name: "pg", Type: model.TypePostgreSQL}}}
	f := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL}}
	d := &MCPDeps{
		Metadata: &MetadataHandler{
			Store: &editFailStorer{
				grantStorer: &grantStorer{memDatasources: ds, scopes: []string{"*:*"}},
				editErr:     errors.New(`query failed: relation "datasource" does not exist`),
			},
			Enforcer: allowAll{},
		},
		Query: &QueryHandler{Service: &querysvc.Service{Enforcer: allowAll{}}, Factory: f.make},
	}
	_, err := d.querySQL(context.Background(), devIdentity(), appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", Schema: "public", SQL: "SELECT 1",
	})
	if err == nil {
		t.Fatal("应当报错")
	}
	if actionable(err) {
		t.Errorf("读失败被当成了用户可解决的问题: %v", err)
	}
	if err.Error() != "读取数据源失败" {
		t.Errorf("err = %v, want 固定的「读取数据源失败」", err)
	}
	if f.calls != 0 {
		t.Errorf("读失败时不该建连，工厂被调用 %d 次", f.calls)
	}
}
