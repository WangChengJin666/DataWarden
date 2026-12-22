package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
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
//     → 「缺省保留」那条红；
//   - 把 req.OpenQuery 改回值类型 bool → 缺省与显式 false 不可区分，「缺省保留」红。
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

// open_query=true 且 apply_enabled=false 是自洽配置（既然免申请，就不需要申请入口）。
// 此时必须回 409 而不是 apply_enabled 那条拒绝：403 会让前端 clearSession()
// 跳登录页，把一个合法请求变成「登录死循环」。
//
// 变异哨兵（已实测，改坏会红）：把 handler 里 OpenQuery 判定挪回
// apply_enabled 之后 → 这条红（会拿到 apply_enabled 的拒绝）。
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

// 写入**失败**时不能触发策略重建：notifyChanged 的语义是「写入成功后刷新」，
// 失败时刷新只会把一次失败请求变成一次无谓的全量策略重建。
//
// 这条走的是 Update 现在新增的「先读旧值」路径：数据源不存在 → 404，
// 既不落库也不刷新。
func TestDatasource_FailedWriteDoesNotTriggerAuthzRefresh(t *testing.T) {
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
	return nil, nil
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
