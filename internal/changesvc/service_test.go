package changesvc

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
)

func TestValidateChangeSQL(t *testing.T) {
	cases := []struct {
		name    string
		sql     string
		wantErr error // nil 表示通过；否则用 errors.Is 判断
		count   int   // 多语句时期望的条数
	}{
		{"更新", "UPDATE t SET a = 1 WHERE id = 2", nil, 0},
		{"带注释的更新", "-- 修数据\nUPDATE t SET a = 1", nil, 0},
		{"改表结构", "ALTER TABLE t ADD COLUMN c INT", nil, 0},
		{"建表", "CREATE TABLE t (id INT)", nil, 0},
		{"删列", "ALTER TABLE t DROP COLUMN c", nil, 0},
		{"字符串里的分号不算多语句", "UPDATE t SET note = 'a;b;c' WHERE id = 1", nil, 0},
		{"注释里的分号不算多语句", "UPDATE t SET a = 1 -- x;y\nWHERE id = 1", nil, 0},
		{"美元引用里的分号不算多语句", `CREATE FUNCTION f() RETURNS int AS $body$ SELECT 1; $body$ LANGUAGE sql`, nil, 0},
		{"末尾分号不算多一条", "UPDATE t SET a = 1;", nil, 0},
		{"两条语句", "UPDATE t SET a = 1; UPDATE t SET b = 2", nil, 2},
		{"三条语句", "UPDATE a; UPDATE b;\nUPDATE c", nil, 3},
		{"空", "   ", ErrEmptySQL, 0},
		{"只有注释", "-- 什么都没写", ErrEmptySQL, 0},
		{"DROP TABLE", "DROP TABLE t", ErrForbiddenStatement, 0},
		{"DROP TABLE 换行写", "DROP\n  TABLE t", ErrForbiddenStatement, 0},
		{"DROP DATABASE", "DROP DATABASE shop", ErrForbiddenStatement, 0},
		{"DROP SCHEMA", "DROP SCHEMA public", ErrForbiddenStatement, 0},
		{"TRUNCATE", "TRUNCATE TABLE t", ErrForbiddenStatement, 0},
		{"表名 DROP_TABLES 不误伤", "UPDATE DROP_TABLES SET a = 1", nil, 0},
		{"表名 TRUNCATE_LOG 不误伤", "UPDATE TRUNCATE_LOG SET a = 1", nil, 0},
		{"字符串里的 DROP TABLE 不误伤", "UPDATE t SET note = 'DROP TABLE x'", nil, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateChangeSQL(c.sql, DialectGeneric)
			if c.count > 0 {
				var ms *MultiStatementError
				if !errors.As(err, &ms) || ms.Count != c.count {
					t.Fatalf("want %d statements, got %v", c.count, err)
				}
				return
			}
			if c.wantErr == nil {
				if err != nil {
					t.Fatalf("want ok, got %v", err)
				}
				return
			}
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("want %v, got %v", c.wantErr, err)
			}
		})
	}
}

// 回滚语句放宽 DROP TABLE（建表的回滚只能是它），其余与前向一致。
func TestValidateRollbackSQL(t *testing.T) {
	if err := ValidateRollbackSQL("DROP TABLE t", DialectGeneric); err != nil {
		t.Fatalf("rollback must allow DROP TABLE, got %v", err)
	}
	for _, sql := range []string{"DROP DATABASE shop", "DROP SCHEMA public", "TRUNCATE TABLE t", "UPDATE a; UPDATE b"} {
		if err := ValidateRollbackSQL(sql, DialectMySQL); err == nil {
			t.Fatalf("rollback %q must be rejected", sql)
		}
	}
}

// 遮罩必须等长，否则按位置回指原文会错位。
func TestMaskLiterals_SameLength(t *testing.T) {
	for _, sql := range []string{
		"UPDATE t SET a = 'x;y' WHERE id = 1",
		"SELECT /* a;b */ 1 -- c;d\n",
		"CREATE FUNCTION f() AS $$BEGIN; END$$ LANGUAGE plpgsql",
		"UPDATE `we;rd` SET \"a;b\" = 1",
		"UPDATE t SET a = 'it''s;fine'",
		"UPDATE t SET a = 'unterminated ; still one",
	} {
		if got := maskLiterals(sql, true); len(got) != len(sql) {
			t.Fatalf("maskLiterals(%q) changed length: %d -> %d", sql, len(sql), len(got))
		}
	}
	if got := maskLiterals("UPDATE t SET a = 'x;y'", true); strings.Contains(got, ";") {
		t.Fatalf("semicolon inside string must be masked, got %q", got)
	}
	// $1 占位符不是美元引用，不能被当成字符串开头吞掉后面内容
	if got := maskLiterals("UPDATE t SET a = $1; UPDATE b SET c = 2", true); CountStatements("UPDATE t SET a = $1; UPDATE b SET c = 2", DialectGeneric) != 2 {
		t.Fatalf("$1 must not be treated as dollar quote, got %q", got)
	}
}

// 占位符 / 变量名里的 $ 不能被当成美元引用。
// 遮罩对转义 / 美元引用的理解必须与数据库一致，否则字面量后面的分号在遮罩里消失、条数算错：
// PG 默认不认 'a\' 里的反斜杠，MySQL 认；美元引用只有 PG 有、且只在词首。
func TestMaskLiterals_DialectEscapes(t *testing.T) {
	pg := `UPDATE t SET a = 'x\', b = 2; DROP TABLE u`
	if n := CountStatements(pg, DialectGeneric); n != 2 {
		t.Fatalf("PG must see two statements, got %d", n)
	}
	if n := CountStatements(pg, DialectMySQL); n != 1 {
		t.Fatalf("MySQL string swallows the semicolon, got %d", n)
	}
	my := `UPDATE t SET a = "\", b = 2; DROP TABLE u`
	if n := CountStatements(my, DialectMySQL); n != 1 {
		t.Fatalf("MySQL double-quoted string honours the backslash and swallows the semicolon, got %d", n)
	}
	dollar := `UPDATE t SET a = $$; DROP TABLE u$$ WHERE id = 1`
	if n := CountStatements(dollar, DialectGeneric); n != 1 {
		t.Fatalf("PG dollar quote, got %d", n)
	}
	// 没闭合的字面量按设计延伸到结尾（见 maskLiterals 注释）：条数算成 1，由 parseChangeSQL 的
	// unclosedLiteral 拒绝提交，不能靠这里
	if n := CountStatements(`UPDATE t SET a = $$ x; DROP TABLE u`, DialectGeneric); n != 1 {
		t.Fatalf("unclosed dollar quote extends to the end, got %d", n)
	}
	if n := CountStatements(dollar, DialectMySQL); n != 2 {
		t.Fatalf("MySQL has no dollar quoting, got %d", n)
	}
	if n := CountStatements(`UPDATE t SET a = c$y$z WHERE id = 1; DROP TABLE u`, DialectGeneric); n != 2 {
		t.Fatalf("$ inside a word is not a dollar quote, got %d", n)
	}
	// (sql, 在 MySQL 下是否闭合, 在 PG 下是否闭合)
	cases := []struct {
		sql   string
		mysql bool
		pg    bool
	}{
		{`UPDATE t SET a = 'x\', b = 2 WHERE id = 1`, false, true}, // PG：反斜杠是普通字符，串已闭合
		{`UPDATE t SET a = "\", b = 2 WHERE id = 1`, false, true}, // MySQL：双引号串里的反斜杠转义
		{`UPDATE t SET a = c$y$z WHERE id = 1`, true, true},        // 词中 $ 不是美元引用
		{`UPDATE t SET a = $$; x$$ WHERE id = 1`, true, true},      // 闭合的美元引用（只有 PG 认）
		{`UPDATE t SET a = E'it\'s' WHERE id = 1`, true, true},     // PG 的 E 串
		{`ALTER TABLE t ADD COLUMN a INT COMMENT "\" , DROP COLUMN b`, false, true},
		{`UPDATE t SET a = $$ x; DROP TABLE u`, true, false},
		{"ALTER TABLE t ADD COLUMN `c INT", false, false},
	}
	for _, c := range cases {
		if got := unclosedLiteral(c.sql, true); got == c.mysql {
			t.Fatalf("mysql closed=%v want %v: %s", !got, c.mysql, c.sql)
		}
		if got := unclosedLiteral(c.sql, false); got == c.pg {
			t.Fatalf("pg closed=%v want %v: %s", !got, c.pg, c.sql)
		}
	}
}

func TestDollarTag(t *testing.T) {
	cases := map[string]string{
		"$$body$$":        "$$",
		"$fn$ body $fn$":  "$fn$",
		"$tag_1$x$tag_1$": "$tag_1$",
		"$1":              "",
		"$user":           "",
		"$":               "",
		"$1a$x":           "",
	}
	for in, want := range cases {
		if got := dollarTag(in); got != want {
			t.Fatalf("dollarTag(%q) = %q, want %q", in, got, want)
		}
	}
}

// MySQL 的 # 行注释：注释里的分号不能被当成语句分隔，否则
// `UPDATE user SET status = 1 # active\nWHERE ...` 会被拆成不带 WHERE 的全表更新。
// #> / #>> 是 PG 的 JSON 操作符，不算注释。
func TestHashLineComment(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"UPDATE user SET status = 1 # only a; b\nWHERE active = 1", 1},
		{"UPDATE t SET a = 1 # x\n;\nUPDATE t SET b = 2", 2},
		{"SELECT data #> '{a;b}' FROM t; SELECT 1", 2},
		{"SELECT '#' FROM t; SELECT 2", 2},
		{"SELECT 1 # 未闭合到结尾; UPDATE t SET a = 1", 1},
	}
	for _, c := range cases {
		if got := CountStatements(c.in, DialectMySQL); got != c.want {
			t.Errorf("CountStatements(%q) = %d, want %d (masked: %q)", c.in, got, c.want, maskLiterals(c.in, true))
		}
	}
}

// `#` 只在 MySQL 里是注释。PG 里它是操作符（异或 / 几何 / jsonb 的 #-）：
// 当成注释会把后半段吞掉，「一条工单一条语句」和 DROP TABLE / TRUNCATE 禁令都能被绕过。
func TestHashIsNotCommentForPostgreSQL(t *testing.T) {
	for _, sql := range []string{
		"SELECT 1 # 2; DROP TABLE t",
		"SELECT '{}'::jsonb #- 'a'; TRUNCATE TABLE t",
		"SELECT 1 # 2; UPDATE t SET a = 1",
	} {
		if got := CountStatements(sql, DialectGeneric); got != 2 {
			t.Errorf("PG CountStatements(%q) = %d, want 2", sql, got)
		}
	}
	if err := ValidateChangeSQL("SELECT 1 # 2; DROP TABLE t", DialectGeneric); err == nil {
		t.Error("PG: multi-statement must be rejected")
	}
	if err := ValidateChangeSQL("SELECT 1 # 2; DROP TABLE t", DialectMySQL); err != nil {
		t.Errorf("MySQL: # starts a comment, got %v", err)
	}
	// 两边都是一条、都不含禁止关键字
	if err := ValidateChangeSQL("SELECT '{}'::jsonb #- 'a'", DialectGeneric); err != nil {
		t.Errorf("PG jsonb #- must be valid: %v", err)
	}
}

// 执行：语句原样交给 adapter，超时生效。
func TestService_Execute(t *testing.T) {
	s := &Service{Timeout: 50 * time.Millisecond}
	ad := &slowAdapter{}
	_, err := s.Execute(context.Background(),
		Target{Type: model.TypeMySQL, Database: "shop"}, &Backend{SQL: ad}, "ALTER TABLE t ADD c INT")
	if err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("want timeout error, got %v", err)
	}
	if ad.got != "ALTER TABLE t ADD c INT" || ad.db != "shop" {
		t.Fatalf("adapter got db=%q sql=%q", ad.db, ad.got)
	}
}

type slowAdapter struct{ adBase }

func (a *slowAdapter) ExecInDatabase(ctx context.Context, db, sql string) (int64, error) {
	a.db = db
	a.got = sql
	<-ctx.Done()
	return 0, ctx.Err()
}

// adBase 是最小 Adapter 实现，供测试里的替身嵌入。
type adBase struct {
	db, got string
}

func (a *adBase) Ping(context.Context) error                           { return nil }
func (a *adBase) ListDatabases(context.Context) ([]string, error)      { return nil, nil }
func (a *adBase) ListTables(context.Context, string) ([]string, error) { return nil, nil }
func (a *adBase) Query(context.Context, string, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (a *adBase) QueryWithArgs(context.Context, string, []any, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (a *adBase) Close() error { return nil }

// plainExecAdapter 只支持单条执行（模拟不支持分批的 adapter / 测试替身）。
type plainExecAdapter struct{ adBase }

func (a *plainExecAdapter) ExecInDatabase(_ context.Context, db, sql string) (int64, error) {
	a.db, a.got = db, sql
	return 1, nil
}

// batchAdapter 支持分批执行，记录拆开后的语句。
type batchAdapter struct {
	adBase
	stmts []string
	err   error
}

func (a *batchAdapter) ExecInDatabase(_ context.Context, db, sql string) (int64, error) {
	a.db, a.got = db, sql
	return 1, nil
}

func (a *batchAdapter) ExecManyInDatabase(_ context.Context, db string, stmts []string) (int64, error) {
	a.db, a.stmts = db, append([]string(nil), stmts...)
	if a.err != nil {
		return 0, a.err
	}
	return int64(len(stmts)), nil
}

// 回滚语句是逐行一条、用分号连接的：拆成单条后交给支持分批的 adapter，
// 值里的分号（'a;b'）不能被当成分隔符。
func TestExecuteRaw_SplitsRollbackAndBatches(t *testing.T) {
	s := &Service{}
	ad := &batchAdapter{}
	rb := "UPDATE `t` SET `v` = 'a;b' WHERE `id` = 1;\n" +
		"UPDATE `t` SET `v` = 'c' WHERE `id` = 2;\n" +
		"-- 执行前没有命中任何行（`shop`.`t`），变更不会改动数据，回滚无需执行任何语句"
	out := s.ExecuteRaw(context.Background(),
		Target{Type: model.TypeMySQL, Database: "shop"}, &Backend{SQL: ad}, rb)
	if out.Err != nil {
		t.Fatalf("ExecuteRaw: %v", out.Err)
	}
	want := []string{
		"UPDATE `t` SET `v` = 'a;b' WHERE `id` = 1",
		"UPDATE `t` SET `v` = 'c' WHERE `id` = 2",
	}
	if !reflect.DeepEqual(ad.stmts, want) || ad.db != "shop" {
		t.Fatalf("batch got db=%q stmts=%q", ad.db, ad.stmts)
	}
	if out.Affected != 2 || ad.got != "" {
		t.Fatalf("affected=%d, single-path got %q", out.Affected, ad.got)
	}
}

// 分批执行失败：错误原样带回（含「第几条」的序号），不会被当成结果未定。
func TestExecuteRaw_BatchFailurePropagates(t *testing.T) {
	s := &Service{}
	ad := &batchAdapter{err: errors.New("第 2/3 条语句执行失败，本组语句已整体撤回: Error 1062")}
	out := s.ExecuteRaw(context.Background(),
		Target{Type: model.TypeMySQL, Database: "shop"}, &Backend{SQL: ad}, "INSERT INTO t VALUES (1);\nINSERT INTO t VALUES (1);\nINSERT INTO t VALUES (2)")
	if out.Err == nil || !strings.Contains(out.Err.Error(), "第 2/3 条") {
		t.Fatalf("want batch error, got %v", out.Err)
	}
	if out.OutcomeUnknown {
		t.Fatal("a plain batch failure must not be reported as outcome unknown")
	}
}

// 单条语句原样交给 ExecInDatabase：连末尾分号与空白都不动。
func TestExecuteRaw_SingleStatementUntouched(t *testing.T) {
	s := &Service{}
	ad := &batchAdapter{}
	sql := " UPDATE t SET a = 1 WHERE id = 1; "
	out := s.ExecuteRaw(context.Background(),
		Target{Type: model.TypePostgreSQL, Database: "shop"}, &Backend{SQL: ad}, sql)
	if out.Err != nil {
		t.Fatalf("ExecuteRaw: %v", out.Err)
	}
	if ad.got != sql || len(ad.stmts) != 0 {
		t.Fatalf("single=%q batch=%q", ad.got, ad.stmts)
	}
}

// 零命中的回滚只是一条说明：没有要执行的语句，不能发给目标库
// （MySQL 对纯注释报 1065 Query was empty）。
func TestExecuteRaw_CommentOnlyIsNoop(t *testing.T) {
	s := &Service{}
	ad := &batchAdapter{}
	out := s.ExecuteRaw(context.Background(),
		Target{Type: model.TypeMySQL, Database: "shop"}, &Backend{SQL: ad},
		"-- 执行前没有命中任何行（`shop`.`t`），变更不会改动数据，回滚无需执行任何语句")
	if out.Err != nil || out.Affected != 0 {
		t.Fatalf("err=%v affected=%d", out.Err, out.Affected)
	}
	if ad.got != "" || ad.stmts != nil {
		t.Fatalf("comment-only rollback must not reach the database: %q %q", ad.got, ad.stmts)
	}
}

// adapter 不支持分批：整段原样一次发送（与拆分之前的行为一致）。
func TestExecuteRaw_FallsBackWithoutBatchSupport(t *testing.T) {
	s := &Service{}
	ad := &plainExecAdapter{}
	rb := "UPDATE t SET a = 1;\nUPDATE t SET a = 2;"
	out := s.ExecuteRaw(context.Background(),
		Target{Type: model.TypePostgreSQL, Database: "shop"}, &Backend{SQL: ad}, rb)
	if out.Err != nil {
		t.Fatalf("ExecuteRaw: %v", out.Err)
	}
	if ad.got != rb {
		t.Fatalf("fallback must send the whole text untouched, got %q", ad.got)
	}
}

// 回滚语句按代码部分的分号拆分；字符串 / 注释里的分号不是分隔符，
// 拆出来只剩注释的段落丢弃。
func TestSplitSQLStatements(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		d    Dialect
		want []string
	}{
		{"多条", "UPDATE t SET a = 1;\nUPDATE t SET a = 2;", DialectGeneric,
			[]string{"UPDATE t SET a = 1", "UPDATE t SET a = 2"}},
		{"值里的分号不拆", "UPDATE t SET v = 'a;b'; -- 注释; 里有分号\nUPDATE t SET v = 2", DialectGeneric,
			[]string{"UPDATE t SET v = 'a;b'", "-- 注释; 里有分号\nUPDATE t SET v = 2"}},
		{"美元引用里的分号不拆", "UPDATE t SET v = $x$a;b$x$", DialectGeneric,
			[]string{"UPDATE t SET v = $x$a;b$x$"}},
		{"只剩注释的段落丢弃", "-- 没有命中任何行\n;", DialectGeneric, []string{}},
		{"空串", "", DialectGeneric, []string{}},
		{"MySQL 的 # 注释里的分号不拆", "UPDATE t SET v = 1 # a;b\n;UPDATE t SET v = 2", DialectMySQL,
			[]string{"UPDATE t SET v = 1 # a;b", "UPDATE t SET v = 2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := SplitSQLStatements(c.sql, c.d)
			if len(got) == 0 && len(c.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("SplitSQLStatements = %q, want %q", got, c.want)
			}
		})
	}
}
