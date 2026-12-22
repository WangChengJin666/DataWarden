package db

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 数据源「免申请查询」开关列必须存在、幂等、且默认关闭。
//
// 三条断言分工：
//   - 文件断言守「脚本写成幂等形态」（每次启动重跑全部迁移，不带 IF NOT EXISTS
//     第二次启动就会整体失败）；它与插入探针在 DEFAULT 上有重叠，
//     真正验证幂等的是下面连跑两次 Migrate。
//   - 库内探针守「这条 DDL 真能跑通、列真的建出来了」；
//   - 插入探针守「不显式给值时落 false」，避免 NOT NULL DEFAULT 被写反
//     ——默认必须是「需要申请」，升级后行为不变。
//
// 变异哨兵：
//   - 把 DEFAULT false 改成 true → 插入探针红；
//   - 去掉 IF NOT EXISTS → 文件断言红；
//   - 把表名写错 → 库内探针红（文件断言仍绿，这是刻意的分工）。
func TestMigrate_DatasourceOpenQueryColumn(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("migrations", "0040_datasource_open_query.sql"))
	if err != nil {
		t.Fatalf("read 0040 migration: %v", err)
	}
	sql := string(raw)
	for _, want := range []string{
		"ADD COLUMN IF NOT EXISTS open_query BOOLEAN NOT NULL DEFAULT false",
		"COMMENT ON COLUMN datasource.open_query IS",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("0040 迁移缺少 %q：开关列缺失或不是幂等形态", want)
		}
	}

	pool := testPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 再跑一遍：幂等性在这里直接验证（TestMigrate_IsIdempotent 是全量的，
	// 这里只针对本列，避免「别的迁移把它带绿」）。
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_schema='public' AND table_name='datasource' AND column_name='open_query'`,
	).Scan(&n); err != nil {
		t.Fatalf("probe column: %v", err)
	}
	if n != 1 {
		t.Fatal("datasource.open_query 不存在：迁移跑完仍缺这一列")
	}

	// 不显式给值时必须落 false。插入用最少的必填列，失败即视为环境问题。
	//
	// 清理必须放 t.Cleanup 而不是成功路径末尾：name 有唯一约束，
	// 断言失败时若不清理，残留行会让下一次运行直接撞重名。
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(),
			`DELETE FROM datasource WHERE name = '__open_query_probe__'`); err != nil {
			t.Logf("cleanup probe: %v", err)
		}
	})
	// 先清一次：上一次运行若在注册 Cleanup 之前崩溃，残留行会让这次 INSERT
	// 撞 name 唯一约束。
	if _, err := pool.Exec(ctx,
		`DELETE FROM datasource WHERE name = '__open_query_probe__'`); err != nil {
		t.Fatalf("pre-clean probe: %v", err)
	}
	var got bool
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port)
		 VALUES ('__open_query_probe__', 'mysql', '127.0.0.1', 3306)
		 RETURNING open_query`).Scan(&got); err != nil {
		t.Fatalf("insert probe: %v", err)
	}
	if got {
		t.Error("open_query 的默认值必须是 false（默认需要申请）")
	}
}
