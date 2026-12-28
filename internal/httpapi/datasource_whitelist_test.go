package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
)

// doDatasourceReq 发一次数据源创建 / 更新请求，返回响应。
func doDatasourceReq(t *testing.T, r *gin.Engine, tok, method, path string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestDatasource_Whitelist_Normalized 断言白名单的归一与类型收窄。
//
// 变异哨兵：
//   - 把 normalizeDatabases 的 trim / 去重 / 去空去掉 → 落库值对不上；
//   - 把「非 PG 留空」去掉 → 非 PG 会带着白名单落库（库里留一份没人读的配置，
//     将来改语义时它会突然生效）。
func TestDatasource_Whitelist_Normalized(t *testing.T) {
	cases := []struct {
		name string
		typ  string
		port int
		in   []string
		want []string
	}{
		{
			name: "PG 归一：trim、去空、去重",
			typ:  "postgresql", port: 5432,
			in:   []string{" shop ", "", "crm", "shop", "   "},
			want: []string{"shop", "crm"},
		},
		{
			name: "PG 全空等价于留空",
			typ:  "postgresql", port: 5432,
			in:   []string{"", "  "},
			want: nil,
		},
		{
			name: "非 PG 忽略白名单",
			typ:  "mysql", port: 3306,
			in:   []string{"shop"},
			want: nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			ds := &memDatasources{}
			r := buildRouterWithStore(t, ds, "dba")
			tok := loginAndGetToken(t, r, "alice", "correct")

			w := doDatasourceReq(t, r, tok, http.MethodPost, "/api/v1/datasources", map[string]any{
				"name": "ds-" + c.typ, "type": c.typ, "host": "h", "port": c.port,
				"username": "ro", "password": "pw", "databases": c.in,
			})
			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201, body=%s", w.Code, w.Body.String())
			}
			if len(ds.items) != 1 {
				t.Fatalf("应当落库 1 条，实际 %d 条", len(ds.items))
			}
			got := ds.items[0].Databases
			if len(got) == 0 && len(c.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("落库白名单 = %#v, want %#v", got, c.want)
			}
		})
	}
}

// TestDatasource_Whitelist_UpdateOmittedKeepsOld 守住「缺省即不改」。
//
// store 的 UPDATE 是**全量覆盖** db_whitelist 列，所以「没传」与「传空数组」
// 在 store 层是同一件事。必须在 handler 层把两者分开：把没传当成空数组，
// 旧版前端 / 脚本 / curl 的一次 PUT（哪怕只改描述）就会静默清空白名单——
// DBA 配好的收窄范围无痕消失，变成「自动发现全部库」。
//
// 变异哨兵：删掉 handler 里 `if req.Databases == nil { ds.Databases = old.Databases }`
// → 「不传」这条用例会红。
func TestDatasource_Whitelist_UpdateOmittedKeepsOld(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
		want []string
	}{
		{
			name: "不传 databases → 保留原白名单",
			body: map[string]any{"name": "shop", "type": "postgresql", "host": "h", "port": 5432, "username": "ro"},
			want: []string{"shop", "crm"},
		},
		{
			name: "显式传空数组 → 清空（自动发现）",
			body: map[string]any{"name": "shop", "type": "postgresql", "host": "h", "port": 5432, "username": "ro",
				"databases": []string{}},
			want: nil,
		},
		{
			name: "传新值 → 覆盖",
			body: map[string]any{"name": "shop", "type": "postgresql", "host": "h", "port": 5432, "username": "ro",
				"databases": []string{"only"}},
			want: []string{"only"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			ds := &memDatasources{items: []model.Datasource{{
				ID: 1, Name: "shop", Type: model.TypePostgreSQL,
				Host: "h", Port: 5432, Username: "ro",
				Databases: []string{"shop", "crm"},
			}}}
			r := buildRouterWithStore(t, ds, "dba")
			tok := loginAndGetToken(t, r, "alice", "correct")

			w := doDatasourceReq(t, r, tok, http.MethodPut, "/api/v1/datasources/1", c.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
			}
			got := ds.items[0].Databases
			if len(got) == 0 && len(c.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("白名单 = %#v, want %#v", got, c.want)
			}
		})
	}
}

// TestDatasource_Whitelist_RejectsWildcard 守住「白名单必须是字面库名」。
//
// 留着通配符比报错更糟：白名单是精确匹配，写了 * 之后任何真实库名都不匹配，
// 等于把整条数据源锁死；而用户以为「配了 * 就等于全部」。
// 真正的「全部」是**留空**。
func TestDatasource_Whitelist_RejectsWildcard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{items: []model.Datasource{{
		ID: 1, Name: "shop", Type: model.TypePostgreSQL, Host: "h", Port: 5432, Username: "ro",
	}}}
	r := buildRouterWithStore(t, ds, "dba")
	tok := loginAndGetToken(t, r, "alice", "correct")

	for _, bad := range []string{"*", "shop*", "%"} {
		w := doDatasourceReq(t, r, tok, http.MethodPut, "/api/v1/datasources/1", map[string]any{
			"name": "shop", "type": "postgresql", "host": "h", "port": 5432, "username": "ro",
			"databases": []string{bad},
		})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("databases=%q: status = %d, want 400, body=%s", bad, w.Code, w.Body.String())
		}
	}
	if len(ds.items[0].Databases) != 0 {
		t.Errorf("被拒的请求不该改白名单，实际 = %#v", ds.items[0].Databases)
	}
}
