package changesvc

import (
	"context"
	"strings"
	"testing"
	"time"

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
	{"DDL", "ALTER TABLE cfg DROP COLUMN c", &Snapshot{Kind: "sql", Meta: testMeta(),
		Warning: "这类结构变更无法由平台生成可执行的回滚语句"}},
		{"无主键", "UPDATE cfg SET v = 1", &Snapshot{
			Meta:    &adapter.TableMeta{Qualified: "`shop`.`cfg`", Quote: func(s string) string { return "`" + s + "`" }},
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
	// REPLACE 命中唯一键时会删旧行，平台没拍旧行的快照
	p, err = parseChangeSQL("REPLACE INTO cfg (id) VALUES (1)")
	if err != nil || p.Why == "" || !strings.Contains(p.Why, "REPLACE INTO") {
		t.Fatalf("REPLACE INTO must carry a Why, got %+v err=%v", p, err)
	}
	if IsInsertStatement("INSERT INTO cfg (id) SELECT id FROM other") != true {
		t.Fatal("still an insert statement")
	}
	// 带 Why 的 INSERT 平台回滚不了，不能走「执行后补主键」那条路
	if IsInsertStatement("INSERT INTO cfg (id) VALUES (1) ON DUPLICATE KEY UPDATE id = 2") {
		t.Fatal("INSERT ... ON DUPLICATE KEY UPDATE must not count as a plain insert")
	}
	if IsInsertStatement("ALTER TABLE cfg ADD COLUMN a INT") {
		t.Fatal("DDL must not count as an insert")
	}
	if p.DDL || p.Why == "" {
		t.Fatal("ON DUPLICATE KEY UPDATE must carry Why, not DDL")
	}
	if BuildSQLRollback(p, &Snapshot{}) != "" {
		t.Fatal("statement without derivable rollback must not get one")
	}
}

// 整行定位：表上没有主键时按「全部列值」定位，NULL 用 IS NULL；
// 被 SET 改过的列（v）必须排除——执行后 `v` 已不是原值，拿它找行永远找不到。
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
	want := "UPDATE `shop`.`log` SET `k` = 'a', `v` = NULL WHERE `k` = 'a'"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// 快照 SELECT 必须显式列出列名，且只带 WHERE（丢掉 ORDER / LIMIT）。
// 子查询判定按整词、且跳过字符串与注释：`selected_at` / `'SELECT'` 不能误拒。
func TestSnapshotSelect(t *testing.T) {
	meta := testMeta()
	got := snapshotSelect(meta, "WHERE id = 1", false)
	want := "SELECT `id`, `v`, `n` FROM `shop`.`cfg` WHERE id = 1"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	for _, w := range []string{
		"WHERE id IN (SELECT id FROM o)",
		"WHERE id IN (SELECT(id) FROM o)",               // 无空格的子查询
		"WHERE id = 1 AND id IN (SELECT id FROM o)",     // 子查询不在开头
		"WHERE id = 1 OR id IN (SELECT id FROM o)",      //
		"WHERE EXISTS (SELECT 1 FROM o WHERE o.id = 1)", //
		"WHERE id IN (/* x */ SELECT id FROM o)",        // 注释后面
	} {
		if got := snapshotSelect(meta, w, false); got != "" {
			t.Errorf("子查询的 WHERE 不能用来取快照：%q → %q", w, got)
		}
	}
	for _, w := range []string{
		"WHERE selected_at > '2020-01-01'",
		"WHERE v = 'SELECT me' AND n = 1",
		"WHERE v = '-- SELECT' AND n = 1",
	} {
		if got := snapshotSelect(meta, w, false); got == "" {
			t.Errorf("不是子查询的 WHERE 被误拒：%q", w)
		}
	}
	// MySQL 的 `#` 是注释：注释里的 SELECT 不算；PG 下 `#` 是普通字符，`# SELECT` 后的算关键字
	if got := snapshotSelect(meta, "WHERE n = 1 # SELECT nothing", true); got == "" {
		t.Error("MySQL 行注释里的 SELECT 被误判为子查询")
	}
	if got := snapshotSelect(meta, "WHERE n = 1 # SELECT nothing", false); got != "" {
		t.Error("PostgreSQL 下 `#` 不是注释，SELECT 应被判为子查询")
	}
}

// DELETE ... ORDER BY ... LIMIT（只有 MySQL 有）：回滚只还原这次删掉的那几行，所以快照要按同样的顺序截取。
// 没有 ORDER BY 的 LIMIT 必须拒绝：数据库自己选 n 行删，快照取到的不保证是同一批。
func TestParseChangeSQL_DeleteLimit(t *testing.T) {
	// PostgreSQL 不支持 DELETE ... LIMIT：解析阶段就拒，不等快照 SELECT 到库里报语法错
	if _, err := parseChangeSQL("DELETE FROM cfg WHERE n < 0 ORDER BY id LIMIT 5", DialectGeneric); err == nil ||
		!strings.Contains(err.Error(), "PostgreSQL 不支持") {
		t.Fatalf("PG DELETE ... LIMIT must be rejected: %v", err)
	}
	p, err := parseChangeSQL("DELETE FROM cfg WHERE n < 0 ORDER BY id DESC LIMIT 5", DialectMySQL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Action != actDelete || p.DeletedRows == nil || *p.DeletedRows != 5 {
		t.Fatalf("plan = %+v", p)
	}
	if p.OrderBy != "ORDER BY id DESC" {
		t.Fatalf("OrderBy = %q", p.OrderBy)
	}
	if p.Where != "WHERE n < 0" {
		t.Fatalf("Where = %q", p.Where)
	}
	// 片段尾部的行注释不能被吞进 ORDER BY：`ORDER BY id -- x\nLIMIT 5`
	p, err = parseChangeSQL("DELETE FROM cfg WHERE n < 0 ORDER BY id -- 按主键\nLIMIT 5", DialectMySQL)
	if err != nil {
		t.Fatalf("parse (trailing line comment): %v", err)
	}
	if p.OrderBy != "ORDER BY id" || p.Where != "WHERE n < 0" {
		t.Fatalf("OrderBy = %q Where = %q", p.OrderBy, p.Where)
	}
	p, err = parseChangeSQL("DELETE FROM cfg WHERE n < 0 ORDER BY id # 按主键\nLIMIT 5", DialectMySQL)
	if err != nil {
		t.Fatalf("parse (mysql hash comment): %v", err)
	}
	if p.OrderBy != "ORDER BY id" {
		t.Fatalf("OrderBy = %q", p.OrderBy)
	}

	for _, sql := range []string{
		"DELETE FROM cfg WHERE n < 0 LIMIT 5",
		"DELETE FROM cfg LIMIT 1",
	} {
		_, err := parseChangeSQL(sql, DialectMySQL)
		if err == nil || !strings.Contains(err.Error(), "ORDER BY") {
			t.Errorf("%q: 没有 ORDER BY 的 LIMIT 必须被拒绝，got err=%v", sql, err)
		}
	}
}

// 值转字面量：数字列从 []byte 还原成裸数字（MySQL 的 text 协议），其余转义成字符串。
func TestLiteralFor(t *testing.T) {
	num := adapter.ColumnMeta{Name: "n", DataType: "int"}
	str := adapter.ColumnMeta{Name: "v", DataType: "varchar"}
	ts := adapter.ColumnMeta{Name: "t", DataType: "timestamp"}
	tstz := adapter.ColumnMeta{Name: "tz", DataType: "timestamptz"}
	date := adapter.ColumnMeta{Name: "d", DataType: "date"}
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
		// 时间列：MySQL 不认 RFC3339（Error 1292），必须用库自己的写法
		{time.Date(2025, 8, 18, 16, 27, 18, 0, time.UTC), ts, "'2025-08-18 16:27:18'"},
		{time.Date(2025, 8, 18, 0, 0, 0, 0, time.UTC), date, "'2025-08-18 00:00:00'"},
		{time.Date(2025, 8, 18, 16, 27, 18, 123456000, time.UTC), ts, "'2025-08-18 16:27:18.123456'"},
		{"2025-08-18T16:27:18Z", ts, "'2025-08-18 16:27:18'"},
		// 小数秒必须原样保留：驱动 normalizeRow 给的是 RFC3339（Nano），
		// 之前的实现经 time.Parse(RFC3339) 再格式化，微秒被丢掉，回滚静默失真
		{"2026-12-01T06:05:52.704264Z", ts, "'2026-12-01 06:05:52.704264'"},
		{"2026-12-01T06:05:52.704264+00:00", ts, "'2026-12-01 06:05:52.704264'"},
		{"2026-12-01T06:05:52.704264+00", ts, "'2026-12-01 06:05:52.704264'"},
		{"2026-12-01T06:05:52.7+08:00", ts, "'2026-12-01 06:05:52.7'"},
		{[]byte("2026-12-01T06:05:52.704264Z"), ts, "'2026-12-01 06:05:52.704264'"},
		// timestamptz 必须保留偏移：摘掉偏移会让 timestamptz 按会话时区解释，
		// 回滚后时刻整体平移（UTC+8 的机器上偏 8 小时）。见 timeLiteralTZ。
		{"2026-12-01T14:05:52.704264+08:00", tstz, "'2026-12-01 14:05:52.704264+08:00'"},
		{"2026-12-01T06:05:52.704264Z", tstz, "'2026-12-01 06:05:52.704264Z'"},
		{time.Date(2026, 12, 1, 14, 5, 52, 704264000, time.FixedZone("CST", 8*3600)), tstz,
			"'2026-12-01 14:05:52.704264+08:00'"},
		// timestamp without time zone 仍摘偏移：它存钟面值
		{"2026-12-01T14:05:52.704264+08:00", ts, "'2026-12-01 14:05:52.704264'"},
		// 非时间列上的同形字符串不动：拿时间类型建模的常量列可能长这样
		{"2025-08-18T16:27:18Z", str, "'2025-08-18T16:27:18Z'"},
	}
	for _, c := range cases {
		if got := literalFor(c.in, c.col); got != c.want {
			t.Errorf("literalFor(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// 回滚语句（UPDATE 还原 / DELETE 重插）里的小数秒一位都不能少：这是「回滚后时间变整秒」
// 的直接症状，两种方言的写法相同，只剩存储精度差异。
func TestBuildTableRollback_KeepsFractionalSeconds(t *testing.T) {
	col := adapter.ColumnMeta{Name: "updated_at", DataType: "timestamptz"}
	for _, mysql := range []bool{true, false} {
		snap := rowsToSnapshots(
			&adapter.TableMeta{Columns: []adapter.ColumnMeta{{Name: "id", DataType: "bigint"}, col}, Key: []string{"id"}},
			[]string{"id", "updated_at"},
			[][]any{{int64(1), "2026-12-01T06:05:52.704264Z"}},
			mysql,
		)
		// timestamptz 保留偏移（Z 也是偏移）：摘掉它会让 timestamptz 按会话时区解释，
		// 回滚后时刻整体平移——比丢小数秒更隐蔽
		if got, want := *snap[0].Values["updated_at"], "'2026-12-01 06:05:52.704264Z'"; got != want {
			t.Fatalf("normalizeRow 后的小数秒 / 偏移丢了：got %q, want %q", got, want)
		}
	}
}

// 存量快照的兜底：迁移前落库的时间值都是 RFC3339，两种方言都要改写成库形态。
func TestRollbackValueLiteral_LegacyTime(t *testing.T) {
	meta := &adapter.TableMeta{
		Schema: "test", Table: "test_db", Qualified: "`test`.`test_db`",
		Quote:   func(s string) string { return "`" + s + "`" },
		Columns: []adapter.ColumnMeta{{Name: "id", DataType: "bigint"}, {Name: "create_time", DataType: "datetime"}},
		Key:     []string{"id"},
	}
	old := "'2025-08-18T16:27:18Z'"
	rows := []RowSnapshot{{Values: map[string]*string{"id": ptr2("1957358630901223426"), "create_time": &old}}}
	got := buildTableRollback(actDelete, meta, "key", rows, nil, "", true)
	want := "INSERT INTO `test`.`test_db` (`id`, `create_time`) VALUES (1957358630901223426, '2025-08-18 16:27:18')"
	if got != want {
		t.Fatalf("rollback = %q, want %q", got, want)
	}
	// PostgreSQL 同样改写：RFC3339 里的偏移叠加 timestamptz 语义会让落库时刻整体平移
	if got, want := rollbackValueLiteral(rows[0], meta.Columns[1], false), "'2025-08-18 16:27:18'"; got != want {
		t.Fatalf("pg rollback literal = %q, want %q", got, want)
	}
	// 带小数秒与偏移的存量值：尾巴摘干净、秒后数字一位不动
	legacy := "'2026-12-01T06:05:52.704264+00'"
	r2 := RowSnapshot{Values: map[string]*string{"create_time": &legacy}}
	if got, want := rollbackValueLiteral(r2, meta.Columns[1], false), "'2026-12-01 06:05:52.704264'"; got != want {
		t.Fatalf("legacy fractional = %q, want %q", got, want)
	}
	// 同一份存量值落在 timestamptz 列上则保留偏移：摘掉会让时刻按会话时区平移
	tstz := adapter.ColumnMeta{Name: "create_time", DataType: "timestamptz"}
	if got, want := rollbackValueLiteral(r2, tstz, false), "'2026-12-01 06:05:52.704264+00'"; got != want {
		t.Fatalf("legacy fractional (timestamptz) = %q, want %q", got, want)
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

// 不支持的结构变更（删列 / 改列 / 建索引）在提交阶段就判为不可回滚：它没有可推导的撤销语句。
func TestSnapshotSQL_DDLIsNotSubmittable(t *testing.T) {
	svc := &Service{}
	cases := []struct{ sql, want string }{
		{"ALTER TABLE cfg DROP COLUMN c", "不支持「DROP」"},
		{"ALTER TABLE cfg MODIFY c BIGINT", "不支持「MODIFY」"},
		{"ALTER TABLE cfg ADD FOREIGN KEY (c) REFERENCES t (id)", "不支持 ADD FOREIGN"},
		{"ALTER TABLE cfg ADD COLUMN IF NOT EXISTS c INT", "IF NOT EXISTS"},
		{"CREATE INDEX IF NOT EXISTS idx ON cfg (c)", "IF NOT EXISTS"},
		{"CREATE TABLE IF NOT EXISTS cfg (id INT)", "IF NOT EXISTS"},
		{"CREATE TABLE cfg LIKE other", "LIKE"},
		{"RENAME TABLE cfg TO cfg2", "结构变更"},
	}
	// 不连库：不支持的 DDL 在解析阶段就返回，不会走到读表结构
	for _, c := range cases {
		snap := svc.SnapshotSQL(nil, nil, "shop", c.sql, DialectGeneric)
		if snap.Warning == "" {
			t.Fatalf("%s: DDL must carry a warning (no rollback can be generated)", c.sql)
		}
		if !strings.Contains(snap.Warning, c.want) {
			t.Fatalf("%s: warning = %q, want contains %q", c.sql, snap.Warning, c.want)
		}
	}
}

// 受支持的结构变更（新增字段 / 建表）不需要连库读表结构：回滚只看语句本身。
func TestSnapshotSQL_SupportedDDL(t *testing.T) {
	svc := &Service{}
	for _, sql := range []string{
		"ALTER TABLE cfg ADD COLUMN c INT",
		"ALTER TABLE shop.cfg ADD COLUMN a INT NOT NULL DEFAULT 0 COMMENT 'x', ADD COLUMN b DECIMAL(10,2)",
		"CREATE TABLE cfg (id INT PRIMARY KEY)",
	} {
		snap := svc.SnapshotSQL(nil, nil, "shop", sql, DialectGeneric)
		if snap.Warning != "" {
			t.Fatalf("%s: warning = %q", sql, snap.Warning)
		}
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

// 目标表起了别名（`DELETE FROM cfg d WHERE d.id = 7`）：取原值的 SELECT 必须带 `FROM 表 别名`、
// 列清单用别名限定，否则 WHERE 里的 d.id 指向一张没定义的表。
func TestSnapshotSQL_TargetAlias(t *testing.T) {
	meta := testMeta()
	stub := &snapshotStub{meta: meta, rows: [][]any{{int64(7), []byte("x"), int64(-1)}}}
	svc := &Service{}
	p, err := parseChangeSQL("DELETE FROM shop.cfg d WHERE d.id = 7", DialectMySQL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", "DELETE FROM shop.cfg d WHERE d.id = 7", DialectMySQL)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	want := "SELECT d.`id`, d.`v`, d.`n` FROM shop.cfg d WHERE d.id = 7"
	if stub.query != want {
		t.Fatalf("query = %q, want %q", stub.query, want)
	}
	if got := BuildSQLRollback(p, snap); !strings.HasPrefix(got, "INSERT INTO `shop`.`cfg`") {
		t.Fatalf("rollback = %q", got)
	}
}

// 别名 + ORDER BY / LIMIT（MySQL）：ORDER BY 里的别名限定符也要跟着走。
func TestSnapshotSQL_TargetAliasDeleteLimit(t *testing.T) {
	stub := &snapshotStub{meta: testMeta(), rows: [][]any{{int64(7), []byte("x"), int64(-1)}}}
	svc := &Service{}
	snap := svc.SnapshotSQL(context.Background(), stub, "shop",
		"DELETE FROM shop.cfg d WHERE d.n < 0 ORDER BY d.id LIMIT 5", DialectMySQL)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	want := "SELECT d.`id`, d.`v`, d.`n` FROM shop.cfg d WHERE d.n < 0 ORDER BY d.id LIMIT 5"
	if stub.query != want {
		t.Fatalf("query = %q, want %q", stub.query, want)
	}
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
	// 定位只用没被改的列 k：v 已被 SET 改成 'new'，拿原值 'old' 去找永远找不到
	if !strings.HasSuffix(got, "WHERE `k` = 'a'") || strings.Contains(got, "AND `v`") {
		t.Fatalf("rollback = %q", got)
	}
	if !strings.Contains(got, "SET `k` = 'a', `v` = 'old'") {
		t.Fatalf("rollback 应把 v 还原成原值：%q", got)
	}
}

// 无主键且全部列都被改：没有任何列能用来定位行，提交时就拒绝并说明原因。
func TestSnapshotSQL_NoPrimaryKeyAllColumnsSet(t *testing.T) {
	meta := &adapter.TableMeta{
		Schema: "shop", Table: "log", Qualified: "`shop`.`log`",
		Quote:   func(v string) string { return "`" + v + "`" },
		Columns: []adapter.ColumnMeta{{Name: "k"}, {Name: "v"}},
	}
	stub := &snapshotStub{meta: meta}
	svc := &Service{}
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", "UPDATE log SET k = 'b', v = 'new' WHERE k = 'a'", DialectGeneric)
	if !strings.Contains(snap.Warning, "没有主键") || stub.query != "" {
		t.Fatalf("全部列都改时应拒绝且不查库：warning=%q query=%q", snap.Warning, stub.query)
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

// DELETE ... ORDER BY ... LIMIT 的排序必须是主键列：按非唯一列排序时并列取值的顺序由数据库决定。
func TestSnapshotSQL_DeleteLimitOrderByMustBeKey(t *testing.T) {
	meta := testMeta() // 主键 id
	stub := &snapshotStub{meta: meta}
	svc := &Service{}
	sql := "DELETE FROM cfg WHERE n < 0 ORDER BY n DESC LIMIT 5"
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", sql, DialectMySQL)
	if !strings.Contains(snap.Warning, "ORDER BY 只能用主键列") || stub.query != "" {
		t.Fatalf("warning = %q query = %q", snap.Warning, stub.query)
	}
	// 带引号 / 带 ASC / 带表限定符的主键排序都接受，快照 SQL 带 ORDER BY 与 LIMIT
	for _, orderBy := range []string{"ORDER BY id", "ORDER BY `id` DESC", "ORDER BY id ASC", "ORDER BY cfg.id", "ORDER BY `cfg`.`id`"} {
		stub := &snapshotStub{meta: meta}
		snap := svc.SnapshotSQL(context.Background(), stub, "shop", "DELETE FROM cfg WHERE n < 0 "+orderBy+" LIMIT 5", DialectMySQL)
		if snap.Warning != "" || len(snap.Rows) != 0 {
			t.Fatalf("%s: warning = %q", orderBy, snap.Warning)
		}
		want := "SELECT `id`, `v`, `n` FROM `shop`.`cfg` WHERE n < 0 " + orderBy + " LIMIT 5"
		if stub.query != want {
			t.Fatalf("query = %q, want %q", stub.query, want)
		}
	}
	// 没有主键的表直接拒绝
	noKey := *meta
	noKey.Key = nil
	stub = &snapshotStub{meta: &noKey}
	snap = svc.SnapshotSQL(context.Background(), stub, "shop", "DELETE FROM cfg WHERE n < 0 ORDER BY id LIMIT 5", DialectMySQL)
	if !strings.Contains(snap.Warning, "没有主键") {
		t.Fatalf("warning = %q", snap.Warning)
	}
	// 键列可空（可空的唯一索引被当成键）：多个 NULL 之间没有顺序，同样拒绝。
	// 适配器现在不会把可空列选成键，这里兜的是存量快照与测试替身。
	nullableKey := *meta
	nullableKey.Columns = []adapter.ColumnMeta{{Name: "id", DataType: "int", Nullable: true}, {Name: "v"}, {Name: "n"}}
	stub = &snapshotStub{meta: &nullableKey}
	snap = svc.SnapshotSQL(context.Background(), stub, "shop", "DELETE FROM cfg WHERE n < 0 ORDER BY id LIMIT 5", DialectMySQL)
	if !strings.Contains(snap.Warning, "可空的唯一索引") || stub.query != "" {
		t.Fatalf("warning = %q query = %q", snap.Warning, stub.query)
	}
}

// 键值是 NULL 的行不按键定位（`k = NULL` 匹配不到任何行），退回整行且键列也排除
// （`v IS NULL` 命中的是所有键为 NULL 的行）；整行也定位不到就提交时拒绝。
func TestSnapshotSQL_NullKeyFallsBackToRow(t *testing.T) {
	svc := &Service{}
	meta := &adapter.TableMeta{
		Schema: "shop", Table: "cfg", Qualified: "`shop`.`cfg`",
		Quote:   func(v string) string { return "`" + v + "`" },
		Key:     []string{"v"},
		Columns: []adapter.ColumnMeta{{Name: "id", DataType: "int"}, {Name: "v", DataType: "int"}, {Name: "n", DataType: "int"}},
	}
	stub := &snapshotStub{meta: meta, rows: [][]any{{[]byte("7"), nil, []byte("1")}}}
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", "UPDATE cfg SET n = 2 WHERE n < 0", DialectGeneric)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	rb := BuildSQLRollback(mustParseD(t, "UPDATE cfg SET n = 2 WHERE n < 0", DialectGeneric), snap)
	where := rb[strings.Index(rb, "WHERE "):]
	if where != "WHERE `id` = 7" {
		t.Fatalf("rollback = %q", rb)
	}
	// 两行键值都是 NULL、其余未改列取值相同：整行定位也分不开，拒绝
	stub2 := &snapshotStub{meta: meta, rows: [][]any{{[]byte("7"), nil, []byte("1")}, {[]byte("7"), nil, []byte("1")}}}
	snap = svc.SnapshotSQL(context.Background(), stub2, "shop", "UPDATE cfg SET n = 2 WHERE n < 0", DialectGeneric)
	if !strings.Contains(snap.Warning, "取值完全相同") {
		t.Fatalf("warning = %q", snap.Warning)
	}
	// 键为 NULL（键列因此被排除）且其余列全被改：整行定位一列不剩，回滚生成不出来——提交时就要拒，不能等执行后
	stub3 := &snapshotStub{meta: meta, rows: [][]any{{[]byte("7"), nil, []byte("1")}}}
	snap = svc.SnapshotSQL(context.Background(), stub3, "shop", "UPDATE cfg SET n = 2, id = 3 WHERE n < 0", DialectGeneric)
	if !strings.Contains(snap.Warning, "主键值是 NULL") {
		t.Fatalf("warning = %q", snap.Warning)
	}
	if BuildSQLRollback(mustParseD(t, "UPDATE cfg SET n = 2, id = 3 WHERE n < 0", DialectGeneric), snap) != "" {
		t.Fatal("rejected snapshot must not produce a rollback")
	}
}

// 没有主键、且未被修改的列在这一行全是 NULL：回滚只能按「列 IS NULL」定位，会命中所有这些列为
// NULL 的行（包括快照外的），提交时拒绝。有任意一列有确定取值时按整行定位（固有精度，另见 locatorRow）。
func TestSnapshotSQL_NoKeyAllNullPredicateRejected(t *testing.T) {
	svc := &Service{}
	meta := &adapter.TableMeta{
		Schema: "shop", Table: "log", Qualified: "`shop`.`log`",
		Quote:   func(v string) string { return "`" + v + "`" },
		Columns: []adapter.ColumnMeta{{Name: "k", DataType: "int"}, {Name: "v", DataType: "text"}, {Name: "n", DataType: "int"}},
	}
	// k、n 都是 NULL，v 被改：一列确定取值都没有
	stub := &snapshotStub{meta: meta, rows: [][]any{{nil, []byte("x"), nil}}}
	snap := svc.SnapshotSQL(context.Background(), stub, "shop", "UPDATE log SET v = 'z' WHERE v = 'x'", DialectGeneric)
	if !strings.Contains(snap.Warning, "全部是 NULL") {
		t.Fatalf("warning = %q", snap.Warning)
	}
	// k 是 NULL 但 n 有值：谓词 `n = 1` 有确定取值，放行（快照外同为 n = 1 的行会被一并还原，是整行定位的固有精度）
	stub2 := &snapshotStub{meta: meta, rows: [][]any{{nil, []byte("x"), []byte("1")}}}
	snap = svc.SnapshotSQL(context.Background(), stub2, "shop", "UPDATE log SET v = 'z' WHERE v = 'x'", DialectGeneric)
	if snap.Warning != "" {
		t.Fatalf("warning = %q", snap.Warning)
	}
	rb := BuildSQLRollback(mustParseD(t, "UPDATE log SET v = 'z' WHERE v = 'x'", DialectGeneric), snap)
	if !strings.HasSuffix(rb, "WHERE `k` IS NULL AND `n` = 1") {
		t.Fatalf("rollback = %q", rb)
	}
	// 谓词以 IS NULL 结尾但有确定取值（k = 1 AND n IS NULL）：不能按结尾误判成「全部是 NULL」
	stub2b := &snapshotStub{meta: meta, rows: [][]any{{[]byte("1"), []byte("x"), nil}}}
	snap = svc.SnapshotSQL(context.Background(), stub2b, "shop", "UPDATE log SET v = 'z' WHERE v = 'x'", DialectGeneric)
	if snap.Warning != "" || !strings.HasSuffix(BuildSQLRollback(mustParseD(t, "UPDATE log SET v = 'z' WHERE v = 'x'", DialectGeneric), snap), "WHERE `k` = 1 AND `n` IS NULL") {
		t.Fatalf("warning = %q", snap.Warning)
	}
	// 键值是 NULL、其余列也全是 NULL：键列被排除后谓词同样只剩 IS NULL，拒绝
	keyed := *meta
	keyed.Key = []string{"k"}
	stub3 := &snapshotStub{meta: &keyed, rows: [][]any{{nil, nil, nil}}}
	snap = svc.SnapshotSQL(context.Background(), stub3, "shop", "UPDATE log SET v = 'z'", DialectGeneric)
	if !strings.Contains(snap.Warning, "全部是 NULL") {
		t.Fatalf("warning = %q", snap.Warning)
	}
}

// DELETE ... LIMIT 的 OFFSET / 占位符在解析阶段拒绝：快照取不到跳过的行，也不知道取几行。
func TestParseChangeSQL_DeleteLimitOffsetAndPlaceholder(t *testing.T) {
	for _, c := range []struct{ sql, must string }{
		{"DELETE FROM cfg WHERE n < 0 ORDER BY id LIMIT 5 OFFSET 10", "OFFSET"},
		{"DELETE FROM cfg WHERE n < 0 ORDER BY id LIMIT 10, 5", "OFFSET"},
		{"DELETE FROM cfg WHERE n < 0 ORDER BY id LIMIT ?", "整数字面量"},
		{"DELETE FROM cfg WHERE n < 0 ORDER BY id LIMIT 2 + 3", "整数字面量"},
		{"DELETE FROM cfg WHERE n < 0 ORDER BY id LIMIT -1", "整数字面量"},
	} {
		_, err := parseChangeSQL(c.sql, DialectMySQL)
		if err == nil || !strings.Contains(err.Error(), c.must) {
			t.Errorf("%s: want error containing %q, got %v", c.sql, c.must, err)
		}
	}
}
