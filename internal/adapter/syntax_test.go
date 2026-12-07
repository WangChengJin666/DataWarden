package adapter

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// TestHeadWordOf 钉住头词解析：跳过注释、忽略大小写、遇到非标识字符就停。
//
// 头词只用在「isDDLNotExplainable」这一处（判断 EXPLAIN 的 1064 是不是 DDL 引起的），
// 但判错的方向很不友好：把 SELECT 判成 DDL 会让语法错被静默放过。
func TestHeadWordOf(t *testing.T) {
	cases := []struct {
		sql  string
		want string
	}{
		{"CREATE TABLE t (a int)", "CREATE"},
		{"create table t (a int)", "CREATE"},
		{"  \n\tALTER TABLE t ADD COLUMN b int", "ALTER"},
		{"-- 建表\nCREATE TABLE t (a int)", "CREATE"},
		{"/* 建表 */ CREATE TABLE t (a int)", "CREATE"},
		{"/* 未闭合\nCREATE TABLE t", ""},
		{"-- 只有注释", ""},
		{"", ""},
		{"(SELECT 1) UNION (SELECT 2)", ""},
		{"SELECT 1", "SELECT"},
	}
	for _, c := range cases {
		if got := headWordOf(c.sql); got != c.want {
			t.Errorf("headWordOf(%q) = %q，期望 %q", c.sql, got, c.want)
		}
	}
}

// TestIsDDLNotExplainable 钉住「EXPLAIN 报 1064 时要不要当作 DDL 放过」。
//
// 这是整条连库校验里最需要精确的一条：
//   - 放过一个真语法错（`CREATE TABEL x`）→ 用户提交了错语句，工单执行时才失败；
//   - 不放过一个 DDL（`CREATE TABLE x`）→ 用户在任何情况下都提交不了表结构工单。
//
// 后者更严重（拦死功能），所以判据是「1064 + DDL 头词」，两者都必须成立。
func TestIsDDLNotExplainable(t *testing.T) {
	syntaxErr := &mysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax"}
	otherErr := &mysql.MySQLError{Number: 1146, Message: "Table 'shop.orders' doesn't exist"}

	cases := []struct {
		name string
		sql  string
		err  error
		want bool
	}{
		{"DDL 且是语法错 → 放过", "CREATE TABLE t (a int)", syntaxErr, true},
		{"DDL 且是语法错（ALTER）", "ALTER TABLE t ADD b int", syntaxErr, true},
		{"DDL 但是别的错 → 不放过", "CREATE TABLE t (a int)", otherErr, false},
		{"非 DDL 的语法错 → 不放过", "SELEC * FORM t", syntaxErr, false},
		{"非 DDL 的表不存在 → 不放过", "SELECT * FROM nope", otherErr, false},
		{"非 MySQL 错误 → 不放过", "CREATE TABLE t (a int)", errors.New("boom"), false},
		{"注释开头的 DDL", "-- x\nCREATE TABLE t (a int)", syntaxErr, true},
	}
	for _, c := range cases {
		if got := isDDLNotExplainable(c.sql, c.err); got != c.want {
			t.Errorf("%s: isDDLNotExplainable(%q) = %v，期望 %v", c.name, c.sql, got, c.want)
		}
	}
}

// TestIsMySQLSyntaxError 钉住错误码判定走的是类型断言，不是字符串匹配。
func TestIsMySQLSyntaxError(t *testing.T) {
	if !isMySQLSyntaxError(&mysql.MySQLError{Number: 1064}) {
		t.Error("1064 应判为语法错误")
	}
	if isMySQLSyntaxError(&mysql.MySQLError{Number: 1146}) {
		t.Error("1146（表不存在）不是语法错误")
	}
	// 消息里带 1064 但不是 MySQLError 的，不能算
	if isMySQLSyntaxError(errors.New("Error 1064 in some other layer")) {
		t.Error("非 MySQLError 不应判为语法错误")
	}
	// 包了一层的也要认
	wrapped := &wrappedErr{inner: &mysql.MySQLError{Number: 1064}}
	if !isMySQLSyntaxError(wrapped) {
		t.Error("包了一层的 MySQLError 也应认出来")
	}
}

// wrappedErr 用来验证 errors.As 能穿透包装层。
type wrappedErr struct{ inner error }

func (e *wrappedErr) Error() string { return "wrap: " + e.inner.Error() }
func (e *wrappedErr) Unwrap() error { return e.inner }

// TestUnwrapDriverError 钉住「给用户看的错误原文要摘掉 database/sql 的操作前缀」。
//
// 前缀是纯噪音（用户看不懂 "query: "），但**不能**把 MySQL 的 Message
// 一起摘掉——那句才是用户唯一能行动的信息。
func TestUnwrapDriverError(t *testing.T) {
	me := &mysql.MySQLError{Number: 1146, Message: "Table 'shop.orders' doesn't exist"}
	got := unwrapDriverError(me).Error()
	want := "Table 'shop.orders' doesn't exist (Error 1146)"
	if got != want {
		t.Errorf("MySQL 错误 = %q，期望 %q", got, want)
	}

	prefixed := errors.New(`query: ERROR: syntax error at or near "SELEC" (SQLSTATE 42601)`)
	got = unwrapDriverError(prefixed).Error()
	want = `ERROR: syntax error at or near "SELEC" (SQLSTATE 42601)`
	if got != want {
		t.Errorf("带前缀的错误 = %q，期望 %q", got, want)
	}

	if unwrapDriverError(nil) != nil {
		t.Error("nil 应返回 nil")
	}
}

// TestMysqlExplainable / TestPgPrepareable 是**误报防线**：
// 这里判错的后果是把一条正确语句报成语法错误，用户会去改一条本来没问题的 SQL，
// 而且改不出来（探测手段根本不支持它）。
func TestMysqlExplainable(t *testing.T) {
	no := []string{
		"CREATE TABLE t (a int)",
		"ALTER TABLE t ADD b int",
		"DROP TABLE t",
		"TRUNCATE TABLE t",
		"RENAME TABLE a TO b",
		"SET autocommit = 0",
		"SHOW TABLES",
		"USE shop",
		// 前导注释后的 DDL 同样要认出来
		"-- 建表\nCREATE TABLE t (a int)",
		"/* x */ DROP TABLE t",
	}
	for _, s := range no {
		if mysqlExplainable(s) {
			t.Errorf("mysqlExplainable(%q) = true，期望 false（EXPLAIN 验不了，应放过）", s)
		}
	}
	yes := []string{
		"SELECT * FROM t",
		"UPDATE t SET a = 1 WHERE id = 1",
		"DELETE FROM t WHERE id = 1",
		"INSERT INTO t (a) VALUES (1)",
		// REPLACE 是 DML 不是 DDL：EXPLAIN 完全支持它。
		// 曾把它误列进 mysqlDDLHeads，于是拼错的 REPLACE 语句
		// 永远不会被连库校验发现（只能等执行时炸）。
		"REPLACE INTO t (a) VALUES (1)",
		"", // 头词拿不到：交给数据库判
	}
	for _, s := range yes {
		if !mysqlExplainable(s) {
			t.Errorf("mysqlExplainable(%q) = false，期望 true", s)
		}
	}
}

func TestPgPrepareable(t *testing.T) {
	no := []string{
		"CREATE INDEX CONCURRENTLY idx ON t (a)",
		"DROP INDEX CONCURRENTLY idx",
		"VACUUM t",
		"BEGIN",
		"COMMIT",
		"SET search_path = x",
		"SHOW search_path",
		"PREPARE p AS SELECT 1",
	}
	for _, s := range no {
		if pgPrepareable(s) {
			t.Errorf("pgPrepareable(%q) = true，期望 false", s)
		}
	}
	yes := []string{
		"SELECT 1",
		"UPDATE t SET a = 1",
		"REPLACE INTO t (a) VALUES (1)",
		"CREATE TABLE t (a int)",
		"CREATE INDEX idx ON t (a)",   // 非 CONCURRENTLY 可以预编译
		"ALTER TABLE t ADD COLUMN b int",
	}
	for _, s := range yes {
		if !pgPrepareable(s) {
			t.Errorf("pgPrepareable(%q) = false，期望 true", s)
		}
	}
}

// TestTrimForExplain 钉住「拼 EXPLAIN 前要剥注释与结尾分号」。
//
// `EXPLAIN -- c\nSELECT 1` 里 EXPLAIN 会被 MySQL 当成标识符，报 1064；
// `EXPLAIN SELECT 1;` 在部分驱动配置下会因多语句报错。两者都会被展示成
// 「数据库拒绝了这条语句」，把用户引向错误方向。
func TestTrimForExplain(t *testing.T) {
	cases := []struct{ in, want string }{
		{"SELECT 1", "SELECT 1"},
		{"SELECT 1;", "SELECT 1"},
		{"  SELECT 1 ;  ", "SELECT 1"},
		{"-- c\nSELECT 1", "SELECT 1"},
		{"/* c */ SELECT 1", "SELECT 1"},
		{"SELECT 1; ", "SELECT 1"},
	}
	for _, c := range cases {
		if got := trimForExplain(c.in); got != c.want {
			t.Errorf("trimForExplain(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestHeadWordOf_ExecutableComment 钉住 MySQL 可执行版本注释 `/*!...*/`。
//
// 它**不是注释**：里面的语句会被服务器真正执行。按普通块注释剥掉后，
// `/*!40101 SET NAMES utf8 */` 会剩空串 → mysqlExplainable 返回 true →
// 拼出 `EXPLAIN ` 拿回 1064 → 用户看到「数据库拒绝了这条语句」，
// 而他的语句一个字都没错。头词必须从 `/*!` 的正文里取。
func TestHeadWordOf_ExecutableComment(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/*!40101 SET NAMES utf8 */", "SET"},
		// `/*!*/` 里的内容会**先执行**，头词就是它，不是后面那个 SELECT
		{"/*!40101 SET NAMES utf8 */ SELECT 1", "SET"},
		{"-- 说明\n/*!40000 ALTER TABLE t DISABLE KEYS */", "ALTER"},
		{"/* 普通注释 */ SELECT 1", "SELECT"},
		{"/*!50003 CREATE*/ /*!50017 DEFINER=root*/ /*!50003 TRIGGER x */", "CREATE"},
	}
	for _, c := range cases {
		if got := headWordOf(c.in); got != c.want {
			t.Errorf("headWordOf(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestProbeFailure_TimeoutIsNotSyntaxError 钉住「超时不是语句错」。
//
// 这一条是**变异哨兵**：把 probeFailure 里的 ctx.Err 判断删掉，
// 超时就会被 unwrapDriverError 原样返回，上层据此记一条
// 「数据库拒绝了这条语句」——用户于是反复修改一条完全正确的 SQL，
// 而且改多少遍都不会过（问题在目标库忙，不在他的语句）。
func TestProbeFailure_TimeoutIsNotSyntaxError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond) // 让 deadline 真的过去

	err := probeFailure(ctx, context.DeadlineExceeded)
	if err == nil {
		t.Fatal("probeFailure 对超时返回了 nil")
	}
	if !errors.Is(err, ErrProbeTimeout) {
		t.Fatalf("超时必须翻成 ErrProbeTimeout，得到 %v", err)
	}

	// 被取消（用户关页面）同样不是语句错
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if err := probeFailure(cctx, context.Canceled); !errors.Is(err, ErrProbeTimeout) {
		t.Fatalf("取消必须翻成 ErrProbeTimeout，得到 %v", err)
	}

	// 真正的语法错不能被吞成超时
	var me *mysql.MySQLError
	me = &mysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax"}
	if err := probeFailure(context.Background(), me); errors.Is(err, ErrProbeTimeout) {
		t.Fatalf("1064 不能被当成超时：%v", err)
	}
}

// TestProbeScript_BatchProberBuildsOnePool 钉住「多条语句只建一个池」。
//
// 早期实现按**语句**建池（`ProbeSyntax` 里每次 `sql.OpenDB`）：
// 一次校验 100 条语句 = 100 个池 + 100 次握手。这既是明显的性能问题，
// 也是资源放大点——一个很小的请求体就能让服务端对目标库发起上百次建连。
//
// 这是**变异哨兵**：把 ProbeScript 里的 batchSyntaxProber 分支删掉
// （退回逐条 ProbeSyntax），poolCalls 会变成 3，用例变红。
type countingBatchProber struct {
	poolCalls  int
	probeCalls int
	failAt     int // 第几条语句（0 基）开始失败；-1 表示全部通过
}

func (c *countingBatchProber) Ping(context.Context) error                      { return nil }
func (c *countingBatchProber) ListDatabases(context.Context) ([]string, error) { return nil, nil }
func (c *countingBatchProber) ListTables(context.Context, string) ([]string, error) {
	return nil, nil
}
func (c *countingBatchProber) Query(context.Context, string, int) (*QueryResult, error) {
	return nil, nil
}
func (c *countingBatchProber) QueryWithArgs(context.Context, string, []any, int) (*QueryResult, error) {
	return nil, nil
}
func (c *countingBatchProber) Close() error { return nil }
func (c *countingBatchProber) ProbeSyntax(context.Context, string, string) error {
	// 不该被走到：ProbeScript 对 batch 实现走 probeOn
	c.probeCalls++
	return nil
}

func (c *countingBatchProber) probeNeeded(string) bool { return true }
func (c *countingBatchProber) probePool(context.Context, string) (*sql.DB, error) {
	c.poolCalls++
	return nil, nil
}
func (c *countingBatchProber) probeOn(_ context.Context, _ *sql.DB, _, _ string) error {
	c.probeCalls++
	if c.failAt >= 0 && c.probeCalls > c.failAt {
		return errors.New("boom")
	}
	return nil
}

func TestProbeScript_BatchProberBuildsOnePool(t *testing.T) {
	p := &countingBatchProber{failAt: -1}
	stmts := []string{"SELECT 1", "SELECT 2", "SELECT 3"}
	idx, err := ProbeScript(context.Background(), p, "shop", stmts)
	if err != nil {
		t.Fatalf("不该失败：%v", err)
	}
	if idx != -1 {
		t.Fatalf("全部通过时 index 应为 -1，得到 %d", idx)
	}
	if p.poolCalls != 1 {
		t.Fatalf("3 条语句只该建 1 个池，实际 %d 次", p.poolCalls)
	}
	if p.probeCalls != 3 {
		t.Fatalf("3 条语句都该被探测，实际 %d 次", p.probeCalls)
	}
}

// TestProbeScript_BatchProberReportsFailingIndex 钉住「报错下标是失败的那一条」。
func TestProbeScript_BatchProberReportsFailingIndex(t *testing.T) {
	p := &countingBatchProber{failAt: 2} // 第 3 条失败
	idx, err := ProbeScript(context.Background(), p, "shop", []string{"a", "b", "c"})
	if err == nil {
		t.Fatal("第三条应失败")
	}
	if idx != 2 {
		t.Fatalf("失败下标应为 2，得到 %d", idx)
	}
}

// TestProbeFailure_CanceledContextCoversDriverError 钉住「驱动层的取消错误也要翻成超时」。
//
// MySQL 驱动在 ctx 被取消时会 watchCancel 强制关连接，上层拿到的不是
// context.Canceled 而是 `invalid connection` 这类普通错误（甚至 ctx.Err()
// 因时序还读不到）。若 probeFailure 只认 context.DeadlineExceeded，
// 那种错误会原样透出 → 上层记一条「数据库拒绝了这条语句」→
// 用户被引导去改一条完全正确的 SQL，改多少遍都不会过。
//
// 这是**变异哨兵**：把 probeFailure 里 `ctx.Err() != nil` 那一支删掉，
// 本用例变红（因为下面构造的是「ctx 已取消 + 驱动报普通错误」）。
func TestProbeFailure_CanceledContextCoversDriverError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // ctx 已取消

	// 模拟驱动层报的普通错误（不是 context.Canceled）
	driverErr := errors.New("invalid connection")
	err := probeFailure(ctx, driverErr)
	if !errors.Is(err, ErrProbeTimeout) {
		t.Fatalf("ctx 已取消时驱动错误必须翻成 ErrProbeTimeout，得到 %v", err)
	}
}

// TestExecutableCommentHead_EmptyBody 钉住 `/*!*/` 的空正文。
//
// 返回 ("", true) 会让 headWordOf 得到空头词 → mysqlExplainable 返回 true
// → 拼出 `EXPLAIN `（空）→ 1064 → 用户看到「数据库拒绝了这条语句」，
// 而他写的只是一个空的可执行注释。必须返回 ok=false。
func TestExecutableCommentHead_EmptyBody(t *testing.T) {
	for _, in := range []string{"/*!*/", "/*!40101*/", "/*!  */"} {
		if body, ok := executableCommentHead(in); ok {
			t.Errorf("executableCommentHead(%q) = (%q, true)，空正文应返回 ok=false", in, body)
		}
	}
	if head := headWordOf("/*!*/"); head != "" {
		t.Errorf("headWordOf(\"/*!*/\") 应为空头词，得到 %q", head)
	}
}

// TestAdapterFactory_BatchProberWiring 钉住「哪种实现走批量池复用」。
//
// ProbeScript 靠类型断言 `ad.(batchSyntaxProber)` 决定走哪条路径。
// 这个断言**对接收者类型敏感**：把 mysqlAdapter 的方法改成值接收者，
// New 返回的若是值而不是指针，断言就会失败——MySQL 会静默退回
// 「每条语句新建一个池」，性能问题原样回归，而所有功能测试仍然全绿。
//
// 所以这里直接对**工厂产物**做断言，而不是自己造一个替身。
func TestAdapterFactory_BatchProberWiring(t *testing.T) {
	mysqlAd, err := New(ConnConfig{Type: "mysql", Host: "127.0.0.1", Port: 3306, Database: "x", User: "u"})
	if err != nil {
		t.Fatalf("构造 MySQL adapter 失败：%v", err)
	}
	defer mysqlAd.Close()
	if _, ok := mysqlAd.(batchSyntaxProber); !ok {
		t.Fatalf("MySQL adapter（%T）必须实现 batchSyntaxProber，否则每条语句都会新建连接池", mysqlAd)
	}

	pgAd, err := New(ConnConfig{Type: "postgresql", Host: "127.0.0.1", Port: 5432, Database: "x", User: "u"})
	if err != nil {
		t.Fatalf("构造 PG adapter 失败：%v", err)
	}
	defer pgAd.Close()
	// PG 复用 adapter 自带的池，**不该**实现这个接口（实现了反而会多建池）
	if _, ok := pgAd.(batchSyntaxProber); ok {
		t.Fatalf("PG adapter（%T）不该实现 batchSyntaxProber", pgAd)
	}
}
