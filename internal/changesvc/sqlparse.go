// Package changesvc 负责数据更新工单的语句校验、回滚推导与执行编排。
package changesvc

import (
	"fmt"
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
// 由 DBA 手工填写——与「回滚语句由人审」的原口径一致，只是不再强制所有人都写。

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
	// DDL 表示这是结构变更语句：不支持自动回滚。
	DDL bool
	// Why 说明为什么不能自动生成回滚（DDL / 特殊形态）。
	Why string
}

// parseChangeSQL 解析一条变更语句。
//
// dialect 只影响少数语法（MySQL 的反引号、`#` 注释在词法层已由 maskLiterals 处理）。
// 解析失败时返回 error，调用方把它当成「回滚需要手工填写」而不是拒绝提交：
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
		// MySQL 的 `DELETE t1 FROM t1 JOIN ...` / 多表删除：无法逐行定位
		if len(s.Targets) > 0 {
			p.NeedsKey = false
			p.Why = "多表删除（DELETE ... FROM ... JOIN）无法逐行定位，需要手工填写回滚语句"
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
			p.Why = "INSERT ... ON DUPLICATE KEY UPDATE 会改写已存在的行，需要手工填写回滚语句"
			return p, nil
		}
		if _, ok := s.Rows.(sqlparser.Values); !ok {
			p.Why = "INSERT ... SELECT 影响的行由查询结果决定，无法逐行定位，需要手工填写回滚语句"
			return p, nil
		}
		for _, c := range s.Columns {
			p.Columns = append(p.Columns, c.String())
		}
	case *sqlparser.DDL:
		p.DDL = true
		p.Why = "结构变更（DDL）的撤销语句无法从变更语句推导（数据类型、默认值、约束都影响结果），需要手工填写或由 DBA 在目标库核对后处理"
	default:
		p.DDL = true
		p.Why = "这类语句不支持自动生成回滚，需要手工填写"
	}
	return p, nil
}

// singleTableRef 取单表引用的库 / 表 / 别名。多表 JOIN 的 UPDATE 无法逐行定位。
func singleTableRef(exprs sqlparser.TableExprs) (tableRef, error) {
	if len(exprs) != 1 {
		return tableRef{}, fmt.Errorf("多表更新的回滚无法逐行定位，需要手工填写回滚语句")
	}
	aliased, ok := exprs[0].(*sqlparser.AliasedTableExpr)
	if !ok {
		return tableRef{}, fmt.Errorf("多表更新的回滚无法逐行定位，需要手工填写回滚语句")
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
		return tableRef{}, fmt.Errorf("无法识别的表引用，需要手工填写回滚语句")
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
