package changesvc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
)

// PostgreSQL 自增 INSERT 的端到端：执行前读序列起点 → 执行 → 按受影响行数推区间 →
// 回滚语句在真库上把本次插入的行删干净（多行也要一网打尽）。
//
// 这条链路以前是死的：专用连接在执行后就关掉了，另开连接读 LAST_INSERT_ID 只会拿到 0；
// PG 更是连会话变量都没有。现在起点在同一执行里读（adapter.ExecInsertSequencer），
// 终点按 affected rows 推——这里验证它在真库上确实能删对行。
func TestExecuteChange_PostgresInsertRollbackIntegration(t *testing.T) {
	ad := pgAdapterFromEnv(t)
	defer ad.Close()
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := adapter.ExecChange(ctx, ad, "", sql); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	table := fmt.Sprintf("dw_it_insertseq_%d", time.Now().UnixNano())
	exec(fmt.Sprintf("DROP TABLE IF EXISTS %s", table))
	exec(fmt.Sprintf(`CREATE TABLE %s (id bigserial PRIMARY KEY, v text)`, table))
	t.Cleanup(func() { _, _ = adapter.ExecChange(context.Background(), ad, "", "DROP TABLE IF EXISTS "+table) })

	s := &Service{Timeout: 30 * time.Second}
	target := Target{DatasourceID: 1, Type: model.TypePostgreSQL, Database: "public"}
	backend := &Backend{SQL: ad}

	// 单行
	one := fmt.Sprintf("INSERT INTO %s (v) VALUES ('a')", table)
	snap, _ := s.SnapshotChange(ctx, target, backend, one)
	out := s.ExecuteChange(ctx, target, backend, one, snap)
	if out.Err != nil {
		t.Fatalf("execute: %v", out.Err)
	}
	if out.RollbackSQL == "" {
		t.Fatalf("单行 INSERT 没有补出回滚（warn=%q）", out.RollbackWarning)
	}
	if _, err := adapter.ExecChange(ctx, ad, "", out.RollbackSQL); err != nil {
		t.Fatalf("rollback %q: %v", out.RollbackSQL, err)
	}
	assertRowCount(t, ad, table, 0)

	// 多行：以前只删得掉第一行（LAST_INSERT_ID 是多行的第一行）
	three := fmt.Sprintf("INSERT INTO %s (v) VALUES ('b'), ('c'), ('d')", table)
	snap, _ = s.SnapshotChange(ctx, target, backend, three)
	out = s.ExecuteChange(ctx, target, backend, three, snap)
	if out.Err != nil || out.Affected != 3 {
		t.Fatalf("execute: %+v", out)
	}
	if out.RollbackSQL == "" {
		t.Fatalf("多行 INSERT 没有补出回滚（warn=%q）", out.RollbackWarning)
	}
	if _, err := adapter.ExecChange(ctx, ad, "", out.RollbackSQL); err != nil {
		t.Fatalf("rollback %q: %v", out.RollbackSQL, err)
	}
	assertRowCount(t, ad, table, 0)

	// 并发插入：回滚只能删掉本次工单插的行，不能碰到别人同时插的行。
	// （曾经用 pg_sequences.last_value 当区间起点，它盖住了并发插进来的行——这里固化住。）
	before := countRows(t, ad, table)
	conc := fmt.Sprintf("INSERT INTO %s (v) VALUES ('mine1'), ('mine2')", table)
	snap, _ = s.SnapshotChange(ctx, target, backend, conc)
	// 工单执行前一刻，别人往同一张表插了两行（占用区间中的 id）
	exec(fmt.Sprintf("INSERT INTO %s (v) VALUES ('other1'), ('other2')", table))
	out = s.ExecuteChange(ctx, target, backend, conc, snap)
	if out.Err != nil || out.RollbackSQL == "" {
		t.Fatalf("execute: %+v", out)
	}
	if _, err := adapter.ExecChange(ctx, ad, "", out.RollbackSQL); err != nil {
		t.Fatalf("rollback %q: %v", out.RollbackSQL, err)
	}
	// 别人那两行必须还在，本次插的两行必须没了
	if got := countRows(t, ad, table); got != before+2 {
		t.Fatalf("回滚后行数 = %d, want %d（别人的行不能被删）", got, before+2)
	}

	// 非自增主键（UUID）：读不到序列，如实告警而不是编一串主键
	exec(fmt.Sprintf("DROP TABLE %s", table))
	exec(fmt.Sprintf(`CREATE TABLE %s (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), v text)`, table))
	sqlText := fmt.Sprintf("INSERT INTO %s (v) VALUES ('x')", table)
	snap, _ = s.SnapshotChange(ctx, target, backend, sqlText)
	out = s.ExecuteChange(ctx, target, backend, sqlText, snap)
	if out.Err != nil {
		t.Fatalf("execute: %v", out.Err)
	}
	if out.RollbackSQL != "" || out.RollbackWarning == "" {
		t.Fatalf("UUID 主键应告警且不生成回滚：rb=%q warn=%q", out.RollbackSQL, out.RollbackWarning)
	}
}

// countRows 返回表的当前行数。
func countRows(t *testing.T, ad adapter.Adapter, table string) int64 {
	t.Helper()
	res, err := ad.Query(context.Background(), "SELECT count(*) FROM "+table, 1)
	if err != nil || res.RowCount != 1 {
		t.Fatalf("count %s: %v", table, err)
	}
	var n int64
	fmt.Sscan(fmt.Sprint(res.Rows[0][0]), &n)
	return n
}

func assertRowCount(t *testing.T, ad adapter.Adapter, table string, want int) {
	t.Helper()
	res, err := ad.Query(context.Background(), "SELECT count(*) FROM "+table, 10)
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	if res.RowCount != 1 || len(res.Rows[0]) != 1 {
		t.Fatalf("count result = %+v", res)
	}
	var got int
	fmt.Sscan(fmt.Sprint(res.Rows[0][0]), &got)
	if got != want {
		t.Fatalf("%s 行数 = %d, want %d", table, got, want)
	}
}
