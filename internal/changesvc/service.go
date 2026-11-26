// Package changesvc 负责数据更新工单的语句校验与执行编排。
//
// 与 querysvc 的分工：querysvc 只放行只读语句并做库级鉴权；
// changesvc 处理的是**写语句**，鉴权（谁能提、谁能批、谁能执行）在
// httpapi 的 handler 里做，这里只有两件事：
//
//   - 校验：一张工单一条语句、禁止回滚恢复不了的语句；
//   - 执行：把语句原样交给 adapter，带上超时，返回影响行数。
//
// 这里**不碰平台库**（不写 change_ticket 表）：执行与状态落库由 handler
// 编排，store 的条件更新负责防并发双执行。
package changesvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/opensourceprj/datawarden/internal/adapter"
)

// 语句校验的哨兵错误。handler 用 errors.Is 识别并映射成 400。
var (
	// ErrEmptySQL 表示语句为空（或只有注释）。
	ErrEmptySQL = errors.New("sql is empty")
	// ErrForbiddenStatement 表示语句属于禁止执行的类型。
	ErrForbiddenStatement = errors.New("statement is not allowed in a change ticket")
)

// MultiStatementError 表示工单里写了多条语句。
//
// 带上条数：用户面对「只能写一条」却不知道自己哪里多了一句时，
// 「当前包含 3 条」能把人直接引到分号那儿。
type MultiStatementError struct{ Count int }

func (e *MultiStatementError) Error() string {
	return fmt.Sprintf("一张工单只能包含一条语句，当前包含 %d 条，请拆成多张工单分别提交", e.Count)
}

// forwardDenied 是工单语句禁止出现的起始关键字。
//
// 判据只有一条：**回滚 SQL 恢复不了数据**。DROP TABLE / DROP DATABASE /
// DROP SCHEMA / TRUNCATE 一旦执行，申请人写什么回滚语句都救不回来，
// 「可回滚」对它们就是空话。DROP COLUMN / DROP INDEX 属于 ALTER，仍放行。
var forwardDenied = []string{"DROP TABLE", "DROP DATABASE", "DROP SCHEMA", "TRUNCATE"}

// rollbackDenied 是回滚语句禁止出现的起始关键字。
//
// 比前向语句少一个 DROP TABLE：CREATE TABLE 的回滚只能是 DROP TABLE，
// 禁了它，建表类工单就没有合法的回滚语句可写。
var rollbackDenied = []string{"DROP DATABASE", "DROP SCHEMA", "TRUNCATE"}

// Dialect 是语句所属的方言，决定哪些语法被识别。目前只有一处差异：`#` 行注释。
type Dialect int

const (
	// DialectGeneric：PostgreSQL 及未指定。`#` 在 PG 里是操作符（异或、几何、jsonb 的 #-），不是注释。
	DialectGeneric Dialect = iota
	// DialectMySQL：`#` 到行尾是注释。
	DialectMySQL
)

// ValidateChangeSQL 校验工单的变更语句。
func ValidateChangeSQL(sql string, d Dialect) error {
	return validate(sql, forwardDenied, d)
}

// ValidateRollbackSQL 校验申请人填写的回滚语句。
func ValidateRollbackSQL(sql string, d Dialect) error {
	return validate(sql, rollbackDenied, d)
}

func validate(sql string, denied []string, d Dialect) error {
	masked := maskLiterals(sql, d == DialectMySQL)
	n := CountStatements(sql, d)
	if n == 0 {
		return ErrEmptySQL
	}
	if n > 1 {
		return &MultiStatementError{Count: n}
	}

	// 规并空白后再比关键字：`DROP\n  TABLE` 与 `DROP TABLE` 必须同等对待，
	// 只按前缀字符串比会让换行成为绕过手段。
	head := collapseSpaces(strings.TrimSpace(masked))
	for _, kw := range denied {
		if hasKeywordPrefix(head, kw) {
			return fmt.Errorf("%w: %s", ErrForbiddenStatement, kw)
		}
	}
	return nil
}

// CountStatements 统计 SQL 里的语句条数：字符串与注释里的分号不算，
// 末尾多余的分号也不算。
func CountStatements(sql string, d Dialect) int {
	masked := maskLiterals(sql, d == DialectMySQL)
	n := 0
	for _, part := range strings.Split(masked, ";") {
		if strings.TrimSpace(part) != "" {
			n++
		}
	}
	return n
}

// hasKeywordPrefix 判断 s 是否以关键字 kw 开头，且 kw 之后不是标识符字符。
//
// 词边界必须查：DROP TABLES 这种表名（MySQL 允许）不能被 DROP TABLE 命中，
// TRUNCATE 也不能误伤 TRUNCATE_X。
func hasKeywordPrefix(s, kw string) bool {
	if !strings.HasPrefix(s, kw) {
		return false
	}
	rest := s[len(kw):]
	if rest == "" {
		return true
	}
	c := rest[0]
	return !(c == '_' || (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z'))
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// maskLiterals 把字符串字面量与注释替换成等长空白，只保留代码。
//
// 等长是刻意的：调用方若要按位置回指原文（报错定位），下标不会错位。
// 识别的形态：
//   - '...'（” 转义）        —— 标准字符串
//   - "..."                    —— PostgreSQL 标识符 / ANSI 字符串
//   - `...`                    —— MySQL 标识符
//   - $tag$...$tag$            —— PostgreSQL 美元引用，常用于函数体
//   - -- 行注释、/* 块注释 */、# 行注释（MySQL）
//
// `#` 后面紧跟 `>` 的不算注释：PG 的 #> / #>> 是 JSON 操作符。PG 里独立的 `#`
// 是几何操作符，极少见，按注释处理只会让同行后面的分号不被当作分隔——语句照样整条执行。
// 前端 maskLiterals(sql, {identifiers:true, mysql}) 与这里同规则，改规则两边都要改。
//
// hashComment 为 true（MySQL）才把 `#` 当行注释；PG 里 `#` 是操作符，当注释会把
// `SELECT 1 # 2; DROP TABLE t` 的后半段吞掉，条数与禁止关键字的校验一起失效。
//
// 未闭合的字面量视为延伸到结尾：宁可把后面的分号吞掉判成一条，
// 也不能把一段没写完的字符串当成代码去数分号——前者只是提交后被数据库
// 报语法错，后者会把「字符串里的分号」误报成多语句。
func maskLiterals(sql string, hashComment bool) string {
	out := []byte(sql)
	n := len(sql)
	blank := func(from, to int) {
		for i := from; i < to && i < n; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}

	i := 0
	for i < n {
		c := sql[i]
		switch {
		case c == '-' && i+1 < n && sql[i+1] == '-':
			end := strings.IndexByte(sql[i:], '\n')
			if end < 0 {
				end = n
			} else {
				end += i
			}
			blank(i, end)
			i = end
		case hashComment && c == '#' && (i+1 >= n || sql[i+1] != '>'):
			end := strings.IndexByte(sql[i:], '\n')
			if end < 0 {
				end = n
			} else {
				end += i
			}
			blank(i, end)
			i = end
		case c == '/' && i+1 < n && sql[i+1] == '*':
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				end = n
			} else {
				end += i + 4
			}
			blank(i, end)
			i = end
		case c == '\'' || c == '"' || c == '`':
			// 标准字符串用双写转义；标识符（" / `）在 PG 里也是双写，
			// MySQL 的 ` 同样用 `` 转义。三者规则一致，共用一段。
			j := i + 1
			for j < n {
				if sql[j] == c {
					if j+1 < n && sql[j+1] == c {
						j += 2
						continue
					}
					j++
					break
				}
				// MySQL 的反斜杠转义：'it\'s'
				if c == '\'' && sql[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				j++
			}
			blank(i, j)
			i = j
		case c == '$':
			tag := dollarTag(sql[i:])
			if tag != "" {
				end := strings.Index(sql[i+len(tag):], tag)
				if end < 0 {
					end = n
				} else {
					end += i + len(tag) + len(tag)
				}
				blank(i, end)
				i = end
				continue
			}
			i++
		default:
			i++
		}
	}
	return string(out)
}

// dollarTag 返回 s 开头的 $tag$（tag 可为空），不是则返回空串。
//
// 不能简单地把两个 $ 之间都当字符串：$1 是占位符、$user 是变量。
// 美元引用的 tag 只能由字母、数字、下划线组成，且不能以数字开头，
// 第一个字符必须是字母或下划线（或者整个 tag 为空）。
func dollarTag(s string) string {
	if len(s) < 2 || s[0] != '$' {
		return ""
	}
	end := strings.IndexByte(s[1:], '$')
	if end < 0 {
		return ""
	}
	tag := s[1 : end+1]
	for k, r := range tag {
		switch {
		case r == '_':
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9' && k > 0:
		default:
			return ""
		}
	}
	return s[:end+2]
}

// Result 是一次变更执行的结果。
type Result struct {
	AffectedRows int64
	ElapsedMs    int64
	// OutcomeUnknown：没有拿到目标库的结果（超时 / 取消），语句可能已经生效。
	// 调用方不能把它当成普通的「执行失败」——MySQL 的 DDL 会隐式提交。
	OutcomeUnknown bool
}

// Service 编排变更语句的执行。不持有平台库连接，状态落库由 handler 负责。
type Service struct {
	// Timeout 是单条语句的执行上限。0 表示 5 分钟。
	//
	// 比查询的 30 秒长得多：给一张大表加索引、批量改历史数据
	// 都是正常工单，30 秒会让它们全部失败。
	Timeout time.Duration
}

func (s *Service) timeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return 5 * time.Minute
}

// Execute 在目标库下执行一条变更语句（前向或回滚都走这里）。
//
// 语句**原样**交给 adapter：变更语句不能加 LIMIT、不能包成子查询，
// 那会改变语义。超时用 ctx 传递，调用方应传入不受 HTTP 请求取消影响的 ctx。
func (s *Service) Execute(ctx context.Context, ad adapter.Adapter, db, sqlText string) (Result, error) {
	execCtx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()

	start := time.Now()
	n, err := adapter.ExecChange(execCtx, ad, db, sqlText)
	res := Result{AffectedRows: n, ElapsedMs: time.Since(start).Milliseconds()}
	if err != nil {
		// 超时 / 取消的判定不只看 errors.Is：不同驱动包装方式不一样（MySQL 驱动在连接被
		// 取消时可能回 invalid connection）。只要返回时预算已经用完，这条语句就没有
		// 确定的结果——语法错、约束冲突这类错误都是立刻返回的，不会等到超时。
		res.OutcomeUnknown = errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, context.Canceled) || execCtx.Err() != nil
		return res, err
	}
	return res, nil
}
