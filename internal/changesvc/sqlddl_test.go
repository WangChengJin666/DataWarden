package changesvc

import (
	"context"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/model"
)

// ddlBackend 是一个「连接已配置」的空后端：受支持的 DDL 不会真的用到适配器。
func ddlBackend() *Backend { return &Backend{SQL: &snapshotStub{}} }

// 受支持的结构变更：新增类 ALTER、建表、建索引能解析出 plan，并按语句本身生成回滚（不依赖快照）。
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
		{"单列", "ALTER TABLE cfg ADD COLUMN c INT", DialectGeneric, actAlterTable, "cfg", []string{"c"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN c"},
		{"省略 COLUMN（MySQL）", "ALTER TABLE cfg ADD c INT", DialectMySQL, actAlterTable, "cfg", []string{"c"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN c"},
		{"多列", "ALTER TABLE cfg ADD COLUMN a INT NOT NULL DEFAULT 0 COMMENT 'x,y', ADD COLUMN b DECIMAL(10,2)",
			DialectMySQL, actAlterTable, "cfg", []string{"a", "b"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN b, DROP COLUMN a"},
		{"带库前缀与引号", "ALTER TABLE `shop`.`cfg` ADD COLUMN `order` INT, ADD COLUMN `a``b` INT",
			DialectMySQL, actAlterTable, "`shop`.`cfg`", []string{"order", "a`b"}, "cfg", "shop",
			"ALTER TABLE `shop`.`cfg` DROP COLUMN `a``b`, DROP COLUMN `order`"},
		{"PG 双引号与 ONLY", `ALTER TABLE ONLY "shop"."Cfg" ADD COLUMN "Name" text, ADD COLUMN "a""b" int`,
			DialectGeneric, actAlterTable, `"shop"."Cfg"`, []string{"Name", "a\"b"}, "Cfg", "shop",
			`ALTER TABLE "shop"."Cfg" DROP COLUMN "a""b", DROP COLUMN "Name"`},
		{"MySQL 括号写法", "ALTER TABLE cfg ADD COLUMN (a INT, b VARCHAR(10), c DECIMAL(10,2) DEFAULT 1.5)",
			DialectMySQL, actAlterTable, "cfg", []string{"a", "b", "c"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN c, DROP COLUMN b, DROP COLUMN a"},
		{"类型里的括号与逗号", "ALTER TABLE cfg ADD COLUMN a ENUM('x','y') NOT NULL COMMENT 'a,b', ADD COLUMN b INT AFTER a",
			DialectMySQL, actAlterTable, "cfg", []string{"a", "b"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN b, DROP COLUMN a"},
		{"PG 生成列与列选项", `ALTER TABLE cfg ADD COLUMN a int GENERATED ALWAYS AS IDENTITY, ADD COLUMN u numeric(10,2) NOT NULL DEFAULT 0 COLLATE "C"`,
			DialectGeneric, actAlterTable, "cfg", []string{"a", "u"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN u, DROP COLUMN a"},
		{"MySQL 列选项 ON UPDATE 与字符集", "ALTER TABLE cfg ADD COLUMN a timestamp NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT 'x', ADD COLUMN b varchar(10) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin AFTER a",
			DialectMySQL, actAlterTable, "cfg", []string{"a", "b"}, "cfg", "", "ALTER TABLE cfg DROP COLUMN b, DROP COLUMN a"},
		{"MySQL 列级 UNIQUE / PRIMARY KEY 随列撤回", "ALTER TABLE cfg ADD COLUMN a INT NOT NULL UNIQUE, ADD COLUMN b INT PRIMARY KEY",
			DialectMySQL, actAlterTable, "cfg", []string{"a", "b"}, "cfg", "", "ALTER TABLE cfg DROP COLUMN b, DROP COLUMN a"},
		// 第三轮复核补充：PG 部分索引 / 约束的 WHERE 表达式里括号任意
		{"PG 部分索引 WHERE 带括号", `CREATE INDEX i ON cfg (a) WHERE (a > 1 AND lower(b) = 'x') OR a IN (1,2,3)`, DialectGeneric, actCreateIndex, "cfg", nil,
			"cfg", "", "DROP INDEX i"},
		{"PG 约束 WHERE 带函数", `ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE (a) WITH (fillfactor=70) WHERE coalesce(a, 0) > 0 DEFERRABLE`, DialectGeneric, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP CONSTRAINT uq"},
		{"PG WHERE 里 EXISTS 子查询", `CREATE INDEX i ON cfg (a) WHERE EXISTS (SELECT 1 FROM u WHERE u.id = cfg.id)`, DialectGeneric, actCreateIndex, "cfg", nil,
			"cfg", "", "DROP INDEX i"},
		{"字符串里的双横线与井号", "ALTER TABLE cfg ADD COLUMN a INT COMMENT 'x--y#1'", DialectMySQL, actAlterTable, "cfg", []string{"a"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN a"},
		{"MySQL 建索引尾随 # 注释", "CREATE INDEX i ON cfg (a) # 备注\n", DialectMySQL, actCreateIndex, "cfg", nil,
			"cfg", "", "DROP INDEX i ON cfg"},
		{"MySQL 带引号大写索引名的回滚用原名", "ALTER TABLE cfg ADD INDEX `Idx` (a), ADD INDEX `idx2` (b)", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX `idx2`, DROP INDEX `Idx`"},
		{"PG 索引注释里的双横线与井号", "CREATE INDEX i ON cfg (a) -- x--y#1\n WHERE (a > 1)", DialectGeneric, actCreateIndex, "cfg", nil,
			"cfg", "", "DROP INDEX i"},
		{"MySQL 约束式唯一索引带索引名再接 USING", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE INDEX idx2 USING btree (a)", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX idx2"},
		{"MySQL 约束式唯一索引 USING 不当名字", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE KEY USING BTREE (a)", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX uq"},
		{"MySQL 约束式唯一索引带索引名", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE KEY idx2 (a)", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX idx2"},
		{"MySQL 约束式唯一索引 UNIQUE INDEX 带索引名与选项", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE INDEX idx2 (a) USING BTREE", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX idx2"},
		{"MySQL 约束式唯一索引不带索引名用约束名", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE KEY (a)", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX uq"},
		{"PG 建索引 schema 与表名引号里都带点", `CREATE INDEX i ON "a.b"."t.u" (a)`, DialectGeneric, actCreateIndex, `"a.b"."t.u"`, nil,
			"t.u", "a.b", `DROP INDEX "a.b".i`},
		{"PG 建索引 ON ONLY 表", "CREATE INDEX i ON ONLY cfg (a)", DialectGeneric, actCreateIndex, "cfg", nil,
			"cfg", "", "DROP INDEX i"},
		{"PG 默认值里双写引号与逗号 DROP 字样", `ALTER TABLE cfg ADD COLUMN a TEXT DEFAULT 'x'', DROP COLUMN b'`, DialectGeneric, actAlterTable, "cfg", []string{"a"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN a"},
		{"PG E 串里反斜杠转义引号", `ALTER TABLE cfg ADD COLUMN a TEXT DEFAULT E'it\'s, DROP COLUMN b'`, DialectGeneric, actAlterTable, "cfg", []string{"a"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN a"},
		{"MySQL 字符串里反斜杠转义引号", `ALTER TABLE cfg ADD COLUMN a TEXT DEFAULT 'it\'s, DROP COLUMN b'`, DialectMySQL, actAlterTable, "cfg", []string{"a"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN a"},
		{"PG 生成列引用含 $ 的列名", "ALTER TABLE cfg ADD COLUMN a INT GENERATED ALWAYS AS (c$y$z) STORED", DialectGeneric, actAlterTable, "cfg", []string{"a"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN a"},
		{"括号写法带反引号列名", "ALTER TABLE cfg ADD COLUMN (`index` INT, `b` VARCHAR(10))", DialectMySQL, actAlterTable, "cfg", []string{"index", "b"},
			"cfg", "", "ALTER TABLE cfg DROP COLUMN `b`, DROP COLUMN `index`"},
		{"PG ONLY 后接引号表名", `ALTER TABLE ONLY "Cfg" ADD COLUMN a int`, DialectGeneric, actAlterTable, `"Cfg"`, []string{"a"},
			"Cfg", "", `ALTER TABLE "Cfg" DROP COLUMN a`},
		{"MySQL KEY_BLOCK_SIZE 带数字", "ALTER TABLE cfg ADD INDEX i (a) KEY_BLOCK_SIZE 8 USING BTREE", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX i"},
		{"PG 建表带表选项", `CREATE TABLE cfg (id int) PARTITION BY RANGE (id) TABLESPACE fast_ts`, DialectGeneric, actCreateTable, "cfg", nil,
			"cfg", "", "DROP TABLE cfg"},
		{"尾注释", "ALTER TABLE cfg ADD COLUMN a INT -- 备注\n, ADD COLUMN b INT -- x",
			DialectGeneric, actAlterTable, "cfg", []string{"a", "b"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN b, DROP COLUMN a"},
		{"MySQL # 注释里的逗号", "ALTER TABLE cfg ADD COLUMN a INT # a,b\n, ADD COLUMN b INT",
			DialectMySQL, actAlterTable, "cfg", []string{"a", "b"}, "cfg", "",
			"ALTER TABLE cfg DROP COLUMN b, DROP COLUMN a"},
		{"表名叫 only", "ALTER TABLE only ADD COLUMN c INT", DialectGeneric, actAlterTable, "only", []string{"c"},
			"only", "", "ALTER TABLE only DROP COLUMN c"},
		// 索引 / 主键 / 唯一约束（MySQL）
		{"MySQL 加索引", "ALTER TABLE cfg ADD INDEX idx_a (a, b)", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX idx_a"},
		{"MySQL 加唯一索引带选项", "ALTER TABLE `shop`.`cfg` ADD UNIQUE KEY `uk_a` (`a`) USING BTREE", DialectMySQL, actAlterTable, "`shop`.`cfg`", nil,
			"cfg", "shop", "ALTER TABLE `shop`.`cfg` DROP INDEX `uk_a`"},
		{"MySQL 全文与前缀索引", "ALTER TABLE cfg ADD FULLTEXT INDEX ft_v (v), ADD SPATIAL INDEX sp (g), ADD KEY k2 (a(10) DESC)", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX k2, DROP INDEX sp, DROP INDEX ft_v"},
		{"MySQL 加主键", "ALTER TABLE cfg ADD PRIMARY KEY (id) USING BTREE", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP PRIMARY KEY"},
		{"MySQL 带约束名的主键与唯一", "ALTER TABLE cfg ADD CONSTRAINT pk PRIMARY KEY (id), ADD CONSTRAINT uq UNIQUE (a)", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX uq, DROP PRIMARY KEY"},
		{"MySQL 列与索引混写：回滚逆序", "ALTER TABLE cfg ADD COLUMN a INT, ADD INDEX idx_a (a), ADD COLUMN b INT, ADD PRIMARY KEY (id)", DialectMySQL, actAlterTable, "cfg", []string{"a", "b"},
			"cfg", "", "ALTER TABLE cfg DROP PRIMARY KEY, DROP COLUMN b, DROP INDEX idx_a, DROP COLUMN a"},
		{"MySQL 列名叫 index 加引号", "ALTER TABLE cfg ADD COLUMN `index` INT, ADD INDEX i (`index`)", DialectMySQL, actAlterTable, "cfg", []string{"index"},
			"cfg", "", "ALTER TABLE cfg DROP INDEX i, DROP COLUMN `index`"},
		// 索引 / 主键 / 唯一约束（PostgreSQL）
		{"PG 唯一约束", `ALTER TABLE ONLY public.cfg ADD CONSTRAINT "Uq" UNIQUE (a, b)`, DialectGeneric, actAlterTable, "public.cfg", nil,
			"cfg", "public", `ALTER TABLE public.cfg DROP CONSTRAINT "Uq"`},
		{"PG 主键约束与列混写", `ALTER TABLE cfg ADD COLUMN a int, ADD CONSTRAINT pk PRIMARY KEY (id)`, DialectGeneric, actAlterTable, "cfg", []string{"a"},
			"cfg", "", "ALTER TABLE cfg DROP CONSTRAINT pk, DROP COLUMN a"},
		// 建表
		{"建表", "CREATE TABLE cfg (id INT PRIMARY KEY, name VARCHAR(50))", DialectGeneric, actCreateTable, "cfg", nil,
			"cfg", "", "DROP TABLE cfg"},
		{"建表：表名加引号后 IF 不当关键字", "CREATE TABLE `if` (id INT)", DialectGeneric, actCreateTable, "`if`", nil,
			"if", "", "DROP TABLE `if`"},
		{"建表 PG 语法", `CREATE TABLE "Shop"."Cfg" (id serial PRIMARY KEY, t text COLLATE "C", n int GENERATED ALWAYS AS (a + 1) STORED)`,
			DialectGeneric, actCreateTable, `"Shop"."Cfg"`, nil, "Cfg", "Shop", `DROP TABLE "Shop"."Cfg"`},
		{"建表带注释与引擎", "CREATE TABLE cfg (id INT) ENGINE=InnoDB COMMENT 'a,b'", DialectMySQL, actCreateTable, "cfg", nil,
			"cfg", "", "DROP TABLE cfg"},
		// 建索引
		{"MySQL 建索引", "CREATE INDEX idx_a ON cfg (a DESC, b)", DialectMySQL, actCreateIndex, "cfg", nil,
			"cfg", "", "DROP INDEX idx_a ON cfg"},
		{"MySQL 唯一索引带库与引号", "CREATE UNIQUE INDEX `uk` ON `shop`.`cfg` (`a`(10)) ALGORITHM=INPLACE", DialectMySQL, actCreateIndex, "`shop`.`cfg`", nil,
			"cfg", "shop", "DROP INDEX `uk` ON `shop`.`cfg`"},
		{"PG 建索引", `CREATE INDEX "Idx" ON public.cfg USING btree (a NULLS LAST, b) WITH (fillfactor = 70) WHERE v IS NOT NULL`, DialectGeneric, actCreateIndex, "public.cfg", nil,
			"cfg", "public", `DROP INDEX public."Idx"`},   // PG 索引建在表所在 schema 里
		{"PG 并发建唯一索引", "CREATE UNIQUE INDEX CONCURRENTLY IF_ON_X ON cfg USING gin (j)", DialectGeneric, actCreateIndex, "cfg", nil,
			"cfg", "", "DROP INDEX CONCURRENTLY IF_ON_X"},
		// 审查补充：选项放行
		{"MySQL 建索引 USING 在前 + 部分索引", "CREATE INDEX i ON cfg USING btree (a) WHERE v IS NOT NULL", DialectMySQL, actCreateIndex, "cfg", nil,
			"cfg", "", "DROP INDEX i ON cfg"},
		{"MySQL 表名 only.t 不剥 ONLY", "ALTER TABLE only.t ADD COLUMN a INT", DialectMySQL, actAlterTable, "only.t", []string{"a"},
			"t", "only", "ALTER TABLE only.t DROP COLUMN a"},
		{"PG 带表空间的唯一约束", `ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE (a) USING INDEX TABLESPACE fast_ts NOT VALID`, DialectGeneric, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP CONSTRAINT uq"},
		{"MySQL 带解析器与注释的索引", "ALTER TABLE cfg ADD FULLTEXT INDEX ft (v) WITH PARSER ngram COMMENT 'a,b'", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX ft"},
		{"MySQL USING 写在列清单前", "ALTER TABLE cfg ADD INDEX i USING BTREE (a)", DialectMySQL, actAlterTable, "cfg", nil,
			"cfg", "", "ALTER TABLE cfg DROP INDEX i"},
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
		dialect         Dialect
	}{
		{"删列", "ALTER TABLE cfg DROP COLUMN c", "不支持「DROP」", DialectGeneric},
		{"改列", "ALTER TABLE cfg MODIFY c BIGINT", "不支持「MODIFY」", DialectGeneric},
		{"重命名列", "ALTER TABLE cfg CHANGE c c2 INT", "不支持「CHANGE」", DialectGeneric},
		{"改默认值", "ALTER TABLE cfg ALTER COLUMN c SET DEFAULT 1", "不支持「ALTER」", DialectGeneric},
		{"重命名表", "ALTER TABLE cfg RENAME TO cfg2", "不支持「RENAME」", DialectGeneric},
		{"删索引", "ALTER TABLE cfg DROP INDEX idx", "不支持「DROP」", DialectGeneric},
		{"加外键", "ALTER TABLE cfg ADD FOREIGN KEY (a) REFERENCES t (id)", "不支持 ADD FOREIGN", DialectGeneric},
		{"加 CHECK", "ALTER TABLE cfg ADD CONSTRAINT ck CHECK (a > 0)", "不支持 ADD CONSTRAINT ck CHECK", DialectGeneric},
		{"加分区", "ALTER TABLE cfg ADD PARTITION (PARTITION p1 VALUES LESS THAN (10))", "不支持 ADD PARTITION", DialectGeneric},
		{"无名索引：MySQL 自动取名", "ALTER TABLE cfg ADD INDEX (a)", "显式写索引名", DialectMySQL},
		{"无名唯一索引", "ALTER TABLE cfg ADD UNIQUE (a)", "显式写索引名", DialectMySQL},
		{"无名主键（PG 约束名自动生成）", "ALTER TABLE cfg ADD PRIMARY KEY (id)", "ADD CONSTRAINT 约束名 PRIMARY KEY", DialectGeneric},
		{"PG 不支持 ADD INDEX", "ALTER TABLE cfg ADD INDEX idx (a)", "PostgreSQL 的 ALTER TABLE 不支持 ADD INDEX", DialectGeneric},
		{"PG 不支持 ADD UNIQUE KEY", "ALTER TABLE cfg ADD UNIQUE KEY uk (a)", "不支持 ADD UNIQUE", DialectGeneric},
		{"无名约束", "ALTER TABLE cfg ADD CONSTRAINT UNIQUE (a)", "缺约束名", DialectGeneric},
		{"MySQL 不支持 CONCURRENTLY 建索引", "CREATE INDEX CONCURRENTLY i ON cfg (a)", "MySQL 不支持", DialectMySQL},
		{"新增与删列混写", "ALTER TABLE cfg ADD COLUMN a INT, DROP COLUMN b", "不支持「DROP」", DialectGeneric},
		{"IF NOT EXISTS 列", "ALTER TABLE cfg ADD COLUMN IF NOT EXISTS c INT", "IF NOT EXISTS", DialectGeneric},
		{"IF EXISTS 表", "ALTER TABLE IF EXISTS cfg ADD COLUMN c INT", "IF EXISTS", DialectGeneric},
		{"IF NOT EXISTS 索引", "CREATE INDEX IF NOT EXISTS i ON cfg (a)", "IF NOT EXISTS", DialectGeneric},
		{"无名建索引", "CREATE INDEX ON cfg (a)", "显式写索引名", DialectGeneric},
		{"建索引缺列清单", "CREATE INDEX i ON cfg", "缺列清单", DialectGeneric},
		{"括号不闭合", "ALTER TABLE cfg ADD COLUMN (a INT, b INT", "括号", DialectGeneric},
		{"缺列名", "ALTER TABLE cfg ADD COLUMN", "缺列名", DialectGeneric},
		{"缺类型", "ALTER TABLE cfg ADD COLUMN c", "缺类型定义", DialectGeneric},
		{"引号不闭合", "ALTER TABLE cfg ADD COLUMN `c INT", "没闭合", DialectGeneric},
		// 第五轮复核补充：PG 标识符允许高字节，`é$tag$` 不是美元引用；USING 不是索引名
		{"PG 高字节紧贴美元引用后藏分号", "CREATE TABLE t (é$tag$ int, b int); DROP TABLE u; SELECT 1 -- x$tag$)", "一条子单只能有一条语句", DialectGeneric},
		{"PG 建索引三段名", "CREATE INDEX i ON catalog.public.cfg (a)", "三段名", DialectGeneric},
		{"MySQL 约束式唯一索引 USING 后不是方法名", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE KEY USING 8 (a)", "USING 后面只能是 BTREE 或 HASH", DialectMySQL},
		{"ALTER 非 TABLE", "ALTER VIEW cfg AS SELECT 1", "ALTER 只支持 ALTER TABLE", DialectGeneric},
		{"ALTER INDEX", "ALTER INDEX idx RENAME TO idx2", "ALTER 只支持 ALTER TABLE", DialectGeneric},
		{"CREATE VIEW", "CREATE VIEW v AS SELECT 1", "不支持 CREATE VIEW", DialectGeneric},
		{"CREATE TABLE IF NOT EXISTS", "CREATE TABLE IF NOT EXISTS cfg (id INT)", "IF NOT EXISTS", DialectGeneric},
		{"CREATE TABLE LIKE", "CREATE TABLE cfg LIKE other", "LIKE", DialectGeneric},
		{"CREATE TABLE AS", "CREATE TABLE cfg AS SELECT * FROM other", "AS SELECT", DialectGeneric},
		{"CREATE TEMP TABLE", "CREATE TEMP TABLE cfg (id INT)", "CREATE TEMP", DialectGeneric},
		{"RENAME TABLE", "RENAME TABLE cfg TO cfg2", "结构变更", DialectGeneric},
		{"DROP INDEX", "DROP INDEX idx ON cfg", "结构变更", DialectGeneric},
		{"CREATE TABLE 缺表名", "CREATE TABLE (id INT)", "表名", DialectGeneric},
		// 审查补充：括号写法里的表级约束不是列
		{"括号写法里的主键", "ALTER TABLE cfg ADD COLUMN (a INT, PRIMARY KEY (a))", "只能写列定义", DialectMySQL},
		{"括号写法里的唯一键", "ALTER TABLE cfg ADD COLUMN (a INT, UNIQUE KEY (a))", "只能写列定义", DialectMySQL},
		{"括号写法里删列", "ALTER TABLE cfg ADD COLUMN (a INT, DROP COLUMN b)", "只能写列定义", DialectMySQL},
		// 审查补充：列清单后面的尾巴
		{"建索引后接逗号", "CREATE INDEX i ON cfg (a), DROP TABLE cfg", "多余的逗号", DialectGeneric},
		{"建索引后接第二个 ON", "CREATE INDEX i ON cfg (a) ON u (b)", "无法识别的「ON」", DialectGeneric},
		{"加索引后接 DROP", "ALTER TABLE cfg ADD INDEX i (a) DROP COLUMN b", "无法识别的「DROP」", DialectMySQL},
		{"加索引缺列清单", "ALTER TABLE cfg ADD INDEX i", "缺列清单", DialectMySQL},
		{"加主键缺列清单", "ALTER TABLE cfg ADD PRIMARY KEY", "缺列清单", DialectMySQL},
		{"约束后接多余动作", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE (a) RENAME TO x", "无法识别的「RENAME」", DialectGeneric},
		// 审查补充：可执行注释与多语句
		{"建索引里的可执行注释", "CREATE INDEX i ON cfg (a) /*!40100 , DROP TABLE u */", "可执行注释", DialectMySQL},
		{"加列里的可执行注释", "ALTER TABLE cfg ADD COLUMN a INT /*!40101 , DROP COLUMN b */", "可执行注释", DialectMySQL},
		{"建索引多条语句", "CREATE INDEX i ON cfg (a); DROP TABLE cfg", "一条子单只能有一条语句", DialectGeneric},
		{"建表多条语句", "CREATE TABLE cfg (id INT); DROP TABLE u", "一条子单只能有一条语句", DialectGeneric},
		// 审查补充：重复动作
		{"重复索引名", "ALTER TABLE cfg ADD INDEX i (a), ADD INDEX i (b)", "重复新增 i", DialectMySQL},
		{"重复主键", "ALTER TABLE cfg ADD PRIMARY KEY (id), ADD PRIMARY KEY (id2)", "重复新增 PRIMARY", DialectMySQL},
		{"重复列", "ALTER TABLE cfg ADD COLUMN a INT, ADD COLUMN a INT", "重复新增 a", DialectGeneric},
		{"PG 重复约束名", "ALTER TABLE cfg ADD CONSTRAINT pk PRIMARY KEY (id), ADD CONSTRAINT pk UNIQUE (a)", "重复新增 pk", DialectGeneric},
		// 审查补充：其它
		{"列名带点", "ALTER TABLE cfg ADD a.b INT", "以 . 开头", DialectGeneric},
		{"算法子句", "ALTER TABLE cfg ADD COLUMN a INT, ALGORITHM=INPLACE, LOCK=NONE", "ALGORITHM 子句", DialectMySQL},
		{"锁子句", "ALTER TABLE cfg ADD COLUMN a INT, LOCK=NONE", "LOCK 子句", DialectMySQL},
		{"无法识别的动作", "ALTER TABLE cfg ADD COLUMN a INT, (b INT)", "无法识别的动作", DialectGeneric},
		{"MySQL 不剥 ONLY", "ALTER TABLE ONLY cfg ADD COLUMN a INT", "不支持「CFG」", DialectMySQL},
		// 第二轮审查补充
		{"WHERE 后多余的右括号", "ALTER TABLE cfg ADD INDEX i (a) WHERE v IS NOT NULL) DROP COLUMN b", "多余的右括号", DialectMySQL},
		{"WHERE 后顶层逗号", "ALTER TABLE cfg ADD INDEX i (a) WHERE v IS NOT NULL , DROP COLUMN b", "不支持「DROP」", DialectMySQL},
		{"建索引 USING 后缺方法名", "CREATE INDEX i ON cfg USING (a)", "缺索引方法名", DialectGeneric},
		{"加索引括号不闭合", "ALTER TABLE cfg ADD INDEX i (a", "没有闭合", DialectMySQL},
		{"加索引名字后接别的词", "ALTER TABLE cfg ADD INDEX i x (a)", "后面应该是列清单", DialectMySQL},
		{"ADD UNIQUE 未写 KEY", "ALTER TABLE cfg ADD UNIQUE uk (a)", "不支持 ADD UNIQUE", DialectMySQL},
		{"ADD CONSTRAINT 后缺名", "ALTER TABLE cfg ADD CONSTRAINT", "缺约束名", DialectGeneric},
		{"ADD CONSTRAINT 只有名字", "ALTER TABLE cfg ADD CONSTRAINT uq", "后面缺 PRIMARY KEY 或 UNIQUE", DialectGeneric},
		{"ADD CONSTRAINT PRIMARY 缺 KEY", "ALTER TABLE cfg ADD CONSTRAINT pk PRIMARY (a)", "不支持 ADD CONSTRAINT pk PRIMARY", DialectGeneric},
		{"ADD PRIMARY 缺 KEY", "ALTER TABLE cfg ADD PRIMARY (a)", "不支持 ADD PRIMARY", DialectMySQL},
		{"ALTER 后没有动作", "ALTER TABLE cfg", "没有任何新增动作", DialectGeneric},
		{"括号写法缺类型", "ALTER TABLE cfg ADD COLUMN (a INT, b)", "缺类型定义", DialectMySQL},
		{"括号写法空括号", "ALTER TABLE cfg ADD COLUMN ()", "没有列定义", DialectMySQL},
		{"建索引名以数字开头", "CREATE INDEX 123 ON cfg (a)", "显式写索引名", DialectGeneric},
		{"建索引名后接别的词", "CREATE INDEX i foo ON cfg (a)", "索引名后面必须是 ON 表", DialectGeneric},
		{"建索引缺表名", "CREATE INDEX i ON", "无法识别 CREATE INDEX … ON 后面的表名", DialectGeneric},
		{"ALTER INDEX 不可识别", "ALTER INDEX i REBUILD", "ALTER 只支持 ALTER TABLE", DialectGeneric},
		// 第二轮 SQL 复核补充：选项之后不能再藏改动
		{"WHERE 后接 DROP", "ALTER TABLE cfg ADD INDEX i (a) WHERE 1=1 DROP COLUMN b", "「DROP」", DialectMySQL},
		{"WHERE 后接 ADD", "ALTER TABLE cfg ADD INDEX i (a) WHERE 1=1 ADD COLUMN c INT", "「ADD」", DialectMySQL},
		{"WHERE 后接 ON", "CREATE INDEX i ON cfg (a) WHERE x ON u (b)", "「ON」", DialectGeneric},
		{"WHERE 后再接选项", "ALTER TABLE cfg ADD INDEX i (a) WHERE 1=1 USING BTREE (b)", "「USING」", DialectMySQL},
		{"WITH PARSER 后接 DROP", "ALTER TABLE cfg ADD FULLTEXT INDEX ft (v) WITH PARSER ngram DROP COLUMN b", "「DROP」", DialectMySQL},
		{"WITH PARSER 带引号名字后接 DROP", "ALTER TABLE cfg ADD FULLTEXT INDEX ft (v) WITH PARSER `ngram` DROP COLUMN b", "「DROP」", DialectMySQL},
		{"PG 约束 WHERE 后接 DROP", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE (a) WHERE 1=1 DROP COLUMN b", "「DROP」", DialectGeneric},
		{"TABLESPACE 后再开括号", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE (a) USING INDEX TABLESPACE ts USING BTREE (b)", "多余的括号", DialectGeneric},
		{"TABLESPACE 后接 INDEX 括号", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE (a) USING INDEX TABLESPACE ts INDEX (b)", "多余的括号", DialectGeneric},
		{"列定义后接 DROP COLUMN", "ALTER TABLE cfg ADD COLUMN a INT DROP COLUMN b", "「DROP」", DialectGeneric},
		{"列定义里注释拆开的 DROP", "ALTER TABLE cfg ADD COLUMN a INT DR/*x*/OP COLUMN b", "词中间夹注释", DialectGeneric},
		{"MySQL 词中间夹行注释", "ALTER TABLE cfg ADD COLUMN a INT DR-- x\nOP COLUMN b", "词中间夹注释", DialectMySQL},
		{"列定义后接另一列", "ALTER TABLE cfg ADD COLUMN a INT ADD COLUMN b INT", "「ADD」", DialectGeneric},
		{"列定义后接 MODIFY", "ALTER TABLE cfg ADD COLUMN a INT MODIFY b BIGINT", "「MODIFY」", DialectMySQL},
		{"列定义后接索引", "ALTER TABLE cfg ADD COLUMN a INT ADD INDEX i (a)", "「ADD」", DialectMySQL},
		{"列级外键", "ALTER TABLE cfg ADD COLUMN a INT REFERENCES u (id)", "「REFERENCES」", DialectGeneric},
		{"括号写法里注释拆开的 DROP", "ALTER TABLE cfg ADD COLUMN (a INT, b INT, DR/*x*/OP c)", "词中间夹注释", DialectMySQL},
		{"括号写法里反引号 index 约束", "ALTER TABLE cfg ADD COLUMN (a INT, `index` INT, PRIMARY KEY (a))", "只能写列定义", DialectMySQL},
		{"PG 约束名折大小写重复", `ALTER TABLE cfg ADD CONSTRAINT Uq UNIQUE (a), ADD CONSTRAINT uq UNIQUE (b)`, "重复新增", DialectGeneric},
		{"建表右括号后接逗号改动", "CREATE TABLE cfg (a INT) ENGINE=InnoDB, DROP TABLE u", "「DROP」", DialectMySQL},
		{"建表右括号后接分号改动", "CREATE TABLE cfg (a INT); DROP TABLE u", "一条子单只能有一条语句", DialectGeneric},
		{"建表括号不闭合", "CREATE TABLE cfg (a INT", "没有闭合", DialectGeneric},
		// 第三轮复核补充
		{"MySQL 索引名不区分大小写重复", "ALTER TABLE cfg ADD INDEX I (a), ADD INDEX i (b)", "重复新增 i", DialectMySQL},
		{"MySQL 带引号索引名不区分大小写重复", "ALTER TABLE cfg ADD INDEX `Uq` (a), ADD CONSTRAINT uq UNIQUE (b)", "重复新增", DialectMySQL},
		{"PG 表空间名是数字后接 DROP", "CREATE INDEX i ON cfg (a) TABLESPACE 8 DROP INDEX", "TABLESPACE」后面缺名字", DialectGeneric},
		{"PARSER 后缺名字", "ALTER TABLE cfg ADD FULLTEXT INDEX ft (v) WITH PARSER (b)", "PARSER」后面缺名字", DialectMySQL},
		{"PARSER 后到结尾", "ALTER TABLE cfg ADD FULLTEXT INDEX ft (v) WITH PARSER", "PARSER」后面缺名字", DialectMySQL},
		{"PG 索引 WHERE 后接 EXCLUDE", "CREATE INDEX i ON cfg (a) WHERE a > 0 EXCLUDE USING gist", "「EXCLUDE」", DialectGeneric},
		{"MySQL 列名不区分大小写重复", "ALTER TABLE cfg ADD COLUMN A INT, ADD COLUMN a INT", "重复新增 a", DialectMySQL},
		// 第四轮复核补充：遮罩按 MySQL 规则处理 PG 的反斜杠、双引号串不认反斜杠、任意位置认美元引用，
		// 都会让字面量后面的尾巴在遮罩里消失；现在按方言遮 + 未闭合一律拒（前两条 PG 的串在库看来
		// 已闭合，后面的 DROP / 分号是代码，所以由后面的规则拒，而不是「没闭合」）
		{"PG 反斜杠引号后藏逗号", `ALTER TABLE cfg ADD COLUMN a INT DEFAULT 'x\', DROP COLUMN b`, "不支持「DROP」", DialectGeneric},
		{"PG 反斜杠引号后藏分号", `ALTER TABLE cfg ADD COLUMN a INT DEFAULT 'x\'; DROP TABLE u`, "一条子单只能有一条语句", DialectGeneric},
		{"MySQL 反斜杠双引号后藏逗号", `ALTER TABLE cfg ADD COLUMN a INT COMMENT "\", DROP COLUMN b`, "没闭合", DialectMySQL},
		{"MySQL 索引注释反斜杠双引号后藏 DROP TABLE", `ALTER TABLE cfg ADD INDEX i (a) COMMENT "\" , DROP TABLE u`, "没闭合", DialectMySQL},
		{"MySQL 词中美元符号不是美元引用", "ALTER TABLE cfg ADD COLUMN a INT AS (c$y$z), DROP COLUMN b", "不支持「DROP」", DialectMySQL},
		{"PG 生成列里含 $ 的列名后藏逗号", "ALTER TABLE cfg ADD COLUMN a INT GENERATED ALWAYS AS (c$y$z) STORED, DROP COLUMN b", "不支持「DROP」", DialectGeneric},
		{"括号写法里 RENAME COLUMN", "ALTER TABLE cfg ADD COLUMN (a INT, RENAME COLUMN b TO c)", "括号里只能写列定义", DialectMySQL},
		{"括号写法里 CHANGE", "ALTER TABLE cfg ADD COLUMN (a INT, CHANGE b c INT)", "括号里只能写列定义", DialectMySQL},
		{"建表后接 AS SELECT", "CREATE TABLE cfg (a INT) AS SELECT * FROM u", "「AS」", DialectGeneric},
		{"建表后接 LIKE", "CREATE TABLE cfg LIKE u", "LIKE / AS SELECT", DialectGeneric},
		{"KEY_BLOCK_SIZE 后接括号", "ALTER TABLE cfg ADD INDEX i (a) KEY_BLOCK_SIZE 8 (DROP COLUMN b)", "多余的括号", DialectMySQL},
		{"约束式唯一索引与显式索引重名", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE KEY idx2 (a), ADD INDEX idx2 (b)", "重复新增 idx2", DialectMySQL},
		{"WHERE 后接 CHECK", "ALTER TABLE cfg ADD CONSTRAINT uq UNIQUE (a) WHERE 1=1 CHECK (a > 0)", "「CHECK」", DialectGeneric},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := parseChangeSQL(c.sql, c.dialect)
			if err != nil {
				// 有的拒绝走 error（如字面量没闭合），有的走 plan.Why；两条路都是「不能提交」
				if !strings.Contains(err.Error(), c.want) {
					t.Fatalf("parse: %v", err)
				}
				return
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
			snap := (&Service{}).SnapshotSQL(nil, nil, "shop", c.sql, c.dialect)
			if snap.Warning == "" {
				t.Fatal("SnapshotSQL must carry a warning")
			}
			typ := model.TypePostgreSQL
			if c.dialect == DialectMySQL {
				typ = model.TypeMySQL
			}
			_, gen := (&Service{}).SnapshotChange(context.Background(), Target{Type: typ}, ddlBackend(), c.sql)
			if gen != "" {
				t.Fatalf("SnapshotChange must not generate rollback, got %q", gen)
			}
			// Prepare 只给告警、不报错：解析不了不等于不能执行
			_, warn, perr := Prepare(typ, c.sql)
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
