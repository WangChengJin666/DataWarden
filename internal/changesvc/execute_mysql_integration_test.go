package changesvc

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/testutil"
)

// 注意：本机 / CI 默认没有 MySQL，这条测试平时是 skipped 状态。
// 改 adapter 的 MySQL 执行路径后，请配一个 TEST_MYSQL_URL（空库）把这条跑一遍——
// 替身测试两次都没抓到「回滚从不生成」与「多行只删第一行」，能跑真库才有意义。

// mysqlAdapterFromEnv 按 TEST_MYSQL_URL 建一个 MySQL 适配器（集成测试用）。
//
// 单独一个环境变量而不是复用 TEST_DATABASE_URL：那是 PostgreSQL 的库，本项目的
// 集成测试默认只跑 PG。没配就跳过——CI 里通常没有 MySQL。
// 格式：mysql://USER:PASSWORD@HOST:3306/dbname
func mysqlAdapterFromEnv(t *testing.T) adapter.Adapter {
	t.Helper()
	testutil.SkipIfShort(t)
	raw := os.Getenv("TEST_MYSQL_URL")
	if raw == "" {
		t.Skip("TEST_MYSQL_URL not set; skipping mysql integration test")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse TEST_MYSQL_URL: %v", err)
	}
	port := 3306
	if p := u.Port(); p != "" {
		port, err = strconv.Atoi(p)
		if err != nil {
			t.Fatalf("port %q: %v", p, err)
		}
	}
	pass, _ := u.User.Password()
	ad, err := adapter.New(adapter.ConnConfig{
		Type: "mysql", Host: u.Hostname(), Port: port,
		Database: u.Path[1:], User: u.User.Username(), Password: pass,
	})
	if err != nil {
		t.Fatalf("new mysql adapter: %v", err)
	}
	if err := ad.Ping(context.Background()); err != nil {
		t.Fatalf("ping mysql: %v", err)
	}
	return ad
}

// MySQL 自增 INSERT 的端到端：这条链路曾经完全不通——执行在专用连接上完成、连接随即关闭，
// 之后另开连接读 LAST_INSERT_ID 只能拿到 0，所以插入回滚永远生成不出来；
// 即使通了，多行插入也只删得掉第一行。这两个缺陷只有真库能抓住（替身两次都掩盖了）。
//
// 另外验证 auto_increment_increment != 1 的部署（双主 / 组复制）：区间要按真实步长铺开，
// 默认 +1 会生成一串根本不存在的主键，回滚删 0 行。
func TestExecuteChange_MySQLInsertRollbackIntegration(t *testing.T) {
	ad := mysqlAdapterFromEnv(t)
	defer ad.Close()
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := adapter.ExecChange(ctx, ad, execDB(t), sql); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	table := fmt.Sprintf("dw_it_insertseq_%d", time.Now().UnixNano())
	exec("DROP TABLE IF EXISTS " + table)
	exec(fmt.Sprintf("CREATE TABLE %s (id BIGINT AUTO_INCREMENT PRIMARY KEY, v VARCHAR(32)) ENGINE=InnoDB", table))
	t.Cleanup(func() {
		_, _ = adapter.ExecChange(context.Background(), ad, execDB(t), "DROP TABLE IF EXISTS "+table)
	})

	s := &Service{Timeout: 30 * time.Second}
	target := Target{DatasourceID: 1, Type: model.TypeMySQL, Database: execDB(t)}
	backend := &Backend{SQL: ad}

	// 单行：先跑一条，让自增计数离开 1 附近——起点算错（固定成 1）会立刻暴露
	one := fmt.Sprintf("INSERT INTO %s (v) VALUES ('a')", table)
	snap, _ := s.SnapshotChange(ctx, target, backend, one)
	out := s.ExecuteChange(ctx, target, backend, one, snap)
	if out.Err != nil {
		t.Fatalf("execute: %v", out.Err)
	}
	if out.RollbackSQL == "" {
		t.Fatalf("单行 INSERT 没有补出回滚（warn=%q）", out.RollbackWarning)
	}
	if _, err := adapter.ExecChange(ctx, ad, execDB(t), out.RollbackSQL); err != nil {
		t.Fatalf("rollback %q: %v", out.RollbackSQL, err)
	}
	if got := countRowsMySQL(t, ad, table); got != 0 {
		t.Fatalf("回滚后行数 = %d, want 0（rb=%q）", got, out.RollbackSQL)
	}

	// 多行：LAST_INSERT_ID 只是第一行，按它当终点只会删掉一行
	three := fmt.Sprintf("INSERT INTO %s (v) VALUES ('b'), ('c'), ('d')", table)
	snap, _ = s.SnapshotChange(ctx, target, backend, three)
	out = s.ExecuteChange(ctx, target, backend, three, snap)
	if out.Err != nil || out.Affected != 3 {
		t.Fatalf("execute: %+v", out)
	}
	if out.RollbackSQL == "" {
		t.Fatalf("多行 INSERT 没有补出回滚（warn=%q）", out.RollbackWarning)
	}
	if _, err := adapter.ExecChange(ctx, ad, execDB(t), out.RollbackSQL); err != nil {
		t.Fatalf("rollback %q: %v", out.RollbackSQL, err)
	}
	if got := countRowsMySQL(t, ad, table); got != 0 {
		t.Fatalf("回滚后行数 = %d, want 0（rb=%q）", got, out.RollbackSQL)
	}

	// 并发插入：回滚只能删本次工单插的行，不能碰到别人同时插的行
	exec(fmt.Sprintf("INSERT INTO %s (v) VALUES ('keep1'), ('keep2')", table))
	before := countRowsMySQL(t, ad, table)
	conc := fmt.Sprintf("INSERT INTO %s (v) VALUES ('mine1'), ('mine2')", table)
	snap, _ = s.SnapshotChange(ctx, target, backend, conc)
	// 工单执行前一刻，别人往同一张表插两行
	exec(fmt.Sprintf("INSERT INTO %s (v) VALUES ('other1'), ('other2')", table))
	out = s.ExecuteChange(ctx, target, backend, conc, snap)
	if out.Err != nil || out.RollbackSQL == "" {
		t.Fatalf("execute: %+v", out)
	}
	if _, err := adapter.ExecChange(ctx, ad, execDB(t), out.RollbackSQL); err != nil {
		t.Fatalf("rollback %q: %v", out.RollbackSQL, err)
	}
	if got := countRowsMySQL(t, ad, table); got != before+2 {
		t.Fatalf("回滚后行数 = %d, want %d（别人的行不能被删）", got, before+2)
	}

	// 显式写主键：不消耗自增序列，回滚必须按语句里的主键删，不能按序列推
	explicit := fmt.Sprintf("INSERT INTO %s (id, v) VALUES (1000000, 'explicit')", table)
	snap, _ = s.SnapshotChange(ctx, target, backend, explicit)
	out = s.ExecuteChange(ctx, target, backend, explicit, snap)
	if out.Err != nil {
		t.Fatalf("execute: %v", out.Err)
	}
	if out.RollbackSQL == "" || out.RollbackWarning != "" {
		t.Fatalf("显式主键应能生成回滚：rb=%q warn=%q", out.RollbackSQL, out.RollbackWarning)
	}
	if _, err := adapter.ExecChange(ctx, ad, execDB(t), out.RollbackSQL); err != nil {
		t.Fatalf("rollback %q: %v", out.RollbackSQL, err)
	}
	if got := countRowsMySQL(t, ad, table); got != before+2 {
		t.Fatalf("显式主键回滚后行数 = %d, want %d（rb=%q）", got, before+2, out.RollbackSQL)
	}

	// 非自增主键（UUID 字符串）：读不到序列，如实告警而不是编一串主键
	exec("DROP TABLE " + table)
	exec(fmt.Sprintf("CREATE TABLE %s (id CHAR(36) PRIMARY KEY, v VARCHAR(32)) ENGINE=InnoDB", table))
	sqlText := fmt.Sprintf("INSERT INTO %s (id, v) VALUES (UUID(), 'x')", table)
	snap, _ = s.SnapshotChange(ctx, target, backend, sqlText)
	out = s.ExecuteChange(ctx, target, backend, sqlText, snap)
	if out.Err != nil {
		t.Fatalf("execute: %v", out.Err)
	}
	if out.RollbackSQL != "" || out.RollbackWarning == "" {
		t.Fatalf("UUID 主键应告警且不生成回滚：rb=%q warn=%q", out.RollbackSQL, out.RollbackWarning)
	}
}

// MySQL 时间列的回滚重插：
//
// 快照取原值时，驱动（parseTime=true）把 DATETIME 回成 time.Time，adapter.normalizeRow 为了
// JSON 可读格式化成 RFC3339，于是回滚语句里出现了 `'2025-08-18T16:27:18Z'`——MySQL 严格模式
// 直接 Error 1292 Incorrect datetime value，整条回滚事务失败，删掉的行永远还原不回来。
// 只有真库能抓住：单测里替身给的字符串形态可以随便编。
func TestExecuteChange_MySQLTimeColumnRollbackIntegration(t *testing.T) {
	ad := mysqlAdapterFromEnv(t)
	defer ad.Close()
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := adapter.ExecChange(ctx, ad, execDB(t), sql); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	table := fmt.Sprintf("dw_it_time_%d", time.Now().UnixNano())
	exec("DROP TABLE IF EXISTS " + table)
	exec(fmt.Sprintf("CREATE TABLE %s ("+
		"id BIGINT PRIMARY KEY, create_time DATETIME NOT NULL, update_time TIMESTAMP NULL, d DATE NULL, "+
		"test_name VARCHAR(32)) ENGINE=InnoDB", table))
	t.Cleanup(func() {
		_, _ = adapter.ExecChange(context.Background(), ad, execDB(t), "DROP TABLE IF EXISTS "+table)
	})
	exec(fmt.Sprintf("INSERT INTO %s VALUES (1, '2025-08-18 16:27:18', '2025-08-18 16:27:18', '2025-08-18', '测试')", table))

	s := &Service{Timeout: 30 * time.Second}
	target := Target{DatasourceID: 1, Type: model.TypeMySQL, Database: execDB(t)}
	backend := &Backend{SQL: ad}

	// DELETE 的回滚是整行重插：时间列写法不对就插不回去
	del := fmt.Sprintf("DELETE FROM %s WHERE id = 1", table)
	snap, _ := s.SnapshotChange(ctx, target, backend, del)
	out := s.ExecuteChange(ctx, target, backend, del, snap)
	if out.Err != nil {
		t.Fatalf("delete: %v", out.Err)
	}
	if out.RollbackSQL == "" {
		t.Fatalf("DELETE 没有生成回滚（warn=%q）", out.RollbackWarning)
	}
	if strings.Contains(out.RollbackSQL, "T16:27:18Z") {
		t.Fatalf("回滚语句里出现了 RFC3339 时间（MySQL 会 Error 1292）：%s", out.RollbackSQL)
	}
	if _, err := adapter.ExecChange(ctx, ad, execDB(t), out.RollbackSQL); err != nil {
		t.Fatalf("rollback %q: %v", out.RollbackSQL, err)
	}
	if got := countRowsMySQL(t, ad, table); got != 1 {
		t.Fatalf("回滚后行数 = %d, want 1（rb=%q）", got, out.RollbackSQL)
	}

	// UPDATE 的回滚是 SET 回原值：同样不能带 T / Z
	upd := fmt.Sprintf("UPDATE %s SET test_name = '改过' WHERE id = 1", table)
	snap, _ = s.SnapshotChange(ctx, target, backend, upd)
	out = s.ExecuteChange(ctx, target, backend, upd, snap)
	if out.Err != nil || out.RollbackSQL == "" {
		t.Fatalf("update: %+v", out)
	}
	if _, err := adapter.ExecChange(ctx, ad, execDB(t), out.RollbackSQL); err != nil {
		t.Fatalf("rollback %q: %v", out.RollbackSQL, err)
	}
	q, _ := ad.(adapter.PendingQuery)
	res, err := q.QueryInDatabaseWithArgs(ctx, execDB(t), "SELECT test_name FROM "+table+" WHERE id = 1", nil, 1)
	if err != nil || res.RowCount != 1 || fmt.Sprint(res.Rows[0][0]) != "测试" {
		t.Fatalf("回滚没有还原 test_name：%v %v", err, res)
	}
}

// execDB 返回 TEST_MYSQL_URL 里的库名（变更执行要求显式带目标库）。
func execDB(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(os.Getenv("TEST_MYSQL_URL"))
	if err != nil || len(u.Path) < 2 {
		t.Fatalf("TEST_MYSQL_URL 缺少库名: %q", os.Getenv("TEST_MYSQL_URL"))
	}
	return u.Path[1:]
}

func countRowsMySQL(t *testing.T, ad adapter.Adapter, table string) int64 {
	t.Helper()
	q, ok := ad.(adapter.PendingQuery)
	if !ok {
		t.Fatalf("adapter does not support PendingQuery")
	}
	res, err := q.QueryInDatabaseWithArgs(context.Background(), execDB(t), "SELECT count(*) FROM "+table, nil, 1)
	if err != nil || res.RowCount != 1 {
		t.Fatalf("count %s: %v", table, err)
	}
	var n int64
	fmt.Sscan(fmt.Sprint(res.Rows[0][0]), &n)
	return n
}
