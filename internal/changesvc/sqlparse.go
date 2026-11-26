// Package changesvc 负责数据更新工单的语句校验、回滚推导与执行编排。
package changesvc

import (
	"fmt"
	"strconv"
	"strings"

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
//	DELETE FROM t [WHERE ...]                   → 按原值 INSERT
//	INSERT INTO t (cols) VALUES (...)           → 按插入结果 DELETE
//	INSERT ... SELECT / INSERT ... ON DUPLICATE KEY UPDATE
//	                                            → 无法逐行定位，拒绝
//
// DDL 的任何逆向猜测（改列类型、删约束）都可能毁数据，一律不做自动回滚，
// 一律由平台生成；生成不了的语句在提交时被拒绝（见 SnapshotSQL）。

// rowAction 是对一行数据的动作类型。与前端 web/src/sql/parse.ts 的 rowAction 一致，
// 两边改动要同步（前端用它做预览，后端用它生成回滚）。
type rowAction string

const (
	actUpdate rowAction = "update"
	actDelete rowAction = "delete"
	actInsert rowAction = "insert"
)

// tableRef 是语句里的表引用（库 / 表 / 别名）。
type tableRef struct {
	Database string
	Table    string
	Alias    string
}

func (t tableRef) String() string {
	if t.Database != "" {
		return t.Database + "." + t.Table
	}
	return t.Table
}

// plan 是一条变更语句的解析结果。
type plan struct {
	Action rowAction
	Table  tableRef
	// Where 是原文里的 WHERE 片段（含 WHERE 关键字，不含 ORDER / LIMIT）。
	// 空表示无条件（作用于全表）。
	Where string
	// Columns 是 UPDATE 的 SET 列 / INSERT 的列清单。
	Columns []string
	// SetAssignments / InsertTuples 保留原 SQL 片段，用于「没有主键时」降级
	// 生成「按原条件反写」的回滚（只做提醒，不保证逐行准确）。
	SetClause  string
	InsertTail string
	// NeedsKey 表示这条语句的自动回滚要求表上有可定位行的主键。
	NeedsKey bool
	// DeletedRows 非 nil 表示 DELETE ... LIMIT n 的 n：回滚只需要还原这次删掉的那 n 行。
	// 不截取的话，整表快照可能超上限，工单就回滚不了。
	DeletedRows *int
	// DDL 表示这是结构变更语句：不支持自动回滚（数据库不提供结构快照）。
	DDL bool
	// Why 说明为什么不能自动生成回滚（DDL / 语句本身不允许的形态）。
	Why string
}

// parseChangeSQL 解析一条变更语句。
//
// dialect 只影响少数语法（MySQL 的反引号、`#` 注释在词法层已由 maskLiterals 处理）。
// 解析失败时返回 error，调用方据此判定「无法生成回滚」并拒绝提交：
// 语句本身在目标库可能是合法的，只是我们的解析器没覆盖到。
func parseChangeSQL(sql string) (*plan, error) {
	sql = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(sql), ";"))
	stmt, err := sqlparser.Parse(sql)
	if err != nil {
		return nil, fmt.Errorf("解析语句失败：%w", err)
	}

	p := &plan{}
	switch s := stmt.(type) {
	case *sqlparser.Update:
		p.Action, p.NeedsKey = actUpdate, true
		ref, err := singleTableRef(s.TableExprs)
		if err != nil {
			return nil, err
		}
		p.Table = ref
		p.setUpdate(s)
	case *sqlparser.Delete:
		p.Action, p.NeedsKey = actDelete, true
		ref, err := singleTableRef(s.TableExprs)
		if err != nil {
			return nil, err
		}
		p.Table = ref
		// MySQL 的 `DELETE t1 FROM t1 JOIN ...` / 多表删除：一张工单只保留一行记录，
		// 撤不回「另一张表也被改了」的那一半。
		if len(s.Targets) > 0 {
			p.NeedsKey = false
			p.Why = "多表删除（DELETE ... FROM ... JOIN）会同时改动多张表，一张工单的回滚覆盖不了"
		}
		// DELETE ... LIMIT n：只删 n 行，回滚也只还原这 n 行（见 DeletedRows）。
		if s.Limit != nil {
			if n, ok := intValue(s.Limit.Rowcount); ok {
				p.DeletedRows = &n
			}
		}
		p.Where = whereText(s.Where)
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
		for _, c := range s.Columns {
			p.Columns = append(p.Columns, c.String())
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

// singleTableRef 取单表引用的库 / 表 / 别名。多表 JOIN 的 UPDATE 无法逐行定位。
func singleTableRef(exprs sqlparser.TableExprs) (tableRef, error) {
	if len(exprs) != 1 {
		return tableRef{}, fmt.Errorf("多表更新（UPDATE ... JOIN）会同时改动多张表，一张工单的回滚覆盖不了，请拆成多条单表更新")
	}
	aliased, ok := exprs[0].(*sqlparser.AliasedTableExpr)
	if !ok {
		return tableRef{}, fmt.Errorf("多表更新（UPDATE ... JOIN）会同时改动多张表，一张工单的回滚覆盖不了，请拆成多条单表更新")
	}
	ref, err := tableNameRef(aliased.Expr)
	if err != nil {
		return tableRef{}, err
	}
	if alias := aliased.As.String(); alias != "" {
		ref.Alias = alias
	} else {
		ref.Alias = ref.Table
	}
	return ref, nil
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

// setUpdate 收集 UPDATE 的 SET 列与原文片段。
func (p *plan) setUpdate(s *sqlparser.Update) {
	var parts []string
	for _, e := range s.Exprs {
		p.Columns = append(p.Columns, e.Name.Name.String())
		parts = append(parts, fmt.Sprintf("%s = %s", e.Name.Name.String(), sqlparser.String(e.Expr)))
	}
	p.SetClause = strings.Join(parts, ", ")
	p.Where = whereText(s.Where)
}

// whereText 还原 WHERE 片段。返回空串表示没有 WHERE（作用于全表，前端会给告警）。
func whereText(w *sqlparser.Where) string {
	if w == nil || w.Expr == nil {
		return ""
	}
	return "WHERE " + sqlparser.String(w.Expr)
}

// insertTuples 返回 INSERT 的 VALUES 行数与原文（用于提示与审计）。
func insertTuples(p *plan, sql string) int {
	stmt, err := sqlparser.Parse(strings.TrimSpace(strings.TrimRight(sql, "; ")))
	if err != nil {
		return 0
	}
	ins, ok := stmt.(*sqlparser.Insert)
	if !ok {
		return 0
	}
	rows, ok := ins.Rows.(sqlparser.Values)
	if !ok {
		return 0
	}
	return len(rows)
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
