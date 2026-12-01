// 结构变更（DDL）里**能推导出回滚**的两种形态：
//
//	ALTER TABLE t ADD [COLUMN] a <类型>, ADD [COLUMN] b <类型>  → ALTER TABLE t DROP COLUMN a, DROP COLUMN b
//	CREATE TABLE t (...)                                       → DROP TABLE t
//
// 判据与 DML 一致：回滚语句必须能从语句本身确定地推出来。新增的列在执行前不存在，删掉它
// 就是还原；新建的表在执行前不存在，删掉它就是还原。其余 ALTER（删列 / 改类型 / 改约束 /
// 建索引）都要知道「执行前的结构长什么样」，数据库不提供这种快照，仍然在提交时拒绝。
//
// 不走 sqlparser：它不认 `ALTER TABLE ... ADD COLUMN c INT`（语法里 ADD 后面只允许跟对象类型
// 就结束），PostgreSQL 的建表语法（GENERATED ALWAYS AS IDENTITY 等）也过不了。这里按遮罩后的
// 原文自己切：字符串 / 注释已抹成等长空白（见 maskLiterals），括号与逗号只数代码部分的。
//
// IF EXISTS / IF NOT EXISTS 一律拒绝：表 / 列已存在时前向语句不报错也不生效，回滚却会把
// 执行前就存在的表 / 列删掉——「回滚只撤回这张工单做过的事」是工单模型的底线。
package changesvc

import (
	"errors"
	"fmt"
	"strings"
)

// parseDDLText 识别一条以 ALTER / CREATE 开头的语句。受支持的两种形态返回可回滚的 plan，
// 其余结构变更返回 DDL=true 的 plan（调用方按 Why 拒绝提交）。不是 ALTER / CREATE 时 ok=false。
func parseDDLText(sql string, c clauses, d Dialect) (*plan, bool) {
	switch strings.ToUpper(c.word(0)) {
	case "ALTER":
		return parseAlterAddColumn(sql, c, d), true
	case "CREATE":
		return parseCreateTable(sql, c, d), true
	}
	return nil, false
}

// ddlReject 返回「这类结构变更不能提交」的 plan。
func ddlReject(why string) *plan {
	return &plan{DDL: true, Why: why}
}

// parseAlterAddColumn 解析 ALTER TABLE，只接受「新增字段」这一种动作。
//
//	ALTER TABLE [ONLY] t ADD [COLUMN] a INT NOT NULL DEFAULT 0 COMMENT 'x', ADD [COLUMN] b DECIMAL(10,2)
//	ALTER TABLE t ADD COLUMN (a INT, b INT)            （MySQL 的括号写法）
func parseAlterAddColumn(sql string, c clauses, d Dialect) *plan {
	if !strings.EqualFold(c.word(c.after("ALTER")), "TABLE") {
		return ddlReject("ALTER 只支持 ALTER TABLE 新增字段（ADD COLUMN 列名 类型）：ALTER VIEW / INDEX / DATABASE 等" +
			"无法由平台生成回滚语句，不能提交为变更工单")
	}
	pos := c.after("TABLE")
	if strings.EqualFold(c.word(pos), "IF") {
		return ddlReject("不支持 ALTER TABLE IF EXISTS：表不存在时语句不生效，回滚语句却会报错，" +
			"平台无法保证「回滚对应一次真实的新增」；请去掉 IF EXISTS 后提交")
	}
	// PostgreSQL 的 ONLY（不含继承子表）是修饰词。紧跟 ADD 时 only 是表名：PG 里 ADD 是保留字、
	// 不能当表名，`ALTER TABLE only ADD COLUMN ...` 只能是给名为 only 的表加列（见 dropOnly 同类判断）。
	if strings.EqualFold(c.word(pos), "only") {
		if next := skipBlank(pos+len("only"), c); !strings.EqualFold(c.word(next), "ADD") {
			pos = next
		}
	}
	raw, ref, next, ok := readQualifiedName(sql, skipBlank(pos, c))
	if !ok {
		return ddlReject("无法识别 ALTER TABLE 的目标表，平台不能确定回滚范围")
	}
	p := &plan{Action: actAddColumn, Table: ref, RawName: raw, Dialect: d}
	for _, clause := range splitAlterActions(c, skipBlank(next, c)) {
		cols, err := parseAddColumnClause(clause, c.hash)
		if err != nil {
			return ddlReject(err.Error())
		}
		for _, col := range cols {
			p.AddedColumns = append(p.AddedColumns, col.raw)
			p.Columns = append(p.Columns, col.name)
		}
	}
	if len(p.AddedColumns) == 0 {
		return ddlReject("ALTER TABLE 后面没有任何新增字段：只支持 ADD COLUMN 列名 类型 的写法")
	}
	return p
}

// parseAddColumnClause 解析 ALTER 语句里逗号分隔的一个动作，只接受 ADD [COLUMN]。
func parseAddColumnClause(text string, hashComment bool) ([]ddlColumn, error) {
	w, next := leadingWord(text)
	if !strings.EqualFold(w, "ADD") {
		return nil, fmt.Errorf("ALTER TABLE 只支持新增字段（ADD COLUMN 列名 类型），不支持「%s」："+
			"删除 / 修改已有列、加约束或索引会改动执行前就存在的结构，平台无法生成回滚语句；"+
			"这类变更请让 DBA 在目标库上执行并留存变更脚本", strings.ToUpper(w))
	}
	rest := strings.TrimSpace(text[next:])
	w, next = leadingWord(rest)
	if strings.EqualFold(w, "COLUMN") {
		rest = strings.TrimSpace(rest[next:])
	}
	if w, _ = leadingWord(rest); strings.EqualFold(w, "IF") {
		return nil, errors.New("不支持 ADD COLUMN IF NOT EXISTS：列已存在时语句不生效，" +
			"而回滚语句 DROP COLUMN 会把执行前就存在的这一列删掉；请确认列不存在后去掉 IF NOT EXISTS 再提交")
	}
	// ADD INDEX / PRIMARY KEY / CONSTRAINT … 加的是索引与约束，列名恰好叫 index / key 的裸词形态一并拒绝
	// （真有这种列名请加引号，`ADD `index` INT` 不受影响）：不拦的话会被当成「列名叫 INDEX」放过去。
	if w, _ = leadingWord(rest); ddlObjectKeywords[strings.ToUpper(w)] {
		return nil, fmt.Errorf("ALTER TABLE 只支持新增字段（ADD COLUMN 列名 类型），不支持 ADD %s："+
			"加索引 / 约束 / 分区改动的是执行前就存在的结构，平台无法生成回滚语句；"+
			"这类变更请让 DBA 在目标库上执行并留存变更脚本", strings.ToUpper(w))
	}
	// MySQL 的 ADD COLUMN (a INT, b INT)：括号里每个逗号段是一条列定义。
	if strings.HasPrefix(rest, "(") {
		if !strings.HasSuffix(rest, ")") {
			return nil, errors.New("ADD COLUMN (…) 的括号没有闭合")
		}
		inner := newClauses(rest[1:len(rest)-1], hashComment)
		var cols []ddlColumn
		for _, part := range splitAlterActions(inner, 0) {
			col, err := parseColumnDef(part)
			if err != nil {
				return nil, err
			}
			cols = append(cols, col)
		}
		if len(cols) == 0 {
			return nil, errors.New("ADD COLUMN (…) 里没有列定义")
		}
		return cols, nil
	}
	col, err := parseColumnDef(rest)
	if err != nil {
		return nil, err
	}
	return []ddlColumn{col}, nil
}

// ddlColumn 是一条被新增的列：name 不带引号（展示 / 审计），raw 是原文（带引号，直接拼进 DROP COLUMN）。
type ddlColumn struct {
	name string
	raw  string
}

// ddlObjectKeywords 是 ALTER TABLE … ADD 后面可以跟的「非列对象」（MySQL 与 PostgreSQL 的并集，
// 与 sqlparser 的 alter_object_type 同口径）。它们加的是索引 / 约束 / 分区，不是列。
var ddlObjectKeywords = map[string]bool{
	"INDEX": true, "KEY": true, "PRIMARY": true, "UNIQUE": true, "CONSTRAINT": true,
	"FOREIGN": true, "FULLTEXT": true, "SPATIAL": true, "PARTITION": true, "CHECK": true,
}

// parseColumnDef 解析一条列定义 `列名 类型…`，只取列名；类型与约束交给数据库裁决。
func parseColumnDef(text string) (ddlColumn, error) {
	name, raw, next, ok := readIdentifier(text, 0)
	if !ok {
		return ddlColumn{}, errors.New("ADD COLUMN 后面缺列名，或列名写得不对（带引号的标识符要闭合）")
	}
	if strings.TrimSpace(text[next:]) == "" {
		return ddlColumn{}, fmt.Errorf("新增的列 %s 缺类型定义", name)
	}
	return ddlColumn{name: name, raw: raw}, nil
}

// parseCreateTable 解析 CREATE TABLE，只接受写出完整列定义的建表语句。
//
// 不接受 LIKE / AS SELECT：它们的结构与数据来自别的表，不是申请人写出来的列定义；
// IF NOT EXISTS 会让「表已存在」变成静默成功，回滚却会把原有的表删掉。
func parseCreateTable(sql string, c clauses, d Dialect) *plan {
	w := c.word(c.after("CREATE"))
	if !strings.EqualFold(w, "TABLE") {
		return ddlReject(fmt.Sprintf("CREATE 只支持建表语句（CREATE TABLE 表名 (列定义 ...)），不支持 CREATE %s："+
			"无法由平台生成回滚语句，不能提交为变更工单", strings.ToUpper(w)))
	}
	pos := c.after("TABLE")
	if strings.EqualFold(c.word(pos), "IF") {
		return ddlReject("不支持 CREATE TABLE IF NOT EXISTS：表已存在时语句不生效，" +
			"而回滚语句 DROP TABLE 会把执行前就存在的表删掉；请确认表不存在后去掉 IF NOT EXISTS 再提交")
	}
	raw, ref, next, ok := readQualifiedName(sql, skipBlank(pos, c))
	if !ok {
		return ddlReject("无法识别 CREATE TABLE 的表名")
	}
	if body := skipBlank(next, c); body >= len(sql) || sql[body] != '(' {
		return ddlReject("CREATE TABLE 只支持写出完整列定义的建表语句（CREATE TABLE 表名 (列定义 ...)），" +
			"不支持 LIKE / AS SELECT / PARTITION OF 等形态；如需复制别的表的结构请写出完整列定义")
	}
	return &plan{Action: actCreateTable, Table: ref, RawName: raw, Dialect: d}
}

// splitAlterActions 按顶层逗号（括号外、字符串与注释外）把 sql[from:] 切成几段，去掉空段与尾部注释。
func splitAlterActions(c clauses, from int) []string {
	var out []string
	start := from
	cut := func(end int) {
		if part := c.code(start, end); part != "" {
			out = append(out, part)
		}
		start = end + 1
	}
	depth := 0
	for i := from; i < len(c.masked); i++ {
		switch c.masked[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				cut(i)
			}
		}
	}
	cut(len(c.sql))
	return out
}

// readQualifiedName 从 i 起读一个表引用：`t`、`db.t`、`` `db`.`t` ``、`"db"."t"`。
//
// 返回原文 raw（带引号、带库前缀，直接拼进回滚语句——平台不重新加引号：PostgreSQL 把裸标识符
// 折成小写，`AS "X"` 与 `AS X` 不是一回事）与去引号的 tableRef（读表结构用）。
func readQualifiedName(sql string, i int) (raw string, ref tableRef, next int, ok bool) {
	first, firstRaw, after, ok := readIdentifier(sql, i)
	if !ok {
		return "", tableRef{}, i, false
	}
	if dot := skipSpaces(sql, after); dot < len(sql) && sql[dot] == '.' {
		table, tableRaw, end, ok := readIdentifier(sql, skipSpaces(sql, dot+1))
		if !ok {
			return "", tableRef{}, after, false
		}
		return firstRaw + "." + tableRaw, tableRef{Database: first, Table: table, Alias: table}, end, true
	}
	return firstRaw, tableRef{Table: first, Alias: first}, after, true
}

// readIdentifier 从 i 起读一个标识符：裸词（字母 / 下划线开头）、`反引号`、"双引号"（双写转义）。
// 返回去引号的名字、原文与它之后的下标。
func readIdentifier(sql string, i int) (name string, raw string, next int, ok bool) {
	i = skipSpaces(sql, i)
	if i >= len(sql) {
		return "", "", i, false
	}
	switch q := sql[i]; q {
	case '`', '"':
		var b strings.Builder
		j := i + 1
		for j < len(sql) {
			if sql[j] == q {
				if j+1 < len(sql) && sql[j+1] == q {
					b.WriteByte(q)
					j += 2
					continue
				}
				return b.String(), sql[i : j+1], j + 1, true
			}
			b.WriteByte(sql[j])
			j++
		}
		return "", "", j, false // 未闭合
	default:
		if !(q == '_' || (q >= 'a' && q <= 'z') || (q >= 'A' && q <= 'Z')) {
			return "", "", i, false
		}
		j := i
		for j < len(sql) && isIdentByte(sql[j]) {
			j++
		}
		return sql[i:j], sql[i:j], j, true
	}
}
