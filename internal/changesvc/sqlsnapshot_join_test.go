package changesvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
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
	dbs     []string
	// firstErr 非 nil 时让第一次快照查询报这个错（模拟 PG 的 json 列不支持 DISTINCT），看是否退到 GROUP BY。
	firstErr error
	// alwaysErr 让每次快照查询都报 firstErr（模拟 GROUP BY 退路也失败）。
	alwaysErr bool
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

func (s *joinStub) QueryInDatabaseWithArgs(_ context.Context, db, sqlText string, _ []any, limit int) (*adapter.QueryResult, error) {
	s.queries = append(s.queries, sqlText)
	s.limits = append(s.limits, limit)
	s.dbs = append(s.dbs, db)
	if s.firstErr != nil && (s.alwaysErr || len(s.queries) == 1) {
		return nil, s.firstErr
	}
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
// 列清单带表别名限定；JOIN 放大的重复行按 DISTINCT 去重。
// 回滚按逆序（customer 在前、order 在后）；快照查询在工单目标库 db 上执行。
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
	if strings.Join(stub.dbs, ",") != "shop,shop" {
		t.Fatalf("snapshot queries must run on the ticket database, got %v", stub.dbs)
	}
	if len(snap.Tables[0].Rows) != 2 || len(snap.Tables[1].Rows) != 1 {
		t.Fatalf("rows after dedup = %d / %d", len(snap.Tables[0].Rows), len(snap.Tables[1].Rows))
	}
	if snap.Tables[0].StoredMeta == nil || snap.Tables[0].StoredMeta.Dialect != "mysql" || snap.Tables[0].Locator != locatorKey {
		t.Fatalf("stored = %+v", snap.Tables[0].StoredMeta)
	}
	rb := BuildSQLRollback(mustParseD(t, joinSQL, DialectMySQL), snap)
	want := "-- 表 `shop`.`customer`（1 行）\n" +
		"UPDATE `shop`.`customer` SET `id` = 7, `n` = 0 WHERE `id` = 7;\n" +
		"-- 表 `shop`.`order`（2 行）\n" +
		"UPDATE `shop`.`order` SET `id` = 1, `cid` = 7, `s` = 0 WHERE `id` = 1;\n" +
		"UPDATE `shop`.`order` SET `id` = 2, `cid` = 7, `s` = 0 WHERE `id` = 2"
	if rb != want {
		t.Fatalf("rollback:\n%s\nwant:\n%s", rb, want)
	}
	// 回滚语句按分号拆批后注释不单独成段、也没有空语句
	if got := SplitSQLStatements(rb, DialectMySQL); len(got) != 3 || !strings.HasPrefix(got[1], "-- 表 `shop`.`order`") {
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

// 提交链路整体走一遍（SnapshotChange → 回滚）：含无修饰 SET 列的 JOIN UPDATE，
// 重解析后的 plan.Modified 与快照里的表数一致，回滚能生成出来。
func TestSnapshotChange_JoinUnqualifiedRoundTrip(t *testing.T) {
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
	sql := "UPDATE t1 JOIN t2 ON t2.id = t1.id SET a = 1, b = 2 WHERE t1.id = 1"
	snap, rb := (&Service{}).SnapshotChange(context.Background(),
		Target{Type: model.TypeMySQL, Database: "shop"}, &Backend{SQL: stub}, sql)
	if len(snap.Tables) != 2 {
		t.Fatalf("snap = %+v", snap)
	}
	// SnapshotChange 返回的第二个值就是回滚语句：两张表的 UPDATE 都要在
	if strings.Count(rb, "UPDATE `shop`.`t1` SET") != 1 || strings.Count(rb, "UPDATE `shop`.`t2` SET") != 1 {
		t.Fatalf("rollback = %q", rb)
	}
	// 快照落库再读回（另一条请求），重解析后生成的回滚一致
	raw, _ := json.Marshal(snap)
	var back Snapshot
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if got := RollbackForDiagnose(sql, &back, DialectMySQL); got != rb {
		t.Fatalf("round-trip rollback:\n%s\nwant:\n%s", got, rb)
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
	// 每张表的 SET 列要落进快照：没主键时回滚靠它排除被改的列
	if strings.Join(snap.Tables[0].SetColumns, ",") != "a" || strings.Join(snap.Tables[1].SetColumns, ",") != "b" {
		t.Fatalf("set columns = %v / %v", snap.Tables[0].SetColumns, snap.Tables[1].SetColumns)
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

// 多表删除：按**逆序**逐表重插（与删除书写顺序相反，外键下才能插回去）；
// JOIN 放大的重复行去重后不会撞主键。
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
	want := "-- 表 `shop`.`customer`（1 行）\nINSERT INTO `shop`.`customer` (`id`, `n`) VALUES (7, 0);\n" +
		"-- 表 `shop`.`order`（1 行）\nINSERT INTO `shop`.`order` (`id`, `cid`, `s`) VALUES (1, 7, 0)"
	if rb != want {
		t.Fatalf("rollback:\n%s\nwant:\n%s", rb, want)
	}

	// 多表删除 + 无主键的表：无法去重，拒绝
	noKey := joinOrdersStub()
	noKey.metas["customer"] = mysqlMeta("customer", nil, "id", "n")
	snap = (&Service{}).SnapshotSQL(context.Background(), noKey, "shop", sql, DialectMySQL)
	if snap.Warning == "" || !strings.Contains(snap.Warning, "带 JOIN 的删除要求被删的表有主键") ||
		!strings.Contains(snap.Warning, "`shop`.`customer`") {
		t.Fatalf("no key: %q", snap.Warning)
	}
	if len(noKey.queries) != 0 {
		t.Fatalf("rejected before querying, got %q", noKey.queries)
	}
}

// 单目标 JOIN DELETE 无主键：同样拒绝（JOIN 放大后无法去重）。
func TestSnapshotSQL_SingleTargetJoinDeleteNoKey(t *testing.T) {
	stub := joinOrdersStub()
	stub.metas["order"] = mysqlMeta("order", nil, "id", "cid", "s")
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop",
		"DELETE o FROM `order` o JOIN customer c ON c.id = o.cid WHERE o.s = 0", DialectMySQL)
	if snap.Warning == "" || !strings.Contains(snap.Warning, "带 JOIN 的删除要求被删的表有主键") ||
		!strings.Contains(snap.Warning, "`shop`.`order`") {
		t.Fatalf("no key: %q", snap.Warning)
	}
	if len(stub.queries) != 0 {
		t.Fatalf("rejected before querying, got %q", stub.queries)
	}
}

// 某张表命中了行却生成不出回滚时整体为空：多表语句不能回滚一半。
func TestBuildJoinedRollback_PartialFailureIsEmpty(t *testing.T) {
	p := mustParseD(t, joinSQL, DialectMySQL)
	// 第一张表命中了行却没有表结构（落库的快照缺 meta）：生成不出语句
	snap := &Snapshot{Kind: "sql", Tables: []TableSnapshot{
		{Name: "`shop`.`order`", Locator: locatorKey,
			Rows: []RowSnapshot{{Key: []string{"1"}, Values: map[string]*string{"id": ptr2("1")}}}},
		{Name: "`shop`.`customer`", Locator: locatorKey, Meta: mysqlMeta("customer", []string{"id"}, "id", "n"),
			Rows: []RowSnapshot{{Key: []string{"7"}, Values: map[string]*string{"id": ptr2("7"), "n": ptr2("0")}}}},
	}}
	if got := BuildSQLRollback(p, snap); got != "" {
		t.Fatalf("partial rollback must be empty, got %q", got)
	}
	// 只有一张表命中、另一张零行：只生成命中的那张，不因零行表判失败
	snap.Tables[0].Rows = nil
	if got := BuildSQLRollback(p, snap); !strings.Contains(got, "UPDATE `shop`.`customer` SET") ||
		strings.Contains(got, "order") {
		t.Fatalf("rollback = %q", got)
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

// 多表 UPDATE 的无主键表：回滚定位行时排除这张表自己的 SET 列。
func TestSnapshotSQL_JoinUpdateNoKeyExcludesSetColumns(t *testing.T) {
	stub := &joinStub{
		metas: map[string]*adapter.TableMeta{
			"t1": mysqlMeta("t1", nil, "k", "a", "b"),
			"t2": mysqlMeta("t2", []string{"id"}, "id"),
		},
		rows: map[string][][]any{"t1": {{[]byte("x"), int64(0), int64(0)}}},
	}
	sql := "UPDATE t1 JOIN t2 ON t2.id = t1.k SET t1.a = 1 WHERE t1.k = 'x'"
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", sql, DialectMySQL)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if stub.queries[0] != "SELECT DISTINCT `t1`.`k`, `t1`.`a`, `t1`.`b` FROM t1 JOIN t2 ON t2.id = t1.k WHERE t1.k = 'x'" {
		t.Fatalf("query = %q", stub.queries[0])
	}
	rb := BuildSQLRollback(mustParseD(t, sql, DialectMySQL), snap)
	want := "-- 表 `shop`.`t1`（1 行）\nUPDATE `shop`.`t1` SET `k` = 'x', `a` = 0, `b` = 0 WHERE `k` = 'x' AND `b` = 0"
	if rb != want {
		t.Fatalf("rollback:\n%s\nwant:\n%s", rb, want)
	}
	// 落库再读回：SetColumns 必须在 JSON 里，否则另一条请求生成的回滚会带上被改的列
	raw, _ := json.Marshal(snap)
	var back Snapshot
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if got := BuildSQLRollback(mustParseD(t, sql, DialectMySQL), &back); got != want {
		t.Fatalf("round-trip rollback:\n%s\nwant:\n%s", got, want)
	}
	// 存量快照（SetColumns 落库之前）没有 set_columns：无主键表的行按整行定位会带上被改列、
	// 执行后永远匹配不到原值——必须判为无法回滚，不能生成一段空操作的 UPDATE；有主键的表不受影响
	legacy := back
	legacy.Tables[0].SetColumns = nil
	if got := BuildSQLRollback(mustParseD(t, sql, DialectMySQL), &legacy); got != "" {
		t.Fatalf("legacy snapshot without set_columns must not produce a rollback: %q", got)
	}
	keyedSQL := "UPDATE t1 JOIN t2 ON t2.id = t1.k SET t1.b = 1 WHERE t1.k = 'x'"
	keyedStub := &joinStub{
		metas: map[string]*adapter.TableMeta{"t1": mysqlMeta("t1", []string{"k"}, "k", "a", "b"), "t2": mysqlMeta("t2", []string{"id"}, "id")},
		rows:  map[string][][]any{"t1": {{[]byte("x"), int64(0), int64(0)}}},
	}
	keyedSnap := (&Service{}).SnapshotSQL(context.Background(), keyedStub, "shop", keyedSQL, DialectMySQL)
	keyedSnap.Tables[0].SetColumns = nil
	if got := BuildSQLRollback(mustParseD(t, keyedSQL, DialectMySQL), keyedSnap); !strings.Contains(got, "WHERE `k` = 'x'") {
		t.Fatalf("keyed legacy snapshot must still roll back: %q", got)
	}
}

// 快照查询在工单目标库上执行：表写的是 archive.orders，但没写库的 users 要按工单库 db 解析，
// 查询必须在 db 上跑，不能跑到表所在的 archive 上。
func TestSnapshotSQL_JoinQueryRunsOnTicketDB(t *testing.T) {
	stub := &joinStub{
		metas: map[string]*adapter.TableMeta{
			"archive.orders": mysqlMeta("orders", []string{"id"}, "id", "cid"),
			"users":          mysqlMeta("users", []string{"id"}, "id", "vip"),
		},
		rows: map[string][][]any{"archive.orders": {{int64(1), int64(7)}}},
	}
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop",
		"UPDATE archive.orders o JOIN users u ON u.id = o.cid SET o.cid = 1 WHERE u.vip", DialectMySQL)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if len(stub.dbs) != 1 || stub.dbs[0] != "shop" {
		t.Fatalf("snapshot must run on ticket db, got %v", stub.dbs)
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

// DialectOfType 把数据源类型映射成语句方言：只有 MySQL 用 MySQL 方言（反引号、`#` 注释），
// 其余（含 PostgreSQL）走通用方言（PG 语法）。
func TestDialectOfType(t *testing.T) {
	if DialectOfType("mysql") != DialectMySQL || DialectOfType("postgresql") != DialectGeneric ||
		DialectOfType("mongodb") != DialectGeneric || DialectOfType("redis") != DialectGeneric {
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

// MySQL 方言不走 GROUP BY 退路：MySQL 没有 ONLY_FULL_GROUP_BY 时 GROUP BY 会把行并掉，
// 即使错误文本长得像 PG 的 42883 也只发一条查询、如实报错。
func TestSnapshotSQL_JoinDistinctErrorMySQLNoFallback(t *testing.T) {
	stub := joinOrdersStub()
	stub.firstErr = errNoEqualityOperator
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", joinSQL, DialectMySQL)
	if len(stub.queries) != 1 || !strings.Contains(snap.Warning, "equality operator") {
		t.Fatalf("MySQL must not fall back: %d queries, warning %q", len(stub.queries), snap.Warning)
	}
}

// errNoEqualityOperator 是 PG 对 json 这类列做 DISTINCT / GROUP BY 时的报错（42883）。
var errNoEqualityOperator = errors.New("ERROR: could not identify an equality operator for type json (SQLSTATE 42883)")

// PostgreSQL 的 UPDATE ... FROM：DISTINCT 在 json 列上报 42883 才退到 GROUP BY 主键；
// 别的错误（表不存在、没权限）换 SQL 也救不回来，不退；退路也失败时如实报 DISTINCT 的原错。
func TestSnapshotSQL_JoinGroupByFallbackPG(t *testing.T) {
	pgJoin := "UPDATE orders o SET s = 1 FROM customer c WHERE c.id = o.cid"
	newStub := func(firstErr error) *joinStub {
		return &joinStub{
			metas: map[string]*adapter.TableMeta{
				"orders":   pgMeta("shop", "orders", []string{"id"}, "id", "cid", "s"),
				"customer": pgMeta("shop", "customer", []string{"id"}, "id", "n"),
			},
			rows:     map[string][][]any{"orders": {{int64(1), int64(7), int64(0)}}},
			firstErr: firstErr,
		}
	}
	distinct := `SELECT DISTINCT o."id", o."cid", o."s" FROM orders o, customer c WHERE c.id = o.cid`
	grouped := `SELECT o."id", o."cid", o."s" FROM orders o, customer c WHERE c.id = o.cid GROUP BY o."id"`

	stub := newStub(errNoEqualityOperator)
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", pgJoin, DialectGeneric)
	if snap.Warning != "" || len(snap.Tables) != 1 || len(snap.Tables[0].Rows) != 1 {
		t.Fatalf("snap = %+v", snap)
	}
	if got := strings.Join(stub.queries, "\n"); got != distinct+"\n"+grouped {
		t.Fatalf("queries = %q", stub.queries)
	}

	// 别的错误：不退路，原样报出
	stub = newStub(errors.New(`ERROR: relation "customer" does not exist (SQLSTATE 42P01)`))
	snap = (&Service{}).SnapshotSQL(context.Background(), stub, "shop", pgJoin, DialectGeneric)
	if len(stub.queries) != 1 || !strings.Contains(snap.Warning, "does not exist") {
		t.Fatalf("other errors must not fall back: %d queries, warning %q", len(stub.queries), snap.Warning)
	}

	// 退路也失败（json 列上 GROUP BY 同样报 42883）：两条都试过，报的仍是 DISTINCT 的错
	stub = newStub(errNoEqualityOperator)
	stub.alwaysErr = true
	snap = (&Service{}).SnapshotSQL(context.Background(), stub, "shop", pgJoin, DialectGeneric)
	if len(stub.queries) != 2 || !strings.Contains(snap.Warning, "equality operator") {
		t.Fatalf("fallback failure must surface the original error: %d queries, warning %q", len(stub.queries), snap.Warning)
	}

	// 被改的表没有主键：GROUP BY 没有键可按，不退路，如实报 DISTINCT 的错
	noKey := &joinStub{
		metas: map[string]*adapter.TableMeta{
			"t1": pgMeta("shop", "t1", nil, "k", "v"),
			"t2": pgMeta("shop", "t2", []string{"id"}, "id"),
		},
		firstErr: errNoEqualityOperator,
	}
	snap = (&Service{}).SnapshotSQL(context.Background(), noKey, "shop",
		"UPDATE t1 SET v = 1 FROM t2 WHERE t2.id = t1.k", DialectGeneric)
	if len(noKey.queries) != 1 || !strings.Contains(snap.Warning, "equality operator") {
		t.Fatalf("no-key must not fall back: %d queries, warning %q", len(noKey.queries), snap.Warning)
	}
}

// 排除 SET 列后两行谓词相同：回滚会把两行改成同一个原值，提交时拒绝。
func TestSnapshotSQL_NoPrimaryKeySiblingRowsRejected(t *testing.T) {
	meta := &adapter.TableMeta{
		Schema: "shop", Table: "log", Qualified: "`shop`.`log`",
		Quote:   func(v string) string { return "`" + v + "`" },
		Columns: []adapter.ColumnMeta{{Name: "k"}, {Name: "v"}},
	}
	stub := &snapshotStub{meta: meta, rows: [][]any{{[]byte("a"), []byte("x")}, {[]byte("a"), []byte("y")}}}
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", "UPDATE log SET v = 'z' WHERE k = 'a'", DialectGeneric)
	if !strings.Contains(snap.Warning, "取值完全相同") {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if BuildSQLRollback(mustParseD(t, "UPDATE log SET v = 'z' WHERE k = 'a'", DialectGeneric), snap) != "" {
		t.Fatal("rejected snapshot must not produce a rollback")
	}
	// 有主键时同样的两行没问题
	withKey := *meta
	withKey.Key = []string{"k"}
	stub2 := &snapshotStub{meta: &withKey, rows: [][]any{{[]byte("a"), []byte("x")}, {[]byte("b"), []byte("y")}}}
	snap = (&Service{}).SnapshotSQL(context.Background(), stub2, "shop", "UPDATE log SET v = 'z' WHERE k IN ('a', 'b')", DialectGeneric)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
}

// JOIN 路径两行的键值都是 NULL（存量快照里可空列曾被选成键）：去重不能按 Key 把它们并成一行
// （两行的 Key 都是 ["NULL"]），UPDATE 两行都保留、各自按整行定位还原；原值完全相同的行 UPDATE
// 并成一行无害，DELETE 则不能并也分不清，拒绝。
func TestSnapshotSQL_JoinNullKeyRowsNotDeduped(t *testing.T) {
	child := mysqlMeta("child", []string{"k"}, "k", "a", "b")
	parent := mysqlMeta("parent", []string{"id"}, "id")
	stub := &joinStub{
		metas: map[string]*adapter.TableMeta{"child": child, "parent": parent},
		rows:  map[string][][]any{"child": {{nil, []byte("1"), []byte("0")}, {nil, []byte("2"), []byte("0")}}},
	}
	sql := "UPDATE child JOIN parent ON parent.id = child.a SET child.b = 9"
	snap := (&Service{}).SnapshotSQL(context.Background(), stub, "shop", sql, DialectMySQL)
	if snap.Warning != "" || len(snap.Tables) != 1 || len(snap.Tables[0].Rows) != 2 {
		t.Fatalf("warning = %q tables = %d rows = %d queries = %v", snap.Warning, len(snap.Tables), len(snap.Tables[0].Rows), stub.queries)
	}
	rb := BuildSQLRollback(mustParseD(t, sql, DialectMySQL), snap)
	if !strings.Contains(rb, "WHERE `a` = 1;") || !strings.Contains(rb, "WHERE `a` = 2") {
		t.Fatalf("rollback = %q", rb)
	}
	// 非键列也相同：UPDATE 两行原值完全一样，一条语句就都还原了，并成一行无害
	stub2 := &joinStub{
		metas: map[string]*adapter.TableMeta{"child": child, "parent": parent},
		rows:  map[string][][]any{"child": {{nil, []byte("1"), []byte("0")}, {nil, []byte("1"), []byte("0")}}},
	}
	snap = (&Service{}).SnapshotSQL(context.Background(), stub2, "shop", sql, DialectMySQL)
	if snap.Warning != "" || len(snap.Tables[0].Rows) != 1 {
		t.Fatalf("warning = %q rows = %d", snap.Warning, len(snap.Tables[0].Rows))
	}
	// 多表 DELETE：键值是 NULL 且整行相同的行不能并（重插必须一行一条），也分不清是 JOIN 放大还是真有两行，拒绝
	delSQL := "DELETE child FROM child JOIN parent ON parent.id = child.a"
	snap = (&Service{}).SnapshotSQL(context.Background(), stub2, "shop", delSQL, DialectMySQL)
	if !strings.Contains(snap.Warning, "整行取值完全相同") {
		t.Fatalf("delete warning = %q", snap.Warning)
	}
	// 键值是 NULL、非键列不同：两行都保留，各自重插
	snap = (&Service{}).SnapshotSQL(context.Background(), stub, "shop", delSQL, DialectMySQL)
	if snap.Warning != "" || len(snap.Tables[0].Rows) != 2 {
		t.Fatalf("delete warning = %q rows = %d", snap.Warning, len(snap.Tables[0].Rows))
	}
}
