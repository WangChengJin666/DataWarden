package changesvc

import (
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
	if p.Action != actUpdate || p.Where != "WHERE id in (1, 2)" {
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
		{"DDL", "ALTER TABLE cfg ADD COLUMN c INT", &Snapshot{Meta: testMeta()}},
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
	p, err := parseChangeSQL("INSERT INTO cfg (id) SELECT id FROM other")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Why == "" {
		t.Fatal("INSERT ... SELECT must carry a reason")
	}
	if IsInsertStatement("INSERT INTO cfg (id) SELECT id FROM other") != true {
		t.Fatal("still an insert statement")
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
