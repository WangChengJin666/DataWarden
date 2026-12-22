package db

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 迁移 0041 必须新增 password_enc 列、幂等、且**不动 password 列**。
//
// 三条断言分工：
//   - 文件断言守「脚本写成幂等形态」（每次启动重跑全部迁移，
//     不带 IF NOT EXISTS 第二次启动就会整体失败）；
//   - 库内探针守「这条 DDL 真能跑通、列真的建出来了」；
//   - 「password 列仍存在」守**迁移只增不改**：删掉明文列会让
//     「回填尚未跑完」的部署直接读不到密码，升级即断连。
//
// 变异哨兵：
//   - 去掉 IF NOT EXISTS → 文件断言红；
//   - 把表名 / 列名写错 → 库内探针红；
//   - 在 0041 里加 `DROP COLUMN password` → 最后一条红。
func TestMigrate_DatasourcePasswordEncColumn(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("migrations", "0041_datasource_password_enc.sql"))
	if err != nil {
		t.Fatalf("read 0041 migration: %v", err)
	}
	sql := string(raw)
	for _, want := range []string{
		"ADD COLUMN IF NOT EXISTS password_enc TEXT NOT NULL DEFAULT ''",
		"COMMENT ON COLUMN datasource.password_enc IS",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("0041 迁移缺少 %q：密文列缺失或不是幂等形态", want)
		}
	}
	if strings.Contains(strings.ToUpper(sql), "DROP COLUMN") {
		t.Fatal("0041 不得 DROP 任何列：迁移只增不改")
	}

	pool := testPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 再跑一遍：幂等性在这里直接验证。
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	for _, col := range []string{"password", "password_enc"} {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_schema='public' AND table_name='datasource' AND column_name = $1`,
			col).Scan(&n); err != nil {
			t.Fatalf("probe column %s: %v", col, err)
		}
		if n != 1 {
			t.Fatalf("datasource.%s 不存在：迁移跑完仍缺这一列", col)
		}
	}

	// 不显式给值时两列都必须落空串（NOT NULL DEFAULT ''）。
	//
	// 清理放 t.Cleanup：name 有唯一约束，断言失败时若不清理，
	// 残留行会让下一次运行直接撞重名。
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(),
			`DELETE FROM datasource WHERE name = '__password_enc_probe__'`); err != nil {
			t.Logf("cleanup probe: %v", err)
		}
	})
	if _, err := pool.Exec(ctx,
		`DELETE FROM datasource WHERE name = '__password_enc_probe__'`); err != nil {
		t.Fatalf("pre-clean probe: %v", err)
	}
	var plain, enc string
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port)
		 VALUES ('__password_enc_probe__', 'mysql', '127.0.0.1', 3306)
		 RETURNING password, password_enc`).Scan(&plain, &enc); err != nil {
		t.Fatalf("insert probe: %v", err)
	}
	if plain != "" || enc != "" {
		t.Fatalf("两列默认值必须都是空串：password=%q password_enc=%q", plain, enc)
	}
}
