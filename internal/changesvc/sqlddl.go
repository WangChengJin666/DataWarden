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
//
// 列定义里带 UNIQUE / PRIMARY KEY（`ADD COLUMN a INT UNIQUE`）不单独拦截：索引随列一起建、随列一起删，
// 回滚 DROP COLUMN 就够。已知误拒（都是低频写法，拒了只会让申请人改写法）：列级 `PRIMARY KEY USING INDEX
// TABLESPACE x` / `CONSTRAINT 名 CHECK (…)`（列定义拒 INDEX / CONSTRAINT 词）、PG 临时表 `ON COMMIT DROP`、
// WHERE 表达式里不带引号叫 index / key / lock 的列、`COMMENT '/*!'`。MySQL 可执行注释 `/*! … */` 与代码里的分号在入口拒（见 ddlEntryRejected）；
// 索引 / 约束的列清单之后只认选项（见 ddlCheckIndexTail），再接别的改动就拒。
package changesvc

import (
	"fmt"
	"strings"
)

// parseDDLText 识别一条以 ALTER / CREATE 开头的语句。受支持的形态返回可回滚的 plan，
// 其余结构变更返回 DDL=true 的 plan（调用方按 Why 拒绝提交）。不是 ALTER / CREATE 时 ok=false。
func parseDDLText(sql string, c clauses, d Dialect) (*plan, bool) {
	head := strings.ToUpper(c.word(0))
	if head != "ALTER" && head != "CREATE" {
		return nil, false
	}
	if why := ddlEntryRejected(sql, c); why != "" {
		return ddlReject(why), true
	}
	switch head {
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

// ddlEntryRejected 是所有结构变更共同的入口守卫，返回拒绝原因（空串表示通过）。
//
//   - `/*! … */` 是 MySQL 的可执行注释：数据库会执行里面的内容，遮罩却把它当普通注释抹成空白。
//     `ADD COLUMN a INT /*!40101 , DROP COLUMN b */` 会被解析成只加了列，回滚里没有 DROP COLUMN 的还原。
//   - 代码部分出现分号即多条语句：一条子单只能是一条语句，回滚只按第一条生成。
func ddlEntryRejected(sql string, c clauses) string {
	if strings.Contains(sql, "/*!") {
		return "不支持 MySQL 可执行注释 /*! … */：数据库会执行注释里的内容，平台却把它当注释忽略，" +
			"生成的回滚会漏掉其中的改动；请去掉 /*! */ 只保留里面的语句后重新提交"
	}
	if strings.Contains(c.masked, ";") {
		return "一条子单只能有一条语句：请把用分号隔开的多条语句拆成多条分别提交"
	}
	// 词中间夹注释（`DR/*x*/OP`、`DR-- x\nOP`、MySQL 的 `DR#x OP`）：数据库把注释当空白，拼起来还是 DROP，
	// 遮罩后平台看到的却是 DR、OP 两个词。词里不该有注释，一律拒。
	// 「前一个字节」看遮罩：字符串 / 注释正文 / 引号标识符里的内容在遮罩里已是空白，不会误伤
	for i := 0; i < len(sql)-1; i++ {
		if i == 0 || !isIdentByte(c.masked[i-1]) {
			continue
		}
		switch {
		case sql[i] == '/' && sql[i+1] == '*':
		case sql[i] == '-' && sql[i+1] == '-':
		case sql[i] == '#' && c.hash:
		default:
			continue
		}
		return "不支持在词中间夹注释（如 DR/*x*/OP）：数据库会把注释当空白拼成一个词，平台却把它拆成两个，" +
			"解析结果与数据库不一致；请去掉词中间的注释后提交"
	}
	return ""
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
	// PostgreSQL 的 ONLY（不含继承子表）是修饰词。三种情况不是：MySQL 没有 ONLY（`ALTER TABLE only ADD …`
	// 的 only 就是表名）；后面紧跟 `.`（`only.t` 是带库名的表）；后面紧跟 ADD（PG 里 ADD 是保留字、
	// 不能当表名，`ALTER TABLE only ADD COLUMN ...` 只能是给名为 only 的表加列）。
	if start := skipBlank(pos, c); strings.EqualFold(ddlBareWord(c, start), "only") && d != DialectMySQL {
		next := skipBlank(start+len("only"), c)
		if (next >= len(sql) || sql[next] != '.') && !strings.EqualFold(ddlBareWord(c, next), "ADD") {
			pos = next
		}
	}
	raw, ref, next, ok := readQualifiedName(sql, skipBlank(pos, c))
	if !ok {
		return ddlReject("无法识别 ALTER TABLE 的目标表，平台不能确定回滚范围")
	}
	p := &plan{Action: actAlterTable, Table: ref, RawName: raw, Dialect: d}
	for _, seg := range splitAlterActions(c, skipBlank(next, c)) {
		actions, err := parseAlterAction(c.code(seg[0], seg[1]), d)
		if err != nil {
			return ddlReject(err.Error())
		}
		p.AlterActions = append(p.AlterActions, actions...)
	}
	if len(p.AlterActions) == 0 {
		return ddlReject("ALTER TABLE 后面没有任何新增动作：只支持 ADD COLUMN 列名 类型 / ADD INDEX 索引名 (列…) / " +
			"ADD PRIMARY KEY (列…) / ADD CONSTRAINT 约束名 PRIMARY KEY | UNIQUE (列…)")
	}
	// 同一张语句里重复新增同一个对象：前向本身会报错（MySQL 整条 ALTER 失败），回滚也会拼出两个一样的 DROP。
	seen := map[string]bool{}
	for _, a := range p.AlterActions {
		key := fmt.Sprintf("%d:%s", a.kind, ddlDupName(a, d))
		if seen[key] {
			return ddlReject(fmt.Sprintf("同一条 ALTER TABLE 里重复新增 %s：每个列 / 索引 / 约束只能出现一次", a.plain))
		}
		seen[key] = true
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
		if w == "" {
			return nil, fmt.Errorf("ALTER TABLE 里有一个无法识别的动作「%s」：只支持 ADD 的新增类动作", strings.TrimSpace(text))
		}
		switch strings.ToUpper(w) {
		case "ALGORITHM", "LOCK", "ORDER", "FORCE", "DISABLE", "ENABLE":
			return nil, fmt.Errorf("不支持 ALTER TABLE 的 %s 子句：它调整的是执行算法 / 索引开关，不是结构变更，平台无法生成回滚语句；"+
				"请去掉后提交（需要时由 DBA 在目标库上单独执行）", strings.ToUpper(w))
		}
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
		if err := ddlCheckIndexTail(rest, d); err != nil {
			return nil, err
		}
		return []ddlAction{{kind: ddlAddPrimaryKey, plain: "PRIMARY", raw: "PRIMARY"}}, nil
	case "UNIQUE", "FULLTEXT", "SPATIAL", "INDEX", "KEY":
		if d != DialectMySQL {
			return nil, fmt.Errorf("PostgreSQL 的 ALTER TABLE 不支持 ADD %s：普通索引请用 CREATE INDEX 索引名 ON 表 (列…)，" +
				"唯一索引请用 ALTER TABLE 表 ADD CONSTRAINT 约束名 UNIQUE (列…)", strings.ToUpper(w))
		}
		a, err := parseAddIndex(rest, d)
		if err != nil {
			return nil, err
		}
		return []ddlAction{a}, nil
	case "FOREIGN", "CHECK", "PARTITION":
		return nil, ddlUnsupported(" ADD " + strings.ToUpper(w))
	}
	return parseAddColumn(rest, d == DialectMySQL)
}

// ddlObjectKeywords 是 ALTER TABLE … ADD 后面可能跟的其它对象关键字（与 sqlparser 的 alter_object_type 同口径）。
// 用于识别「不是列名」的词：括号写法里以这些词开头的段是表级约束 / 索引，约束名也不能是它们。
// 真有列名叫 index / key 的请加引号（`ADD `index` INT` 不受影响）。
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
	// 括号里也允许写表级约束（PRIMARY KEY (a) / UNIQUE KEY … / CONSTRAINT … / FOREIGN KEY …）甚至 DROP COLUMN，
	// 它们不是列，不能当成列名去拼 DROP COLUMN：以对象关键字或 DROP 开头的段一律拒。
	if strings.HasPrefix(rest, "(") {
		if !strings.HasSuffix(rest, ")") {
			return nil, fmt.Errorf("ADD COLUMN (…) 的括号没有闭合")
		}
		inner := newClauses(rest[1:len(rest)-1], hashComment)
		var actions []ddlAction
		for _, seg := range splitAlterActions(inner, 0) {
			part := inner.code(seg[0], seg[1])
			if !ddlParenSegmentIsColumn(inner, seg[0], part) {
				return nil, fmt.Errorf("ADD COLUMN (…) 的括号里只能写列定义：不支持在括号里写 %s，"+
					"索引 / 主键 / 约束请写成独立的 ADD 子句，删除列不能提交为工单", part)
			}
			a, err := parseColumnDef(part, hashComment)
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
	a, err := parseColumnDef(rest, hashComment)
	if err != nil {
		return nil, err
	}
	return []ddlAction{a}, nil
}

// ddlParenSegmentIsColumn 判断 ADD COLUMN (…) 括号里的一个逗号段是不是列定义：首词从遮罩读
// （原文里 `DR/*x*/OP` 会被注释拆成 DR），带引号的名字去引号后不能是对象关键字。
func ddlParenSegmentIsColumn(c clauses, from int, part string) bool {
	w := c.word(from)
	if w == "" {
		// 引号包住的名字在遮罩里是空白：按原文读；读不出（空段 / 以符号开头）就不是列定义
		name, _, _, ok := readIdentifier(part, 0)
		if !ok {
			return false
		}
		w = name
	}
	upper := strings.ToUpper(w)
	// 括号写法里每一段都必须是列定义：首词是 ALTER 的任何动作（`RENAME COLUMN b TO c`、`CHANGE a b INT`）
	// 就不是——放行的话回滚会把 `RENAME` 当成新加的列去 DROP COLUMN。
	return !ddlObjectKeywords[upper] && !ddlAlterVerbs[upper]
}

// ddlAlterVerbs 是 ALTER TABLE 里所有会改结构的动作关键字；括号写法的段首出现它们就不是列定义。
var ddlAlterVerbs = map[string]bool{
	"ADD": true, "DROP": true, "MODIFY": true, "CHANGE": true, "ALTER": true, "RENAME": true,
	"DISABLE": true, "ENABLE": true, "COLUMN": true, "FIRST": true, "AFTER": true,
	"ORDER": true, "CONVERT": true, "FORCE": true, "LOCK": true, "ALGORITHM": true, "WITH": true,
	"VALIDATION": true, "WITHOUT": true,
	// PostgreSQL 的其余动作（括号写法里出现这些词，库本身就报语法错；一并列进来，免得当列名）
	"SET": true, "TRUNCATE": true, "CLUSTER": true, "OWNER": true, "REMOVE": true, "INHERIT": true,
	"REPLICA": true, "VALIDATE": true, "ATTACH": true, "DETACH": true, "PARTITION": true,
}

// ddlDupName 是重复检测用的名字：不带引号的名字按数据库的折叠规则比较——PostgreSQL 折成小写，
// MySQL 的列 / 索引 / 约束名在任何平台都不区分大小写（参考手册「Identifier Case Sensitivity」），
// 两者都折成小写。带引号的名字按原样比：PG 里 `"A"` 与 `a` 是两个对象。
func ddlDupName(a ddlAction, d Dialect) string {
	if d == DialectMySQL {
		return strings.ToLower(a.plain)
	}
	if a.raw != a.plain {
		return a.plain
	}
	return strings.ToLower(a.plain)
}

// parseColumnDef 解析一条列定义 `列名 类型…`，只取列名；类型与约束交给数据库裁决。
// 列名之后的顶层词不能是改结构的动词（见 ddlColumnTail）：`ADD COLUMN a INT DROP COLUMN b` 不是列定义。
func parseColumnDef(text string, hashComment bool) (ddlAction, error) {
	name, raw, next, ok := readIdentifier(text, 0)
	if !ok {
		return ddlAction{}, fmt.Errorf("ADD COLUMN 后面缺列名，或列名写得不对（带引号的标识符要闭合）")
	}
	rest := strings.TrimSpace(text[next:])
	if rest == "" {
		return ddlAction{}, fmt.Errorf("新增的列 %s 缺类型定义", name)
	}
	// `ADD a.b INT`：a 被读成列名、`.b INT` 当成类型，回滚会拼出 DROP COLUMN a。类型不会以点号开头。
	if strings.HasPrefix(rest, ".") {
		return ddlAction{}, fmt.Errorf("无法识别新增的列 %s 的类型定义（以 . 开头）：请写成 列名 类型", name)
	}
	if err := ddlScanTail(newClauses(rest, hashComment), 0, ddlColumnTail, "列 "+name+" 的定义里"); err != nil {
		return ddlAction{}, err
	}
	return ddlAction{kind: ddlAddColumn, plain: name, raw: raw}, nil
}

// parseAddIndex 解析 MySQL 的 `[UNIQUE|FULLTEXT|SPATIAL] [INDEX|KEY] 名字 (列…) [选项]`。
// rest 是 ADD 之后的部分；索引名必须显式写出（见文件头的说明）。
func parseAddIndex(rest string, d Dialect) (ddlAction, error) {
	unnamed := func() error {
		return fmt.Errorf("ADD INDEX 必须显式写索引名：不写时 MySQL 按第一列自动取名（重名时带 _2、_3 后缀），" +
			"平台无法确定回滚时要删哪个索引；请写成 ADD [UNIQUE] INDEX 索引名 (列…)")
	}
	w, next := leadingWord(rest)
	written := strings.ToUpper(w)
	switch written {
	case "UNIQUE", "FULLTEXT", "SPATIAL":
		rest = strings.TrimSpace(rest[next:])
		w, next = leadingWord(rest)
		written += " " + strings.ToUpper(w)
	}
	if w == "" {
		return ddlAction{}, unnamed()
	}
	if !strings.EqualFold(w, "INDEX") && !strings.EqualFold(w, "KEY") {
		return ddlAction{}, fmt.Errorf("MySQL 的 ADD INDEX 写法：ADD [UNIQUE|FULLTEXT|SPATIAL] INDEX 索引名 (列…)，" +
			"不支持 ADD %s", written)
	}
	rest = strings.TrimSpace(rest[next:])
	name, raw, n, ok := readIdentifier(rest, 0)
	if !ok {
		return ddlAction{}, unnamed()
	}
	if tail := strings.TrimSpace(rest[n:]); tail != "" && tail[0] != '(' && !strings.EqualFold(firstWord(tail), "USING") {
		return ddlAction{}, fmt.Errorf("索引名 %s 后面应该是列清单：ADD INDEX 索引名 (列…)", name)
	}
	if err := ddlCheckIndexTail(rest, d); err != nil {
		return ddlAction{}, err
	}
	return ddlAction{kind: ddlAddIndex, plain: name, raw: raw}, nil
}

// ddlCheckIndexTail 检查一个索引 / 主键 / 约束子句里**列清单之后**的部分（rest 是整段子句）。
//
// 列清单 `(…)` 的括号按遮罩配对；括号之后只允许跟索引 / 约束的选项（USING / WITH / TABLESPACE / WHERE /
// COMMENT / ALGORITHM / LOCK / NOT VALID / DEFERRABLE …），选项内部的逗号与括号不管。顶层再出现逗号、分号、
// 或一个不是选项的词（`CREATE INDEX i ON t (a) ON u (b)` 的第二个 ON、`ADD INDEX i (a) DROP COLUMN b`），
// 都说明后面的内容平台没有解析——那里可能藏着另一条改动，回滚就不再完整。没有括号同样拒：
// `ADD INDEX i` 不带列清单不是合法语句。
func ddlCheckIndexTail(rest string, d Dialect) error {
	if err := ddlCheckIndexTailAt(newClauses(rest, d == DialectMySQL), 0); err != nil {
		return err
	}
	return nil
}

// ddlCheckIndexTailAt 是 ddlCheckIndexTail 的位置版：从 from 起找第一个 `(` 当列清单，检查它之后的部分
// （策略见 ddlIndexTail）。
func ddlCheckIndexTailAt(c clauses, from int) error {
	open := strings.IndexByte(c.masked[from:], '(')
	if open < 0 {
		return fmt.Errorf("后面缺列清单：请写成 … (列1, 列2)")
	}
	open += from
	end := ddlParenEnd(c, open)
	if end < 0 {
		return fmt.Errorf("列清单的括号没有闭合")
	}
	return ddlScanTail(c, end, ddlIndexTail, "列清单后面")
}

// ddlScanTail 扫描 c[from:] 在括号外的裸词（字符串 / 注释 / 引号标识符在遮罩里是空白，天然跳过），
// 按策略 p 判断「这里还能出现什么」。它只做一件事：保证语句在结构化部分之后**没有藏着别的改动**——
// 回滚是按平台识别出来的部分生成的，识别不到的改动回滚就漏掉。
//
//   - p.allow 非空（白名单）：顶层裸词必须是选项关键字或其取值；p.free 里的词（WHERE）之后是表达式，
//     只拒 p.deny；p.skipIdent 里的词（TABLESPACE / PARSER）后面跟一个名字，不核对。
//   - p.allow 为空（黑名单）：只拒 p.deny（列定义、建表的表选项用这种——取值太杂，列不出白名单）。
//   - 以数字开头的词（KEY_BLOCK_SIZE 8 的 8）不核对。
//   - 顶层逗号 / 分号一律拒（p.allowComma 时逗号放行）；多余的右括号拒；p.parenAfter 非空时
//     括号只能跟在这些词之后（WITH (…) / INCLUDE (…)），`TABLESPACE ts USING BTREE (b)` 这种拒。
//
// where 用于拼拒绝文案（「列清单后面」/「列定义里」/「建表选项里」）。
func ddlScanTail(c clauses, from int, p ddlTailPolicy, where string) error {
	bad := func(what string) error {
		if p.hint == "" {
			return fmt.Errorf("%s出现了%s：平台没有解析这部分，生成的回滚可能不完整；请把其它改动拆成单独的语句提交", where, what)
		}
		return fmt.Errorf("%s出现了%s：%s；请把其它改动拆成单独的语句提交", where, what, p.hint)
	}
	depth, free := 0, false
	prev := ""
	for i := from; i < len(c.masked); i++ {
		ch := c.masked[i]
		switch {
		case ch == '(':
			// 表达式（WHERE …）里括号任意；只在外面（选项区）要求括号跟在 WITH / INCLUDE / KEY_BLOCK_SIZE 之后
			if depth == 0 && !free && p.parenAfter != nil && !p.parenAfter[prev] {
				return bad("多余的括号")
			}
			depth++
			continue
		case ch == ')':
			depth--
			if depth < 0 {
				return bad("多余的右括号")
			}
			continue
		case depth > 0:
			continue
		case ch == ',':
			if p.allowComma {
				continue
			}
			return bad("多余的逗号")
		case ch == ';':
			return bad("分号")
		case !isIdentByte(ch):
			continue
		}
		j := i
		for j < len(c.masked) && isIdentByte(c.masked[j]) {
			j++
		}
		word := c.masked[i:j]
		upper := strings.ToUpper(word)
		i = j - 1
		if isDigit(word[0]) {
			continue
		}
		switch {
		case free:
			if p.deny[upper] {
				return bad("「" + word + "」")
			}
		case p.free[upper]:
			free = true
		case p.skipIdent[upper]:
			// 后面跟一个名字：带引号时在遮罩里是空白、不会被当成词扫到，所以按原文直接跳过它。
			// 读不出标识符（数字 / 括号 / 结束）直接拒：表空间名 / 解析器名不可能不是标识符。
			_, _, n, ok := readIdentifier(c.sql, skipBlank(j, c))
			if !ok {
				return bad(fmt.Sprintf("「%s」后面缺名字", word))
			}
			i = n - 1
			prev = upper
			continue
		case p.allow != nil:
			if !p.allow[upper] {
				return bad("无法识别的「" + word + "」")
			}
		default:
			if p.deny[upper] {
				return bad("「" + word + "」")
			}
		}
		prev = upper
	}
	return nil
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// ddlTailPolicy 是 ddlScanTail 的策略。
type ddlTailPolicy struct {
	allow      map[string]bool // 非空 = 白名单模式
	deny       map[string]bool // 黑名单模式与 free 模式要拒的词
	skipIdent  map[string]bool // 这些词后面跟一个名字，不核对
	free       map[string]bool // 这些词之后是表达式，只拒 deny
	parenAfter map[string]bool // 非空时括号只能跟在这些词之后
	allowComma bool
	hint       string
}

// ddlIndexTail 是索引 / 主键 / 约束列清单之后的策略：只认选项。WHERE 之后是表达式，但不能再出现
// 改结构的词（`WHERE 1=1 DROP COLUMN b`）或任何选项关键字（防止 WHERE 当成万能通行证）。
var ddlIndexTail = ddlTailPolicy{
	allow: map[string]bool{
		"USING": true, "BTREE": true, "HASH": true, "RTREE": true, "GIN": true, "GIST": true, "SPGIST": true, "BRIN": true, "HNSW": true, "IVFFLAT": true,
		"ALGORITHM": true, "INPLACE": true, "COPY": true, "DEFAULT": true, "INSTANT": true, "NONE": true,
		"LOCK": true, "EXCLUSIVE": true, "SHARED": true,
		"KEY_BLOCK_SIZE": true, "WITH": true, "PARSER": true, "COMMENT": true, "VISIBLE": true, "INVISIBLE": true,
		"TABLESPACE": true, "INCLUDE": true, "NULLS": true, "DISTINCT": true, "NOT": true, "VALID": true,
		"DEFERRABLE": true, "INITIALLY": true, "DEFERRED": true, "IMMEDIATE": true, "INDEX": true,
		"ASC": true, "DESC": true, "FIRST": true, "LAST": true,
	},
	deny:       ddlDDLVerbs,
	skipIdent:  map[string]bool{"TABLESPACE": true, "PARSER": true},
	free:       map[string]bool{"WHERE": true},
	parenAfter: map[string]bool{"WITH": true, "INCLUDE": true},
	hint:       "索引 / 约束的列清单后面只能跟 USING / WITH / WHERE / COMMENT 等选项",
}

// ddlDDLVerbs 是改结构的动词：出现在选项表达式（WHERE …）或列定义里都不是合法语法，
// 唯一的来源是「后面还接了一条改动」。PRIMARY / UNIQUE / KEY / ON 等在列定义里合法，不在这里。
var ddlDDLVerbs = map[string]bool{
	"DROP": true, "ADD": true, "MODIFY": true, "CHANGE": true, "ALTER": true, "RENAME": true, "CREATE": true,
	"TRUNCATE": true, "REFERENCES": true, "FOREIGN": true, "CONSTRAINT": true, "INDEX": true, "PARTITION": true,
	"REPLACE": true, "INSERT": true, "DELETE": true, "UPDATE": true, "SET": true, "ON": true,
	"CHECK": true, "EXCLUDE": true,
	"USING": true, "WITH": true, "TABLESPACE": true, "COMMENT": true, "PRIMARY": true, "UNIQUE": true, "KEY": true,
	"VISIBLE": true, "INVISIBLE": true, "ALGORITHM": true, "LOCK": true,
}

// ddlColumnTail 是列定义（列名之后）的策略：类型与列选项的取值太多（字符集、排序规则、生成列表达式），
// 列不出白名单，只拒改结构的动词。`REFERENCES`（列级外键，约束名自动生成）也拒：MySQL 删列会因
// 外键依赖失败，回滚撤不回。`ON UPDATE / ON DELETE` 是列选项，所以 UPDATE / DELETE 不在拒表里。
var ddlColumnTail = ddlTailPolicy{
	deny: map[string]bool{
		"DROP": true, "ADD": true, "MODIFY": true, "CHANGE": true, "ALTER": true, "RENAME": true, "CREATE": true,
		"TRUNCATE": true, "REFERENCES": true, "FOREIGN": true, "CONSTRAINT": true, "INDEX": true, "PARTITION": true,
		"REPLACE": true, "INSERT": true,
	},
	hint: "列定义里只能写类型与列选项",
}

// ddlTableTail 是 CREATE TABLE 右括号之后的表选项（ENGINE / CHARSET / COMMENT / PARTITION BY / INHERITS …）的策略。
// MySQL 允许表选项之间用逗号，所以逗号放行。
var ddlTableTail = ddlTailPolicy{
	deny: map[string]bool{
		"DROP": true, "ADD": true, "MODIFY": true, "CHANGE": true, "ALTER": true, "RENAME": true, "CREATE": true,
		"TRUNCATE": true, "DELETE": true, "UPDATE": true, "INSERT": true, "REPLACE": true, "REFERENCES": true,
		"AS": true, "SELECT": true, "LIKE": true,
	},
	allowComma: true,
	hint:       "建表语句的右括号后面只能跟表选项",
}

// ddlParenEnd 返回 open（必须是 `(`）对应的闭括号之后的下标；遮罩里配对不上返回 -1。
func ddlParenEnd(c clauses, open int) int {
	depth := 0
	for i := open; i < len(c.masked); i++ {
		switch c.masked[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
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
	var a ddlAction
	switch strings.ToUpper(w) {
	case "PRIMARY":
		if w2, _ := leadingWord(strings.TrimSpace(tail[wnext:])); !strings.EqualFold(w2, "KEY") {
			return ddlAction{}, ddlUnsupported(" ADD CONSTRAINT " + name + " " + strings.ToUpper(w))
		}
		if d == DialectMySQL {
			a = ddlAction{kind: ddlAddPrimaryKey, plain: "PRIMARY", raw: "PRIMARY"}
		} else {
			a = ddlAction{kind: ddlAddConstraint, plain: name, raw: raw}
		}
	case "UNIQUE":
		if d == DialectMySQL {
			// MySQL：唯一约束就是唯一索引，可以写成 UNIQUE [INDEX|KEY] [索引名] (…)；
			// 写了索引名的话，回滚要删的是**索引名**而不是约束名（`ADD CONSTRAINT uq UNIQUE KEY idx2 (a)`
			// 建出来的索引叫 idx2，DROP INDEX uq 会失败）。
			a = ddlAction{kind: ddlAddIndex, plain: name, raw: raw}
			after := tail[wnext:]
			if w2, n2 := leadingWord(strings.TrimSpace(after)); strings.EqualFold(w2, "INDEX") || strings.EqualFold(w2, "KEY") {
				after = strings.TrimSpace(after)[n2:]
			}
			after = strings.TrimSpace(after)
			// `UNIQUE KEY USING BTREE (a)`：USING 是选项不是名字，索引名就是约束名
			if w2, n2 := leadingWord(after); strings.EqualFold(w2, "USING") {
				after = strings.TrimSpace(after[n2:])
				if w3, _ := leadingWord(after); !strings.EqualFold(w3, "BTREE") && !strings.EqualFold(w3, "HASH") {
					return ddlAction{}, fmt.Errorf("ADD CONSTRAINT %s UNIQUE … USING 后面只能是 BTREE 或 HASH", name)
				}
				after = ""
			}
			if iname, iraw, _, ok := readIdentifier(after, 0); ok {
				a = ddlAction{kind: ddlAddIndex, plain: iname, raw: iraw}
			}
		} else {
			a = ddlAction{kind: ddlAddConstraint, plain: name, raw: raw}
		}
	default:
		return ddlAction{}, ddlUnsupported(" ADD CONSTRAINT " + name + " " + strings.ToUpper(w))
	}
	if err := ddlCheckIndexTail(rest, d); err != nil {
		return ddlAction{}, err
	}
	return a, nil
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
	body := skipBlank(next, c)
	if body >= len(sql) || sql[body] != '(' {
		return ddlReject("CREATE TABLE 只支持写出完整列定义的建表语句（CREATE TABLE 表名 (列定义 ...)），" +
			"不支持 LIKE / AS SELECT / PARTITION OF 等形态；如需复制别的表的结构请写出完整列定义")
	}
	end := ddlParenEnd(c, body)
	if end < 0 {
		return ddlReject("CREATE TABLE 的列定义括号没有闭合")
	}
	if err := ddlScanTail(c, end, ddlTableTail, "建表语句的右括号后面"); err != nil {
		return ddlReject(err.Error())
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
	// 索引名之后必须紧跟 ON（中间只能有空白与注释）：`CREATE INDEX i foo ON t (a)` 的 ON 不能拿来凑数
	onPos := c.index("ON", next)
	if onPos < 0 || skipBlank(next, c) != onPos {
		return ddlReject("CREATE INDEX 的写法：CREATE [UNIQUE] INDEX 索引名 ON 表 (列…)，索引名后面必须是 ON 表")
	}
	tablePos := skipBlank(onPos+2, c)
	// PostgreSQL 的 `ON ONLY 表`：ONLY 是修饰词，不是表名；MySQL 没有这个写法
	if d != DialectMySQL && strings.EqualFold(ddlBareWord(c, tablePos), "ONLY") {
		tablePos = skipBlank(tablePos+len("ONLY"), c)
	}
	raw, ref, tn, ok := readQualifiedName(sql, tablePos)
	if !ok {
		return ddlReject("无法识别 CREATE INDEX … ON 后面的表名")
	}
	// 三段名（catalog.schema.table）：PostgreSQL 当前库就是 catalog，写了反而与回滚拼出的名字对不上；
	// MySQL 的建索引本来就只认 表 / 库.表，两种方言都拒
	if skipBlank(tn, c) < len(sql) && sql[skipBlank(tn, c)] == '.' {
		return ddlReject("CREATE INDEX … ON 后面只能是 表名 或 schema名.表名，不支持带 catalog 的三段名")
	}
	rawSchema := ""
	if ref.Database != "" {
		_, sRaw, _, ok := readIdentifier(sql, tablePos)
		if !ok {
			return ddlReject("无法识别 CREATE INDEX … ON 后面的表名")
		}
		rawSchema = sRaw
	}
	// 表名之后：[USING 方法] (列清单) [选项]。列清单后面只能跟选项，再出现别的词就拒（见 ddlCheckIndexTail）。
	tc := newClauses(sql[skipBlank(tn, c):], d == DialectMySQL)
	tpos := 0
	if strings.EqualFold(tc.word(0), "USING") {
		_, _, n, ok := readIdentifier(tc.sql, skipBlank(len("USING"), tc))
		if !ok {
			return ddlReject("CREATE INDEX … ON 表 USING 后面缺索引方法名：请写成 ON 表 USING btree (列…)")
		}
		tpos = n
	}
	if err := ddlCheckIndexTailAt(tc, tpos); err != nil {
		return ddlReject("CREATE INDEX … ON 表 " + err.Error() + "：正确写法 CREATE [UNIQUE] INDEX 索引名 ON 表 (列…)")
	}
	return &plan{Action: actCreateIndex, Table: ref, RawName: raw, RawSchema: rawSchema, IndexName: nameRaw, IndexConcurrent: concurrent, Dialect: d}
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

// splitAlterActions 按顶层逗号（括号外、字符串与注释外）把 sql[from:] 切成几段，去掉空段，
// 返回每段在原文里的起止位置 [start, end)（尾部注释仍在段内，取文本用 c.code）。
func splitAlterActions(c clauses, from int) [][2]int {
	var out [][2]int
	start := from
	cut := func(end int) {
		if part := c.code(start, end); part != "" {
			out = append(out, [2]int{start, end})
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
