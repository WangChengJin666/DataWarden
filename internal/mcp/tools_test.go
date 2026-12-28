package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/opensourceprj/datawarden/internal/model"
)

func TestClampRows(t *testing.T) {
	// 默认上限
	d := New(Deps{}, 0)
	for _, c := range []struct{ in, want int }{
		{0, defaultMaxToolRows}, {-5, defaultMaxToolRows}, {1, 1},
		{200, 200}, {500, defaultMaxToolRows},
	} {
		if got := d.clampRows(c.in); got != c.want {
			t.Errorf("default clampRows(%d) = %d, want %d", c.in, got, c.want)
		}
	}
	// 配置覆盖必须生效，否则 MCP_MAX_ROWS 是个摆设
	custom := New(Deps{}, 50)
	if got := custom.clampRows(500); got != 50 {
		t.Errorf("configured clampRows(500) = %d, want 50", got)
	}
}

func TestIdentityOf_Missing(t *testing.T) {
	// 没有身份时返回零值，工具必须据此拒绝而不是当成「超管」
	if id := identityOf(context.Background()); id.UserID != 0 {
		t.Errorf("UserID = %d, want 0", id.UserID)
	}
	// nil context 也不能 panic
	if id := identityOf(nil); id.UserID != 0 {
		t.Errorf("nil ctx: UserID = %d, want 0", id.UserID)
	}
}

func TestIdentityOf_FromContext(t *testing.T) {
	ctx := WithIdentity(context.Background(), Identity{
		UserID: 42, Username: "alice", Role: model.RoleDeveloper,
	})
	if id := identityOf(ctx); id.UserID != 42 || id.Username != "alice" {
		t.Errorf("identity = %+v", id)
	}
}

// captured 记录工具把哪些参数搬给了下层。
type captured struct {
	ds       int64
	db       string
	sql      string
	rowLimit   int
	filter     string
	mongoCmd   string
	mongoColl  string
	key      string
	stmts    []string
	events   []CallEvent
}

// fakeDeps 构造一套最小依赖，断言「工具把参数原样搬给了下层」。
func fakeDeps(c *captured) Deps {
	return Deps{
		ListDatasources: func(_ context.Context, _ Identity) ([]model.DatasourceBrief, error) {
			return []model.DatasourceBrief{
				{ID: 7, Name: "订单库", Type: model.TypeMySQL, Database: "shop",
					Scopes: []model.ScopeView{{Database: "shop"}, {Database: "crm"}}},
			}, nil
		},
		ListDatabases: func(_ context.Context, _ Identity, ds int64) (DatabasesResult, error) {
			c.ds = ds
			return DatabasesResult{Items: []string{"shop", "crm"}}, nil
		},
		ListTables: func(_ context.Context, _ Identity, _ int64, db, _ string) ([]string, error) {
			c.db = db
			return []string{"orders"}, nil
		},
		ListColumns: func(_ context.Context, _ Identity, _ int64, _, _, _ string) ([]string, error) {
			return []string{"id", "amount"}, nil
		},
		QuerySQL: func(_ context.Context, _ Identity, in SQLQuery) (*QueryOutput, error) {
			c.sql = in.SQL
			c.rowLimit = in.RowLimit
			return &QueryOutput{Columns: []string{"id"}, Rows: [][]any{{1}}, RowCount: 1, ElapsedMs: 3}, nil
		},
		QueryMongo: func(_ context.Context, _ Identity, in MongoQuery) (*QueryOutput, error) {
			c.filter = in.Filter
			c.mongoCmd = in.Command
			c.mongoColl = in.Collection
			return &QueryOutput{RowCount: 0}, nil
		},
		QueryRedis: func(_ context.Context, _ Identity, in RedisQuery) (*QueryOutput, error) {
			c.key = in.Key
			return &QueryOutput{RowCount: 1}, nil
		},
		SubmitChange: func(_ context.Context, _ Identity, in CreateTicketInput) (*TicketResult, error) {
			c.stmts = in.Statements
			return &TicketResult{TicketID: 99, StatementCount: len(in.Statements)}, nil
		},
		Record: func(_ context.Context, _ Identity, ev CallEvent) {
			c.events = append(c.events, ev)
		},
	}
}

func TestTools_PassThrough(t *testing.T) {
	cap := &captured{}
	s := New(fakeDeps(cap), 0)
	ctx := WithIdentity(context.Background(), Identity{UserID: 1, Role: model.RoleDeveloper})

	if _, _, err := s.listDatabases(ctx, nil, listDatabasesIn{DatasourceID: 7}); err != nil {
		t.Fatalf("listDatabases: %v", err)
	}
	if cap.ds != 7 {
		t.Errorf("datasource id = %d, want 7", cap.ds)
	}

	if _, _, err := s.listTables(ctx, nil, listTablesIn{DatasourceID: 7, Database: "shop"}); err != nil {
		t.Fatalf("listTables: %v", err)
	}
	if cap.db != "shop" {
		t.Errorf("database = %q, want shop", cap.db)
	}

	if _, _, err := s.querySQL(ctx, nil, querySQLIn{
		DatasourceID: 7, Database: "shop", SQL: "SELECT 1", RowLimit: 999,
	}); err != nil {
		t.Fatalf("querySQL: %v", err)
	}
	if cap.sql != "SELECT 1" {
		t.Errorf("sql = %q", cap.sql)
	}
	// 超出上限必须被压回 200：否则模型一句 row_limit=100000 就把整表拉进对话
	if cap.rowLimit != defaultMaxToolRows {
		t.Errorf("row limit = %d, want %d", cap.rowLimit, defaultMaxToolRows)
	}

	if _, _, err := s.queryMongo(ctx, nil, queryMongoIn{
		DatasourceID: 7, Database: "shop", Collection: "users", Filter: `{"a":1}`,
	}); err != nil {
		t.Fatalf("queryMongo: %v", err)
	}
	if cap.filter != `{"a":1}` {
		t.Errorf("filter = %q", cap.filter)
	}
	// 原生命令参数必须原样透传给下层：MCP 侧曾经根本没有 command 入口，
	// 导致排序（.sort）这类只写在命令里的能力在 AI 侧彻底不可用。
	rows, _, err := s.queryMongo(ctx, nil, queryMongoIn{
		DatasourceID: 7, Database: "shop",
		Command: `db.users.find({}).sort({"_id":-1}).limit(10)`,
	})
	if err != nil {
		t.Fatalf("queryMongo with command: %v", err)
	}
	if rows != nil {
		t.Fatalf("queryMongo returned a call result for a successful query, want nil")
	}
	if cap.mongoCmd != `db.users.find({}).sort({"_id":-1}).limit(10)` {
		t.Errorf("command = %q", cap.mongoCmd)
	}
	// 结构化筛选与命令行同时出现时，两者都要原样交给下层（由下层决定 command 优先）；
	// 工具层不能替用户做取舍。
	if _, _, err := s.queryMongo(ctx, nil, queryMongoIn{
		DatasourceID: 7, Database: "shop", Collection: "users", Filter: `{"a":1}`,
		Command: "db.users.find({}).limit(1)",
	}); err != nil {
		t.Fatalf("queryMongo with both: %v", err)
	}
	if cap.mongoCmd != `db.users.find({}).limit(1)` {
		t.Errorf("command = %q, want the command form passed through", cap.mongoCmd)
	}
	// 注释承诺「两者都要原样交给下层」：结构化那两个字段也得照传，
	// 取舍（command 优先）是 NormalizeMongoInput 的事，不在工具层。
	if cap.mongoColl != "users" || cap.filter != `{"a":1}` {
		t.Errorf("collection/filter = %q/%q, want users/`{\"a\":1}`（两者都要原样交给下层）", cap.mongoColl, cap.filter)
	}

	if _, _, err := s.queryRedis(ctx, nil, queryRedisIn{DatasourceID: 7, DB: 3, Key: "k"}); err != nil {
		t.Fatalf("queryRedis: %v", err)
	}
	if cap.key != "k" {
		t.Errorf("key = %q", cap.key)
	}

	if _, _, err := s.submitChange(ctx, nil, submitChangeIn{
		DatasourceID: 7, Database: "shop", Description: "修数据",
		Statements: []string{"UPDATE t SET a=1"},
	}); err != nil {
		t.Fatalf("submitChange: %v", err)
	}
	if len(cap.stmts) != 1 {
		t.Errorf("statements = %v", cap.stmts)
	}

	// 每一次工具调用都必须留下一条 mcp.call 审计：
	// 漏掉的那个工具就是审计盲区，而这类泄漏只有「数一数」才能发现。
	wantTools := map[string]bool{
		"list_databases": false, "list_tables": false, "query_sql": false,
		"query_mongo": false, "query_redis": false, "submit_change_ticket": false,
	}
	for _, ev := range cap.events {
		if _, ok := wantTools[ev.Tool]; ok {
			wantTools[ev.Tool] = true
		}
		if !ev.OK {
			t.Errorf("tool %s recorded as failed: %s", ev.Tool, ev.ErrText)
		}
	}
	for tool, seen := range wantTools {
		if !seen {
			t.Errorf("tool %s did not record an mcp.call audit event", tool)
		}
	}
}

func TestSubmitChange_RejectsEmptyAndTooMany(t *testing.T) {
	s := New(fakeDeps(&captured{}), 0)
	ctx := WithIdentity(context.Background(), Identity{UserID: 1})

	if _, _, err := s.submitChange(ctx, nil, submitChangeIn{DatasourceID: 7}); err == nil {
		t.Error("empty statements should fail")
	}
	many := make([]string, 21)
	for i := range many {
		many[i] = "UPDATE t SET a=1"
	}
	if _, _, err := s.submitChange(ctx, nil, submitChangeIn{DatasourceID: 7, Statements: many}); err == nil ||
		!strings.Contains(err.Error(), "20") {
		t.Errorf("21 statements should fail with 20 limit, got %v", err)
	}
}

// userInputErr 模拟下层（querysvc / 建单）抛出的「参数问题」。
type userInputErr struct{ msg string }

func (e *userInputErr) Error() string         { return e.msg }
func (e *userInputErr) UserActionable() bool  { return true }

func TestToolFailure_Tiers(t *testing.T) {
	// 1) 本包判定的参数错误：原样给
	r := failureOf(toolErr("statements 不能为空"))
	if !strings.Contains(r.Content[0].(*sdkmcp.TextContent).Text, "statements 不能为空") {
		t.Errorf("toolError should pass through")
	}
	// 2) 下层的用户输入错误：原样给（模型据此改参数）
	r = failureOf(&userInputErr{"你对目标库没有查询授权"})
	if !strings.Contains(r.Content[0].(*sdkmcp.TextContent).Text, "没有查询授权") {
		t.Errorf("UserInputError should pass through")
	}
	// 3) 内部故障：脱敏 + 加前缀
	r = failureOf(errors.New("Error 1146 (42S02): Table 'shop.orders_x' doesn't exist"))
	txt := r.Content[0].(*sdkmcp.TextContent).Text
	if strings.Contains(txt, "shop") || strings.Contains(txt, "orders_x") {
		t.Errorf("internal error leaked table name: %q", txt)
	}
	if !strings.HasPrefix(txt, "查询失败：") {
		t.Errorf("internal error should be prefixed, got %q", txt)
	}
}

// TestSubmitChange_ParamErrorsAreAudited 守住「参数错误也要留痕」：
// 模型如果在一个循环里反复提交 21 条，审计里必须能看到这些失败的调用，
// 否则事后问「这个令牌在刷什么」时会一片空白。
func TestSubmitChange_ParamErrorsAreAudited(t *testing.T) {
	cap := &captured{}
	s := New(fakeDeps(cap), 0)
	ctx := WithIdentity(context.Background(), Identity{UserID: 1})

	if _, _, err := s.submitChange(ctx, nil, submitChangeIn{DatasourceID: 7}); err == nil {
		t.Fatal("空 statements 应当失败")
	}
	if len(cap.events) != 1 {
		t.Fatalf("事件数 = %d, want 1", len(cap.events))
	}
	if cap.events[0].OK || cap.events[0].Tool != "submit_change_ticket" {
		t.Errorf("事件 = %+v, want submit_change_ticket 失败", cap.events[0])
	}
	if cap.events[0].ErrText == "" {
		t.Error("失败事件必须带原因，否则审计里看不出为什么被拒")
	}
}
