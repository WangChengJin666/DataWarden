package changesvc

import (
	"context"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
)

func testMeta() *adapter.TableMeta {
	return &adapter.TableMeta{
		Schema:    "shop",
		Table:     "cfg",
		Qualified: "`shop`.`cfg`",
		Quote:     func(s string) string { return "`" + s + "`" },
		Columns: []adapter.ColumnMeta{
			{Name: "id", DataType: "bigint"},
			{Name: "v", DataType: "varchar"},
			{Name: "n", DataType: "int"},
		},
		Key: []string{"id"},
	}
}

// UPDATE：按主键把整行恢复成原值。
func TestBuildSQLRollback_Update(t *testing.T) {
	sql := "UPDATE cfg SET v = 'new', n = n + 1 WHERE id IN (1, 2)"
	p, err := parseChangeSQL(sql)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Action != actUpdate || p.Where != "WHERE id IN (1, 2)" {
		t.Fatalf("plan = %+v", p)
	}
	snap := &Snapshot{Meta: testMeta(), Rows: []RowSnapshot{
		{Key: []string{"1"}, Values: map[string]*string{"id": ptr2("1"), "v": ptr2("'old'"), "n": ptr2("5")}},
		{Key: []string{"2"}, Values: map[string]*string{"id": ptr2("2"), "v": ptr2("NULL"), "n": ptr2("0")}},
	}}
	got := BuildSQLRollback(p, snap)
	want := "UPDATE `shop`.`cfg` SET `id` = 1, `v` = 'old', `n` = 5 WHERE `id` = 1;\n" +
		"UPDATE `shop`.`cfg` SET `id` = 2, `v` = NULL, `n` = 0 WHERE `id` = 2"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// DELETE：把原行按原值插回去。
func TestBuildSQLRollback_Delete(t *testing.T) {
	p, err := parseChangeSQL("DELETE FROM cfg WHERE id = 7")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	snap := &Snapshot{Meta: testMeta(), Rows: []RowSnapshot{
		{Key: []string{"7"}, Values: map[string]*string{"id": ptr2("7"), "v": ptr2("'x'"), "n": ptr2("-1")}},
	}}
	got := BuildSQLRollback(p, snap)
	want := "INSERT INTO `shop`.`cfg` (`id`, `v`, `n`) VALUES (7, 'x', -1)"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// INSERT：按执行后读回的主键删行。
func TestBuildSQLRollback_Insert(t *testing.T) {
	p, err := parseChangeSQL("INSERT INTO cfg (v, n) VALUES ('a', 1), ('b', 2)")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	snap := &Snapshot{Meta: testMeta()}
	if got := BuildSQLRollback(p, snap); got != "" {
		t.Fatalf("没有主键时不该生成回滚，got %q", got)
	}
	snap.InsertedKeys = []string{"11", "12"}
	got := BuildSQLRollback(p, snap)
	want := "DELETE FROM `shop`.`cfg` WHERE `id` IN (11, 12)"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// 无法自动生成时一律返回空串，而不是拼一条「看着能用」的语句。
func TestBuildSQLRollback_NoAutomatic(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		snap *Snapshot
	}{
		{"DDL", "ALTER TABLE cfg ADD COLUMN c INT", &Snapshot{Kind: "sql", Meta: testMeta(),
			Warning: "结构变更（DDL）的撤销语句无法从变更语句推导"}},
		{"无主键", "UPDATE cfg SET v = 1", &Snapshot{
			Meta: &adapter.TableMeta{Qualified: "`shop`.`cfg`", Quote: func(s string) string { return "`" + s + "`" }},
			Warning: "这张表没有主键或唯一索引", Truncated: false,
		}},
		{"命中行超限", "DELETE FROM cfg", &Snapshot{Meta: testMeta(), Truncated: true}},
		{"带子查询", "DELETE FROM cfg WHERE id IN (SELECT id FROM other)", nil},
	}
	for _, c := range cases {
		p, err := parseChangeSQL(c.sql)
		if err != nil {
			t.Fatalf("%s: parse: %v", c.name, err)
		}
		if got := BuildSQLRollback(p, c.snap); got != "" {
			t.Errorf("%s: must not generate rollback, got %q", c.name, got)
		}
	}
}

// INSERT ... SELECT / ON DUPLICATE KEY UPDATE 无法逐行定位，提交时就该被告知要手写。
func TestParseChangeSQL_InsertSpecialForms(t *testing.T) {
	// INSERT ... SELECT 现在可以回滚：执行前记下自增起点，回滚删掉这个区间
	p, err := parseChangeSQL("INSERT INTO cfg (id) SELECT id FROM other")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Why != "" {
		t.Fatalf("INSERT ... SELECT should be supported, why=%q", p.Why)
	}
	// ON DUPLICATE KEY UPDATE 会改写已存在的行，仍然不可回滚
	p, err = parseChangeSQL("INSERT INTO cfg (id) VALUES (1) ON DUPLICATE KEY UPDATE id = 2")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Why == "" {
		t.Fatal("INSERT ... ON DUPLICATE KEY UPDATE must carry a reason")
	}
	if IsInsertStatement("INSERT INTO cfg (id) SELECT id FROM other") != true {
		t.Fatal("still an insert statement")
	}
}

// DELETE ... LIMIT：回滚只还原这次删掉的那几行，所以快照要按 LIMIT 截取。
func TestParseChangeSQL_DeleteLimit(t *testing.T) {
	p, err := parseChangeSQL("DELETE FROM cfg WHERE n < 0 ORDER BY id LIMIT 5")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Action != actDelete || p.DeletedRows == nil || *p.DeletedRows != 5 {
		t.Fatalf("plan = %+v", p)
	}
}

// 整行定位：表上没有主键时按「全部列值」定位，NULL 用 IS NULL。
func TestBuildSQLRollback_NoPrimaryKey(t *testing.T) {
	meta := &adapter.TableMeta{
		Schema: "shop", Table: "log", Qualified: "`shop`.`log`",
		Quote: func(s string) string { return "`" + s + "`" },
		Columns: []adapter.ColumnMeta{
			{Name: "k", DataType: "varchar"},
			{Name: "v", DataType: "varchar"},
		},
	}
	p, err := parseChangeSQL("UPDATE log SET v = 'new' WHERE k = 'a'")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := p.locate(meta); got != locatorRow {
		t.Fatalf("locate = %s", got)
	}
	snap := &Snapshot{
		Kind: "sql", Meta: meta, Locator: locatorRow,
		Rows: []RowSnapshot{{Values: map[string]*string{"k": ptr2("'a'"), "v": ptr2("NULL")}}},
	}
	got := BuildSQLRollback(p, snap)
	want := "UPDATE `shop`.`log` SET `k` = 'a', `v` = NULL WHERE `k` = 'a' AND `v` IS NULL"
	if got != want {
		t.Fatalf("got://n%s//nwant://n%s", got, want)
	}
}

// 快照 SELECT 必须显式列出列名，且只带 WHERE（丢掉 ORDER / LIMIT）。
func TestSnapshotSelect(t *testing.T) {
	meta := testMeta()
	got := snapshotSelect(meta, "WHERE id = 1")
	want := "SELECT `id`, `v`, `n` FROM `shop`.`cfg` WHERE id = 1"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := snapshotSelect(meta, "WHERE id IN (SELECT id FROM o)"); got != "" {
		t.Fatalf("子查询的 WHERE 不能用来取快照，got %q", got)
	}
}

// 值转字面量：数字列从 []byte 还原成裸数字（MySQL 的 text 协议），其余转义成字符串。
func TestLiteralFor(t *testing.T) {
	num := adapter.ColumnMeta{Name: "n", DataType: "int"}
	str := adapter.ColumnMeta{Name: "v", DataType: "varchar"}
	cases := []struct {
		in   any
		col  adapter.ColumnMeta
		want string
	}{
		{[]byte("42"), num, "42"},
		{[]byte("42"), str, "'42'"},
		{[]byte("O'Reilly"), str, `'O\'Reilly'`},
		{nil, str, "NULL"},
		{int64(7), num, "7"},
		{true, str, "TRUE"},
		{"a\nb", str, "'a\nb'"},
	}
	for _, c := range cases {
		if got := literalFor(c.in, c.col); got != c.want {
			t.Errorf("literalFor(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func ptr2(s string) *string { return &s }

// 提交时的 Explain：Redis / Mongo 走各自的白名单，SQL 解析失败只降级不拒绝。
func TestPrepare(t *testing.T) {
	if _, _, err := Prepare("redis", "SET a 1\nHSET h f v"); err != nil {
		t.Fatalf("redis commands should be accepted: %v", err)
	}
	if _, _, err := Prepare("redis", "GET a"); err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("redis GET must be rejected, got %v", err)
	}
	if _, _, err := Prepare("mongodb", `db.users.updateOne({"_id": 1}, {"$set": {"a": 1}})`); err != nil {
		t.Fatalf("mongo update must be accepted: %v", err)
	}
	if _, _, err := Prepare("mongodb", `db.users.aggregate([])`); err == nil {
		t.Fatal("mongo aggregate must be rejected")
	}
	// SQL：解析不了不拒绝（它可能只是本项目解析器不支持的语法）
	if _, warn, err := Prepare("mysql", "UPDATE cfg SET v = 1 WHERE id = 1"); err != nil || warn != "" {
		t.Fatalf("sql: err=%v warn=%q", err, warn)
	}
}

// 结构变更（DDL）在提交阶段就判为不可回滚：它没有可推导的撤销语句。
func TestSnapshotSQL_DDLIsNotSubmittable(t *testing.T) {
	svc := &Service{}
	// 不连库：DDL 在解析阶段就返回，不会走到读表结构
	snap := svc.SnapshotSQL(nil, nil, "shop", "ALTER TABLE cfg ADD COLUMN c INT", DialectGeneric)
	if snap.Warning == "" {
		t.Fatal("DDL must carry a warning (no rollback can be generated)")
	}
	if !strings.Contains(snap.Warning, "结构变更") {
		t.Fatalf("warning = %q", snap.Warning)
	}
}

// 快照 → 回滚的端到端（无主键表）：用替身适配器提供表结构与行，
// 验证「按整行所有列值定位」的回滚确实能生成出来。
type snapshotStub struct {
	adapter.Adapter
	meta  *adapter.TableMeta
	rows  [][]any
	query string
	limit int
}

func (s *snapshotStub) TableMeta(context.Context, string, string) (*adapter.TableMeta, error) {
	return s.meta, nil
}

func (s *snapshotStub) QueryInDatabaseWithArgs(_ context.Context, _, sqlText string, _ []any, limit int) (*adapter.QueryResult, error) {
	s.query, s.limit = sqlText, limit
	res := &adapter.QueryResult{Columns: s.columnNames()}
	res.Rows = append(res.Rows, s.rows...)
	res.RowCount = len(res.Rows)
	return res, nil
}

func (s *snapshotStub) columnNames() []string {
	out := make([]string, 0, len(s.meta.Columns))
	for _, c := range s.meta.Columns {
		out = append(out, c.Name)
	}
	return out
}

func TestSnapshotSQL_NoPrimaryKeyUsesWholeRow(t *testing.T) {
	meta := &adapter.TableMeta{
		Schema: "shop", Table: "log", Qualified: "`shop`.`log`",
		Quote: func(v string) string { return "`" + v + "`" },
		Columns: []adapter.ColumnMeta{
			{Name: "k", DataType: "varchar"}, {Name: "v", DataType: "varchar"},
		},
	}
	stub := &snapshotStub{meta: meta, rows: [][]any{{[]byte("a"), []byte("old")}}}
	svc := &Service{}
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", "UPDATE log SET v = 'new' WHERE k = 'a'", DialectGeneric)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if snap.Locator != locatorRow || len(snap.Rows) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !strings.Contains(stub.query, "FROM `shop`.`log` WHERE k = 'a'") {
		t.Fatalf("snapshot query = %q", stub.query)
	}
	// 落库形态要带上方言，回滚时重建引号才不会错
	if snap.StoredMeta == nil || snap.StoredMeta.Dialect != "mysql" {
		t.Fatalf("stored meta = %+v", snap.StoredMeta)
	}
	// 回滚：落库副本还原出来的表结构也能拼出正确语句
	restored := &Snapshot{Kind: "sql", Locator: snap.Locator, Rows: snap.Rows, StoredMeta: snap.StoredMeta}
	p, err := parseChangeSQL("UPDATE log SET v = 'new' WHERE k = 'a'")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := BuildSQLRollback(p, restored)
	if !strings.Contains(got, "WHERE `k` = 'a' AND `v` = 'old'") {
		t.Fatalf("rollback = %q", got)
	}
}

// 可回滚行数上限由 Service.MaxSnapshotRows 决定（生产环境来自 CHANGE_SNAPSHOT_MAX_ROWS）：
// 超过上限判为「无法自动回滚」且提示里带上限值；取原值的 SELECT 带 LIMIT 上限 +1。
func TestSnapshotSQL_MaxRowsConfigurable(t *testing.T) {
	meta := &adapter.TableMeta{
		Schema: "shop", Table: "cfg", Qualified: "`shop`.`cfg`",
		Quote: func(v string) string { return "`" + v + "`" },
		Columns: []adapter.ColumnMeta{
			{Name: "id", DataType: "int"}, {Name: "v", DataType: "varchar"},
		},
		Key: []string{"id"},
	}
	rows := func(n int) [][]any {
		out := make([][]any, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, []any{int64(i + 1), []byte("old")})
		}
		return out
	}
	svc := &Service{MaxSnapshotRows: 3}
	stub := &snapshotStub{meta: meta, rows: rows(4)}
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", "UPDATE cfg SET v = 'new'", DialectGeneric)
	if !snap.Truncated || !strings.Contains(snap.Warning, "超过 3 条") {
		t.Fatalf("over limit: truncated=%v warning=%q", snap.Truncated, snap.Warning)
	}
	if stub.limit != 4 {
		t.Fatalf("snapshot query limit = %d, want max+1 = 4", stub.limit)
	}
	if rb := BuildSQLRollback(mustParse(t, "UPDATE cfg SET v = 'new'"), snap); rb != "" {
		t.Fatalf("truncated snapshot must not produce a rollback: %q", rb)
	}

	// 恰好等于上限：全部保留，回滚逐行生成
	stub = &snapshotStub{meta: meta, rows: rows(3)}
	snap = svc.SnapshotSQL(context.Background(), stub, "shop", "UPDATE cfg SET v = 'new'", DialectGeneric)
	if snap.Truncated || snap.Warning != "" || len(snap.Rows) != 3 {
		t.Fatalf("at limit: %+v", snap)
	}
	if rb := BuildSQLRollback(mustParse(t, "UPDATE cfg SET v = 'new'"), snap); strings.Count(rb, "UPDATE `shop`.`cfg` SET") != 3 {
		t.Fatalf("rollback = %q", rb)
	}

	// 零值 Service 用默认上限（与配置缺省一致）
	if (&Service{}).snapshotMaxRows() != DefaultMaxSnapshotRows {
		t.Fatal("zero-value Service must use DefaultMaxSnapshotRows")
	}
	stub = &snapshotStub{meta: meta, rows: nil}
	_ = (&Service{}).SnapshotSQL(context.Background(), stub, "shop", "UPDATE cfg SET v = 'new'", DialectGeneric)
	if stub.limit != DefaultMaxSnapshotRows+1 {
		t.Fatalf("default snapshot query limit = %d, want %d", stub.limit, DefaultMaxSnapshotRows+1)
	}
}

func mustParse(t *testing.T, sql string) *plan {
	t.Helper()
	p, err := parseChangeSQL(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	return p
}
