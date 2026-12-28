package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
)

// pgSchemaAdapter 在 okAdapter 基础上实现 adapter.SchemaLister（只有 PG 有这一层）。
type pgSchemaAdapter struct {
	*okAdapter
	schemas []string
	err     error
	// gotDB 记录工厂收到的 database：schema 列表必须按目标库去取，
	// 用引导库取等于把另一个库的 schema 当成这个库的。
	gotDB string
}

func (p *pgSchemaAdapter) ListSchemas(ctx context.Context) ([]string, error) {
	return p.schemas, p.err
}

// pgSchemaHandler 装配一条 PG 数据源（id=1）的 schema 链路。
func pgSchemaHandler(ad adapter.Adapter, factoryErr error, enf querysvcEnforcer) *MetadataHandler {
	return &MetadataHandler{
		Store: seedDS(),
		Factory: func(_ int64, database string) (adapter.Adapter, *model.Datasource, error) {
			if factoryErr != nil {
				return nil, nil, factoryErr
			}
			if p, ok := ad.(*pgSchemaAdapter); ok {
				p.gotDB = database
			}
			// 回传数据源行：handler 靠它判断类型（PG 才走 schema 这一层）
			return ad, &model.Datasource{ID: 1, Name: "pg", Type: model.TypePostgreSQL}, nil
		},
		Enforcer: enf,
	}
}

func getSchemas(t *testing.T, h *MetadataHandler, path string) (int, []string) {
	t.Helper()
	w := httptest.NewRecorder()
	newMetadataRouter(t, h).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	var resp struct {
		Items []string `json:"items"`
		Error string   `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp.Items
}

// TestMetadata_ListSchemas 覆盖 /schemas 的四条语义。
//
// 「空且 200」必须只表达「确实一个 schema 都没有」：故障必须 502，
// 否则用户看到空下拉会去查权限，而真相是连不上库。
func TestMetadata_ListSchemas(t *testing.T) {
	t.Run("成功：按目标 database 取，并按授权过滤", func(t *testing.T) {
		ad := &pgSchemaAdapter{okAdapter: &okAdapter{}, schemas: []string{"public", "audit"}}
		h := pgSchemaHandler(ad, nil, allowAll{})
		code, items := getSchemas(t, h, "/datasources/1/schemas?db=shop")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
		if len(items) != 2 || items[0] != "audit" || items[1] != "public" {
			t.Errorf("items = %v, want [audit public]（排序后）", items)
		}
		if ad.gotDB != "shop" {
			t.Errorf("工厂收到的 database = %q, want shop（schema 必须按目标库取）", ad.gotDB)
		}
	})

	t.Run("库级闸门：无该库权限 → 403", func(t *testing.T) {
		ad := &pgSchemaAdapter{okAdapter: &okAdapter{}, schemas: []string{"public"}}
		h := pgSchemaHandler(ad, nil, denyAll{})
		if code, _ := getSchemas(t, h, "/datasources/1/schemas?db=shop"); code != http.StatusForbidden {
			t.Errorf("status = %d, want 403（没这个库权限的人不该知道它有哪些 schema）", code)
		}
	})

	t.Run("缺 db → 400", func(t *testing.T) {
		h := pgSchemaHandler(&pgSchemaAdapter{okAdapter: &okAdapter{}}, nil, allowAll{})
		if code, _ := getSchemas(t, h, "/datasources/1/schemas"); code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", code)
		}
	})

	t.Run("连不上 → 502（不能降级成空列表）", func(t *testing.T) {
		h := pgSchemaHandler(nil, errors.New("dial tcp: connection refused"), allowAll{})
		if code, _ := getSchemas(t, h, "/datasources/1/schemas?db=shop"); code != http.StatusBadGateway {
			t.Errorf("status = %d, want 502", code)
		}
	})

	t.Run("适配器不支持 SchemaLister → 502", func(t *testing.T) {
		// 装配缺陷必须报出来，而不是静默给一个空下拉
		h := pgSchemaHandler(&okAdapter{}, nil, allowAll{})
		if code, _ := getSchemas(t, h, "/datasources/1/schemas?db=shop"); code != http.StatusBadGateway {
			t.Errorf("status = %d, want 502", code)
		}
	})

	t.Run("非 PG → 200 空数组", func(t *testing.T) {
		h := &MetadataHandler{
			Store:    seedDS(),
			Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
			Enforcer: allowAll{},
		}
		code, items := getSchemas(t, h, "/datasources/2/schemas?db=0")
		if code != http.StatusOK || len(items) != 0 {
			t.Errorf("status = %d, items = %v, want 200 + 空（Redis 没有 schema 这一层）", code, items)
		}
	})
}

// TestMetadata_PGTablesRequireSchema 守住「PG 缺 schema 一律 400」。
//
// 后端不猜默认 schema：猜错就是把另一个 schema 的表当成这个 schema 的，
// 而用户在界面上看不出差别。
func TestMetadata_PGTablesRequireSchema(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)
	for _, path := range []string{
		"/datasources/1/tables?db=shop",
		"/datasources/1/columns?db=shop&table=orders",
		"/datasources/1/schema?db=shop",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400（PG 缺 schema）", path, w.Code)
		}
	}
	// 带上 schema 就必须放行：否则上面那条会把 PG 的正常路径一起拦死
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/datasources/1/tables?db=shop&schema=public", nil))
	if w.Code != http.StatusOK {
		t.Errorf("带 schema 时 status = %d, want 200", w.Code)
	}
}

// TestCheckTicketPGDB 钉住存量 PostgreSQL 工单的处置。
//
// 执行**必须拒**：回落引导库等于把语句落在建单时根本没打算改的库上，
// 而且它会在没有任何报错的情况下生效。
// 回滚**不拦**：存量单当初就是在数据源配置的那个库上执行的，回滚落回同一个库
// 恰好是对的；拦住它等于让已经改进去的数据无法撤回。
func TestCheckTicketPGDB(t *testing.T) {
	pg := &model.Datasource{ID: 1, Type: model.TypePostgreSQL}
	my := &model.Datasource{ID: 2, Type: model.TypeMySQL}
	dsErr := errors.New("datasource not found")

	cases := []struct {
		name     string
		ds       *model.Datasource
		dsErr    error
		rollback bool
		dbName   string
		wantErr  bool
	}{
		{name: "存量 PG 工单执行 → 拒", ds: pg, dbName: "", wantErr: true},
		{name: "存量 PG 工单回滚 → 放行", ds: pg, rollback: true, dbName: "", wantErr: false},
		{name: "新 PG 工单执行 → 放行", ds: pg, dbName: "shop", wantErr: false},
		{name: "非 PG 缺 db_name → 放行", ds: my, dbName: "", wantErr: false},
		{name: "数据源读不到 → 交回调用方", ds: pg, dsErr: dsErr, dbName: "", wantErr: false},
		{name: "空白 db_name 按缺处理", ds: pg, dbName: "   ", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := checkTicketPGDB(c.ds, c.dsErr, c.rollback, c.dbName)
			if c.wantErr {
				if err == nil {
					t.Fatal("应当拒绝")
				}
				// 文案必须带「没有执行」：审批人 / 申请人据此知道语句没发出去，
				// 而不是「执行失败了」——两者的处置完全不同。
				if !strings.Contains(err.Error(), "没有执行") {
					t.Errorf("文案必须写明语句没有发出去: %q", err.Error())
				}
			} else if err != nil {
				t.Errorf("不该报错，实际: %v", err)
			}
		})
	}
}
