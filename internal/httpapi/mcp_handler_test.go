package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/auth"
	appmcp "github.com/opensourceprj/datawarden/internal/mcp"
	"github.com/opensourceprj/datawarden/internal/model"
)

// buildRouterWithMCP 构造带 MCP 端点的路由。
//
// TokenAuth 用真实的 TokenAuthenticator + 替身 lookup，走真实 NewRouter：
// 只有这样才测得出「router.go 里漏注册 / mountMCP 提前 return」这类问题
// （阶段三踩过「测试自己 gin.New() 挂路由，漏注册也测不出」）。
func buildRouterWithMCP(t *testing.T, disabled bool) (*gin.Engine, *fakeTokenLookup) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	lookup := &fakeTokenLookup{}
	users := &memUsers{passwords: map[string]string{"alice": "correct"}}
	return NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: users, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Token:       &TokenHandler{Store: newMemTokens(), Users: users},
		TokenAuth:   &auth.TokenAuthenticator{Lookup: lookup},
		MCP:         &MCPHandler{Server: appmcp.New(appmcp.Deps{}, 0)},
		MCPDisabled: disabled,
	}), lookup
}

// fakeTokenLookup 模拟一条可用令牌。
type fakeTokenLookup struct {
	valid bool
	user  int64
	err   error
	// calls 记 FindActiveByHash 被调了几次：用来验证「限流排在鉴权之前」。
	calls int
}

func (f *fakeTokenLookup) FindActiveByHash(_ context.Context, _ string) (int64, int64, string, string, error) {
	f.calls++
	if f.err != nil {
		return 0, 0, "", "", f.err
	}
	if !f.valid {
		return 0, 0, "", "", nil
	}
	return 1, f.user, "alice", string(model.RoleDeveloper), nil
}

func (f *fakeTokenLookup) TouchLastUsed(_ context.Context, _ int64, _ time.Duration) error {
	return nil
}

const testToken = "dw_abcdefgh_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func mcpRequest(t *testing.T, r *gin.Engine, body string, withToken bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	// SDK 要求同时接受 json 与 SSE
	req.Header.Set("Accept", "application/json, text/event-stream")
	if withToken {
		req.Header.Set("Authorization", "Bearer "+testToken)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestMCP_RequiresToken(t *testing.T) {
	r, _ := buildRouterWithMCP(t, false)
	w := mcpRequest(t, r, `{}`, false)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestMCP_RejectsBadToken(t *testing.T) {
	r, lk := buildRouterWithMCP(t, false)
	lk.valid = false
	w := mcpRequest(t, r, `{}`, true)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestMCP_ServiceUnavailableWhenLookupFails(t *testing.T) {
	r, lk := buildRouterWithMCP(t, false)
	// 存储故障不能伪装成「令牌无效」，否则用户会反复去检查自己的配置
	lk.valid = false
	lk.err = context.DeadlineExceeded
	w := mcpRequest(t, r, `{}`, true)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
}

func TestMCP_DisabledReturns404(t *testing.T) {
	r, _ := buildRouterWithMCP(t, true)
	w := mcpRequest(t, r, `{}`, true)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

// TestMCP_ToolsList 是最关键的端到端用例：真的建立一次 MCP 会话，
// 真的列一次工具，断言 8 个工具名都在。
func TestMCP_ToolsList(t *testing.T) {
	r, lk := buildRouterWithMCP(t, false)
	lk.valid = true
	lk.user = 1

	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	if w := mcpRequest(t, r, init, true); w.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, body=%s", w.Code, w.Body.String())
	}

	w := mcpRequest(t, r, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, true)
	if w.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d, body=%s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	for _, name := range []string{
		"list_datasources", "list_databases", "list_schemas", "list_tables", "describe_table",
		"query_sql", "query_mongo", "query_redis", "submit_change_ticket",
		// 授权申请四件套（提交 / 列表 / 撤销）：漏注册一个，模型就只能在
		// 「没有授权」时让用户回网页——而这条用例正是唯一会红的地方。
		"list_applyable_datasources", "request_grant", "list_grant_requests", "cancel_grant_request",
	} {
		if !strings.Contains(out, name) {
			t.Errorf("tools/list missing %q", name)
		}
	}
}

// TestMCP_ToolsCall 走一次完整的 tools/call，断言：
//   - 工具真的被执行（下游函数被调用）；
//   - 身份从 context 传到工具（不是空的）；
//   - 返回体里有结构化结果与一行文本摘要。
//
// 用替身 Deps 而不是真库：这一层要验的是「协议桥接是否正确」，
// 不是 SQL 执行——后者在 querysvc 的测试里。
func TestMCP_ToolsCall(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	users := &memUsers{passwords: map[string]string{"alice": "correct"}}
	lookup := &fakeTokenLookup{valid: true, user: 42}

	gotUID := int64(0)
	server := appmcp.New(appmcp.Deps{
		ListDatabases: func(_ context.Context, id appmcp.Identity, ds int64) (appmcp.DatabasesResult, error) {
			gotUID = id.UserID
			return appmcp.DatabasesResult{Items: []string{"shop"}}, nil
		},
	}, 0)

	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: users, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
		Token:       &TokenHandler{Store: newMemTokens(), Users: users},
		TokenAuth:   &auth.TokenAuthenticator{Lookup: lookup},
		MCP:         &MCPHandler{Server: server},
	})

	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	if w := mcpRequest(t, r, init, true); w.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, body=%s", w.Code, w.Body.String())
	}
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_databases","arguments":{"datasource_id":7}}}`
	w := mcpRequest(t, r, call, true)
	if w.Code != http.StatusOK {
		t.Fatalf("tools/call status = %d, body=%s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	// **必须断言具体的数据值**，不能只断言「结果里出现了 shop」：
	// "shop" 也出现在 inputSchema / 描述里，那种断言在「结果根本没进 content」时照样通过
	// （曾经就是这样漏掉了「模型只能看到一行摘要」这个 Critical）。
	if !strings.Contains(out, `\"shop\"`) {
		t.Errorf("tools/call result does not carry the data payload in content: %s", out)
	}
	// 身份必须是从令牌鉴权结果里带进来的那个 userID，而不是工具参数里编的
	if gotUID != 42 {
		t.Errorf("tool saw userID = %d, want 42 (identity must come from the token)", gotUID)
	}
}

// TestMCPDeps_AllToolsShareOneExistenceMessage 守住「同一批工具只有一种说法」：
//
// 三个 metadata 工具 + 三个查询工具 + 提工单，遇到「数据源不存在」与
// 「存在但没授权」必须给出**完全相同**的文案。否则模型能据此区分两者，
// 而 datasource_id 是它可以自动遍历的整数。
func TestMCPDeps_AllToolsShareOneExistenceMessage(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "shop", Type: model.TypeMySQL, Database: "shop"},
	}}
	// 存在但零授权
	h := &MetadataHandler{
		Store:    &grantStorer{memDatasources: ds, scopes: []string{}},
		Enforcer: &recordingEnforcer{allowed: false},
	}
	d := &MCPDeps{Metadata: h, Query: &QueryHandler{}, Redis: &RedisHandler{}, Change: &ChangeTicketHandler{}}
	ctx := context.Background()
	id := appmcp.Identity{UserID: 7, Role: model.RoleDeveloper}

	// 对「存在但零授权」与「根本不存在」各调一遍，收集文案
	for _, tool := range []string{"sql", "mongo", "redis", "submit"} {
		var errExist, errMissing error
		for i, dsID := range []int64{1, 999} {
			switch tool {
			case "sql":
				_, e := d.querySQL(ctx, id, appmcp.SQLQuery{DatasourceID: dsID, Database: "shop", SQL: "SELECT 1"})
				if i == 0 { errExist = e } else { errMissing = e }
			case "mongo":
				_, e := d.queryMongo(ctx, id, appmcp.MongoQuery{DatasourceID: dsID, Database: "shop", Collection: "c"})
				if i == 0 { errExist = e } else { errMissing = e }
			case "redis":
				_, e := d.queryRedis(ctx, id, appmcp.RedisQuery{DatasourceID: dsID, Key: "k"})
				if i == 0 { errExist = e } else { errMissing = e }
			case "submit":
				_, e := d.submitChange(ctx, id, appmcp.CreateTicketInput{DatasourceID: dsID, Database: "shop"})
				if i == 0 { errExist = e } else { errMissing = e }
			}
		}
		if errExist == nil || errMissing == nil {
			t.Fatalf("%s: 两种情况的错误都应非空（存在=%v 不存在=%v）", tool, errExist, errMissing)
		}
		// 必须断言**具体文案**，不能只断言两条错误彼此相等。
		//
		// 只比较「相等」是假绿：如果某个入口漏掉了 ensureVisible，它会退到
		// 「query service not configured」这类装配错误——而另一个入口（不存在的数据源）
		// 也走同一条路径得到同一句，两边相等，测试照样通过。
		const want = "数据源不存在或无权限"
		for label, e := range map[string]error{"存在但无权": errExist, "不存在": errMissing} {
			if e.Error() != want {
				t.Errorf("%s/%s: 文案 = %q, want %q（漏了 ensureVisible 或文案被改）",
					tool, label, e.Error(), want)
			}
		}
	}
}

// TestMCP_RateLimitedBeforeTokenAuth 守住 /mcp 的限流**排在令牌鉴权之前**。
//
// 这个端点公开无鉴权，而鉴权每个请求都要查一次元数据库（令牌有效时还会
// UPDATE last_used_at）：格式合法的假令牌（dw_ 前缀 + 43 位 base64url）就能
// 零成本地把任意 QPS 打到库上。限流若挂在鉴权之后，被限掉的请求仍然先付了
// 一次查库，限流就白挂了。
//
// 变异哨兵：
//   - 把 mountMCP 里的 `mcpRateLimit()` 删掉 → 状态码不是 429；
//   - 把它挪到 TokenAuthMiddleware 之后 → 被拒的请求仍然会查库（calls 变化）。
func TestMCP_RateLimitedBeforeTokenAuth(t *testing.T) {
	r, lk := buildRouterWithMCP(t, false)

	for i := 0; i < mcpPerIPLimit; i++ {
		if w := mcpRequest(t, r, `{}`, true); w.Code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次不该被限流（配额 %d）：%s", i+1, mcpPerIPLimit, w.Body.String())
		}
	}
	before := lk.calls
	w := mcpRequest(t, r, `{}`, true)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超出配额必须 429，实际 %d", w.Code)
	}
	if lk.calls != before {
		t.Fatalf("限流必须排在令牌鉴权之前：被拒的请求不该再查库（before=%d after=%d）",
			before, lk.calls)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("429 必须带 Retry-After")
	}
}

// TestMCP_RateLimiterIsIndependentOfLogin 守住 MCP 用的**不是**登录那几只限流器。
//
// 与登录共用的话，一次撞库就会把 AI 代理的正常调用一起饿死——
// 而这两条入口的调用量根本不在一个量级上。
//
// **断言必须是「MCP 的额度比登录宽」而不是「打满登录之后 MCP 仍放行」**：
// 后者是空转。路由注册时每调一次工厂就新建一只限流器，登录那只是它自己的实例，
// 打满它根本碰不到 MCP 这只；而且密码登录的桶键是「IP + 用户名」，
// MCP 的桶键是纯 IP，就算真共用了同一只也分在两个桶里。
// 真正能区分「挂的是哪一只」的只有配额本身：登录 perIP 是 10，MCP 是 120。
//
// 变异哨兵：把 mcpRateLimit 改成复用 newPasswordLoginLimiter()
// （或 dingtalkConfigRateLimit 那一类 perIP=10 的），第 11 个 MCP 请求会 429，这条会红。
func TestMCP_RateLimiterIsIndependentOfLogin(t *testing.T) {
	r, _ := buildRouterWithMCP(t, false)
	for i := 0; i < dingtalkPasswordPerIPLimit+1; i++ {
		if w := mcpRequest(t, r, `{}`, true); w.Code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 个 MCP 请求被限流：MCP 的限流器必须独立于登录（登录 perIP 只有 %d）：%s",
				i+1, dingtalkPasswordPerIPLimit, w.Body.String())
		}
	}
}

// 回归测试：MCP 的 query_mongo 必须把 command 透传给 querysvc.NormalizeMongoInput。
//
// 曾经这里硬传空串（只认 Collection/Filter 结构化输入），导致 AI 侧无法写
// .sort({"_id":-1}).limit(10) 这类原生命令，「按 id 倒序取最新 10 条」的诉求
// 完全不可达。
//
// 判据：给一条无法识别的命令。
//   - command 生效 → 先被 NormalizeMongoInput 拒绝，报「无法识别的 MongoDB 命令格式」；
//   - command 被忽略 → 退化成结构化 collection + filter，一路走到 adapter，
//     报的是英文的「adapter is not a mongo adapter」。
// 断言具体中文文案，确保真的走了 command 解析那条路径。
// 回归测试：MCP 传进来的是合法 .sort/.limit 命令时，command 原文必须经
// NormalizeMongoInput → ExecuteMongo 进到审计 args 里（不是只看错误文案就够）。
//
// 判据用的是 mongo.failed 审计事件的 args 字段：stub 工厂返回的是非 mongo
// 适配器，QueryMongo 在类型断言处失败，但 r.Args 已经原样带到了审计里——
// 「args 含 .sort({"_id":-1}).limit(10)」这件事，只有 command 确实被透传
// 到执行层才会成立（只传了非空字符串是不行的）。
func TestMCP_QueryMongo_CommandReachesExecution(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "mongo-ds", Type: model.TypeMongoDB, Database: "a"},
	}}
	aud := &recordingAuditor{}
	d := &MCPDeps{
		Metadata: &MetadataHandler{Store: ds, Enforcer: allowAllEnforcer{}},
		Query: &QueryHandler{
			Service: newTestQueryService(aud),
			Factory: legacyFactory(stubReturningAdapter().factory),
		},
	}
	ctx := context.Background()
	id := appmcp.Identity{UserID: 42, Role: model.RoleDeveloper}

	cmd := `db.users.find({"age":{"$gt":18}}).sort({"_id":-1}).limit(10)`
	_, err := d.queryMongo(ctx, id, appmcp.MongoQuery{
		DatasourceID: 1,
		Database:     "a",
		Command:      cmd,
	})
	if err == nil {
		t.Fatal("非 mongo 适配器替身应当报错")
	}
	// 找 mongo.failed 那条审计（args 是 NormalizeMongoInput 的产物）。
	var gotArgs string
	for _, e := range aud.events {
		if e.Action == "mongo.failed" {
			if v, ok := e.Detail["args"].(string); ok {
				gotArgs = v
			}
		}
	}
	if gotArgs == "" {
		t.Fatalf("没有 mongo.failed 审计事件（events=%d），command 没走到执行层", len(aud.events))
	}
	if !strings.Contains(gotArgs, `sort({"_id":-1}).limit(10)`) {
		t.Fatalf("执行的 args = %q，不含 .sort(...).limit(10)：command 未被原样透传", gotArgs)
	}
}

// 回归测试：adapter 的解析错误（如 explain 这类语义类链式方法不支持）必须由 mcpQueryError
// 桥接成可行动的 toolInputError —— failureOf 才会原样回给模型，
// 而不是落进「查询失败：…」的脱敏截断分支，让模型无从下手。
//
// 直接测 mcpQueryError 而不是走 QueryMongo 全链路：parseMongoCallArgs 在
// QueryMongo 的 adapters 类型断言之后才跑，替身适配器到不了那一步。
func TestMCPQueryError_AdapterUserInputErrorIsActionable(t *testing.T) {
	// 模拟 adapter 包了一层 UserInputError、再被 querysvc 用 %w 包装后的形态
	//（ExecuteMongo 里是 fmt.Errorf("execute mongo query: %w", err)）。
	wrapped := fmt.Errorf("execute mongo query: %w",
		&adapter.UserInputError{Err: errors.New("不支持链式方法 \"explain\"：它会改变查询结果语义，平台未支持")})

	got := mcpQueryError(wrapped)
	var uie appmcp.UserInputError
	if !errors.As(got, &uie) || !uie.UserActionable() {
		t.Fatalf("mcpQueryError => %T %q，want 可行动的 UserInputError", got, got.Error())
	}
	if !strings.Contains(got.Error(), "不支持链式方法") {
		t.Fatalf("转发后的消息丢了原文：%q", got.Error())
	}
	// 方向断言：若桥接掉了，err 会被原样返回、原包装的 UserInputError 还在
	//（errors.As 依然为 true）——所以要钉住「返回的是 *toolInputError」。
	if _, ok := got.(*toolInputError); !ok {
		t.Fatalf("mcpQueryError => %T，want *toolInputError（桥接没生效）", got)
	}
}

func TestMCP_QueryMongo_PassesCommand(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "mongo-ds", Type: model.TypeMongoDB, Database: "a"},
	}}
	d := &MCPDeps{
		Metadata: &MetadataHandler{Store: ds, Enforcer: allowAllEnforcer{}},
		Query: &QueryHandler{
			Service: newTestQueryService(&recordingAuditor{}),
			// 能构造成功的适配器替身：只有 command 被忽略、走正常路径时才会用到它，
			// 此时 QueryMongo 会因类型断言失败报英文错误，便于区分。
			Factory: legacyFactory(stubReturningAdapter().factory),
		},
	}
	ctx := context.Background()
	id := appmcp.Identity{UserID: 42, Role: model.RoleDeveloper}

	_, err := d.queryMongo(ctx, id, appmcp.MongoQuery{
		DatasourceID: 1,
		Database:     "a",
		Collection:   "a",
		Filter:       `{"x":1}`,
		// 命令是无法识别的格式：只有 command 被送到 NormalizeMongoInput 才会报这条错；
		// 若 command 被忽略，会退化成结构化 filter={"x":1} 并一路走到 adapter（英文错误）。
		Command: `not a mongo command`,
	})
	if err == nil {
		t.Fatal("无法识别的 MongoDB 命令应报参数错误")
	}
	if !strings.Contains(err.Error(), "无法识别的 MongoDB 命令格式") {
		t.Fatalf("err = %q，want 含「无法识别的 MongoDB 命令格式」（command 被忽略了吗？）", err.Error())
	}
}

// stubReturningAdapter 是返回一个非 mongo 适配器替身的工厂：
// 走到 QueryMongo 的类型断言时必报「adapter is not a mongo adapter」。
func stubReturningAdapter() *stubReturningAdapterT { return &stubReturningAdapterT{} }

type stubReturningAdapterT struct{}

func (*stubReturningAdapterT) factory(int64) (adapter.Adapter, error) {
	return nonMongoAdapter{}, nil
}
