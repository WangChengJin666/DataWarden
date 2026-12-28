package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/authz"
	"github.com/opensourceprj/datawarden/internal/model"
)

// newDatasourceHandlerRouter 只挂数据源写接口，并直接注入 DBA 身份。
func newDatasourceHandlerRouter(h *DatasourceHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(1))
		c.Set(ctxUsername, "dba")
		c.Set(ctxRole, string(model.RoleDBA))
		c.Next()
	})
	r.POST("/datasources", h.Create)
	r.PUT("/datasources/:id", h.Update)
	r.DELETE("/datasources/:id", h.Delete)
	return r
}

func doJSON(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// 请求体里的 open_query 必须原样落到模型上；缺省必须是 false。
//
// 变异哨兵：toModel 里漏掉 OpenQuery → 第一条红；把字段写成
// `OpenQuery: r.OpenQuery || true` 之类的默认值 → 第二条红。
func TestDatasourceReq_ToModel_CarriesOpenQuery(t *testing.T) {
	yes := true
	on := datasourceReq{Type: string(model.TypeMySQL), Name: "n", Host: "h", Port: 3306, OpenQuery: &yes}
	if !on.toModel().OpenQuery {
		t.Error("open_query=true 必须带到模型上")
	}
	off := datasourceReq{Type: string(model.TypeMySQL), Name: "n", Host: "h", Port: 3306}
	if off.toModel().OpenQuery {
		t.Error("不带 open_query 时必须是 false（需要申请），不能被默认打开")
	}
	// 显式 false 与「没传」在 toModel 上同值，但 Update 侧语义不同（见
	// TestDatasource_UpdateKeepsOpenQueryWhenAbsent），别把两者合并成一种。
	no := false
	explicit := datasourceReq{Type: string(model.TypeMySQL), Name: "n", Host: "h", Port: 3306, OpenQuery: &no}
	if explicit.toModel().OpenQuery {
		t.Error("open_query=false 必须带到模型上（显式关闭）")
	}
}

// 开关是权限开关：写入成功后必须**立刻**触发策略重建。
//
// 只靠定时刷新（默认 60s）意味着关掉开关后的一分钟里开发者仍能免申请查询，
// 与「吊销授权必须即时生效」是同一条红线。
//
// 变异哨兵：把 Create / Update / Delete 任一处 notifyChanged 去掉，
// 对应分支的计数断言会红。
func TestDatasource_ChangeTriggersAuthzRefresh(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"create", http.MethodPost, "/datasources",
			`{"name":"pg","type":"postgresql","host":"h","port":5432,"database":"shop","open_query":true}`},
		{"update", http.MethodPut, "/datasources/7",
			`{"name":"shop-prod","type":"mysql","host":"h","port":3306,"open_query":false}`},
		{"delete", http.MethodDelete, "/datasources/7", ``},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := &memDatasources{items: []model.Datasource{
				{ID: 7, Name: "shop-prod", Type: model.TypeMySQL, Host: "h", Port: 3306},
			}}
			calls := 0
			h := &DatasourceHandler{
				Store:    store,
				OnChange: func(context.Context) { calls++ },
			}
			r := newDatasourceHandlerRouter(h)

			w := doJSON(r, c.method, c.path, c.body)
			if w.Code >= 400 {
				t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
			}
			if calls != 1 {
				t.Errorf("写入成功后必须触发一次策略重建，实际 %d 次", calls)
			}
		})
	}
}

// 开关值必须真的写进 store（而不是只回显在响应里）。
func TestDatasource_UpdatePersistsOpenQuery(t *testing.T) {
	store := &memDatasources{items: []model.Datasource{
		{ID: 7, Name: "shop-prod", Type: model.TypeMySQL, Host: "h", Port: 3306},
	}}
	h := &DatasourceHandler{Store: store}
	r := newDatasourceHandlerRouter(h)

	w := doJSON(r, http.MethodPut, "/datasources/7",
		`{"name":"shop-prod","type":"mysql","host":"h","port":3306,"open_query":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	got, err := store.Get(context.Background(), 7)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !got.OpenQuery {
		t.Error("open_query=true 必须落库")
	}
}

// MCP 侧的「这个身份能不能碰这个数据源」判定。
//
// 放行条件是**策略层已授予整源**（ds:<id>:*:*），而不是读 ds.OpenQuery 这一列：
// 免申请策略靠 g 段生效，AllRoles 只取 active 用户、策略只发给 developer。
// 读列会绕过账号状态与角色，让停用账号（token 12 小时内仍有效）经 MCP
// 枚举开放数据源的存在与 Redis 的全部 db 号（Redis 分支不做权限过滤）。
//
// 变异哨兵（已实测，改坏会红）：
//   - 把 Enforce 的 object 写成别的（如 ds:<id>:shop:*）→ 「开放源放行」红；
//   - 把整源 Enforce 写成恒真 → 「零授权 / 无策略时拒绝」红；
//   - 把判定改回 `if ds.OpenQuery { return ds, nil }` → 「无策略时必须拒绝」红。
func TestMetadata_DatasourceForTool_OpenDatasource(t *testing.T) {
	newStore := func() *grantStorer {
		return &grantStorer{
			memDatasources: &memDatasources{items: []model.Datasource{
				{ID: 1, Name: "pg-open", Type: model.TypePostgreSQL, Database: "shop", OpenQuery: true},
				{ID: 2, Name: "pg-closed", Type: model.TypePostgreSQL, Database: "shop"},
			}},
			scopes: nil, // 零授权
		}
	}

	t.Run("策略已授予整源时放行", func(t *testing.T) {
		e, err := authz.NewEnforcer()
		if err != nil {
			t.Fatalf("new enforcer: %v", err)
		}
		if err := e.AddRoleForUser("u:1", "developer"); err != nil {
			t.Fatalf("bind role: %v", err)
		}
		if err := e.AddOpenDatasourcePolicies([]int64{1}); err != nil {
			t.Fatalf("add open policies: %v", err)
		}
		h := &MetadataHandler{Store: newStore(), Enforcer: e}

		if _, err := h.datasourceForTool(context.Background(), 1, 1); err != nil {
			t.Errorf("免申请数据源应放行，实际 %v", err)
		}
		if _, err := h.datasourceForTool(context.Background(), 1, 2); err == nil {
			t.Error("未开开关且零授权的数据源必须拒绝")
		}
	})

	// 开关开着但策略还没重建（或账号已被停用、g 段已解绑）时必须拒绝：
	// 这正是「读列早退」会漏掉的情形。
	t.Run("开关开着但策略未授予时拒绝", func(t *testing.T) {
		h := &MetadataHandler{Store: newStore(), Enforcer: denyAll{}}
		if _, err := h.datasourceForTool(context.Background(), 1, 1); err == nil {
			t.Error("策略层没有整源授权时必须拒绝，不能只凭 open_query 列放行")
		}
	})
}

// 免申请数据源的库列表要按权限过滤后的**全量**返回：
// 策略层已放行整源，元数据层不能因为「没有 grant_record」而回空。
func TestMetadata_ListDatabases_OpenDatasourceIsNotFilteredOut(t *testing.T) {
	// 用真实 Casbin：免申请策略是按 developer 角色授予的整源策略，
	// 用替身伪造「放行」会掩盖真实判定路径。
	e, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	if err := e.AddRoleForUser("u:1", "developer"); err != nil {
		t.Fatalf("bind role: %v", err)
	}
	if err := e.AddOpenDatasourcePolicies([]int64{1}); err != nil {
		t.Fatalf("add open policies: %v", err)
	}

	h := &MetadataHandler{
		Store: &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "pg-open", Type: model.TypePostgreSQL, Database: "shop", OpenQuery: true},
			{ID: 2, Name: "pg-closed", Type: model.TypePostgreSQL, Database: "shop"},
		}},
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
			return &okAdapter{databases: []string{"shop", "crm"}}, nil
		}),
		Enforcer: e,
	}
	r := newMetadataRouter(t, h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/databases", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Items []string `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Items) != 2 {
		t.Errorf("免申请数据源应列出全部库，实际 %v", body.Items)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/2/databases", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Items) != 0 {
		t.Errorf("未开开关且零授权的数据源必须过滤掉全部库，实际 %v", body.Items)
	}
}
