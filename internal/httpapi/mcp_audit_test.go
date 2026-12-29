package httpapi

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
	appmcp "github.com/opensourceprj/datawarden/internal/mcp"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// mcpAuditFixture 装配一个「数据源存在、但零授权」的 MCP 依赖。
//
// 零授权会让 querySQL / queryMongo / queryRedis 在 ensureVisible 就早退——
// 这正是本次要补审计的分支：语句原文只在 querysvc 里落库，早退时一条都不写。
//
// Store 必须是 grantStorer（实现了 scopeLister）：datasourceForTool 在 Enforcer
// 拒绝时会去查 GrantScopes，用裸 memDatasources 会先撞「元数据服务未配置」，
// 早退点就不是我们要守的那个了。
func mcpAuditFixture() *MCPDeps {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "shop", Type: model.TypeMySQL, Database: "shop"},
	}}
	return &MCPDeps{
		Metadata: &MetadataHandler{
			Store:    &grantStorer{memDatasources: ds, scopes: []string{}},
			Enforcer: &recordingEnforcer{allowed: false},
		},
		Query: &QueryHandler{},
		Redis: &RedisHandler{},
	}
}

func mcpIdentity() appmcp.Identity {
	return appmcp.Identity{
		UserID: 7, Username: "alice", Role: model.RoleDeveloper,
		IP: "10.0.0.9", UA: "mcp-client/1",
	}
}

// TestMCPQuery_EarlyReturnAuditsStatement 守住「MCP 早退也必须留下语句」。
//
// 早退分支（ensureVisible / ensureLibraryVisible / NormalizeMongoInput）都发生在
// querysvc 之前，而语句原文只在 querysvc 里落库。不补的话「AI 试图执行但被拦下的
// 语句」在审计里只剩一条不含语句的 mcp.call——而那恰恰是最该留痕的一类。
// 网页侧同类预检拒绝写的是 query.denied + sql + stage=precheck。
//
// 变异：删掉任一早退分支的 d.auditTool(...) → 对应子用例红。
func TestMCPQuery_EarlyReturnAuditsStatement(t *testing.T) {
	cases := []struct {
		name     string
		action   string
		stmtKey  string
		stmtWant string
		call     func(d *MCPDeps, ctx context.Context, id appmcp.Identity) error
	}{
		{
			name: "SQL 数据源不可见", action: "query.denied", stmtKey: "sql", stmtWant: "SELECT * FROM orders",
			call: func(d *MCPDeps, ctx context.Context, id appmcp.Identity) error {
				_, err := d.querySQL(ctx, id, appmcp.SQLQuery{
					DatasourceID: 1, Database: "shop", SQL: "SELECT * FROM orders",
				})
				return err
			},
		},
		{
			name: "Mongo 数据源不可见", action: "mongo.denied", stmtKey: "args", stmtWant: `{"status":"active"}`,
			call: func(d *MCPDeps, ctx context.Context, id appmcp.Identity) error {
				_, err := d.queryMongo(ctx, id, appmcp.MongoQuery{
					DatasourceID: 1, Database: "shop", Collection: "users", Filter: `{"status":"active"}`,
				})
				return err
			},
		},
		{
			name: "Mongo 命令非法", action: "mongo.denied", stmtKey: "args", stmtWant: "db.users.insertOne({})",
			call: func(d *MCPDeps, ctx context.Context, id appmcp.Identity) error {
				// 数据源可见（换一套放行的依赖），但命令是写操作 → NormalizeMongoInput 拒绝。
				// 这条分支与「不可见」分开：只守 ensureVisible 那一处的话，
				// 删掉归一失败处的审计照样全绿。
				d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
				d.Metadata.Store = &grantStorer{
					memDatasources: &memDatasources{items: []model.Datasource{
						{ID: 1, Name: "shop", Type: model.TypeMongoDB, Database: "shop"},
					}},
					scopes: []string{"ds:1:shop:*"},
				}
				_, err := d.queryMongo(ctx, id, appmcp.MongoQuery{
					DatasourceID: 1, Database: "shop", Command: "db.users.insertOne({})",
				})
				return err
			},
		},
		{
			name: "Redis 数据源不可见", action: "redis.denied", stmtKey: "pattern", stmtWant: "user:*",
			call: func(d *MCPDeps, ctx context.Context, id appmcp.Identity) error {
				_, err := d.queryRedis(ctx, id, appmcp.RedisQuery{DatasourceID: 1, DB: 2, Pattern: "user:*"})
				return err
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := mcpAuditFixture()
			spy := withRedisAuditor(t)
			id := mcpIdentity()

			if err := c.call(d, context.Background(), id); err == nil {
				t.Fatal("早退分支应当返回错误")
			}

			e := spy.find(c.action)
			if e == nil {
				t.Fatalf("没有 %s 审计，events = %+v", c.action, spy.events)
			}
			// 关键：语句原文必须在。没有它，这条记录只知道「AI 被拒了」。
			if got := e.Detail[c.stmtKey]; got != c.stmtWant {
				t.Errorf("detail.%s = %#v, want %q", c.stmtKey, got, c.stmtWant)
			}
			if e.Detail["source"] != "mcp" {
				t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
			}
			if e.Detail["stage"] != "precheck" {
				t.Errorf("detail.stage = %v, want precheck", e.Detail["stage"])
			}
			// 身份必须带下来：MCP 侧没有 gin 上下文。
			if e.ActorID != 7 || e.ActorName != "alice" || e.IP != "10.0.0.9" {
				t.Errorf("actor = (%d,%q,%q), want (7,alice,10.0.0.9)", e.ActorID, e.ActorName, e.IP)
			}
			// 早退不能同时产生成功记录：两条并存会让「按结果维度筛选」
			// 把被拦下的尝试算进成功里。
			for _, ok := range []string{"query.execute", "mongo.execute", "redis.execute"} {
				if spy.find(ok) != nil {
					t.Errorf("早退不应产生 %s", ok)
				}
			}
		})
	}
}

// TestMCPQuery_ConnectFailureAuditsStatement 守住「建连失败也留下语句」。
//
// 与早退分开：早退那条在 ensureVisible 就返回了，建连失败这条要连过
// ensureVisible + ensureLibraryVisible 两道预检才到 handlerFor——
// 删掉 handlerFor 失败处的 d.auditTool(...) 只有本用例会红。
func TestMCPQuery_ConnectFailureAuditsStatement(t *testing.T) {
	d := mcpAuditFixture()
	d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
	d.Metadata.Store = &grantStorer{
		memDatasources: &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "shop", Type: model.TypeMySQL, Database: "shop"},
		}},
		scopes: []string{"ds:1:shop:*"},
	}
	// Service 必须非 nil：handlerFor 先判装配，nil 会早退成「query service not
	// configured」，那样就守不到工厂失败这条分支了。
	d.Query = &QueryHandler{
		Service: &querysvc.Service{},
		Factory: func(int64, string) (adapter.Adapter, *model.Datasource, error) {
			return nil, nil, errors.New("boom")
		},
	}
	spy := withRedisAuditor(t)

	if _, err := d.querySQL(context.Background(), mcpIdentity(), appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", SQL: "SELECT 1",
	}); err == nil {
		t.Fatal("建连失败应当返回错误")
	}
	e := spy.find("query.failed")
	if e == nil {
		t.Fatalf("建连失败没有 query.failed 审计，events = %+v", spy.events)
	}
	if e.Detail["sql"] != "SELECT 1" {
		t.Errorf("detail.sql = %v, want SELECT 1", e.Detail["sql"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
	// 预检已过 → 这条不是 precheck 拒绝，别让它混进早退那一类。
	if e.Detail["stage"] != nil {
		t.Errorf("建连失败不应带 stage=precheck，实际 %v", e.Detail["stage"])
	}
}

// TestMCPMetadata_Audits 守住元数据四件套也写审计。
//
// 「AI 看了哪个库的哪张表结构」是数据探查的完整链条；此前只有一条不含库名/表名的
// mcp.call，事后答不出它枚举了什么。网页侧同名动作有 datasource.databases /
// datasource.schemas 审计。
//
// 变异：删掉任一 listXxx 里的 d.auditTool(...) → 对应子用例红。
func TestMCPMetadata_Audits(t *testing.T) {
	t.Run("失败记 error", func(t *testing.T) {
		d := mcpAuditFixture() // Factory 为 nil → 「元数据服务未配置」
		spy := withRedisAuditor(t)
		id := mcpIdentity()
		ctx := context.Background()

		if _, err := d.listDatabases(ctx, id, 1); err == nil {
			t.Fatal("未配置元数据服务时应当报错")
		}
		if _, err := d.listSchemas(ctx, id, 1, "shop"); err == nil {
			t.Fatal("未配置元数据服务时应当报错")
		}
		if _, err := d.listTables(ctx, id, 1, "shop", ""); err == nil {
			t.Fatal("未配置元数据服务时应当报错")
		}
		if _, err := d.listColumns(ctx, id, 1, "shop", "", "orders"); err == nil {
			t.Fatal("未配置元数据服务时应当报错")
		}
		for _, action := range []string{
			"datasource.databases", "datasource.schemas", "datasource.tables", "datasource.columns",
		} {
			e := spy.find(action)
			if e == nil {
				t.Errorf("没有 %s 审计，events = %+v", action, spy.events)
				continue
			}
			if e.Detail["error"] == nil {
				t.Errorf("%s 失败时应记 error", action)
			}
			if e.Detail["source"] != "mcp" {
				t.Errorf("%s detail.source = %v, want mcp", action, e.Detail["source"])
			}
		}
	})

	t.Run("成功记条数与库表名", func(t *testing.T) {
		d := mcpAuditFixture()
		// Enforcer 必须放行：零授权会在 datasourceForTool 就被拦下，
		// 那样走不到成功分支（这条子用例专门守「成功也要记」）。
		d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
		// MySQL 没有 schema 这一层：schemasForTool 直接给空列表，不碰 adapter。
		// Factory 只需非 nil（装配检查），不会被调用。
		d.Metadata.Factory = func(int64, string) (adapter.Adapter, *model.Datasource, error) {
			t.Error("MySQL 的 listSchemas 不该建连")
			return nil, nil, nil
		}
		spy := withRedisAuditor(t)

		names, err := d.listSchemas(context.Background(), mcpIdentity(), 1, "shop")
		if err != nil {
			t.Fatalf("listSchemas: %v", err)
		}
		e := spy.find("datasource.schemas")
		if e == nil {
			t.Fatalf("没有 datasource.schemas 审计，events = %+v", spy.events)
		}
		if e.Detail["database"] != "shop" {
			t.Errorf("detail.database = %v, want shop", e.Detail["database"])
		}
		if got, ok := e.Detail["count"].(int); !ok || got != len(names) {
			t.Errorf("detail.count = %#v, want int %d", e.Detail["count"], len(names))
		}
		// 成功分支不能同时记 error：两条并存会让「按结果维度筛选」把成功算成失败。
		if e.Detail["error"] != nil {
			t.Errorf("成功分支不应记 error，实际 %v", e.Detail["error"])
		}
	})
}

// TestMCPMetadata_AuditsSuccess 守住元数据**成功**分支也写审计。
//
// 为什么单独一个函数：失败分支与成功分支是两处独立的 auditTool 调用，
// 只守失败那处的话，删掉成功那处照样全绿（实测变异 #1 / #5 / #7 全绿）。
// 而「AI 成功枚举了哪些库 / 表 / 列」比失败更该留痕——失败往往只是参数写错。
func TestMCPMetadata_AuditsSuccess(t *testing.T) {
	newDeps := func() *MCPDeps {
		d := mcpAuditFixture()
		// 放行：零授权会在 datasourceForTool 就被拦下，走不到成功分支。
		d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
		d.Metadata.Factory = func(int64, string) (adapter.Adapter, *model.Datasource, error) {
			return &okAdapter{databases: []string{"shop", "pay"}, tables: []string{"orders", "users"}}, nil, nil
		}
		return d
	}

	t.Run("databases 记条数", func(t *testing.T) {
		d := newDeps()
		spy := withRedisAuditor(t)
		res, err := d.listDatabases(context.Background(), mcpIdentity(), 1)
		if err != nil {
			t.Fatalf("listDatabases: %v", err)
		}
		e := spy.find("datasource.databases")
		if e == nil {
			t.Fatalf("没有 datasource.databases 审计，events = %+v", spy.events)
		}
		// 条数必须等于实际返回的库数：记成 0 就答不出「它看到了几个库」。
		if got, ok := e.Detail["count"].(int); !ok || got != len(res.Items) || got == 0 {
			t.Errorf("detail.count = %#v, want int %d（非 0）", e.Detail["count"], len(res.Items))
		}
		if e.Detail["error"] != nil {
			t.Errorf("成功分支不应记 error，实际 %v", e.Detail["error"])
		}
	})

	t.Run("tables 记库名与条数", func(t *testing.T) {
		d := newDeps()
		spy := withRedisAuditor(t)
		names, err := d.listTables(context.Background(), mcpIdentity(), 1, "shop", "")
		if err != nil {
			t.Fatalf("listTables: %v", err)
		}
		e := spy.find("datasource.tables")
		if e == nil {
			t.Fatalf("没有 datasource.tables 审计，events = %+v", spy.events)
		}
		if e.Detail["database"] != "shop" {
			t.Errorf("detail.database = %v, want shop", e.Detail["database"])
		}
		if got, ok := e.Detail["count"].(int); !ok || got != len(names) || got == 0 {
			t.Errorf("detail.count = %#v, want int %d（非 0）", e.Detail["count"], len(names))
		}
		if e.Detail["error"] != nil {
			t.Errorf("成功分支不应记 error，实际 %v", e.Detail["error"])
		}
	})

	t.Run("columns 记库表名", func(t *testing.T) {
		d := newDeps()
		spy := withRedisAuditor(t)
		// okAdapter 的 QueryWithArgs 返回空结果：列名为空是允许的，
		// 这条子用例守的是「审计里必须带库名 / 表名」，不是列数。
		if _, err := d.listColumns(context.Background(), mcpIdentity(), 1, "shop", "", "orders"); err != nil {
			t.Fatalf("listColumns: %v", err)
		}
		e := spy.find("datasource.columns")
		if e == nil {
			t.Fatalf("没有 datasource.columns 审计，events = %+v", spy.events)
		}
		// 表名是这条记录的关键：少了它只知道「看了某个库的某张表」。
		if e.Detail["table"] != "orders" {
			t.Errorf("detail.table = %v, want orders", e.Detail["table"])
		}
		if e.Detail["database"] != "shop" {
			t.Errorf("detail.database = %v, want shop", e.Detail["database"])
		}
		if e.Detail["error"] != nil {
			t.Errorf("成功分支不应记 error，实际 %v", e.Detail["error"])
		}
	})
}

// TestMCPQuery_LibraryDeniedAuditsStatement 守住**库级**预检拒绝也留语句。
//
// 与 ensureVisible 那条分开：两处是同一个 action（query.denied）下的两处独立
// auditTool 调用，只守前一处的话删掉后一处照样全绿（实测变异 #9 全绿）。
// 判据靠 reason 区分——两条都是 query.denied + sql + stage=precheck，
// 只有 reason 能说明是「数据源不可见」还是「这个库你没授权」。
func TestMCPQuery_LibraryDeniedAuditsStatement(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "shop", Type: model.TypeMySQL, Database: "shop"},
	}}
	d := &MCPDeps{
		Metadata: &MetadataHandler{
			// 有 other 库的授权 → datasourceForTool 放行（ensureVisible 过），
			// 但 shop 库级判定被拒（ensureLibraryVisible 拦下）。
			Store:    &grantStorer{memDatasources: ds, scopes: []string{"other:*"}},
			Enforcer: partialAuthz{allowObj: "ds:1:other:*"},
		},
		Query: &QueryHandler{},
	}
	spy := withRedisAuditor(t)

	if _, err := d.querySQL(context.Background(), mcpIdentity(), appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", SQL: "SELECT * FROM salary",
	}); err == nil {
		t.Fatal("库级无权限应当返回错误")
	}
	e := spy.find("query.denied")
	if e == nil {
		t.Fatalf("库级拒绝没有 query.denied 审计，events = %+v", spy.events)
	}
	if e.Detail["sql"] != "SELECT * FROM salary" {
		t.Errorf("detail.sql = %v, want SELECT * FROM salary", e.Detail["sql"])
	}
	if e.Detail["reason"] != "library not visible" {
		t.Errorf("detail.reason = %v, want library not visible", e.Detail["reason"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
}

// TestMCPQuery_AuditSurvivesRequestCancel 守住「客户端断连后审计仍要落」。
//
// MCP 的调用方是 AI 客户端：超时、断连、用户按停止都很常见。审计写入若复用
// 请求 ctx，一次断连就会让「它查过了、审计一条没落」——而且越是耗时长、越需要
// 留痕的那一次越容易丢。
//
// spy 拒绝已取消的 ctx（守 pgx 语义），所以去掉 context.WithoutCancel 本用例会红
// （实测：去掉后全绿，是补这条用例之前的真实状态）。
func TestMCPQuery_AuditSurvivesRequestCancel(t *testing.T) {
	d := mcpAuditFixture()
	spy := withRedisAuditor(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 客户端已断连

	if _, err := d.querySQL(ctx, mcpIdentity(), appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", SQL: "SELECT 1",
	}); err == nil {
		t.Fatal("应当报错")
	}
	e := spy.find("query.denied")
	if e == nil {
		t.Fatalf("ctx 已取消时审计丢失，events = %+v", spy.events)
	}
	if e.Detail["sql"] != "SELECT 1" {
		t.Errorf("detail.sql = %v, want SELECT 1", e.Detail["sql"])
	}
}

// TestMCPQuery_MongoConnectFailureAuditsStatement 守住 Mongo 建连失败也留语句。
//
// 与 SQL 的建连失败分开：mongo.failed 是另一处 auditTool（实测变异 #13 全绿）。
// 它记的 args 是**归一后**的口径（collection/op/args），与 querysvc 落库的一致，
// 早退那两条记的是原始入参——两者不能混。
func TestMCPQuery_MongoConnectFailureAuditsStatement(t *testing.T) {
	d := mcpAuditFixture()
	d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
	d.Metadata.Store = &grantStorer{
		memDatasources: &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "shop", Type: model.TypeMongoDB, Database: "shop"},
		}},
		scopes: []string{"ds:1:shop:*"},
	}
	d.Query = &QueryHandler{
		Service: &querysvc.Service{},
		Factory: func(int64, string) (adapter.Adapter, *model.Datasource, error) {
			return nil, nil, errors.New("boom")
		},
	}
	spy := withRedisAuditor(t)

	if _, err := d.queryMongo(context.Background(), mcpIdentity(), appmcp.MongoQuery{
		DatasourceID: 1, Database: "shop", Collection: "users", Filter: `{"status":"active"}`,
	}); err == nil {
		t.Fatal("建连失败应当返回错误")
	}
	e := spy.find("mongo.failed")
	if e == nil {
		t.Fatalf("Mongo 建连失败没有 mongo.failed 审计，events = %+v", spy.events)
	}
	if e.Detail["collection"] != "users" || e.Detail["op"] != "find" {
		t.Errorf("detail.collection/op = %v/%v, want users/find", e.Detail["collection"], e.Detail["op"])
	}
	// 过滤条件必须在：没有它只知道「查了 users 集合」。
	if args, _ := e.Detail["args"].(string); !strings.Contains(args, "active") {
		t.Errorf("detail.args = %v, want 含 active", e.Detail["args"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
}
