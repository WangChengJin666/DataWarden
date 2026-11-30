package changesvc

import (
	"strings"
	"testing"
)

// 多表语句的解析：每张表（含只在 JOIN 里读的）与被改动的表都要认出来，
// FROM / WHERE 用**原文**（sqlparser 回写会丢引号、把 PG 的 `#` 当注释）。
type multiTableCase struct {
	name string
	sql  string
	// tables 是表名列表（按出现顺序），形如 库.表 或 表。
	tables []string
	mods   []int
	from   string
	where  string
}

func runMultiTableCases(t *testing.T, d Dialect, cases []multiTableCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := parseChangeSQL(c.sql, d)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if !p.Joined {
				t.Fatalf("must be joined: %+v", p)
			}
			var got []string
			for _, ref := range p.Tables {
				got = append(got, ref.String())
			}
			if strings.Join(got, "|") != strings.Join(c.tables, "|") {
				t.Fatalf("tables = %v, want %v", got, c.tables)
			}
			if len(p.Modified) != len(c.mods) {
				t.Fatalf("modified = %v, want %v", p.Modified, c.mods)
			}
			for i := range c.mods {
				if p.Modified[i] != c.mods[i] {
					t.Fatalf("modified = %v, want %v", p.Modified, c.mods)
				}
			}
			if p.From != c.from {
				t.Fatalf("from = %q, want %q", p.From, c.from)
			}
			if p.Where != c.where {
				t.Fatalf("where = %q, want %q", p.Where, c.where)
			}
			if !p.NeedsKey {
				t.Fatal("joined statements must require a key")
			}
		})
	}
}

func TestParseChangeSQL_MultiTableMySQL(t *testing.T) {
	runMultiTableCases(t, DialectMySQL, []multiTableCase{
		{
			name:   "UPDATE JOIN 两张表都改",
			sql:    "UPDATE `order` o JOIN customer c ON c.oid = o.id SET o.status = 'paid', c.cnt = c.cnt + 1 WHERE o.id > 10",
			tables: []string{"order", "customer"},
			mods:   []int{0, 1},
			from:   "`order` o JOIN customer c ON c.oid = o.id",
			where:  "WHERE o.id > 10",
		},
		{
			name:   "UPDATE 逗号列表，没写表名的 SET 列留给表结构归属",
			sql:    "UPDATE t1, t2 SET t1.a = 1, b = 2 WHERE t1.id = t2.id",
			tables: []string{"t1", "t2"},
			mods:   []int{0},
			from:   "t1, t2",
			where:  "WHERE t1.id = t2.id",
		},
		{
			name:   "多表删除 DELETE t1, t2 FROM ... JOIN",
			sql:    "DELETE t1, t2 FROM t1 JOIN t2 ON t2.id = t1.id WHERE t1.a = 1",
			tables: []string{"t1", "t2"},
			mods:   []int{0, 1},
			from:   "t1 JOIN t2 ON t2.id = t1.id",
			where:  "WHERE t1.a = 1",
		},
		{
			name:   "多表删除 DELETE FROM ... USING ... JOIN，只删其中一张",
			sql:    "DELETE FROM t2 USING t1 JOIN t2 ON t2.id = t1.id",
			tables: []string{"t1", "t2"},
			mods:   []int{1},
			from:   "t1 JOIN t2 ON t2.id = t1.id",
		},
		{
			name:   "DELETE t1 FROM t1 LEFT JOIN t2（带目标列表但只删一张）",
			sql:    "DELETE t1 FROM t1 LEFT JOIN t2 ON t2.id = t1.id WHERE t2.id IS NULL",
			tables: []string{"t1", "t2"},
			mods:   []int{0},
			from:   "t1 LEFT JOIN t2 ON t2.id = t1.id",
			where:  "WHERE t2.id IS NULL",
		},
		{
			name:   "带库名的表",
			sql:    "DELETE o FROM shop.orders o JOIN shop.users u ON u.id = o.uid WHERE u.banned = 1",
			tables: []string{"shop.orders", "shop.users"},
			mods:   []int{0},
			from:   "shop.orders o JOIN shop.users u ON u.id = o.uid",
			where:  "WHERE u.banned = 1",
		},
	})
}

func TestParseChangeSQL_MultiTablePostgres(t *testing.T) {
	runMultiTableCases(t, DialectGeneric, []multiTableCase{
		{
			name:   "UPDATE ... FROM",
			sql:    "UPDATE orders o SET status = 'paid' FROM customers c WHERE c.id = o.cid AND c.vip",
			tables: []string{"orders", "customers"},
			mods:   []int{0},
			from:   "orders o, customers c",
			where:  "WHERE c.id = o.cid AND c.vip",
		},
		{
			name:   "带引号的标识符保留原文",
			sql:    `UPDATE "Orders" AS o SET a = 1 FROM public."Cust" c WHERE c.id = o.cid`,
			tables: []string{"Orders", "public.Cust"},
			mods:   []int{0},
			from:   `"Orders" AS o, public."Cust" c`,
			where:  "WHERE c.id = o.cid",
		},
		{
			name:   "DELETE FROM t USING",
			sql:    "DELETE FROM logs USING users u WHERE logs.uid = u.id AND u.banned",
			tables: []string{"logs", "users"},
			mods:   []int{0},
			from:   "logs, users u",
			where:  "WHERE logs.uid = u.id AND u.banned",
		},
		{
			name:   "DELETE FROM t USING 带引号表名",
			sql:    `DELETE FROM "Logs" USING users u WHERE "Logs".uid = u.id`,
			tables: []string{"Logs", "users"},
			mods:   []int{0},
			from:   `"Logs", users u`,
			where:  `WHERE "Logs".uid = u.id`,
		},
	})
}

// PostgreSQL 路径的别名要保留原文形态（裸词与引号别名在 PG 里不是一回事）。
func TestParseChangeSQL_PostgresAliasRaw(t *testing.T) {
	p, err := parseChangeSQL(`UPDATE "Orders" AS o SET a = 1 FROM public."Cust" X WHERE X.id = o.cid`, DialectGeneric)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Tables[0].RawAlias != `o` || p.Tables[1].RawAlias != `X` {
		t.Fatalf("raw aliases = %q / %q", p.Tables[0].RawAlias, p.Tables[1].RawAlias)
	}
	if p.Tables[1].Database != "public" || p.Tables[1].Table != "Cust" {
		t.Fatalf("ref = %+v", p.Tables[1])
	}
}

// 推不出回滚的形态一律在解析阶段拒绝，而不是执行了撤不回来。
// must 为空表示这条应当**解析通过**（对照用）。
func TestParseChangeSQL_MultiTableRejected(t *testing.T) {
	cases := []struct {
		sql  string
		d    Dialect
		must string
	}{
		{"UPDATE t1 JOIN (SELECT id FROM x) s ON s.id = t1.id SET t1.a = 1", DialectMySQL, "子查询"},
		{"UPDATE t1 JOIN t2 USING (id) SET t1.a = 1", DialectMySQL, "USING"},
		{"UPDATE t1 JOIN t2 ON t2.id IN (SELECT id FROM y) SET t1.a = 1", DialectMySQL, "子查询"},
		{"UPDATE t1 JOIN t2 ON t2.id = t1.id SET t3.a = 1", DialectMySQL, "不是参与 JOIN 的表"},
		{"DELETE t1, t2 FROM t1 JOIN t2 ON t2.id = t1.id LIMIT 5", DialectMySQL, "解析语句失败"},
		{"DELETE FROM t1 JOIN t2 ON t2.id = t1.id", DialectMySQL, "解析语句失败"},
		{"UPDATE t SET a = 1 FROM u WHERE id IN (SELECT id FROM z) RETURNING id", DialectGeneric, "RETURNING"},
		{"UPDATE t SET a = (SELECT max(x) FROM y) FROM u WHERE t.id = u.id", DialectGeneric, "子查询"},
		{"UPDATE t SET a = 1 FROM u ORDER BY a", DialectGeneric, "ORDER"},
		{"DELETE FROM t USING u LIMIT 3", DialectGeneric, "LIMIT"},
		{"DELETE t1, t2 FROM t1 JOIN t2 ON t2.id = t1.id LIMIT 5", DialectMySQL, "解析语句失败"},
		{"DELETE FROM t1 JOIN t2 ON t2.id = t1.id", DialectMySQL, "解析语句失败"},
		{"DELETE FROM t USING (SELECT id FROM u) x WHERE x.id = t.id", DialectGeneric, "子查询"},
		// 对照：WHERE 里的子查询在解析阶段放行，取快照时才拒绝（见 hasOnlySimpleWhere）
		{"DELETE t1, t2 FROM t1 JOIN t2 ON t2.id = t1.id WHERE t1.id IN (SELECT id FROM z)", DialectMySQL, ""},
		// 对照：USING 清单里带 JOIN ... ON 的 sqlparser 能解析，原文可重放，放行
		{"DELETE FROM t USING u JOIN v ON v.id = u.id WHERE v.id = t.id", DialectGeneric, ""},
	}
	for _, c := range cases {
		p, err := parseChangeSQL(c.sql, c.d)
		if c.must == "" {
			if err != nil || !p.Joined {
				t.Errorf("%s: want parsed as joined, got err=%v", c.sql, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.must) {
			t.Errorf("%s: want error containing %q, got %v", c.sql, c.must, err)
		}
	}
}

// 单表语句不受影响：WHERE 片段取原文（含 `#` 运算符、引号标识符）。
func TestParseChangeSQL_SingleTableWhereRaw(t *testing.T) {
	p, err := parseChangeSQL("UPDATE orders SET data = '{}' WHERE data #> '{a}' = '1' AND \"order\" = 2", DialectGeneric)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Joined || p.Table.Table != "orders" {
		t.Fatalf("plan = %+v", p)
	}
	if p.Where != `WHERE data #> '{a}' = '1' AND "order" = 2` {
		t.Fatalf("where = %q", p.Where)
	}
}
