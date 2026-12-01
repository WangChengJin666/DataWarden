package changesvc

import (
	"context"
	"encoding/json"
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

// PostgreSQL 的时间精度端到端：timestamptz(6) 带微秒的值在 DELETE 回滚重插、
// UPDATE 回滚还原之后必须**一位不差**地回来。
//
// 回归的是「回滚后 06:05:52.704264 变成 06:05:52」：驱动给的是 time.Time，
// normalizeRow 曾经按 RFC3339（只到秒）格式化，快照一落地微秒就没了。
// 列精度足够时这是静默失真——不报错、也不告警，只有比对才知道。
func TestExecuteChange_PostgresFractionalSecondsIntegration(t *testing.T) {
	ad := pgAdapterFromEnv(t)
	defer ad.Close()
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := adapter.ExecChange(ctx, ad, "", sql); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	// 用 text 形态读回时间，绕开 normalizeRow：这里要的是库里的原始写法
	tsOf := func(table string, id int) string {
		t.Helper()
		res, err := ad.Query(ctx, fmt.Sprintf(
			"SELECT to_char(ts, 'YYYY-MM-DD HH24:MI:SS.US') FROM %s WHERE id = %d", table, id), 5)
		if err != nil || res.RowCount != 1 {
			t.Fatalf("read ts from %s: %v %+v", table, err, res)
		}
		return fmt.Sprint(res.Rows[0][0])
	}

	table := fmt.Sprintf("dw_it_frac_%d", time.Now().UnixNano())
	exec(fmt.Sprintf("DROP TABLE IF EXISTS %s", table))
	exec(fmt.Sprintf(`CREATE TABLE %s (id int PRIMARY KEY, ts timestamptz(6), note text)`, table))
	t.Cleanup(func() { _, _ = adapter.ExecChange(context.Background(), ad, "", "DROP TABLE IF EXISTS "+table) })
	// 与用户反馈同一个值：2026-12-01 06:05:52.704264+00
	const wantTS = "2026-12-01 06:05:52.704264"
	exec(fmt.Sprintf("INSERT INTO %s VALUES (1, '%s+00', 'keep'), (2, '%s+00', 'drop')", table, wantTS, wantTS))

	s := &Service{Timeout: 30 * time.Second}
	target := Target{DatasourceID: 1, Type: model.TypePostgreSQL, Database: "public"}
	backend := &Backend{SQL: ad}

	// 回滚语句在**提交时**生成（见 SnapshotChange），执行阶段只补 INSERT 那份，
	// 所以这里比对的是提交时那份——DBA 点「回滚」跑的就是它。
	// 顺带把快照落库再读回来走一遍：工单执行阶段拿到的就是 JSONB 里的内容。
	rollbackOf := func(sqlText string) (*Snapshot, string) {
		t.Helper()
		snap, rb := s.SnapshotChange(ctx, target, backend, sqlText)
		if snap.Warning != "" || rb == "" {
			t.Fatalf("采集快照失败：warning=%q rollback=%q", snap.Warning, rb)
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatalf("快照落库序列化失败：%v", err)
		}
		var back Snapshot
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatalf("快照读回失败：%v", err)
		}
		// 读回后只剩 StoredMeta（列类型不落库），回滚要靠值的形态识别时间，
		// 这正是生产里 DBA 点回滚时走的那条路
		back.StoredMeta = snap.StoredMeta
		p := mustParseD(t, sqlText, DialectGeneric)
		rb = BuildSQLRollback(p, &back)
		if rb == "" {
			t.Fatalf("从落库快照重建的回滚为空：%s", sqlText)
		}
		return snap, rb
	}

	// 1. UPDATE 还原：把 ts 改成整秒，回滚必须把微秒**和时刻**一起还回来
	upd := fmt.Sprintf("UPDATE %s SET ts = '2027-01-01 00:00:00+00' WHERE id = 1", table)
	snap, rb := rollbackOf(upd)
	out := s.ExecuteChange(ctx, target, backend, upd, snap)
	if out.Err != nil {
		t.Fatalf("update execute: %+v", out)
	}
	if got := tsOf(table, 1); got != "2027-01-01 00:00:00.000000" {
		t.Fatalf("UPDATE 未生效：ts = %q", got)
	}
	if _, _, err := adapter.ExecMany(ctx, ad, "", SplitSQLStatements(rb, DialectGeneric)); err != nil {
		t.Fatalf("rollback update %q: %v", rb, err)
	}
	if got := tsOf(table, 1); got != wantTS {
		t.Fatalf("UPDATE 回滚后小数秒丢了或时刻偏了：got %q, want %q\n回滚语句: %s", got, wantTS, rb)
	}

	// 2. DELETE 重插：删掉一行再插回，微秒同样不能少
	del := fmt.Sprintf("DELETE FROM %s WHERE id = 2", table)
	snap, rb = rollbackOf(del)
	out = s.ExecuteChange(ctx, target, backend, del, snap)
	if out.Err != nil {
		t.Fatalf("delete execute: %+v", out)
	}
	if got := countRows(t, ad, table); got != 1 {
		t.Fatalf("DELETE 未生效：行数 = %d", got)
	}
	if _, _, err := adapter.ExecMany(ctx, ad, "", SplitSQLStatements(rb, DialectGeneric)); err != nil {
		t.Fatalf("rollback delete %q: %v", rb, err)
	}
	if got := tsOf(table, 2); got != wantTS {
		t.Fatalf("DELETE 回滚后小数秒丢了或时刻偏了：got %q, want %q\n回滚语句: %s", got, wantTS, rb)
	}
}
