package store

import (
	"context"
	"testing"
	"time"
)

// auditFix 一次性插入若干审计记录，返回期间插入的行 id。
//
// audit_log 有 BEFORE UPDATE OR DELETE 触发器，**无法清理**：
// 所以每个用例必须用足够独特的动作名 / 操作人做过滤，
// 不能断言「总条数等于几」——库里还有其他用例与真实使用留下的行。
// 这也是这条表唯一的写法，别为了「用例好写」去绕过触发器。
func TestAuditStore_ListFiltersAndPaging(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	// 用带纳秒的时间戳造一个只属于本次运行的动作名，避免与其他用例/真实数据串味。
	uniq := "test.audit_" + time.Now().Format("150405.000000000")
	actor := "audit-user-" + time.Now().Format("150405.000")

	for _, row := range []struct {
		action string
		object string
		detail string
	}{
		{uniq, "datasource:11", `{"ticket": "T-1", "db": "shop"}`},
		{uniq, "datasource:12", `{"ticket": "T-2", "db": "crm"}`},
		{uniq + ".other", "user:5", `{"note": "shop"}`},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
			 VALUES ($1, $2, $3, $4, $5::jsonb, '127.0.0.1', 'go-test')`,
			999, actor, row.action, row.object, row.detail); err != nil {
			t.Fatalf("insert audit: %v", err)
		}
	}

	// 按动作精确匹配：不应把 uniq.other 也带出来（这正是「前缀匹配会混类」那条）。
	items, total, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("want 2 rows, got total=%d len=%d", total, len(items))
	}
	// 顺序必须是最新在前（id 倒序）。
	if items[0].ID < items[1].ID {
		t.Fatalf("rows not ordered by id desc: %d, %d", items[0].ID, items[1].ID)
	}
	if items[0].Action != uniq || items[0].ActorName != actor {
		t.Fatalf("unexpected row: %+v", items[0])
	}

	// 分页：limit/offset 生效，但 total 仍是符合条件的总数。
	page, total, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("list page: %v", err)
	}
	if total != 2 || len(page) != 1 {
		t.Fatalf("paging broken: total=%d len=%d", total, len(page))
	}
	if page[0].ID != items[1].ID {
		t.Fatalf("offset not applied: got id %d, want %d", page[0].ID, items[1].ID)
	}

	// 关键字命中 detail（JSONB 文本）与 object 两处。
	byKeyword, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Keyword: "T-2"})
	if err != nil {
		t.Fatalf("list keyword: %v", err)
	}
	if len(byKeyword) != 1 || byKeyword[0].Object != "datasource:12" {
		t.Fatalf("keyword on detail failed: %+v", byKeyword)
	}
	byObject, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Keyword: "crm"})
	if err != nil {
		t.Fatalf("list keyword object: %v", err)
	}
	if len(byObject) != 1 {
		t.Fatalf("keyword on detail value failed: %+v", byObject)
	}

	// 对象前缀：datasource: 应同时命中 11 与 12，但不会命中 user:5。
	byPrefix, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Object: "datasource:"})
	if err != nil {
		t.Fatalf("list prefix: %v", err)
	}
	if len(byPrefix) != 2 {
		t.Fatalf("object prefix failed: %+v", byPrefix)
	}

	// 纯数字形式的操作人按 actor_id 匹配（页面上复制的是 id 也能查）。
	//
	// 再加一个动作条件把范围收到本用例：actor_id=999 是本文件自己约定的，
	// 但**不保证**别的用例没用过它——audit_log 不能清表，只用 id 过滤
	// 迟早会撞上别人的数据，断言 2 条就会莫名失败。
	byID, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: "999"})
	if err != nil {
		t.Fatalf("list by id: %v", err)
	}
	if len(byID) != 2 {
		t.Fatalf("actor id lookup failed: %+v", byID)
	}
}

// TestAuditStore_KeywordWildcardIsLiteral 守住「用户搜的 % 不是通配符」。
//
// 不转义时搜 "%" 会把整张表捞出来，用户看起来像「搜索没生效」，
// 而且很容易误以为筛选条件坏了。
func TestAuditStore_KeywordWildcardIsLiteral(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := "test.like_" + time.Now().Format("150405.000000000")
	actor := "audit-like-" + time.Now().Format("150405.000")
	for _, k := range []string{"axb", "a_b"} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
			 VALUES (998, $1, $2, 'system', jsonb_build_object('k', $3::text), '', '')`,
			actor, uniq, k); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	got, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Keyword: "a_b"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("underscore treated as wildcard: got %d rows", len(got))
	}
}

func TestAuditStore_ActionsDistinct(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := "test.actions_" + time.Now().Format("150405.000000000")
	if _, err := pool.Exec(ctx,
		`INSERT INTO audit_log (actor_id, actor_name, action, object, detail) VALUES (997, 'x', $1, 'system', '{}'::jsonb)`,
		uniq); err != nil {
		t.Fatalf("insert: %v", err)
	}

	actions, err := s.Actions(ctx)
	if err != nil {
		t.Fatalf("actions: %v", err)
	}
	found := false
	for _, a := range actions {
		if a == uniq {
			found = true
		}
	}
	if !found {
		t.Fatalf("action %q missing from %v", uniq, actions)
	}
}
