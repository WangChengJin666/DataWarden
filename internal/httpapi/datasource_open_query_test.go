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
	on := datasourceReq{Type: string(model.TypeMySQL), Name: "n", Host: "h", Port: 3306, OpenQuery: true}
	if !on.toModel().OpenQuery {
		t.Error("open_query=true 必须带到模型上")
	}
	off := datasourceReq{Type: string(model.TypeMySQL), Name: "n", Host: "h", Port: 3306}
	if off.toModel().OpenQuery {
		t.Error("不带 open_query 时必须是 false（需要申请），不能被默认打开")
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

// MCP 侧的「这个身份能不能碰这个数据源」判定：免申请数据源必须放行。
//
// 与网页侧必须同口径，否则 AI 客户端会拿到「数据源不存在或无权限」，
// 而网页能查——同一件事两种说法。
//
// 变异哨兵：把 datasourceForTool 里的 ds.OpenQuery 早退删掉 → 开放源那条红；
// 把判断写成恒真 → 未开放源那条红。
func TestMetadata_DatasourceForTool_OpenDatasource(t *testing.T) {
	openStore := &grantStorer{
		memDatasources: &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "pg-open", Type: model.TypePostgreSQL, Database: "shop", OpenQuery: true},
			{ID: 2, Name: "pg-closed", Type: model.TypePostgreSQL, Database: "shop"},
		}},
		scopes: nil, // 零授权
	}
	h := &MetadataHandler{Store: openStore, Enforcer: denyAll{}}

	if _, err := h.datasourceForTool(context.Background(), 1, 1); err != nil {
		t.Errorf("免申请数据源应放行，实际 %v", err)
	}
	if _, err := h.datasourceForTool(context.Background(), 1, 2); err == nil {
		t.Error("未开开关且零授权的数据源必须拒绝")
	}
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
		Factory: func(int64) (adapter.Adapter, error) {
			return &okAdapter{databases: []string{"shop", "crm"}}, nil
		},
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
