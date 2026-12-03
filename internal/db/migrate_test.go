package db

import (
	"context"
	"os"
	"strconv"
	"strings"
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

func TestMigrate_AuditLogHasNoImmutabilityTrigger(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 迁移 0022 明确移除了防篡改触发器，并要求以后不要再加。
	// 这条用例守的是「**每次启动重跑迁移**」这个容易忘的事实：
	// 0001_init.sql 早先创建该触发器，如果只写一条 DROP 迁移而不改 0001，
	// 重启一次触发器就会回来、DROP 变成白做。这里同时断言两次迁移之后
	// 依然没有触发器。
	for i := 0; i < 2; i++ {
		if err := Migrate(ctx, pool); err != nil {
			t.Fatalf("migrate #%d: %v", i+2, err)
		}
		var trigCount int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_trigger WHERE tgrelid = 'audit_log'::regclass AND NOT tgisinternal`,
		).Scan(&trigCount); err != nil {
			t.Fatalf("count triggers: %v", err)
		}
		if trigCount != 0 {
			t.Fatalf("第 %d 次迁移后 audit_log 又有了触发器（迁移 0001 未同步修改？）", i+1)
		}
	}

	// 直接确认 0001 的建表脚本里不再包含创建触发器的语句。
	// 读文件而不是查库：库里现在没有触发器可能只是因为 0022 的 DROP 生效，
	// 而 0001 里若还留着 CREATE，下一个全新库初始化时又会建出来。
	raw, err := migrationFS.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatalf("read 0001: %v", err)
	}
	if strings.Contains(string(raw), "CREATE TRIGGER") {
		t.Fatal("0001_init.sql 不应再创建任何 audit_log 触发器（迁移 0022 已移除该机制）")
	}
}

// 迁移 0018：管理角色自己提交的待审批申请必须被清成 canceled。
//
// 这类单子自己批不了（审批侧有自审拦截）、但会一直挂在待审批列表里，
// 还会让该数据源对申请人一直显示「已申请」。提交侧已拒绝新单，
// 这个迁移负责清存量。
//
// 三条不该发生的事都要锁住：
//   - 开发者的待审批单不能被误清；
//   - 已通过的申请单不能被改成 canceled（它对应一条真实授权）；
//   - **上线之后**新建的管理角色单不能被清 —— 这是脚本带 cut_off 时间界的
//     理由：db.Migrate 每次启动重跑，没有时间界就会按「那一刻的角色」
//     反复裁决历史单据，把后来因临时提权才有意义的单子静默作废。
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

	// createdAt 显式指定：迁移按 cut_off 判定，用默认的 now() 会让
	// 「存量」与「新增」两种情况无法区分。
	mkReq := func(userID int64, status string, createdAt time.Time) int64 {
		var id int64
		if err := pool.QueryRow(ctx,
			`INSERT INTO grant_request (user_id, datasource_id, scope, days, reason, status, created_at)
			 VALUES ($1, $2, '*', 3, 'r', $3, $4) RETURNING id`, userID, dsID, status, createdAt,
		).Scan(&id); err != nil {
			t.Fatalf("create request: %v", err)
		}
		return id
	}
	// 2026-11-01 早于 cut_off（2026-12-02），代表「上线前就存在」的存量单
	before := time.Date(2026, 11, 1, 0, 0, 0, 0, time.Local)
	// 2026-12-20 晚于 cut_off，代表「上线后才出现」的单子（滚动发布期间
	// 旧实例仍可能写入，正常情况由 handler 挡掉）
	after := time.Date(2026, 12, 20, 0, 0, 0, 0, time.Local)

	dbaPending := mkReq(dbaID, "pending", before)
	devPending := mkReq(devID, "pending", before)
	dbaApproved := mkReq(dbaID, "approved", before)
	dbaPendingAfter := mkReq(dbaID, "pending", after)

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
		t.Errorf("管理角色的存量待审批单 status = %q, want canceled", got)
	}
	if got := statusOf(devPending); got != "pending" {
		t.Errorf("开发者的待审批单 status = %q, want pending（不能被误清）", got)
	}
	if got := statusOf(dbaApproved); got != "approved" {
		t.Errorf("已通过的申请单 status = %q, want approved（它对应一条真实授权）", got)
	}
	if got := statusOf(dbaPendingAfter); got != "pending" {
		t.Errorf("cut_off 之后的管理角色单 status = %q，want pending（迁移不能裁决上线后的单据）", got)
	}

	// 迁移注释承诺「只改 status，不碰审批字段」。这条没有断言的话，
	// 有人把 UPDATE 扩成 SET status=..., reviewed_at=now() 测试依然全绿，
	// 而审计里会多出一条「这条单被审过」的假事实。
	var reviewedAt *time.Time
	var reviewerID *int64
	var comment string
	if err := pool.QueryRow(ctx,
		`SELECT reviewer_id, reviewed_at, review_comment FROM grant_request WHERE id = $1`,
		dbaPending,
	).Scan(&reviewerID, &reviewedAt, &comment); err != nil {
		t.Fatalf("select audit fields: %v", err)
	}
	if reviewerID != nil || reviewedAt != nil || comment != "" {
		t.Errorf("迁移不应写入审批字段：reviewer_id=%v reviewed_at=%v comment=%q",
			reviewerID, reviewedAt, comment)
	}

	// 清理订单：grant_request 引用 app_user / datasource，不删会污染后续用例
	if _, err := pool.Exec(ctx,
		`DELETE FROM grant_request WHERE datasource_id = $1`, dsID); err != nil {
		t.Fatalf("cleanup requests: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM datasource WHERE id = $1`, dsID); err != nil {
		t.Fatalf("cleanup datasource: %v", err)
	}
	// 用 = ANY($1)：pgx 在 ANY 位置会把 []int64 编成 bigint[]，
	// 换成 IN ($1) 会被推断成标量而报错。
	if _, err := pool.Exec(ctx,
		`DELETE FROM app_user WHERE id = ANY($1)`, []int64{devID, dbaID}); err != nil {
		t.Fatalf("cleanup users: %v", err)
	}
}
