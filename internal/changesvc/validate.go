package changesvc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
)

// 语句校验的编排层：把「离线检查」与「连库检查」拼成一份给前端用的结果。
//
// 分两层是有意的——它们的成本与可靠度完全不同：
//   - 离线检查（CheckSQLSyntax）零成本、零风险，可以在每次输入时跑；
//   - 连库检查要把语句交给目标库解析，慢（一次往返）、需要连接，
//     只能由前端在停顿后触发。
//
// 所以这一层不替调用方决定「要不要连库」，而是把两层的结论分开。
// 前端据此展示：error 挡住提交，warning 只提示。

// ValidateOptions 是一次校验的输入。
type ValidateOptions struct {
	// Statements 是已拆好的语句。空表示没有可校验的语句（前端自己提示）。
	Statements []string
	// Kind 是语句类别，决定走哪套规则。
	Kind model.DatasourceType
	// Dialect 决定离线检查的字面量规则（`#` 注释、反斜杠转义）。
	Dialect Dialect
	// Mode 决定「只读 / 写」的语义。
	Mode ValidateMode
	// Schema 是 PostgreSQL 的 schema：连库探测时要把 search_path 切到它，
	// 否则非 public schema 的裸表名语句会被误判成语句错。其它类型忽略。
	Schema string
}

// ValidateMode 是校验的用途：查询页只收只读语句，工单页只收写语句。
type ValidateMode int

const (
	// ValidateQuery：查询页的语句，只读语句才允许执行。
	ValidateQuery ValidateMode = iota
	// ValidateChange：提交工单的语句，只允许变更语句。
	ValidateChange
)

// StatementIssue 是某一条语句上的一处问题。
type StatementIssue struct {
	// Index 是语句下标（从 0 开始），前端按它定位到第几个语句块。
	Index int
	// Severity 只有 "error" 与 "warning" 两种。
	//
	// error：不改正就不能提交 / 执行（离线检查发现的必然错、语义不符）；
	// warning：能跑但值得提醒（连库校验不支持、无法验证）。
	Severity string
	// Message 是给用户看的中文说明。
	Message string
	// Detail 是数据库原文（连库校验失败时），比 Message 更具体。
	Detail string
	// Offset 是问题在**该条语句原文**里的字节偏移；-1 表示没有具体位置。
	Offset int
}

// ValidateResult 是一次校验的结果。
type ValidateResult struct {
	Issues []StatementIssue
	// Probed 表示是否真的做了连库校验。
	//
	// 为 false 时只有离线结论——前端要据此决定提示文案
	// （「语法检查通过」与「基础检查通过，数据库校验未执行」不是一回事）。
	Probed bool
	// ProbedReason 说明为什么没做连库校验（数据源类型不支持、没选库、连接失败）。
	ProbedReason string
}

// HasError 报告结果里是否存在 error 级问题。
func (r ValidateResult) HasError() bool {
	for _, iss := range r.Issues {
		if iss.Severity == "error" {
			return true
		}
	}
	return false
}

// ValidateStatements 校验一批语句：先离线，再（能连库时）连库。
//
// ad 为 nil 时跳过连库校验（调用方拿不到数据源连接时）。
// 连库校验失败**不会**把离线结论丢掉：两层结论是累加的。
func ValidateStatements(ctx context.Context, ad adapter.Adapter, db string, opts ValidateOptions) ValidateResult {
	res := ValidateResult{}

	// 1. 离线检查：逐条跑，一条语句最多报一处（先报先修，避免一屏十几条）。
	for i, stmt := range opts.Statements {
		iss := CheckSQLSyntax(stmt, opts.Dialect)
		if iss == nil {
			continue
		}
		res.Issues = append(res.Issues, StatementIssue{
			Index:    i,
			Severity: "error",
			Message:  iss.Message,
			Detail:   iss.Hint,
			Offset:   iss.Offset,
		})
	}
	// 离线检查有错就不再连库：语句本身都不成立，送去解析只会拿到
	// 一行更难懂的数据库原文，反而盖掉了准确的中文提示。
	if res.HasError() || len(opts.Statements) == 0 {
		return res
	}

	// 2. 语义检查：查询页只放只读，工单页只放变更。
	//    放在连库之前：这层不需要连库就能判，且它的提示比数据库原文更贴近场景。
	if msg := checkMode(opts.Statements, opts.Mode, opts.Dialect); msg != "" {
		res.Issues = append(res.Issues, StatementIssue{
			Index:    0,
			Severity: "error",
			Message:  msg,
			Offset:   -1,
		})
		return res
	}

	// 3. 连库检查。拿不到连接（前端还没选库）时只返回前两层结论——
	//    这不是错误，不能报成「校验失败」，也不能让调用方以为验过了。
	if ad == nil {
		res.ProbedReason = "未选择数据源或库，只做了基础检查"
		return res
	}
	switch opts.Kind {
	case model.TypeMySQL, model.TypePostgreSQL:
	default:
		res.ProbedReason = "该类型的数据源不支持语法预校验，只做了基础检查"
		return res
	}

	idx, err := adapter.ProbeScriptInSchema(ctx, ad, db, opts.Schema, opts.Statements)
	if err != nil {
		if errors.Is(err, adapter.ErrSyntaxProbeUnsupported) {
			res.ProbedReason = "该类型的数据源不支持语法预校验，只做了基础检查"
			return res
		}
		if errors.Is(err, adapter.ErrTargetDatabase) {
			// 连不上目标库 / 没选库：不是用户的语句写错了，不能报成 error。
			// 这一处最容易被写错——把「连不上」报成「语法错误」会让用户
			// 反复改一条本来正确的语句。
			res.ProbedReason = "无法连接目标库，数据库校验未执行：" + err.Error()
			return res
		}
		if errors.Is(err, adapter.ErrProbeTimeout) {
			// 探测超时 / 被取消：同样不是语句错。目标库忙着（等元数据锁）、
			// 网络慢都会走到这里，报成 error 会让用户改一条正确的语句，
			// 而且他改多少遍都不会过。
			res.ProbedReason = "数据库校验未完成（目标库响应超时），只做了基础检查"
			return res
		}
		res.Probed = true
		if idx < 0 {
			idx = 0
		}
		msg := "数据库拒绝了这条语句"
		res.Issues = append(res.Issues, StatementIssue{
			Index:    idx,
			Severity: "error",
			Message:  msg,
			Detail:   err.Error(),
			Offset:   -1,
		})
		return res
	}
	res.Probed = true
	return res
}

// checkMode 做「只读 / 变更」的语义检查，返回空串表示通过。
//
// 逐条判而不是只判第一条：用户在一段脚本里混着写的情况，
// 只报第一条会把后面那条同样不对的藏起来。
func checkMode(stmts []string, mode ValidateMode, d Dialect) string {
	for i, stmt := range stmts {
		if strings.TrimSpace(maskLiterals(stmt, d == DialectMySQL)) == "" {
			// 只有注释：由离线检查负责报「没有可执行的语句」，这里不重复。
			continue
		}
		switch mode {
		case ValidateQuery:
			if !adapter.IsReadOnlySQL(stmt) {
				return fmt.Sprintf("第 %d 条不是只读查询语句：查询页只能执行 SELECT / SHOW / EXPLAIN 这类语句", i+1)
			}
		case ValidateChange:
			if headIsReadOnly(headWord(stmt)) {
				return fmt.Sprintf("第 %d 条是查询语句：工单页只能提交变更语句（SELECT 请到查询页执行）", i+1)
			}
		}
	}
	return ""
}
