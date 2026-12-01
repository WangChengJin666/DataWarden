package changesvc

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/testutil"
)

// pgAdapterFromEnv 按 TEST_DATABASE_URL 建一个 PostgreSQL 适配器（集成测试用）。
func pgAdapterFromEnv(t *testing.T) adapter.Adapter {
	t.Helper()
	testutil.SkipIfShort(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	port := 5432
	if p := u.Port(); p != "" {
		port, err = strconv.Atoi(p)
		if err != nil {
			t.Fatalf("port %q: %v", p, err)
		}
	}
	pass, _ := u.User.Password()
	ad, err := adapter.New(adapter.ConnConfig{
		Type: "postgresql", Host: u.Hostname(), Port: port,
		Database: strings.TrimPrefix(u.Path, "/"),
		User:     u.User.Username(), Password: pass,
	})
	if err != nil {
		t.Fatalf("new adapter: %v", err)
	}
	if err := ad.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}
	return ad
}

// PostgreSQL 多表语句端到端：快照 SELECT 重放语句的 FROM / JOIN 原文，
// 回滚语句能在真库上把数据改回去。三种形态各走一遍：
//
//	UPDATE ... FROM（JOIN 放大靠 DISTINCT 去重）、带引号别名、DELETE ... USING
func TestSnapshotSQL_PostgresJoinIntegration(t *testing.T) {
	ad := pgAdapterFromEnv(t)
	defer ad.Close()
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := adapter.ExecChange(ctx, ad, "", sql); err != nil {
			t.Fatalf("exec %s: %v", sql, err)
		}
	}
	// statuses 把订单状态按 id 顺序拼成 "a,b,c" 便于比对
	statuses := func() string {
		t.Helper()
		res, err := ad.Query(ctx, "SELECT status FROM dw_join_orders ORDER BY id", 100)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		parts := make([]string, 0, len(res.Rows))
		for _, r := range res.Rows {
			parts = append(parts, fmt.Sprint(r[0]))
		}
		return strings.Join(parts, ",")
	}

	tables := []string{"dw_join_orders", "dw_join_cust", "dw_join_tags"}
	for _, tbl := range tables {
		exec("DROP TABLE IF EXISTS " + tbl)
	}
	defer func() {
		for _, tbl := range tables {
			_, _ = adapter.ExecChange(ctx, ad, "", "DROP TABLE IF EXISTS "+tbl)
		}
	}()
	exec("CREATE TABLE dw_join_orders (id serial PRIMARY KEY, cid int, status text)")
	exec("CREATE TABLE dw_join_cust (id int PRIMARY KEY, vip bool)")
	exec("CREATE TABLE dw_join_tags (order_id int)")
	exec("INSERT INTO dw_join_cust VALUES (7, true), (8, false)")
	exec("INSERT INTO dw_join_orders (cid, status) VALUES (7, 'new'), (7, 'new'), (8, 'new')")
	exec("INSERT INTO dw_join_tags VALUES (1), (1), (2)") // 一张订单两个标签：JOIN 放大

	svc := &Service{}
	rollback := func(p *plan, snap *Snapshot) {
		t.Helper()
		rb := BuildSQLRollback(p, snap)
		if rb == "" {
			t.Fatalf("no rollback generated: warning=%q", snap.Warning)
		}
		if _, _, err := adapter.ExecMany(ctx, ad, "", SplitSQLStatements(rb, DialectGeneric)); err != nil {
			t.Fatalf("rollback: %v\n%s", err, rb)
		}
	}

	// 1. UPDATE ... FROM：只改目标表；JOIN 放大（标签表里 1 重复）必须去重成 2 行
	sqlA := "UPDATE dw_join_orders o SET status = 'x' FROM dw_join_tags t WHERE t.order_id = o.id"
	pA := mustParseD(t, sqlA, DialectGeneric)
	snapA := svc.SnapshotSQL(ctx, ad, "public", sqlA, DialectGeneric)
	if snapA.Warning != "" || len(snapA.Tables) != 1 || len(snapA.Tables[0].Rows) != 2 {
		t.Fatalf("snapshot A: warning=%q tables=%+v", snapA.Warning, snapA.Tables)
	}
	exec(sqlA)
	if got := statuses(); got != "x,x,new" {
		t.Fatalf("after A: %s", got)
	}
	rollback(pA, snapA)
	if got := statuses(); got != "new,new,new" {
		t.Fatalf("A not restored: %s", got)
	}

	// 2. 带引号 / 大写别名：别名按原文拼进快照 SELECT
	sqlB := `UPDATE dw_join_orders AS "O" SET status = 'y' FROM dw_join_cust "C" WHERE "C".id = "O".cid AND "C".vip`
	pB := mustParseD(t, sqlB, DialectGeneric)
	snapB := svc.SnapshotSQL(ctx, ad, "public", sqlB, DialectGeneric)
	if snapB.Warning != "" || len(snapB.Tables[0].Rows) != 2 {
		t.Fatalf("snapshot B: warning=%q tables=%+v", snapB.Warning, snapB.Tables)
	}
	exec(sqlB)
	rollback(pB, snapB)
	if got := statuses(); got != "new,new,new" {
		t.Fatalf("B not restored: %s", got)
	}

	// 3. DELETE ... USING：删 2 行，回滚按原值插回
	sqlC := "DELETE FROM dw_join_orders USING dw_join_cust c WHERE c.id = dw_join_orders.cid AND c.vip"
	pC := mustParseD(t, sqlC, DialectGeneric)
	snapC := svc.SnapshotSQL(ctx, ad, "public", sqlC, DialectGeneric)
	if snapC.Warning != "" || len(snapC.Tables[0].Rows) != 2 {
		t.Fatalf("snapshot C: warning=%q tables=%+v", snapC.Warning, snapC.Tables)
	}
	exec(sqlC)
	if got := statuses(); got != "new" {
		t.Fatalf("after C: %s", got)
	}
	rollback(pC, snapC)
	if got := statuses(); got != "new,new,new" {
		t.Fatalf("C not restored: %s", got)
	}

	// 4. 提交时的完整采集（SnapshotChange）也能生成回滚语句
	snap, rb := svc.SnapshotChange(ctx, Target{Type: model.TypePostgreSQL, Database: "public"}, &Backend{SQL: ad}, sqlC)
	if snap.Warning != "" || !strings.Contains(rb, "INSERT INTO") {
		t.Fatalf("SnapshotChange: warning=%q rollback=%q", snap.Warning, rb)
	}
}

// PostgreSQL 结构变更端到端：CREATE TABLE 与 ALTER TABLE ADD COLUMN / ADD CONSTRAINT UNIQUE、CREATE INDEX 的回滚语句
// （DROP TABLE / DROP COLUMN b, DROP COLUMN a、DROP INDEX、DROP CONSTRAINT）在真库上确实能撤回，且不动执行前就存在的列。
func TestSnapshotSQL_PostgresDDLRollbackIntegration(t *testing.T) {
	ad := pgAdapterFromEnv(t)
	defer ad.Close()
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := adapter.ExecChange(ctx, ad, "", sql); err != nil {
			t.Fatalf("exec %s: %v", sql, err)
		}
	}
	// columns 返回表当前的列名（逗号拼接），表不存在时为空串
	columns := func(table string) string {
		t.Helper()
		res, err := ad.Query(ctx, "SELECT column_name FROM information_schema.columns WHERE table_name = '"+table+"' ORDER BY ordinal_position", 100)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		parts := make([]string, 0, len(res.Rows))
		for _, r := range res.Rows {
			parts = append(parts, fmt.Sprint(r[0]))
		}
		return strings.Join(parts, ",")
	}
	const tbl = "dw_ddl_t"
	exec("DROP TABLE IF EXISTS " + tbl)
	defer func() { _, _ = adapter.ExecChange(ctx, ad, "", "DROP TABLE IF EXISTS "+tbl) }()
	svc := &Service{}
	pg := Target{Type: model.TypePostgreSQL, Database: "public"}

	// 1. CREATE TABLE → DROP TABLE
	create := "CREATE TABLE dw_ddl_t (id int PRIMARY KEY, v text)"
	pC := mustParseD(t, create, DialectGeneric)
	snap, rb := svc.SnapshotChange(ctx, pg, &Backend{SQL: ad}, create)
	if snap.Warning != "" || rb != "DROP TABLE dw_ddl_t" {
		t.Fatalf("create: warning=%q rollback=%q", snap.Warning, rb)
	}
	exec(create)
	if got := columns(tbl); got != "id,v" {
		t.Fatalf("after create: columns=%q", got)
	}
	if rb2 := BuildSQLRollback(pC, snap); rb2 != rb {
		t.Fatalf("BuildSQLRollback = %q, want %q", rb2, rb)
	}
	exec(rb)
	if got := columns(tbl); got != "" {
		t.Fatalf("table still exists after rollback: columns=%q", got)
	}

	// 2. ALTER TABLE ADD COLUMN（多列、带 DEFAULT 与引号列名）→ DROP COLUMN "Name", DROP COLUMN a
	exec(create)
	exec("INSERT INTO dw_ddl_t VALUES (1, 'x')")
	alter := `ALTER TABLE ONLY dw_ddl_t ADD COLUMN a int NOT NULL DEFAULT 0, ADD COLUMN "Name" text`
	pA := mustParseD(t, alter, DialectGeneric)
	snap, rb = svc.SnapshotChange(ctx, pg, &Backend{SQL: ad}, alter)
	want := `ALTER TABLE dw_ddl_t DROP COLUMN "Name", DROP COLUMN a`
	if snap.Warning != "" || rb != want {
		t.Fatalf("alter: warning=%q rollback=%q", snap.Warning, rb)
	}
	exec(alter)
	if got := columns(tbl); got != "id,v,a,Name" {
		t.Fatalf("after alter: columns=%q", got)
	}
	exec(BuildSQLRollback(pA, snap))
	if got := columns(tbl); got != "id,v" {
		t.Fatalf("after rollback: columns=%q", got)
	}
	res, err := ad.Query(ctx, "SELECT v FROM dw_ddl_t WHERE id = 1", 1)
	if err != nil || len(res.Rows) != 1 || fmt.Sprint(res.Rows[0][0]) != "x" {
		t.Fatalf("existing row must survive: %v %+v", err, res)
	}

	// indexes 返回表上的索引名（逗号拼接）
	indexes := func(table string) string {
		t.Helper()
		res, err := ad.Query(ctx, "SELECT indexname FROM pg_indexes WHERE tablename = '"+table+"'", 100)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		parts := make([]string, 0, len(res.Rows))
		for _, r := range res.Rows {
			parts = append(parts, fmt.Sprint(r[0]))
		}
		// 在 Go 侧按字节序排序：ORDER BY indexname 走库的 collation，大小写顺序会随 locale 变
		sort.Strings(parts)
		return strings.Join(parts, ",")
	}
	// 3. CREATE INDEX → DROP INDEX；执行前就有的主键索引不动
	createIdx := `CREATE INDEX "Idx_V" ON dw_ddl_t USING btree (lower(v)) WHERE v IS NOT NULL`
	snap, rb = svc.SnapshotChange(ctx, pg, &Backend{SQL: ad}, createIdx)
	if snap.Warning != "" || rb != `DROP INDEX "Idx_V"` {
		t.Fatalf("create index: warning=%q rollback=%q", snap.Warning, rb)
	}
	exec(createIdx)
	if got := indexes(tbl); got != "Idx_V,dw_ddl_t_pkey" {
		t.Fatalf("after create index: indexes=%q", got)
	}
	exec(rb)
	if got := indexes(tbl); got != "dw_ddl_t_pkey" {
		t.Fatalf("after rollback: indexes=%q", got)
	}

	// 4. ALTER TABLE ADD CONSTRAINT uq UNIQUE (…) → DROP CONSTRAINT uq
	alterUq := `ALTER TABLE dw_ddl_t ADD CONSTRAINT dw_uq UNIQUE (v)`
	snap, rb = svc.SnapshotChange(ctx, pg, &Backend{SQL: ad}, alterUq)
	if snap.Warning != "" || rb != "ALTER TABLE dw_ddl_t DROP CONSTRAINT dw_uq" {
		t.Fatalf("add constraint: warning=%q rollback=%q", snap.Warning, rb)
	}
	exec(alterUq)
	if got := indexes(tbl); got != "dw_ddl_t_pkey,dw_uq" {
		t.Fatalf("after add constraint: indexes=%q", got)
	}
	exec(rb)
	if got := indexes(tbl); got != "dw_ddl_t_pkey" {
		t.Fatalf("after rollback: indexes=%q", got)
	}
}
