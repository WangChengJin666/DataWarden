package changesvc

import (
	"context"
	"errors"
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
