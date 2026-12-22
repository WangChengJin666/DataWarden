package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/opensourceprj/datawarden/internal/model"
)

// 本文件是第 1 轮复核后的补强用例：覆盖「Update 全量覆盖会静默关掉开关」
// 「open_query 的 409 必须排在 apply_enabled 之前」「grants/mine 的 open 字段
// 必须是线上 JSON 布尔」。

// Update 不带 open_query 时必须**保留原值**。
//
// Update 是全量覆盖：把「没传」当成 false，意味着任何旧版前端 / 脚本 / curl
// 的一次 PUT（哪怕只改描述）都会静默关掉免申请开关——用户「本来能查，
// 突然又要申请」，而 DBA 什么都没动过。
//
// 变异哨兵（已实测，改坏会红）：
//   - 去掉 Update 里的 `if req.OpenQuery == nil { ds.OpenQuery = old.OpenQuery }`
//     → 「缺省保留」那条红。
//
// 如实说明一条**不会**让本用例变红的写法：把 req.OpenQuery 改回值类型 bool。
// 那会让本测试文件本身编译失败（`OpenQuery: &yes`），不是运行期变红——
// 「缺省与显式 false 不可区分」这件事由类型系统保证，不需要用例守。
func TestDatasource_UpdateKeepsOpenQueryWhenAbsent(t *testing.T) {
	newStore := func() *memDatasources {
		return &memDatasources{items: []model.Datasource{
			{ID: 7, Name: "shop-prod", Type: model.TypeMySQL, Host: "h", Port: 3306, OpenQuery: true},
		}}
	}

	t.Run("缺省保留原值", func(t *testing.T) {
		store := newStore()
		r := newDatasourceHandlerRouter(&DatasourceHandler{Store: store})
		w := doJSON(r, http.MethodPut, "/datasources/7",
			`{"name":"shop-prod","type":"mysql","host":"h","port":3306}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		got, err := store.Get(context.Background(), 7)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if !got.OpenQuery {
			t.Error("请求没带 open_query 时必须保留原值 true，不能静默关掉免申请")
		}
	})

	// null 与「缺失」同义（Go 解成 nil）→ 保留原值。这条口径要写进契约：
	// 显式传了 null 却没生效，调用方需要知道这是有意的。
	t.Run("null 等价于缺省", func(t *testing.T) {
		store := newStore()
		r := newDatasourceHandlerRouter(&DatasourceHandler{Store: store})
		w := doJSON(r, http.MethodPut, "/datasources/7",
			`{"name":"shop-prod","type":"mysql","host":"h","port":3306,"open_query":null}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		got, err := store.Get(context.Background(), 7)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if !got.OpenQuery {
			t.Error("open_query=null 必须按「没传」处理：保留原值 true")
		}
	})

	// 类型错必须回 400，不能被当成 true 或 false 静默接受。
	t.Run("类型错回 400", func(t *testing.T) {
		store := newStore()
		r := newDatasourceHandlerRouter(&DatasourceHandler{Store: store})
		w := doJSON(r, http.MethodPut, "/datasources/7",
			`{"name":"shop-prod","type":"mysql","host":"h","port":3306,"open_query":"true"}`)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("显式 false 才关掉", func(t *testing.T) {
		store := newStore()
		r := newDatasourceHandlerRouter(&DatasourceHandler{Store: store})
		w := doJSON(r, http.MethodPut, "/datasources/7",
			`{"name":"shop-prod","type":"mysql","host":"h","port":3306,"open_query":false}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		got, err := store.Get(context.Background(), 7)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.OpenQuery {
			t.Error("显式 open_query=false 必须关掉开关")
		}
	})
}

// Update 的「先读旧值」读**失败**时必须回 500，而不是 404。
//
// 这正是本仓库反复修的那类缺陷：把故障说成「不存在」会引导 DBA 去核对数据源
// 名称、甚至重建数据源，而真相是平台库连不上。memDatasources 的 getErr 就是为
// 守这条而存在的（见 testhelper_test.go 的注释），但此前没有用例用它。
//
// 变异哨兵（已实测，改坏会红）：把 handler 里的 `isDatasourceMissing(err)`
// 改成 `err != nil`（故障也回 404）→ 这条红。
func TestDatasource_UpdateReadFailureIs500(t *testing.T) {
	store := &memDatasources{
		items:  []model.Datasource{{ID: 7, Name: "shop-prod", Type: model.TypeMySQL, Host: "h", Port: 3306}},
		getErr: map[int64]error{7: errors.New("conn reset")},
	}
	calls := 0
	h := &DatasourceHandler{
		Store:    store,
		OnChange: func(context.Context) { calls++ },
	}
	r := newDatasourceHandlerRouter(h)

	w := doJSON(r, http.MethodPut, "/datasources/7",
		`{"name":"shop-prod","type":"mysql","host":"h","port":3306,"open_query":true}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500（读失败 ≠ 不存在）, body=%s", w.Code, w.Body.String())
	}
	if calls != 0 {
		t.Errorf("读失败时不应触发策略重建，实际 %d 次", calls)
	}
}

// open_query=true 且 apply_enabled=false 是自洽配置（既然免申请，就不需要申请入口）。
// 此时必须命中**免申请**那条拒绝，而不是 apply_enabled 那条。
//
// 两条拒绝现在都是 409（业务性拒绝统一 409：403 会让前端 clearSession() 跳登录），
// 所以只判状态码分不清命中的是哪条——必须断言文案。
//
// 变异哨兵（已实测，改坏会红）：把 handler 里 OpenQuery 判定挪回 apply_enabled
// 之后，或整段删掉 → 文案断言红。
func TestCreateGrantRequest_OpenBeforeApplyGate(t *testing.T) {
	store := &captureRequests{}
	h := &GrantRequestHandler{
		Requests: store,
		Datasrc: &applyableStub{items: []model.Datasource{{
			ID: 1, Name: "shop", Type: model.TypePostgreSQL,
			ApplyEnabled: false, MaxApplyDays: 7, OpenQuery: true,
		}}},
	}
	raw, _ := json.Marshal(map[string]any{
		"datasource_id": 1, "days": 3, "reason": "x",
	})
	w := doCreate(t, h, raw)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（不能是 403：前端会清会话跳登录）, body=%s",
			w.Code, w.Body.String())
	}
	// 必须断言文案：apply_enabled 的拒绝同样是 409，只判状态码分不清命中的是哪条
	// （实测：把 OpenQuery 分支整段删掉，只判 409 时这条仍绿）。
	if !strings.Contains(w.Body.String(), "免申请") {
		t.Errorf("必须命中免申请分支（而不是 apply_enabled 那条），body=%s", w.Body.String())
	}
	if len(store.got) != 0 {
		t.Errorf("免申请数据源不应落库申请单，实际落了 %d 条", len(store.got))
	}
}

// 数据源不存在时不能触发策略重建：notifyChanged 的语义是「写入成功后刷新」。
//
// 这条只覆盖 Update 新增的「先读旧值」路径（不存在 → 404，既不落库也不刷新）；
// 读**故障**（500）由 TestDatasource_UpdateReadFailureIs500 覆盖。
func TestDatasource_UpdateMissingDoesNotTriggerAuthzRefresh(t *testing.T) {
	store := &memDatasources{items: []model.Datasource{}}
	calls := 0
	h := &DatasourceHandler{
		Store:    store,
		OnChange: func(context.Context) { calls++ },
	}
	r := newDatasourceHandlerRouter(h)

	w := doJSON(r, http.MethodPut, "/datasources/999",
		`{"name":"nope","type":"mysql","host":"h","port":3306,"open_query":true}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404, body=%s", w.Code, w.Body.String())
	}
	if calls != 0 {
		t.Errorf("写入失败时不应触发策略重建，实际 %d 次", calls)
	}
}

// grantsMineStub 只实现 ListMine 需要的两个方法，其余走 panic-free 的零值。
type grantsMineStub struct {
	mine []model.DatasourceBrief
}

func (g *grantsMineStub) ListActive(ctx context.Context, limit int) ([]model.GrantView, error) {
	return nil, nil
}
func (g *grantsMineStub) Get(ctx context.Context, id int64) (*model.Grant, error) {
	// 与真实 GrantStore.Get 同语义：未命中回包装后的 pgx.ErrNoRows，
	// 不能回 (nil, nil)——那会让调用方把「不存在」当成「存在但为空」而空指针。
	return nil, fmt.Errorf("query grant %d: %w", id, pgx.ErrNoRows)
}
func (g *grantsMineStub) Revoke(ctx context.Context, id int64) error { return nil }
func (g *grantsMineStub) SetCanExport(ctx context.Context, id int64, canExport bool) (bool, error) {
	return false, nil
}
func (g *grantsMineStub) MyDatasources(ctx context.Context, userID int64) ([]model.DatasourceBrief, error) {
	return g.mine, nil
}
func (g *grantsMineStub) AllDatasources(ctx context.Context) ([]model.DatasourceBrief, error) {
	return nil, nil
}

// DatasourceBrief.Open 必须以 JSON 布尔出现在 /grants/mine 的响应里。
//
// 查询页靠它标注「免申请」。断言打在线上 JSON 的类型上：字段名写错
// （openQuery / is_open）或被 `json:"-"` 藏掉时，结构体层的断言察觉不到，
// 而前端的标注会静默消失。
//
// 变异哨兵（已实测，改坏会红）：把 model.DatasourceBrief.Open 的 json tag
// 改掉 → 这条红。
func TestListMine_CarriesOpenFlagInJSON(t *testing.T) {
	h := &GrantHandler{Store: &grantsMineStub{mine: []model.DatasourceBrief{
		{ID: 1, Name: "shop", Type: model.TypeMySQL, Open: false},
		{ID: 2, Name: "order", Type: model.TypeMySQL, Open: true},
	}}}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(7))
		c.Set(ctxUsername, "dev")
		c.Set(ctxRole, string(model.RoleDeveloper))
		c.Next()
	})
	r.GET("/grants/mine", h.ListMine)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/grants/mine", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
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
		got[int64(id)] = it["open"]
	}
	if v, ok := got[1].(bool); !ok || v {
		t.Errorf("数据源 1 未开开关：open = %#v，want false", got[1])
	}
	if v, ok := got[2].(bool); !ok || !v {
		t.Errorf("数据源 2 开了开关：open = %#v，want true", got[2])
	}
}
