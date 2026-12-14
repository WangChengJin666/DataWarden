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

// stubProfile 是 /me 的最小存储替身。
type stubProfile struct {
	view *model.UserView
	// called 记录 Get 是否被调过：未鉴权时必须**一次都不查库**。
	called bool
	// gotID 记录收到的 id：handler 必须用 token 里的 uid 查库，
	// 换成别的（比如写死一个 id）会让「查的是谁」这件事没人守。
	gotID int64
}

func (s *stubProfile) Get(_ context.Context, id int64) (*model.UserView, error) {
	s.called = true
	s.gotID = id
	return s.view, nil
}

func buildMeRouter(t *testing.T, role string, p ProfileLookup) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	issuer := authIssuerForTest()
	return NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "correct"}, role: role}, Issuer: issuer},
		Me:          &MeHandler{Users: p},
	})
}

// /me 必须回出姓名：侧边栏靠它显示「人是谁」，钉钉建出来的账号 username 是手机号。
//
// 变异哨兵：把 handler 里的 "display_name" 去掉 → 本用例红。
func TestMe_ReturnsDisplayName(t *testing.T) {
	stub := &stubProfile{view: &model.UserView{
		ID: 1, Username: "13800000001", DisplayName: "张三", Role: model.RoleDeveloper,
	}}
	r := buildMeRouter(t, "developer", stub)
	tok := loginAndGetToken(t, r, "alice", "correct")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	// 解到 map 而不是结构体：结构体与 json tag 共享同一份定义，
	// tag 改坏了两边一起变，断言就废了。
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp["display_name"] != "张三" {
		t.Errorf("display_name = %v, want 张三", resp["display_name"])
	}
	if resp["username"] != "13800000001" {
		t.Errorf("username = %v, want 13800000001", resp["username"])
	}
	// 角色刻意不返回：菜单按登录时写进本地会话的角色渲染，鉴权在后端每一处判定里。
	// 再给一个「库里当前角色」会造出第二个口径，而它与 token 里的角色可能不同。
	if _, ok := resp["role"]; ok {
		t.Errorf("/me 不该返回 role：%s", w.Body.String())
	}
	// 必须用 token 里的 uid 查库（memUsers 固定返回 id=1），不能是别的值。
	if stub.gotID != 1 {
		t.Errorf("handler 用来查库的 id = %d, want 1（token 里的 uid）", stub.gotID)
	}
}

// /me 对所有角色开放：开发者也要能进（不能挂角色中间件）。
//
// 三个角色逐个过一遍：只测一个角色时，将来有人给它挂上「仅超管 / 仅开发者」
// 之类的中间件，另外两个角色的失败不会有人发现。
func TestMe_AllowsAnyRole(t *testing.T) {
	for _, role := range []string{"developer", "dba", "superadmin"} {
		t.Run(role, func(t *testing.T) {
			r := buildMeRouter(t, role, &stubProfile{view: &model.UserView{ID: 1, Username: "alice"}})
			tok := loginAndGetToken(t, r, "alice", "correct")

			req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// 没登录就是 401，且不能拿 0 去查库（那会得到一句莫名其妙的 404）。
func TestMe_RequiresAuth(t *testing.T) {
	stub := &stubProfile{view: &model.UserView{ID: 1, Username: "alice"}}
	r := buildMeRouter(t, "developer", stub)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401, body=%s", w.Code, w.Body.String())
	}
	if stub.called {
		t.Fatal("未鉴权时不应查库")
	}
}

// 新建用户时姓名要落到 store，且首尾空白被去掉。
//
// 变异哨兵：handler 里不把 req.DisplayName 传给 model.User → 本用例红。
func TestCreateUser_PassesDisplayName(t *testing.T) {
	us := &fakeUserStore{}
	r := buildAccountRouter(t, "superadmin", us, nil)
	w := callAsSuperAdmin(t, r, http.MethodPost, "/api/v1/users", map[string]any{
		"username": "named", "display_name": "  张三  ", "role": "developer",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	if !us.createCalled || us.lastDisplayName != "张三" {
		t.Fatalf("store 收到的姓名 = %q, want 张三（已 trim）", us.lastDisplayName)
	}
}

// 姓名超长必须 400，且不能写库。
func TestCreateUser_RejectsTooLongDisplayName(t *testing.T) {
	us := &fakeUserStore{}
	r := buildAccountRouter(t, "superadmin", us, nil)
	w := callAsSuperAdmin(t, r, http.MethodPost, "/api/v1/users", map[string]any{
		"username": "longname", "display_name": strings.Repeat("名", model.MaxDisplayNameLen+1),
		"role": "developer",
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
	}
	if us.createCalled {
		t.Fatal("超长姓名不应写库")
	}
}

// 更新是整体替换：请求里不传 display_name 就是清空。
//
// 这条口径必须钉住，否则前端「只改角色」的请求会静默把姓名抹掉。
func TestUpdateUser_DisplayNameIsReplaced(t *testing.T) {
	us := &fakeUserStore{}
	r := buildAccountRouter(t, "superadmin", us, nil)

	w := callAsSuperAdmin(t, r, http.MethodPut, "/api/v1/users/2", map[string]any{
		"display_name": "李四", "role": "developer",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	if us.lastDisplayName != "李四" {
		t.Fatalf("store 收到的姓名 = %q, want 李四", us.lastDisplayName)
	}

	w = callAsSuperAdmin(t, r, http.MethodPut, "/api/v1/users/2", map[string]any{"role": "developer"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	if us.lastDisplayName != "" {
		t.Fatalf("不传姓名应清空，实际收到 %q", us.lastDisplayName)
	}
}
