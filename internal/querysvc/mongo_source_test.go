package querysvc

import (
	"context"
	"testing"
)

// TestAuditMongo_WritesSource 守住 Mongo 审计必须写 detail.source。
//
// 为什么必须有：审计页的「来源入口」筛选是 detail->>'source' 精确匹配
// （store/audit_store.go），缺这个键的记录在**两个**入口下都不命中。
// Mongo 是同时有网页与 MCP 两个入口的查询通道，漏了它比 Redis 更彻底——
// mongo.execute / mongo.denied / mongo.failed 三条会整批消失，按来源筛选
// 给出的结论会系统性误导。
//
// 走 denied 分支只是为了不依赖 adapter：集合名为空时在鉴权之前就返回，
// 审计照样落一条 mongo.denied。
//
// 变异哨兵：删掉 auditMongo 里的 detail["source"] = source → 两条子用例都红。
func TestAuditMongo_WritesSource(t *testing.T) {
	t.Run("空值回落 web", func(t *testing.T) {
		aud := &recordingAuditor{}
		svc := &Service{Enforcer: &recordingEnforcer{allowed: false}, Auditor: aud}

		// 集合名为空 → 立刻 mongo.denied，不碰 adapter。
		if _, err := svc.ExecuteMongo(context.Background(), MongoRequest{
			Subject: "u:1", DatasourceID: 7, Database: "shop",
		}, nil); err == nil {
			t.Fatal("集合名为空时应当报错")
		}
		if len(aud.events) != 1 || aud.events[0].Action != "mongo.denied" {
			t.Fatalf("应恰好落一条 mongo.denied，实际 %+v", aud.events)
		}
		// 存量调用方（网页 handler / 导出）都不传 Source，必须回落到 web，
		// 而不是空串——空串在精确匹配下等于两个入口都不命中。
		if got := aud.events[0].Detail["source"]; got != "web" {
			t.Errorf("detail.source = %#v, want \"web\"", got)
		}
	})

	t.Run("MCP 入口写 mcp", func(t *testing.T) {
		aud := &recordingAuditor{}
		svc := &Service{Enforcer: &recordingEnforcer{allowed: false}, Auditor: aud}

		if _, err := svc.ExecuteMongo(context.Background(), MongoRequest{
			Subject: "u:1", DatasourceID: 7, Database: "shop", Source: "mcp",
		}, nil); err == nil {
			t.Fatal("集合名为空时应当报错")
		}
		if len(aud.events) != 1 {
			t.Fatalf("应恰好落一条审计，实际 %+v", aud.events)
		}
		// 回落不能把显式给出的来源吃掉：MCP 的 Mongo 查询要能被单独筛出来。
		if got := aud.events[0].Detail["source"]; got != "mcp" {
			t.Errorf("detail.source = %#v, want \"mcp\"", got)
		}
	})
}
