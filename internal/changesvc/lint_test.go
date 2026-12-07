package changesvc

import (
	"errors"
	"strings"
	"testing"
)

// 这些用例钉住的是「什么算错」与「什么不算错」两方向。
//
// 后者比前者重要：CheckSQLSyntax 是**故意粗**的检查，误报会把一条本来就能跑的
// 语句挡在门外。所以下面每一条「不报」的用例都对应一种真实写法——
// 早期版本就在这里栽过（把 `SELECT 'it's'` 当成没闭合、把 `ON CONFLICT` 当缺表名）。
//
// 变异哨兵说明：把 CheckSQLSyntax 里对应的分支删掉，标了「哨兵」的用例会红；
// 标「回归保护」的用例是防止将来把检查改得过宽，改坏时它们才红。

func TestCheckSQLSyntax_Reports(tt *testing.T) {
	cases := []struct {
		name   string
		sql    string
		d      Dialect
		want   string // 报错文案里必须包含的片段
		offset bool   // 是否要求给出偏移（前端拿它定位光标）
	}{
		// ---- 引号（哨兵）----
		{
			name:   "单引号没闭合",
			sql:    `UPDATE app_user SET name = 'abc WHERE id = 1`,
			d:      DialectGeneric,
			want:   "引号",
			offset: true,
		},
		{
			// MySQL 认 \' 转义，所以这里只剩 `id = 1` 末尾一个英文单引号，字符串是真的没闭合。
			// 提示必须点出「反斜杠转义」，否则用户会去数引号个数，数不出问题。
			name:   "MySQL 反斜杠转义后仍没闭合",
			sql:    `UPDATE t SET note = 'it\'s WHERE id = 1`,
			d:      DialectMySQL,
			want:   "引号",
			offset: true,
		},
		// ---- 括号（哨兵）----
		{
			name:   "少一个右括号",
			sql:    `UPDATE t SET a = coalesce(b, c WHERE id = 1`,
			d:      DialectGeneric,
			want:   "括号没有闭合",
			offset: true,
		},
		{
			name:   "多一个右括号",
			sql:    `SELECT count(*) FROM t) WHERE id = 1`,
			d:      DialectGeneric,
			want:   "多了一个 )",
			offset: true,
		},
		{
			name:   "括号类型不配对",
			sql:    `SELECT f(a] FROM t`,
			d:      DialectGeneric,
			want:   "括号不配对",
			offset: true,
		},
		{
			name:   "块注释没闭合",
			sql:    "UPDATE t SET a = 1 /* 没写完\nWHERE id = 1",
			d:      DialectGeneric,
			want:   "块注释",
			offset: true,
		},
		// ---- 逗号（哨兵）----
		{
			name:   "SELECT 列表以逗号结尾",
			sql:    `SELECT id, name, FROM app_user`,
			d:      DialectGeneric,
			want:   "逗号后面缺少内容",
			offset: true,
		},
		{
			name:   "函数参数以逗号结尾",
			sql:    `SELECT concat(a,) FROM t`,
			d:      DialectGeneric,
			want:   "括号里少了一项",
			offset: true,
		},
		{
			name:   "整个语句以逗号结尾",
			sql:    `INSERT INTO t (a, b) VALUES (1, 2),`,
			d:      DialectGeneric,
			want:   "逗号后面缺少内容",
			offset: true,
		},
		// ---- 缺子句内容（哨兵）----
		{
			name:   "FROM 后面没有表",
			sql:    `SELECT id FROM`,
			d:      DialectGeneric,
			want:   "FROM 后面缺少表名",
			offset: true,
		},
		{
			name:   "UPDATE 后面没有表",
			sql:    `UPDATE`,
			d:      DialectGeneric,
			want:   "UPDATE 后面缺少表名",
			offset: true,
		},
		{
			name:   "WHERE 后面没有条件",
			sql:    `DELETE FROM app_user WHERE`,
			d:      DialectGeneric,
			want:   "WHERE 后面缺少条件或表达式",
			offset: true,
		},
		{
			name:   "只有注释",
			sql:    "-- 改个状态\n/* 待补充 */",
			d:      DialectGeneric,
			want:   "只有注释",
			offset: false,
		},
	}

	for _, c := range cases {
		tt.Run(c.name, func(t *testing.T) {
			if c.want == "" {
				t.Fatalf("用例 %q 没写期望文案", c.name)
			}
			iss := CheckSQLSyntax(c.sql, c.d)
			if iss == nil {
				t.Fatalf("期望报错（%s），实际通过：%s", c.want, c.sql)
			}
			if !strings.Contains(iss.Message, c.want) {
				t.Fatalf("报错文案不含 %q：%s", c.want, iss.Message)
			}
			if c.offset && iss.Offset < 0 {
				t.Fatalf("没有给出偏移（前端无法定位）：offset=%d", iss.Offset)
			}
			if c.offset && iss.Offset >= len(c.sql) {
				t.Fatalf("偏移越界：offset=%d len=%d", iss.Offset, len(c.sql))
			}
		})
	}
}

// TestCheckSQLSyntax_Accepts 是**误报防线**：这些写法都能在目标库上跑通，
// 报出来就是挡住了正常操作。每条都对应一个真实出现过的形态。
func TestCheckSQLSyntax_Accepts(t *testing.T) {
	cases := []struct{ name, sql string; d Dialect }{
		// 双写转义
		{"PG 单引号双写", `UPDATE t SET note = 'it''s ok' WHERE id = 1`, DialectGeneric},
		// MySQL 的反斜杠是转义：'\'' 是闭合的字符串
		{"MySQL 反斜杠转义", `UPDATE t SET note = 'it\'s' WHERE id = 1`, DialectMySQL},
		// PG 的 E'' 认反斜杠
		{"PG E 字符串", `UPDATE t SET note = E'it\'s' WHERE id = 1`, DialectGeneric},
		// 引号里出现的东西一律不参与结构判定
		{"字符串里的逗号与括号", `UPDATE t SET note = 'a, (b' WHERE id = 1`, DialectGeneric},
		{"字符串里的注释符号", `UPDATE t SET note = '-- not a comment; /* nor this */' WHERE id = 1`, DialectGeneric},
		// MySQL 的 # 注释只在 MySQL 方言里是注释
		{"MySQL 行尾 # 注释", "UPDATE t SET a = 1 # 备注\nWHERE id = 1", DialectMySQL},
		{"PG 的 # 是操作符", `SELECT a # b FROM t`, DialectGeneric},
		// 括号里以逗号结尾不算：`f(a, b)` 正常
		{"函数多参数", `SELECT coalesce(a, b, 0) FROM t`, DialectGeneric},
		// 子查询、CTE
		{"CTE 与子查询", `WITH x AS (SELECT id FROM t WHERE a > 1) SELECT * FROM x`, DialectGeneric},
		// 常见数据类型与关键字后缀，早期版本把 ON 当「缺内容」误报过
		{"CREATE TABLE 带括号", `CREATE TABLE t (id bigint PRIMARY KEY, name varchar(20) NOT NULL)`, DialectGeneric},
		{"CREATE INDEX", `CREATE INDEX idx_a ON t (a)`, DialectGeneric},
		{"INSERT 多行", `INSERT INTO t (a, b) VALUES (1, 2), (3, 4)`, DialectGeneric},
		{"DELETE 带子查询 WHERE", `DELETE FROM t WHERE id IN (SELECT id FROM x WHERE y = 1)`, DialectGeneric},
		// 结尾分号不影响判定
		{"结尾有分号", `UPDATE t SET a = 1 WHERE id = 2;`, DialectGeneric},
		// 数组下标 / 方括号在图里很少见，但不能被当成括号不配对
		{"方括号自配对", `SELECT arr[1] FROM t`, DialectGeneric},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if iss := CheckSQLSyntax(c.sql, c.d); iss != nil {
				t.Fatalf("不该报错却报了 %q：%s", iss.Message, c.sql)
			}
		})
	}
}

// TestCheckSQLSyntax_Offsets 单独钉偏移：报错位置必须指向出问题的那个字符，
// 而不是行首或行尾——前端要按它把光标 / 波浪线放到正确的位置。
func TestCheckSQLSyntax_Offsets(t *testing.T) {
	sql := `SELECT id, name, FROM t`
	iss := CheckSQLSyntax(sql, DialectGeneric)
	if iss == nil {
		t.Fatal("期望报错")
	}
	if sql[iss.Offset] != ',' {
		t.Fatalf("偏移应指向多余的逗号，实际指向 %q（offset=%d）", sql[iss.Offset], iss.Offset)
	}

	sql2 := `SELECT "abc FROM t`
	iss2 := CheckSQLSyntax(sql2, DialectGeneric)
	if iss2 == nil {
		t.Fatal("期望报错")
	}
	if sql2[iss2.Offset] != '"' {
		t.Fatalf("偏移应指向未闭合的引号，实际指向 %q", sql2[iss2.Offset])
	}

	sql3 := `SELECT id FROM`
	iss3 := CheckSQLSyntax(sql3, DialectGeneric)
	if iss3 == nil {
		t.Fatal("期望报错")
	}
	if sql3[iss3.Offset:iss3.Offset+4] != "FROM" {
		t.Fatalf("偏移应指向 FROM，实际指向 %q", sql3[iss3.Offset:])
	}
}

// TestValidateChangeSQLStrict_ReadOnly 钉住「查询语句在工单语境下被单独识别」。
//
// 这是本次唯一的「提交前就能给出正确建议」的判据：把一条 SELECT 填进工单，
// 用户收到的必须是「这是查询语句」，而不是「无法生成回滚语句」。
func TestValidateChangeSQLStrict_ReadOnly(t *testing.T) {
	for _, sql := range []string{
		`SELECT id FROM t`,
		`select id from t`,
		`  SHOW TABLES`,
		`EXPLAIN SELECT 1`,
		`WITH x AS (SELECT 1) SELECT * FROM x`,
		`TABLE t`,
		`VALUES (1)`,
	} {
		err := ValidateChangeSQLStrict(sql, DialectGeneric)
		if !errors.Is(err, ErrNotAChangeStatement) {
			t.Fatalf("%q 应被识别为查询语句，实际 err=%v", sql, err)
		}
	}
	// 变更语句不能被误判
	for _, sql := range []string{
		`UPDATE t SET a = 1 WHERE id = 2`,
		`INSERT INTO t (a) VALUES (1)`,
		`DELETE FROM t WHERE id = 2`,
		`CREATE TABLE t (id int)`,
		`ALTER TABLE t ADD COLUMN c int`,
	} {
		if err := ValidateChangeSQLStrict(sql, DialectGeneric); err != nil {
			t.Fatalf("%q 不该被拒：%v", sql, err)
		}
	}
	// 原有的禁止关键字仍然生效（严格版没有放宽任何一条）
	if err := ValidateChangeSQLStrict(`TRUNCATE t`, DialectGeneric); !errors.Is(err, ErrForbiddenStatement) {
		t.Fatalf("TRUNCATE 仍应被拒，实际 err=%v", err)
	}
}
