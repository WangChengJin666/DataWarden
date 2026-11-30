package changesvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
)

// joinStub 是多表语句的替身适配器：按表名给表结构，按 SELECT 里列出的列名
// 判断取的是哪张表的行（快照 SELECT 每次只列一张被改表的列）。
type joinStub struct {
	adapter.Adapter
	metas   map[string]*adapter.TableMeta
	rows    map[string][][]any
	queries []string
	limits  []int
	lookups []string
}

func (s *joinStub) TableMeta(_ context.Context, schema, table string) (*adapter.TableMeta, error) {
	s.lookups = append(s.lookups, schema+"."+table)
	m, ok := s.metas[strings.ToLower(schema+"."+table)]
	if !ok {
		m, ok = s.metas[strings.ToLower(table)]
	}
	if !ok {
		return nil, errors.New("relation does not exist")
	}
	return m, nil
}

func (s *joinStub) QueryInDatabaseWithArgs(_ context.Context, _, sqlText string, _ []any, limit int) (*adapter.QueryResult, error) {
	s.queries = append(s.queries, sqlText)
	s.limits = append(s.limits, limit)
	head := sqlText[:strings.Index(sqlText, " FROM ")]
	var best *adapter.TableMeta
	bestName := ""
	for name, m := range s.metas {
		all := true
		for _, c := range m.Columns {
			if !strings.Contains(head, m.Quote(c.Name)) {
				all = false
				break
			}
		}
		if all && (best == nil || len(m.Columns) > len(best.Columns)) {
			best, bestName = m, name
		}
	}
	if best == nil {
		return nil, errors.New("no table matched " + head)
	}
	res := &adapter.QueryResult{Columns: best.ColumnNames()}
	res.Rows = append(res.Rows, s.rows[bestName]...)
	res.RowCount = len(res.Rows)
	return res, nil
}

func mysqlMeta(table string, key []string, cols ...string) *adapter.TableMeta {
	m := &adapter.TableMeta{
		Schema: "shop", Table: table, Qualified: "`shop`.`" + table + "`",
		Quote: func(v string) string { return "`" + v + "`" },
		Key:   key,
	}
	for _, c := range cols {
		m.Columns = append(m.Columns, adapter.ColumnMeta{Name: c, DataType: "int"})
	}
	return m
}

func pgMeta(schema, table string, key []string, cols ...string) *adapter.TableMeta {
	m := &adapter.TableMeta{
		Schema: schema, Table: table, Qualified: `"` + schema + `"."` + table + `"`,
		Quote: func(v string) string { return `"` + v + `"` },
		Key:   key,
	}
	for _, c := range cols {
		m.Columns = append(m.Columns, adapter.ColumnMeta{Name: c, DataType: "int"})
	}
	return m
}

var joinSQL = "UPDATE `order` o JOIN customer c ON c.id = o.cid SET o.s = 10, c.n = 1 WHERE o.id > 10"
var joinFrom = "FROM `order` o JOIN customer c ON c.id = o.cid WHERE o.id > 10"

func joinOrdersStub() *joinStub {
	return &joinStub{
		metas: map[string]*adapter.TableMeta{
			"order":    mysqlMeta("order", []string{"id"}, "id", "cid", "s"),
			"customer": mysqlMeta("customer", []string{"id"}, "id", "n"),
		},
		rows: map[string][][]any{
			"order":    {},
			"customer": {},
		},
	}
}

// orderRows 造 n 行订单（id 从 1 起，cid 都是 7）。
func orderRows(n int) [][]any {
	out := make([][]any, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, []any{int64(i + 1), int64(7), int64(0)})
	}
	return out
}

// MySQL 的 UPDATE ... JOIN：被 SET 的每张表各拍一份快照，FROM / WHERE 用语句原文，
// 列清单带表别名限定；JOIN 放大的重复行按主键去重。
func TestSnapshotSQL_JoinUpdateMySQL(t *testing.T) {
	stub := joinOrdersStub()
	stub.rows["order"] = [][]any{{int64(1), int64(7), int64(0)}, {int64(2), int64(7), int64(0)}, {int64(2), int64(7), int64(0)}}
	stub.rows["customer"] = [][]any{{int64(7), int64(0)}, {int64(7), int64(0)}}
	svc := &Service{}
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", joinSQL, DialectMySQL)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if len(snap.Tables) != 2 {
		t.Fatalf("tables = %+v", snap.Tables)
	}
	wantQ := []string{
		"SELECT DISTINCT `o`.`id`, `o`.`cid`, `o`.`s` " + joinFrom,
		"SELECT DISTINCT `c`.`id`, `c`.`n` " + joinFrom,
	}
	if strings.Join(stub.queries, "\n") != strings.Join(wantQ, "\n") {
		t.Fatalf("queries = %q", stub.queries)
	}
	if len(snap.Tables[0].Rows) != 2 || len(snap.Tables[1].Rows) != 1 {
		t.Fatalf("rows after dedup = %d / %d", len(snap.Tables[0].Rows), len(snap.Tables[1].Rows))
	}
	if snap.Tables[0].StoredMeta == nil || snap.Tables[0].StoredMeta.Dialect != "mysql" || snap.Tables[0].Locator != locatorKey {
		t.Fatalf("stored = %+v", snap.Tables[0].StoredMeta)
	}
	rb := BuildSQLRollback(mustParseD(t, joinSQL, DialectMySQL), snap)
	want := "-- 表 `shop`.`order`（2 行）\n" +
		"UPDATE `shop`.`order` SET `id` = 1, `cid` = 7, `s` = 0 WHERE `id` = 1;\n" +
		"UPDATE `shop`.`order` SET `id` = 2, `cid` = 7, `s` = 0 WHERE `id` = 2;\n" +
		"-- 表 `shop`.`customer`（1 行）\n" +
		"UPDATE `shop`.`customer` SET `id` = 7, `n` = 0 WHERE `id` = 7"
	if rb != want {
		t.Fatalf("rollback:\n%s\nwant:\n%s", rb, want)
	}
	// 回滚语句按分号拆批后注释不单独成段、也没有空语句
	if got := SplitSQLStatements(rb, DialectMySQL); len(got) != 3 || !strings.HasPrefix(got[2], "-- 表 `shop`.`customer`") {
		t.Fatalf("split = %q", got)
	}
}

// 快照落库再读回（另一条请求）也能生成回滚：Meta 不序列化，靠 StoredMeta 还原。
func TestSnapshotSQL_JoinSnapshotRoundTrip(t *testing.T) {
	stub := joinOrdersStub()
	stub.rows["order"] = [][]any{{int64(1), int64(7), int64(0)}}
	stub.rows["customer"] = [][]any{{int64(7), int64(0)}}
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", joinSQL, DialectMySQL)
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back Snapshot
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	rb := BuildSQLRollback(mustParseD(t, joinSQL, DialectMySQL), &back)
	if strings.Count(rb, "UPDATE `shop`.`order` SET") != 1 || strings.Count(rb, "UPDATE `shop`.`customer` SET") != 1 {
		t.Fatalf("rollback = %q", rb)
	}
}

// 没写表名的 SET 列按各表结构归属：恰好一张表有才算。
func TestSnapshotSQL_JoinUnqualifiedSetColumns(t *testing.T) {
	stub := &joinStub{
		metas: map[string]*adapter.TableMeta{
			"t1": mysqlMeta("t1", []string{"id"}, "id", "a"),
			"t2": mysqlMeta("t2", []string{"id"}, "id", "b"),
		},
		rows: map[string][][]any{
			"t1": {{int64(1), int64(0)}},
			"t2": {{int64(1), int64(0)}},
		},
	}
	svc := &Service{}
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", "UPDATE t1 JOIN t2 ON t2.id = t1.id SET a = 1, b = 2 WHERE t1.id = 1", DialectMySQL)
	if snap.Warning != "" || len(snap.Tables) != 2 {
		t.Fatalf("snap = %+v", snap)
	}
	if snap.Tables[0].Name != "`shop`.`t1`" || snap.Tables[1].Name != "`shop`.`t2`" {
		t.Fatalf("order = %s, %s", snap.Tables[0].Name, snap.Tables[1].Name)
	}
	if stub.queries[0] != "SELECT DISTINCT `t1`.`id`, `t1`.`a` FROM t1 JOIN t2 ON t2.id = t1.id WHERE t1.id = 1" {
		t.Fatalf("query = %q", stub.queries[0])
	}

	// 两张表都有这一列：拒绝
	ambiguous := &joinStub{
		metas: map[string]*adapter.TableMeta{
			"t1": mysqlMeta("t1", []string{"id"}, "id", "a"),
			"t2": mysqlMeta("t2", []string{"id"}, "id", "a"),
		},
	}
	snap = svc.SnapshotSQL(context.Background(), ambiguous, "shop", "UPDATE t1 JOIN t2 ON t2.id = t1.id SET a = 1", DialectMySQL)
	if snap.Warning == "" || !strings.Contains(snap.Warning, "在多张表里都有") {
		t.Fatalf("ambiguous: %q", snap.Warning)
	}
	// 哪张表都没有：拒绝
	snap = svc.SnapshotSQL(context.Background(), stub, "shop", "UPDATE t1 JOIN t2 ON t2.id = t1.id SET zzz = 1", DialectMySQL)
	if snap.Warning == "" || !strings.Contains(snap.Warning, "zzz") {
		t.Fatalf("unknown column: %q", snap.Warning)
	}
}

// 多表删除：按目标顺序逐表重插；JOIN 放大的重复行去重后不会撞主键。
func TestSnapshotSQL_MultiDeleteMySQL(t *testing.T) {
	stub := joinOrdersStub()
	stub.rows["order"] = [][]any{{int64(1), int64(7), int64(0)}, {int64(1), int64(7), int64(0)}}
	stub.rows["customer"] = [][]any{{int64(7), int64(0)}}
	sql := "DELETE o, c FROM `order` o JOIN customer c ON c.id = o.cid WHERE o.s = 0"
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", sql, DialectMySQL)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if stub.queries[0] != "SELECT DISTINCT `o`.`id`, `o`.`cid`, `o`.`s` FROM `order` o JOIN customer c ON c.id = o.cid WHERE o.s = 0" {
		t.Fatalf("query = %q", stub.queries[0])
	}
	rb := BuildSQLRollback(mustParseD(t, sql, DialectMySQL), snap)
	want := "-- 表 `shop`.`order`（1 行）\nINSERT INTO `shop`.`order` (`id`, `cid`, `s`) VALUES (1, 7, 0);\n" +
		"-- 表 `shop`.`customer`（1 行）\nINSERT INTO `shop`.`customer` (`id`, `n`) VALUES (7, 0)"
	if rb != want {
		t.Fatalf("rollback:\n%s\nwant:\n%s", rb, want)
	}

	// 多表删除 + 无主键的表：无法去重，拒绝
	noKey := joinOrdersStub()
	noKey.metas["customer"] = mysqlMeta("customer", nil, "id", "n")
	snap = (&Service{}).SnapshotSQL(context.Background(), noKey, "shop", sql, DialectMySQL)
	if snap.Warning == "" || !strings.Contains(snap.Warning, "多表删除要求每张被删的表都有主键") {
		t.Fatalf("no key: %q", snap.Warning)
	}
}

// 多表语句一行都没命中：回滚是一条说明，列出全部被改的表。
func TestSnapshotSQL_JoinZeroRows(t *testing.T) {
	stub := joinOrdersStub()
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", joinSQL, DialectMySQL)
	if snap.Warning != "" || len(snap.Tables) != 2 {
		t.Fatalf("snap = %+v", snap)
	}
	rb := BuildSQLRollback(mustParseD(t, joinSQL, DialectMySQL), snap)
	if rb != "-- 执行前没有命中任何行（`shop`.`order`、`shop`.`customer`），变更不会改动数据，回滚无需执行任何语句" {
		t.Fatalf("rollback = %q", rb)
	}
	if got := SplitSQLStatements(rb, DialectMySQL); len(got) != 0 {
		t.Fatalf("zero-hit rollback must execute nothing, split = %q", got)
	}
}

// 多表语句的降级：WHERE 含子查询、某张表超上限（提示带表名）、读不到某张表。
func TestSnapshotSQL_JoinWarnings(t *testing.T) {
	svc := &Service{MaxSnapshotRows: 2}
	stub := joinOrdersStub()
	stub.rows["order"] = orderRows(3)
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", joinSQL, DialectMySQL)
	if snap.Warning == "" || !strings.Contains(snap.Warning, "表 `shop`.`order` 命中的行超过 2 条") {
		t.Fatalf("over limit: %q", snap.Warning)
	}
	if stub.limits[0] != 3 {
		t.Fatalf("limit = %d", stub.limits[0])
	}

	stub = joinOrdersStub()
	snap = svc.SnapshotSQL(context.Background(), stub, "shop",
		"UPDATE `order` o JOIN customer c ON c.id = o.cid SET o.s = 10 WHERE o.id IN (SELECT id FROM x)", DialectMySQL)
	if snap.Warning == "" || !strings.Contains(snap.Warning, "子查询") {
		t.Fatalf("subquery: %q", snap.Warning)
	}
	if len(stub.queries) != 0 {
		t.Fatalf("no snapshot query should run, got %q", stub.queries)
	}

	stub = joinOrdersStub()
	delete(stub.metas, "customer")
	snap = svc.SnapshotSQL(context.Background(), stub, "shop", joinSQL, DialectMySQL)
	if snap.Warning == "" || !strings.Contains(snap.Warning, "shop.customer") {
		t.Fatalf("missing table: %q", snap.Warning)
	}
	if BuildSQLRollback(mustParseD(t, joinSQL, DialectMySQL), snap) != "" {
		t.Fatal("warning snapshot must not produce a rollback")
	}
}

// PostgreSQL：UPDATE ... FROM 只改目标表，FROM 清单是读表；别名用原文。
func TestSnapshotSQL_JoinUpdatePostgres(t *testing.T) {
	stub := &joinStub{
		metas: map[string]*adapter.TableMeta{
			"shop.orders":   pgMeta("shop", "orders", []string{"id"}, "id", "cid", "status"),
			"shop.customer": pgMeta("shop", "customer", []string{"id"}, "id", "vip"),
		},
		rows: map[string][][]any{
			"shop.orders": {{int64(1), int64(7), "new"}},
		},
	}
	sql := "UPDATE orders SET status = 'paid' FROM customer WHERE customer.id = orders.cid AND customer.vip"
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", sql, DialectGeneric)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if len(snap.Tables) != 1 || snap.Tables[0].Name != `"shop"."orders"` {
		t.Fatalf("tables = %+v", snap.Tables)
	}
	if stub.queries[0] != `SELECT DISTINCT orders."id", orders."cid", orders."status" FROM orders, customer `+
		"WHERE customer.id = orders.cid AND customer.vip" {
		t.Fatalf("query = %q", stub.queries[0])
	}
	rb := BuildSQLRollback(mustParseD(t, sql, DialectGeneric), snap)
	want := "-- 表 \"shop\".\"orders\"（1 行）\n" +
		`UPDATE "shop"."orders" SET "id" = 1, "cid" = 7, "status" = 'new' WHERE "id" = 1`
	if rb != want {
		t.Fatalf("rollback:\n%s\nwant:\n%s", rb, want)
	}
}

// PostgreSQL 带引号 / 带库的标识符：表结构按折算后的名字找，别名按原文拼进 SELECT。
func TestSnapshotSQL_JoinPostgresQuoted(t *testing.T) {
	stub := &joinStub{
		metas: map[string]*adapter.TableMeta{
			"shop.orders": pgMeta("shop", "Orders", []string{"id"}, "id", "a"),
			"public.cust": pgMeta("public", "Cust", []string{"id"}, "id", "cid"),
		},
		rows: map[string][][]any{"shop.orders": {{int64(1), int64(0)}}},
	}
	sql := `UPDATE "Orders" AS o SET a = 1 FROM public."Cust" X WHERE X.id = o.id`
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", sql, DialectGeneric)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if strings.Join(stub.lookups, ",") != "shop.Orders,public.Cust" {
		t.Fatalf("lookups = %v", stub.lookups)
	}
	if stub.queries[0] != `SELECT DISTINCT o."id", o."a" FROM "Orders" AS o, public."Cust" X WHERE X.id = o.id` {
		t.Fatalf("query = %q", stub.queries[0])
	}
}

// PostgreSQL 的 DELETE ... USING 只删目标表。
func TestSnapshotSQL_DeleteUsingPostgres(t *testing.T) {
	stub := &joinStub{
		metas: map[string]*adapter.TableMeta{
			"shop.logs":  pgMeta("shop", "logs", []string{"id"}, "id", "uid"),
			"shop.users": pgMeta("shop", "users", []string{"id"}, "id", "banned"),
		},
		rows: map[string][][]any{"shop.logs": {{int64(1), int64(9)}, {int64(2), int64(9)}}},
	}
	sql := "DELETE FROM logs USING users WHERE logs.uid = users.id AND users.banned"
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", sql, DialectGeneric)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if stub.queries[0] != `SELECT DISTINCT logs."id", logs."uid" FROM logs, users WHERE logs.uid = users.id AND users.banned` {
		t.Fatalf("query = %q", stub.queries[0])
	}
	rb := BuildSQLRollback(mustParseD(t, sql, DialectGeneric), snap)
	want := "-- 表 \"shop\".\"logs\"（2 行）\n" +
		`INSERT INTO "shop"."logs" ("id", "uid") VALUES (1, 9);` + "\n" +
		`INSERT INTO "shop"."logs" ("id", "uid") VALUES (2, 9)`
	if rb != want {
		t.Fatalf("rollback:\n%s\nwant:\n%s", rb, want)
	}
}

// 多表语句只在 MySQL / PostgreSQL 上解析得出来，别的方言走默认（PG 语法）。
func TestDialectOfType(t *testing.T) {
	if DialectOfType("mysql") != DialectMySQL || DialectOfType("postgresql") != DialectGeneric {
		t.Fatal("dialect mapping changed")
	}
}

func mustParseD(t *testing.T, sql string, d Dialect) *plan {
	t.Helper()
	p, err := parseChangeSQL(sql, d)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	return p
}
