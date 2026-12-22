package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/authz"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// captureRequests 记录 Create 收到的申请单，用于断言落库形态。
type captureRequests struct {
	got []model.GrantRequest
	// applied 模拟「当前用户在这些数据源上已有待审批申请或生效授权」，
	// 用于验证重复申请被拦、以及列表上的 applied 标记。
	applied map[int64]bool
	// selfUser 非 0 时 Get 返回一张由该用户提交的待审申请单。
	// 只有自审用例需要它（existing 必须非 nil，且申请人 == 当前登录人）；
	// 其余用例都不读 Get，保持默认 0（返回 nil）即可。
	selfUser int64

	// listGotStatus 记录 ListByStatus 最后一次收到的 status，
	// 用于把「全部」tab 的透传语义钉住：前端传的是 status=（空串），
	// handler 必须把空串原样交给 store 当「全部」，而不是默认成 pending。
	// 变异哨兵：若 ListPending 改回 `status == "" → pending`，
	// 「全部」用例会拿到 pending 而红。
	listGotStatus string
}

func (c *captureRequests) Create(ctx context.Context, r *model.GrantRequest) (int64, error) {
	c.got = append(c.got, *r)
	return 1, nil
}

// Get 按 selfUser 开关返回一张申请单：自审用例需要 existing 非 nil，
// 否则审批路径自己在读申请那一步就空指针。
func (c *captureRequests) Get(ctx context.Context, id int64) (*model.GrantRequest, error) {
	if c.selfUser == 0 {
		return nil, nil
	}
	return &model.GrantRequest{ID: id, UserID: c.selfUser, Status: model.RequestPending}, nil
}
func (c *captureRequests) ListByStatus(ctx context.Context, status string, limit int) ([]model.GrantRequest, error) {
	c.listGotStatus = status
	return nil, nil
}
func (c *captureRequests) ListByUser(ctx context.Context, userID int64, limit int) ([]model.GrantRequest, error) {
	return nil, nil
}
func (c *captureRequests) AppliedDatasourceIDs(ctx context.Context, userID int64) (map[int64]bool, error) {
	if c.applied == nil {
		return map[int64]bool{}, nil
	}
	return c.applied, nil
}
func (c *captureRequests) Approve(ctx context.Context, reqID, reviewerID int64, comment string) (*model.Grant, error) {
	// 返回一个有效 grant：自审拦截若被误删，Handler 会走到成功分支并回 200，
	// 断言据此给出清晰的「应为 403」失败，而不是替身返回 nil 引发的空指针。
	return &model.Grant{ID: 99}, nil
}
func (c *captureRequests) Reject(ctx context.Context, reqID, reviewerID int64, comment string) error {
	return nil
}
func (c *captureRequests) Cancel(ctx context.Context, reqID, userID int64) error { return nil }

// TestCreateGrantRequest_LandsAllDatabasesScope 锁住「申请粒度是数据源」这一口径。
//
// 申请页已不再收库名，审批通过即拥有该数据源下所有库表。
// 落库形态必须是 authz.ScopeAllDatabases，生成策略 ds:<id>:*:*；
// 若退回成某个库的 scope，用户会「审批通过但换个库就 403」，
// 而界面上看不出差别。
//
// 同时验证旧客户端仍然会传的 scope 字段被忽略：
// 客户端自述的范围不能决定权限，否则一个改了前端的旧版本
// 就能绕过新口径继续申请单库。
func TestCreateGrantRequest_LandsAllDatabasesScope(t *testing.T) {
	cases := []struct {
		name     string
		reqScope any // 不传 / 传库名 / 传通配
	}{
		{"不传 scope", nil},
		{"传库名（旧客户端）", "shop"},
		{"传整库写法", "shop:*"},
		{"传整数据源", "*"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := &captureRequests{}
			h := &GrantRequestHandler{
				Requests: store,
				Datasrc: &applyableStub{items: []model.Datasource{{
					ID: 1, Name: "shop", Type: model.TypePostgreSQL,
					ApplyEnabled: true, MaxApplyDays: 7,
				}}},
			}
			body := map[string]any{
				"datasource_id": 1, "days": 3, "reason": "排查线上问题",
			}
			if c.reqScope != nil {
				body["scope"] = c.reqScope
			}
			raw, _ := json.Marshal(body)
			if w := doCreate(t, h, raw); w.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201, body=%s", w.Code, w.Body.String())
			}
			if len(store.got) != 1 {
				t.Fatalf("应当创建 1 条申请，实际 %d 条", len(store.got))
			}
			if got := store.got[0].Scope; got != authz.ScopeAllDatabases {
				t.Errorf("落库 scope = %q，want %q（申请粒度是数据源，"+
					"客户端传什么都不能改变这一点）", got, authz.ScopeAllDatabases)
			}
		})
	}
}

// 天数与理由必须原样落库。
//
// 这两个字段没有校验逻辑可依赖，全靠一行赋值，所以最容易在重构
// （尤其是本次移除 scope 字段）时被顺手删掉而无人发现：
// Days 决定授权到期时间，丢了会落成 0 天，审批通过即过期；
// Reason 是审批人唯一的判断依据。
func TestCreateGrantRequest_PersistsDaysAndReason(t *testing.T) {
	store := &captureRequests{}
	h := &GrantRequestHandler{
		Requests: store,
		Datasrc: &applyableStub{items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			ApplyEnabled: true, MaxApplyDays: 14,
		}}},
	}
	raw, _ := json.Marshal(map[string]any{
		"datasource_id": 1, "days": 5, "reason": "排查订单超时，需要看近 3 天数据",
	})
	if w := doCreate(t, h, raw); w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201, body=%s", w.Code, w.Body.String())
	}
	if len(store.got) != 1 {
		t.Fatalf("应当创建 1 条申请，实际 %d 条", len(store.got))
	}
	got := store.got[0]
	if got.Days != 5 {
		t.Errorf("落库 days = %d, want 5（该值决定授权到期时间）", got.Days)
	}
	if got.Reason != "排查订单超时，需要看近 3 天数据" {
		t.Errorf("落库 reason = %q，与请求不一致", got.Reason)
	}
	if got.DatasourceID != 1 || got.UserID != 7 {
		t.Errorf("落库 datasource_id=%d user_id=%d，want 1 / 7",
			got.DatasourceID, got.UserID)
	}
}

// 未开放申请的数据源、天数越界仍然必须拒绝——放开的是「范围」，不是审核门槛。
func TestCreateGrantRequest_StillValidatesApplyGate(t *testing.T) {
	newHandler := func(enabled bool, maxDays int) (*GrantRequestHandler, *captureRequests) {
		store := &captureRequests{}
		return &GrantRequestHandler{
			Requests: store,
			Datasrc: &applyableStub{items: []model.Datasource{{
				ID: 1, Name: "shop", Type: model.TypePostgreSQL,
				ApplyEnabled: enabled, MaxApplyDays: maxDays,
			}}},
		}, store
	}

	t.Run("未开放申请", func(t *testing.T) {
		h, store := newHandler(false, 7)
		raw, _ := json.Marshal(map[string]any{
			"datasource_id": 1, "days": 3, "reason": "x",
		})
		// 业务性拒绝统一 409：403 会让前端 clearSession() 跳登录页。
		if w := doCreate(t, h, raw); w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
		}
		if len(store.got) != 0 {
			t.Error("未开放申请的数据源不应落库")
		}
	})

	t.Run("天数超上限", func(t *testing.T) {
		h, store := newHandler(true, 7)
		raw, _ := json.Marshal(map[string]any{
			"datasource_id": 1, "days": 8, "reason": "x",
		})
		if w := doCreate(t, h, raw); w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
		}
		if len(store.got) != 0 {
			t.Error("天数越界不应落库")
		}
	})
}

// 数据源**读不出来**不能报成「数据源不存在」。
//
// 这是第 12 轮复核发现的同一个缺陷在第三处入口的复现（promote、createTicket
// 已各自补过），但直到第 14 轮复核才被发现这里一行测试都没有：把这四行
// 判定整个删掉、无条件回 404，测试照样全绿。
//
// 用户可见的差别：平台库瞬断 → 申请人被告知「这个数据源不存在」，于是去
// 核对数据源名称、甚至找管理员重建，而真相是数据库连不上。404 在这里是
// **错误处置的引导**，不能拿来兜故障。
//
// 断言点必须打在状态码与响应体上，且**不能用 Contains("不存在")**：
// 故障分支回的是固定文案 "internal error"，而把判定写反后回的是
// "datasource not found"——两者都不含「不存在」，但只有前者正确。
// 更重要的是别让「包一层再原样透出」的实现蒙混：那种写法回 404 时
// body 里带着连接串，泄露面比错状态码大得多。
func TestCreateGrantRequest_DatasourceReadFailureIsNotMissing(t *testing.T) {
	store := &captureRequests{}
	h := &GrantRequestHandler{
		Requests: store,
		Datasrc: &applyableStub{
			getErr: fmt.Errorf("query datasource %d: %w", 1,
				errors.New("dial tcp 10.1.2.3:5432: connection refused")),
		},
	}
	raw, _ := json.Marshal(map[string]any{
		"datasource_id": 1, "days": 3, "reason": "排查线上问题",
	})
	w := doCreate(t, h, raw)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500（读失败是服务故障，不是不存在），body=%s",
			w.Code, w.Body.String())
	}
	var resp struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	// 整串相等，不用 Contains：故障分支的文案必须是那个固定值，
	// 顺带保证连接串/主机名不会被透出。
	if resp.Error != "internal error" {
		t.Errorf("error = %q，want %q", resp.Error, "internal error")
	}
	if len(store.got) != 0 {
		t.Error("数据源读失败时不该落库")
	}
}

// 真不存在才回 404——与上一条成对，防止「一律回 500」的反向退化解法。
//
// 反向退化是很容易顺手写出来的：只要把哨兵判定写成「有错就 500」，
// 上一条照样绿，而「数据源被删了，用户却看到 500 并反复重试」没人发现。
func TestCreateGrantRequest_MissingDatasourceSaysNotFound(t *testing.T) {
	store := &captureRequests{}
	h := &GrantRequestHandler{
		Requests: store,
		// 空表：替身回 store.ErrDatasourceNotFound，与真实 store 同语义。
		Datasrc: &applyableStub{},
	}
	raw, _ := json.Marshal(map[string]any{
		"datasource_id": 99, "days": 3, "reason": "排查线上问题",
	})
	w := doCreate(t, h, raw)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404, body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if resp.Error != "datasource not found" {
		t.Errorf("error = %q，want %q", resp.Error, "datasource not found")
	}
	if len(store.got) != 0 {
		t.Error("数据源不存在时不该落库")
	}
}

// applyableStub 是数据源读取的测试替身。
//
// getErr 用来注入「读失败」——注意它与「不存在」是**两种不同的情形**，
// 替身必须分别表达，否则「实现把读失败说成不存在」的缺陷在测试里永远
// 看不见（替身回不去别的错误，代码也就没机会判错）。
type applyableStub struct {
	items  []model.Datasource
	getErr error
	// listErr 注入「列表查询本身失败」，守「错误细节不回显给普通开发者」。
	listErr error
}

func (a *applyableStub) ListApplyable(ctx context.Context) ([]model.Datasource, error) {
	if a.listErr != nil {
		return nil, a.listErr
	}
	return a.items, nil
}

// Get 的三种返回必须与真实 store 同语义：
//   - getErr 非 nil → 包装后的故障（不是哨兵，调用方必须判成 500）
//   - id 命中 → 数据源
//   - 未命中 → store.ErrDatasourceNotFound（哨兵，调用方判成 404）
//
// 用 errNotFound{} 冒充「不存在」是不行的：它不带哨兵语义，
// 调用方正确的 errors.Is 判定会把它当成故障，于是「真不存在」
// 反而回 500——替身与真实实现不一致，测试就在替身上测。
func (a *applyableStub) GetForEdit(ctx context.Context, id int64) (*model.Datasource, error) {
	if a.getErr != nil {
		return nil, a.getErr
	}
	for i := range a.items {
		if a.items[i].ID == id {
			d := a.items[i]
			return &d, nil
		}
	}
	return nil, store.ErrDatasourceNotFound
}

// TestCreateGrantRequest_RejectsDuplicatePending 锁住「同一数据源不重复排队」。
//
// 前端会把已申请的行标灰，但那是展示层：手工调接口、或者两个标签页
// 同时点提交，都能塞进第二条。审批人看到两条一模一样的单子，批掉一条
// 另一条还挂着，用户会以为申请没成功——所以判定必须在服务端。
func TestCreateGrantRequest_RejectsDuplicatePending(t *testing.T) {
	// 情形一：还有待审批的申请单；情形二：已有生效中的授权。
	// 后者是真实踩过的坑——审批通过后按钮还写着「申请授权」，
	// 因为判据只认了 pending。
	cases := []struct {
		name string
	}{
		{"待审批申请单"},
		{"生效中的授权"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := &captureRequests{applied: map[int64]bool{1: true}}
			h := &GrantRequestHandler{
				Requests: store,
				Datasrc: &applyableStub{items: []model.Datasource{{
					ID: 1, Name: "shop", Type: model.TypePostgreSQL,
					ApplyEnabled: true, MaxApplyDays: 7,
				}}},
			}
			raw, _ := json.Marshal(map[string]any{
				"datasource_id": 1, "days": 3, "reason": "再次申请",
			})
			w := doCreate(t, h, raw)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409, body=%s", w.Code, w.Body.String())
			}
			if len(store.got) != 0 {
				t.Errorf("已申请时不应再落库，实际落了 %d 条", len(store.got))
			}
		})
	}
}

// TestListApplyable_MarksApplied 验证「已申请」标记随列表下发。
//
// 前端靠这个字段决定按钮显示「申请授权」还是「已申请」，
// 漏标会让用户以为还能再提交一次（提交后才发现被 409 拒绝）。
func TestListApplyable_MarksApplied(t *testing.T) {
	store := &captureRequests{applied: map[int64]bool{2: true}}
	h := &GrantRequestHandler{
		Requests: store,
		Datasrc: &applyableStub{items: []model.Datasource{
			{ID: 1, Name: "shop", Type: model.TypePostgreSQL, ApplyEnabled: true},
			{ID: 2, Name: "order", Type: model.TypeMySQL, ApplyEnabled: true},
		}},
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(7))
		c.Set(ctxUsername, "dev")
		c.Set(ctxRole, string(model.RoleDeveloper))
		c.Next()
	})
	r.GET("/grant/applyable", h.ListApplyable)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/grant/applyable", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []struct {
			ID      int64 `json:"id"`
			Applied bool  `json:"applied"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("应当返回 2 个数据源，实际 %d 个", len(resp.Items))
	}
	got := map[int64]bool{}
	for _, it := range resp.Items {
		got[it.ID] = it.Applied
	}
	if got[1] {
		t.Error("数据源 1 没有待审批申请，applied 应为 false")
	}
	if !got[2] {
		t.Error("数据源 2 有待审批申请，applied 应为 true")
	}
}

// 授权申请的**自审拦截刻意保留**，与数据更新工单（已放开自审）口径不同：
// 管理员与 DBA 对所有数据源本来就免授权、直接可查，不需要走申请；
// 而授予权限必须由别人复核。这条用例锁住两侧的差异，防止有人「统一口径」时误删。
func TestGrantRequest_SelfApproveStillRejected(t *testing.T) {
	// selfUser=7 与下面注入的 ctxUserID 一致 ⇒ 构成自审。
	// 替身的 Approve 返回有效 grant：拦截若被误删会走到 200，
	// 断言给出清晰的「应为 403」而不是替身返回 nil 引发的空指针。
	h := &GrantRequestHandler{Requests: &captureRequests{selfUser: 7}}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(7))
		c.Set(ctxUsername, "dba1")
		c.Set(ctxRole, string(model.RoleDBA)) // 角色够，但申请人是自己
		c.Next()
	})
	r.POST("/grant/requests/:id/approve", h.Approve)
	r.POST("/grant/requests/:id/reject", h.Reject)

	do := func(path, body string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := do("/grant/requests/1/approve", `{"comment":"x"}`); code != http.StatusForbidden {
		t.Fatalf("grant self approve = %d，应为 403（授权申请的自审拦截刻意保留）", code)
	}
	if code := do("/grant/requests/1/reject", `{"comment":"x"}`); code != http.StatusForbidden {
		t.Fatalf("grant self reject = %d，应为 403（授权申请的自审拦截刻意保留）", code)
	}
}

// doCreateWithRole 与 doCreate 相同，但可指定当前登录人的角色。
func doCreateWithRole(t *testing.T, h *GrantRequestHandler, role model.Role, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(7))
		c.Set(ctxUsername, "someone")
		c.Set(ctxRole, string(role))
		c.Next()
	})
	r.POST("/grant/requests", h.Create)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/grant/requests", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

// 管理角色不能提交授权申请。
//
// 他们本来就免授权（内置策略 ds:*:*:*），提交出来的单子又批不掉
// （审批侧的自审拦截，见 TestGrantRequest_SelfApproveStillRejected）：
// 会一直占着待审批队列，并让该数据源在申请页上对他们一直显示「已申请」。
//
// 断言三件事，缺一不可：
//   - 状态码是 409 而**不是 403**：前端 web/src/api/client.ts 对任何 403
//     都 clearSession() + 跳登录，用 403 会把 token 陈旧的管理员踢进
//     「登录 → 403 → 再登录」的循环。这条断言就是锁住那个取舍。
//   - 错误文案点名「无需提交授权申请」，排除「因数据源未开放」等其它拒绝分支。
//   - 没有落库。
//
// 用例的 days=3 / ApplyEnabled=true 都合法，因此 409 只可能来自身份检查；
// 配合下面「数据源不存在 + dba 仍回 409」的子用例，把「身份检查在参数校验之前」
// 这个顺序也锁住。
func TestCreateGrantRequest_PrivilegedRolesRejected(t *testing.T) {
	for _, role := range []model.Role{model.RoleDBA, model.RoleSuperAdmin} {
		t.Run(string(role), func(t *testing.T) {
			store := &captureRequests{}
			h := &GrantRequestHandler{
				Requests: store,
				Datasrc: &applyableStub{items: []model.Datasource{{
					ID: 1, Name: "shop", Type: model.TypePostgreSQL,
					ApplyEnabled: true, MaxApplyDays: 7,
				}}},
			}
			raw, _ := json.Marshal(map[string]any{
				"datasource_id": 1, "days": 3, "reason": "看看数据",
			})
			w := doCreateWithRole(t, h, role, raw)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409（403 会被前端拦截器当成会话失效把人踢下线），body=%s",
					w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "无需提交授权申请") {
				t.Fatalf("响应应说明原因，实际 body=%s", w.Body.String())
			}
			if len(store.got) != 0 {
				t.Fatalf("不应落库任何申请单，实际 %d 条", len(store.got))
			}
		})
	}

	// 身份检查必须早于「数据源是否存在」：否则一个已被删除的数据源
	// 会让管理角色收到 404，那种响应会把排查方向引向数据源本身。
	t.Run("身份检查早于数据源校验", func(t *testing.T) {
		h := &GrantRequestHandler{
			Requests: &captureRequests{},
			// 空列表 ⇒ stubsGet 返回 not found
			Datasrc: &applyableStub{},
		}
		raw, _ := json.Marshal(map[string]any{
			"datasource_id": 999, "days": 3, "reason": "x",
		})
		w := doCreateWithRole(t, h, model.RoleDBA, raw)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409（身份检查应早于数据源校验），body=%s",
				w.Code, w.Body.String())
		}
	})
}

// TestListPending_AllTabPassesEmptyStatus 钉住「全部」tab 的语义。
//
// 前端「全部」选项 value 是空串，axios 拼出来是 `?status=`（参数存在、值为空）。
// 后端 ListPending 曾经写成 `status := c.Query("status"); if status == "" { status = pending }`，
// 把「显式传空」和「没传」混为一谈 → 点「全部」永远只拿到待审批，已通过/已驳回/已撤销全不见。
//
// 两种请求必须区分：
//   - `?status=`（前端「全部」）→ 原样把空串交给 store，store 按「无 WHERE」查全量；
//   - 不带 status 参数（curl / 旧客户端）→ 默认只看待审批。
//
// 变异哨兵：把 handler 改回 `if status == "" { status = pending }`，
// 「全部」子用例的 listGotStatus 会变成 pending 而红。
func TestListPending_AllTabPassesEmptyStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	call := func(query string) (string, int) {
		t.Helper()
		store := &captureRequests{}
		h := &GrantRequestHandler{Requests: store}
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(ctxUserID, int64(1))
			c.Set(ctxUsername, "dba")
			c.Set(ctxRole, string(model.RoleDBA))
			c.Next()
		})
		r.GET("/grant/requests", h.ListPending)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/grant/requests"+query, nil)
		r.ServeHTTP(w, req)
		return store.listGotStatus, w.Code
	}

	t.Run("全部：status= 空串必须透传", func(t *testing.T) {
		got, code := call("?status=")
		if code != http.StatusOK {
			t.Fatalf("status code = %d, want 200", code)
		}
		if got != "" {
			t.Fatalf("ListByStatus 收到 %q，want 空串（「全部」不能默认成 pending）", got)
		}
	})

	t.Run("未传 status 默认只看待审批", func(t *testing.T) {
		got, code := call("")
		if code != http.StatusOK {
			t.Fatalf("status code = %d, want 200", code)
		}
		if got != string(model.RequestPending) {
			t.Fatalf("ListByStatus 收到 %q，want %q", got, model.RequestPending)
		}
	})

	t.Run("具体状态原样透传", func(t *testing.T) {
		got, code := call("?status=approved")
		if code != http.StatusOK {
			t.Fatalf("status code = %d, want 200", code)
		}
		if got != string(model.RequestApproved) {
			t.Fatalf("ListByStatus 收到 %q，want %q", got, model.RequestApproved)
		}
	})
}

// doCreate 直接对 Create handler 发请求（注入身份，绕开 JWT）。
func doCreate(t *testing.T, h *GrantRequestHandler, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(7))
		c.Set(ctxUsername, "dev")
		c.Set(ctxRole, string(model.RoleDeveloper))
		c.Next()
	})
	r.POST("/grant/requests", h.Create)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/grant/requests", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

// TestCreateGrantRequest_RejectsOpenDatasource 锁住「免申请查询」的数据源不能提交申请。
//
// 这类数据源的权限来自 datasource.open_query 本身，不存在 grant_record，
// 所以 AppliedDatasourceIDs 一定查不到它——只靠「已申请」那道闸门是拦不住的。
// 申请页会把按钮置灰，但那是展示层：手工调接口、或两个标签页同时点，
// 都能塞进一张 DBA 没法处理（也不该批）的单子，堆在待审批队列里。
//
// 必须用 409 而不是 403：前端全局拦截器对任何 403 都 clearSession() + 跳登录页
// （见 web/src/api/client.ts），业务性拒绝统一用 409。
//
// 变异哨兵（已实测，改坏会红）：
//   - 删掉 handler 里的 `if ds.OpenQuery` 分支 → 本用例红（会落库并回 201）。
func TestCreateGrantRequest_RejectsOpenDatasource(t *testing.T) {
	store := &captureRequests{}
	h := &GrantRequestHandler{
		Requests: store,
		Datasrc: &applyableStub{items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			ApplyEnabled: true, MaxApplyDays: 7, OpenQuery: true,
		}}},
	}
	raw, _ := json.Marshal(map[string]any{
		"datasource_id": 1, "days": 3, "reason": "想查订单",
	})
	w := doCreate(t, h, raw)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body=%s", w.Code, w.Body.String())
	}
	if len(store.got) != 0 {
		t.Errorf("免申请数据源不应落库申请单，实际落了 %d 条", len(store.got))
	}
}

// TestListApplyable_CarriesOpenQuery 验证 open_query 随列表下发到线上形态。
//
// 申请页靠这个字段把按钮置灰成「无需申请」。字段缺失或类型不对时，
// 前端 `r.open_query` 恒为 undefined，按钮会一直可点，点了才被 409 挡回。
//
// 断言打在线上 JSON 上而不是结构体上：字段名写错（openQuery / open_query）
// 或被 `json:"-"` 藏掉，结构体断言察觉不到。
func TestListApplyable_CarriesOpenQuery(t *testing.T) {
	h := &GrantRequestHandler{
		Requests: &captureRequests{},
		Datasrc: &applyableStub{items: []model.Datasource{
			{ID: 1, Name: "shop", Type: model.TypePostgreSQL, ApplyEnabled: true},
			{ID: 2, Name: "order", Type: model.TypeMySQL, ApplyEnabled: true, OpenQuery: true},
		}},
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(7))
		c.Set(ctxUsername, "dev")
		c.Set(ctxRole, string(model.RoleDeveloper))
		c.Next()
	})
	r.GET("/grant/applyable", h.ListApplyable)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/grant/applyable", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	// 用 map[string]any 解，强制校验类型：这里要的是 JSON 布尔，
	// 拿到 nil / 字符串都算失败。
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	got := map[int64]any{}
	for _, it := range resp.Items {
		id, ok := it["id"].(float64)
		if !ok {
			t.Fatalf("item 缺少数字 id: %v", it)
		}
		got[int64(id)] = it["open_query"]
	}
	if v, ok := got[1].(bool); !ok || v {
		t.Errorf("数据源 1 未开开关：open_query = %#v，want false", got[1])
	}
	if v, ok := got[2].(bool); !ok || !v {
		t.Errorf("数据源 2 开了开关：open_query = %#v，want true", got[2])
	}
}
