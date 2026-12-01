// Package changesvc 负责数据更新工单的语句校验、回滚推导与执行编排。
package changesvc

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/xwb1989/sqlparser"
)

// 自动回滚（SQL）：把一条变更语句**拆解成对具体行的动作**，再结合执行前采集的
// 行快照推导出撤销语句。
//
// 为什么不能靠「把 UPDATE 改成等价的 UPDATE」猜：UPDATE 的逆操作不是 UPDATE，
// 它取决于被改的行原来是什么值。所以流程必须是
//
//	解析语句 → 确定影响的行（条件）→ 执行前取出这些行的原值（快照）
//	        → 按主键生成「恢复原值」的语句
//
// 这里的 parse 只做第一段，且只认能推导出安全回滚的形态：
//
//	UPDATE t SET a = ..., b = ... [WHERE ...]   → 按主键 UPDATE 回原值
//	UPDATE t1 JOIN t2 ON ... SET t1.a = ..., t2.b = ... [WHERE ...]  （MySQL）
//	UPDATE t SET ... FROM u, v [WHERE ...]                              （PostgreSQL，只改 t）
//	                                           → 每张被改的表各拍一份快照
//	DELETE FROM t [WHERE ...] [ORDER BY ... LIMIT n] → 按原值 INSERT
//	DELETE t1, t2 FROM t1 JOIN t2 ON ... [WHERE ...] （MySQL）
//	DELETE FROM t USING u, v [WHERE ...]              （两种方言都有，只删 t）
//	                                           → 每张被删的表各拍一份快照
//	INSERT INTO t (cols) VALUES (...)           → 按插入结果 DELETE
//	INSERT ... ON DUPLICATE KEY UPDATE          → 无法逐行定位，拒绝
//	REPLACE INTO                               → 会删旧行，没有旧行的快照，拒绝
//
// 多表语句的共同约束：JOIN / FROM / USING 里不能有子查询，JOIN 用 ON 而不是 USING
// （快照按原文重放 JOIN，USING 需要自己拼等值条件）；见 collectTables 与 parsePGRefList。
//
// 结构变更里只有「新增」类形态能推导出回滚（sqlddl.go）：ALTER TABLE 加列（DROP COLUMN）、加索引 / 主键 /
// 唯一约束（DROP INDEX / PRIMARY KEY / CONSTRAINT）、CREATE TABLE 建表（DROP TABLE）、
// CREATE INDEX 建索引（DROP INDEX）。其余 DDL 的任何逆向猜测（改列类型、删约束）都可能毁数据，
// 一律不做自动回滚，在提交时被拒绝（见 SnapshotSQL）。
//
// sqlparser 不认 `ALTER TABLE ... ADD COLUMN c INT`，ALTER / CREATE 都由 sqlddl.go 自写解析。

// rowAction 是对一行数据的动作类型。
type rowAction string

const (
	actUpdate rowAction = "update"
	actDelete rowAction = "delete"
	actInsert rowAction = "insert"
	// actAlterTable：ALTER TABLE 的新增类动作（加列 / 加索引 / 加主键 / 加约束），
	// 回滚按动作逆序 DROP（不需要行快照）。
	actAlterTable rowAction = "alter_table"
	// actCreateTable：CREATE TABLE，回滚是 DROP TABLE（不需要行快照）。
	actCreateTable rowAction = "create_table"
	// actCreateIndex：CREATE [UNIQUE] INDEX，回滚按方言 DROP INDEX（不需要行快照）。
	actCreateIndex rowAction = "create_index"
)

// DialectOfType 由数据源类型推出语句方言。
func DialectOfType(t model.DatasourceType) Dialect {
	if t == model.TypeMySQL {
		return DialectMySQL
	}
	return DialectGeneric
}

// tableRef 是语句里的表引用（库 / 表 / 别名）。Alias 没写时等于 Table。
//
// Table 是读表结构用的名字（不带库、不带引号）；Alias 是**快照 SELECT 里限定列名用的原文**
// （表名或别名，带引号的别名保留引号）：平台不重新加引号——PostgreSQL 把不带引号的
// 标识符折成小写，`AS X` 与 `AS "X"` 不是一回事，加错引号快照就查不到表。
type tableRef struct {
	Database string
	Table    string
	Alias    string
	// RawAlias 非空时是**直接拼进快照 SELECT 当列限定符**的原文（PostgreSQL 路径：
	// 裸词 `AS X` 与 `AS "X"` 不是一回事，不能重新加引号）。
	// 空表示用 Alias 经表元数据的 Quote 加引号（sqlparser 路径：它丢掉了引号，
	// 但 MySQL 的反引号重引总是安全的）。
	RawAlias string
	// RawTable 是表名原文（`"Logs"` / 反引号包住的名字）；空表示没有原文，
	// 拼 `表 别名` 时按去引号的名字重拼。
	RawTable string
}

func (t tableRef) String() string {
	if t.Database != "" {
		return t.Database + "." + t.Table
	}
	return t.Table
}

// setColumn 是 UPDATE 的一列赋值。Qualifier 是 SET 里写的表名 / 别名，空表示没写。
type setColumn struct {
	Qualifier string
	Name      string
}

// plan 是一条变更语句的解析结果。
type plan struct {
	Action rowAction
	// Table 是单表语句的目标表。多表语句只填 Tables / Modified，不要读它。
	Table tableRef
	// Where 是原文里的 WHERE 片段（含 WHERE 关键字，不含 ORDER / LIMIT）。
	// 空表示无条件（作用于全表）。
	Where string
	// OrderBy 是原文里的 ORDER BY 片段（含关键字），只在 DELETE ... ORDER BY ... LIMIT n 时
	// 有用：快照必须按同样的顺序取前 n 行，否则还原的不是被删掉的那几行。
	OrderBy string
	// Columns 是 UPDATE 的 SET 列 / INSERT 的列清单（只做展示与审计）。
	Columns []string
	// InsertValues 是 INSERT 的 VALUES 行（原文，按列顺序）。只在 INSERT 时有值：
	// 显式写了自增主键时，回滚直接按这些主键删——那条语句不调用 nextval，
	// LAST_INSERT_ID() 仍是上一条语句的值，推区间会算出一串无关 id。
	InsertValues [][]string
	// SetClause 保留 UPDATE 的 SET 原文片段（只做提醒，不参与回滚生成）。
	SetClause string
	// DeletedRows 非 nil 表示 DELETE ... LIMIT n 的 n：回滚只需要还原这次删掉的那 n 行。
	// 不截取的话，整表快照可能超上限，工单就回滚不了。
	DeletedRows *int
	// DDL 表示这是**不支持**的结构变更（回滚推导不了）。受支持的 ALTER / CREATE TABLE /
	// CREATE INDEX 不设它，而是用 Action = actAlterTable / actCreateTable / actCreateIndex 表示。
	DDL bool
	// Why 说明为什么不能自动生成回滚（DDL / 语句本身不允许的形态）。
	Why string

	// RawName 是 DDL 目标表的原文（带库前缀、带引号），直接拼进回滚语句。
	RawName string
	// AlterActions 是 ALTER TABLE 的新增类动作，按书写顺序（回滚逆序，见 sqlddl.go）。
	AlterActions []ddlAction
	// IndexName / IndexConcurrent 是 CREATE INDEX 的索引名原文与是否 CONCURRENTLY（决定回滚形态）。
	IndexName       string
	IndexConcurrent bool
	// RawSchema 是 CREATE INDEX 目标表所在 schema 的**原文**（可能带引号、引号里可能有点）：
	// PG 把索引建在表所在 schema 里，回滚要拼 `<RawSchema>.<IndexName>`，用去引号的名字重拼会丢引号。
	RawSchema string

	// Joined 表示多表语句（JOIN 更新 / 多表删除 / UPDATE ... FROM、DELETE ... USING）。
	// 它涉及的每张表都在 Tables 里，被改动的在 Modified 里。
	Joined bool
	// Tables 是语句里出现的全部表（含只在 JOIN 里读的），按出现顺序。
	Tables []tableRef
	// Modified 是被改动的表在 Tables 里的下标，按语句里的书写顺序。
	// UPDATE 里没写表名的 SET 列要到读到各表结构后才能归属（resolveModified）。
	Modified []int
	// From 是快照 SELECT 的 FROM 片段：源码原文（含别名与 ON 条件）。
	// 不用 sqlparser 回写——回写会丢标识符引号。
	From string
	// SelectFrom 是**单表**语句（UPDATE t [AS] a SET / DELETE FROM t [AS] a）的快照 SELECT 要用的
	// FROM 片段：非空时是原文里的 `t [AS] a`，快照 SELECT 用 `SELECT \`a\`.\`col\` ... FROM t a WHERE ...`。
	// 为空表示按原样 `SELECT ... FROM <表全名>`（p.From 只给多表语句用）。
	SelectFrom string
	// SetColumns 是 UPDATE 的 SET 列（含表限定符）。
	SetColumns []setColumn
	// Dialect 是解析时用的方言：快照 SELECT 给列加表别名限定符时决定要不要重新加引号。
	Dialect Dialect
}

// parseChangeSQL 解析一条变更语句。
//
// dialect 可选（DialectMySQL 时 `#` 是注释）：用于从原文截取 WHERE / FROM 片段。
// 解析失败时返回 error，调用方据此判定「无法生成回滚」并拒绝提交：
// 语句本身在目标库可能是合法的，只是我们的解析器没覆盖到。
func parseChangeSQL(sql string, dialect ...Dialect) (*plan, error) {
	sql = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(sql), ";"))
	d := DialectGeneric
	if len(dialect) > 0 {
		d = dialect[0]
	}
	return parseChangeSQLStripped(sql, d, false)
}

// parseChangeSQLStripped 与 parseChangeSQL 相同，只是 stripped=true 表示 sql 已被
// withoutTargetModifiers 切掉过开头的修饰词（`DELETE LOW_PRIORITY QUICK IGNORE` 这类会切多趟）。
// 此时 sqlparser 给出的第一张表就是真表：parseUpdate 不能再把「长得像修饰词的表名」
// （`UPDATE IGNORE low_priority u` 切掉 IGNORE 后）当修饰词剥掉，PG 的 parsePGRef 也不再剥 ONLY。
func parseChangeSQLStripped(sql string, d Dialect, stripped bool) (*plan, error) {
	sql = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(sql), ";"))
	hashComment := d == DialectMySQL
	c := newClauses(sql, hashComment)
	// 没闭合的字符串 / 标识符 / 美元引用一律拒：要么语句没写完，要么遮罩对转义的理解与数据库不一致
	// （例如按 MySQL 规则把 PG 的 `'a\'` 当成没写完的串），后一种会让字面量后面的整段尾巴在遮罩里消失，
	// 分号、顶层逗号、改结构的动词全都看不见。
	if unclosedLiteral(sql, hashComment) {
		return nil, fmt.Errorf("语句里有没闭合的字符串 / 标识符（请检查引号是否成对、反斜杠转义是否按目标库的规则书写）：" +
			"平台无法确定字面量到哪里结束，不能提交")
	}

	// 结构变更先走自写解析：sqlparser 不认 `ALTER TABLE ... ADD COLUMN c INT`，
	// PostgreSQL 的建表语法也过不了；受支持的形态能推导回滚，其余按 DDL 拒绝。
	if p, ok := parseDDLText(sql, c, d); ok {
		return p, nil
	}

	stmt, err := sqlparser.Parse(sql)
	if err != nil {
		// sqlparser 不认 `UPDATE LOW_PRIORITY db.t` / `UPDATE ONLY public.cfg` / `DELETE FROM ONLY t`
		// 这类带修饰词的形态：把修饰词从原文里切掉再解析一次（片段位置全部相对切掉后的文本）。
		// 先于自写路径：`DELETE FROM ONLY t1, t2 USING t1 JOIN t2` 自写路径不支持 JOIN 清单，
		// 切掉 ONLY 后 sqlparser 本来就能解析；切掉后仍解析不了的会再进自写路径。
		if next, ok := withoutTargetModifiers(sql, hashComment, stripped); ok {
			return parseChangeSQLStripped(next, d, true)
		}
		// `DELETE FROM t d WHERE d.id = 1`：目标表起别名的单表删除，sqlparser 不认（见 parseDeleteOneTable）。
		// 先于下面的 PostgreSQL 路径：那条只认 FROM ... USING，到这里必然返回 (nil, nil)。
		if p, perr := parseDeleteOneTable(sql, c, stripped); p != nil || perr != nil {
			if p != nil {
				p.Dialect = d
			}
			return p, perr
		}
		// PostgreSQL 的 UPDATE ... FROM 不在 sqlparser 的语法里，自写解析（见 parsePostgresJoin）
		if p, perr := parsePostgresJoin(sql, c, stripped); p != nil || perr != nil {
			if p != nil {
				p.Dialect = d
			}
			return p, perr
		}
		return nil, fmt.Errorf("解析语句失败：%w", err)
	}

	p := &plan{}
	switch s := stmt.(type) {
	case *sqlparser.Update:
		p, err := parseUpdate(sql, s, c, stripped)
		if err != nil {
			return nil, err
		}
		p.Dialect = d
		return p, nil
	case *sqlparser.Delete:
		p, err := parseDelete(sql, s, c, stripped)
		if err != nil {
			return nil, err
		}
		p.Dialect = d
		return p, nil
	case *sqlparser.Insert:
		p.Action = actInsert
		ref, err := tableNameRef(s.Table)
		if err != nil {
			return nil, err
		}
		p.Table = ref
		if s.Action == sqlparser.ReplaceStr {
			// REPLACE 命中唯一键时先删旧行再插新行：被删的旧行平台没拍快照，按 INSERT 回滚只删得掉新行
			p.Why = "REPLACE INTO 命中唯一键时会删掉原有的行，平台没有这些行的快照，无法还原；请拆成 DELETE + INSERT 两条工单"
			return p, nil
		}
		if s.OnDup != nil {
			p.Why = "INSERT ... ON DUPLICATE KEY UPDATE 会改写已存在的行（无法预知哪些行命中了唯一键），" +
				"请拆成 INSERT + UPDATE 两条工单"
			return p, nil
		}
		// INSERT ... SELECT：影响的行由查询结果决定，执行前取不到。
		// 但执行后可以按「执行前记下的自增起点」把它插进去的行删掉，
		// 所以这里不再判为不可回滚（见 ExecuteChange 与 InsertRange）。
		for _, col := range s.Columns {
			p.Columns = append(p.Columns, col.String())
		}
		if p.Columns != nil && len(p.Columns) > 0 {
			if rows, ok := s.Rows.(sqlparser.Values); ok {
				for _, row := range rows {
					vals := make([]string, 0, len(row))
					for _, v := range row {
						vals = append(vals, sqlparser.String(v))
					}
					p.InsertValues = append(p.InsertValues, vals)
				}
			}
		}
	case *sqlparser.DDL:
		// 走到这里的是 RENAME / DROP INDEX / TRUNCATE 等：ALTER 与 CREATE 已由 sqlddl.go 处理，
		// 建表与新增字段之外的形态都推导不出回滚语句（原列类型、默认值、约束无法从语句反推，
		// 且 MySQL 的 DDL 会隐式提交、不可回退事务）。平台上每张工单都必须能回滚，
		// 所以这类语句在提交时就被拒绝，而不是留一张撤不回来的工单。
		p.DDL = true
		p.Why = "这类结构变更无法由平台生成可执行的回滚语句，不能提交为变更工单" +
			"（结构变更只支持 ALTER TABLE 新增列 / 索引 / 主键 / 唯一约束、CREATE TABLE 建表与 CREATE INDEX 建索引）；" +
			"其余请让 DBA 在目标库上执行并留存变更脚本"
	default:
		p.DDL = true
		p.Why = "这类语句无法由平台生成可执行的回滚语句，不能提交为变更工单"
	}
	return p, nil
}

// parseUpdate 解析单表与多表（JOIN / FROM）更新。
func parseUpdate(sql string, s *sqlparser.Update, c clauses, stripped bool) (*plan, error) {
	p := &plan{Action: actUpdate}
	tables, joined, err := collectTables(s.TableExprs)
	if err != nil {
		return nil, err
	}
	if !stripped {
		stripTargetModifier(tables, c.word(c.after("UPDATE")), c.hash, isUpdateModifier)
	}
	if p.Where, _, err = clauseSpans(sql, c); err != nil {
		return nil, err
	}
	var parts []string
	for _, e := range s.Exprs {
		name := e.Name.Name.String()
		p.Columns = append(p.Columns, name)
		p.SetColumns = append(p.SetColumns, setColumn{Qualifier: e.Name.Qualifier.Name.String(), Name: name})
		parts = append(parts, sqlparser.String(e.Expr))
	}
	// SET 片段取原文，不用 sqlparser 回写（见 rawSetItem）：回写会把 `d.username` 写成
	// 反引号包住的 d 加 .username（PG 执行报 column "d" does not exist），
	// 也会把双引号标识符写成字符串。按顶层逗号切出来的项与 s.Exprs 一一对应。
	setStart := skipSpaces(c.masked, c.after("SET"))
	setEnd := c.endBefore(setStart, "WHERE", "FROM", "ORDER", "LIMIT", "RETURNING")
	if items := splitTopLevel(sql[setStart:setEnd], ','); len(items) == len(parts) {
		for i, item := range items {
			if lhs, rhs := rawSetItem(item, c.hash); lhs != "" {
				parts[i] = lhs + " = " + rhs
			} else {
				parts[i] = strings.TrimSpace(item)
			}
		}
	}
	p.SetClause = strings.Join(parts, ", ")

	if !joined {
		// `UPDATE t AS a SET a.col = ... WHERE a.id = ...`：快照 SELECT 的列限定符要用 a，
		// 不能拼成 `a.col` 却 `FROM t`（那样 a 成了没定义的表）。别名原文一并从原文里读回来
		// ——sqlparser 丢了引号，缺了它列限定符会退化成表名，拼出 `test_db.id` 当列名（Error 1054）。
		p.Table, p.SelectFrom = updateTargetRef(c, tables[0])
		return p, nil
	}
	// 多表更新（MySQL 的 UPDATE ... JOIN）：JOIN 里每张被 SET 的表都要自己的快照。
	if s.Limit != nil || s.OrderBy != nil {
		return nil, fmt.Errorf("多表更新（UPDATE ... JOIN）不能带 ORDER BY / LIMIT（MySQL 本身也不允许），请去掉后提交")
	}
	setIdx := c.index("SET", 0)
	if setIdx < 0 {
		return nil, fmt.Errorf("无法定位 UPDATE 的 SET 子句，平台不能确定要改哪些表")
	}
	p.Joined = true
	p.Tables = tables
	fromStart := skipBlank(c.after("UPDATE"), c)
	if !stripped {
		// 切过一趟后 sqlparser 已成功，剩下的第一个词就是表（`UPDATE IGNORE low_priority u JOIN v`）
		fromStart = skipModifiers(fromStart, c, isUpdateModifier)
	}
	p.From = c.code(fromStart, setIdx)
	// 写了表名 / 别名的 SET 列在解析阶段就能归属；没写的等读到表结构再定（resolveModified）。
	for _, sc := range p.SetColumns {
		if sc.Qualifier == "" {
			continue
		}
		idx, ok := findTable(tables, sc.Qualifier)
		if !ok {
			return nil, fmt.Errorf("SET 里的 %s 不是参与 JOIN 的表名或别名，平台不能确定要改哪张表", sc.Qualifier)
		}
		if !containsInt(p.Modified, idx) {
			p.Modified = append(p.Modified, idx)
		}
	}
	return p, nil
}

// parseDelete 解析单表删除、带目标列表的删除与多表删除。
//
//	DELETE FROM t [WHERE ...]                         单表
//	DELETE t1, t2 FROM t1 JOIN t2 ON ... [WHERE ...]  MySQL：目标是 FROM 里表的引用
//	DELETE FROM t1, t2 USING t1 JOIN t2 [WHERE ...]   MySQL：目标是 USING 里表的引用
//	DELETE FROM t USING u, v [WHERE ...]              两种方言都有：目标独立于清单，只删 t
func parseDelete(sql string, s *sqlparser.Delete, c clauses, stripped bool) (*plan, error) {
	p := &plan{Action: actDelete}
	tables, joined, err := collectTables(s.TableExprs)
	if err != nil {
		return nil, err
	}
	// `DELETE LOW_PRIORITY FROM t`：sqlparser 把修饰词当成第一个目标。目标名能在 FROM 清单里按
	// 表名 / 别名对上的是真目标（`DELETE quick FROM quick u JOIN v`、`DELETE only, v FROM only u JOIN v`），不剥。
	// sqlparser 已把修饰词当目标吃掉，FROM 后不会再有修饰词，这里不要再剥 FROM 侧（否则双重剥）。
	if len(s.Targets) > 0 && isModifierFor(s.Targets[0].Name.String(), c.hash) && isModifierFor(c.word(c.after("DELETE")), c.hash) {
		name := s.Targets[0].Name.String()
		// findTable 先按别名、再按表名找
		if _, isTarget := findTable(tables, name); !isTarget {
			s.Targets = s.Targets[1:]
		}
	}
	if p.Where, p.OrderBy, err = clauseSpans(sql, c); err != nil {
		return nil, err
	}

	if len(s.Targets) > 0 {
		if s.Limit != nil {
			return nil, fmt.Errorf("多表删除不能带 LIMIT（MySQL 本身也不允许），请去掉后提交")
		}
		p.Joined = true
		if usingIdx := c.index("USING", 0); usingIdx >= 0 {
			usingStart := c.after("USING")
			// `DELETE FROM t USING ONLY u`：sqlparser 把 ONLY 当成表名、u 当成别名（同 FROM 后的修饰词），
			// 按原文核实后剥掉。FROM 的起点用 skipModifiers 在遮罩上定位（注释在遮罩里是空白），
			// 不能对 code() 的返回值按词长切：原文以注释开头时切掉的是注释的前几个字符，
			// 而 only.u 的 only 是库名不是修饰词，由 startsTableRef 守住不跳。
			fromStart := skipModifiers(usingStart, c, isUsingModifier)
			p.From = c.code(fromStart, c.end(fromStart))
			targetsText := strings.TrimSpace(sql[c.after("FROM"):usingIdx])
			if fromStart > usingStart {
				w := c.word(usingStart)
				for i := range tables {
					stripTargetModifier(tables[i:], w, c.hash, isUsingModifier)
				}
			}
			// 目标全在 USING 清单里 → MySQL 形态（目标是清单里表的引用，按别名匹配：
			// PostgreSQL 的 `DELETE FROM t USING t AS t2` 目标 t 不是清单里的任何别名）；
			// 否则只能是一个独立于清单的目标（PostgreSQL 形态，清单只是定位行的读表）
			allIn := true
			for _, tg := range s.Targets {
				_, ok := findAlias(tables, tg.Name.String())
				// MySQL 没有独立目标：`USING t1 x` 的目标 t1 按表名也能对上（同 parsePGDeleteUsing）
				if !ok && c.hash {
					_, ok = findTable(tables, tg.Name.String())
				}
				if !ok {
					allIn = false
				}
			}
			if !allIn {
				if len(s.Targets) != 1 {
					return nil, fmt.Errorf("DELETE 的目标表 %s 不在 USING 的表里，平台不能确定要删哪张表",
						strings.TrimSpace(targetsText))
				}
				// 切过一趟后剩下的 only 是表名，不能再剥（与 parsePGDeleteUsing 同一规则）
				target, err := parsePGRefOpt(targetsText, "DELETE 的目标表", !stripped)
				if err != nil {
					return nil, err
				}
				p.Tables = append([]tableRef{target}, tables...)
				p.Modified = []int{0}
				p.From = targetsText + ", " + p.From
				return p, nil
			}
		} else {
			fromStart := c.after("FROM")
			p.From = c.code(fromStart, c.end(fromStart))
		}
		p.Tables = tables
		for _, tg := range s.Targets {
			idx, ok := findTable(tables, tg.Name.String())
			if !ok {
				return nil, fmt.Errorf("DELETE 的目标表 %s 不在 FROM / USING 的表里，平台不能确定要删哪张表", tg.Name.String())
			}
			if !containsInt(p.Modified, idx) {
				p.Modified = append(p.Modified, idx)
			}
		}
		return p, nil
	}
	if joined {
		return nil, fmt.Errorf("多表删除必须写明要删的表（DELETE t1, t2 FROM t1 JOIN t2 ...），平台不能确定要删哪张表")
	}
	// `DELETE FROM t AS a WHERE a.id = 1`（MySQL、PostgreSQL 都允许）：目标表仍是 t，
	// 只是起了别名，快照 SELECT 得 `FROM t a`，WHERE 里 a.* 才解析得了。
	// 从原文重新解析（sqlparser 的 AST 里别名就在 Tables[0].Alias，但丢了引号，PG 下会拼错）。
	start := skipBlank(c.after("FROM"), c)
	if ref, raw, err := singleTableAlias(c.code(start, c.end(start)), !stripped); err != nil {
		return nil, err
	} else if raw != "" {
		tables[0] = ref
		p.SelectFrom = raw
	}
	p.Table = tables[0]
	// DELETE ... LIMIT n：只删 n 行，回滚也只还原这 n 行（见 DeletedRows）。
	if err := checkDeleteLimit(p, c); err != nil {
		return nil, err
	}
	return p, nil
}

// parseDeleteOneTable 解析 sqlparser 不认的**单表** DELETE 目标别名形态：
// `DELETE FROM t alias WHERE ...` / `DELETE FROM t AS alias WHERE ...`。
//
// MySQL 与 PostgreSQL 都允许（`DELETE FROM t d WHERE d.id = 1` 是最常见的写法），
// 但 tidb 的解析器在 FROM 后只接受一个表名，遇到别名报 `syntax error at position N near 'd'`。
// 目标表、WHERE、ORDER BY / LIMIT 都不变，只是 FROM 后多了别名：
// 表名取别名的原文（带引号的别名在 PG 里折不了大小写），快照 SELECT 用 `FROM t 别名`。
//
// 不是这个形态时返回 (nil, nil)，由调用方照旧走 PostgreSQL 的 UPDATE ... FROM / DELETE ... USING
// 或直接报解析失败。只认单表（FROM 段里没有逗号清单 / JOIN / 括号）：多表形态的目标不确定，
// 仍交给 sqlparser 路径（`DELETE d FROM t d JOIN u ...` 由它按别名归属目标）。
//
// stripped=true 表示已被 withoutTargetModifiers 切过修饰词（`DELETE FROM ONLY t d`）：
// PG 里 ONLY 只有一个，剩下的 only 是表名，不能再剥。
func parseDeleteOneTable(sql string, c clauses, stripped bool) (*plan, error) {
	fromIdx := c.index("FROM", 0)
	if fromIdx < 0 {
		return nil, nil
	}
	// DELETE ... FROM 之间只能是空白：写别的的是 MySQL 的 `DELETE t1, t2 FROM ...`，不归这里
	if strings.TrimSpace(c.masked[c.after("DELETE"):fromIdx]) != "" {
		return nil, nil
	}
	// `DELETE d FROM test_db d JOIN other o ...`（目标写在 FROM 前）也落到这里，但 singleTableAlias
	// 会因为 FROM 段里有 JOIN 而返回空，仍由 sqlparser 路径按多表删除处理（目标按别名归属）
	fromText := c.code(c.after("FROM"), c.end(fromIdx))
	ref, raw, err := singleTableAlias(fromText, !stripped)
	if err != nil || raw == "" {
		return nil, err
	}
	where, orderBy, err := clauseSpans(sql, c)
	if err != nil {
		return nil, err
	}
	p := &plan{Action: actDelete, Table: ref, SelectFrom: raw, Where: where, OrderBy: orderBy}
	if err := checkDeleteLimit(p, c); err != nil {
		return nil, err
	}
	return p, nil
}

// checkDeleteLimit 校验 DELETE ... LIMIT n（MySQL）：PG 没有这个语法，且快照必须按同样的
// 行数、同样的顺序取，「删哪 n 行」才确定。单表（含目标别名）的两条解析路径共用它。
func checkDeleteLimit(p *plan, c clauses) error {
	// DELETE ... LIMIT n：只删 n 行，回滚也只还原这 n 行（见 DeletedRows）。
	if c.index("LIMIT", 0) < 0 {
		return rejectTrailing(c)
	}
	if !c.hash {
		// PostgreSQL 的 DELETE 没有 LIMIT（要限行只能用 ctid 子查询），别等快照 SELECT 到库里报语法错
		return fmt.Errorf("PostgreSQL 不支持 DELETE ... LIMIT：平台无法按同样的行数取前 n 行做快照，请改成按主键条件删除")
	}
	if p.OrderBy == "" {
		return fmt.Errorf("DELETE ... LIMIT n 必须带 ORDER BY：没有顺序时删哪 n 行由数据库自己选，" +
			"平台取到的快照不保证就是被删的那几行；请加 ORDER BY（通常是主键）后提交")
	}
	// LIMIT 子句的起点用 c.index 拿（c.after 会先跳过空白，`LIMIT 10, 5` 的逗号就丢了）
	body := strings.TrimSpace(c.code(c.index("LIMIT", 0)+len("LIMIT"), len(c.sql)))
	w, _ := leadingWord(body)
	// `LIMIT m, n`：跳过的 m 行平台取不到（快照按前 n 行拍，删的却是第 m+1..m+n 行）
	if strings.HasPrefix(strings.TrimSpace(body[len(w):]), ",") || hasKeyword(" "+body, "OFFSET", true) {
		return fmt.Errorf("DELETE ... LIMIT 不支持 OFFSET（含 `LIMIT m, n` 写法）：平台只能按顺序取前 n 行做快照，" +
			"跳过的 m 行会让快照与实际删掉的行对不上；请把要跳过的行换进 WHERE 条件后分批提交")
	}
	// 占位符 / 表达式在执行前不知道取几行，快照没法按同样的行数截取；负数 MySQL 不接受，别留给数据库报错
	n, err := strconv.Atoi(w)
	if err != nil || n < 0 || len(strings.TrimSpace(body[len(w):])) > 0 {
		return fmt.Errorf("DELETE ... LIMIT 的行数必须是整数字面量（不支持占位符或表达式）：快照要按同样的行数取前 n 行")
	}
	p.DeletedRows = &n
	return nil
}

// singleTableAlias 解析 FROM 后面的**单个**表引用 `[ONLY] [库.]表 [AS] 别名`，
// 返回表引用、快照 SELECT 要用的 FROM 原文（`表 [AS] 别名`，不含 ONLY）、错误。
//
// 没有别名、FROM 是清单 / JOIN / 子查询时返回 ("", 空 raw, nil)：
// 说明这不是「单表 FROM + 别名」的形态，调用方不该接手。
func singleTableAlias(fromText string, drop bool) (tableRef, string, error) {
	fromText = strings.TrimSpace(fromText)
	if fromText == "" || strings.ContainsAny(fromText, "(),") || hasKeyword(fromText, "JOIN", false) {
		return tableRef{}, "", nil
	}
	body := fromText
	if drop {
		body = dropOnly(fromText)
	}
	ref, err := parsePGRefOpt(body, "DELETE 的目标表", false)
	if err != nil {
		// 带别名的写法解析不了（子查询、多余符号）就交给调用方报原始错；
		// 别名解析成功但后面还有别的词，说明不是单表形态，也原样返回
		return tableRef{}, "", nil
	}
	// 没写别名时 parsePGRefOpt 让 Alias / RawAlias / RawTable 都是表名原文；写了别名才是别的写法
	if ref.RawAlias == ref.RawTable {
		return tableRef{}, "", nil
	}
	return ref, body, nil
}

// targetStart 返回 kw（UPDATE / DELETE）之后目标表的起点：关键字本身的下标 + 词长
// （`after` 在关键字后跟空白时会先跳空白，拿不到紧接着的 `AS` / 表名）。
func targetStart(c clauses, kw string) int {
	i := c.index(kw, 0)
	if i < 0 {
		return -1
	}
	return i + len(kw)
}

// rawSetItem 把一个 SET 项拆成「等号左边的原文」与「等号右边的原文」。
//
// 为什么要原文：sqlparser 回写会把表别名当成列名、再按 MySQL 规则加反引号
// （`d.username` → 反引号 d 反引号 . username），PostgreSQL 的报错原文就是
// `column "d" of relation "app_user" does not exist`——`d` 被当成带引号的列名，别名没了。
// 同时回写会把双引号标识符写成 SQL 字符串（`"UserName"` → 反引号包住的字符串）。SET 片段只用于展示，
// 但展示的必须是用户写的那句。
//
// item 是**按顶层逗号切好的**一段（splitTopLevel）：`a = concat(',', 'x')` 里的逗号
// 在截取表达式时不能再切一次，否则右边的片段会被截断。
func rawSetItem(item string, hash bool) (lhs, rhs string) {
	m := maskLiterals(item, hash)
	eq := strings.IndexByte(m, '=')
	if eq < 0 {
		return "", ""
	}
	// `a := 1` 是语法错（PL/pgSQL 的写法），截到冒号前只是为了比对能对上
	if eq > 0 && m[eq-1] == ':' {
		eq--
	}
	return strings.TrimSpace(item[:eq]), strings.TrimSpace(item[eq+1:])
}

// updateTargetRaw 取单表 UPDATE 目标 `[ONLY] [库.]表 [AS] 别名` 的原文（含别名部分）。
//
// 只截到下一个子句（SET / WHERE / …）为止，`AS` 与别名都留在原文里：
// `UPDATE test_db AS d SET …` 得到 `test_db AS d`，MySQL 与 PostgreSQL 都接受这种 FROM。
//
// 这里刻意**不**按 `AS` 再截一刀：`AS` 之后就是别名，截掉别名等于把目标段退化成表名，
// 而快照 SELECT 的列限定符取的是别名——两者一错位，拼出来的就是
// `SELECT \`test_db\`.\`id\` … FROM test_db`（test_db 被当成列名，Error 1054）。
func updateTargetRaw(c clauses) string {
	start := targetStart(c, "UPDATE")
	if start < 0 {
		return ""
	}
	end := c.endBefore(start, "SET", "WHERE", "FROM", "ORDER", "LIMIT", "RETURNING")
	return c.code(start, end)
}

// updateTargetRef 返回单表 UPDATE 的目标：表引用（别名按原文补齐）+ 快照 SELECT 的 FROM 原文。
//
// sqlparser 解析单表 UPDATE 时**丢掉了标识符的引号与别名原文**（`UPDATE test_db AS d` 给的是
// 表 test_db、别名 d，RawAlias 为空）。缺了别名原文，snapshotSelectAliased 只能拿表名加引号
// 当列限定符，拼出 `SELECT \`test_db\`.\`id\` … FROM test_db AS d`——test_db 被当成列名，
// 目标库直接报 Error 1054 Unknown column。所以别名原文必须从原文里读回来。
//
// 没写别名时 RawAlias 保持为空、SelectFrom 返回空串（快照按表全名取，不需要原文）。
func updateTargetRef(c clauses, ref tableRef) (tableRef, string) {
	raw := updateTargetRaw(c)
	if ref.Alias == "" || strings.EqualFold(ref.Alias, ref.Table) {
		// 没写别名（sqlparser 对没别名的表把 Alias 填成表名）：快照按表全名取，
		// 别名原文也不需要——snapshotSelect 用的是严格限定名。
		return ref, ""
	}
	if ref.RawAlias == "" {
		ref.RawAlias = trailingQualifier(raw)
	}
	return ref, raw
}

// trailingQualifier 取 `[库.]表 [AS] 别名` 原文里**别名**那一段的原文（裸词或反引号 / 双引号
// 包住的名字），没有别名时返回空串。
//
// 只按原文形态取，不按语义：sqlparser 的 AST 里别名已经丢了引号，而 MySQL 允许表名与别名
// 只差引号（`UPDATE test_db d`：表 test_db、别名 d），PG 里 `AS "X"` 与 `AS X` 也不是一回事，
// 重新加引号会拼出另一个名字。所以别名只能从原文里读出来。
//
// 别名允许大写（`shop.cfg AS C`），所以不能用 isPlainIdent 判——那个函数要求全小写，
// 它只用于「PG 裸标识符能不能直接当限定符」的场合。
func trailingQualifier(t string) string {
	t = strings.TrimSpace(t)
	// 末尾可能是带引号的名字（内部允许空格，如 `"my alias"`），从后往前找
	if i := lastTokenStart(t); i >= 0 {
		return t[i:]
	}
	return ""
}

// lastTokenStart 返回 t 里最后一个「标识符或带引号的标识符」的起点；没有返回 -1。
func lastTokenStart(t string) int {
	i := len(t)
	for i > 0 && (t[i-1] == ' ' || t[i-1] == '\t' || t[i-1] == '\n' || t[i-1] == '\r') {
		i--
	}
	if i == 0 {
		return -1
	}
	q := t[i-1]
	if q != '`' && q != '"' {
		// 裸词：吃到上一个非标识符字符为止（别名允许大写、数字、$、_）
		j := i
		for j > 0 && isIdentByte(t[j-1]) {
			j--
		}
		if j == i || (t[j] >= '0' && t[j] <= '9') {
			return -1
		}
		return j
	}
	// 带引号：从末尾往回找配对的开引号（双写引号是转义）
	for j := i - 2; j >= 0; j-- {
		if t[j] == q {
			if j > 0 && t[j-1] == q {
				j--
				continue
			}
			return j
		}
	}
	return -1
}

// findAlias 只按别名找表（不回退到表名）。
func findAlias(tables []tableRef, name string) (int, bool) {
	for i, t := range tables {
		if strings.EqualFold(t.Alias, name) {
			return i, true
		}
	}
	return 0, false
}

// updateModifiers 是 UPDATE / DELETE 目标表前可带的修饰词。
//
// sqlparser 不认它们，而是把它们当成**表名**、把真正的表名当成别名：
// `UPDATE LOW_PRIORITY cfg SET ...` → 表 low_priority 别名 cfg；
// `UPDATE LOW_PRIORITY t1 JOIN t2 ...` → 第一张表 low_priority 别名 t1。
// 不剥掉的话读结构会去找 only / low_priority 这张不存在的表。
var updateModifiers = map[string]bool{"only": true, "low_priority": true, "ignore": true, "quick": true}

func isModifier(word string) bool {
	return updateModifiers[strings.ToLower(word)]
}

// isModifierFor 按方言收紧 isModifier：PostgreSQL 的目标表前只有 ONLY 一个修饰词，
// LOW_PRIORITY / IGNORE / QUICK 在 PG 里只是普通表名；MySQL 则没有 ONLY（only 可裸做表名）。
// 剥修饰词的地方必须用它——否则 `UPDATE ONLY quick u SET ...`（表 quick 起裸别名 u）会把 quick
// 当第二个修饰词剥掉，MySQL 的 `UPDATE only u SET ...` 会把表 only 剥成表 u，快照落到另一张表上；
// 而 `UPDATE IGNORE QUICK LOW_PRIORITY t1 JOIN t2` 与它们在语法上无法区分，只能按方言判。
// 不带方言的 isModifier 只用于 sqlparser 已经成功解析出「表 low_priority 别名 cfg」的形态核对。
func isModifierFor(word string, hash bool) bool {
	if !isModifier(word) {
		return false
	}
	only := strings.EqualFold(word, "only")
	return only != hash
}

// isUsingModifier 是 DELETE ... USING 清单的表前可带的修饰词：只有 PG 的 ONLY。
// MySQL 的 USING 清单不带任何修饰词，quick / low_priority 在这里是真表名。
func isUsingModifier(word string, hash bool) bool {
	return !hash && strings.EqualFold(word, "only")
}

// isUpdateModifier 是 UPDATE 目标表前可带的修饰词：MySQL 只有 LOW_PRIORITY / IGNORE
// （QUICK 只在 DELETE / LOAD DATA 里有，`UPDATE QUICK t SET` 是更新表 quick）；PG 只有 ONLY。
// DELETE / USING 侧用 isModifierFor。
func isUpdateModifier(word string, hash bool) bool {
	if !hash {
		return strings.EqualFold(word, "only")
	}
	return isModifierFor(word, hash) && !strings.EqualFold(word, "quick")
}

// stripTargetModifier 把目标表前的修饰词剥掉：表名取回别名、别名 = 表名（与 collectTableExpr
// 对没别名的表的默认一致，语句里本来就没起别名）。
//
// rawWord 是原文里 UPDATE 之后那个**代码部分**的词（clauses.word）：被反引号 / 双引号包住的
// 真表名在遮罩里是空白、取不出来，所以 UPDATE `low_priority` lp（反引号包住的真表名）不会被误剥——
// 只看 sqlparser 给的表名会把这种真叫修饰词的表当成修饰词。
// 真正叫 only 的表没起别名时 Table == Alias，剥离是空操作，结果不变。
// 修饰词按方言与语句判（isMod）：MySQL 没有 ONLY、UPDATE 没有 QUICK，表叫 only / quick 起别名 u 时不能剥成表 u。
func stripTargetModifier(tables []tableRef, rawWord string, hash bool, isMod func(string, bool) bool) {
	if len(tables) == 0 {
		return
	}
	t := &tables[0]
	if t.Database == "" && t.Alias != "" && isMod(t.Table, hash) && isMod(rawWord, hash) {
		t.Table, t.RawAlias = t.Alias, ""
	}
}

// withoutTargetModifiers 把 UPDATE / DELETE（及其 FROM）之后的第一个修饰词从原文里切掉，
// 返回切掉后的语句；没有修饰词时返回 ("", false)。
//
// 只在 sqlparser 解析失败时兜底（`UPDATE LOW_PRIORITY db.t` / `UPDATE ONLY public.cfg` /
// `DELETE FROM ONLY t` / `DELETE LOW_PRIORITY FROM t`）。按遮罩取词：引号包住的真表名取不出词，
// 不会被切。每趟只切第一处，多修饰词叠加靠递归多趟（`DELETE LOW_PRIORITY QUICK IGNORE` 切三趟）。
//
// PostgreSQL 的 UPDATE / DELETE 只有 ONLY 一个修饰词，切过一趟后不再切：剩下的 only 是表名
// （`DELETE FROM ONLY only u USING v`、`UPDATE ONLY quick u SET ...`）。MySQL 切过一趟后还可能要切
// 排在其后的修饰词，sqlparser 不认 `UPDATE IGNORE t`、`DELETE IGNORE FROM t`；
// 此时首词若非保留字（low_priority / quick），sqlparser 要么已能把它当表名 / 修饰词解析、根本到不了这里，
// 要么语句本身非法（`UPDATE LOW_PRIORITY ignore u`：ignore 是保留字不可能是表名，只能是修饰词、u 才是表），
// 不会把合法语句的真表名切掉。
func withoutTargetModifiers(sql string, hashComment, stripped bool) (string, bool) {
	if stripped && !hashComment {
		return "", false
	}
	c := newClauses(sql, hashComment)
	isMod := isModifierFor
	var pos []int
	switch strings.ToUpper(c.word(0)) {
	case "UPDATE":
		isMod = isUpdateModifier
		pos = []int{c.after("UPDATE")}
	case "DELETE":
		pos = []int{c.after("DELETE")}
		if i := c.index("FROM", 0); i >= 0 && !hashComment {
			// 修饰词只出现在 MySQL DELETE 的 FROM 之前；FROM 之后的只有 PG 的 ONLY（`DELETE FROM ONLY t`）
			pos = append(pos, c.after("FROM"))
		}
	default:
		return "", false
	}
	for _, p := range pos {
		w := c.word(p)
		if !isMod(w, c.hash) {
			continue
		}
		start := skipSpaces(c.masked, p)
		end := start + len(w)
		if !strings.EqualFold(sql[start:end], w) || !startsTableRef(c, end) {
			continue
		}
		return sql[:start] + sql[end:], true
	}
	return "", false
}

// skipModifiers 跳过 i 处开始的 UPDATE 修饰词（LOW_PRIORITY / IGNORE / ONLY），返回表名起点。
// i 与返回值都是原文下标（遮罩与原文等长，两边的下标通用）。
// isMod 按方言与语句判这个词是不是修饰词（UPDATE 用 isUpdateModifier，DELETE 目标用 isModifierFor，
// USING 清单用 isUsingModifier）。跳过的词记在 skipped 里：同一个词不剥第二次。
func skipModifiers(i int, c clauses, isMod func(string, bool) bool) int {
	var skipped []string
	for {
		if i >= len(c.sql) || c.sql[i] == '`' || c.sql[i] == '"' {
			// 带引号的表名不可能是修饰词。必须在跳遮罩空白之前判：
			// 遮罩把引号里的内容也抹成了空白，`"Orders" as o` 会被跳到 as 上。
			return i
		}
		// 跳过空白与注释：skipBlank 在原文上逐字符走、注释按原文跳到结束——不能 skipSpaces 遮罩，
		// 引号包住的表名在遮罩里也是空白，会被整个跳过去
		i = skipBlank(i, c)
		w := c.word(i)
		if w == "" || !isMod(w, c.hash) || !startsTableRef(c, i+len(w)) || containsFold(skipped, w) ||
			(c.hash && strings.EqualFold(w, "low_priority") && len(skipped) > 0) {
			// 同一个修饰词不会出现两次、MySQL 的 LOW_PRIORITY 只能排在最前：
			// `IGNORE low_priority u` / `LOW_PRIORITY IGNORE low_priority u` 里的 low_priority 是表名
			return i
		}
		skipped = append(skipped, w)
		i += len(w)
	}
}

// clauseWord 是修饰词后面若出现就说明它不是修饰词、而是真叫 quick / low_priority 的表名的关键字。
// 不能含 from / using：`DELETE LOW_PRIORITY QUICK IGNORE FROM quick` 要靠它们逐层剥掉修饰词。
var clauseWord = map[string]bool{
	"set": true, "where": true, "order": true, "limit": true, "returning": true,
	"on": true, "join": true, "as": true,
}

// startsTableRef 判断 i 处（跳过空白后）是不是一个表引用的开头：裸标识符或引号包住的标识符。
// 不是（`only.t` 的点号、语句结束、子句关键字）说明前面的词不是修饰词而是库名 / 表名。
func startsTableRef(c clauses, i int) bool {
	for i < len(c.sql) {
		ch := c.sql[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			i++
		// 遮罩里是空白而原文不是：要么是注释（跳过），要么是引号包住的标识符 / 字符串（看第一个字符）
		case c.masked[i] == ' ' && (ch == '/' || ch == '-' || ch == '#'):
			i = skipSpaces(c.masked, i)
		case c.masked[i] == ' ' && (ch == '"' || ch == '`'):
			return true
		default:
			if !isIdentByte(ch) {
				return false
			}
			// 子句关键字（`USING ONLY quick WHERE ...` 的 quick 是表名）：按裸词看它是不是
			w := c.word(i)
			return w == "" || !clauseWord[strings.ToLower(w)]
		}
	}
	return false
}

// collectTables 展开 UPDATE / DELETE 的表表达式：每张表（含别名）与「是否多表」。
//
// 只认能按原文重放的形态：具名表、JOIN ... ON、括号。子查询、JOIN ... USING 都拒绝——
// 快照 SELECT 要原样带上整段 FROM，子查询会随数据变化重新求值，USING 需要平台自己
// 拼等值条件（拼错就是漏行），不如让人改成 ON。
func collectTables(exprs sqlparser.TableExprs) ([]tableRef, bool, error) {
	var out []tableRef
	for _, te := range exprs {
		if err := collectTableExpr(te, &out); err != nil {
			return nil, false, err
		}
	}
	return out, len(out) > 1, nil
}

func collectTableExpr(te sqlparser.TableExpr, out *[]tableRef) error {
	switch t := te.(type) {
	case *sqlparser.AliasedTableExpr:
		if _, ok := t.Expr.(*sqlparser.Subquery); ok {
			return fmt.Errorf("JOIN / FROM 里含子查询：子查询会随数据变化重新求值，执行前取不到准确的行；" +
				"请先把子查询结果落成临时表，或拆成多条单表语句")
		}
		ref, err := tableNameRef(t.Expr)
		if err != nil {
			return err
		}
		if alias := t.As.String(); alias != "" {
			ref.Alias = alias
		} else {
			ref.Alias = ref.Table
		}
		*out = append(*out, ref)
	case *sqlparser.JoinTableExpr:
		if t.Condition.Using != nil {
			return fmt.Errorf("JOIN ... USING 请改成 ON 等值条件：平台按原文重放 JOIN 来取快照，USING 需要自己拼等值条件，拼错会漏行")
		}
		if t.Condition.On != nil && hasKeyword(sqlparser.String(t.Condition.On), "SELECT", false) {
			return fmt.Errorf("JOIN 的 ON 条件含子查询：子查询会随数据变化重新求值，执行前取不到准确的行")
		}
		if err := collectTableExpr(t.LeftExpr, out); err != nil {
			return err
		}
		return collectTableExpr(t.RightExpr, out)
	case *sqlparser.ParenTableExpr:
		for _, e := range t.Exprs {
			if err := collectTableExpr(e, out); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("无法识别语句里的目标表，平台不能确定回滚范围")
	}
	return nil
}

func tableNameRef(node sqlparser.SimpleTableExpr) (tableRef, error) {
	name, ok := node.(sqlparser.TableName)
	if !ok {
		return tableRef{}, fmt.Errorf("无法识别语句里的目标表，平台不能确定回滚范围")
	}
	out := tableRef{Table: name.Name.String()}
	if !name.Qualifier.IsEmpty() {
		out.Database = name.Qualifier.String()
	}
	return out, nil
}

// findTable 按别名（优先）或表名找表，不区分大小写。
func findTable(tables []tableRef, name string) (int, bool) {
	for i, t := range tables {
		if strings.EqualFold(t.Alias, name) {
			return i, true
		}
	}
	for i, t := range tables {
		if strings.EqualFold(t.Table, name) {
			return i, true
		}
	}
	return 0, false
}

func containsInt(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// clauseSpans 从原文截取 WHERE 与 ORDER BY 片段（含关键字，不含 LIMIT）。
//
// 不用 sqlparser 回写：回写会去掉标识符引号（`order` 这类列名直接变成语法错），
// 还把 PostgreSQL 的 `#` 当注释——`WHERE data #> '{a}' = '1'` 会被静默截成 `WHERE data`，
// 截窄了的快照会让回滚漏行。
//
// 片段由 clauses.code 截取：尾部的行注释被剥掉——`WHERE a = 1 -- x` 换行被去空白后
// 再拼 LIMIT，LIMIT 会被注释吞掉，快照取到全部行、回滚把没删的行也插回去。
//
// DELETE ... LIMIT n 必须带 ORDER BY（parseDelete 校验）：没有顺序时删哪 n 行由数据库自己选，
// 快照取到的前 n 行不保证就是被删的那 n 行。
func clauseSpans(sql string, c clauses) (where, orderBy string, err error) {
	if r := c.index("RETURNING", 0); r >= 0 {
		return "", "", fmt.Errorf("RETURNING 不是变更工单支持的语法，请去掉后提交")
	}
	// 边界不能包含 WHERE：WHERE 片段要从它自己开始，到 ORDER BY / LIMIT 为止；
	// ORDER BY 片段从自己开始，到 LIMIT 为止（RETURNING 上面已拒绝）
	end := c.endBefore(0, "ORDER", "LIMIT")
	if o := c.index("ORDER", 0); o >= 0 {
		orderBy = c.code(o, c.endBefore(o, "LIMIT"))
		end = o
	}
	if i := c.index("WHERE", 0); i >= 0 {
		where = c.code(i, end)
	}
	return where, orderBy, nil
}

// ---------------------------------------------------------------------------
// 原文里的顶层关键字
// ---------------------------------------------------------------------------

// clauses 在一条语句里找**顶层**（括号外、代码部分）的关键字。
//
// 基于 maskLiterals 的等长遮罩：字符串、注释里的关键字不算，括号只数代码部分的。
type clauses struct {
	sql    string
	masked string
	hash   bool
}

func newClauses(sql string, hashComment bool) clauses {
	return clauses{sql: sql, masked: maskLiterals(sql, hashComment), hash: hashComment}
}

// code 返回 sql[from:to] 去掉首尾空白**与尾部注释**后的片段。
//
// 行注释到行尾为止：片段末尾若是 `-- x`，TrimSpace 又吃掉了换行，后面拼 LIMIT / WHERE
// 就被注释吞掉。靠 maskComments 找最后一个代码字符——不能用 maskLiterals，
// 它把字符串字面量也抹成空白，`WHERE a = 'x'` 的 `'x'` 会被切掉。
func (c clauses) code(from, to int) string {
	m := maskComments(c.sql, c.hash)
	for to > from {
		switch m[to-1] {
		case ' ', '\t', '\n', '\r', commentByte:
			to--
			continue
		}
		break
	}
	if to < from {
		to = from
	}
	return strings.TrimSpace(c.sql[from:to])
}

// index 返回 kw 第一次出现的下标（整词匹配），不存在返回 -1；只看 from 之后。
// 括号里的不算：EXTRACT(x FROM y)、子查询里的 WHERE 都是别人的。
func (c clauses) index(kw string, from int) int {
	m := c.masked
	for i := from; i < len(m); {
		switch m[i] {
		case '(':
			depth := 0
			for ; i < len(m); i++ {
				if m[i] == '(' {
					depth++
				} else if m[i] == ')' {
					depth--
					if depth == 0 {
						i++
						break
					}
				}
			}
			continue
		case ')':
			i++
			continue
		}
		if isIdentByte(m[i]) {
			if (i == 0 || !isIdentByte(m[i-1])) && i+len(kw) <= len(m) &&
				strings.EqualFold(m[i:i+len(kw)], kw) &&
				(i+len(kw) == len(m) || !isIdentByte(m[i+len(kw)])) {
				return i
			}
			for i < len(m) && isIdentByte(m[i]) {
				i++
			}
			continue
		}
		i++
	}
	return -1
}

// after 返回 kw 之后的起始下标（跳过关键字本身与空白）。kw 必须存在。
func (c clauses) after(kw string) int {
	i := c.index(kw, 0)
	return skipSpaces(c.sql, i+len(kw))
}

// end 返回 from 之后第一个 ORDER BY / LIMIT / RETURNING / WHERE 之前的下标，
// 都没有就到语句末尾。用于截 FROM / USING 清单。
func (c clauses) end(from int) int {
	return c.endBefore(from, "ORDER", "LIMIT", "RETURNING", "WHERE")
}

// endBefore 返回 from 之后第一个出现的 kw（任一）之前的下标，都没有就到语句末尾。
func (c clauses) endBefore(from int, kws ...string) int {
	end := len(c.sql)
	for _, kw := range kws {
		if i := c.index(kw, from); i >= 0 && i < end {
			end = i
		}
	}
	return end
}

// word 返回 from 处的那个单词（遮罩后的代码部分，可能为空）。
func (c clauses) word(from int) string {
	i := skipSpaces(c.masked, from)
	j := i
	for j < len(c.masked) && isIdentByte(c.masked[j]) {
		j++
	}
	return c.masked[i:j]
}

func isIdentByte(b byte) bool {
	return b == '_' || b == '$' || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// skipBlank 从 i 起跳过空白与注释，停在下一个代码字符上。
//
// 不能用 skipSpaces(遮罩)：遮罩把引号包住的标识符 / 字符串也抹成了空白，会整个跳过去。
// 这里在原文上逐字符走：空白跳；遮罩是空白而原文是注释开头（`/*`、`--`、`#`，是否算注释
// 由 maskSQL 按方言判过）就按原文跳到注释结束；引号是代码字符，停下。
func skipBlank(i int, c clauses) int {
	for i < len(c.sql) {
		ch := c.sql[i]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			i++
			continue
		}
		if c.masked[i] != ' ' {
			return i
		}
		switch {
		case ch == '/' && i+1 < len(c.sql) && c.sql[i+1] == '*':
			end := strings.Index(c.sql[i+2:], "*/")
			if end < 0 {
				return len(c.sql)
			}
			i += end + 4
		case ch == '-' || ch == '#':
			end := strings.IndexByte(c.sql[i:], '\n')
			if end < 0 {
				return len(c.sql)
			}
			i += end
		default:
			return i
		}
	}
	return i
}

func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

// leadingWord 返回 s 开头（跳过空白）的裸词与它之后的下标；开头不是裸词时返回 ""。
func leadingWord(s string) (string, int) {
	i := skipSpaces(s, 0)
	j := i
	for j < len(s) && isIdentByte(s[j]) {
		j++
	}
	if j == i {
		return "", 0
	}
	return s[i:j], j
}

// dropOnly 剥掉表引用开头的 ONLY（不包含继承子表），其余原样返回。
func dropOnly(s string) string {
	w, next := leadingWord(s)
	if !strings.EqualFold(w, "only") {
		return s
	}
	rest := strings.TrimSpace(s[next:])
	// ONLY 后面必须紧跟另一个标识符才是修饰词：`only.t` 的 only 是库名、
	// `only SET ...` 的 only 是表名（PG 里 ONLY 是保留字，裸写就是修饰词，但 sqlparser
	// 已经把它当表名解析成功的形态会走到这里）。
	w2, _ := leadingWord(rest)
	if w2 == "" {
		if rest == "" || rest[0] != '"' {
			return s
		}
	} else {
		switch strings.ToLower(w2) {
		case "set", "where", "using", "from":
			return s
		}
	}
	return rest
}

// orderByColumns 取 ORDER BY 片段里的列名（去掉 ASC / DESC 与引号）；出现表达式 / 位置下标时
// 该项原样返回（调用方与主键列比较时不相等即拒绝）。
//
// DELETE ... LIMIT n 用它要求 ORDER BY 只能是主键列：按非唯一列排序时，取值相同的行谁在前
// 由数据库决定，快照取到的前 n 行不保证就是被删的那 n 行。
func orderByColumns(orderBy string) []string {
	body := orderBy
	if w, next := leadingWord(orderBy); strings.EqualFold(w, "order") {
		body = orderBy[next:]
	}
	if w, next := leadingWord(body); strings.EqualFold(w, "by") {
		body = body[next:]
	}
	var out []string
	for _, part := range splitTopLevel(body, ',') {
		name := strings.TrimSpace(part)
		// 去掉尾部的 ASC / DESC（整词）。PG 的 NULLS FIRST / LAST 不在这里剥：
		// sqlparser 根本不认它，带它的语句走不到这里（PG 也不支持 DELETE ... LIMIT）
		if i := strings.LastIndexAny(name, " \t\n\r"); i > 0 {
			if tail := name[i+1:]; strings.EqualFold(tail, "ASC") || strings.EqualFold(tail, "DESC") {
				name = strings.TrimSpace(name[:i])
			}
		}
		// 先剥限定符（限定符与列名之间的空白也算合法写法）。带其他空白的（COLLATE x、COALESCE(..)、
		// 裸 LAST、带空格的引号列名）是表达式或非法排序项：原样保留，与主键列比较时不相等即拒绝，
		// 错误里也能看到用户写的原文
		if compact := trimDotSpaces(name); compact != "" {
			out = append(out, trimQualifier(compact))
		} else {
			out = append(out, name)
		}
	}
	return out
}

// trimDotSpaces 去掉限定符点号两侧的空白（`t . id` → `t.id`）；引号包住的内容不动。
// 还有别的空白（表达式 / 带空格的列名）时返回空串，表示不是「限定符.列名」的写法。
func trimDotSpaces(s string) string {
	var b strings.Builder
	inQuote := byte(0)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '`' || ch == '"' {
			if inQuote == ch && i+1 < len(s) && s[i+1] == ch {
				b.WriteByte(ch)
				i++
				b.WriteByte(ch)
				continue
			}
			if inQuote == 0 {
				inQuote = ch
			} else if inQuote == ch {
				inQuote = 0
			}
			b.WriteByte(ch)
			continue
		}
		if inQuote != 0 || !isSpaceByte(ch) {
			b.WriteByte(ch)
			continue
		}
		// 空白：只有紧邻点号（前一个非空白字符是 '.'，或后一个非空白字符是 '.'）才丢掉
		prevDot := b.Len() > 0 && b.String()[b.Len()-1] == '.'
		nextDot := false
		for j := i + 1; j < len(s); j++ {
			if isSpaceByte(s[j]) {
				continue
			}
			nextDot = s[j] == '.'
			break
		}
		if !prevDot && !nextDot {
			return ""
		}
	}
	return b.String()
}

// trimQualifier 去掉列名的表 / 库限定符，只留最后一段并剥引号：
// t.id、t.id（反引号或双引号包住的 t 与 id）、db.t.id 都得到 id。
//
// 引号包住的整段是一个标识符，里面的点号不是分隔符（"a.b" 原样是列名 a.b）。
// 引号里出现 SQL 注释符（--）之类的字符也无妨：ORDER BY 在 clauseSpans 里已剥掉注释。
func trimQualifier(name string) string {
	var (
		segs []string
		cur  strings.Builder
	)
	for i := 0; i < len(name); {
		switch ch := name[i]; ch {
		case '.':
			segs = append(segs, strings.TrimSpace(cur.String()))
			cur.Reset()
			i++
		case ' ', '\t', '\n', '\r':
			// 限定符与点号之间的空白（`t . id`）直接忽略
			i++
		case '"', '`':
			i++
			for i < len(name) {
				if name[i] == ch {
					// 成对的闭合引号是转义（"" → "），不是结束
					if i+1 < len(name) && name[i+1] == ch {
						cur.WriteByte(ch)
						i += 2
						continue
					}
					i++
					break
				}
				cur.WriteByte(name[i])
				i++
			}
		default:
			cur.WriteByte(ch)
			i++
		}
	}
	segs = append(segs, strings.TrimSpace(cur.String()))
	return segs[len(segs)-1]
}

// sameColumnSet 不区分大小写地比较两组列名是否完全一致（不计顺序）。
func sameColumnSet(a, b []string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	used := make([]bool, len(b))
	for _, x := range a {
		found := false
		for i, y := range b {
			if !used[i] && strings.EqualFold(x, y) {
				used[i], found = true, true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// hasKeyword 判断 sql 的代码部分是否出现整词 kw（字符串 / 注释里的不算，括号里的算）。
//
// 不能用 Contains(upper, "SELECT")：列名 selected_at、值 'SELECT' 都会被当成子查询拒掉。
func hasKeyword(sql, kw string, hashComment bool) bool {
	m := maskLiterals(sql, hashComment)
	for i := 0; i+len(kw) <= len(m); i++ {
		if !isIdentByte(m[i]) {
			continue
		}
		if strings.EqualFold(m[i:i+len(kw)], kw) && (i+len(kw) == len(m) || !isIdentByte(m[i+len(kw)])) {
			return true
		}
		for i < len(m) && isIdentByte(m[i]) {
			i++
		}
	}
	return false
}

// isPlainIdent 判断 s 是不是「不加引号也不会变成另一个名字」的标识符：
// 小写字母或下划线开头的 ASCII 裸词（PostgreSQL 把裸标识符折成小写，
// 这类不加引号与加引号等价；带大写或特殊字符的必须加引号）。
func isPlainIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == '_' || (b >= 'a' && b <= 'z') || (i > 0 && b >= '0' && b <= '9') {
			continue
		}
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// PostgreSQL：UPDATE ... FROM / DELETE ... USING（sqlparser 解析不了的形态）
// ---------------------------------------------------------------------------

// parsePostgresJoin 解析 PostgreSQL 的 UPDATE t SET ... FROM u, v WHERE ... 与
// DELETE FROM t USING u, v WHERE ...。不是这两种形态时返回 (nil, nil)。
//
// 只在 sqlparser 解析失败时兜底：它不认 `UPDATE ... FROM`，而 `DELETE FROM t USING u`
// 会被它当成 MySQL 的「从 u 里删」——好在那一形态 sqlparser 能解析，由 parseDelete 按
// 原文处理；这里接的是带别名等它解析不了的情形。
//
// PostgreSQL 一条语句只改一张表：UPDATE 的目标 / DELETE 的 FROM 后面那张，
// FROM / USING 清单只是用来定位行的「读表」。快照 SELECT 因此是
// `SELECT t.* FROM t, u, v WHERE ...`。
//
// 清单只认逗号分隔的具名表（可带别名）：带 JOIN / 子查询的请用户写成 WHERE 条件。
func parsePostgresJoin(sql string, c clauses, stripped bool) (*plan, error) {
	switch strings.ToUpper(c.word(0)) {
	case "UPDATE":
		return parsePGUpdateFrom(sql, c, stripped)
	case "DELETE":
		return parsePGDeleteUsing(sql, c, stripped)
	}
	return nil, nil
}

// rejectTrailing 拒绝 UPDATE / DELETE 之后的 ORDER BY / LIMIT / RETURNING：
// PostgreSQL 的 UPDATE / DELETE 没有 ORDER BY / LIMIT，RETURNING 与回滚无关且会被截进片段。
func rejectTrailing(c clauses) error {
	for _, kw := range []string{"ORDER", "LIMIT", "RETURNING"} {
		if c.index(kw, 0) >= 0 {
			return fmt.Errorf("%s 语句不能带 %s，请去掉后提交", strings.ToUpper(c.word(0)), kw)
		}
	}
	return nil
}

func parsePGUpdateFrom(sql string, c clauses, stripped bool) (*plan, error) {
	setIdx := c.index("SET", 0)
	if setIdx < 0 {
		return nil, nil
	}
	fromIdx := c.index("FROM", setIdx)
	if fromIdx < 0 {
		return nil, nil
	}
	if err := rejectTrailing(c); err != nil {
		return nil, err
	}
	if hasKeyword(sql[c.after("SET"):fromIdx], "SELECT", false) {
		return nil, fmt.Errorf("UPDATE ... FROM 的 SET 里含子查询：平台无法确定回滚范围，请先算好值再更新")
	}
	// `SET (a, b) = (...)` 多列赋值：pgSetColumns 取不出单列名，没主键时回滚定位行会漏排除这些列。
	// 按顶层逗号逐项看：`SET a = 1, (b, c) = (2, 3)` 这种混合写法第一项是单列赋值，
	// 只看片段开头会漏掉后面的。
	for _, item := range splitTopLevel(c.masked[c.after("SET"):fromIdx], ',') {
		eq := strings.IndexByte(item, '=')
		if eq >= 0 && strings.ContainsRune(item[:eq], '(') {
			return nil, fmt.Errorf("UPDATE ... FROM 不支持 SET (a, b) = (...) 的多列赋值写法：请拆成 a = ..., b = ... 的单列赋值")
		}
	}
	targetText := c.code(skipBlank(c.after("UPDATE"), c), setIdx)
	// 已经被 withoutTargetModifiers 切过一趟时，剩下的 only 是表名，不能再剥
	target, err := parsePGRefOpt(targetText, "UPDATE 的目标表", !stripped)
	if err != nil {
		return nil, err
	}
	fromStart := c.after("FROM")
	fromText := c.code(fromStart, c.end(fromStart))
	refs, err := parsePGRefList(fromText, "FROM")
	if err != nil {
		return nil, err
	}
	where, orderBy, err := clauseSpans(sql, c)
	if err != nil {
		return nil, err
	}
	p := &plan{Action: actUpdate, Joined: true, Where: where, OrderBy: orderBy}
	p.Tables = append([]tableRef{target}, refs...)
	p.Modified = []int{0}
	p.From = targetText + ", " + fromText
	p.Columns, p.SetClause = pgSetColumns(sql[c.after("SET"):fromIdx])
	return p, nil
}

// pgSetColumns 从 UPDATE ... FROM 的 SET 片段取列名与原文（只做展示与审计，
// 回滚按整行还原，不依赖它）。`a = expr, s.b = expr` → [a, b]。
func pgSetColumns(set string) ([]string, string) {
	var cols []string
	for _, part := range splitTopLevel(set, ',') {
		m := maskLiterals(part, false)
		eq := strings.IndexByte(m, '=')
		if eq < 0 {
			continue
		}
		// `a := 1` 在 PG 的 SQL 里其实是语法错（:= 是 PL/pgSQL 的写法），语句执行必败、数据不动；
		// 这里只是防御：不截到冒号前的话取出的是 `a:`，无主键表回滚会漏排除这一列
		if eq > 0 && m[eq-1] == ':' {
			eq--
		}
		// trimQualifier 剥限定符与引号；引号包住的 `"a.b"` 是一个列名，不按点切
		name := trimQualifier(strings.TrimSpace(part[:eq]))
		if name != "" {
			cols = append(cols, name)
		}
	}
	return cols, strings.TrimSpace(set)
}

func parsePGDeleteUsing(sql string, c clauses, stripped bool) (*plan, error) {
	fromIdx := c.index("FROM", 0)
	if fromIdx < 0 || strings.TrimSpace(c.masked[c.after("DELETE"):fromIdx]) != "" {
		// `DELETE t1, t2 FROM ...` 是 MySQL 形态，不归这里
		return nil, nil
	}
	usingIdx := c.index("USING", fromIdx)
	if usingIdx < 0 {
		return nil, nil
	}
	if err := rejectTrailing(c); err != nil {
		return nil, err
	}
	// `DELETE FROM ONLY logs` 的 ONLY 不进快照 SELECT（parsePGRef 同样剥掉每一张表前的 ONLY）：
	// 快照宁可多拍继承子表的行，也不让 ONLY 影响重放。这里剥掉开头的 ONLY 是为了下面
	// 独立目标拼进 p.From 时不带它（USING 清单的 From 保留原文，见下）。
	fromText0 := c.code(c.after("FROM"), usingIdx)
	targetText := fromText0
	if !stripped {
		targetText = dropOnly(fromText0)
	}
	// 已经被 withoutTargetModifiers 切过一趟时，剩下的 only 是表名，不能再剥
	targets, err := parsePGRefListOpt(fromText0, "DELETE 的目标表", !stripped)
	if err != nil {
		return nil, err
	}
	usingStart := c.after("USING")
	// From 取原文：Tables 里的 ONLY 已被 parsePGRef 剥掉，From 里保留（PG 下 `FROM ONLY u, v`
	// 合法且不影响命中行，只是与 sqlparser 路径的写法不一致）。
	fromText := c.code(usingStart, c.end(usingStart))
	refs, err := parsePGRefList(fromText, "USING")
	if err != nil {
		return nil, err
	}
	where, _, err := clauseSpans(sql, c)
	if err != nil {
		return nil, err
	}
	p := &plan{Action: actDelete, Joined: true, Where: where}
	p.Tables = refs
	p.From = fromText
	// 目标是 USING 清单里哪张表：只按别名匹配（没起别名时别名就是表名）。按表名匹配会在
	// `DELETE FROM t USING ONLY t AS t2` 上出错：PG 里目标 t 独立于读表 t2，目标 t 含继承子表、
	// t2 不含，两张表要各拍一份（与 sqlparser 路径对 `DELETE FROM t USING t AS t2` 的处理一致）。
	// MySQL 方言没有独立目标（MySQL 多表 DELETE 的每个目标都得在清单里），别名匹配不上再按表名匹配
	// （`USING t1 x JOIN t2` 的目标 t1）。清单里找不到的是独立于清单的目标（PostgreSQL 形态，
	// 清单只是定位行的读表），只能有一个，排在 Tables[0]。
	var independent *tableRef
	for _, tg := range targets {
		idx, ok := findAlias(refs, tg.Table)
		if !ok && c.hash {
			idx, ok = findTable(refs, tg.Table)
		}
		if ok {
			if !containsInt(p.Modified, idx) {
				p.Modified = append(p.Modified, idx)
			}
			continue
		}
		if independent != nil || len(targets) > 1 {
			return nil, fmt.Errorf("DELETE 的目标表 %s 不在 USING 的表里，平台不能确定要删哪张表", targetText)
		}
		cp := tg
		independent = &cp
	}
	if independent != nil {
		for i := range p.Modified {
			p.Modified[i]++
		}
		p.Tables = append([]tableRef{*independent}, refs...)
		p.Modified = append([]int{0}, p.Modified...)
		p.From = targetText + ", " + fromText
	}
	return p, nil
}

// parsePGRef 解析一处表引用：[ONLY] [schema.]table [AS] alias。标识符可带双引号。
//
// 别名保留原文（含引号）供快照 SELECT 限定列名；表名 / 库名不带引号时折成小写——
// PostgreSQL 就这么存的，读表结构才找得到。
//
// `ONLY`（不包含继承子表）被剥掉：快照 SELECT 不带它。表继承极少见，这里宁可多拍几行
// 也不把 ONLY 当成表名。
func parsePGRef(s, what string) (tableRef, error) {
	return parsePGRefOpt(s, what, true)
}

func parsePGRefOpt(s, what string, drop bool) (tableRef, error) {
	var ref tableRef
	if drop {
		s = dropOnly(s)
	}
	raw, name, next := pgIdent(s, 0)
	if name == "" {
		return ref, fmt.Errorf("无法解析%s（%q）：多表语句只支持 库.表 [AS] 别名 的写法", what, s)
	}
	ref.Table = name
	if next < len(s) && s[next] == '.' {
		tblRaw, tbl, n2 := pgIdent(s, next+1)
		if tbl == "" {
			return ref, fmt.Errorf("无法解析%s（%q）：库名后面缺表名", what, s)
		}
		ref.Database, ref.Table, raw, next = name, tbl, tblRaw, n2
	}
	ref.RawTable = raw
	aliasRaw, alias, next2 := pgIdent(s, next)
	switch {
	case alias == "":
		ref.Alias, ref.RawAlias = raw, raw
	case strings.EqualFold(alias, "as"):
		aRaw, a, n3 := pgIdent(s, next2)
		if a == "" {
			return ref, fmt.Errorf("无法解析%s（%q）：AS 后面缺别名", what, s)
		}
		ref.Alias, ref.RawAlias, next2 = a, aRaw, n3
	default:
		ref.Alias, ref.RawAlias = alias, aliasRaw
	}
	if strings.TrimSpace(s[next2:]) != "" {
		return ref, fmt.Errorf("无法解析%s（%q）：多表语句只支持 库.表 [AS] 别名 的写法", what, s)
	}
	return ref, nil
}

// parsePGRefList 解析逗号分隔的表引用清单。返回的引用供读表结构；清单原文由调用方保留。
func parsePGRefList(s, what string) ([]tableRef, error) {
	return parsePGRefListOpt(s, what, true)
}

func parsePGRefListOpt(s, what string, drop bool) ([]tableRef, error) {
	var out []tableRef
	for _, part := range splitTopLevel(s, ',') {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("%s 清单里有空的表引用（%q）", what, s)
		}
		if strings.ContainsAny(part, "()") {
			return nil, fmt.Errorf("%s 清单只支持逗号分隔的表（可带别名），不含子查询 / 括号（%q）；"+
				"用 JOIN 定位的请把条件写到 WHERE 里", what, part)
		}
		ref, err := parsePGRefOpt(part, what+" 清单里的表", drop)
		if err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, nil
}

// pgIdent 读 s[i:] 处的一个标识符：带双引号的（"" 转义）或裸词。
// 返回原文片段、折算后的名字（裸词折小写）、结束下标。读不到返回空名。
func pgIdent(s string, i int) (raw, name string, next int) {
	i = skipSpaces(s, i)
	if i >= len(s) {
		return "", "", i
	}
	if s[i] == '"' {
		j := i + 1
		for j < len(s) {
			if s[j] == '"' {
				if j+1 < len(s) && s[j+1] == '"' {
					j += 2
					continue
				}
				return s[i : j+1], strings.ReplaceAll(s[i+1:j], `""`, `"`), j + 1
			}
			j++
		}
		return "", "", i
	}
	j := i
	for j < len(s) && isIdentByte(s[j]) {
		j++
	}
	if j == i {
		return "", "", i
	}
	return s[i:j], strings.ToLower(s[i:j]), j
}

// splitTopLevel 按顶层分隔符切分（括号、字符串里的不算）。
func splitTopLevel(s string, sep byte) []string {
	m := maskLiterals(s, false)
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(m); i++ {
		switch m[i] {
		case '(':
			depth++
		case ')':
			depth--
		case sep:
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// intValue 取整数字面量（sqlparser 的 AST 里常量是 NumVal）。
func intValue(expr sqlparser.Expr) (int, bool) {
	lit, ok := expr.(*sqlparser.SQLVal)
	if !ok || lit.Type != sqlparser.IntVal {
		return 0, false
	}
	n, err := strconv.Atoi(string(lit.Val))
	if err != nil {
		return 0, false
	}
	return n, true
}
