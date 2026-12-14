package store

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
)

// 审计列表要带出操作人当前姓名，且账号不存在时记录仍要查得出来。
//
// 两条断言各守一件事：
//   - 姓名取自联表：变异掉 LEFT JOIN（或把 coalesce 去掉）→ 第一条红。
//   - 必须是 LEFT JOIN：换成 INNER JOIN 后，actor_id 指向已删账号的记录会整条消失
//     → 第二条红（这正是「审计不能因为人走了就少一条」的底线）。
func TestAuditStore_ListCarriesActorDisplayName(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	action := "test.audit_dn_" + uniq

	hash, _ := auth.HashPassword("P@ssw0rd!")
	uid, err := NewUserStore(pool).Create(ctx, &model.User{
		Username: "audit-dn-" + uniq, DisplayName: "审计员甲", PasswordHash: hash,
		Role: model.RoleDBA, Status: model.StatusActive,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	// 一条属于真实账号，一条属于不存在的 actor_id（模拟账号已被删除）。
	for _, actorID := range []int64{uid, 999999999} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
			 VALUES ($1, $2, $3, 'system', '{}'::jsonb, '127.0.0.1', 'go-test')`,
			actorID, "audit-dn-"+uniq, action); err != nil {
			t.Fatalf("insert audit: %v", err)
		}
	}

	items, total, err := s.List(ctx, AuditFilter{Action: action})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("want 2 rows（含已删账号的那条），got total=%d len=%d", total, len(items))
	}

	var named, orphan int
	for _, a := range items {
		if a.ActorID == uid {
			named++
			if a.ActorDisplayName != "审计员甲" {
				t.Errorf("actor_display_name = %q, want 审计员甲", a.ActorDisplayName)
			}
			if a.ActorName != "audit-dn-"+uniq {
				t.Errorf("actor_name 快照被改动了：%q", a.ActorName)
			}
		} else {
			orphan++
			if a.ActorDisplayName != "" {
				t.Errorf("账号不存在时姓名应为空，实际 %q", a.ActorDisplayName)
			}
		}
	}
	if named != 1 || orphan != 1 {
		t.Fatalf("两条记录没都取到：named=%d orphan=%d", named, orphan)
	}
}

// Actor 过滤必须认「操作人当前姓名」：列表「操作人」列显示的就是姓名，
// 照着屏幕上的字填却搜不到，等于筛选坏了。
//
// 同时钉住 count 查询也带同一份 JOIN：少了它，这条 SQL 会直接报
// 「列 u.display_name 不存在」而 500，total 也就无从断言。
//
// 变异哨兵：把 Actor 分支里的 `OR u.display_name = $n` 去掉 → 第一段红。
func TestAuditStore_ActorFilterMatchesDisplayName(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	action := "test.audit_actor_" + uniq
	name := "审计员乙" + uniq
	username := "af-" + uniq

	hash, _ := auth.HashPassword("P@ssw0rd!")
	uid, err := NewUserStore(pool).Create(ctx, &model.User{
		Username: username, DisplayName: name, PasswordHash: hash,
		Role: model.RoleDBA, Status: model.StatusActive,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
		 VALUES ($1, $2, $3, 'system', '{}'::jsonb, '127.0.0.1', 'go-test')`,
		uid, username, action); err != nil {
		t.Fatalf("insert audit: %v", err)
	}

	// 按姓名能查到（count 若漏 JOIN 会在这里直接报错）。
	items, total, err := s.List(ctx, AuditFilter{Action: action, Actor: name})
	if err != nil {
		t.Fatalf("按姓名过滤出错（count 查询漏 JOIN 时会在这里炸）：%v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("按姓名过滤：total=%d len=%d, want 1/1", total, len(items))
	}

	// 按登录名仍能查到：原有口径不能被新分支挤掉。
	items, total, err = s.List(ctx, AuditFilter{Action: action, Actor: username})
	if err != nil {
		t.Fatalf("按登录名过滤：%v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("按登录名过滤：total=%d len=%d, want 1/1", total, len(items))
	}

	// 别人的姓名不该命中（这条防的是「OR 分支写错成恒真」）。
	items, total, err = s.List(ctx, AuditFilter{Action: action, Actor: "审计员丙" + uniq})
	if err != nil {
		t.Fatalf("按不存在的姓名过滤：%v", err)
	}
	if total != 0 || len(items) != 0 {
		t.Fatalf("按不存在的姓名过滤：total=%d len=%d, want 0/0", total, len(items))
	}
}
