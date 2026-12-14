package db

import (
	"context"
	"os"
	"path/filepath"
	"sort"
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

// TestMigrate_DropMigrationsStayDropped 守住「DROP 型迁移」这个陷阱。
//
// 背景：db.Migrate 没有版本表，每次启动重跑全部脚本。如果有人在 0025 里把
// 实例组的建表语句加回来（或误把 0026 删掉/改名），空库与已升级库上都会
// 重新出现 ds_group 与 datasource.group_id，而**所有其它测试依然会绿**——
// 直到有人在界面上保存数据源时报「column group_id does not exist」。
// 这里直接把「它们不存在」钉成断言，跑两遍迁移后再查。
func TestMigrate_DropMigrationsStayDropped(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// 先手工把「已按旧版升级过」的残留造出来。
	//
	// **这一步不能省**：测试库被别人跑过一次之后残留就没了，此时直接断言
	// 「不存在」永远为真，于是「0026 被误删」这种回归根本抓不住（实测过）。
	// 造出来再跑迁移，才真正验证「0026 能把残留清掉」。
	//
	// 造的结构要**与真实旧版一致**（带 FK、带列注释），不是「有个同名列就行」：
	// 无 FK 时 `DROP COLUMN ... CASCADE` 与不带 CASCADE 的行为差异被掩盖，
	// 将来有人往 0026 里加个 CASCADE 就会连带删掉依赖对象而测试照绿。
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS ds_group (
		id BIGSERIAL PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		description TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatalf("seed ds_group: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`ALTER TABLE datasource ADD COLUMN IF NOT EXISTS group_id BIGINT REFERENCES ds_group(id)`); err != nil {
		t.Fatalf("seed group_id: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`CREATE INDEX IF NOT EXISTS idx_datasource_group_id ON datasource (group_id)`); err != nil {
		t.Fatalf("seed idx: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`COMMENT ON COLUMN datasource.group_id IS 'seed：模拟旧版残留的列注释'`); err != nil {
		t.Fatalf("seed column comment: %v", err)
	}
	// 兜底清理：断言失败时用例会提前返回，此时迁移可能还没跑到 0026，
	// 残留的 ds_group / group_id 会留在共享测试库里。虽然它们不影响 store 包
	// （那套夹具不碰这两样），但「用例名说 StayDropped 而库里真有这张表」
	// 会误导下一个人。断言成功时这里是 no-op。
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `ALTER TABLE datasource DROP COLUMN IF EXISTS group_id`)
		_, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS ds_group`)
	})

	// 跑两遍：第二遍才暴露「本次重建、下次才删」这类顺序问题。
	for i := 0; i < 2; i++ {
		if err := Migrate(ctx, pool); err != nil {
			t.Fatalf("migrate #%d: %v", i+1, err)
		}
	}

	var dsGroup *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.ds_group')::text`).Scan(&dsGroup); err != nil {
		t.Fatalf("probe ds_group: %v", err)
	}
	if dsGroup != nil {
		t.Errorf("ds_group still exists (%s): 0025 不应再建它，0026 也不应被删除", *dsGroup)
	}

	var groupIdx *string
	if err := pool.QueryRow(ctx,
		`SELECT to_regclass('public.idx_datasource_group_id')::text`).Scan(&groupIdx); err != nil {
		t.Fatalf("probe idx: %v", err)
	}
	if groupIdx != nil {
		t.Errorf("idx_datasource_group_id still exists (%s)", *groupIdx)
	}

	var cols int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_schema='public' AND table_name='datasource' AND column_name='group_id'`,
	).Scan(&cols); err != nil {
		t.Fatalf("probe column: %v", err)
	}
	if cols != 0 {
		t.Errorf("datasource.group_id still exists: 取消实例组后不应再有这一列")
	}

	// 旧版列注释必须一并消失：DROP COLUMN 会连带删掉该列上的 COMMENT，
	// 若有人把 0026 改成「先删列再加回一个同名列」，注释就成了残留证据。
	var cmts int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_description d
		   JOIN pg_class c ON c.oid = d.objoid
		   JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname='public' AND c.relname='datasource' AND d.objsubid > 0
		    AND col_description(c.oid, d.objsubid) LIKE 'seed%'`,
	).Scan(&cmts); err != nil {
		t.Fatalf("probe column comment: %v", err)
	}
	if cmts != 0 {
		t.Errorf("datasource.group_id 的列注释仍在：说明那一列没被真正删掉")
	}

	// 反向确认环境列还在：0026 只该删 group_id，不该连带把 env_id 也删掉。
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_schema='public' AND table_name='datasource' AND column_name='env_id'`,
	).Scan(&cols); err != nil {
		t.Fatalf("probe env column: %v", err)
	}
	if cols != 1 {
		t.Errorf("datasource.env_id missing: 环境标签必须保留")
	}
}

// TestMigrate_NoUnconditionalDropIndex 守住「每次启动白做 DDL」这条陷阱。
//
// db.Migrate 没有版本表，每次启动重跑全部脚本。一条无条件的
// `DROP INDEX IF EXISTS x` 紧跟 `CREATE INDEX IF NOT EXISTS x`，
// 等于每次启动都把索引删了重建：大表会持锁、耗时，pg_class 的 OID 也随之
// 单调增长（实测过：连跑三次迁移，OID 每次 +1，新增实体恒为该索引）。
//
// 需要「把旧形状的索引换成新形状」时，正确写法是先查 pg_get_indexdef
// 判断谓词对不对，形状不对才重建（见 0024）。这里直接把规则钉成断言，
// 免得后人为了省事又退回两条平铺语句。
func TestMigrate_NoUnconditionalDropIndex(t *testing.T) {
	// 先自校验词法本身还能用，再看真实迁移文件。
	//
	// 不加这一步的话，「dollar-quote 标签被吃 → 所有 DO 块都识别不了」这类 bug
	// 会让规则静默退化，而真实迁移里恰好有几条注释含 DROP INDEX 字样撑门面，
	// 测试照绿。历史上这么栽过三次（标签被吃、END 被吃、END 被多算）。
	t.Run("规则自检", TestScanSQL_KeywordLexing)

	files, err := filepath.Glob(filepath.Join("migrations", "*.sql"))
	if err != nil {
		t.Fatalf("list migrations: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no migration files found; 路径变了要同步改这里")
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		// 判定逻辑只在 dropIndexViolations / scanSQL 一处：
		// 词法扫描的样例（TestScanSQL_KeywordLexing）与真实迁移扫描共用同一份实现，
		// 否则「样例守着另一份逻辑、真实规则坏了却没人发现」（实测踩过）。
		for _, v := range dropIndexViolations(string(raw)) {
			if v.Violation {
				t.Errorf("%s: 顶格的 DROP INDEX 会让索引每次启动都重建；"+
					"请包进 IF 判断（先看 pg_get_indexdef 的形状）再重建：\n%s",
					filepath.Base(f), v.Stmt)
			}
		}
	}
}

// 定时执行的迁移必须真的建出两列与索引。
//
// 变异哨兵：删掉 0027 里的 scheduled_fired_at 列、或删掉
// idx_change_ticket_scheduled 索引 → 本用例红。
//
// 为什么需要（实测）：这两样都是「静默失效」型缺陷。列没了，
// scheduled_fired_at 的条件更新直接 SQL 报错（还好，会立刻炸）；
// 索引没了则完全不报错，只是 DueScheduled / MissedScheduled 每 30 秒
// 全表扫一遍——小数据量下永远发现不了，直到表变大。
// 之前的 `go test ./internal/db/` 对这两处删除全绿。
func TestMigrate_ScheduleColumnsAndIndexExist(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("migrations", "0027_change_ticket_schedule.sql"))
	if err != nil {
		t.Fatalf("read 0027 migration: %v", err)
	}
	sql := string(raw)
	// 用 IF NOT EXISTS 形态断言：迁移无版本表、每次启动重跑全部，
	// 不带 IF NOT EXISTS 会在第二次启动时报错。
	for _, want := range []string{
		"ADD COLUMN IF NOT EXISTS scheduled_at TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS scheduled_fired_at TIMESTAMPTZ",
		"CREATE INDEX IF NOT EXISTS idx_change_ticket_scheduled",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("0027 迁移缺少 %q：定时执行依赖它，缺了会静默失效", want)
		}
	}
}

// scheduled_fired_at 的列注释必须说清它承载两种结论。
//
// 0027 的注释只写了「平台认领的时刻」，但 MarkScheduleMissed 也写这一列
// （写哨兵 scheduled_at + 24h + 1 秒）。查库的人按旧注释理解，会把漏跑单
// 读成「正在执行」，于是白等一个不会来的执行结果。
//
// 迁移只增不改，0027 已在生产执行过，所以由 0028 单独覆盖注释。
//
// 变异哨兵：删掉 0028 文件、或把它的 COMMENT 改回「平台认领的时刻」
// → 本用例红。
func TestMigrate_ScheduleFiredAtCommentExplainsBothMeanings(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("migrations", "0028_schedule_fired_at_comment.sql"))
	if err != nil {
		t.Fatalf("read 0028 migration: %v", err)
	}
	sql := string(raw)
	// 幂等形态：迁移无版本表、每次启动重跑全部。
	for _, want := range []string{
		"COMMENT ON COLUMN change_ticket.scheduled_fired_at IS",
		"认领",
		"漏跑",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("0028 迁移缺少 %q：漏跑单会被读成「正在执行」", want)
		}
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

// sqlToken 是词法扫描吐出的一枚标记。
//
// 不走「先把字符串正文换成空格、再按分号切、再统计关键字」那条路：
// 那条路每一环都在猜结构，一轮复核补一个洞，下一轮又冒新的
// （dollar 标签被吃 → 块认不出；END 被吃 → 收块永不命中；END 被多算 →
// depth 提前归零；`--` 注释不认 → 整段被当字符串吞掉；`DROP  INDEX`
// 双空格 → 认不出）。改成单遍扫描：注释、字符串、dollar-quote 与关键字
// **在同一处**判定，没有「剥出来的中间态」可以被误解。
type sqlToken struct {
	kind string // 目前只有 "drop_index"（块外无条件删除）
	pos  int    // 原文偏移，报告违规时用来截取上下文
}

// isWordByte 判断 c 是否属于标识符/关键字（含 $，因为它可以是词的一部分）。
func isWordByte(c byte) bool {
	return c == '_' || c == '$' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9')
}

// nextWord 从 i 起跳过空白与注释，读下一个词；读不到返回 ok=false。
func nextWord(src string, i int) (string, bool) {
	i = skipSpaceAndComments(src, i)
	if i >= len(src) || !isWordByte(src[i]) {
		return "", false
	}
	j := i
	for j < len(src) && isWordByte(src[j]) {
		j++
	}
	return src[i:j], true
}

// skipSpaceAndComments 跳过空白、`--` 行注释与 `/* */` 块注释（可嵌套）。
// 关键字之间夹注释是合法的（`END /*c*/ $$`），不跳就会误判成「不是收块」。
func skipSpaceAndComments(src string, i int) int {
	for i < len(src) {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}
		if c == '-' && i+1 < len(src) && src[i+1] == '-' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			nest := 1
			i += 2
			for i < len(src) && nest > 0 {
				switch {
				case strings.HasPrefix(src[i:], "/*"):
					nest++
					i += 2
				case strings.HasPrefix(src[i:], "*/"):
					nest--
					i += 2
				default:
					i++
				}
			}
			continue
		}
		break
	}
	return i
}

// skipString 跳过从 i 处（必须指向开头的单引号）开始的一段字符串。
//
// 转义规则按 PostgreSQL：
//   - 两个连续单引号是同一个串里的转义（所有串都认）；
//   - 反斜杠转义**只在 E 前缀串里**认（`E'a\'b'` 是一个串）。
//
// 认 E 前缀是为了**贴合 PG 词法**，不是为了修某一条具体漏报：
// 未闭合兜底（见函数末尾 return start+1）已经让「认不认反斜杠」在现有
// 样例上不产生判定差异。留着它是因为一旦将来兜底策略再变（比如又改回
// 「未闭合就吞到文件尾」），不认 E 串就会立刻变成漏报——第 10 轮复核 M1
// 就是在旧版兜底（return len(src)）下实测漏报的。
//
// 方向说明：多跳 = 把真语句当数据吞掉 = **漏报**；把数据当语句 = 误报
// 合法迁移 = 服务起不来。结论是一律按 PG 词法**精确**判：既不多也不漏，
// 再由兜底保证「精确判不了的时候往能报的方向倒」。
func skipString(src string, i int) int {
	// 判断是不是 E 前缀串：i 前的 E/e 且再前一个字符不是标识符字符
	// （否则 `SELECT 1 AS me'x'` 里的 e 会被误认）。
	backslashEscapes := false
	if i > 0 && (src[i-1] == 'e' || src[i-1] == 'E') {
		if i-1 == 0 || !isWordByte(src[i-2]) {
			backslashEscapes = true
		}
	}
	start := i
	i++
	for i < len(src) {
		c := src[i]
		if backslashEscapes && c == '\\' {
			i += 2
			continue
		}
		if c == '\'' {
			if i+1 < len(src) && src[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	// 未闭合：只跳过开引号本身。
	//
	// 直接把余下全部当字符串会让整份文件「失明」——后面哪怕躺着一条
	// 顶格 `DROP INDEX` 也报不出来。未闭合引号说明这份脚本本身就有语法错
	// （PG 会直接拒绝执行），但守卫的职责是先把「文件里有无条件重建索引」
	// 这件事说清楚，而不是跟着这份错误 SQL 一起放弃。
	return start + 1
}

// skipDollarQuote 跳过从 i 处（指向标签起始的 $）开始的整个 dollar-quote。
//
// **正文里什么都不跳**：PG 的 dollar-quote 内部是纯文本，到下一个逐字符
// 相同的 `$tag$` 为止。里面的 `'`、`--`、`/* */`、`$$` 全是普通字符，
// 没有转义语义。
//
// 这一点在第 10 轮复核里踩过（H2）：这里原来先 skipString / 跳注释，
// 于是 `EXECUTE $q$ SELECT 'ok $q$` 里的 `'` 会把后面的 `$q$` 一起吞掉，
// 整个文件余下内容被跳过，块外的 DROP INDEX 全部漏报。
// 内层 dollar-quote 也不在这里单独处理——`$a$ ... $b$ ... $b$ ... $a$`
// 靠「找下一个相同的 $tag$」自然配对，无需递归。
//
// 返回：标签之后的偏移、是否找到闭合标签。
// ## 一个已知的简化：正文里出现**另一个**标签会改变闭合位置
//
// 这里用裸 `strings.Index` 找下一个逐字符相同的 tag，**正文里的注释与字符串
// 不参与切层**。PG 也是这样——dollar-quote 正文是纯文本，里面的 `--` / `/*`
// 没有语义，所以「下一处同名 tag 就是闭合」本身是对的。
//
// 会改变闭合位置的是这种写法：**外层标签在正文里又出现一次**
// （`DO $a$ … $a$ … END $a$`）。按 PG 词法第一个同名标签就是闭合点，
// 于是后面的 `END $a$` 落在块外——判定结果与「人以为的块范围」不同，
// 但**与数据库一致**，所以不改。
//
// 会漏报的是这种：同一段里出现**成对的** `$b$ … $b$`。
// 机理是这两个 `$b$` 被当成一个完整的 dollar-quote 值、中间整段跳过，
// **与 DO 块无关**——单独写 `SELECT $b$ DROP INDEX x $b$;` 同样是 0。
// 与 PG 一致（那里它就是被引用的字符串值），但站在「守卫要报出
// 破坏性语句」的角度是漏报。
//
// **只出现一个 `$b$`（不成对）则无害**：它配不上闭合标签，按未闭合兜底
// 只跳过标签本身，后面的语句照扫，判定为 1（实测）。
//
// 这条已知限制不影响真实迁移：当前全部迁移文件零违规，DROP INDEX 全在 DO 块内。
// （不写死文件数——它随新增迁移变化，写死了必然过期。）
//
// 记在这里是为了：谁后来看到「成对 $b$ 被吞」，知道那是**已知的**、
// 与 PG 一致的行为，而不是新引入的 bug。
func skipDollarQuote(src string, i int) (int, bool) {
	tag := dollarTagAt(src, i)
	if tag == "" {
		return i, false
	}
	body := i + len(tag)
	if k := strings.Index(src[body:], tag); k >= 0 {
		return body + k + len(tag), true
	}
	// 未闭合：只跳过标签本身，让调用方继续往后扫，而不是吞掉整个文件
	// （否则 `DO $$ BEGIN` 少一个收标签时，后面所有 DROP INDEX 都不报了）。
	return body, false
}

// scanSQL 扫描整份 SQL，只关心一件事：**块外**的无条件 `DROP INDEX`。
//
// 词法按 PostgreSQL 处理：`--` 行注释、`/* */`（可嵌套）、`'...'`（含 E 前缀串）、
// `$tag$ ... $tag$`；其余按词扫描并用词边界判关键字，所以 `WEEKEND` / `APPEND` /
// `TODO $$` 这类「长得像」的写法不会被误当成结构。
//
// ## 为什么不需要追踪 END
//
// 块边界**只由 `$tag$` 决定**：`DO` 后面跟一个 dollar-quote，正文到下一个
// 同名标签为止，这中间的所有内容都是块内。END 在这里没有任何结构意义
// （`END` 只是在正文文本里出现过的一个词）。
//
// 早先的实现把「正文里有没有裸 END」当收块信号，于是必须区分
// `END IF` / `END CASE` / `END LOOP`、必须处理嵌套 DO 的开合、必须配平
// 嵌套层级——每一处都在猜，一轮复核补一个洞（第 10 轮 H1 就是「内层块只记开块
// 不记收块，层级计数永久 +1，后面所有顶格 DROP INDEX 静默放行」）。
// 现在只要「DO 后面那个 dollar-quote 整段跳过」，块内外自然分明：
// 实现里既没有层级计数，也没有递归，`sqlToken` 只有 drop_index 一种。
//
// ## 唯一的取舍：末尾的块
//
// `DO $$ BEGIN` 少了收标签时，正文延伸到文件尾——这段确实无从判断。
// 这里**不**把它当块内：只跳过开标签本身，其余按块外继续扫。
// 理由：把整份文件当块内 = 后面哪怕躺着一条顶格 DROP INDEX 也报不出来；
// 而少一个标签的脚本 PG 会直接语法错，压根跑不起来，误报的代价远小于漏报
// 一个真实存在的破坏性语句。
func scanSQL(src string) []sqlToken {
	var out []sqlToken
	i := 0
	for i < len(src) {
		c := src[i]
		if c == '-' && i+1 < len(src) && src[i+1] == '-' {
			i = skipSpaceAndComments(src, i)
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			i = skipSpaceAndComments(src, i)
			continue
		}
		if c == '\'' {
			i = skipString(src, i)
			continue
		}
		if !isWordByte(c) {
			i++
			continue
		}
		j := i
		for j < len(src) && isWordByte(src[j]) {
			j++
		}
		switch strings.ToUpper(src[i:j]) {
		case "DROP":
			// `DROP  INDEX` / `DROP\nINDEX` / `DROP /*c*/ INDEX` 都要认出来。
			if nw, ok := nextWord(src, j); ok && strings.EqualFold(nw, "INDEX") {
				out = append(out, sqlToken{kind: "drop_index", pos: i})
			}
		case "DO":
			// 这个分支**只为「缺闭合」兜底**，闭合路径与 default 完全等价
			// （$tag$ 落到 default 也是整段跳过）。两处都写，是为了让
			// 「撞上 DO 就走这里」这件事显式可见，而不依赖 default 的兜底顺序。
			//
			// 区分力全在缺闭合那半条：`DO $$ BEGIN` 少了收标签时到这里把
			// 开标签本身跳掉，后面按块外继续扫。删掉整个分支则这类输入
			// 退回 default、行为相同。
			//
			// **只有「吞到文件尾」这一种改法会让测试变红**（`i = len(src)`）。
			// 改成别的**前进**写法（比如只 `i = k`）都不会——两种写法都能让
			// 后面的 DROP INDEX 重新落在块外，结果一样。这不是覆盖不足，
			// 是这类兜底天然只对「往后退」敏感（第 12 轮复核 Low）。
			k := skipSpaceAndComments(src, j)
			if k < len(src) && src[k] == '$' && isDollarQuoteStart(src, k) {
				if tag := dollarTagAt(src, k); tag != "" {
					if stop, closed := skipDollarQuote(src, k); closed {
						i = stop
						continue
					}
					// 没闭合：只跳过开标签本身，后面按块外继续扫（见函数注释）。
					i = k + len(tag)
					continue
				}
			}
		default:
			// 不在 DO 里的 dollar-quote 是普通值：整段跳过，里面什么都不算。
			// 配不上闭合标签时不吞（否则同名标签在正文里出现一次就会
			// 把余下内容全带走）。
			if c == '$' && isDollarQuoteStart(src, i) {
				if tag := dollarTagAt(src, i); tag != "" {
					if stop, closed := skipDollarQuote(src, i); closed {
						i = stop
						continue
					}
				}
			}
		}
		i = j
	}
	return out
}

// dollarTagAt 返回从 i 开始的 dollar-quote 标签（含首尾的 $），不是标签则返回空。
// 标签文法：$ [A-Za-z_\200-\377][A-Za-z_\200-\3770-9]* $ 或 $$ 。
//
// 首字符**不能是数字**：`$1$` 在 PG 里是「第 1 个参数占位符」，不是标签。
// 把它当标签会认出一个假的美元引用段，把后面的内容整段吞掉（第 11 轮复核 M2）。
// 非 ASCII 字节（≥0x80）在 PG 里算标识符字符，所以允许——但那只是「不误判为
// 标签起点」，中文标签本身也不合法，两者都会走到「配不上就整段不吞」的兜底。
func dollarTagAt(src string, i int) string {
	if i >= len(src) || src[i] != '$' {
		return ""
	}
	j := i + 1
	for j < len(src) {
		c := src[j]
		if c == '$' {
			if j == i+1 {
				return "$$"
			}
			return src[i : j+1]
		}
		if j == i+1 {
			// 首字符：字母 / 下划线 / 非 ASCII；数字与其它一律不是标签。
			if !(c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80) {
				return ""
			}
		} else if !(c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c >= 0x80) {
			return ""
		}
		j++
	}
	return ""
}

// isDollarQuoteStart 判断 i 处的 $ 是否可能开启 dollar-quote：
// 前一个字符不能是标识符字符或另一个 $（那样它是标识符的一部分）。
//
// 标识符字符要按**字节**判，非 ASCII（≥0x80）也算：PG 里 `中文` 是合法标识符，
// `中$q$` 整体就是一个标识符，不该被切开当标签起点（第 11 轮复核 M3）。
//
// 这次判断的方向容易写反，说清楚：`p >= 0x80` 表示「前一个字节是中文字符的一部分，
// 所以这里的 $ **不是**标签起点」——加进去是为了**少认标签**。
// 若把 ≥0x80 当成普通分隔符（即去掉这一项），`中$q$` 里的 `$q$` 就会被当成
// 标签起点，于是后面那个 `$q$` 成了闭合标签，中间整段被当成引用正文吞掉：
// `SELECT 中$q$ DROP INDEX x $q$;` 从 1 变 0（漏报，实测）。
//
// 注意头注释里那个 `SELECT 中$q$…$q$` 的写法两态都判 1，验证不了这件事——
// 能验证的形态必须让「误认标签」产生吞语句的后果，见
// 「中文紧贴 $q$ 不算标签起点，夹在中间的 DROP INDEX 必须报」那条样例。
func isDollarQuoteStart(src string, i int) bool {
	if i == 0 {
		return true
	}
	p := src[i-1]
	isIdent := p == '_' || p == '$' || (p >= 'a' && p <= 'z') ||
		(p >= 'A' && p <= 'Z') || (p >= '0' && p <= '9') || p >= 0x80
	return !isIdent
}

// scanSQL 的词法单元校验：这几条样例覆盖「该报的报、该放行的放行」。
// 依赖真实迁移文件的话，规则松了也不会有人发现（现状恰好没有反例）。
//
// 名字不再是 StripSQLStringBodies：那个函数已经在第 9 轮复核后删掉了
// （它那条路一轮补一个洞）。现在判定的唯一入口是 scanSQL。
//
// ## 样例分两类，别混着看
//
// **变异哨兵**：改坏对应实现后**会变红**。写新规则时优先补这类——
// 没有哨兵的规则等于没人守。纯等价样例在复核里会被判「空转」。
//
// **回归保护**：锁的是「某段历史逻辑删掉之后，判定结果不许变」。这类
// 样例变异不红是**正常的**（对应实现已不存在，无从变异），但它们仍然
// 挡住「将来有人把 dollar-quote 改回按 END 收块」这一类回归。例如
// END IF / END CASE / END LOOP 那几条：块边界早已只由 $tag$ 决定，它们
// 锁的是「这些词不能冒充收块」这个结果，不是某一行的实现。
func TestScanSQL_KeywordLexing(t *testing.T) {
	cases := []struct {
		name     string
		sql      string
		wantViol bool
	}{
		// ---- 字符串与注释里的字样不算 ----
		{"字符串常量里的 DROP INDEX 不算", `SELECT 'DROP INDEX x'`, false},
		{"行注释里的 DROP INDEX 不算", "-- DROP INDEX x\nSELECT 1", false},
		{"块注释里的 DROP INDEX 不算", "/* DROP INDEX x */\nSELECT 1", false},
		{"注释里的 DO $$ 不能吞掉后面的真语句",
			"CREATE TABLE t (a int); -- DO $$ x\nDROP INDEX x;", true},
		{"块注释里的 DO $$ 同理",
			"CREATE TABLE t (a int); /* DO $$ x */ DROP INDEX x;", true},
		// PG 的块注释**可嵌套**。下面第一条若不认嵌套，内层 `*/` 会提前收掉
		// 外层注释，于是 `DROP INDEX x */` 被当成块外语句 → 误报 1；
		// 认嵌套则是 0（外层一直开到文件尾）。第二条是嵌套正常收尾的对照。
		{"嵌套块注释里的 DROP INDEX 不算",
			"/* /* */ DROP INDEX x */ SELECT 1", false},
		{"嵌套块注释正常收尾后的真语句要报",
			"/* /* */ */ DROP INDEX x", true},

		// ---- 真正的语句必须报 ----
		{"真语句必须报", `DROP INDEX x`, true},
		{"双空格的 DROP  INDEX 也要报", `DROP  INDEX x`, true},
		{"换行的 DROP\\nINDEX 也要报", "DROP\nINDEX x", true},
		{"制表符的 DROP\\tINDEX 也要报", "DROP\tINDEX x", true},
		{"夹块注释的 DROP /*c*/ INDEX 也要报", `DROP /*c*/ INDEX x`, true},
		{"小写 drop index 也要报", `drop index x`, true},

		// ---- 块内放行 ----
		{"块内的 DROP INDEX 放行",
			`DO $$ BEGIN DROP INDEX x; END $$;`, false},
		{"块内 EXECUTE 字符串里的 DROP INDEX 放行",
			`DO $$ BEGIN EXECUTE 'DROP INDEX x'; END $$;`, false},
		{"块内 EXECUTE $q$ 里的 DROP INDEX 放行",
			`DO $$ BEGIN EXECUTE $q$DROP INDEX x$q$; END $$;`, false},
		{"块内 RAISE NOTICE 字符串里的 DROP INDEX 放行",
			`DO $dw$ BEGIN RAISE NOTICE 'DROP INDEX hidden'; END $dw$`, false},

		// ---- 块没了就得报 ----
		{"块外的真语句必须报",
			`DO $$ BEGIN END $$; DROP INDEX x`, true},
		{"块跨句之后仍要报",
			"DO $$\nBEGIN\n  PERFORM 1;\nEND\n$$;\nDROP INDEX x;", true},
		{"相邻两个块之后的裸 DROP 要报",
			`DO $a$ BEGIN PERFORM 1; END $a$; DO $$ BEGIN PERFORM 2; END $$; DROP INDEX x;`, true},
		{"跨句关块不会误报（END $$ 单独成句）",
			"DO $$\nBEGIN\n  PERFORM 1;\nEND\n$$;", false},

		// ---- 「长得像」的写法不能被当成结构 ----
		//
		// **这一整组（含 END IF / END CASE / END LOOP、多层 END IF、END 与标签
		// 之间夹注释、END$$ 紧贴）都是回归保护，不是变异哨兵。**
		// 块边界只由 $tag$ 决定，这些样例的正文里没有 `$`，走的是 default
		// 的「整段跳过」，END / END IF 在实现里没有任何结构意义——
		// 没有任何一行代码可以改坏使它们变红（第 12 轮复核实测：
		// 把 END 相关的一切删干净，这几条照样绿）。
		// 它们守的是**将来**：谁要是把「按 END 收块」那套加回来，
		// 这几条会立刻变红。别因为「变异不红」把它们当空转删掉。
		{"WEEKEND / APPEND 不能影响块的开合",
			"DO $$ BEGIN EXECUTE 'WEEKEND APPEND'; END $$;\nDROP INDEX x", true},
		{"TODO $$ 不是开块",
			`SELECT TODO $$x$$; DROP INDEX y`, true},
		{"块内字符串 END 不能冒充收块",
			`DO $$ BEGIN PERFORM 'END'; END $$; DROP INDEX x;`, true},
		{"块内 $q$ 里的 END 不能冒充收块",
			`DO $$ BEGIN EXECUTE $q$SELECT 'END'$q$; END $$; DROP INDEX x;`, true},
		{"END CASE / END IF / END LOOP 不收块",
			`DO $$ BEGIN CASE WHEN true THEN NULL; END CASE; IF true THEN NULL; END IF; LOOP EXIT; END LOOP; END $$; DROP INDEX x;`, true},
		{"多层 END IF 时块外的 DROP 仍要报",
			"DO $$\nBEGIN\n  IF EXISTS (SELECT 1) THEN\n    IF EXISTS (SELECT 2) THEN\n      PERFORM 1;\n    END IF;\n  END IF;\nEND $$;\nDROP INDEX x;", true},
		{"END 与标签之间夹注释也算收块",
			"DO $$\nBEGIN\n  PERFORM 1;\nEND /*c*/ $$;\nDROP INDEX x;", true},
		{"END$$ 紧贴标签也算收块",
			"DO $$\nBEGIN\n  PERFORM 1;\nEND$$;\nDROP INDEX x;", true},

		// ---- 嵌套 dollar-quote ----
		{"两层嵌套后块仍正确闭合",
			`DO $$ BEGIN EXECUTE $a$ PERFORM 1; $a$; END $$; DROP INDEX x;`, true},
		{"三层嵌套后块仍正确闭合",
			`DO $$ BEGIN EXECUTE $a$ EXECUTE $b$ PERFORM 1; $b$; $a$; END $$; DROP INDEX x;`, true},
		// dollar-quote 正文是纯文本，`$$` 进来就是闭合标签。所以下面这条
		// SQL 在 PG 里本身是语法错的（块被提前闭合，后面的 END $$ 无主）。
		// 判「违规」是对的：一个起不来的脚本同时还躺着一条裸 DROP INDEX。
		// 想验证「正文里的 $$ 只是文本」，得换个标签写（见下一条）。
		{"$$ 正文里的同名标签就是闭合标签",
			`DO $$ BEGIN PERFORM 'has $$ inside'; END $$; DROP INDEX x;`, true},
		{"标签不是 $$ 时，正文里的 $$ 只是普通文本",
			`DO $tag$ BEGIN PERFORM 'has $$ inside'; END $tag$; DROP INDEX x;`, true},

		// ---- 嵌套 DO 块（第 10 轮 H1）----
		//
		// 早先的实现靠「正文里有没有裸 END」判收块，内层 DO 的 END 被当成
		// 内层字符串而拦掉，于是内层块只记开块、不记收块，层级计数永久 +1，
		// 之后所有块外 DROP INDEX 静默放行。
		// 现在块边界只由 $tag$ 决定，DO 后面那个 dollar-quote 整段跳过，
		// 嵌套层数不参与判定。
		{"嵌套 DO 之后块外的 DROP 要报",
			`DO $o$ DO $i$ BEGIN PERFORM 1; END $i$; END $o$; DROP INDEX x;`, true},
		{"嵌套 DO（内层也用 $$ 标签）之后要报",
			`DO $$ BEGIN DO $i$ BEGIN END $i$; END $$; DROP INDEX x;`, true},
		{"小写嵌套 do 之后要报",
			"do $$ BEGIN do $i$ BEGIN END $i$; END $$; DROP INDEX x;", true},
		{"嵌套 DO 且 DROP 在内层块里则放行",
			`DO $o$ BEGIN DO $i$ BEGIN DROP INDEX x; END $i$; END $o$;`, false},
		{"内层块结束后外层块仍未结束时，其间顶格 DROP 放行",
			`DO $o$ BEGIN DO $i$ BEGIN PERFORM 1; END $i$; DROP INDEX x; END $o$;`, false},

		// ---- dollar-quote 正文是纯文本（第 10 轮 H2）----
		//
		// 正文里的单引号没有转义语义，不能拿 skipString 去吞后面的闭合标签。
		{"$q$ 正文含奇数个单引号",
			`DO $$ EXECUTE $q$ SELECT 'ok $q$; END $$; DROP INDEX x;`, true},
		{"$q$ 正文含成对单引号",
			`DO $$ EXECUTE $q$ SELECT 'a' ; $q$; END $$; DROP INDEX x;`, true},
		{"$q$ 正文含两个连续单引号",
			`DO $$ EXECUTE $q$ SELECT 'it''s' ; $q$; END $$; DROP INDEX x;`, true},

		// ---- E 前缀串的反斜杠转义（第 10 轮 M1）----
		//
		// 这几条在修复**之前**是漏报的（当时未闭合串会一路吞到文件尾）。
		// 现在有了「未闭合只跳过开引号」的兜底，判定结果不再依赖是否认
		// E 反斜杠——所以它们锁的是**结果**，不是某一行实现。
		{"E 前缀串里的反斜杠转义单引号",
			`DO $$ BEGIN PERFORM E'a\'b'; END $$; DROP INDEX x;`, true},
		{"E 前缀串里的反斜杠转义换行",
			`DO $$ BEGIN PERFORM E'a\nb'; END $$; DROP INDEX x;`, true},
		// 下面两条是 E 前缀判定的**双向哨兵**，形态要带尾随串才有效：
		// 只写 `E'a\'b'; DROP INDEX x` 时，无论认不认反斜杠，那个 DROP 都
		// 碰巧落在块外（未闭合兜底只跳过开引号，后面照扫），判断不出差别。
		// 加上 `; SELECT 'z'` 之后，「误吞」才能真的跨过 DROP 撞上闭合引号：
		//   - 变异成「E 前缀不认反斜杠」→ 0（漏报）
		//   - 变异成「非 E 也认反斜杠」 → 下面第 4 条从 0 变 1（误报）
		{"E 前缀必须认反斜杠，否则会漏掉后面的 DROP",
			`SELECT E'a\'b'; DROP INDEX x; SELECT 'z'`, true},
		{"非 E 前缀串不认反斜杠转义",
			`SELECT 'a\'b'; DROP INDEX x; SELECT 'z'`, false},

		// ---- 未闭合的串 / 标签不能让守卫失明（第 10 轮 M2）----
		{"未闭合的单引号之后仍要报",
			"SELECT 'a;\nDROP INDEX x;", true},
		{"未闭合的 dollar-quote 值之后仍要报",
			"SELECT $q$ abc;\nDROP INDEX x;", true},
		// 下面四条是 **DO 分支自己的哨兵**：它锁的是「DO 块缺收标签时不能把
		// 余下内容整体当块内」。把 `i = k + len(tag)` 改成吞到文件尾，
		// 四条都会变成 0（实测）。
		//
		// ⚠ 但它们**不是**「缺闭合兜底」的唯一区分力（第 15 轮复核 M4）：
		// default 分支对未闭合 dollar-quote 干的是同一件事（只跳过标签本身），
		// 而四条输入的兜底会落到 default。实测：把 DO 分支整条改名成永不命中
		// （`case "DO_NOT_A_KEYWORD"`）→ 这四条照样是 1、包全绿。
		//
		// 也就是说：**删掉 DO 分支行为不变**（闭合路径也与 default 等价，
		// 实跑变异「DO 分支永不命中」时全绿）。它剩下的独立价值**很窄**，
		// 只有一处：缺闭合那半条**往后退**（`i = k + len(tag)` 改成
		// `i = len(src)`）时这四条会红。别指望更多——
		// 闭合路径那半条（`i = stop` 写成 `i = stop + 1`）实测不红，
		// 因为它落在 `;` 上、后面的 DROP INDEX 照样报得出来（第 16 轮复核 M1）。
		//
		// 守住 default 那一半兜底的是上面那条
		// 「未闭合的 dollar-quote 值之后仍要报」，以及 `$q$` 正文含引号的三条
		// （「普通值 $q$ 里的 DROP INDEX 不算」那组，同组样例在 default 的跳过
		// 逻辑被改坏时会一起变红）。要简化时先看这些，别以为删了
		// DO 分支还有四条在守——它们一起失效。
		{"DO 块缺收标签之后仍要报",
			"DO $$ BEGIN PERFORM 1;\nDROP INDEX x;", true},
		{"DO 块只有开头的缺标签形态",
			"DO $$ BEGIN\nDROP INDEX x;", true},
		{"DO 块用命名标签时缺收标签仍要报",
			"DO $q$ BEGIN SELECT 'a';\nDROP INDEX x;", true},
		{"DO 后夹注释再缺收标签仍要报",
			"DO /*c*/ $$ BEGIN PERFORM 1;\nDROP INDEX x;", true},

		// ---- 数字开头的 $1$ 不是 dollar-quote 标签（第 11 轮复核 M2）----
		//
		// PG 里 `$1` 是参数占位符，`$1$` 不是标签。早先的 dollarTagAt 认它，
		// 于是 `DO $1$ … $1$` 被当成一整块吞掉，后面真正的 DROP INDEX 漏报。
		// 这条是唯一有区分力的形态：两个 `$1$` 中间恰好夹着裸 DROP INDEX。
		// 把 `$1$` 当标签会认出「$1$ DROP INDEX x $1$」一整段并吞掉 → 0；
		// 正确拒绝数字开头后是 1（实测两态）。
		// ---- 已知限制：正文里成对的另一个标签会把中间整段当正文（不改）----
		//
		// `$b$ … $b$` 在 PG 眼里就是一个完整的美元引用值，跳过它**与数据库
		// 一致**；站在「守卫要报出块外破坏性语句」的角度则是漏报。
		// 真实迁移里没有这种写法（当前全部迁移文件零违规，数量不写死），所以选择与 PG 对齐、
		// 而不是为它加一层「正文里还要再切一遍注释/字符串」的复杂度。
		//
		// 这两条写下来是为了让「成对 $b$ 被吞」变成**有记录的已知行为**：
		// 将来谁发现了，看到用例名就知道不用当新 bug 查。
		{"【已知限制】成对的 $b$ 被当成一个值，中间的真语句不报",
			`SELECT $b$ DROP INDEX x $b$;`, false},
		{"【已知限制】DO 块里成对的 $b$ 同理",
			`DO $a$ BEGIN $b$ DROP INDEX x $b$; END $a$;`, false},
		// 对照：只出现一个 $b$（不成对）时配不上闭合标签，按未闭合兜底
		// 只跳过标签本身，后面的语句照扫。
		{"只出现一个别的标签不影响后续语句",
			`DO $a$ BEGIN $b$ PERFORM 1; END $a$; DROP INDEX x;`, true},

		{"$1$ 不是标签，夹在它中间的 DROP INDEX 必须报",
			`SELECT $1$ DROP INDEX x $1$; SELECT 1`, true},
		// 下面两条是**等价样例**：`$1$abc$1$` / `DO $1$ … $1$` 即使误认 `$1$`
		// 为标签，跳过去也不影响后面那条真语句的判定，变异不红。
		// 留着是为了锁「不会被误当块吞掉整份文件」这个更弱但更常见的性质。
		{"DO 后跟 $1$ 不算标签，块外的 DROP 仍要报",
			`DO $1$ BEGIN END $1$; DROP INDEX x`, true},
		{"$1$ 不算标签，后面的真语句必须报",
			`SELECT $1$abc$1$; DROP INDEX x`, true},
		{"正常标签仍要认（对照）",
			`DO $a1$ BEGIN END $a1$; DROP INDEX x`, true},
		// 标签**后续**字符可以是数字（`$a1$` 合法）。把数字从标签字符里
		// 排除掉，`$a1$` 不再被认成标签 → 块不被跳过 → 块内 DROP 被误报。
		// 这条锁的就是那个方向（实测：变异后 0 → 1）。
		{"标签含数字的 $a1$ 要认，块内的 DROP 放行",
			`DO $a1$ BEGIN DROP INDEX x; END $a1$;`, false},

		// ---- 非 ASCII 是标识符字符（第 11 轮复核 M3）----
		//
		// `中$q$` 在 PG 里是一个标识符，不是「标识符 + 标签」。把它切开会让
		// 后面那个 $q$ 被当成闭合标签，从而把中间那段整段当引用正文吞掉。
		// 形态必须是「中文紧贴标签 + 中间夹裸语句 + 后面再有同名标签」：
		// 变异掉 0x80 判定后这条从 1 变 0（实测），是唯一有区分力的写法。
		{"中文紧贴 $q$ 不算标签起点，夹在中间的 DROP INDEX 必须报",
			`SELECT 中$q$ DROP INDEX x $q$;`, true},

		// ---- 几个「不该报」的表达式形态 ----
		{"DROP_INDEX 是一个标识符，不是 DROP INDEX", `DROP_INDEX x;`, false},
		{"APPEND 里的 DROP 仍要报", `APPEND DROP INDEX x;`, true},
		{"块内 END IF 之后仍放行",
			`DO $$ BEGIN IF true THEN DROP INDEX x; END IF; END $$;`, false},
		{"块内 END LOOP 之后仍放行",
			`DO $$ BEGIN LOOP EXIT; END LOOP; DROP INDEX x; END $$;`, false},

		// ---- 空/无语句 ----
		// ---- 不在 DO 里的 dollar-quote 是普通值 ----
		//
		// 值里的 `DROP INDEX` 只是文本，不该报。default 分支不做这个跳过，
		// 前两条会从 0 变 1（实测），所以它们是该分支的哨兵。
		{"普通值 $q$ 里的 DROP INDEX 不算",
			`SELECT $q$ DROP INDEX x $q$`, false},
		{"INSERT 值 $q$ 里的 DROP INDEX 不算",
			`INSERT INTO t VALUES ($q$ DROP INDEX x $q$)`, false},

		// ---- 空/无语句 ----
		{"完全没有 DROP INDEX", `CREATE TABLE IF NOT EXISTS t (id BIGSERIAL PRIMARY KEY);`, false},
		{"空文件", ``, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := countViolations(c.sql)
			if (got > 0) != c.wantViol {
				t.Fatalf("违规=%v（%d 条），want 违规=%v\nsql: %s",
					got > 0, got, c.wantViol, c.sql)
			}
		})
	}
}

// countViolations 数 dropIndexViolations 里的违规条数。
func countViolations(sql string) int {
	n := 0
	for _, v := range dropIndexViolations(sql) {
		if v.Violation {
			n++
		}
	}
	return n
}

// dropIndexViolations 是实现「顶格 DROP INDEX」判定的**唯一一份逻辑**。
// TestMigrate_NoUnconditionalDropIndex 用它扫真实迁移，
// TestScanSQL_KeywordLexing 用它跑人工构造的样例。两处共用一份，
// 避免「样例守着另一份逻辑、真实规则坏了却没人发现」。
//
// 返回每条违规语句的 (语句, 是否违规)。
func dropIndexViolations(sql string) []dropIndexFinding {
	// scanSQL 已经只吐出**块外**的 drop_index 标记，所以这里不再需要
	// 事后统计「开块数 / 收块数」那一套——那套统计正是历次漏报的来源
	// （见 sqlToken 的注释）。
	var out []dropIndexFinding
	for _, tk := range scanSQL(sql) {
		if tk.kind != "drop_index" {
			continue
		}
		out = append(out, dropIndexFinding{
			Stmt:      stmtContext(sql, tk.pos),
			Violation: true,
		})
	}
	return out
}

// stmtContext 截出 pos 所在的那条语句，用于报错时给人看。
//
// **只按分号切，不按换行切**：`DROP\nINDEX x` 这种跨行写法按行切只剩
// 「DROP」，运维拿着这条报错找不到是哪一行（第 10 轮复核 L1）。
func stmtContext(sql string, pos int) string {
	// 两头都夹一下：pos 越界会让后面的 sql[s-1] / sql[e] 直接 panic。
	// 生产路径 pos 来自 scanSQL 的扫描位置，恒在 [0, len) 内；测试或未来
	// 复用时不该因为一个错误的下标把整个守卫打成崩溃（第 11 轮复核 Low4）。
	if pos < 0 {
		pos = 0
	}
	if pos > len(sql) {
		pos = len(sql)
	}
	s := pos
	for s > 0 && sql[s-1] != ';' {
		s--
	}
	e := pos
	for e < len(sql) && sql[e] != ';' {
		e++
	}
	return strings.TrimSpace(sql[s:e])
}

// dropIndexFinding 是 dropIndexViolations 的一条结果。
type dropIndexFinding struct {
	Stmt      string
	Violation bool
}

// TestMigrate_UnionIDIndexNotRebuiltEveryRun 守住 0030 的形状判据不会每次启动都失配。
//
// db.Migrate 没有版本表、每次启动重跑全部脚本：形状判据一旦失配（逐字匹配 btrim
// 参数、列类型从 text 变成 varchar），索引会被无条件 DROP + CREATE，pg_class 的 OID
// 单调增长——而这种重建不报任何错，只会让「每次启动都重建一次索引」成为常态。
//
// 变异哨兵：把 0030 的形状判据改得**永远不成立**（例如把 indrelid 那一条换成
// `FALSE`），这条会红——索引会被每次启动重建一次。
//
// 注意：只删掉 `btrim(...)` 那两条**不会**让它红（判据反而更容易成立，索引不重建）。
// 「形状不对必须重建」是另一条用例 TestMigrate_UnionIDIndexRebuiltWhenShapeWrong。
func TestMigrate_UnionIDIndexNotRebuiltEveryRun(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	read := func() (oid, def string) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`SELECT c.oid::text, pg_get_indexdef(c.oid)
			   FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			  WHERE n.nspname = 'public' AND c.relname = 'idx_app_user_dingtalk_unionid'`,
		).Scan(&oid, &def); err != nil {
			t.Fatalf("read index: %v", err)
		}
		return oid, def
	}
	before, def := read()
	if !strings.Contains(def, "btrim(") || !strings.Contains(def, "dingtalk_unionid") {
		t.Fatalf("索引谓词形状不对（0030 没有生效？）：%s", def)
	}

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	after, _ := read()
	if after != before {
		t.Fatalf("索引被重建了：oid %s -> %s（0030 的形状判据失配）", before, after)
	}
}

// TestMigrate_UnionIDIndexRebuiltWhenShapeWrong 守住 0030 存在的理由：
// **形状不对必须被换成新形状**。
//
// 上一版索引只判 `dingtalk_unionid IS NOT NULL`，空串与纯空白串会被当成一个
// 「已绑定的 unionId」：两个空串不能并存，而读 / 写路径早已把它们当「从未绑定」。
// 判据若判不出「形状不对」，0030 就只是一句空话，而现有用例只守了「不每次重建」。
//
// 变异哨兵：把 0030 的 DO 块整个删掉（或把 NOT(...) 恒置 false），这条会红。
func TestMigrate_UnionIDIndexRebuiltWhenShapeWrong(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	// 造一个 0029 形状的索引：只有 IS NOT NULL，没有 btrim。
	if _, err := pool.Exec(ctx, `DROP INDEX public.idx_app_user_dingtalk_unionid`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`CREATE UNIQUE INDEX idx_app_user_dingtalk_unionid
		   ON public.app_user (dingtalk_unionid)
		 WHERE dingtalk_unionid IS NOT NULL`); err != nil {
		t.Fatalf("create old-shape index: %v", err)
	}

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate over old shape: %v", err)
	}

	var def string
	if err := pool.QueryRow(ctx,
		`SELECT pg_get_indexdef(c.oid)
		   FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = 'public' AND c.relname = 'idx_app_user_dingtalk_unionid'`,
	).Scan(&def); err != nil {
		t.Fatalf("read index: %v", err)
	}
	if !strings.Contains(def, "btrim(dingtalk_unionid, ") &&
		!strings.Contains(def, "btrim((dingtalk_unionid)::text, ") {
		t.Fatalf("旧形状的索引必须被 0030 换成带空白集的 btrim 谓词：%s", def)
	}
}

// TestMigrate_UnionIDIndexRebuiltWhenDefaultBtrim 守住「**默认单参数 btrim** 的旧索引
// 必须被重建」这条独立路径。
//
// 上一版索引写的是 `btrim(dingtalk_unionid) <> ''`：默认 btrim 只裁 ASCII 空格，
// 而 Go 的 strings.TrimSpace 还裁 \t \n \v \f \r 与一串 Unicode 空白。口径不一致时，
// 只含这些字符的 unionId 会在读（Go）与写 / 索引（SQL）之间分叉：
// Go 判「从未绑定」→ 继续 UPDATE → SQL 守卫判「已绑定」→ 命中 0 行 → 永久 500。
//
// 这条与 TestMigrate_UnionIDIndexRebuiltWhenShapeWrong **不能合并**：那条造的是
// 「完全没有 btrim」的形状，把判据里的 `btrim(dingtalk_unionid, ` 放宽成
// `btrim(dingtalk_unionid`（去掉逗号与空格）时它照样绿——只有这条会红。
//
// 变异哨兵：把 0030 判据里的 `btrim(dingtalk_unionid, ` 放宽成 `btrim(dingtalk_unionid`
// （或把整个 DO 块删掉），这条会红。
func TestMigrate_UnionIDIndexRebuiltWhenDefaultBtrim(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	// 造一个「默认单参数 btrim」形状的索引：与目标形状只差第二参数。
	if _, err := pool.Exec(ctx, `DROP INDEX public.idx_app_user_dingtalk_unionid`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`CREATE UNIQUE INDEX idx_app_user_dingtalk_unionid
		   ON public.app_user (dingtalk_unionid)
		 WHERE dingtalk_unionid IS NOT NULL AND btrim(dingtalk_unionid) <> ''`); err != nil {
		t.Fatalf("create default-btrim index: %v", err)
	}

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate over default-btrim shape: %v", err)
	}

	var def string
	if err := pool.QueryRow(ctx,
		`SELECT pg_get_indexdef(c.oid)
		   FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = 'public' AND c.relname = 'idx_app_user_dingtalk_unionid'`,
	).Scan(&def); err != nil {
		t.Fatalf("read index: %v", err)
	}
	// 必须**带第二参数**：只判 `btrim(` 会被默认 btrim 的旧索引骗过去。
	if !strings.Contains(def, "btrim(dingtalk_unionid, ") &&
		!strings.Contains(def, "btrim((dingtalk_unionid)::text, ") {
		t.Fatalf("默认单参数 btrim 的旧索引必须被 0030 重建为带空白集的谓词：%s", def)
	}
}

// 用户姓名列必须真的建出来，且是幂等形态。
//
// 变异哨兵：删掉 0038、或把 `ADD COLUMN IF NOT EXISTS display_name` 写成不带
// IF NOT EXISTS（第二次启动迁移会直接报错）→ 本用例红。
//
// 为什么需要：这一列是纯展示字段，缺了不会让任何接口报错——
// 只会让钉钉建出来的账号在页面上继续显示手机号，而这类「静默失效」
// 靠其它测试永远发现不了。
func TestMigrate_UserDisplayNameColumn(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("migrations", "0038_user_display_name.sql"))
	if err != nil {
		t.Fatalf("read 0038 migration: %v", err)
	}
	sql := string(raw)
	for _, want := range []string{
		"ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT ''",
		"COMMENT ON COLUMN app_user.display_name IS",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("0038 迁移缺少 %q：姓名列缺失或不是幂等形态", want)
		}
	}

	// 下面这段连库探针不是装饰，与上面的文件断言各守一半：
	//   - 文件断言守「脚本写成幂等形态」；
	//   - 库内探针守「这条 DDL 真能跑通、列真的建出来了」。
	// 只做文件断言的话，把 `ADD COLUMN IF NOT EXISTS` 写成一个语法跑不通的
	// 语句（或把表名写错），文件断言照样绿，而 Migrate 会直接报错——
	// 那是启动期失败，比这里红更早，但探针让「列到底在不在」有直接证据。
	pool := testPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_schema='public' AND table_name='app_user' AND column_name='display_name'`,
	).Scan(&n); err != nil {
		t.Fatalf("probe column: %v", err)
	}
	if n != 1 {
		t.Fatalf("app_user.display_name 不存在：迁移跑完仍缺这一列")
	}
}

// app_user.display_name 的**库内**列注释必须以勘误迁移为最终写入者，且说对昵称来源。
//
// 两条断言分工不同：
//   - 文件断言：只守**语句形态**——勘误迁移里确实有一条
//     `COMMENT ON COLUMN app_user.display_name IS`。不查任何语义短语，
//     因为短语挪进 `--` 头注释也能让文件断言绿，而头注释不进 pg_description。
//   - 库内断言：跑完 Migrate 后 col_description 必须含「官方键」「nickName 兜底」
//     「姓名为空时补写」三条。它同时钉住**顺序**：迁移按文件名升序重跑，
//     勘误迁移必须排在 0038 之后才覆盖成功。
//
// 变异哨兵：
//   - 把勘误迁移的 COMMENT 正文里的「官方键」改掉 → 库内断言红（文件断言仍绿，
//     这正是它只守形态的代价，也是刻意的分工）；
//   - 把勘误迁移文件名改成排序在 0038 之前的名字 → 库内三条断言全红。
func TestMigrate_DisplayNameCommentFinalWriterIs0039(t *testing.T) {
	// 按 glob 定位而不是写死 "0039_…"：写死的话，「把文件改名到 0038 之前」
	// 这个变异会先让 os.ReadFile 失败，文件断言先红，库内那条顺序断言
	// 就永远没机会单独变红——而它才是这条用例真正想守的东西。
	files, err := filepath.Glob(filepath.Join("migrations", "*_user_display_name_errata.sql"))
	if err != nil {
		t.Fatalf("glob errata migration: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("找不到 *_user_display_name_errata.sql")
	}
	// 取排序最大的那个：「最终写入者」本来就该是编号最大的那个。
	// 注意这只在「新增的勘误迁移也写 display_name 的 COMMENT」时才省事；
	// 若将来开的是纯注释文件（像 0036/0037 那样），文件断言会因为它不含
	// `COMMENT ON COLUMN app_user.display_name IS` 而红——那时应当改 glob 前缀。
	sort.Strings(files)
	files = files[len(files)-1:]
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("read %s: %v", files[0], err)
	}
	sql := string(raw)
	// 文件断言只守**语句形态**（是不是一条 COMMENT ON COLUMN）。
	// 语义短语一律放到下面的库内断言里去查：扫整份文件的话，把短语从
	// COMMENT 正文挪进 `--` 头注释照样绿，而头注释不会进 pg_description，
	// 库里那条注释的语义就悄悄丢了。
	if !strings.Contains(sql, "COMMENT ON COLUMN app_user.display_name IS") {
		t.Fatal("勘误迁移里没有 COMMENT ON COLUMN app_user.display_name IS")
	}

	pool := testPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var comment string
	if err := pool.QueryRow(ctx,
		`SELECT col_description('public.app_user'::regclass, a.attnum)
		   FROM pg_attribute a
		  WHERE a.attrelid = 'public.app_user'::regclass AND a.attname = 'display_name'`,
	).Scan(&comment); err != nil {
		t.Fatalf("probe column comment: %v", err)
	}
	// 三条语义都必须真的进了库：把勘误迁移改名到 0038 之前，0038 的正文
	// （把来源写成 nickName、且没有补写语义）会后写覆盖，这里全部变红。
	for _, want := range []string{"官方键", "nickName 兜底", "姓名为空时补写"} {
		if !strings.Contains(comment, want) {
			t.Fatalf("库内 display_name 注释缺少 %q（实际 = %q）：0039 没有成为最终写入者（排序在 0038 之前？），或这条语义没写进 COMMENT 正文", want, comment)
		}
	}
}
