package adapter

import (
	"context"
	"errors"
	"testing"
)

// SHOW GRANTS 的权限段里出现任意写权限即判为可写；
// 账号名里带 update / creator 之类的词不能被当成权限。
func TestMysqlGrantsAllowWrite(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"只读", []string{"GRANT SELECT, SHOW VIEW ON `shop`.* TO `ro`@`%`"}, false},
		{"更新", []string{"GRANT SELECT, UPDATE ON `shop`.* TO `u`@`%`"}, true},
		{"改表结构", []string{"GRANT ALTER, SELECT ON *.* TO `u`@`%`"}, true},
		{"全部权限", []string{"GRANT ALL PRIVILEGES ON *.* TO `root`@`%` WITH GRANT OPTION"}, true},
		{"账号名叫 update", []string{"GRANT SELECT ON `shop`.* TO `update`@`%`"}, false},
		{"账号名叫 creator", []string{"GRANT SELECT ON *.* TO `creator`@`localhost`"}, false},
		{"多行任一可写", []string{
			"GRANT USAGE ON *.* TO `u`@`%`",
			"GRANT SELECT ON `a`.* TO `u`@`%`",
			"GRANT DELETE ON `b`.* TO `u`@`%`",
		}, true},
		{"非 GRANT 行忽略", []string{"some noise INSERT"}, false},
		{"空", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mysqlGrantsAllowWrite(c.lines); got != c.want {
				t.Fatalf("mysqlGrantsAllowWrite = %v, want %v", got, c.want)
			}
		})
	}
}

type fakeExecuter struct {
	gotDB, gotSQL string
	affected      int64
}

func (f *fakeExecuter) ExecInDatabase(_ context.Context, db, sql string) (int64, error) {
	f.gotDB, f.gotSQL = db, sql
	return f.affected, nil
}

// baseAdapter 是什么可选能力都没有的最小 Adapter。
type baseAdapter struct{}

func (s *baseAdapter) Ping(context.Context) error                           { return nil }
func (s *baseAdapter) ListDatabases(context.Context) ([]string, error)      { return nil, nil }
func (s *baseAdapter) ListTables(context.Context, string) ([]string, error) { return nil, nil }
func (s *baseAdapter) Query(context.Context, string, int) (*QueryResult, error) {
	return nil, nil
}
func (s *baseAdapter) QueryWithArgs(context.Context, string, []any, int) (*QueryResult, error) {
	return nil, nil
}
func (s *baseAdapter) Close() error { return nil }

// stubAdapter 在 baseAdapter 之上实现 Executer，用来验证变更语句的透传。
type stubAdapter struct {
	baseAdapter
	fakeExecuter
	batchExecuter
}

// plainAdapter 是什么可选能力都没有的 Adapter（模拟 Redis / MongoDB 的情形）。
type plainAdapter struct{ baseAdapter }

// ExecChange 必须原样把语句与库名交给 Executer，不做任何改写：
// 变更语句一旦被加 LIMIT / 包一层子查询，语义就变了。
func TestExecChange_PassesSQLThroughUntouched(t *testing.T) {
	st := &stubAdapter{fakeExecuter: fakeExecuter{affected: 7}}
	n, err := ExecChange(context.Background(), st, "shop", "UPDATE t SET a = 1")
	if err != nil {
		t.Fatalf("ExecChange: %v", err)
	}
	if n != 7 || st.gotDB != "shop" || st.gotSQL != "UPDATE t SET a = 1" {
		t.Fatalf("got n=%d db=%q sql=%q", n, st.gotDB, st.gotSQL)
	}
}

// 不支持变更的数据源（Redis / MongoDB）要给出明确的哨兵错误，
// 而不是 panic 或静默成功。
func TestChangeHelpers_UnsupportedAdapter(t *testing.T) {
	var ad Adapter = &plainAdapter{}
	if err := ProbeWrite(context.Background(), ad); !errors.Is(err, ErrWriteUnsupported) {
		t.Fatalf("ProbeWrite = %v, want ErrWriteUnsupported", err)
	}
	if _, err := ExecChange(context.Background(), ad, "db", "x"); !errors.Is(err, ErrWriteUnsupported) {
		t.Fatalf("ExecChange = %v, want ErrWriteUnsupported", err)
	}
}

// batchExecuter 实现分批执行，记录拿到的语句。
type batchExecuter struct {
	db        string
	stmts     []string
	affected  int64
}

func (b *batchExecuter) ExecManyInDatabase(_ context.Context, db string, stmts []string) (int64, error) {
	b.db, b.stmts = db, append([]string(nil), stmts...)
	return b.affected, nil
}

// ExecMany：支持分批的 adapter 逐条交给它（不改写、不合并）。
func TestExecMany_PassesStatementsThrough(t *testing.T) {
	st := &stubAdapter{}
	st.batchExecuter = batchExecuter{affected: 5}
	n, ok, err := ExecMany(context.Background(), st, "shop", []string{"INSERT INTO t VALUES (1)", "INSERT INTO t VALUES (2)"})
	if !ok || err != nil || n != 5 {
		t.Fatalf("ok=%v err=%v n=%d", ok, err, n)
	}
	if st.db != "shop" || len(st.stmts) != 2 || st.stmts[1] != "INSERT INTO t VALUES (2)" {
		t.Fatalf("got db=%q stmts=%q", st.db, st.stmts)
	}
}

// 不支持分批的 adapter：ok=false 且什么都不发，由调用方退回整段发送。
func TestExecMany_UnsupportedAdapter(t *testing.T) {
	st := &struct {
		baseAdapter
		fakeExecuter
	}{fakeExecuter: fakeExecuter{affected: 7}}
	_, ok, err := ExecMany(context.Background(), st, "shop", []string{"UPDATE t SET a = 1"})
	if ok || err != nil {
		t.Fatalf("ok=%v err=%v, want false/nil", ok, err)
	}
	if st.gotSQL != "" {
		t.Fatalf("unsupported adapter must not receive anything, got %q", st.gotSQL)
	}
}
