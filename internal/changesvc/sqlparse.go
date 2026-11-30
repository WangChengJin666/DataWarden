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
//
// 多表语句的共同约束：JOIN / FROM / USING 里不能有子查询，JOIN 用 ON 而不是 USING
// （快照按原文重放 JOIN，USING 需要自己拼等值条件）；见 collectTables 与 parsePGRefList。
//
// DDL 的任何逆向猜测（改列类型、删约束）都可能毁数据，一律不做自动回滚，
// 一律由平台生成；生成不了的语句在提交时被拒绝（见 SnapshotSQL）。

// rowAction 是对一行数据的动作类型。
type rowAction string

const (
	actUpdate rowAction = "update"
	actDelete rowAction = "delete"
	actInsert rowAction = "insert"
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
	// Columns 是 UPDATE 的 SET 列 / INSERT 的列清单（只做展示与审计）。
	Columns []string
	// SetClause 保留 UPDATE 的 SET 原文片段（只做提醒，不参与回滚生成）。
	SetClause string
	// NeedsKey 表示这条语句的自动回滚要求表上有可定位行的主键。
	NeedsKey bool
	// DeletedRows 非 nil 表示 DELETE ... LIMIT n 的 n：回滚只需要还原这次删掉的那 n 行。
	// 不截取的话，整表快照可能超上限，工单就回滚不了。
	DeletedRows *int
	// DDL 表示这是结构变更语句：不支持自动回滚（数据库不提供结构快照）。
	DDL bool
	// Why 说明为什么不能自动生成回滚（DDL / 语句本身不允许的形态）。
	Why string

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
	hashComment := d == DialectMySQL
	c := newClauses(sql, hashComment)

	stmt, err := sqlparser.Parse(sql)
	if err != nil {
		// PostgreSQL 的 UPDATE ... FROM 不在 sqlparser 的语法里，自写解析（见 parsePostgresJoin）
		if p, perr := parsePostgresJoin(sql, c); p != nil || perr != nil {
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
		p, err := parseUpdate(sql, s, c)
		if err != nil {
			return nil, err
		}
		p.Dialect = d
		return p, nil
	case *sqlparser.Delete:
		p, err := parseDelete(sql, s, c)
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
	case *sqlparser.DDL:
		p.DDL = true
		// 结构变更的撤销语句无法从语句本身推导（原列类型、默认值、约束、索引都在库里，
		// 且 MySQL 的 DDL 会隐式提交、不可回退事务）。平台上每张工单都必须能回滚，
		// 所以这类语句在提交时就被拒绝，而不是留一张撤不回来的工单。
		p.Why = "结构变更（ALTER / CREATE / DROP 等）无法由平台生成可执行的回滚语句" +
			"（原始列类型、默认值、约束无法从语句反推），因此不能提交为变更工单；" +
			"请让 DBA 在目标库上执行并留存变更脚本，或用数据变更（DML）的方式完成"
	default:
		p.DDL = true
		p.Why = "这类语句无法由平台生成可执行的回滚语句，不能提交为变更工单"
	}
	return p, nil
}

// parseUpdate 解析单表与多表（JOIN / FROM）更新。
func parseUpdate(sql string, s *sqlparser.Update, c clauses) (*plan, error) {
	p := &plan{Action: actUpdate, NeedsKey: true}
	tables, joined, err := collectTables(s.TableExprs)
	if err != nil {
		return nil, err
	}
	if p.Where, err = whereSpan(sql, c); err != nil {
		return nil, err
	}
	var parts []string
	for _, e := range s.Exprs {
		name := e.Name.Name.String()
		p.Columns = append(p.Columns, name)
		p.SetColumns = append(p.SetColumns, setColumn{Qualifier: e.Name.Qualifier.Name.String(), Name: name})
		parts = append(parts, fmt.Sprintf("%s = %s", name, sqlparser.String(e.Expr)))
	}
	p.SetClause = strings.Join(parts, ", ")

	if !joined {
		p.Table = tables[0]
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
	p.From = strings.TrimSpace(sql[c.after("UPDATE"):setIdx])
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
func parseDelete(sql string, s *sqlparser.Delete, c clauses) (*plan, error) {
	p := &plan{Action: actDelete, NeedsKey: true}
	tables, joined, err := collectTables(s.TableExprs)
	if err != nil {
		return nil, err
	}
	if p.Where, err = whereSpan(sql, c); err != nil {
		return nil, err
	}

	if len(s.Targets) > 0 {
		if s.Limit != nil {
			return nil, fmt.Errorf("多表删除不能带 LIMIT（MySQL 本身也不允许），请去掉后提交")
		}
		p.Joined = true
		if usingIdx := c.index("USING", 0); usingIdx >= 0 {
			usingStart := c.after("USING")
			p.From = strings.TrimSpace(sql[usingStart:c.end(usingStart)])
			targetsText := strings.TrimSpace(sql[c.after("FROM"):usingIdx])
			// 目标全在 USING 清单里 → MySQL 形态（目标是清单里表的引用）；
			// 否则只能是一个独立于清单的目标（PostgreSQL 形态，清单只是定位行的读表）
			allIn := true
			for _, tg := range s.Targets {
				if _, ok := findTable(tables, tg.Name.String()); !ok {
					allIn = false
				}
			}
			if !allIn {
				if len(s.Targets) != 1 {
					return nil, fmt.Errorf("DELETE 的目标表 %s 不在 USING 的表里，平台不能确定要删哪张表",
						strings.TrimSpace(targetsText))
				}
			target, err := parsePGRef(targetsText, "DELETE 的目标表")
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
			p.From = strings.TrimSpace(sql[fromStart:c.end(fromStart)])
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
	p.Table = tables[0]
	// DELETE ... LIMIT n：只删 n 行，回滚也只还原这 n 行（见 DeletedRows）。
	if s.Limit != nil {
		if n, ok := intValue(s.Limit.Rowcount); ok {
			p.DeletedRows = &n
		}
	}
	return p, nil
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
		if t.Condition.On != nil && strings.Contains(strings.ToUpper(sqlparser.String(t.Condition.On)), "SELECT") {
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

// whereSpan 从原文截取 WHERE 片段（含 WHERE 关键字，不含 ORDER BY / LIMIT）。
//
// 不用 sqlparser 回写：回写会去掉标识符引号（`order` 这类列名直接变成语法错），
// 还把 PostgreSQL 的 `#` 当注释——`WHERE data #> '{a}' = '1'` 会被静默截成 `WHERE data`，
// 截窄了的快照会让回滚漏行。
func whereSpan(sql string, c clauses) (string, error) {
	if r := c.index("RETURNING", 0); r >= 0 {
		return "", fmt.Errorf("RETURNING 不是变更工单支持的语法，请去掉后提交")
	}
	i := c.index("WHERE", 0)
	if i < 0 {
		return "", nil
	}
	return strings.TrimSpace(sql[i:c.end(i+len("WHERE"))]), nil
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
}

func newClauses(sql string, hashComment bool) clauses {
	return clauses{sql: sql, masked: maskLiterals(sql, hashComment)}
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
// 都没有就到语句末尾。
func (c clauses) end(from int) int {
	end := len(c.sql)
	for _, kw := range []string{"ORDER", "LIMIT", "RETURNING", "WHERE"} {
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

func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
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
func parsePostgresJoin(sql string, c clauses) (*plan, error) {
	switch strings.ToUpper(c.word(0)) {
	case "UPDATE":
		return parsePGUpdateFrom(sql, c)
	case "DELETE":
		return parsePGDeleteUsing(sql, c)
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

func parsePGUpdateFrom(sql string, c clauses) (*plan, error) {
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
	if strings.Contains(strings.ToUpper(c.masked[c.after("SET"):fromIdx]), "SELECT") {
		return nil, fmt.Errorf("UPDATE ... FROM 的 SET 里含子查询：平台无法确定回滚范围，请先算好值再更新")
	}
	targetText := strings.TrimSpace(sql[c.after("UPDATE"):setIdx])
	target, err := parsePGRef(targetText, "UPDATE 的目标表")
	if err != nil {
		return nil, err
	}
	fromStart := c.after("FROM")
	fromText := strings.TrimSpace(sql[fromStart:c.end(fromStart)])
	refs, err := parsePGRefList(fromText, "FROM")
	if err != nil {
		return nil, err
	}
	where, err := whereSpan(sql, c)
	if err != nil {
		return nil, err
	}
	p := &plan{Action: actUpdate, NeedsKey: true, Joined: true, Where: where}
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
		name := strings.TrimSpace(part[:eq])
		if i := strings.LastIndexByte(name, '.'); i >= 0 {
			name = name[i+1:]
		}
		name = strings.Trim(name, `"`)
		if name != "" {
			cols = append(cols, name)
		}
	}
	return cols, strings.TrimSpace(set)
}

func parsePGDeleteUsing(sql string, c clauses) (*plan, error) {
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
	targetText := strings.TrimSpace(sql[c.after("FROM"):usingIdx])
	target, err := parsePGRef(targetText, "DELETE 的目标表")
	if err != nil {
		return nil, err
	}
	usingStart := c.after("USING")
	fromText := strings.TrimSpace(sql[usingStart:c.end(usingStart)])
	refs, err := parsePGRefList(fromText, "USING")
	if err != nil {
		return nil, err
	}
	where, err := whereSpan(sql, c)
	if err != nil {
		return nil, err
	}
	p := &plan{Action: actDelete, NeedsKey: true, Joined: true, Where: where}
	p.Tables = append([]tableRef{target}, refs...)
	p.Modified = []int{0}
	p.From = targetText + ", " + fromText
	return p, nil
}

// parsePGRef 解析一处表引用：[schema.]table [AS] alias。标识符可带双引号。
//
// 别名保留原文（含引号）供快照 SELECT 限定列名；表名 / 库名不带引号时折成小写——
// PostgreSQL 就这么存的，读表结构才找得到。
func parsePGRef(s, what string) (tableRef, error) {
	var ref tableRef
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
		ref, err := parsePGRef(part, what+" 清单里的表")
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
