package changesvc

import (
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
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
			if !p.Joined {
				t.Fatal("joined statements must be flagged Joined")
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

// 目标表的修饰词（PG 的 ONLY、MySQL 的 LOW_PRIORITY / IGNORE）不是库名：
// 读结构时不能去找 only / low_priority 库，FROM 原文也要从真正的表名开始。
func TestParseChangeSQL_TargetModifiers(t *testing.T) {
	runMultiTableCases(t, DialectMySQL, []multiTableCase{
		{
			name:   "UPDATE LOW_PRIORITY ... JOIN",
			sql:    "UPDATE LOW_PRIORITY t1 JOIN t2 ON t2.id = t1.id SET t1.a = 1 WHERE t1.id = 1",
			tables: []string{"t1", "t2"},
			mods:   []int{0},
			from:   "t1 JOIN t2 ON t2.id = t1.id",
			where:  "WHERE t1.id = 1",
		},
	})
	runMultiTableCases(t, DialectGeneric, []multiTableCase{
		{
			name:   "UPDATE ONLY t SET ... FROM",
			sql:    "UPDATE ONLY orders SET status = 1 FROM customers c WHERE c.id = orders.cid",
			tables: []string{"orders", "customers"},
			mods:   []int{0},
			from:   "orders, customers c",
			where:  "WHERE c.id = orders.cid",
		},
		{
			name:   "DELETE FROM ONLY t USING：ONLY 不进快照 FROM",
			sql:    "DELETE FROM ONLY logs USING users u WHERE logs.uid = u.id",
			tables: []string{"logs", "users"},
			mods:   []int{0},
			from:   "logs, users u",
			where:  "WHERE logs.uid = u.id",
		},
		{
			// 目标 t 不是 USING 清单里的别名（清单里是 t2）：不能按别名兜底匹配成 MySQL 形态，
			// 否则会把「只删 t」误判成「删清单里的表」。
			name:   "DELETE FROM t USING t AS t2：目标是独立的 t",
			sql:    "DELETE FROM t USING t AS t2 WHERE t2.pid = t.id",
			tables: []string{"t", "t"},
			mods:   []int{0},
			from:   "t, t AS t2",
			where:  "WHERE t2.pid = t.id",
		},
	})

	// 单表 + 修饰词：库名必须被清空，否则读结构会去找 only 库
	p, err := parseChangeSQL("UPDATE ONLY cfg SET v = 1 WHERE id = 1", DialectGeneric)
	if err != nil || p.Joined || p.Table.Database != "" || p.Table.Table != "cfg" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("UPDATE LOW_PRIORITY `cfg` SET v = 1 WHERE id = 1", DialectMySQL)
	if err != nil || p.Joined || p.Table.Database != "" || p.Table.Table != "cfg" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
	// 真的叫 only 的库不受影响（带点号的限定名）
	p, err = parseChangeSQL("UPDATE only.cfg SET v = 1 WHERE id = 1", DialectGeneric)
	if err != nil || p.Table.Database != "only" || p.Table.Table != "cfg" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
}

// hasKeyword：按整词匹配、跳过字符串 / 注释 / 标识符，括号内也要看。
func TestHasKeyword(t *testing.T) {
	yes := []struct {
		sql   string
		mySQL bool
	}{
		{"WHERE id IN (SELECT id FROM o)", false},
		{"WHERE id IN (SELECT(id) FROM o)", false},
		{"WHERE id = 1 AND id IN (select id from o)", false},
		{"WHERE EXISTS (SELECT 1 FROM o)", false},
		{"SET a = (SELECT max(x) FROM y)", false},
		{"WHERE id IN (/* SELECT */ SELECT id FROM o)", false},
		{"WHERE n = 1 # x\n AND id IN (SELECT id FROM o)", true},
	}
	for _, c := range yes {
		if !hasKeyword(c.sql, "SELECT", c.mySQL) {
			t.Errorf("%q: want keyword found", c.sql)
		}
	}
	no := []struct {
		sql   string
		mySQL bool
	}{
		{"WHERE selected_at > 1", false},
		{"WHERE v = 'SELECT me'", false},
		{"WHERE v = \"SELECT\" AND n = 1", false}, // PG 双引号是标识符
		{"WHERE v = 'it''s SELECT' AND n = 1", false},
		{"WHERE v = $$SELECT$$ AND n = 1", false}, // PG 美元引用
		{"WHERE v = $tag$SELECT$tag$ AND n = 1", false},
		{"WHERE n = 1 -- SELECT nothing\n", false},
		{"WHERE n = 1 /* SELECT nothing */", false},
		{"WHERE n = 1 # SELECT nothing", true}, // MySQL 的 # 是注释
		{"WHERE n = 1", false},
		{"", false},
	}
	for _, c := range no {
		if hasKeyword(c.sql, "SELECT", c.mySQL) {
			t.Errorf("%q: keyword must not be found", c.sql)
		}
	}
}

// maskComments 只遮注释：字符串字面量、标识符、美元引用里的内容原样保留，
// 这样从遮罩后定位出的片段边界回到原文时不会错位，也不会把字符串里的关键字当代码。
// cm 把 sql 里第一次出现的 comment 换成等长的 commentByte（期望值的写法）。
func cm(sql, comment string) string {
	i := strings.Index(sql, comment)
	if i < 0 {
		panic("comment not in sql: " + comment)
	}
	return sql[:i] + strings.Repeat(string(commentByte), len(comment)) + sql[i+len(comment):]
}

func TestMaskComments(t *testing.T) {
	cases := []struct {
		sql   string
		mySQL bool
		want  string
	}{
		{"WHERE v = 'a -- b' AND n = 1 -- tail\n", false, cm("WHERE v = 'a -- b' AND n = 1 -- tail\n", "-- tail")},
		{"WHERE v = \"x -- y\" AND n = 1", false, "WHERE v = \"x -- y\" AND n = 1"},
		{"WHERE v = $$-- # /*$$ AND n = 1", false, "WHERE v = $$-- # /*$$ AND n = 1"},
		{"WHERE v = $t$-- # /*$t$ AND n = 1", false, "WHERE v = $t$-- # /*$t$ AND n = 1"},
		{"WHERE n = 1 /* c */ AND v = 2", false, cm("WHERE n = 1 /* c */ AND v = 2", "/* c */")},
		{"WHERE n = 1 # hash\n", true, cm("WHERE n = 1 # hash\n", "# hash")},
		// PG 下 # 不是注释；MySQL 下 `--` 后面必须跟空白才是注释
		{"WHERE n = 1 # hash", false, "WHERE n = 1 # hash"},
		{"WHERE n = 1--1", true, "WHERE n = 1--1"},
		{"WHERE n = 1 -- 1", true, cm("WHERE n = 1 -- 1", "-- 1")},
		{"WHERE n = 1 --1", false, cm("WHERE n = 1 --1", "--1")},
		// PG 的 #> / #>> 操作符不是注释
		{"WHERE data #> '{a}' = '1' AND n = 1", true, "WHERE data #> '{a}' = '1' AND n = 1"},
		// 字符串里的 # 与 -- 不是注释
		{"WHERE v = '#--' AND n = 1", true, "WHERE v = '#--' AND n = 1"},
		{"WHERE v = 'it''s # x' AND n = 1", true, "WHERE v = 'it''s # x' AND n = 1"},
		// 反引号标识符里的 # 不是注释
		{"WHERE `a#b` = 1", true, "WHERE `a#b` = 1"},
		// 未闭合的注释 / 字符串延伸到结尾
		{"WHERE n = 1 /* open", false, cm("WHERE n = 1 /* open", "/* open")},
		{"WHERE v = 'open AND n = 1", false, "WHERE v = 'open AND n = 1"},
	}
	for _, c := range cases {
		if got := maskComments(c.sql, c.mySQL); got != c.want {
			t.Errorf("maskComments(%q, mysql=%v):\n got %q\nwant %q", c.sql, c.mySQL, got, c.want)
		}
		if len(maskComments(c.sql, c.mySQL)) != len(c.sql) {
			t.Errorf("maskComments(%q): length changed", c.sql)
		}
	}
}

// sqlparser 解析不了的修饰词形态：切掉修饰词后重解析；引号包住、真叫修饰词的表不能被误剥。
// ONLY 的三种身份：修饰词（ONLY t）、库名（only.t）、真表名（UPDATE only SET ...，后者 PG 其实不允许裸写）。
// 以及 sqlparser 能解析的 `DELETE FROM t USING ONLY u`：ONLY 被当成表名、u 当成别名。
func TestParseChangeSQL_OnlyIsNotAlwaysModifier(t *testing.T) {
	p, err := parseChangeSQL("UPDATE only.t SET a = 1 FROM u WHERE u.id = t.a", DialectGeneric)
	if err != nil || p.Tables[0].Database != "only" || p.Tables[0].Table != "t" || p.From != "only.t, u" {
		t.Fatalf("schema named only: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("UPDATE x SET a = 1 FROM only.u WHERE u.id = x.a", DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.Tables[1].Database != "only" || p.Tables[1].Table != "u" || p.From != "x, only.u" {
		t.Fatalf("schema named only in FROM: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE FROM only.t USING u WHERE u.id = t.id", DialectGeneric)
	if err != nil || p.Action != actDelete || p.Tables[0].Database != "only" || p.Tables[0].Table != "t" {
		t.Fatalf("schema named only in DELETE: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE FROM t USING ONLY u WHERE t.id = u.id", DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "t" || p.Tables[1].Table != "u" || p.Tables[1].Alias != "u" ||
		p.From != "t, u" || len(p.Modified) != 1 {
		t.Fatalf("USING ONLY u (PG): plan = %+v err = %v", p, err)
	}
	// MySQL 没有 ONLY 修饰词：only 是真表名、u 是别名
	p, err = parseChangeSQL("DELETE FROM t USING ONLY u WHERE t.id = u.id", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || p.Tables[1].Table != "only" || p.Tables[1].Alias != "u" || p.From != "t, ONLY u" {
		t.Fatalf("USING only u (MySQL): plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("UPDATE only u SET a = 1 WHERE u.id = 1", DialectMySQL)
	if err != nil || p.Table.Table != "only" || p.Table.Alias != "u" {
		t.Fatalf("UPDATE only u (MySQL): plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE LOW_PRIORITY FROM only u WHERE u.id = 1", DialectMySQL)
	if err != nil || p.Table.Table != "only" || p.Table.Alias != "u" {
		t.Fatalf("DELETE LOW_PRIORITY FROM only u (MySQL): plan = %+v err = %v", p, err)
	}
	// PG 多目标：DELETE FROM ONLY t1, t2 USING t1 JOIN t2 —— 目标是 USING 清单里表的引用，两张都删
	p, err = parseChangeSQL("DELETE FROM ONLY t1, t2 USING t1 JOIN t2 ON t2.id = t1.id", DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "t1" || p.Tables[1].Table != "t2" || len(p.Modified) != 2 ||
		p.From != "t1 JOIN t2 ON t2.id = t1.id" {
		t.Fatalf("multi-target ONLY: plan = %+v err = %v", p, err)
	}
	// 一个在清单里、一个不在：说不清删哪张，拒绝
	if _, err = parseChangeSQL("DELETE FROM t1, x USING t1 JOIN t2 ON t2.id = t1.id", DialectGeneric); err == nil ||
		!strings.Contains(err.Error(), "不在 USING 的表里") {
		t.Fatalf("mixed targets must be rejected: %v", err)
	}
	// USING 清单里的库名叫 only、或修饰词前有注释：From 按原文定位，不能把 only. 或注释开头切坏
	for _, tc := range []struct{ sql, from string }{
		{"DELETE FROM only.t1, t2 USING only.t1 JOIN t2 ON t2.id = t1.id", "only.t1 JOIN t2 ON t2.id = t1.id"},
		{"DELETE FROM t USING only.u WHERE t.id = u.id", "t, only.u"},
		{"DELETE FROM t USING /* x */ ONLY u WHERE t.id = u.id", "t, u"},
		{"DELETE FROM t USING -- x\nONLY u JOIN v ON v.id = u.id WHERE t.id = u.id", "t, u JOIN v ON v.id = u.id"},
	} {
		p, err = parseChangeSQL(tc.sql, DialectGeneric)
		if err != nil || p.From != tc.from {
			t.Errorf("%s: from = %q (want %q) err = %v", tc.sql, p.From, tc.from, err)
		}
	}
	// USING 里的表带 ONLY 又用 AS 起别名：PG 里目标 t 独立于读表 t2，两张表各拍一份
	p, err = parseChangeSQL("DELETE FROM ONLY t USING ONLY t AS t2 WHERE t2.pid = t.id", DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "t" || p.Tables[1].Alias != "t2" ||
		len(p.Modified) != 1 || p.From != "t, ONLY t AS t2" {
		t.Fatalf("ONLY + AS: plan = %+v err = %v", p, err)
	}
	// MySQL 多目标删除带修饰词：`DELETE LOW_PRIORITY t1, t2 FROM t1 JOIN t2`
	p, err = parseChangeSQL("DELETE LOW_PRIORITY t1, t2 FROM t1 JOIN t2 ON t2.id = t1.id WHERE t1.id > 1", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || len(p.Modified) != 2 || p.From != "t1 JOIN t2 ON t2.id = t1.id" || p.Where != "WHERE t1.id > 1" {
		t.Fatalf("multi-target LOW_PRIORITY: plan = %+v err = %v", p, err)
	}
	// 修饰词后面是引号包住的表名：跳空白不能把引号内容（遮罩里也是空白）整个跳过去
	p, err = parseChangeSQL("UPDATE LOW_PRIORITY `Orders` JOIN u ON u.id = Orders.id SET Orders.s = 1", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "Orders" || p.From != "`Orders` JOIN u ON u.id = Orders.id" {
		t.Fatalf("quoted table after modifier: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL(`DELETE FROM t USING ONLY "u" WHERE t.id = u.id`, DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.From != "t, \"u\"" {
		t.Fatalf("quoted table after ONLY: plan = %+v err = %v", p, err)
	}
	// AS 在后面的表上：sqlparser 解析正确，不能因为清单里出现 AS 就拒
	p, err = parseChangeSQL("DELETE FROM t USING ONLY u JOIN v AS y ON y.id = u.id WHERE t.id = u.id", DialectGeneric)
	if err != nil || len(p.Tables) != 3 || p.Tables[2].Alias != "y" || p.From != "t, u JOIN v AS y ON y.id = u.id" {
		t.Fatalf("AS on later table: plan = %+v err = %v", p, err)
	}
	// MySQL 方言：目标按表名匹配到清单里起了别名的表
	p, err = parseChangeSQL("DELETE FROM t1 USING t1 x JOIN t2 ON t2.id = t1.id WHERE t1.id > 1", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || len(p.Modified) != 1 || p.Tables[0].Alias != "x" || p.From != "t1 x JOIN t2 ON t2.id = t1.id" {
		t.Fatalf("MySQL alias by table name: plan = %+v err = %v", p, err)
	}
	// PG 的 `a := 1`：列名取到冒号前，否则无主键表回滚会漏排除 a
	p, err = parseChangeSQL("UPDATE t SET a := 1, b = 2 FROM u WHERE u.id = t.id", DialectGeneric)
	if err != nil || strings.Join(p.Columns, ",") != "a,b" {
		t.Fatalf("pg := assignment: columns = %v err = %v", p.Columns, err)
	}
	// 真叫 quick 的表跟在修饰词后面：它后面是子句关键字，不是第二个修饰词
	p, err = parseChangeSQL("DELETE FROM t USING ONLY quick WHERE t.id = quick.id", DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.Tables[1].Table != "quick" || p.From != "t, quick" {
		t.Fatalf("table named quick in USING: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("UPDATE ONLY quick SET a = 1 FROM u WHERE u.id = quick.id", DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "quick" {
		t.Fatalf("table named quick as target: plan = %+v err = %v", p, err)
	}
	// MySQL 的 UPDATE 没有 QUICK 修饰词：表叫 quick 起别名 u 时不能剥成表 u
	p, err = parseChangeSQL("UPDATE LOW_PRIORITY quick u JOIN v ON v.id = u.id SET u.a = 1", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "quick" || p.Tables[0].Alias != "u" || p.From != "quick u JOIN v ON v.id = u.id" {
		t.Fatalf("table named quick with alias after LOW_PRIORITY: plan = %+v err = %v", p, err)
	}
	// MySQL DELETE：目标名能在 FROM 清单里对上的是真目标（quick / only 不是修饰词），不剥、不双重剥
	p, err = parseChangeSQL("DELETE quick, v FROM quick u JOIN v ON v.id = u.id", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "quick" || p.Tables[0].Alias != "u" || len(p.Modified) != 2 || p.Modified[0] != 0 || p.Modified[1] != 1 {
		t.Fatalf("delete table named quick (multi): plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE only, v FROM only u JOIN v ON v.id = u.id", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "only" || len(p.Modified) != 2 {
		t.Fatalf("delete table named only (multi): plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE QUICK FROM quick u WHERE u.id = 1", DialectMySQL)
	if err != nil || !p.Joined || len(p.Tables) != 1 || p.Tables[0].Table != "quick" || p.Tables[0].Alias != "u" || p.From != "quick u" {
		t.Fatalf("delete table named quick with alias: plan = %+v err = %v", p, err)
	}
	// PG 只有 ONLY 一个修饰词：表叫 quick / low_priority 且起裸别名时，quick 不能被剥成别名 u
	// （HEAD 这里是拒绝；现在按方言收紧后正确解析）
	p, err = parseChangeSQL("UPDATE ONLY quick u SET a = 1 FROM v WHERE v.id = u.id", DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "quick" || p.Tables[0].Alias != "u" || p.From != "quick u, v" {
		t.Fatalf("pg bare alias on table named quick: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("UPDATE low_priority u SET a = 1 FROM v WHERE v.id = u.id", DialectGeneric)
	if err != nil || p.Tables[0].Table != "low_priority" || p.Tables[0].Alias != "u" {
		t.Fatalf("pg bare alias on table named low_priority: plan = %+v err = %v", p, err)
	}
	// MySQL 的 USING 清单没有修饰词：quick 是真表名、u 是别名（不能剥成表 u）
	p, err = parseChangeSQL("DELETE FROM t USING quick u WHERE t.id = u.id", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "t" || p.Tables[1].Table != "quick" || p.Tables[1].Alias != "u" {
		t.Fatalf("MySQL USING quick u: plan = %+v err = %v", p, err)
	}
	// MySQL UPDATE 叠两个修饰词后表名恰叫 low_priority：切掉 IGNORE 后第二趟不能再剥 low_priority
	p, err = parseChangeSQL("UPDATE IGNORE low_priority u SET a = 1 WHERE u.id = 1", DialectMySQL)
	if err != nil || p.Table.Table != "low_priority" || p.Table.Alias != "u" {
		t.Fatalf("MySQL UPDATE IGNORE low_priority u: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("UPDATE LOW_PRIORITY IGNORE low_priority u JOIN v ON v.id = u.id SET u.a = 1", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "low_priority" || p.Tables[0].Alias != "u" ||
		p.From != "low_priority u JOIN v ON v.id = u.id" {
		t.Fatalf("MySQL UPDATE LOW_PRIORITY IGNORE low_priority u: plan = %+v err = %v", p, err)
	}
	// PG 的 ONLY 只切一次：切掉后剩下的 only 是表名
	p, err = parseChangeSQL("UPDATE ONLY only u SET a = 1 FROM v WHERE v.id = u.id", DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "only" || p.Tables[0].Alias != "u" || p.From != "only u, v" {
		t.Fatalf("PG UPDATE ONLY only u: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE FROM ONLY only u USING v WHERE v.id = u.id", DialectGeneric)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "only" || p.Tables[0].Alias != "u" || p.From != "only u, v" {
		t.Fatalf("PG DELETE FROM ONLY only u: plan = %+v err = %v", p, err)
	}
}

func TestParseChangeSQL_ModifierFallbackAndQuotedNames(t *testing.T) {
	p, err := parseChangeSQL("UPDATE LOW_PRIORITY shop.cfg SET v = 1 WHERE id = 1", DialectMySQL)
	if err != nil || p.Table.Database != "shop" || p.Table.Table != "cfg" || p.Where != "WHERE id = 1" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("UPDATE ONLY public.cfg SET v = 1 WHERE id = 1", DialectGeneric)
	if err != nil || p.Table.Database != "public" || p.Table.Table != "cfg" || p.Where != "WHERE id = 1" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE FROM ONLY cfg WHERE id = 1", DialectGeneric)
	if err != nil || p.Action != actDelete || p.Table.Table != "cfg" || p.Where != "WHERE id = 1" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE LOW_PRIORITY FROM cfg WHERE id = 1", DialectMySQL)
	if err != nil || p.Action != actDelete || p.Table.Table != "cfg" || p.Where != "WHERE id = 1" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
	// MySQL 叠两个修饰词：每趟切掉最前面的一个，直到 sqlparser 能解析
	p, err = parseChangeSQL("UPDATE LOW_PRIORITY IGNORE t1 JOIN v ON v.id = t1.id SET t1.a = 1", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "t1" || p.From != "t1 JOIN v ON v.id = t1.id" {
		t.Fatalf("MySQL UPDATE LOW_PRIORITY IGNORE: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE LOW_PRIORITY QUICK IGNORE FROM cfg WHERE id = 1", DialectMySQL)
	if err != nil || p.Table.Table != "cfg" || p.Where != "WHERE id = 1" {
		t.Fatalf("MySQL DELETE LOW_PRIORITY QUICK IGNORE: plan = %+v err = %v", p, err)
	}
	p, err = parseChangeSQL("DELETE LOW_PRIORITY IGNORE FROM cfg WHERE id = 1", DialectMySQL)
	if err != nil || p.Table.Table != "cfg" {
		t.Fatalf("MySQL DELETE LOW_PRIORITY IGNORE: plan = %+v err = %v", p, err)
	}
	// 切过一趟后剩下的 low_priority 是真表名（sqlparser 把它当表解析，不再进切词兜底）
	p, err = parseChangeSQL("UPDATE IGNORE low_priority u JOIN v ON v.id = u.id SET u.a = 1", DialectMySQL)
	if err != nil || len(p.Tables) != 2 || p.Tables[0].Table != "low_priority" || p.Tables[0].Alias != "u" {
		t.Fatalf("MySQL second pass keeps low_priority: plan = %+v err = %v", p, err)
	}
	// ignore 是 MySQL 保留字、不可能是裸表名：切掉它之后 u 才是表（`UPDATE LOW_PRIORITY ignore u` 本身是非法语句）
	p, err = parseChangeSQL("UPDATE LOW_PRIORITY ignore u SET a = 1", DialectMySQL)
	if err != nil || p.Table.Table != "u" {
		t.Fatalf("reserved word ignore is always a modifier: plan = %+v err = %v", p, err)
	}
	// 真叫 low_priority / only 的表（带引号或没别名）不受影响
	for _, sql := range []string{"UPDATE `low_priority` lp SET a = 1 WHERE lp.id = 1", "UPDATE `only` SET a = 1 WHERE id = 1",
		"UPDATE low_priority SET a = 1 WHERE id = 1"} {
		p, err = parseChangeSQL(sql, DialectMySQL)
		if err != nil || p.Table.Table != strings.Trim(strings.Split(strings.TrimPrefix(sql, "UPDATE "), " ")[0], "`") {
			t.Errorf("%s: plan = %+v err = %v", sql, p, err)
		}
	}
	// 子串里有修饰词但不是目标表：不动
	p, err = parseChangeSQL("UPDATE cfg SET v = (SELECT max(x) FROM only) WHERE id = 1", DialectGeneric)
	if err != nil || p.Table.Table != "cfg" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
}

// PG 的 SET (a, b) = (...) 多列赋值被拒：pgSetColumns 取不出单列名，没主键时回滚会漏排除这些列。
func TestParseChangeSQL_PGRowAssignmentRejected(t *testing.T) {
	for _, sql := range []string{
		"UPDATE t SET (a, b) = (1, 2) FROM u WHERE u.id = t.id",
		"UPDATE t SET ( a ) = (1) FROM u WHERE u.id = t.id",
		// 混合写法：第一项是单列赋值，只看片段开头会漏掉
		"UPDATE t SET a = 1, (b, c) = (2, 3) FROM u WHERE u.id = t.id",
		"UPDATE t SET a = 1, t.(b, c) = (2, 3) FROM u WHERE u.id = t.id",
	} {
		_, err := parseChangeSQL(sql, DialectGeneric)
		if err == nil || !strings.Contains(err.Error(), "多列赋值") {
			t.Errorf("%s: want row-assignment rejection, got %v", sql, err)
		}
	}
	// 普通多列单赋值不受影响
	if _, err := parseChangeSQL("UPDATE t SET a = 1, b = 2 FROM u WHERE u.id = t.id", DialectGeneric); err != nil {
		t.Fatal(err)
	}
	// 右值里的括号不是多列赋值
	for _, sql := range []string{
		"UPDATE t SET a = (1 + 2) FROM u WHERE u.id = t.id",
		"UPDATE t SET u.a = ((1 + 2)) FROM u WHERE u.id = t.id",
	} {
		if _, err := parseChangeSQL(sql, DialectGeneric); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	// 引号包住的列名带点：是一个列名，不能按点切成 b
	p, err := parseChangeSQL(`UPDATE t SET "a.b" = 1 FROM u WHERE u.id = t.a`, DialectGeneric)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.Columns, ",") != "a.b" {
		t.Fatalf("columns = %v", p.Columns)
	}
}

// UPDATE 与修饰词之间夹着注释：原文下标与遮罩词长不能混用，否则 FROM 被截成单词的尾巴。
func TestParseChangeSQL_ModifierAfterComment(t *testing.T) {
	cases := []struct {
		sql       string
		d         Dialect
		wantFrom  string
		wantTable string
	}{
		{"UPDATE /* c */ LOW_PRIORITY t1 JOIN t2 ON t2.id = t1.id SET t1.a = 1", DialectMySQL, "t1 JOIN t2 ON t2.id = t1.id", "t1"},
		{"UPDATE -- c\nLOW_PRIORITY t1 JOIN t2 ON t2.id = t1.id SET t1.a = 1", DialectMySQL, "t1 JOIN t2 ON t2.id = t1.id", "t1"},
		{"UPDATE /* c */ ONLY t SET a = 1 FROM u WHERE u.id = t.a", DialectGeneric, "t, u", "t"},
		{"UPDATE /* c */ ONLY public.t SET a = 1 FROM u WHERE u.id = t.a", DialectGeneric, "public.t, u", "t"},
	}
	for _, c := range cases {
		p, err := parseChangeSQL(c.sql, c.d)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if p.From != c.wantFrom || p.Tables[0].Table != c.wantTable {
			t.Errorf("%s: from = %q table = %q, want from %q table %q", c.sql, p.From, p.Tables[0].Table, c.wantFrom, c.wantTable)
		}
	}
}

// DELETE FROM t 别名（MySQL / PostgreSQL 都合法，sqlparser 不认）：目标表是 t、不是别名，
// WHERE 里的别名限定符要能配进快照 SELECT（否则拍快照时 a 是没定义的表）。
func TestParseChangeSQL_DeleteFromAlias(t *testing.T) {
	cases := []struct {
		sql, d, table, alias, selectFrom, where string
	}{
		{"DELETE FROM test_db d WHERE d.id = 1957358630901223426", "", "test_db", "d", "test_db d", "WHERE d.id = 1957358630901223426"},
		{"DELETE FROM test_db AS d WHERE d.id = 1", "", "test_db", "d", "test_db AS d", "WHERE d.id = 1"},
		{"DELETE FROM shop.cfg d WHERE d.v = 1", "mysql", "cfg", "d", "shop.cfg d", "WHERE d.v = 1"},
		{"DELETE FROM ONLY cfg c WHERE c.id = 1", "", "cfg", "c", "cfg c", "WHERE c.id = 1"},
		{`DELETE FROM "Logs" "L" WHERE "L".uid = 1`, "", "Logs", "L", `"Logs" "L"`, `WHERE "L".uid = 1`},
		{"DELETE LOW_PRIORITY FROM cfg c WHERE c.id = 1", "mysql", "cfg", "c", "cfg c", "WHERE c.id = 1"},
	}
	for _, c := range cases {
		d := DialectGeneric
		switch c.d {
		case "mysql":
			d = DialectMySQL
		}
		p, err := parseChangeSQL(c.sql, d)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if p.Action != actDelete || p.Joined || p.Table.Table != c.table || p.Table.Alias != c.alias ||
			p.SelectFrom != c.selectFrom || p.Where != c.where {
			t.Errorf("%s: plan = %+v", c.sql, p)
		}
	}
	// 单表带别名 + ORDER BY / LIMIT（MySQL）：LIMIT 仍按原样取，不会被当成多表形态拒掉
	p, err := parseChangeSQL("DELETE FROM cfg c WHERE c.n < 0 ORDER BY c.id LIMIT 5", DialectMySQL)
	if err != nil || p.DeletedRows == nil || *p.DeletedRows != 5 || p.OrderBy != "ORDER BY c.id" ||
		p.SelectFrom != "cfg c" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
	// 多表形态：FROM 清单里有两张表，目标不确定，照旧拒绝
	if _, err := parseChangeSQL("DELETE FROM test_db d, other o", DialectMySQL); err == nil {
		t.Error("FROM 清单多表: want error")
	}
	// `DELETE d FROM test_db d JOIN other o ...`：sqlparser 能解析（目标 d 按别名归属到 test_db），
	// 走的是多表路径，不受这里影响——只确认它没被这条新路径误改成单表
	p, err = parseChangeSQL("DELETE d FROM test_db d JOIN other o ON o.id = d.id", DialectMySQL)
	if err != nil || !p.Joined || p.SelectFrom != "" || len(p.Modified) != 1 || p.Modified[0] != 0 {
		t.Fatalf("多表删除: plan = %+v err = %v", p, err)
	}
}

// UPDATE 单表目标起别名：快照 SELECT 要拼 FROM 原文 + 别名限定符。
func TestParseChangeSQL_UpdateTargetAlias(t *testing.T) {
	p, err := parseChangeSQL("UPDATE shop.cfg c SET c.v = 1 WHERE c.id = 2", DialectMySQL)
	if err != nil || p.Table.Table != "cfg" || p.Table.Alias != "c" || p.SelectFrom != "shop.cfg c" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
	// 没起别名时不带原文（沿用按表全名拍快照）
	p, err = parseChangeSQL("UPDATE shop.cfg SET v = 1 WHERE id = 2", DialectMySQL)
	if err != nil || p.SelectFrom != "" {
		t.Fatalf("plan = %+v err = %v", p, err)
	}
}

// 显式 AS 的别名、带引号的名字与库名限定：快照 SELECT 的列限定符必须是**别名原文**。
//
// 回归：`update test_db d set d.test_name='x' where d.id=1`（库名恰好叫 test_db）曾拼出
// `SELECT `test_db`.`id` … FROM test_db d`，目标库报 Error 1054 Unknown column 'test_db.id'。
// 根因是 sqlparser 丢掉别名原文，snapshotSelectAliased 退化成用表名加引号当限定符。
func TestParseChangeSQL_UpdateTargetAliasRaw(t *testing.T) {
	cases := []struct {
		sql       string
		rawAlias  string
		selectFrm string
	}{
		{"update test_db d set d.v = 'x' where d.id = 1", "d", "test_db d"},
		{"update test_db as d set d.v = 'x' where d.id = 1", "d", "test_db as d"},
		{"UPDATE shop.cfg AS C SET C.v = 1", "C", "shop.cfg AS C"},
		{"update `test_db` d set d.v = 'x' where d.id = 1", "d", "`test_db` d"},
		{"update test_db as `D` set D.v = 'x' where D.id = 1", "`D`", "test_db as `D`"},
		// 没写别名：别名原文为空、也不需要 FROM 原文
		{"update test_db set v = 'x' where id = 1", "", ""},
	}
	for _, c := range cases {
		p, err := parseChangeSQL(c.sql, DialectMySQL)
		if err != nil {
			t.Fatalf("%q: %v", c.sql, err)
		}
		if p.Table.RawAlias != c.rawAlias || p.SelectFrom != c.selectFrm {
			t.Errorf("%q: RawAlias=%q SelectFrom=%q, want %q / %q",
				c.sql, p.Table.RawAlias, p.SelectFrom, c.rawAlias, c.selectFrm)
		}
	}
	// 快照 SELECT 的列限定符必须是别名，不能是表名：`SELECT d.`id` … FROM test_db d`
	meta := &adapter.TableMeta{
		Schema: "test_db", Table: "d", Qualified: "`test_db`.`d`",
		Quote:   func(s string) string { return "`" + s + "`" },
		Columns: []adapter.ColumnMeta{{Name: "id", DataType: "bigint"}},
		Key:     []string{"id"},
	}
	p, err := parseChangeSQL("update test_db d set d.test_name = 'x' where d.id = 1957358630901223426", DialectMySQL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := singleTableSelect(p, meta, p.Where, "")
	want := "SELECT d.`id` FROM test_db d where d.id = 1957358630901223426"
	if got != want {
		t.Fatalf("snapshot select:\n got %s\nwant %s", got, want)
	}
}

func TestOrderByColumns(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ORDER BY id", "id"},
		{"ORDER BY id DESC", "id"},
		{"ORDER BY `id` ASC", "id"},
		{`ORDER BY "Id", created_at desc`, `Id|created_at`},
		{"ORDER BY 2, id", "2|id"},
		// 表限定符剥掉；引号包住的整体是列名，里面的点不是分隔符
		{"ORDER BY t.id DESC", "id"},
		{"ORDER BY `t`.`id`, `t`.`n`", "id|n"},
		{"ORDER BY t . id", "id"},
		{`ORDER BY "t"."Id"`, "Id"},
		{`ORDER BY db.t.id`, "id"},
		{`ORDER BY "a.b"`, "a.b"},
		// 表达式 / 非法排序项原样保留：与主键列不等即拒绝，错误里能看到原文
		{`ORDER BY id COLLATE "x"`, `id COLLATE "x"`},
		{"ORDER BY id NULLS LAST", "id NULLS LAST"},
		{"order  by\n\tid", "id"},
	}
	for _, c := range cases {
		if got := strings.Join(orderByColumns(c.in), "|"); got != c.want {
			t.Errorf("orderByColumns(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if !sameColumnSet([]string{"id"}, []string{"ID"}) || sameColumnSet([]string{"id"}, []string{"id", "n"}) ||
		sameColumnSet([]string{"id", "id"}, []string{"id", "n"}) || sameColumnSet(nil, nil) {
		t.Fatal("sameColumnSet semantics changed")
	}
}

// SET 片段必须用原文：sqlparser 回写会给表别名加反引号
// （`SET d.username = ...` → SET 反引号 d 反引号 .username，PG 执行报 column "d" does not exist），
// 也会把双引号标识符写成字符串。这里只断言 SET 片段与列名，不碰快照 SELECT。
func TestParseChangeSQL_SetClauseKeepsRaw(t *testing.T) {
	cases := []struct {
		name     string
		sql      string
		dialect  Dialect
		set      string
		columns  []string
		qualiffs []string
	}{
		{
			name: "PG 单表 UPDATE 带别名",
			sql:  "update app_user d set d.username = '但是科技' where d.id = 12673",
			set:  "d.username = '但是科技'", columns: []string{"username"}, qualiffs: []string{"d"},
		},
		{
			name: "MySQL 反引号列名与含逗号的表达式",
			sql:  "UPDATE `order` o SET o.`status` = concat('a', ',', 'b'), n = n + 1 WHERE o.id = 1",
			set:  "o.`status` = concat('a', ',', 'b'), n = n + 1", columns: []string{"status", "n"}, qualiffs: []string{"o", ""},
		},
		{
			name: "MySQL 字符串里的 WHERE 不被当成子句边界",
			sql:  "UPDATE t SET a = 'x WHERE y', b = 2 WHERE id = 1",
			set:  "a = 'x WHERE y', b = 2", columns: []string{"a", "b"}, qualiffs: []string{"", ""},
		},
	}
	for _, c := range cases {
		p, err := parseChangeSQL(c.sql, c.dialect)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if p.SetClause != c.set {
			t.Errorf("%s: SetClause = %q, want %q", c.name, p.SetClause, c.set)
		}
		if !sameColumnSet(p.Columns, c.columns) {
			t.Errorf("%s: Columns = %v, want %v", c.name, p.Columns, c.columns)
		}
		for i := range c.qualiffs {
			if p.SetColumns[i].Qualifier != c.qualiffs[i] {
				t.Errorf("%s: SetColumns[%d].Qualifier = %q, want %q", c.name, i, p.SetColumns[i].Qualifier, c.qualiffs[i])
			}
		}
	}
	// 多表 UPDATE 同一条路径
	p, err := parseChangeSQL("UPDATE t1 JOIN t2 ON t2.id = t1.id SET t1.a = 'x'", DialectMySQL)
	if err != nil {
		t.Fatalf("join update: %v", err)
	}
	if p.SetClause != "t1.a = 'x'" {
		t.Fatalf("join SetClause = %q", p.SetClause)
	}
}
