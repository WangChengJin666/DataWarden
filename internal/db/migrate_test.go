package db

import (
	"context"
	"os"
	"path/filepath"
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
	kind string // "drop_index"（块外无条件删除）/ "do_open" / "do_close"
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
// 两个连续单引号是同一串里的转义；反斜杠也当转义（PG 只在 E 前缀串里这么算，
// 保守方向是「多跳过一段」→ 顶多多吞一段注释，不会把真语句当字符串——
// 等等，方向反了，见下面注释）。
func skipString(src string, i int) int {
	i++
	for i < len(src) {
		if src[i] == '\'' {
			if i+1 < len(src) && src[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(src)
}

// skipDollarQuote 跳过从 i 处（指向标签起始的 $）开始的整个 dollar-quote。
//
// 找闭合标签时必须**先跳过字符串与注释**：正文里的
// `PERFORM 'has $$ inside'` 中那个 `$$` 不是闭合标签，直接 HasPrefix 会
// 提前截断，把后面的 `END $$` 当成块外内容——块内的 DROP INDEX 就漏报了。
//
// 内层出现**别的标签**时递归跳过：`EXECUTE $q$ ... $q$` 是块内的字符串，
// 但 `$q$` 里可能还有 `$$`，不递归同样会配错。
//
// 返回：标签之后的偏移、内层的标记、内层是否真的闭合。
func skipDollarQuote(src string, i int) (int, []sqlToken, bool) {
	tag := dollarTagAt(src, i)
	if tag == "" {
		return i, nil, false
	}
	body := i + len(tag)
	var inner []sqlToken
	for body < len(src) {
		if src[body] == '\'' {
			body = skipString(src, body)
			continue
		}
		if body+1 < len(src) && src[body] == '-' && src[body+1] == '-' {
			for body < len(src) && src[body] != '\n' {
				body++
			}
			continue
		}
		if body+1 < len(src) && src[body] == '/' && src[body+1] == '*' {
			nest := 1
			body += 2
			for body < len(src) && nest > 0 {
				switch {
				case strings.HasPrefix(src[body:], "/*"):
					nest++
					body += 2
				case strings.HasPrefix(src[body:], "*/"):
					nest--
					body += 2
				default:
					body++
				}
			}
			continue
		}
		if strings.HasPrefix(src[body:], tag) {
			return body + len(tag), inner, true
		}
		if src[body] == '$' && isDollarQuoteStart(src, body) {
			if next := dollarTagAt(src, body); next != "" && next != tag {
				stop, sub, _ := skipDollarQuote(src, body)
				inner = append(inner, sub...)
				body = stop
				continue
			}
		}
		body++
	}
	return len(src), inner, false
}

// dollarKeywords 扫描 dollar-quote 的**正文**，返回其中属于 PL/pgSQL 结构的关键字。
//
// 正文里的 `DROP INDEX` 是数据还是代码，取决于它有没有被这个块包住：
//   - `EXECUTE 'DROP INDEX x'` —— 字符串里的数据，块内执行；
//   - `EXECUTE $q$DROP INDEX x$q$` —— 同样是块内执行。
//
// 两者都受「块内」保护，所以正文里出现的 DROP INDEX 一律不报（深度 > 0），
// 不需要在这里判。这里只找**收块标记**与**更深一层的块**。
//
// 为什么收块标记要从正文里找：`END` 本身就在 `$tag$ ... $tag$` 的正文区间里
// （`DO $$ BEGIN ... END $$` 的正文是 ` BEGIN ... END `）。外层扫描器按
// 「见到 $tag$ 就跳到闭合标签之后」的方式工作，永远看不到正文里的 END，
// 于是必须在这里一并识别。
//
// 返回：正文里是否有收块用 END；正文里出现的开块（DO $tag$）数量。
func dollarKeywords(body string) (hasClose bool, nestedOpens int) {
	// 正文里也可能嵌着别的 dollar-quote（`EXECUTE $q$ ... $q$`），
	// 那一段里的 END 属于内层字符串，不算本块的收块标记。
	//
	// 注意 `$$` 也是合法标签：`'has $$ inside'` 里那个 `$$` 在字符串中，
	// dollarTagAt 会认出它是标签并要求配一个 `$$`，一路找下去会把后面的
	// 「END 」也包进内层区间——于是本块真正的收块被 inInner 拦掉。
	// 所以先跳过字符串与注释再收集内层区间。
	var inner [][2]int
	for i := 0; i < len(body); {
		c := body[i]
		if c == '\'' {
			i = skipString(body, i)
			continue
		}
		if c == '-' && i+1 < len(body) && body[i+1] == '-' {
			for i < len(body) && body[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(body) && body[i+1] == '*' {
			nest := 1
			i += 2
			for i < len(body) && nest > 0 {
				switch {
				case strings.HasPrefix(body[i:], "/*"):
					nest++
					i += 2
				case strings.HasPrefix(body[i:], "*/"):
					nest--
					i += 2
				default:
					i++
				}
			}
			continue
		}
		if c == '$' && isDollarQuoteStart(body, i) {
			if tag := dollarTagAt(body, i); tag != "" {
				stop := len(body)
				if k := strings.Index(body[i+len(tag):], tag); k >= 0 {
					stop = i + len(tag) + k + len(tag)
				}
				inner = append(inner, [2]int{i, stop})
				i = stop
				continue
			}
		}
		i++
	}
	inInner := func(p int) bool {
		for _, s := range inner {
			if p >= s[0] && p < s[1] {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(body); {
		c := body[i]
		if c == '-' && i+1 < len(body) && body[i+1] == '-' {
			for i < len(body) && body[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(body) && body[i+1] == '*' {
			nest := 1
			i += 2
			for i < len(body) && nest > 0 {
				switch {
				case strings.HasPrefix(body[i:], "/*"):
					nest++
					i += 2
				case strings.HasPrefix(body[i:], "*/"):
					nest--
					i += 2
				default:
					i++
				}
			}
			continue
		}
		if c == '\'' {
			i = skipString(body, i)
			continue
		}
		if !isWordByte(c) {
			i++
			continue
		}
		j := i
		for j < len(body) && isWordByte(body[j]) {
			j++
		}
		word := strings.ToUpper(body[i:j])
		if !inInner(i) {
			switch word {
			case "END":
				// 裸 END 才收块：END CASE / END IF / END LOOP 不是。
				if nw, ok := nextWord(body, j); !ok || !isEndClauseWord(nw) {
					hasClose = true
				}
			case "DO":
				k := skipSpaceAndComments(body, j)
				if k < len(body) && body[k] == '$' && isDollarQuoteStart(body, k) &&
					dollarTagAt(body, k) != "" {
					nestedOpens++
				}
			}
		}
		i = j
	}
	return hasClose, nestedOpens
}

// scanSQL 单遍扫描，只关心三件事：块外的无条件 DROP INDEX、DO 块的进出。
//
// 词法按 PostgreSQL 处理：`--` 行注释、`/* */`（可嵌套）、`'...'`、
// `$tag$ ... $tag$`；其余按词扫描并用词边界判关键字，所以
// `WEEKEND` / `APPEND` / `TODO $$` 这类「长得像」的写法不会被误当成结构。
//
// 每个 dollar-quote 只在**两种身份**下被看待：
//   - 紧跟在 `DO` 后面 → 它是一个块，正文交给 dollarKeywords 找进出；
//   - 其他位置（字符串、单个 `$x$...$x$` 值）→ 整体跳过，里面什么都不算。
func scanSQL(src string) []sqlToken {
	var out []sqlToken
	depth := 0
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
		// 不以 DO 开头的 dollar-quote：整段跳过（含内层），里面什么都不算
		if c == '$' && isDollarQuoteStart(src, i) {
			if tag := dollarTagAt(src, i); tag != "" {
				stop, _, _ := skipDollarQuote(src, i)
				i = stop
				continue
			}
		}
		if !isWordByte(c) {
			i++
			continue
		}
		j := i
		for j < len(src) && isWordByte(src[j]) {
			j++
		}
		word := strings.ToUpper(src[i:j])
		switch word {
		case "DROP":
			// `DROP  INDEX` / `DROP\nINDEX` / `DROP /*c*/ INDEX` 都要认出来。
			if nw, ok := nextWord(src, j); ok && strings.EqualFold(nw, "INDEX") && depth == 0 {
				out = append(out, sqlToken{kind: "drop_index", pos: i})
			}
		case "DO":
			k := skipSpaceAndComments(src, j)
			if k < len(src) && src[k] == '$' && isDollarQuoteStart(src, k) {
				if tag := dollarTagAt(src, k); tag != "" {
					stop, _, _ := skipDollarQuote(src, k)
					// 这里要把正文的**内容**交给 dollarKeywords 看：
					// skipDollarQuote 只给了区间，正文得自己截。
					bodyStart := k + len(tag)
					bodyEnd := stop - len(tag)
					if bodyEnd < bodyStart {
						bodyEnd = bodyStart
					}
					hasClose, nestedOpens := dollarKeywords(src[bodyStart:bodyEnd])
					out = append(out, sqlToken{kind: "do_open", pos: i})
					depth++
					if nestedOpens > 0 {
						depth += nestedOpens
					}
					if hasClose && depth > 0 {
						depth--
					}
					i = stop
					continue
				}
			}
		}
		i = j
	}
	return out
}

// isEndClauseWord 判断 END 后面的词是否表示「这是从句的 END 而不是块的 END」。
func isEndClauseWord(w string) bool {
	switch strings.ToUpper(w) {
	case "CASE", "IF", "LOOP":
		return true
	}
	return false
}

// dollarTagAt 返回从 i 开始的 dollar-quote 标签（含首尾的 $），不是标签则返回空。
// 标签文法：$ [A-Za-z_][A-Za-z0-9_]* $ 或 $$ 。
func dollarTagAt(src string, i int) string {
	if i >= len(src) || src[i] != '$' {
		return ""
	}
	j := i + 1
	for j < len(src) {
		c := src[j]
		if c == '$' {
			return src[i : j+1]
		}
		isLetter := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9')
		if !isLetter {
			return ""
		}
		j++
	}
	return ""
}

// isDollarQuoteStart 判断 i 处的 $ 是否可能开启 dollar-quote：
// 前一个字符不能是标识符字符或另一个 $（那样它是标识符的一部分）。
func isDollarQuoteStart(src string, i int) bool {
	if i == 0 {
		return true
	}
	p := src[i-1]
	isIdent := p == '_' || p == '$' || (p >= 'a' && p <= 'z') ||
		(p >= 'A' && p <= 'Z') || (p >= '0' && p <= '9')
	return !isIdent
}

// scanSQL 的词法单元校验：这几条样例覆盖「该报的报、该放行的放行」。
// 依赖真实迁移文件的话，规则松了也不会有人发现（现状恰好没有反例）。
//
// 名字不再是 StripSQLStringBodies：那个函数已经在第 9 轮复核后删掉了
// （它那条路一轮补一个洞）。现在判定的唯一入口是 scanSQL。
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
		{"块内字符串里的 $$ 不打断标签配对",
			`DO $$ BEGIN PERFORM 'has $$ inside'; END $$; DROP INDEX x;`, true},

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
	// scanSQL 已经按块深度只吐出**块外**的 drop_index 标记，
	// 所以这里不再需要 depth / opens / closes 那套事后统计——
	// 那套统计正是历次漏报的来源（见 sqlToken 的注释）。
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

// stmtContext 从 pos 所在语句的开头截到该语句的分号，供报错时显示。
//
// 报错文本要能让人直接定位到那一行，所以截一段而不是给全文；
// 找不到分号就截到文件尾（迁移脚本通常一条语句一行）。
func stmtContext(sql string, pos int) string {
	s := pos
	for s > 0 && sql[s-1] != ';' && sql[s-1] != '\n' {
		s--
	}
	e := pos
	for e < len(sql) && sql[e] != ';' && sql[e] != '\n' {
		e++
	}
	return strings.TrimSpace(sql[s:e])
}

// dropIndexFinding 是 dropIndexViolations 的一条结果。
type dropIndexFinding struct {
	Stmt      string
	Violation bool
}
