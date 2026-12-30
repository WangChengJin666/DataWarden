package httpapi

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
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

// withMCPAuditor 把 spy 装进**显式注入的 MCPDeps.Audit**，并把包级 auditDeps 清空。
//
// 为什么必须是这一条、而不是 withRedisAuditor（装包级）：
// `auditTool` 早先经 auditActorEventCtx 读**包级** auditDeps，而包级是 NewRouter
// 时才赋值的、MCPDeps 在 main 里更早构造、测试里也常绕开 NewRouter 直接拼。
// 「只装 MCPDeps.Audit、不走 NewRouter」的装配下，MCP 侧审计会静默全丢——
// 而 writeTicketAudit / writeGrantCancelAudit 用的是 d.Audit，两条路径行为不一致。
//
// 这里显式把包级清空：auditTool 若改回读包级，本文件所有用例立刻变红。
// （实测：修之前这批用例全部用 withRedisAuditor 装包级，那条回归完全测不出来。）
func withMCPAuditor(t *testing.T, d *MCPDeps) *redisAuditSpy {
	t.Helper()
	spy := &redisAuditSpy{}
	d.Audit = spy
	prev := auditDeps
	SetAuditor(nil)
	t.Cleanup(func() {
		SetAuditor(prev)
		// 重复写守卫：spy.find 只返回第一条，同一个 action 被写两次时所有断言
		// 照样绿——而重复写会让「按动作统计」把一次尝试算成两次。
		//
		// 按**动作族**计数而不是按 action：query.denied 早退漏掉 return 会继续
		// 往下再写一条 query.failed，那是**两个 action**，按 action 计数全绿
		// （上一版就是这样写的，实测挡不住）。一次调用只该留一条，所以三个查询族
		// 各设上限 1。
		//
		// datasource.* 刻意不设上限：元数据四件套在同一个 spy 里合法地会有多条
		// （TestMCPMetadata_Audits 一次调四个工具）。
		families := map[string]int{}
		for _, e := range spy.events {
			if i := strings.IndexByte(e.Action, '.'); i > 0 {
				families[e.Action[:i]]++
			}
		}
		for fam, n := range families {
			if fam == "datasource" {
				continue
			}
			if n > 1 {
				t.Errorf("%s.* 写了 %d 条审计，want 1（一次调用只该留一条；"+
					"跨 action 的重复写会让按动作统计翻倍）", fam, n)
			}
		}
	})
	return spy
}

func mcpIdentity() appmcp.Identity {
	return appmcp.Identity{
		UserID: 7, Username: "alice", Role: model.RoleDeveloper,
		IP: "10.0.0.9", UA: "mcp-client/1",
	}
}

// assertMCPActor 断言审计带全了 MCP 侧的身份五件套。
//
// 单独抽出来是因为**每一处**都可能漏：MCP 侧没有 gin 上下文，身份全靠 Identity
// 带下来。早期版本只断言了 ActorID / ActorName / IP——UA 与 Role 没有任何用例守，
// 变异「auditTool 漏传 UA」不会让任何用例红（实测）。
func assertMCPActor(t *testing.T, e *querysvc.AuditEvent) {
	t.Helper()
	if e.ActorID != 7 || e.ActorName != "alice" {
		t.Errorf("actor = (%d,%q), want (7,alice)", e.ActorID, e.ActorName)
	}
	if e.ActorRole != string(model.RoleDeveloper) {
		t.Errorf("actor_role = %q, want developer", e.ActorRole)
	}
	if e.IP != "10.0.0.9" || e.UserAgent != "mcp-client/1" {
		t.Errorf("ip/ua = (%q,%q), want (10.0.0.9,mcp-client/1)", e.IP, e.UserAgent)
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
			spy := withMCPAuditor(t, d)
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
			assertMCPActor(t, e)
			// 早退不能同时产生成功记录：两条并存会让「按结果维度筛选」
			// 把被拦下的尝试算进成功里。
			for _, ok := range []string{
				"query.execute", "mongo.execute", "redis.execute",
				// 早退漏掉 return 会继续往下写出 *.failed：与 denied 是**两个 action**，
				// 重复写守卫看不见它们，必须在这里显式排除。
				"query.failed", "mongo.failed", "redis.failed",
			} {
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
	spy := withMCPAuditor(t, d)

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
	// reason 必须与「装配缺失」分得开：两者对 DBA 的处置完全不同（查网络/账号 vs 改部署），
	// 而给模型的是同一句「无法连接该数据源」（刻意合并，防探测）。
	if e.Detail["reason"] != "connect failed" {
		t.Errorf("detail.reason = %v, want connect failed", e.Detail["reason"])
	}
	assertMCPActor(t, e)
}

// TestMCPQuery_RedisNotConfiguredAudits 守住「Redis 装配缺失也留痕」。
//
// `d.Redis == nil` 是部署缺陷：AI 试图查但服务没配好。补之前这条路径
// 直接 return，审计里什么都没有——而它恰恰最需要事后能查到。
//
// 变异：删掉 mcp_handler.go 里 d.Redis == nil 分支的 d.auditTool(...) → 红。
func TestMCPQuery_RedisNotConfiguredAudits(t *testing.T) {
	d := mcpAuditFixture()
	// 放行 ensureVisible，让它走到 d.Redis == nil 那一行。
	d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
	d.Redis = nil
	spy := withMCPAuditor(t, d)

	if _, err := d.queryRedis(context.Background(), mcpIdentity(), appmcp.RedisQuery{
		DatasourceID: 1, DB: 2, Key: "user:1:name",
	}); err == nil {
		t.Fatal("Redis 未装配应当返回错误")
	}
	e := spy.find("redis.failed")
	if e == nil {
		t.Fatalf("Redis 装配缺失没有 redis.failed 审计，events = %+v", spy.events)
	}
	if e.Detail["reason"] != "not configured" {
		t.Errorf("detail.reason = %v, want not configured", e.Detail["reason"])
	}
	if e.Detail["key"] != "user:1:name" {
		t.Errorf("detail.key = %v, want user:1:name", e.Detail["key"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
}

// TestMCPQuery_AuditFailureDoesNotFailTool 守住「审计写失败不得让工具报错」。
//
// 审计是跨切面调用：业务判定已经做完，此时让工具返回错误会让模型以为没成功
// 而重试。auditActorEventWith 吞掉 Record 的错误只留日志——这条用例钉住它。
//
// 变异：把 auditActorEventWith 里的 `if err := rec.Record(...); err != nil { log }`
// 改成把 err 返回 / panic → 红。
func TestMCPQuery_AuditFailureDoesNotFailTool(t *testing.T) {
	d := mcpAuditFixture()
	d.Audit = &failingAuditRecorder{}

	_, err := d.querySQL(context.Background(), mcpIdentity(), appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", SQL: "SELECT 1",
	})
	if err == nil {
		t.Fatal("零授权仍应返回业务错误")
	}
	// 业务错误是「数据源不存在或无权限」，不能被审计的错误顶替。
	if strings.Contains(err.Error(), "audit table is down") {
		t.Errorf("审计写失败冒泡成了工具错误：%v", err)
	}
	if err.Error() != "数据源不存在或无权限" {
		t.Errorf("err = %v, want 原本的业务错误", err)
	}
}

// TestAuditTool_DoesNotMutateCallerMap 守住「auditTool 不污染调用方传入的 map」。
//
// auditTool 要往 detail 里加 source。直接写 `detail["source"] = "mcp"` 会把
// 调用方的 map 污染成带 source 的形态——调用点若复用同一个 map（或之后还要读它）
// 就会拿到意外的值。实现是拷贝一份再写。
//
// 变异：把 merged 拷贝去掉、改成直接写 detail["source"] → 红。
func TestAuditTool_DoesNotMutateCallerMap(t *testing.T) {
	d := mcpAuditFixture()
	spy := withMCPAuditor(t, d)

	detail := map[string]any{"sql": "SELECT 1"}
	d.auditTool(context.Background(), mcpIdentity(), "query.denied", 1, detail)

	if _, polluted := detail["source"]; polluted {
		t.Errorf("auditTool 污染了调用方传入的 map：%v", detail)
	}
	if len(detail) != 1 || detail["sql"] != "SELECT 1" {
		t.Errorf("调用方的 map 被改动：%v", detail)
	}
	e := spy.find("query.denied")
	if e == nil {
		t.Fatalf("auditTool 没有写出事件，events = %+v", spy.events)
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("落库的 detail.source = %v, want mcp", e.Detail["source"])
	}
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
	spy := withMCPAuditor(t, d)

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
	// reason 必须与网页侧 precheckSQL 的取值对齐（这里是 "no grant"）：
	// 早先写死成 "library not visible"，把「真无权限」与「参数没填 schema」
	// 压成同一句——事后分不清两者，而处置完全不同。
	if e.Detail["reason"] != "no grant" {
		t.Errorf("detail.reason = %v, want no grant", e.Detail["reason"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
	assertMCPActor(t, e)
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
	spy := withMCPAuditor(t, d)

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
	// 与 SQL 侧同口径：建连失败与装配缺失必须能分开查。
	if e.Detail["reason"] != "connect failed" {
		t.Errorf("detail.reason = %v, want connect failed", e.Detail["reason"])
	}
}

// TestMCPQuery_AuditSurvivesRequestCancel 守住「客户端断连后审计仍要落」。
//
// MCP 的调用方是 AI 客户端：超时、断连、用户按停止都很常见。审计写入若复用
// 请求 ctx，一次断连就会让「它查过了、审计一条没落」——而且越是耗时长、越需要
// 留痕的那一次越容易丢。
//
// spy 拒绝已取消的 ctx（守 pgx 语义），所以去掉 context.WithoutCancel 本用例会红。
func TestMCPQuery_AuditSurvivesRequestCancel(t *testing.T) {
	d := mcpAuditFixture()
	spy := withMCPAuditor(t, d)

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

// TestMCPMetadata_Audits 守住元数据四件套的**失败**分支也写审计。
//
// 「AI 看了哪个库的哪张表结构」是数据探查的完整链条；此前只有一条不含库名/表名的
// mcp.call，事后答不出它枚举了什么。
//
// 变异：删掉任一 listXxx 失败分支的 d.auditTool(...) → 对应断言红。
func TestMCPMetadata_Audits(t *testing.T) {
	d := mcpAuditFixture() // Factory 为 nil → 「元数据服务未配置」
	spy := withMCPAuditor(t, d)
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
		// 断言**文案**而不只是「error 键存在」：四个工具失败原因都是
		// 「元数据服务未配置」，写错 / 写空串时只看键存在会照样绿。
		if msg, _ := e.Detail["error"].(string); !strings.Contains(msg, "元数据服务未配置") {
			t.Errorf("%s detail.error = %v, want 含「元数据服务未配置」", action, e.Detail["error"])
		}
		if e.Detail["source"] != "mcp" {
			t.Errorf("%s detail.source = %v, want mcp", action, e.Detail["source"])
		}
		// 结果维度：四个工具在这里都是「元数据服务未配置」（装配缺失）→ failed。
		// 不写这个键的话，这些失败记录在审计页「结果」维度会被归成「成功」。
		if e.Detail["result"] != "failed" {
			t.Errorf("%s detail.result = %v, want failed", action, e.Detail["result"])
		}
		assertMCPActor(t, e)
	}
}

// TestMCPMetadata_AuditsSuccess 守住元数据**成功**分支也写审计。
//
// 为什么单独一个函数：失败分支与成功分支是两处独立的 auditTool 调用，
// 只守失败那处的话，删掉成功那处照样全绿（实测变异 #1 / #5 / #7 全绿）。
// 而「AI 成功枚举了哪些库 / 表 / 列」比失败更该留痕——失败往往只是参数写错。
func TestMCPMetadata_AuditsSuccess(t *testing.T) {
	newDeps := func(ad adapter.Adapter) *MCPDeps {
		d := mcpAuditFixture()
		// 放行：零授权会在 datasourceForTool 就被拦下，走不到成功分支。
		d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
		d.Metadata.Factory = func(int64, string) (adapter.Adapter, *model.Datasource, error) {
			return ad, &model.Datasource{ID: 1, Type: model.TypeMySQL}, nil
		}
		return d
	}

	t.Run("databases 记非空条数", func(t *testing.T) {
		d := newDeps(&okAdapter{databases: []string{"shop", "pay"}})
		spy := withMCPAuditor(t, d)
		res, err := d.listDatabases(context.Background(), mcpIdentity(), 1)
		if err != nil {
			t.Fatalf("listDatabases: %v", err)
		}
		e := spy.find("datasource.databases")
		if e == nil {
			t.Fatalf("没有 datasource.databases 审计，events = %+v", spy.events)
		}
		// 条数必须等于实际返回的库数，且**下界非 0**：只判「等于 len」的话
		// 把实现改成硬编码 0 也能过（那时 len 恰好也是 0 就更测不出来了）。
		if got, ok := e.Detail["count"].(int); !ok || got != len(res.Items) || got == 0 {
			t.Errorf("detail.count = %#v, want int %d（非 0）", e.Detail["count"], len(res.Items))
		}
		if e.Detail["error"] != nil {
			t.Errorf("成功分支不应记 error，实际 %v", e.Detail["error"])
		}
	})

	t.Run("tables 记库名与非空条数", func(t *testing.T) {
		d := newDeps(&okAdapter{tables: []string{"orders", "users"}})
		spy := withMCPAuditor(t, d)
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

	t.Run("columns 记库表名与非空列数", func(t *testing.T) {
		// argRows 必须注入：okAdapter 的 QueryWithArgs 默认返回空行，
		// 列数恒为 0 时 count 断言会退化成「必须是 int 0」，失去区分力。
		d := newDeps(&okAdapter{argRows: [][]any{{"id"}, {"name"}}})
		spy := withMCPAuditor(t, d)
		cols, err := d.listColumns(context.Background(), mcpIdentity(), 1, "shop", "", "orders")
		if err != nil {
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
		if got, ok := e.Detail["count"].(int); !ok || got != len(cols) || got == 0 {
			t.Errorf("detail.count = %#v, want int %d（非 0）", e.Detail["count"], len(cols))
		}
		if e.Detail["error"] != nil {
			t.Errorf("成功分支不应记 error，实际 %v", e.Detail["error"])
		}
	})

	t.Run("PG schemas 记非空条数", func(t *testing.T) {
		// 必须用 PG：MySQL 没有 schema 这一层，schemasForTool 直接返回空列表，
		// count 恒为 0 —— 早先那条用例就是拿 MySQL 写的，断言退化成
		// 「count 必须是 int 0」，把实现改成硬编码 0 也照样绿。
		d := mcpAuditFixture()
		d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
		d.Metadata.Store = &grantStorer{
			memDatasources: &memDatasources{items: []model.Datasource{
				{ID: 1, Name: "shop", Type: model.TypePostgreSQL, Database: "shop"},
			}},
			scopes: []string{"ds:1:shop:*"},
		}
		ad := &pgSchemaAdapter{okAdapter: &okAdapter{}, schemas: []string{"public", "pay"}}
		d.Metadata.Factory = func(int64, string) (adapter.Adapter, *model.Datasource, error) {
			return ad, &model.Datasource{ID: 1, Type: model.TypePostgreSQL}, nil
		}
		spy := withMCPAuditor(t, d)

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
		if got, ok := e.Detail["count"].(int); !ok || got != len(names) || got == 0 {
			t.Errorf("detail.count = %#v, want int %d（非 0）", e.Detail["count"], len(names))
		}
		if e.Detail["error"] != nil {
			t.Errorf("成功分支不应记 error，实际 %v", e.Detail["error"])
		}
	})

	t.Run("MySQL 无 schema 层不该建连", func(t *testing.T) {
		d := mcpAuditFixture()
		d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
		d.Metadata.Factory = func(int64, string) (adapter.Adapter, *model.Datasource, error) {
			t.Error("MySQL 的 listSchemas 不该建连")
			return nil, nil, nil
		}
		spy := withMCPAuditor(t, d)

		names, err := d.listSchemas(context.Background(), mcpIdentity(), 1, "shop")
		if err != nil {
			t.Fatalf("listSchemas: %v", err)
		}
		if len(names) != 0 {
			t.Errorf("MySQL 应返回空 schema 列表，实际 %v", names)
		}
		e := spy.find("datasource.schemas")
		if e == nil {
			t.Fatalf("没有 datasource.schemas 审计，events = %+v", spy.events)
		}
		if e.Detail["database"] != "shop" {
			t.Errorf("detail.database = %v, want shop", e.Detail["database"])
		}
	})
}

// TestMCPQuery_QueryNotConfiguredAudits 守住「查询依赖没装配齐」也留痕，
// 且 reason 与「连不上目标库」分得开。
//
// handlerFor 对模型只给一句「无法连接该数据源」（刻意合并，防探测），但审计是给
// DBA 看的：装配缺失是部署缺陷（改部署），连不上是目标库 / 网络问题（查账号、
// 查网络）。合并成一个 reason 会把人引去查错方向。
//
// 变异：把 handlerFor 的哨兵改回 fmt.Errorf / 去掉 errors.Is 分档 → 红。
func TestMCPQuery_QueryNotConfiguredAudits(t *testing.T) {
	d := mcpAuditFixture()
	d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
	d.Metadata.Store = &grantStorer{
		memDatasources: &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "shop", Type: model.TypeMySQL, Database: "shop"},
		}},
		scopes: []string{"ds:1:shop:*"},
	}
	d.Query = nil // 装配缺失
	spy := withMCPAuditor(t, d)

	if _, err := d.querySQL(context.Background(), mcpIdentity(), appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", SQL: "SELECT 1",
	}); err == nil {
		t.Fatal("查询依赖未装配应当返回错误")
	}
	e := spy.find("query.failed")
	if e == nil {
		t.Fatalf("装配缺失没有 query.failed 审计，events = %+v", spy.events)
	}
	if e.Detail["reason"] != "not configured" {
		t.Errorf("detail.reason = %v, want not configured", e.Detail["reason"])
	}
	if e.Detail["sql"] != "SELECT 1" {
		t.Errorf("detail.sql = %v, want SELECT 1", e.Detail["sql"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
	assertMCPActor(t, e)
}

// TestMCPQuery_MongoNotConfiguredAudits 与 SQL 侧同口径。
//
// 单独一条而不是并进 SQL 那条：两处是各自独立的 reason 分支，
// 只守一处的的话把另一处改回 "connect failed" 照样全绿。
func TestMCPQuery_MongoNotConfiguredAudits(t *testing.T) {
	d := mcpAuditFixture()
	d.Metadata.Enforcer = &recordingEnforcer{allowed: true}
	d.Metadata.Store = &grantStorer{
		memDatasources: &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "shop", Type: model.TypeMongoDB, Database: "shop"},
		}},
		scopes: []string{"ds:1:shop:*"},
	}
	d.Query = nil // 装配缺失
	spy := withMCPAuditor(t, d)

	if _, err := d.queryMongo(context.Background(), mcpIdentity(), appmcp.MongoQuery{
		DatasourceID: 1, Database: "shop", Collection: "users", Filter: `{"status":"active"}`,
	}); err == nil {
		t.Fatal("查询依赖未装配应当返回错误")
	}
	e := spy.find("mongo.failed")
	if e == nil {
		t.Fatalf("装配缺失没有 mongo.failed 审计，events = %+v", spy.events)
	}
	if e.Detail["reason"] != "not configured" {
		t.Errorf("detail.reason = %v, want not configured", e.Detail["reason"])
	}
	if e.Detail["collection"] != "users" || e.Detail["op"] != "find" {
		t.Errorf("detail.collection/op = %v/%v, want users/find", e.Detail["collection"], e.Detail["op"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
}

// TestMCPQuery_MetadataNotConfiguredAudits 守住 ensureVisible 的装配缺失分支也留语句。
//
// d.Metadata == nil 是部署缺陷：AI 试图查但元数据服务没装配。ensureVisible 在
// querysvc 之前就返回，语句原文只在这里落库——不写的话这条路径只剩一条不含
// 语句的 mcp.call。
//
// 刻意**不钉 reason**：ensureVisible 把「不存在」与「无权限」合并成同一句是防枚举的
// 有意设计，审计沿用同一个 reason（"datasource not visible"），不单独分档。
func TestMCPQuery_MetadataNotConfiguredAudits(t *testing.T) {
	d := mcpAuditFixture()
	d.Metadata = nil // 装配缺失
	spy := withMCPAuditor(t, d)

	if _, err := d.querySQL(context.Background(), mcpIdentity(), appmcp.SQLQuery{
		DatasourceID: 1, Database: "shop", SQL: "SELECT * FROM salary",
	}); err == nil {
		t.Fatal("元数据服务未装配应当返回错误")
	}
	e := spy.find("query.denied")
	if e == nil {
		t.Fatalf("元数据未装配没有 query.denied 审计，events = %+v", spy.events)
	}
	if e.Detail["sql"] != "SELECT * FROM salary" {
		t.Errorf("detail.sql = %v, want SELECT * FROM salary", e.Detail["sql"])
	}
	if e.Detail["stage"] != "precheck" {
		t.Errorf("detail.stage = %v, want precheck", e.Detail["stage"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
	assertMCPActor(t, e)
}

// getForEditErrStore：Get 正常、GetForEdit 失败。
//
// 生产里对应「ensureVisible（用 Get）与 ensureLibraryVisible（用 GetForEdit）两次
// 查询之间平台库瞬断」——真实 store 的两个方法各查一次，替身必须能分开表达，
// 否则 "datasource read failed" 这个 reason 永远测不到。
type getForEditErrStore struct {
	*grantStorer
	err error
}

func (s *getForEditErrStore) GetForEdit(context.Context, int64) (*model.Datasource, error) {
	return nil, s.err
}

// TestMCPQuery_ReasonVariants 守住 ensureLibraryVisible 的每一个 reason 取值。
//
// reason 是给 DBA 看的分档：「真无权限」与「参数没填 schema」与「库不在白名单」
// 与「读数据源失败」的处置完全不同，而给模型的文案刻意合并成一句（防探测）。
// 早先只有 "no grant" 有断言，其余取值改错 / 写成空串都没有用例会红。
//
// 变异：把 mcp_handler.go 里任一 return 的第二个返回值改掉 → 对应子用例红。
func TestMCPQuery_ReasonVariants(t *testing.T) {
	t.Run("PG 缺 schema → no schema declared", func(t *testing.T) {
		ds := &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "shop", Type: model.TypePostgreSQL, Database: "shop"},
		}}
		d := &MCPDeps{
			Metadata: &MetadataHandler{
				Store: &grantStorer{memDatasources: ds, scopes: []string{"ds:1:shop:*"}},
				// 库级放行（PG 五段 ds:<id>:<db>:<schema>:<表>），只缺 schema 参数。
				Enforcer: partialAuthz{allowObj: "ds:1:shop:*:*"},
			},
			Query: &QueryHandler{},
		}
		spy := withMCPAuditor(t, d)

		if _, err := d.querySQL(context.Background(), mcpIdentity(), appmcp.SQLQuery{
			DatasourceID: 1, Database: "shop", Schema: "", SQL: "SELECT 1",
		}); err == nil {
			t.Fatal("PG 缺 schema 应当返回错误")
		}
		e := spy.find("query.denied")
		if e == nil {
			t.Fatalf("没有 query.denied 审计，events = %+v", spy.events)
		}
		if e.Detail["reason"] != "no schema declared" {
			t.Errorf("detail.reason = %v, want no schema declared", e.Detail["reason"])
		}
		if e.Detail["sql"] != "SELECT 1" {
			t.Errorf("detail.sql = %v, want SELECT 1", e.Detail["sql"])
		}
	})

	t.Run("库不在白名单 → not in whitelist", func(t *testing.T) {
		ds := &memDatasources{items: []model.Datasource{
			// 白名单只开放 other；AllowsDatabase 只对 PG 生效。
			{ID: 1, Name: "shop", Type: model.TypePostgreSQL, Database: "shop", Databases: []string{"other"}},
		}}
		d := &MCPDeps{
			Metadata: &MetadataHandler{
				Store:    &grantStorer{memDatasources: ds, scopes: []string{"ds:1:shop:*"}},
				Enforcer: partialAuthz{allowObj: "ds:1:shop:public:*"},
			},
			Query: &QueryHandler{},
		}
		spy := withMCPAuditor(t, d)

		if _, err := d.querySQL(context.Background(), mcpIdentity(), appmcp.SQLQuery{
			DatasourceID: 1, Database: "shop", Schema: "public", SQL: "SELECT 1",
		}); err == nil {
			t.Fatal("白名单外的库应当返回错误")
		}
		e := spy.find("query.denied")
		if e == nil {
			t.Fatalf("没有 query.denied 审计，events = %+v", spy.events)
		}
		if e.Detail["reason"] != "not in whitelist" {
			t.Errorf("detail.reason = %v, want not in whitelist", e.Detail["reason"])
		}
	})

	t.Run("读数据源失败 → datasource read failed", func(t *testing.T) {
		ds := &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "shop", Type: model.TypeMySQL, Database: "shop"},
		}}
		d := &MCPDeps{
			Metadata: &MetadataHandler{
				// ensureVisible 用 Get（正常），ensureLibraryVisible 用 GetForEdit（失败）。
				Store: &getForEditErrStore{
					grantStorer: &grantStorer{memDatasources: ds, scopes: []string{"ds:1:shop:*"}},
					err:         errors.New("connection reset by peer"),
				},
				Enforcer: &recordingEnforcer{allowed: true},
			},
			Query: &QueryHandler{},
		}
		spy := withMCPAuditor(t, d)

		if _, err := d.querySQL(context.Background(), mcpIdentity(), appmcp.SQLQuery{
			DatasourceID: 1, Database: "shop", SQL: "SELECT 1",
		}); err == nil {
			t.Fatal("读数据源失败应当返回错误")
		}
		e := spy.find("query.denied")
		if e == nil {
			t.Fatalf("没有 query.denied 审计，events = %+v", spy.events)
		}
		if e.Detail["reason"] != "datasource read failed" {
			t.Errorf("detail.reason = %v, want datasource read failed", e.Detail["reason"])
		}
	})
}

// TestMCPMetaResult 守住 MCP 元数据失败审计的分档口径。
//
// 分档只匹配**本包自己写死的拒绝文案**（mcpDeniedTexts），不匹配驱动错误文案：
// 后者随驱动版本变化，拿来判会让分档静默漂移。代价是这份清单必须与各 *ForTool
// 的文案同步——本用例就是那份同步清单。
//
// 变异：把 mcpDeniedTexts 里的任一条删掉 / 把 mcpMetaResult 改成恒返回 "failed"
// → 对应子用例红。
func TestMCPMetaResult(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"驱动错误", errors.New("connection reset by peer"), "failed"},
		{"参数没填", &toolInputError{"请指定 database（库名）"}, "failed"},
		{"装配缺失", &toolInputError{"元数据服务未配置"}, "failed"},
		{"读数据源失败", errors.New("读取数据源失败"), "failed"},
		{"数据源不存在或无权限", &toolInputError{"数据源不存在或无权限"}, "denied"},
		{"库级无权限", &toolInputError{"你对该库没有查询授权"}, "denied"},
		{"表级无权限", &toolInputError{"你对这张表没有查询授权"}, "denied"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mcpMetaResult(c.err); got != c.want {
				t.Errorf("mcpMetaResult(%v) = %q, want %q", c.err, got, c.want)
			}
		})
	}

	// 清单必须与 mcpDeniedTexts 逐条一致：少一条就是分档缺口，
	// 多一条说明有拒绝文案没被覆盖（它会被误判成 denied）。
	// 条数断言是**有意的耦合**：新增一种拒绝文案必须同时改这里，避免清单悄悄
	// 变长而没人核对。内容是否与 *ForTool 同步由 TestMCPDeniedTexts_ExistInForToolSources
	// 守（只锁条数锁不住文案漂移）。
	if len(mcpDeniedTexts) != 3 {
		t.Errorf("mcpDeniedTexts = %d 条，want 3（数据源 / 库级 / 表级）", len(mcpDeniedTexts))
	}
}

// TestMCPDeniedTexts_ExistInForToolSources 守住清单与 *ForTool 文案同步。
//
// TestMCPMetaResult 自己构造 `&toolInputError{"你对这张表没有查询授权"}` 喂进去，
// 所以改 metadata_handler.go 里 columnsForTool / datasourceForTool 的文案不会让它红——
// mcpMetaResult 会静默从 denied 降级成 failed，越权拒绝被记成故障，
// DBA「只看被拒绝的」漏掉。
//
// 变异：把 columnsForTool 的文案改成「无权访问该表」→ 本用例红。
func TestMCPDeniedTexts_ExistInForToolSources(t *testing.T) {
	b, err := os.ReadFile("metadata_handler.go")
	if err != nil {
		t.Fatalf("读取 metadata_handler.go 失败（文件改名了？请同步本用例）: %v", err)
	}
	src := string(b)
	for _, text := range mcpDeniedTexts {
		if !strings.Contains(src, `"`+text+`"`) {
			t.Errorf("mcpDeniedTexts 的 %q 在 metadata_handler.go 里找不到对应的 toolInputError 文案："+
				"改文案会让 mcpMetaResult 静默从 denied 降级成 failed", text)
		}
	}
}

// TestMCPListTables_ZeroGrantAuditsDenied 守住 MCP list_tables 零授权记成 denied。
//
// 与网页侧 /tables 同口径：不记的话 MCP 侧的表枚举探查在审计「结果」维度会被
// 归成成功。响应仍是空清单（模型不需要知道「被拒」与「库里没表」的区别）。
//
// 变异：把 mcp_handler.go 里 listTables 的 `if !granted` 分支删掉 → 本用例红。
func TestMCPListTables_ZeroGrantAuditsDenied(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "shop", Type: model.TypePostgreSQL, Database: "shop"},
	}}
	d := &MCPDeps{
		Metadata: &MetadataHandler{
			// 授权在别的库上 → tablesFor 对 shop 展开后为空 → granted=false。
			Store: &grantStorer{memDatasources: ds, scopes: []string{"other:payments"}},
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				t.Error("零授权时不应建连")
				return &okAdapter{}, nil
			}),
			Enforcer: partialAuthz{allowObj: "ds:1:shop:public:orders"},
		},
	}
	spy := withMCPAuditor(t, d)

	names, err := d.listTables(context.Background(), mcpIdentity(), 1, "shop", "public")
	if err != nil {
		t.Fatalf("零授权仍应回空清单而不是报错: %v", err)
	}
	if len(names) != 0 {
		t.Errorf("names = %v, want 空", names)
	}
	e := spy.find("datasource.tables")
	if e == nil {
		t.Fatalf("没有 datasource.tables 审计，events = %+v", spy.events)
	}
	if e.Detail["result"] != "denied" {
		t.Errorf("detail.result = %v, want denied", e.Detail["result"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
}


// TestMCPSchemas_NonPGGateMatchesWeb 守住 MCP list_schemas 的库级闸门对**非 PG**
// 同样生效。
//
// 网页侧 ListSchemas 本轮把闸门扩到了所有类型（堵「403 还是 200」的类型探针）；
// MCP 侧若仍「非 PG 直接回空清单」，同一件事就出现两种答复——web 403、MCP 200
// 空数组——那正是 mcp_handler「同一批工具对同一件事必须只有一种说法」要防的分叉。
//
// 变异：把 schemasForTool 的闸门挪回类型判断之后 → 本用例红（err 变 nil）。
func TestMCPSchemas_NonPGGateMatchesWeb(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 2, Name: "redis", Type: model.TypeRedis},
	}}
	d := &MCPDeps{
		Metadata: &MetadataHandler{
			// 有该数据源的授权（datasourceForTool 放行），但只授到 key 前缀级。
			Store:    &grantStorer{memDatasources: ds, scopes: []string{"ds:2:0:*"}},
			Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { t.Error("被拒时不应建连"); return &okAdapter{}, nil }),
			Enforcer: partialAuthz{allowObj: "ds:2:0:user:*"},
		},
	}
	spy := withMCPAuditor(t, d)

	if _, err := d.listSchemas(context.Background(), mcpIdentity(), 2, "0"); err == nil {
		t.Fatal("非 PG 且无库级权限时 list_schemas 应当拒绝（与网页侧 403 同口径）")
	}
	e := spy.find("datasource.schemas")
	if e == nil {
		t.Fatalf("没有 datasource.schemas 审计，events = %+v", spy.events)
	}
	if e.Detail["result"] != "denied" {
		t.Errorf("detail.result = %v, want denied", e.Detail["result"])
	}
	if e.Detail["source"] != "mcp" {
		t.Errorf("detail.source = %v, want mcp", e.Detail["source"])
	}
}

// mcpNonDeniedTexts 是**明确不是拒绝**的 toolInputError 文案（参数问题 / 装配缺失 /
// 读失败）。与 mcpDeniedTexts 一起构成 toolInputError 文案的完整分类。
//
// 新增一条 toolInputError 文案时必须归到这两张表之一，否则
// TestMCPToolInputErrorTexts_AreClassified 会红——这条守卫的价值就是逼人显式
// 判断「它是拒绝还是故障」，而不是让它默认落进 failed。
var mcpNonDeniedTexts = []string{
	"元数据服务未配置",
	"无法确认数据源权限，请稍后重试",
	"请指定 database（库名）",
	"请指定 database（PostgreSQL 的库名）",
	"请指定 table（表名）",
	"PostgreSQL 需要指定 schema（先用 list_schemas 查看）",
}

// TestMCPToolInputErrorTexts_AreClassified 是 TestMCPDeniedTexts_ExistInForToolSources
// 的**反向**守卫：metadata_handler.go 里每个 toolInputError 文案都必须显式归类。
//
// 单向守卫（清单每条都出现在源码里）挡不住两种漂移：
//   - 新增一条拒绝文案却没进 mcpDeniedTexts → 它会被记成 failed（越权被当成故障）；
//   - 清单某条在源码里有**多处**（"数据源不存在或无权限" 在读失败与 len(scopes)==0
//     两处），只改其中一处的文案，另一处仍匹配 → 守卫假绿。
//
// 变异：给某个 *ForTool 新增一条拒绝文案而不登记 → 红；把清单某条从源码里删掉 → 红。
func TestMCPToolInputErrorTexts_AreClassified(t *testing.T) {
	b, err := os.ReadFile("metadata_handler.go")
	if err != nil {
		t.Fatalf("读取 metadata_handler.go 失败（文件改名了？请同步本用例）: %v", err)
	}
	src := string(b)
	found := map[string]int{}
	for _, m := range regexp.MustCompile(`&toolInputError\{"([^"]*)"\}`).FindAllStringSubmatch(src, -1) {
		found[m[1]]++
	}
	if len(found) == 0 {
		t.Fatal("在 metadata_handler.go 里没扫到任何 toolInputError 文案（正则或构造形式变了？请同步本用例）")
	}
	for text, n := range found {
		if slices.Contains(mcpDeniedTexts, text) || slices.Contains(mcpNonDeniedTexts, text) {
			continue
		}
		t.Errorf("toolInputError 文案 %q（出现 %d 次）既不在 mcpDeniedTexts 也不在 mcpNonDeniedTexts："+
			"新增文案必须显式归类，否则拒绝会被静默记成 failed", text, n)
	}
	for _, text := range mcpDeniedTexts {
		if found[text] == 0 {
			t.Errorf("mcpDeniedTexts 的 %q 在 metadata_handler.go 里已经不存在："+
				"清单与源码漂移，会让真正的拒绝被记成 failed", text)
		}
	}
	// 条数守恒：正则只认**字面量**构造，把某条文案改成常量/变量
	// （`&toolInputError{deniedNoGrantMsg}`）会让它从 found 里消失，上面两条循环
	// 都看不见。found 的不同文案数必须等于两张表的条数之和。
	if len(found) != len(mcpDeniedTexts)+len(mcpNonDeniedTexts) {
		t.Errorf("源码里扫到 %d 个不同文案，两张表合计 %d 条："+
			"有文案改成了非字面量构造（常量 / 变量 / 多行），守卫会漏掉它",
			len(found), len(mcpDeniedTexts)+len(mcpNonDeniedTexts))
	}
	// 两表必须互斥：同一文案既算拒绝又算非拒绝，等于没分类。
	for _, text := range mcpDeniedTexts {
		if slices.Contains(mcpNonDeniedTexts, text) {
			t.Errorf("文案 %q 同时出现在 mcpDeniedTexts 与 mcpNonDeniedTexts：分类自相矛盾", text)
		}
	}
	// mcpNonDeniedTexts 也要有反向存在性校验（否则僵尸条目不会红）。
	for _, text := range mcpNonDeniedTexts {
		if found[text] == 0 {
			t.Errorf("mcpNonDeniedTexts 的 %q 在 metadata_handler.go 里已经不存在（僵尸条目）", text)
		}
	}
}

// TestMCPListTables_RedisZeroGrantAuditsDenied 守住 MCP 侧 Redis list_tables 零授权记 denied。
//
// 网页侧本轮已为 Redis 零授权补了 denied；MCP 侧若 tablesForTool 的 Redis 早退恒返回
// granted=true，`if !granted` 永不触发，同一件事 web denied / MCP success 的分叉仍在。
// 漏口仅限「有源授权、无该 db 授权」（完全零授权已被 datasourceForTool 拦下）。
//
// 变异：把 tablesForTool Redis 早退的 `if !h.allowed(...)` 去掉 → 本用例红。
func TestMCPListTables_RedisZeroGrantAuditsDenied(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 2, Name: "redis", Type: model.TypeRedis},
	}}
	d := &MCPDeps{
		Metadata: &MetadataHandler{
			Store:    &grantStorer{memDatasources: ds, scopes: []string{"ds:2:1:*"}},
			Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { t.Error("Redis 不应建连"); return &okAdapter{}, nil }),
			Enforcer: partialAuthz{allowObj: "ds:2:1:*"},
		},
	}
	spy := withMCPAuditor(t, d)

	names, err := d.listTables(context.Background(), mcpIdentity(), 2, "0", "")
	if err != nil {
		t.Fatalf("零授权仍应回空清单而不是报错: %v", err)
	}
	if len(names) != 0 {
		t.Errorf("names = %v, want 空", names)
	}
	e := spy.find("datasource.tables")
	if e == nil {
		t.Fatalf("没有 datasource.tables 审计，events = %+v", spy.events)
	}
	if e.Detail["result"] != "denied" {
		t.Errorf("detail.result = %v, want denied", e.Detail["result"])
	}
}
