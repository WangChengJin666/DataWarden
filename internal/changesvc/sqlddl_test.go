package changesvc

import (
	"context"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/model"
)

// ddlBackend 是一个「连接已配置」的空后端：受支持的 DDL 不会真的用到适配器。
func ddlBackend() *Backend { return &Backend{SQL: &snapshotStub{}} }

// 受支持的结构变更：新增字段与建表能解析出 plan，并按语句本身生成回滚（不依赖快照）。
func TestParseDDL_Supported(t *testing.T) {
	cases := []struct {
		name    string
		sql     string
		dialect Dialect
		action  rowAction
		rawName string
		cols    []string
		// table / database 是去引号后的名字（读表结构用）
		table, database string
		rollback        string
	}{
		{"单列", "ALTER TABLE cfg ADD COLUMN c INT", DialectGeneric, actAddColumn, "cfg", []string{"c"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN c"},
		{"省略 COLUMN（MySQL）", "ALTER TABLE cfg ADD c INT", DialectMySQL, actAddColumn, "cfg", []string{"c"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN c"},
		{"多列", "ALTER TABLE cfg ADD COLUMN a INT NOT NULL DEFAULT 0 COMMENT 'x,y', ADD COLUMN b DECIMAL(10,2)",
			DialectMySQL, actAddColumn, "cfg", []string{"a", "b"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN a, DROP COLUMN b"},
		{"带库前缀与引号", "ALTER TABLE `shop`.`cfg` ADD COLUMN `order` INT, ADD COLUMN `a``b` INT",
			DialectMySQL, actAddColumn, "`shop`.`cfg`", []string{"order", "a`b"}, "cfg", "shop",
			"ALTER TABLE `shop`.`cfg` DROP COLUMN `order`, DROP COLUMN `a``b`"},
		{"PG 双引号与 ONLY", `ALTER TABLE ONLY "shop"."Cfg" ADD COLUMN "Name" text, ADD COLUMN "a""b" int`,
			DialectGeneric, actAddColumn, `"shop"."Cfg"`, []string{"Name", "a\"b"}, "Cfg", "shop",
			`ALTER TABLE "shop"."Cfg" DROP COLUMN "Name", DROP COLUMN "a""b"`},
		{"MySQL 括号写法", "ALTER TABLE cfg ADD COLUMN (a INT, b VARCHAR(10), c DECIMAL(10,2) DEFAULT 1.5)",
			DialectMySQL, actAddColumn, "cfg", []string{"a", "b", "c"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN a, DROP COLUMN b, DROP COLUMN c"},
		{"类型里的括号与逗号", "ALTER TABLE cfg ADD COLUMN a ENUM('x','y') NOT NULL COMMENT 'a,b', ADD COLUMN b INT AFTER a",
			DialectMySQL, actAddColumn, "cfg", []string{"a", "b"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN a, DROP COLUMN b"},
		{"PG 生成列与外键", `ALTER TABLE cfg ADD COLUMN a int GENERATED ALWAYS AS IDENTITY, ADD COLUMN u int REFERENCES users (id)`,
			DialectGeneric, actAddColumn, "cfg", []string{"a", "u"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN a, DROP COLUMN u"},
		{"尾注释", "ALTER TABLE cfg ADD COLUMN a INT -- 备注\n, ADD COLUMN b INT -- x",
			DialectGeneric, actAddColumn, "cfg", []string{"a", "b"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN a, DROP COLUMN b"},
		{"MySQL # 注释里的逗号", "ALTER TABLE cfg ADD COLUMN a INT # a,b\n, ADD COLUMN b INT",
			DialectMySQL, actAddColumn, "cfg", []string{"a", "b"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN a, DROP COLUMN b"},
		{"表名叫 only", "ALTER TABLE only ADD COLUMN c INT", DialectGeneric, actAddColumn, "only", []string{"c"},
			"only", "", "ALTER TABLE only DROP COLUMN c"},
		{"建表", "CREATE TABLE cfg (id INT PRIMARY KEY, name VARCHAR(50))", DialectGeneric, actCreateTable, "cfg", nil,
			"cfg", "", "DROP TABLE cfg"},
		{"建表：表名加引号后 IF 不当关键字", "CREATE TABLE `if` (id INT)", DialectGeneric, actCreateTable, "`if`", nil,
			"if", "", "DROP TABLE `if`"},
		{"建表 PG 语法", `CREATE TABLE "Shop"."Cfg" (id serial PRIMARY KEY, t text COLLATE "C", n int GENERATED ALWAYS AS (a + 1) STORED)`,
			DialectGeneric, actCreateTable, `"Shop"."Cfg"`, nil, "Cfg", "Shop", `DROP TABLE "Shop"."Cfg"`},
		{"建表带注释与引擎", "CREATE TABLE cfg (id INT) ENGINE=InnoDB COMMENT 'a,b'", DialectMySQL, actCreateTable, "cfg", nil,
			"cfg", "", "DROP TABLE cfg"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := parseChangeSQL(c.sql, c.dialect)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if p.DDL || p.Why != "" {
				t.Fatalf("must be supported, got DDL=%v Why=%q", p.DDL, p.Why)
			}
			if p.Action != c.action {
				t.Fatalf("action = %q, want %q", p.Action, c.action)
			}
			if p.RawName != c.rawName {
				t.Fatalf("RawName = %q, want %q", p.RawName, c.rawName)
			}
			if strings.Join(p.Columns, ",") != strings.Join(c.cols, ",") {
				t.Fatalf("Columns = %v, want %v", p.Columns, c.cols)
			}
			if p.Table.Table != c.table || p.Table.Database != c.database {
				t.Fatalf("table = %+v, want %s.%s", p.Table, c.database, c.table)
			}
			// 回滚不依赖快照：nil 快照也要能生成
			if got := BuildSQLRollback(p, nil); got != c.rollback {
				t.Fatalf("rollback = %q, want %q", got, c.rollback)
			}
			// 提交链路：SnapshotSQL 不连库、不带告警，SnapshotChange 据此给出回滚
			snap := (&Service{}).SnapshotSQL(nil, nil, "shop", c.sql, c.dialect)
			if snap.Warning != "" {
				t.Fatalf("SnapshotSQL warning = %q", snap.Warning)
			}
			typ := model.TypePostgreSQL
			if c.dialect == DialectMySQL {
				typ = model.TypeMySQL
			}
			_, gen := (&Service{}).SnapshotChange(context.Background(), Target{Type: typ}, ddlBackend(), c.sql)
			if gen != c.rollback {
				t.Fatalf("SnapshotChange rollback = %q, want %q", gen, c.rollback)
			}
			// 通用校验（条数 / 禁止关键字）也放行
			if err := ValidateChangeSQL(c.sql, c.dialect); err != nil {
				t.Fatalf("ValidateChangeSQL: %v", err)
			}
		})
	}
}

// 不支持的结构变更：解析成功但带 Why（提交时按它拒绝），并且生成不出回滚。
func TestParseDDL_Rejected(t *testing.T) {
	cases := []struct {
		name, sql, want string
	}{
		{"删列", "ALTER TABLE cfg DROP COLUMN c", "不支持「DROP」"},
		{"改列", "ALTER TABLE cfg MODIFY c BIGINT", "不支持「MODIFY」"},
		{"重命名列", "ALTER TABLE cfg CHANGE c c2 INT", "不支持「CHANGE」"},
		{"改默认值", "ALTER TABLE cfg ALTER COLUMN c SET DEFAULT 1", "不支持「ALTER」"},
		{"重命名表", "ALTER TABLE cfg RENAME TO cfg2", "不支持「RENAME」"},
		{"加索引", "ALTER TABLE cfg ADD INDEX idx (c)", "不支持 ADD INDEX"},
		{"加主键", "ALTER TABLE cfg ADD PRIMARY KEY (c)", "不支持 ADD PRIMARY"},
		{"加约束", "ALTER TABLE cfg ADD CONSTRAINT fk FOREIGN KEY (a) REFERENCES t (id)", "不支持 ADD CONSTRAINT"},
		{"加分区", "ALTER TABLE cfg ADD PARTITION (PARTITION p1 VALUES LESS THAN (10))", "不支持 ADD PARTITION"},
		{"新增与删列混写", "ALTER TABLE cfg ADD COLUMN a INT, DROP COLUMN b", "不支持「DROP」"},
		{"IF NOT EXISTS", "ALTER TABLE cfg ADD COLUMN IF NOT EXISTS c INT", "IF NOT EXISTS"},
		{"IF EXISTS", "ALTER TABLE IF EXISTS cfg ADD COLUMN c INT", "IF EXISTS"},
		{"括号不闭合", "ALTER TABLE cfg ADD COLUMN (a INT, b INT", "括号"},
		{"缺列名", "ALTER TABLE cfg ADD COLUMN", "缺列名"},
		{"缺类型", "ALTER TABLE cfg ADD COLUMN c", "缺类型定义"},
		{"引号不闭合", "ALTER TABLE cfg ADD COLUMN `c INT", "缺列名"},
		{"ALTER 非 TABLE", "ALTER VIEW cfg AS SELECT 1", "ALTER 只支持 ALTER TABLE"},
		{"CREATE INDEX", "CREATE INDEX idx ON cfg (c)", "CREATE INDEX"},
		{"CREATE TABLE IF NOT EXISTS", "CREATE TABLE IF NOT EXISTS cfg (id INT)", "IF NOT EXISTS"},
		{"CREATE TABLE LIKE", "CREATE TABLE cfg LIKE other", "LIKE"},
		{"CREATE TABLE AS", "CREATE TABLE cfg AS SELECT * FROM other", "AS SELECT"},
		{"CREATE TEMP TABLE", "CREATE TEMP TABLE cfg (id INT)", "CREATE TEMP"},
		{"RENAME TABLE", "RENAME TABLE cfg TO cfg2", "结构变更"},
		{"DROP INDEX", "DROP INDEX idx ON cfg", "结构变更"},
		{"CREATE TABLE 缺表名", "CREATE TABLE (id INT)", "表名"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := parseChangeSQL(c.sql, DialectGeneric)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if !p.DDL || p.Why == "" {
				t.Fatalf("must be rejected, got %+v", p)
			}
			if !strings.Contains(p.Why, c.want) {
				t.Fatalf("Why = %q, want contains %q", p.Why, c.want)
			}
			if got := BuildSQLRollback(p, &Snapshot{}); got != "" {
				t.Fatalf("must not generate rollback, got %q", got)
			}
			snap := (&Service{}).SnapshotSQL(nil, nil, "shop", c.sql, DialectGeneric)
			if snap.Warning == "" {
				t.Fatal("SnapshotSQL must carry a warning")
			}
			_, gen := (&Service{}).SnapshotChange(context.Background(), Target{}, ddlBackend(), c.sql)
			if gen != "" {
				t.Fatalf("SnapshotChange must not generate rollback, got %q", gen)
			}
			// Prepare 只给告警、不报错：解析不了不等于不能执行
			_, warn, perr := Prepare(model.TypePostgreSQL, c.sql)
			if perr != nil || warn == "" {
				t.Fatalf("Prepare = (%q, %v), want warning", warn, perr)
			}
		})
	}
}

// DML 与其它语句不因 DDL 解析器的引入而改变：首词不是 ALTER / CREATE 的一律走原路径。
func TestParseDDL_NonDDLUnaffected(t *testing.T) {
	if _, ok := parseDDLText("UPDATE cfg SET a = 1", newClauses("UPDATE cfg SET a = 1", false), DialectGeneric); ok {
		t.Fatal("UPDATE must not be handled by parseDDLText")
	}
	if _, ok := parseDDLText("DROP TABLE cfg", newClauses("DROP TABLE cfg", false), DialectGeneric); ok {
		t.Fatal("DROP must not be handled by parseDDLText")
	}
	if _, err := parseChangeSQL("UPDATE cfg SET a = 1"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := ValidateChangeSQL("DROP TABLE cfg", DialectGeneric); err == nil {
		t.Fatal("DROP TABLE must still be denied")
	}
}

func TestReadQualifiedName(t *testing.T) {
	cases := []struct {
		in          string
		raw, db, tb string
		next        int
		ok          bool
	}{
		{"cfg ADD", "cfg", "", "cfg", 3, true},
		{"db . cfg ADD", "db.cfg", "db", "cfg", 8, true},
		{"`db`.`cfg` x", "`db`.`cfg`", "db", "cfg", 10, true},
		{`"db"."cfg" x`, `"db"."cfg"`, "db", "cfg", 10, true},
		{`"a""b" x`, `"a""b"`, "", `a"b`, 6, true},
		{"`a``b` x", "`a``b`", "", "a`b", 6, true},
		{"db.", "", "", "", 2, false},
		{"`db x", "", "", "", 0, false},
		{"1abc x", "", "", "", 0, false},
		{"(a INT)", "", "", "", 0, false},
	}
	for _, c := range cases {
		raw, ref, next, ok := readQualifiedName(c.in, 0)
		if ok != c.ok || raw != c.raw || ref.Database != c.db || ref.Table != c.tb || next != c.next {
			t.Errorf("%q: got (%q, %+v, %d, %v), want (%q, %s.%s, %d, %v)",
				c.in, raw, ref, next, ok, c.raw, c.db, c.tb, c.next, c.ok)
		}
	}
}
