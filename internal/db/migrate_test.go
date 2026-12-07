package db

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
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
	// 先自校验规则本身还能用，再看真实迁移文件。
	//
	// 不加这一步的话，「把 dollar-quote 标签一起吃掉 → 所有 DO 块都识别不了」
	// 这种 bug 会让规则静默退化成「文件里出现 DROP INDEX 就报错」，而真实迁移里
	// 恰好有几条注释含这个字样撑门面，测试照绿。实测踩过一次。
	assertDropIndexRule(t)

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
		// 判定逻辑在 dropIndexViolations 里，与 assertDropIndexRule 共用一份：
		// 样例守着一份、真实扫描另写一份，规则坏了就没人发现（实测踩过）。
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

// endClauseRe 匹配 END，以及它后面可能跟的从句关键字。
//
// 两个坑：
//   - 用 strings.Count(inner, "END") 会把 WEEKEND / APPEND / DEPEND 里的 END
//     也算一次。多出来的 `END $` 让 depth 提前见底再涨，块后的裸 DROP INDEX
//     就被放行了——新增迁移里随手写一句 'WEEKEND' 就能静默关掉整个守卫。
//   - PL/pgSQL 的 `CASE ... END CASE` / `IF ... END IF` / `LOOP ... END LOOP`
//     都不结束 BEGIN...END 块（只有裸 END 才结束）。把它们当收块同样会把
//     depth 提前归零，块后的裸 DROP INDEX 一样被放行。
//
// 前后用「非标识符字符」限定；从句关键字单独成组，由调用方判第 1 组。
// Go 的 regexp 是 RE2，不支持负向前瞻，所以只能这样分组再筛。
var endClauseRe = regexp.MustCompile(`(?i)(?:^|[^[:alnum:]_$])END(?:[[:space:]]+(CASE|IF|LOOP))?(?:[^[:alnum:]_$]|$)`)

// stripSQLStringBodies 去掉字符串字面量与 dollar-quote 的**内容**，
// 只留 SQL 的词法骨架。
//
// ⚠ dollar-quote 的**开合标签必须保留**（`$$` / `$dw$` 原样写回），只吃掉
// 标签之间的正文。早先这里把整段（含标签）换成一个空格，结果是
// `DO $dw$ ... $dw$;` 变成 `DO  ;` —— 规则里找 `DO $` 的开块判定再也命中不了，
// 于是**所有 DO 块都不被识别**，depth 恒为 0，规则退化成「文件里出现
// DROP INDEX 就报错」。当时还是绿的，纯粹因为 0024/0026 的注释行里恰好
// 各有一个 DROP INDEX 字样凑数。
//
// 现在由两处钉住：
//   - TestMigrate_NoUnconditionalDropIndex 开头的 assertDropIndexRule（规则本身，
//     12 条样例：块内放行、块外必报、WEEKEND、END CASE/IF/LOOP、多层 END IF、
//     内层 dollar-quote……）
//   - TestStripSQLStringBodies_DoesNotSwallowCode 末尾的标签保留断言
//     （`DO $dw$` / `END $dw$` 必须还在剥离结果里）
//
// 用途只有一个：让 TestMigrate_NoUnconditionalDropIndex 判 DROP INDEX 时
// 不会把 `COMMENT ON ... IS '... DROP INDEX ...'` 这类正文当成真语句。
// 它不是 SQL 解析器，也不打算变成解析器——迁移脚本的形态很固定
// （注释与正文分开、没有嵌套的异构引号），覆盖这几种引号就够了。
//
// 已知边界（真实迁移里都不出现，遇到再补）：
//   - PostgreSQL 的 `E'...'` 反斜杠转义：这里按「反斜杠不转义」处理，
//     对 E 前缀字符串里转义的单引号会提前闭合。方向偏保守（多切一段 → 可能误报）。
//   - MySQL 的反引号标识符：不在这里处理（迁移只用 PostgreSQL 方言）。
func stripSQLStringBodies(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	for i := 0; i < len(src); {
		c := src[i]
		// 单引号字符串：'' 是转义的单引号，继续在同一串里。
		if c == '\'' {
			b.WriteByte(c)
			j := i + 1
			for j < len(src) {
				if src[j] == '\'' {
					if j+1 < len(src) && src[j+1] == '\'' {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			b.WriteByte(' ')
			i = j
			continue
		}
		// dollar-quote：$tag$ ... $tag$
		//
		// 标签写回、正文换成空格，**但正文里有两类东西必须留下**：
		//
		//  1. 独立的 `END` 单词。`DO $$ ... END $$` 里 END 属于正文，吃掉它
		//     之后剥出来就是 `DO $$ $$`——规则的收块判定（找 `END $`）再也
		//     命中不了，depth 只增不减，块外的 DROP INDEX 反被当块内放行。
		//  2. 内层的 dollar-quote 标签。`DO $$ ... $q$ ... $q$ ... $$` 里
		//     `EXECUTE $q$DROP INDEX ...$q$` 是真会执行 DDL 的写法，整段吃掉
		//     就是漏报；留标签让规则能看见它，至于它在不在块内由 depth 判。
		//
		// 「独立的」不能省：用 strings.Count(inner, "END") 会把 WEEKEND /
		// APPEND / DEPEND 里的 END 也算一次，多出来的 `END $` 让 depth 提前
		// 见底再涨，后面块外的裸 DROP INDEX 就被放行了。新增迁移里随手写一句
		// 'WEEKEND' 就能静默关掉整个守卫。
		if c == '$' && isDollarQuoteStart(src, i) {
			tag := dollarTagAt(src, i)
			if tag != "" {
				b.WriteString(tag)
				b.WriteString(" ")
				rest := src[i+len(tag):]
				end := strings.Index(rest, tag)
				var inner string
				if end < 0 {
					inner = rest
					i = len(src)
				} else {
					inner = rest[:end]
					i = i + len(tag) + end + len(tag)
				}
				b.WriteString(dollarBodySkeleton(inner, tag))
				continue
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// dollarBodySkeleton 把 dollar-quote 的正文压成「等长空格 + 关键骨架」。
//
// 骨架只有两种：独立的 END 单词、内层其它标签的 dollar-quote（连标签带正文一起，
// 正文再压成空格）。**顺序按原位置保留**——把骨架挪到末尾会打散块内语句，
// depth 的语义随之失真。
func dollarBodySkeleton(inner, tag string) string {
	upper := strings.ToUpper(inner)
	type keep struct {
		at, end int
		text    string
	}
	var keeps []keep
	for _, loc := range endClauseRe.FindAllStringSubmatchIndex(upper, -1) {
		// loc 布局：[全匹配 start, end, 组1 start, end]。
		// 组 1 命中 = END CASE / END IF / END LOOP，它们不结束 BEGIN...END 块，跳过。
		if loc[2] >= 0 {
			continue
		}
		// 模式会把 END 前后的分隔符一起吃掉，这里只写回 END + 标签。
		// 必须补上外层标签：规则的收块判定找的是 `END $`，只留裸 END
		// 会剥出 `END;`，depth 永不回落——比吃掉 END 更糟（块后全放行）。
		keeps = append(keeps, keep{at: loc[0], end: loc[1], text: "END " + tag})
	}
	// 内层 dollar-quote：标签原样保留，正文压成空格。
	for i := 0; i < len(inner); {
		if inner[i] == '$' && isDollarQuoteStart(inner, i) {
			tag := dollarTagAt(inner, i)
			if tag != "" {
				rest := inner[i+len(tag):]
				end := strings.Index(rest, tag)
				stop := len(inner)
				if end >= 0 {
					stop = i + len(tag) + end + len(tag)
				}
				keeps = append(keeps, keep{at: i, end: stop, text: tag + " " + tag})
				i = stop
				continue
			}
		}
		i++
	}
	if len(keeps) == 0 {
		return strings.Repeat(" ", len(inner))
	}
	var b strings.Builder
	b.Grow(len(inner) + 16)
	cursor := 0
	for _, k := range keeps {
		if k.at < cursor {
			continue // 被外层区间吃掉（例如 END 落在内层字符串里）
		}
		for n := cursor; n < k.at; n++ {
			if inner[n] == '\n' || inner[n] == '\r' || inner[n] == '\t' {
				b.WriteByte(inner[n]) // 换行必须留：规则的按语句切分靠分号，不是换行，但留着重叠更安全
				continue
			}
			b.WriteByte(' ')
		}
		b.WriteString(k.text)
		cursor = k.end
	}
	for n := cursor; n < len(inner); n++ {
		if inner[n] == '\n' || inner[n] == '\r' || inner[n] == '\t' {
			b.WriteByte(inner[n])
			continue
		}
		b.WriteByte(' ')
	}
	return b.String()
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

// 规则本身的单元校验：这几条样例覆盖「该报的报、该放行的放行」。
// 依赖真实迁移文件的话，规则松了也不会有人发现（现状恰好没有反例）。
func TestStripSQLStringBodies_DoesNotSwallowCode(t *testing.T) {
	cases := []struct {
		name     string
		sql      string
		contains bool // 剥离后是否还应看到 DROP INDEX
	}{
		{
			name:     "注释正文里的 DROP INDEX 不算",
			sql:      `COMMENT ON TABLE t IS 'never DROP INDEX here'`,
			contains: false,
		},
		{
			name:     "字符串常量里的 DROP INDEX 不算",
			sql:      `SELECT 'DROP INDEX x'`,
			contains: false,
		},
		{
			name:     "真语句必须留下",
			sql:      `DROP INDEX x`,
			contains: true,
		},
		{
			name:     "dollar-quote 里的内容不算",
			sql:      `DO $dw$ BEGIN RAISE NOTICE 'DROP INDEX hidden'; END $dw$`,
			contains: false,
		},
		{
			name:     "dollar-quote 外的真语句必须留下",
			sql:      `DO $$ BEGIN END $$; DROP INDEX x`,
			contains: true,
		},
		{
			name:     "两个相邻的字符串字面量不会吃掉中间的真语句",
			sql:      `SELECT 'a''b', 'c'; DROP INDEX x`,
			contains: true,
		},
		{
			// 块内 EXECUTE 的是普通字符串，正文属于「程序里的数据」，
			// 不算顶层语句——放行是正确行为。
			name:     "块内 EXECUTE 字符串里的 DROP INDEX 不放行到外面",
			sql:      `DO $$ BEGIN EXECUTE 'DROP INDEX x'; END $$;`,
			contains: false,
		},
		{
			// 内层 $q$ 也是 dollar-quote，正文同样不算。这条守的是
			// 「递归/骨架化之后内层正文没有被漏到外层」。
			name:     "内层 dollar-quote 的正文也不算",
			sql:      `DO $$ BEGIN EXECUTE $q$DROP INDEX x$q$; END $$;`,
			contains: false,
		},
		{
			name:     "块内出现 WEEKEND/APPEND 不影响外面的真语句",
			sql:      "DO $$ BEGIN EXECUTE 'WEEKEND APPEND'; END $$;\nDROP INDEX x",
			contains: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Contains(strings.ToUpper(stripSQLStringBodies(c.sql)), "DROP INDEX")
			if got != c.contains {
				t.Fatalf("strip(%q) contains DROP INDEX = %v, want %v (got %q)",
					c.sql, got, c.contains, stripSQLStringBodies(c.sql))
			}
		})
	}

	// dollar-quote 的**标签必须保留**：规则的「开块 / 收块」判定全靠它。
	// 早先这里把整段（含标签）换成一个空格，`DO $dw$ ... $dw$` 变成 `DO  ;`，
	// 所有 DO 块都识别不了，规则静默退化成「出现 DROP INDEX 就报错」。
	for _, c := range []struct{ sql, want string }{
		{`DO $$ BEGIN END $$;`, "DO $$"},
		{`DO $dw$ BEGIN END $dw$;`, "DO $dw$"},
		{`DO $a$ BEGIN END $a$;`, "END $a$"},
	} {
		got := stripSQLStringBodies(c.sql)
		if !strings.Contains(got, c.want) {
			t.Errorf("strip(%q) = %q，缺少 %q（标签被吃掉了）", c.sql, got, c.want)
		}
	}
}

// dropIndexViolations 是实现「顶格 DROP INDEX」判定的**唯一一份逻辑**。
// TestMigrate_NoUnconditionalDropIndex 用它扫真实迁移，
// assertDropIndexRule 用它跑人工构造的样例。两处共用一份，
// 避免「样例守着另一份逻辑、真实规则坏了却没人发现」。
//
// 返回每条违规语句的 (语句, 是否违规)。
func dropIndexViolations(sql string) []dropIndexFinding {
	var out []dropIndexFinding
	depth := 0
	// 先剥引号内容再按分号切：否则 dollar-quote 里的分号会切断 DO 块。
	for _, stmt := range strings.Split(stripSQLStringBodies(sql), ";") {
		code := strings.TrimSpace(stmt)
		// 去掉行注释后再判断，避免注释里的字样干扰
		var lines []string
		for _, ln := range strings.Split(code, "\n") {
			if t := strings.TrimSpace(ln); strings.HasPrefix(t, "--") {
				continue
			}
			lines = append(lines, ln)
		}
		body := strings.Join(lines, "\n")
		upper := strings.ToUpper(body)

		// 一条语句里可能同时开块与收块（`DO $$ BEGIN ... END $$` 被分号切出来
		// 的那一段末尾就带着 `END $$`），所以**三个判定必须都算**，
		// 不能写成 `opensBlock := 有 DO $ && !有 END $`——那样开块永远判成 false。
		//
		// 判定用 `DO $`（剥离函数保留了标签），不能用 `DO $$`：
		// 带标签的 `DO $dw$` 也是块，写成 `DO $$` 会漏掉 0024 那种写法。
		opens := strings.Count(upper, "DO $")
		closes := strings.Count(upper, "END $")

		// DROP INDEX 只要出现在**本条语句开头时**已经身处块内，就受保护。
		// 同一条语句里既开块又有 DROP 的情况（单行 DO 块）同样受保护。
		bad := strings.Contains(upper, "DROP INDEX") && depth == 0 && opens == 0
		out = append(out, dropIndexFinding{Stmt: code, Violation: bad})

		// 块深度必须**只由结构决定**：一行里既开又收是正常的（单行 DO 块），
		// 但 closes 多于 opens 只可能来自「把不该算的东西算成了收块」——
		// 例如把正文里 WEEKEND 的 END、或 END CASE 的 END 数进来。
		// 不显式拦的话，clamp 会把多算的损失悄悄吞掉，后续块的 depth 就偏了，
		// 而表现只是「某条本该报的语句没报」——静默失明。
		// 剥离后的骨架必须**每个块只留一条收块标记**：一个 `DO $` 只配一个
		// `END $`。当一条语句里 closes 多于 opens，说明正文里的 END 被多折算
		// 了（多层 END IF、END CASE、WEEKEND 里的 END……），depth 会因此提前
		// 归零，块后的顶格 DROP INDEX 就被放行——这是静默漏报，必须报出来。
		if closes != opens {
			out = append(out, dropIndexFinding{
				Stmt:      code,
				Violation: true,
			})
		}

		depth += opens - closes
		if depth < 0 {
			depth = 0
		}
	}
	return out
}

// dropIndexFinding 是 dropIndexViolations 的一条结果。
type dropIndexFinding struct {
	Stmt      string
	Violation bool
}

// assertDropIndexRule 校验 dropIndexViolations 本身在人工构造的样例上
// 报的报、放的放。
//
// 这几条样例是规则的**规格**：注释与字符串里的字样不算（误报会让人加
// t.Skip）、块内的条件删除放行（0015 的真实形态）、块外的必须报。
// 缺了它，规则被改坏时真实迁移文件很可能仍然全绿（实测踩过）。
func assertDropIndexRule(t *testing.T) {
	t.Helper()
	cases := []struct {
		name string
		sql  string
		want int // 期望的违规条数
	}{
		{
			name: "块内条件删除放行（0015 的真实形态）",
			sql: `DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_name = 'change_ticket' AND column_name = 'batch_id') THEN
        DROP INDEX IF EXISTS idx_change_ticket_status;
    END IF;
END $$;`,
			want: 0,
		},
		{
			name: "带标签的 DO 块同样识别（0024 的真实形态）",
			sql: `DO $dw$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'x') THEN
        DROP INDEX x;
    END IF;
END
$dw$;`,
			want: 0,
		},
		{
			name: "块外的顶格 DROP INDEX 必须报（0024 曾经那样）",
			sql: `DROP INDEX IF EXISTS idx_access_token_user;
CREATE INDEX IF NOT EXISTS idx_access_token_user ON access_token (user_id);`,
			want: 1,
		},
		{
			name: "块内放行、块外的照报",
			sql: `DO $$
BEGIN
    IF EXISTS (SELECT 1) THEN
        DROP INDEX a;
    END IF;
END $$;
DROP INDEX b;`,
			want: 1,
		},
		{
			name: "注释里的字样不算（否则会误报）",
			sql: `-- 不能写成无条件的 DROP INDEX + CREATE INDEX
CREATE INDEX IF NOT EXISTS x ON t (a);`,
			want: 0,
		},
		{
			name: "字符串常量里的字样不算",
			sql:  `COMMENT ON TABLE t IS 'never DROP INDEX here';`,
			want: 0,
		},
		{
			// 块内出现 WEEKEND / APPEND 时，若把其中的 END 也算作收块，
			// depth 会提前归零，块后的裸 DROP INDEX 就被放行。
			name: "块内 WEEKEND / APPEND 里的 END 不算收块",
			sql: `DO $$
BEGIN
    EXECUTE 'SELECT 1 WEEKEND APPEND';
END $$;
DROP INDEX bad;`,
			want: 1,
		},
		{
			// CASE / IF / LOOP 的 END 都不结束 BEGIN...END 块，同样不能算收块。
			name: "END CASE / END IF / END LOOP 不算收块",
			sql: `DO $$
BEGIN
    CASE WHEN true THEN NULL; END CASE;
    IF true THEN NULL; END IF;
    LOOP EXIT; END LOOP;
END $$;
DROP INDEX bad;`,
			want: 1,
		},
		{
			// 块内是 EXECUTE '...'（普通单引号字符串），DDL 在字符串里，
			// 由 depth>0 放行——这是 0015 那类迁移的正常形态。
			name: "块内 EXECUTE 字符串里的 DROP INDEX 放行",
			sql: `DO $$
BEGIN
    EXECUTE 'DROP INDEX idx_x';
END $$;`,
			want: 0,
		},
		{
			name: "内层 dollar-quote 不会把外层的收块吞掉",
			sql: `DO $$
BEGIN
    EXECUTE $q$SELECT 1$q$;
END $$;
DROP INDEX bad;`,
			want: 1,
		},
		{
			name: "块内真的裸写 DROP INDEX 也放行（0015 就是这样写的）",
			sql: `DO $$
BEGIN
    IF EXISTS (SELECT 1) THEN
        DROP INDEX IF EXISTS idx_real;
    END IF;
END $$;`,
			want: 0,
		},
		{
			// 一个 DO 块里可能有多层 IF，正文里就有多个 END，而块只有一个。
			// 若把它们都折算成 `END $`，closes 会多于 opens，depth 提前归零，
			// 块外的顶格 DROP INDEX 就被放行了。收块永远只折算一次。
			name: "块内多层 END IF 时块外的顶格 DROP INDEX 仍要报",
			sql: `DO $$
BEGIN
    IF EXISTS (SELECT 1) THEN
        IF EXISTS (SELECT 2) THEN
            PERFORM 1;
        END IF;
    END IF;
END $$;
DROP INDEX bad;`,
			want: 1,
		},
		{
			name: "块内多句 CASE/IF/LOOP 叠加，块外顶格 DROP INDEX 仍要报",
			sql: `DO $$
BEGIN
    CASE WHEN true THEN NULL; END CASE;
    IF true THEN NULL; END IF;
    LOOP EXIT; END LOOP;
END $$;
DROP INDEX bad;`,
			want: 1,
		},
		{
			name: "完全没有 DROP INDEX",
			sql:  `CREATE TABLE IF NOT EXISTS t (id BIGSERIAL PRIMARY KEY);`,
			want: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := 0
			for _, v := range dropIndexViolations(c.sql) {
				if v.Violation {
					got++
				}
			}
			if got != c.want {
				t.Fatalf("违规条数 = %d, want %d（规则在样例上失真了）\nsql:/n%s", got, c.want, c.sql)
			}
		})
	}
}
