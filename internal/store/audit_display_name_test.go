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
