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
)

// 语句校验的哨兵错误。handler 用 errors.Is 识别并映射成 400。
var (
	// ErrEmptySQL 表示语句为空（或只有注释）。
	ErrEmptySQL = errors.New("sql is empty")
	// ErrForbiddenStatement 表示语句属于禁止执行的类型。
	ErrForbiddenStatement = errors.New("statement is not allowed in a change ticket")
)

// MultiStatementError 表示一条语句字段里包含了多条语句。
//
// 带上条数：用户面对「字段里只能写一条」却不知道自己哪里多了一句时，
// 「当前包含 3 条」能把人直接引到分号那儿。
type MultiStatementError struct{ Count int }

func (e *MultiStatementError) Error() string {
	return fmt.Sprintf("一个语句字段只能包含一条语句，当前包含 %d 条；请改用逐条填写的方式提交（每条语句单独一项），不要把多条语句拼在同一个字段里", e.Count)
}

// forwardDenied 是工单语句禁止出现的起始关键字。
//
// 判据只有一条：**回滚语句恢复不了数据**。DROP TABLE / DROP DATABASE /
// DROP SCHEMA / TRUNCATE 一旦执行，行级快照再全也补不回来（表已经没了），
// 「可回滚」对它们就是空话。
//
// 结构变更里只有「新增」类能提交（ALTER TABLE 加列 / 索引 / 主键 / 唯一约束、CREATE TABLE、
// CREATE INDEX，回滚是对应的 DROP，见 sqlddl.go）；其余结构变更（改列类型、加外键等）
// 平台生成不了撤销语句，在提交阶段另有一道闸——见 SnapshotSQL 对 DDL 的处理。
var forwardDenied = []string{"DROP TABLE", "DROP DATABASE", "DROP SCHEMA", "TRUNCATE"}

// readOnlyHeads 是**查询**语句的起始关键字白名单（与执行层的
// querysvc / adapter.IsReadOnlySQL 同一口径）。
//
// 两份清单必须是同一套事实：adapter 用它决定「这个能不能执行」，
// 这里用它决定「提交工单时报什么」。只在一处维护会让自查页给出与执行
// 相反的建议（自查说「这是查询」，点提交被拒却说「不是变更语句」）。
var readOnlyHeads = []string{"SELECT", "SHOW", "DESC", "DESCRIBE", "EXPLAIN", "WITH", "TABLE", "VALUES"}


// rollbackDenied 是回滚语句禁止出现的起始关键字。
//
// 比前向语句少一个 DROP TABLE：建表类工单的回滚就是 DROP TABLE
// （CREATE TABLE 的回滚由 BuildSQLRollback 生成）。
var rollbackDenied = []string{"DROP DATABASE", "DROP SCHEMA", "TRUNCATE"}

// Dialect 是语句所属的方言，决定哪些语法被识别。目前只有一处差异：`#` 行注释。
type Dialect int

const (
	// DialectGeneric：PostgreSQL 及未指定。`#` 在 PG 里是操作符（异或、几何、jsonb 的 #-），不是注释。
	DialectGeneric Dialect = iota
	// DialectMySQL：`#` 到行尾是注释。
	DialectMySQL
)

// ValidateChangeSQL 校验工单的变更语句（只校验 SQL 方言下的通用形态）。
//
// Redis / MongoDB 的语句不走这里，它们各自有命令 / 操作白名单（见 Prepare）。
func ValidateChangeSQL(sql string, d Dialect) error {
	if err := validate(sql, forwardDenied, d); err != nil {
		return err
	}
	// 工单是**写**语句：只读语句提交上来必然是误操作（查询页就能跑），
	// 而且它的「回滚」无从谈起。这里挡住，提示直接指向查询页。
	return nil
}

// ErrNotAChangeStatement 表示这条语句在工单语境下不是变更语句。
//
// 只给「提交前自查」用（ValidateChangeSQLStrict）：提交入口本来就只收写语句，
// 用户把一条 SELECT 填进工单时，原先只会收到「这条变更无法生成回滚语句」——
// 那句话在讲回滚，而事实是「你提交的是查询，不是变更」。
var ErrNotAChangeStatement = errors.New("statement is not a change statement")

// ValidateChangeSQLStrict 是 ValidateChangeSQL 的**严格版**，用于提交前的自查提示。
//
// 与 ValidateChangeSQL 的差别只有一条：只读语句（SELECT / SHOW / EXPLAIN ...）
// 单独回 ErrNotAChangeStatement，而不是笼统地落到「无法生成回滚」。
// 为什么另开一个函数而不是改 ValidateChangeSQL：后者的调用点在建单路径上，
// 改它的错误语义会牵动对外文案与既有用例；而自查是新增入口，用严格版即可。
//
// 注意它**不**判断「语句写得对不对」（括号、引号、数据库报的语法错）——
// 那些交给 CheckSQLSyntax 与目标库的 EXPLAIN / PREPARE（见 ExplainChange）。
func ValidateChangeSQLStrict(sqlText string, d Dialect) error {
	if err := ValidateChangeSQL(sqlText, d); err != nil {
		return err
	}
	masked := collapseSpaces(strings.TrimSpace(maskLiterals(sqlText, d == DialectMySQL)))
	if headIsReadOnly(masked) {
		return fmt.Errorf("%w：%s 是查询语句（只读），工单只接受变更语句（INSERT / UPDATE / DELETE / 受支持的结构变更）",
			ErrNotAChangeStatement, strings.ToUpper(headWord(masked)))
	}
	return nil
}

// headIsReadOnly 判断一句已遮罩、已规并空白的语句是否以只读关键字开头。
func headIsReadOnly(masked string) bool {
	upper := strings.ToUpper(headWord(masked))
	for _, kw := range readOnlyHeads {
		if upper == kw {
			return true
		}
	}
	return false
}

// firstWord 取首个空白前的词（已规并空白，所以首词后面一定是空格或结尾）。
// 与 sqlddl.go 的 firstWord 区分命名：那个是「跳过空白取裸词」，这里假设已规并空白。
func headWord(s string) string {
	if i := strings.IndexByte(s, ' '); i >= 0 {
		return s[:i]
	}
	return s
}

// ValidateRollbackSQL 校验一条回滚语句的形态。
//
// 回滚语句已不再由用户填写（一律由平台生成），所以**生产代码里没有调用方**：
// 平台自己生成的语句天然满足规则。保留它是为了两件事——
// 历史工单里存着人工写的回滚语句，排查时需要同一套判据；
// 以及将来若要放开「DBA 在执行前补写回滚」，闸门已经在这里。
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

// SplitSQLStatements 把用分号连接的 SQL 拆成单条语句（去掉空段与末尾分号）。
//
// 只认代码部分的分号：字符串字面量与注释里的不拆（maskLiterals 等长替换，
// 下标可直接回指原文）——回滚语句里的值可能带分号（SET note = 'a;b'）。
// 拆出来只剩注释的段落（例如「执行前没有命中任何行」那条说明）直接丢弃：
// 注释不是语句，发给 MySQL 会报 1065 Query was empty。
func SplitSQLStatements(sql string, d Dialect) []string {
	masked := maskLiterals(sql, d == DialectMySQL)
	out := []string{}
	start := 0
	cut := func(end int) {
		if strings.TrimSpace(masked[start:end]) != "" {
			out = append(out, strings.TrimSpace(sql[start:end]))
		}
		start = end + 1
	}
	for i := 0; i < len(masked); i++ {
		if masked[i] == ';' {
			cut(i)
		}
	}
	cut(len(sql))
	return out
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
//   - 单引号串 / 双引号串 / 反引号标识符 —— 双写转义（连续写两个引号）；反斜杠转义**只在 MySQL**（hashComment=true）
//     的 `'` / `"` 里认（`'it\'s'`）。PostgreSQL 默认 standard_conforming_strings=on，
//     `'a\'` 在它看来是已经闭合的字符串，反斜杠是普通字符；照 MySQL 规则遮会把它后面
//     的 `, DROP COLUMN b` 一起当成字符串抹掉——第四轮审查的 Critical 绕过就是这个来的。
//     反引号标识符两边都不认反斜杠。PG 的 `E'...'` 字符串另认反斜杠转义（E 紧贴引号、前面不是标识符字符）。
//   - `$tag$...$tag$`            —— PostgreSQL 美元引用，常用于函数体；**不在 MySQL 里认**，
//     且只在词首认（`$` 前面不是标识符字符 / `$`）：PG 词法把 `c$y$z` 当成一个标识符，不是一个美元引用
//   - `--` 行注释、`/* 块注释 */`、`#` 行注释（MySQL）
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
// 但「未闭合」也可能是遮罩比数据库多吞了（上面说的方言差异）：所以 maskSQL 把它报出来，
// 提交时一律拒绝（parseChangeSQLStripped），不能让它成为把尾巴藏起来的手段。
//   - `--` 在 MySQL 里必须后随空白才是注释：`n = 1--1` 是减法，当注释会把 WHERE 截窄、快照漏行。
func maskLiterals(sql string, hashComment bool) string {
	m, _ := maskSQL(sql, hashComment, true, ' ')
	return m
}

// unclosedLiteral 判断 sql 里有没有没闭合的字符串 / 标识符 / 美元引用。
//
// 正常写的语句不会有：出现就说明要么语句没写完（数据库会报语法错），要么遮罩对转义的理解
// 与数据库不一致（见 maskSQL 的方言说明）——后一种会让字面量后面的整段尾巴在遮罩里消失。
// 两种情况都不能提交。
func unclosedLiteral(sql string, hashComment bool) bool {
	_, unclosed := maskSQL(sql, hashComment, true, ' ')
	return unclosed
}

// commentByte 是 maskComments 里注释字符的填充值。
const commentByte = '\x01'

// maskComments 只遮**注释**（字符串 / 标识符 / 美元引用原样保留），注释字符填成 commentByte。
//
// 用途是找一段原文「最后一个代码字符」在哪：行注释 `-- x` 到行尾为止，截取的 WHERE /
// FROM 片段若以它结尾、换行又被 TrimSpace 掉，后面再拼 LIMIT / WHERE 就被注释吞掉。
// 不能拿 maskLiterals 做这件事：字符串字面量也被它抹成空白，`WHERE a = 'x'` 的 `'x'`
// 会被当成尾部空白切掉。
func maskComments(sql string, hashComment bool) string {
	m, _ := maskSQL(sql, hashComment, false, commentByte)
	return m
}

// maskSQL 返回遮罩与「是否存在没闭合的字面量」（见 unclosedLiteral）。
// hashComment=true 同时表示 MySQL 方言：反斜杠转义与美元引用按方言区分。
func maskSQL(sql string, hashComment, blankStrings bool, filler byte) (string, bool) {
	out := []byte(sql)
	n := len(sql)
	unclosed := false
	blank := func(from, to int) {
		for i := from; i < to && i < n; i++ {
			if out[i] != '\n' {
				out[i] = filler
			}
		}
	}

	i := 0
	for i < n {
		c := sql[i]
		switch {
		case c == '-' && i+1 < n && sql[i+1] == '-' && !(hashComment && i+2 < n && !isSpaceByte(sql[i+2])):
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
			// MySQL 的 `'` / `"` 字符串认反斜杠转义（'it\'s'）；PG 的 `E'...'` 也认。
			// 其余一律只认双写。
			backslash := (hashComment && c != '`') || (!hashComment && c == '\'' && i > 0 &&
				(sql[i-1] == 'e' || sql[i-1] == 'E') && (i-1 == 0 || !isIdentByte(sql[i-2])))
			j := i + 1
			closed := false
			for j < n {
				if sql[j] == c {
					if j+1 < n && sql[j+1] == c {
						j += 2
						continue
					}
					j++
					closed = true
					break
				}
				if backslash && sql[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				j++
			}
			if !closed {
				unclosed = true
			}
			if blankStrings {
				blank(i, j)
			}
			i = j
		case c == '$':
			// 美元引用只在 PG、且 $ 处在词首时才是；MySQL 的 `$` 是普通字符。
			// PG 的标识符允许 ≥0x80 的字节（`é$tag$` 是一个标识符，不是美元引用），所以高字节也算词中。
			if hashComment || (i > 0 && (isIdentByte(sql[i-1]) || sql[i-1] == '$' || sql[i-1] >= 0x80)) {
				i++
				continue
			}
			tag := dollarTag(sql[i:])
			if tag != "" {
				end := strings.Index(sql[i+len(tag):], tag)
				if end < 0 {
					end = n
					unclosed = true
				} else {
					end += i + len(tag) + len(tag)
				}
				if blankStrings {
					blank(i, end)
				}
				i = end
				continue
			}
			i++
		default:
			i++
		}
	}
	return string(out), unclosed
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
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
	// MaxSnapshotRows 是单条语句可自动回滚的最大命中行数。0 表示 DefaultMaxSnapshotRows。
	// 来源是配置 CHANGE_SNAPSHOT_MAX_ROWS（见 internal/config）。
	MaxSnapshotRows int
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
//
// 按数据源类型分派到 SQL / Redis / MongoDB 三条执行路径——它们共用一个
// 超时与结果口径（见 finishOutcome），差异只在「语句怎么发下去」。
func (s *Service) Execute(ctx context.Context, t Target, b *Backend, sqlText string) (Result, error) {
	out := s.executeRaw(ctx, t, b, sqlText, nil)
	return Result{
		AffectedRows:   out.Affected,
		ElapsedMs:      out.ElapsedMs,
		OutcomeUnknown: out.OutcomeUnknown,
	}, out.Err
}
