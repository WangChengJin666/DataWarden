// 结构变更（DDL）里**能推导出回滚**的形态：
//
//	ALTER TABLE t ADD [COLUMN] a <类型>, ADD INDEX i (a), ADD PRIMARY KEY (id)   → ALTER TABLE t DROP PRIMARY KEY, DROP INDEX i, DROP COLUMN a
//	CREATE TABLE t (...)                                                        → DROP TABLE t
//	CREATE [UNIQUE] INDEX i ON t (...)                                          → DROP INDEX i ON t（MySQL）/ DROP INDEX i（PostgreSQL）
//	ALTER TABLE t ADD CONSTRAINT uq UNIQUE (a)                                  → ALTER TABLE t DROP CONSTRAINT uq（PostgreSQL）
//
// 判据与 DML 一致：回滚语句必须能从语句本身确定地推出来。新增的列 / 索引 / 主键 / 约束、新建的表
// 在执行前都不存在，删掉它就是还原。其余 ALTER（删列 / 改类型 / 加外键）都要知道「执行前的结构长什么样」，
// 数据库不提供这种快照，仍然在提交时拒绝。
//
// ALTER 的回滚按动作书写顺序的**逆序**生成：`ADD COLUMN a, ADD INDEX i (a)` 回滚必须先删索引再删列
// （先删列会连带删掉索引，DROP INDEX 就报错）。同一张语句里的动作都在一条 ALTER 里撤销（两个方言都认）。
//
// 不走 sqlparser：它不认 `ALTER TABLE ... ADD COLUMN c INT`（语法里 ADD 后面只允许跟对象类型
// 就结束），PostgreSQL 的建表语法（GENERATED ALWAYS AS IDENTITY 等）也过不了。这里按遮罩后的
// 原文自己切：字符串 / 注释已抹成等长空白（见 maskLiterals），括号与逗号只数代码部分的。
//
// IF EXISTS / IF NOT EXISTS 一律拒绝，没有名字的索引 / 主键也拒绝（MySQL 按首列自动取名、可能带
// `_2` 后缀，PostgreSQL 的主键约束名自动生成为 `t_pkey`）：它们让「目标已存在 / 回滚该删谁」不确定。
// 目标已存在时前向不报错也不生效，回滚却会把执行前就存在的表 / 列 / 索引删掉——
// 「回滚只撤回这张工单做过的事」是工单模型的底线。
package changesvc

import (
	"fmt"
	"strings"
)

// parseDDLText 识别一条以 ALTER / CREATE 开头的语句。受支持的形态返回可回滚的 plan，
// 其余结构变更返回 DDL=true 的 plan（调用方按 Why 拒绝提交）。不是 ALTER / CREATE 时 ok=false。
func parseDDLText(sql string, c clauses, d Dialect) (*plan, bool) {
	switch strings.ToUpper(c.word(0)) {
	case "ALTER":
		return parseAlterTable(sql, c, d), true
	case "CREATE":
		switch strings.ToUpper(c.word(c.after("CREATE"))) {
		case "INDEX", "UNIQUE":
			return parseCreateIndex(sql, c, d), true
		}
		// CREATE TABLE；其它 CREATE 对象由 parseCreateTable 统一拒绝
		return parseCreateTable(sql, c, d), true
	}
	return nil, false
}

// ddlReject 返回「这类结构变更不能提交」的 plan。
func ddlReject(why string) *plan {
	return &plan{DDL: true, Why: why}
}

// isSupportedDDL 判断 plan 是否是能推导出回滚的结构变更（它们的回滚不依赖行快照）。
func isSupportedDDL(p *plan) bool {
	switch p.Action {
	case actAlterTable, actCreateTable, actCreateIndex:
		return true
	}
	return false
}

// ddlActionKind 是 ALTER TABLE … ADD 的一个动作类型。
type ddlActionKind int

const (
	ddlAddColumn ddlActionKind = iota
	// ddlAddIndex：MySQL 的 ADD [UNIQUE|FULLTEXT|SPATIAL] [INDEX|KEY] name (…)，回滚 DROP INDEX name。
	ddlAddIndex
	// ddlAddPrimaryKey：MySQL 的 ADD [CONSTRAINT x] PRIMARY KEY (…)，回滚 DROP PRIMARY KEY（主键名恒为 PRIMARY）。
	ddlAddPrimaryKey
	// ddlAddConstraint：PostgreSQL 的 ADD CONSTRAINT name PRIMARY KEY | UNIQUE，回滚 DROP CONSTRAINT name。
	ddlAddConstraint
)

// ddlAction 是 ALTER TABLE 里的一个被支持动作。
type ddlAction struct {
	kind ddlActionKind
	// plain 是去引号的名字（展示 / 审计），raw 是原文（带引号，直接拼进回滚语句）。
	plain string
	raw   string
}

// dropClause 返回撤销这个动作的 ALTER 子句（两个方言都认）。
func (a ddlAction) dropClause() string {
	switch a.kind {
	case ddlAddIndex:
		return "DROP INDEX " + a.raw
	case ddlAddPrimaryKey:
		return "DROP PRIMARY KEY"
	case ddlAddConstraint:
		return "DROP CONSTRAINT " + a.raw
	}
	return "DROP COLUMN " + a.raw
}

// parseAlterTable 解析 ALTER TABLE，只接受「新增」类动作：ADD COLUMN / ADD INDEX / ADD PRIMARY KEY /
// ADD CONSTRAINT … PRIMARY KEY | UNIQUE。其余动作按方言拒。
//
//	ALTER TABLE [ONLY] t ADD [COLUMN] a INT NOT NULL DEFAULT 0 COMMENT 'x', ADD INDEX i (a)
//	ALTER TABLE t ADD COLUMN (a INT, b INT)            （MySQL 的括号写法）
//	ALTER TABLE t ADD [UNIQUE|FULLTEXT|SPATIAL] [INDEX|KEY] i (a)   （MySQL）
//	ALTER TABLE t ADD PRIMARY KEY (id), ADD CONSTRAINT pk PRIMARY KEY (id)   （MySQL）
//	ALTER TABLE t ADD CONSTRAINT uq UNIQUE (a), ADD CONSTRAINT pk PRIMARY KEY (id)   （PostgreSQL）
func parseAlterTable(sql string, c clauses, d Dialect) *plan {
	if !strings.EqualFold(c.word(c.after("ALTER")), "TABLE") {
		return ddlReject("ALTER 只支持 ALTER TABLE 的新增类动作（ADD COLUMN / INDEX / PRIMARY KEY / CONSTRAINT … UNIQUE）：" +
			"ALTER VIEW / INDEX / DATABASE 等无法由平台生成回滚语句，不能提交为变更工单")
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
	p := &plan{Action: actAlterTable, Table: ref, RawName: raw, Dialect: d}
	for _, clause := range splitAlterActions(c, skipBlank(next, c)) {
		actions, err := parseAlterAction(clause, d)
		if err != nil {
			return ddlReject(err.Error())
		}
		p.AlterActions = append(p.AlterActions, actions...)
	}
	if len(p.AlterActions) == 0 {
		return ddlReject("ALTER TABLE 后面没有任何新增动作：只支持 ADD COLUMN 列名 类型 / ADD INDEX 索引名 (列…) / " +
			"ADD PRIMARY KEY (列…) / ADD CONSTRAINT 约束名 PRIMARY KEY | UNIQUE (列…)")
	}
	for _, a := range p.AlterActions {
		if a.kind == ddlAddColumn {
			p.Columns = append(p.Columns, a.plain)
		}
	}
	return p
}

// ddlUnsupported 拼出「不支持的 ALTER 动作」的拒绝原因。
func ddlUnsupported(what string) error {
	return fmt.Errorf("ALTER TABLE 只支持新增类动作（ADD COLUMN 列名 类型、ADD [UNIQUE] INDEX 索引名 (列…)、"+
		"ADD PRIMARY KEY (列…)、ADD CONSTRAINT 约束名 PRIMARY KEY | UNIQUE (列…)），不支持%s："+
		"删除 / 修改已有列、加外键 / CHECK / 分区改动的是执行前就存在的结构与数据关系，平台无法生成回滚语句；"+
		"这类变更请让 DBA 在目标库上执行并留存变更脚本", what)
}

// parseAlterAction 解析 ALTER 语句里逗号分隔的一个动作，只接受 ADD 的新增类形态。
func parseAlterAction(text string, d Dialect) ([]ddlAction, error) {
	w, next := leadingWord(text)
	if !strings.EqualFold(w, "ADD") {
		return nil, ddlUnsupported("「" + strings.ToUpper(w) + "」")
	}
	rest := strings.TrimSpace(text[next:])
	w, next = leadingWord(rest)
	switch strings.ToUpper(w) {
	case "CONSTRAINT":
		a, err := parseAddConstraint(strings.TrimSpace(rest[next:]), d)
		if err != nil {
			return nil, err
		}
		return []ddlAction{a}, nil
	case "PRIMARY":
		if w2, _ := leadingWord(strings.TrimSpace(rest[next:])); !strings.EqualFold(w2, "KEY") {
			return nil, ddlUnsupported(" ADD " + strings.ToUpper(w))
		}
		if d != DialectMySQL {
			return nil, fmt.Errorf("PostgreSQL 的 ADD PRIMARY KEY 请写成 ADD CONSTRAINT 约束名 PRIMARY KEY (列…)：" +
				"不带约束名时主键约束名由数据库自动生成（通常是 表名_pkey），回滚时无法确定要删哪个")
		}
		return []ddlAction{{kind: ddlAddPrimaryKey, plain: "PRIMARY", raw: "PRIMARY"}}, nil
	case "UNIQUE", "FULLTEXT", "SPATIAL", "INDEX", "KEY":
		if d != DialectMySQL {
			return nil, fmt.Errorf("PostgreSQL 的 ALTER TABLE 不支持 ADD %s：普通索引请用 CREATE INDEX 索引名 ON 表 (列…)，" +
				"唯一索引请用 ALTER TABLE 表 ADD CONSTRAINT 约束名 UNIQUE (列…)", strings.ToUpper(w))
		}
		a, err := parseAddIndex(rest)
		if err != nil {
			return nil, err
		}
		return []ddlAction{a}, nil
	case "FOREIGN", "CHECK", "PARTITION":
		return nil, ddlUnsupported(" ADD " + strings.ToUpper(w))
	}
	if w != "" && ddlObjectKeywords[strings.ToUpper(w)] {
		return nil, ddlUnsupported(" ADD " + strings.ToUpper(w))
	}
	return parseAddColumn(rest, d == DialectMySQL)
}

// ddlObjectKeywords 是 ALTER TABLE … ADD 后面可能跟的其它对象关键字（与 sqlparser 的 alter_object_type 同口径）。
// 新增列 / 索引 / 主键 / 约束之外的形态一律拒；真有列名叫 index / key 的请加引号（`ADD `index` INT` 不受影响）。
var ddlObjectKeywords = map[string]bool{
	"INDEX": true, "KEY": true, "PRIMARY": true, "UNIQUE": true, "CONSTRAINT": true,
	"FOREIGN": true, "FULLTEXT": true, "SPATIAL": true, "PARTITION": true, "CHECK": true,
}

// parseAddColumn 解析 ADD [COLUMN] 列定义（MySQL 还允许 ADD COLUMN (a INT, b INT) 括号写法）。
func parseAddColumn(rest string, hashComment bool) ([]ddlAction, error) {
	w, next := leadingWord(rest)
	if strings.EqualFold(w, "COLUMN") {
		rest = strings.TrimSpace(rest[next:])
	}
	if w, _ = leadingWord(rest); strings.EqualFold(w, "IF") {
		return nil, fmt.Errorf("不支持 ADD COLUMN IF NOT EXISTS：列已存在时语句不生效，" +
			"而回滚语句 DROP COLUMN 会把执行前就存在的这一列删掉；请确认列不存在后去掉 IF NOT EXISTS 再提交")
	}
	// MySQL 的 ADD COLUMN (a INT, b INT)：括号里每个逗号段是一条列定义。
	if strings.HasPrefix(rest, "(") {
		if !strings.HasSuffix(rest, ")") {
			return nil, fmt.Errorf("ADD COLUMN (…) 的括号没有闭合")
		}
		inner := newClauses(rest[1:len(rest)-1], hashComment)
		var actions []ddlAction
		for _, part := range splitAlterActions(inner, 0) {
			a, err := parseColumnDef(part)
			if err != nil {
				return nil, err
			}
			actions = append(actions, a)
		}
		if len(actions) == 0 {
			return nil, fmt.Errorf("ADD COLUMN (…) 里没有列定义")
		}
		return actions, nil
	}
	a, err := parseColumnDef(rest)
	if err != nil {
		return nil, err
	}
	return []ddlAction{a}, nil
}

// parseColumnDef 解析一条列定义 `列名 类型…`，只取列名；类型与约束交给数据库裁决。
func parseColumnDef(text string) (ddlAction, error) {
	name, raw, next, ok := readIdentifier(text, 0)
	if !ok {
		return ddlAction{}, fmt.Errorf("ADD COLUMN 后面缺列名，或列名写得不对（带引号的标识符要闭合）")
	}
	if strings.TrimSpace(text[next:]) == "" {
		return ddlAction{}, fmt.Errorf("新增的列 %s 缺类型定义", name)
	}
	return ddlAction{kind: ddlAddColumn, plain: name, raw: raw}, nil
}

// parseAddIndex 解析 MySQL 的 `[UNIQUE|FULLTEXT|SPATIAL] [INDEX|KEY] 名字 (列…) [USING …]`。
// rest 是 ADD 之后的部分；索引名必须显式写出（见文件头的说明）。
func parseAddIndex(rest string) (ddlAction, error) {
	w, next := leadingWord(rest)
	switch strings.ToUpper(w) {
	case "UNIQUE", "FULLTEXT", "SPATIAL":
		rest = strings.TrimSpace(rest[next:])
		w, next = leadingWord(rest)
	}
	if w == "" {
		return ddlAction{}, fmt.Errorf("ADD INDEX 必须显式写索引名：不写时 MySQL 按第一列自动取名（重名时带 _2、_3 后缀），" +
			"平台无法确定回滚时要删哪个索引；请写成 ADD [UNIQUE] INDEX 索引名 (列…)")
	}

	if !strings.EqualFold(w, "INDEX") && !strings.EqualFold(w, "KEY") {
		return ddlAction{}, fmt.Errorf("MySQL 的 ADD INDEX 写法：ADD [UNIQUE|FULLTEXT|SPATIAL] INDEX 索引名 (列…)，" +
			"不支持 ADD %s", strings.ToUpper(w))
	}
	rest = strings.TrimSpace(rest[next:])
	name, raw, n, ok := readIdentifier(rest, 0)
	if !ok {
		return ddlAction{}, fmt.Errorf("ADD INDEX 必须显式写索引名：不写时 MySQL 按第一列自动取名（重名时带 _2、_3 后缀），" +
			"平台无法确定回滚时要删哪个索引；请写成 ADD INDEX 索引名 (列…)")
	}
	if tail := strings.TrimSpace(rest[n:]); tail != "" && tail[0] != '(' && !strings.EqualFold(firstWord(tail), "USING") {
		return ddlAction{}, fmt.Errorf("索引名 %s 后面应该是列清单：ADD INDEX 索引名 (列…)", name)
	}
	return ddlAction{kind: ddlAddIndex, plain: name, raw: raw}, nil
}

// parseAddConstraint 解析 ADD CONSTRAINT 约束名 PRIMARY KEY | UNIQUE (…)（rest 是 CONSTRAINT 之后的部分）。
//
// MySQL：主键名恒为 PRIMARY（回滚 DROP PRIMARY KEY），UNIQUE 建的是同名唯一索引（回滚 DROP INDEX）；
// PostgreSQL：两者都是约束（回滚 DROP CONSTRAINT）。
func parseAddConstraint(rest string, d Dialect) (ddlAction, error) {
	name, raw, n, ok := readIdentifier(rest, 0)
	if !ok {
		return ddlAction{}, fmt.Errorf("ADD CONSTRAINT 后面缺约束名：请写成 ADD CONSTRAINT 约束名 PRIMARY KEY | UNIQUE (列…)")
	}
	tail := strings.TrimSpace(rest[n:])
	w, wnext := leadingWord(tail)
	if ddlObjectKeywords[strings.ToUpper(name)] {
		return ddlAction{}, fmt.Errorf("ADD CONSTRAINT 后面缺约束名：请写成 ADD CONSTRAINT 约束名 PRIMARY KEY | UNIQUE (列…)")
	}
	if w == "" {
		return ddlAction{}, fmt.Errorf("ADD CONSTRAINT 约束名 %s 后面缺 PRIMARY KEY 或 UNIQUE：只支持 ADD CONSTRAINT 约束名 PRIMARY KEY | UNIQUE (列…)", name)
	}
	switch strings.ToUpper(w) {
	case "PRIMARY":
		if w2, _ := leadingWord(strings.TrimSpace(tail[wnext:])); !strings.EqualFold(w2, "KEY") {
			return ddlAction{}, ddlUnsupported(" ADD CONSTRAINT " + name + " " + strings.ToUpper(w))
		}
		if d == DialectMySQL {
			return ddlAction{kind: ddlAddPrimaryKey, plain: "PRIMARY", raw: "PRIMARY"}, nil
		}
		return ddlAction{kind: ddlAddConstraint, plain: name, raw: raw}, nil
	case "UNIQUE":
		if d == DialectMySQL {
			return ddlAction{kind: ddlAddIndex, plain: name, raw: raw}, nil
		}
		return ddlAction{kind: ddlAddConstraint, plain: name, raw: raw}, nil
	}
	return ddlAction{}, ddlUnsupported(" ADD CONSTRAINT " + name + " " + strings.ToUpper(w))
}

// parseCreateTable 解析 CREATE TABLE，只接受写出完整列定义的建表语句。
//
// 不接受 LIKE / AS SELECT：它们的结构与数据来自别的表，不是申请人写出来的列定义；
// IF NOT EXISTS 会让「表已存在」变成静默成功，回滚却会把原有的表删掉。
func parseCreateTable(sql string, c clauses, d Dialect) *plan {
	w := c.word(c.after("CREATE"))
	if !strings.EqualFold(w, "TABLE") {
		return ddlReject(fmt.Sprintf("CREATE 只支持建表语句（CREATE TABLE 表名 (列定义 ...)）与建索引"+
			"（CREATE [UNIQUE] INDEX 索引名 ON 表 (列 ...)），不支持 CREATE %s："+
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

// parseCreateIndex 解析 CREATE [UNIQUE] INDEX [CONCURRENTLY] 名字 ON 表 (...)。
//
// 回滚按方言不同：MySQL 是 DROP INDEX 名字 ON 表，PostgreSQL 是 DROP INDEX [CONCURRENTLY] 名字
// （前向用了 CONCURRENTLY 就同样并发地删，避免回滚时长时间锁表）。索引名必须显式写出（PostgreSQL
// 允许不写，名字按 表名_列名_idx 自动生成）。USING / WITH / TABLESPACE / WHERE 等选项不影响回滚。
func parseCreateIndex(sql string, c clauses, d Dialect) *plan {
	pos := c.after("CREATE")
	w, pos := ddlWord(c, pos)
	if strings.EqualFold(w, "UNIQUE") {
		w, pos = ddlWord(c, pos)
	}
	if !strings.EqualFold(w, "INDEX") {
		return ddlReject("无法识别 CREATE INDEX 语句")
	}
	concurrent := false
	// CONCURRENTLY / IF 与索引名共用同一个位置：命中关键字才前移。引号包住的标识符在遮罩里是空白，c.word 会越过它读到后面的词，所以只拿它判关键字，名字一律用 readIdentifier 读。
	start := skipBlank(pos, c)
	w = ddlBareWord(c, start)
	if strings.EqualFold(w, "CONCURRENTLY") {
		if d == DialectMySQL {
			return ddlReject("CREATE INDEX CONCURRENTLY 是 PostgreSQL 的语法，MySQL 不支持")
		}
		concurrent = true
		start = skipBlank(start+len(w), c)
		w = ddlBareWord(c, start)
	}
	if strings.EqualFold(w, "IF") {
		return ddlReject("不支持 CREATE INDEX IF NOT EXISTS：索引已存在时语句不生效，" +
			"而回滚语句 DROP INDEX 会把执行前就存在的索引删掉；请确认索引不存在后去掉 IF NOT EXISTS 再提交")
	}
	// 索引名位置直接就是 ON：没写索引名（PostgreSQL 允许不写，名字自动生成）。
	if strings.EqualFold(w, "ON") {
		return ddlReject("CREATE INDEX 必须显式写索引名：PostgreSQL 允许不写（按 表名_列名_idx 自动生成），" +
			"平台无法确定回滚时要删哪个索引；请写成 CREATE INDEX 索引名 ON 表 (列…)")
	}
	_, nameRaw, next, ok := readIdentifier(sql, start)
	if !ok {
		return ddlReject("CREATE INDEX 必须显式写索引名：PostgreSQL 允许不写（按 表名_列名_idx 自动生成），" +
			"平台无法确定回滚时要删哪个索引；请写成 CREATE INDEX 索引名 ON 表 (列…)")
	}
	onPos := c.index("ON", next)
	if onPos < 0 {
		return ddlReject("CREATE INDEX 的写法：CREATE [UNIQUE] INDEX 索引名 ON 表 (列…)，索引名后面必须是 ON 表")
	}
	raw, ref, tn, ok := readQualifiedName(sql, skipBlank(onPos+2, c))
	if !ok {
		return ddlReject("无法识别 CREATE INDEX … ON 后面的表名")
	}
	tail := strings.TrimSpace(sql[skipBlank(tn, c):])
	if tail == "" || (tail[0] != '(' && !strings.EqualFold(firstWord(tail), "USING")) {
		return ddlReject("CREATE INDEX … ON 表 后面缺列清单：CREATE [UNIQUE] INDEX 索引名 ON 表 (列…)")
	}
	return &plan{Action: actCreateIndex, Table: ref, RawName: raw, IndexName: nameRaw, IndexConcurrent: concurrent, Dialect: d}
}

// ddlWord 返回 pos 处（跳过空白与注释）的裸词与它之后的下标；不是裸词时返回空串。
// 只能用来读关键字：引号包住的标识符在遮罩里是空白，读出来是空串。
func ddlWord(c clauses, pos int) (string, int) {
	start := skipBlank(pos, c)
	w := c.word(start)
	return w, start + len(w)
}

// ddlBareWord 与 ddlWord 类似，但 start 处若是引号包住的标识符（遮罩里是空白）返回空串而不是越过它读后面的词。
func ddlBareWord(c clauses, start int) string {
	if start >= len(c.sql) || c.masked[start] == ' ' {
		return ""
	}
	return c.word(start)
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

// firstWord 返回 s 开头（跳过空白）的裸词；开头不是裸词时返回空串。
func firstWord(s string) string {
	w, _ := leadingWord(s)
	return w
}
