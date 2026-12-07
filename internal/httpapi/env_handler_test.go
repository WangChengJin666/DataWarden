package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// memEnvs 是环境的内存替身。语义必须与 store 一致：
// 内置行拒绝改名与删除、在用环境拒绝删除、重名报 ErrEnvNameTaken。
// 替身放松这些判定时，handler 的 409 映射会变成「测试绿、线上 500」。
type memEnvs struct {
	items []model.DatasourceEnv
	next  int64
	inUse map[int64]int
}

func newMemEnvs() *memEnvs {
	return &memEnvs{
		items: []model.DatasourceEnv{{ID: 1, Name: "未分类", Sort: 0, Builtin: true}},
		next:  2,
		inUse: map[int64]int{},
	}
}

func (m *memEnvs) List(context.Context) ([]model.DatasourceEnv, error) {
	out := make([]model.DatasourceEnv, len(m.items))
	copy(out, m.items)
	for i := range out {
		out[i].DatasourceCount = m.inUse[out[i].ID]
	}
	return out, nil
}

func (m *memEnvs) Get(_ context.Context, id int64) (*model.DatasourceEnv, error) {
	for i := range m.items {
		if m.items[i].ID == id {
			e := m.items[i]
			return &e, nil
		}
	}
	return nil, store.ErrEnvNotFound
}

func (m *memEnvs) Create(_ context.Context, e *model.DatasourceEnv) (int64, error) {
	for _, it := range m.items {
		if it.Name == e.Name {
			return 0, store.ErrEnvNameTaken
		}
	}
	e.ID = m.next
	m.next++
	m.items = append(m.items, *e)
	return e.ID, nil
}

func (m *memEnvs) Update(_ context.Context, id int64, name string, sort int) error {
	for i := range m.items {
		if m.items[i].ID != id {
			continue
		}
		if m.items[i].Builtin && m.items[i].Name != name {
			return store.ErrEnvBuiltin
		}
		for _, other := range m.items {
			if other.ID != id && other.Name == name {
				return store.ErrEnvNameTaken
			}
		}
		m.items[i].Name, m.items[i].Sort = name, sort
		return nil
	}
	return store.ErrEnvNotFound
}

func (m *memEnvs) Delete(_ context.Context, id int64) error {
	for i := range m.items {
		if m.items[i].ID != id {
			continue
		}
		if m.items[i].Builtin {
			return store.ErrEnvBuiltin
		}
		if m.inUse[id] > 0 {
			return store.ErrEnvInUse
		}
		m.items = append(m.items[:i], m.items[i+1:]...)
		return nil
	}
	return store.ErrEnvNotFound
}

// newAdminFixture 起一个只挂环境 handler 的路由，
// 返回 do(method, path, body)。与 changeFixture.do 同形状，
// 但不依赖工单的替身（这一课只测配置页接口）。
func newAdminFixture(t *testing.T, role string, deps Deps) (*auth.TokenIssuer, func(method, path, body string) (int, map[string]any)) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	deps.Issuer = issuer
	deps.AuthHandler = &AuthHandler{
		Users:  &changeUsers{passwords: map[string]string{"alice": "correct"}, role: role},
		Issuer: issuer,
	}
	engine := NewRouter(deps)
	token := loginAndGetToken(t, engine, "alice", "correct")

	do := func(method, path, body string) (int, map[string]any) {
		var req *http.Request
		if body == "" {
			req = httptest.NewRequest(method, path, nil)
		} else {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		out := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	return issuer, do
}

// 所有业务性拒绝都必须是 409，不能是 403：
// web/src/api/client.ts 对 403 一律 clearSession() 跳登录，
// 把「环境还被数据源引用」报成 403 会把 DBA 踢下线。
func TestEnvHandler_BusinessRejectionsAre409(t *testing.T) {
	envs, do := newEnvFixture(t, string(model.RoleDBA))

	code, body := do("DELETE", "/api/v1/datasource-envs/1", "")
	if code != 409 {
		t.Fatalf("delete builtin: code = %d body = %v, want 409", code, body)
	}

	code, body = do("POST", "/api/v1/datasource-envs", `{"name":"未分类","sort":9}`)
	if code != 409 {
		t.Fatalf("duplicate name: code = %d body = %v, want 409", code, body)
	}

	code, body = do("PUT", "/api/v1/datasource-envs/1", `{"name":"改名","sort":9}`)
	if code != 409 {
		t.Fatalf("rename builtin: code = %d body = %v, want 409", code, body)
	}

	code, body = do("DELETE", "/api/v1/datasource-envs/999", "")
	if code != 404 {
		t.Fatalf("delete missing: code = %d body = %v, want 404", code, body)
	}

	// 「环境还被数据源引用」这条 409 必须**单独**验证（第 15 轮复核 M1）。
	//
	// 原来这里只有一句 `envs.inUse[1] = 3`，注释说「它首先会因为 builtin 被拒」
	// ——那句话把问题说破了却没被当回事：Delete 里 builtin 判定在前，
	// 这一行是死设置，ErrEnvInUse → 409 的分支从来没被执行过。
	// 实测把 writeEnvStoreError 的 StatusConflict 改成 StatusForbidden，
	// 整个 httpapi 包照样全绿——而 403 正是这条注释上面说的「会把 DBA 踢下线」。
	//
	// 所以造一个**非内置**且 inUse > 0 的环境：先建，再把它标成被引用。
	code, body = do("POST", "/api/v1/datasource-envs", `{"name":"预发","sort":20}`)
	if code != 201 {
		t.Fatalf("create env: code = %d body = %v, want 201", code, body)
	}
	var createdID int64
	for _, it := range envs.items {
		if it.Name == "预发" {
			createdID = it.ID
		}
	}
	if createdID == 0 {
		t.Fatal("新建的环境没有出现在替身里，无法继续")
	}
	envs.inUse[createdID] = 2
	code, body = do("DELETE", fmt.Sprintf("/api/v1/datasource-envs/%d", createdID), "")
	if code != 409 {
		t.Fatalf("delete in-use env: code = %d body = %v, want 409"+
			"（403 会让前端 clearSession 跳登录）", code, body)
	}
}

func TestEnvHandler_CreateAndList(t *testing.T) {
	_, do := newEnvFixture(t, string(model.RoleDBA))

	code, body := do("POST", "/api/v1/datasource-envs", `{"name":"测试","sort":10}`)
	if code != 201 {
		t.Fatalf("create: code = %d body = %v", code, body)
	}
	code, body = do("GET", "/api/v1/datasource-envs", "")
	if code != 200 {
		t.Fatalf("list: code = %d body = %v", code, body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %v, want 2", items)
	}
}

// 开发者不该能改环境配置。
//
// 理由**不是**「环境影响流转判定」——本功能的口径恰好相反：环境只是展示与
// 配色的标签，不参与任何校验或管控（见 env_store.go 头注释、0025 迁移注释、
// promote.go 的类型校验），流转只看数据源类型是否一致。
// 真正的理由是：环境是 DBA 维护的归类，开发者改它会让所有人列表里的
// 环境归属失真，进而让「测试单流转到生产」这类操作选错目标。
// 这处注释原来写的是「标签是流转审批的依据」，与需求明确否定的东西相反，
// 会误导下一次改动按它去加校验（第 15 轮复核 M3）。
//
// 这里用 403 是对的：/datasources 那片也是 403，前端拦 403 的行为是
// 清会话跳登录——角色在别处被改过时，这正是想要的结果。
// 与上面「业务拒绝用 409」不矛盾：一个是身份不匹配，一个是请求内容不合法。
func TestEnvHandler_DeveloperForbidden(t *testing.T) {
	_, do := newEnvFixture(t, string(model.RoleDeveloper))
	code, _ := do("POST", "/api/v1/datasource-envs", `{"name":"x","sort":1}`)
	if code != 403 {
		t.Fatalf("developer create env: code = %d, want 403", code)
	}
}

func TestEnvHandler_EmptyNameRejected(t *testing.T) {
	_, do := newEnvFixture(t, string(model.RoleDBA))
	code, body := do("POST", "/api/v1/datasource-envs", `{"name":"   ","sort":1}`)
	if code != 400 {
		t.Fatalf("blank name: code = %d body = %v, want 400", code, body)
	}
	// 21 个汉字超上限（按 rune 数算，按字节算会在 7 个字时就误拒）
	long := strings.Repeat("环", maxEnvNameRunes+1)
	code, body = do("POST", "/api/v1/datasource-envs", `{"name":"`+long+`","sort":1}`)
	if code != 400 {
		t.Fatalf("too long name: code = %d body = %v, want 400", code, body)
	}
	// 恰好 20 个汉字要放行
	ok := strings.Repeat("环", maxEnvNameRunes)
	code, body = do("POST", "/api/v1/datasource-envs", `{"name":"`+ok+`","sort":1}`)
	if code != 201 {
		t.Fatalf("%d-rune name should pass: code = %d body = %v", maxEnvNameRunes, code, body)
	}
}

func newEnvFixture(t *testing.T, role string) (*memEnvs, func(method, path, body string) (int, map[string]any)) {
	t.Helper()
	envs := newMemEnvs()
	_, do := newAdminFixture(t, role, Deps{
		DatasourceEnv: &DatasourceEnvHandler{Store: envs},
	})
	return envs, do
}
