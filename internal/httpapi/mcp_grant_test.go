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

func (m *mcpGrantStore) ListByUser(_ context.Context, _ int64, _ int) ([]model.GrantRequest, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.listByUser, nil
}

func (m *mcpGrantStore) AppliedDatasourceIDs(_ context.Context, _ int64) (map[int64]bool, error) {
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

func (m *mcpGrantStore) Cancel(_ context.Context, _, _ int64) error { return m.cancelErr }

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
			name:     "不开放申请",
			mutate:   func(_ *mcpGrantStore, ds *applyableStub) { ds.items[0].ApplyEnabled = false },
			in:       appmcp.GrantRequestInput{DatasourceID: 1, Days: 3, Reason: "r"},
			wantText: "该数据源当前不开放授权申请",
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
			wantText: "数据源不存在",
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
				// 只断言「不是用户可解决的问题」：原文是否脱敏由 mcp 包的
				// failureOf + redactNativeError 负责（那里有专门的用例），
				// 这里再判一遍等于把两层的职责混在一起。
				if actionable(err) {
					t.Errorf("平台库故障被当成了用户可解决的问题: %v", err)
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
}

// TestMCP_ListApplyable 断言列表的三个信息：applied 标记、open_query、max_apply_days。
//
// 这三个字段是模型决定「要不要申请 / 填几天」的全部依据，缺一个它就会
// 提交一张必然被拒的单子。
func TestMCP_ListApplyable(t *testing.T) {
	st := &mcpGrantStore{applied: map[int64]bool{2: true}}
	ds := &applyableStub{items: []model.Datasource{
		{ID: 1, Name: "订单库", Type: model.TypeMySQL, ApplyEnabled: true, MaxApplyDays: 7,
			Host: "10.1.2.3", Port: 3306, Username: "dw_ro"},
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
	// 返回结构里没有 host / port / username 字段（编译期保证），
	// 这里守的是「别把它们塞进 Description 之类的出口字段」。
	if strings.Contains(items[0].Description, "10.1.2.3") {
		t.Errorf("连接信息漏进了返回内容: %+v", items[0])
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
		if err == nil || err.Error() != "只能撤销你自己提交的申请单" {
			t.Fatalf("err = %v, want 只能撤销你自己提交的申请单", err)
		}
		if !actionable(err) {
			t.Error("归因出来的业务拒绝必须实现 UserActionable")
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
