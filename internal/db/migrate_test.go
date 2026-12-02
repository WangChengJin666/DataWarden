package db

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/testutil"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	testutil.SkipIfShort(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestMigrate_IsIdempotent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second migrate should be idempotent, got: %v", err)
	}

	var count int
	err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public'
		   AND table_name IN ('app_user','datasource','grant_record','audit_log')`,
	).Scan(&count)
	if err != nil {
		t.Fatalf("query tables: %v", err)
	}
	if count != 4 {
		t.Fatalf("expected 4 core tables, got %d", count)
	}
}

// TestMigrate_ConcurrentIsSafe 模拟多个实例同时启动：
// advisory lock 应让迁移串行执行，不出现 DDL 死锁。
func TestMigrate_ConcurrentIsSafe(t *testing.T) {
	testutil.SkipIfShort(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()

	const n = 5
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			pool, err := Open(ctx, dsn)
			if err != nil {
				errs <- err
				return
			}
			defer pool.Close()
			errs <- Migrate(ctx, pool)
		}()
	}

	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent migrate %d/%d failed: %v", i+1, n, err)
		}
	}
}

func TestMigrate_AuditLogIsAppendOnly(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 插入一条审计记录
	var id int64
	err := pool.QueryRow(ctx,
		`INSERT INTO audit_log (action, object) VALUES ('test.trigger', 'x') RETURNING id`,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert audit: %v", err)
	}

	// UPDATE 必须被触发器拒绝
	if _, err := pool.Exec(ctx, `UPDATE audit_log SET action = 'hacked' WHERE id = $1`, id); err == nil {
		t.Fatal("UPDATE on audit_log must be rejected by trigger")
	}

	// DELETE 必须被触发器拒绝
	if _, err := pool.Exec(ctx, `DELETE FROM audit_log WHERE id = $1`, id); err == nil {
		t.Fatal("DELETE on audit_log must be rejected by trigger")
	}

	// 原记录仍在且未被修改
	var action string
	if err := pool.QueryRow(ctx, `SELECT action FROM audit_log WHERE id = $1`, id).Scan(&action); err != nil {
		t.Fatalf("select audit: %v", err)
	}
	if action != "test.trigger" {
		t.Errorf("action should be unchanged, got %q", action)
	}
}

// 迁移 0018：管理角色自己提交的待审批申请必须被清成 canceled。
//
// 这类单子批不掉（审批侧有自审拦截）、但会一直挂在待审批列表里，
// 还会让该数据源对申请人一直显示「已申请」。提交侧已拒绝新单，
// 这个迁移负责清存量。
//
// 同时锁住两条不该发生的事：
//   - 开发者的待审批单不能被误清；
//   - 已通过的申请单不能被改成 canceled（它对应一条真实授权）。
func TestMigrate_CancelsPrivilegedPendingRequests(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)

	// 夹具：两个账号 + 一个数据源
	mkUser := func(name, role string) int64 {
		var id int64
		if err := pool.QueryRow(ctx,
			`INSERT INTO app_user (username, password_hash, role)
			 VALUES ($1, 'x', $2) RETURNING id`, name+"-"+suffix, role,
		).Scan(&id); err != nil {
			t.Fatalf("create user %s: %v", name, err)
		}
		return id
	}
	devID := mkUser("mig-dev", "developer")
	dbaID := mkUser("mig-dba", "dba")

	var dsID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port)
		 VALUES ($1, 'postgres', '127.0.0.1', 5432) RETURNING id`, "mig-ds-"+suffix,
	).Scan(&dsID); err != nil {
		t.Fatalf("create datasource: %v", err)
	}

	mkReq := func(userID int64, status string) int64 {
		var id int64
		if err := pool.QueryRow(ctx,
			`INSERT INTO grant_request (user_id, datasource_id, scope, days, reason, status)
			 VALUES ($1, $2, '*', 3, 'r', $3) RETURNING id`, userID, dsID, status,
		).Scan(&id); err != nil {
			t.Fatalf("create request: %v", err)
		}
		return id
	}
	dbaPending := mkReq(dbaID, "pending")
	devPending := mkReq(devID, "pending")
	dbaApproved := mkReq(dbaID, "approved")

	// 重跑迁移相当于「服务下次启动」。脚本本身也应在测试库上生效。
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}

	statusOf := func(id int64) string {
		var s string
		if err := pool.QueryRow(ctx, `SELECT status FROM grant_request WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatalf("select status of %d: %v", id, err)
		}
		return s
	}

	if got := statusOf(dbaPending); got != "canceled" {
		t.Errorf("管理角色的待审批单 status = %q, want canceled", got)
	}
	if got := statusOf(devPending); got != "pending" {
		t.Errorf("开发者的待审批单 status = %q, want pending（不能被误清）", got)
	}
	if got := statusOf(dbaApproved); got != "approved" {
		t.Errorf("已通过的申请单 status = %q, want approved（它对应一条真实授权）", got)
	}

	// 清理订单：grant_request 引用 app_user / datasource，不删会污染后续用例
	if _, err := pool.Exec(ctx,
		`DELETE FROM grant_request WHERE datasource_id = $1`, dsID); err != nil {
		t.Fatalf("cleanup requests: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM datasource WHERE id = $1`, dsID); err != nil {
		t.Fatalf("cleanup datasource: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM app_user WHERE id = ANY($1)`, []int64{devID, dbaID}); err != nil {
		t.Fatalf("cleanup users: %v", err)
	}
}
