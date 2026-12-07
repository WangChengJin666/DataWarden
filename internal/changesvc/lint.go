package changesvc

import (
	"errors"
	"fmt"
	"strings"
)

// 语句的**离线**检查：不连目标库，只看文字本身能不能构成一条像样的语句。
//
// 为什么需要它：平台上「这条语句对不对」原本只有两道判据——
//   - 提交工单时的形态校验（ValidateChangeSQL / Prepare）：只判条数、禁止关键字、
//     命令白名单，对 `SELEC * FORM t` 这种拼写/语法错误一律放行；
//   - 真正执行时才由目标库报错：那时工单已经审批通过，错语句变成一张失败的工单。
//
// 查询页同理：「执行」是唯一能发现语法错的动作，用户写错一个字母也要真跑一次。
//
// 所以这里补一层**故意粗**的检查：只报「必然错」的形态，抓不到就是放过。
// 收益不对称——漏报只是退回原来的行为（提交后才报），误报会把一条本来能跑的
// 语句挡在门外，所以宁可少报。
//
// 判据全部落在「数据库不可能接受」的形态上：
//   - 引号 / 括号没闭合           → 词法层就断了，任何方言都不接受
//   - 逗号后直接结束             → 表达式缺右操作数（`SELECT a, FROM t`）
//   - 括号内只剩逗号             → 同上（`f(a,)`）
//   - FROM / JOIN / INTO 之后没有东西 → 缺表名
//   - 左括号后直接结束           → 子查询 / 函数参数没写完
//
// 明确的**不检查**（列名是否存在、类型是否匹配、函数是否存在、关键字拼写）：
// 那些要么需要连库，要么需要一份与目标库版本绑定的关键字表，都超出了「粗检查」的边界。

// SyntaxIssue 是离线检查发现的一处问题。
//
// Offset 是问题位置在**语句原文**里的字节偏移，前端据此把光标放到出错处。
// 拿不到位置时（例如「语句为空」）为 0。
type SyntaxIssue struct {
	// Message 是给用户看的中文说明。
	Message string
	// Offset 是字节偏移，指向问题所在字符的起点。
	Offset int
	// Hint 是可选的补充说明（例如「LIKE 'a%' 这类模式串要写在引号里」）。
	Hint string
}

// CheckSQLSyntax 检查一条 SQL 语句的「不可能通过」形态（见文件头说明）。
//
// dialect 决定字面量规则（MySQL 的 `#` 是注释、`'` / `"` 认反斜杠转义），
// 与后端 maskSQL 保持同一口径：这里复用同一个扫描器，不另写一套词法——
// 遮罩规则一旦两处不一致，就会出现「平台说引号没闭合、数据库说没有」。
//
// 返回 nil 表示没发现问题（不代表语句一定能执行）。
func CheckSQLSyntax(sqlText string, d Dialect) *SyntaxIssue {
	hash := d == DialectMySQL
	trimmed := strings.TrimSpace(sqlText)
	if trimmed == "" {
		return &SyntaxIssue{Message: "语句为空"}
	}
	// 只有注释（`-- 改个状态`）也是空语句：数据库执行会报 Query was empty。
	if strings.TrimSpace(maskLiterals(sqlText, hash)) == "" {
		return &SyntaxIssue{Message: "语句里只有注释，没有可执行的语句"}
	}

	// 先跑逐字符扫描：引号 / 括号成对与「逗号后直接结束」都在这里判。
	// 未闭合一律报——交给数据库也只会报同一个错，而且报错还把整段尾巴吃掉。
	if iss := scanSQLSyntax(sqlText, d); iss != nil {
		return iss
	}

	// 再按代码部分（字符串与注释已遮成空白，下标仍与原文一致）判「缺东西」的形态。
	masked, _ := maskSQL(sqlText, hash, true, ' ')
	return checkMissingClause(masked)
}

// scanSQLSyntax 逐字符扫描，返回第一处结构性问题。
//
// 只做括号栈与引号配对：这两件事在词法层就能确定，与方言无关的部分
// 直接按 maskSQL 的规则走（同一份转义判据）。
func scanSQLSyntax(sqlText string, d Dialect) *SyntaxIssue {
	hash := d == DialectMySQL
	n := len(sqlText)

	// 括号栈存左括号的偏移；不区分 ()/[]/{}：混用也要报，但报「括号顺序不对」
	// 比「少一个 )」更接近真相，所以单独判。
	type openBracket struct {
		ch  byte
		pos int
	}
	var stack []openBracket

	// lastComma 是「最近一个还没被消费的逗号」的位置。逗号后面只要出现任何一个
	// 非空白的代码字符（或一个右括号），它就失效。扫描结束时它还有效，就说明
	// 语句以逗号结尾：`SELECT a,` / `f(a,`。
	//
	// 用「失效」而不是「检查右括号前一个字符」，是为了同时覆盖两种形态：
	// `f(a, b,)` 的逗号在右括号处失效之前先被 `)` 判为未消费 → 报「逗号后面缺少内容」，
	// 而 `f(a,)` 同理，报的位置正好是那个多余的逗号。
	lastComma := -1
	// lastIdent / lastIdentPos 是扫描过程中最后一个「完整的标识符词」及其起点。
	// 只在标识符结束时更新，所以空白、注释不会把它冲掉：
	// `SELECT id FROM -- 缺表` 的最后一段标识符仍是 FROM。
	lastIdent := ""
	lastIdentPos := 0
	// afterCommaIdent / afterCommaIdentDepth / afterCommaCommaPos 记「**紧跟在逗号后面**的那个
	// 标识符」。它与 lastIdent 是两个不同的事实：
	//   - lastIdent 是整条语句最后一个词（`SELECT id, name, FROM t` 里是 t）；
	//   - afterCommaIdent 是逗号右边第一个词（同一条里是 FROM）。
	// 判「逗号后面直接跟子句关键字」只能用后者——用 lastIdent 会被语句末尾的词覆盖，
	// 于是这条判据永远不触发。
	afterCommaIdent := ""
	afterCommaCommaPos := -1
	afterCommaIdentDepth := 0
	// commaPending 是「刚刚遇到、还没有被后面的 token 消费」的逗号位置。
	//
	// 它取代了早期版本里的 wordEndsComma 布尔标记：那个标记要在**每一种**能构成
	// 操作数的分支里手工复位（引号、数字、美元引用、`*`、括号……），漏一处就会
	// 把合法语句判成「逗号后面缺内容」。实测漏掉后 `SELECT a, 'x' FROM t`、
	// `SELECT a, 1 FROM t`、`UPDATE t SET a='x', b=2` 全部误报。
	//
	// 改成「位置 + 只在真正遇到 token 时消费」后，漏复位的风险只剩一处：
	// 消费点统一在下面 `if commaPending >= 0` 那一段。
	commaPending := -1
	// 括号深度：FROM / VALUES 这类关键字只在 0 层表示「列表结束」，
	// 括号里的 `(1, 2)` 后面跟 VALUES 是正常写法。
	depth := 0

	i := 0
	for i < n {
		c := sqlText[i]
		switch {
		// ---- 注释：跳到结尾（与 maskSQL 同规则）----
		case c == '-' && i+1 < n && sqlText[i+1] == '-' && !(hash && i+2 < n && !isSpaceByte(sqlText[i+2])):
			i = skipLine(sqlText, i)
			continue
		case hash && c == '#' && (i+1 >= n || sqlText[i+1] != '>'):
			i = skipLine(sqlText, i)
			continue
		case c == '/' && i+1 < n && sqlText[i+1] == '*':
			// 块注释：MySQL 与 PG 都不支持嵌套，第一个 */ 即结束
			end := strings.Index(sqlText[i+2:], "*/")
			if end < 0 {
				return &SyntaxIssue{
					Message: "块注释 /* 没有闭合",
					Offset:  i,
					Hint:    "补上对应的 */；平台与数据库都按第一个 */ 结束注释，不支持嵌套",
				}
			}
			i = i + 2 + end + 2
			continue

		// ---- 引号字面量 / 标识符：必须成对（maskSQL 同一套转义规则）----
		case c == '\'' || c == '"' || c == '`':
			j, closed, unclosedPos := scanQuoted(sqlText, i, hash)
			if !closed {
				return &SyntaxIssue{
					Message: quoteUnclosedMessage(c, hash),
					Offset:  unclosedPos,
					Hint:    quoteUnclosedHint(sqlText, unclosedPos),
				}
			}
			i = j
			lastComma = -1
			commaPending = -1
			continue

		// ---- 美元引用（仅 PG）：$tag$ ... $tag$ ----
		case c == '$':
			if !hash && (i == 0 || (!isIdentByte(sqlText[i-1]) && sqlText[i-1] != '$' && sqlText[i-1] < 0x80)) {
				if tag := dollarTag(sqlText[i:]); tag != "" {
					end := strings.Index(sqlText[i+len(tag):], tag)
					if end < 0 {
						return &SyntaxIssue{
							Message: "美元引用 " + tag + " 没有闭合",
							Offset:  i,
							Hint:    "补上结尾的 " + tag + "；函数体用美元引用时首尾标签必须完全一致",
						}
					}
					i = i + len(tag) + end + len(tag)
					lastComma = -1
					commaPending = -1
					continue
				}
			}
			i++

		// ---- 括号 ----
		//
		// 只在 `(` / `)` 上做配对。`[` `]` `{` `}` 不参与：PostgreSQL 的数组下标
		// `arr[1]`、数组字面量 `'{1,2}'::int[]`、JSON 路径、以及 MySQL 的
		// `col->'$.a'` 里它们都不是括号组，压栈会立刻误报「多了一个 ]」，
		// 那是把一条完全合法的语句挡在门外——误报的代价远大于漏报。
		case c == '(':
			stack = append(stack, openBracket{ch: c, pos: i})
			depth++
			// 左括号本身就是一个操作数，逗号在这里被消费（`f(g()),` 里的第一个逗号）
			lastComma = -1
			// 括号内的逗号不能与括号外的关键字串联：`coalesce(a, b, 0) FROM t`
			// 里 `0)` 之后的 FROM 不是「逗号右边」的那个词。
			commaPending = -1
			i++

		case c == ')':
			if len(stack) == 0 {
				return &SyntaxIssue{
					Message: "多了一个 )",
					Offset:  i,
					Hint:    "检查前面的左括号是不是漏写了",
				}
			}
			top := stack[len(stack)-1]
			if !bracketMatch(top.ch, c) {
				return &SyntaxIssue{
					Message: fmt.Sprintf("括号不配对：%c 对应的是 %c，这里却是 %c", top.ch, matchingBracket(top.ch), c),
					Offset:  i,
				}
			}
			// `f(a,)` / `(a, )`：右括号紧跟在逗号之后，说明缺了最后一个元素。
			// 必须先于「逗号失效」判，否则这一支就永远走不到了。
			if lastComma >= 0 {
				return &SyntaxIssue{
					Message: "逗号后面缺少内容（括号里少了一项）",
					Offset:  lastComma,
					Hint:    "删掉括号里多余的逗号，或补上缺的这一项",
				}
			}
			stack = stack[:len(stack)-1]
			depth--
			// 同上：`f(a, b)` 后面的词不是「逗号右边」的那个词。
			commaPending = -1
			i++

		// ---- 逗号：记录位置，之后若什么都没接上就报错 ----
		case c == ',':
			// 连续两个逗号（`SELECT a,, b`）：上一个逗号还没被任何东西消费，
			// 说明中间那一项是空的。数据库必然报语法错误，属于「必然错」形态。
			if commaPending >= 0 {
				return &SyntaxIssue{
					Message: "连续出现两个逗号，中间少了一项",
					Offset:  i,
					Hint:    "删掉多余的逗号，或补上缺的这一项",
				}
			}
			lastComma = i
			commaPending = i
			i++

		// ---- 空白 / 换行：不影响判定 ----
		case isSpaceByte(c):
			i++

		default:
			// 非标识符的代码字符（数字、`*`、运算符……）本身就是「逗号后面的内容」，
			// 在这里消费掉待定的逗号。
			//
			// **标识符首字符不能在这里清**：一个词的结束要等下一位不是标识符字节时
			// 才能确认（见下面的记录块），此时清掉就再也判不到
			// 「逗号后直接跟子句关键字」，那正是整条判据的核心。
			lastComma = -1
			if !isIdentByte(c) {
				commaPending = -1
			}
			i++
		}
		// 记下最后一个「非空白代码字符」的标识符起点：判 `FROM` / `WHERE` 之后是否还有内容
		// 靠它，而不是靠 `lastWord`——`SELECT id FROM` 的最后一段是 FROM 本身，
		// 但 `SELECT id FROM   ` 的末尾是空白，位置要落在 FROM 上。
		if i > 0 && isIdentByte(sqlText[i-1]) && (i >= n || !isIdentByte(sqlText[i])) {
			if j := identStartBefore(sqlText, i); j >= 0 {
				lastIdent = sqlText[j:i]
				lastIdentPos = j
				if commaPending >= 0 {
					// 逗号右边的第一个词：只记最外层那一个（括号内的是函数参数 / 子查询）。
					if depth == 0 {
						afterCommaIdent = lastIdent
						afterCommaIdentDepth = depth
						afterCommaCommaPos = commaPending
					}
					commaPending = -1
				}
			} else if segStart := identRunStart(sqlText, i); segStart >= 0 && isDigitByteAt(sqlText, segStart) {
				// 以数字开头的字面量段（`1`、`1.5`、`0x1F`）不是标识符
				// （identStartBefore 对这类返回 -1），但它确实是逗号后面的内容。
				// 判据要看**整段回溯出来的起点**是否属于数字：只看末位字符时
				// `0x1F` 的末位是 F，会被当成普通标识符，commaPending 就残留下来，
				// 于是 `SELECT a, 0x1F FROM t` 被误报「FROM 前面多了逗号」。
				commaPending = -1
			}
		}
	}

	// 扫完还有没闭合的括号：报最外层那个（它的偏移最小、最可能是漏写的那处）
	if len(stack) > 0 {
		top := stack[len(stack)-1]
		return &SyntaxIssue{
			Message: fmt.Sprintf("括号没有闭合：这里缺少对应的 %c", matchingBracket(top.ch)),
			Offset:  top.pos,
		}
	}
	// `SELECT id, name, FROM t`：逗号后面紧跟一个子句关键字，说明列表少了一项。
	//
	// 判据是**词法层的确凿事实**（逗号与 FROM 相邻），不涉及任何语义猜测，
	// 所以不会误报 `INSERT INTO t (a, b) VALUES (1, 2)` 这类正常写法——
	// 那里面逗号后面跟的是 b / 2，不是子句关键字。
	//
	// 为什么这条比「最后一个词是 FROM 且后面没内容」更强：后者在
	// `FROM` 正常出现在句中的语句里从不成立，只在语句结尾成立；
	// 而本判据要求**前面紧挨着逗号**，与子查询、CTE、函数参数都不冲突。
	if afterCommaIdent != "" && afterCommaIdentDepth == 0 && isClauseKeyword(afterCommaIdent) {
		return &SyntaxIssue{
			Message: fmt.Sprintf("逗号后面缺少内容：%s 前面多了一个逗号", strings.ToUpper(afterCommaIdent)),
			Offset:  afterCommaCommaPos,
			Hint:    "删掉该关键字前面那个多余的逗号",
		}
	}
	// 语句以逗号结尾（`SELECT a,` / 参数列表 `f(a,`）：表达式缺右半边。
	// 这条必须放在括号检查之后：`f(a,` 同时缺右括号，先报括号更准确。
	if lastComma >= 0 {
		return &SyntaxIssue{
			Message: "逗号后面缺少内容（语句在这里就结束了）",
			Offset:  lastComma,
			Hint:    "删掉多余的逗号，或补齐逗号后面的列 / 值",
		}
	}
	// 关键字后面没有内容：用扫到的最后一个标识符判，而不是重新从结尾取词。
	//
	// 这一支要求「语句以该关键字结束」。`SELECT id FROM t` 的最后一段标识符
	// 是 t，天然不成立；只有 `SELECT id FROM` 这种真的缺表名的才命中。
	if lastIdent != "" {
		upper := strings.ToUpper(lastIdent)
		for _, kw := range needTableKeywords {
			if upper == kw {
				return &SyntaxIssue{Message: fmt.Sprintf("%s 后面缺少表名", kw), Offset: lastIdentPos}
			}
		}
		for _, kw := range needExprKeywords {
			if upper == kw {
				return &SyntaxIssue{Message: fmt.Sprintf("%s 后面缺少条件或表达式", kw), Offset: lastIdentPos}
			}
		}
	}
	return nil
}

// isClauseKeyword 判断某个词是不是一个**不可能紧跟在逗号后面**的子句关键字。
//
// 清单刻意收窄：只列那些一旦出现在逗号右边就一定是「列表少了一项」的词。
// ON 不在里面——`ON` 前面出现逗号在 `ALTER TABLE ... , ADD CONSTRAINT` 之类
// 的语法里不成立，但 `SELECT ... , ON` 也确实是错的；不放它是为了让判据
// 只覆盖「必然错」的形态（见文件头的取舍）。
func isClauseKeyword(word string) bool {
	switch strings.ToUpper(word) {
	case "FROM", "WHERE", "GROUP", "ORDER", "HAVING", "LIMIT", "OFFSET",
		"UNION", "INTERSECT", "EXCEPT", "JOIN", "INNER", "LEFT", "RIGHT",
		"WINDOW", "VALUES", "INTO", "SET":
		return true
	}
	return false
}

// identStartBefore 返回 end 处标识符的起点（end 是标识符之后的下标）；不是标识符返回 -1。
func identStartBefore(s string, end int) int {
	i := end
	for i > 0 && isIdentByte(s[i-1]) {
		i--
	}
	if i == end {
		return -1
	}
	// 纯数字不是「词」：`LIMIT 10` 的最后一段是 10，不该覆盖前面的标识符。
	if c := s[i]; c >= '0' && c <= '9' {
		return -1
	}
	return i
}

// identRunStart 返回 end 处「标识符字节连续段」的起点，不判它是不是一个词。
//
// 与 identStartBefore 的差别：它对纯数字段也返回起点，让调用方能判断
// 「这一段是不是以数字开头」（数字字面量在 SQL 里算操作数，但不是词）。
func identRunStart(s string, end int) int {
	i := end
	for i > 0 && isIdentByte(s[i-1]) {
		i--
	}
	if i == end {
		return -1
	}
	return i
}

// isDigitByteAt 报告 s[i] 是否是十进制数字（i 越界时为 false）。
func isDigitByteAt(s string, i int) bool {
	return i >= 0 && i < len(s) && s[i] >= '0' && s[i] <= '9'
}

// scanQuoted 从 start（引号位置）扫到配对的闭合引号，返回闭合后的下一个下标。
//
// closed=false 时 third 返回**起始引号**的位置：报错时指着开引号，
// 比指到行尾更有用（用户要去找哪一处没闭合）。
// 转义规则与 maskSQL 完全一致：MySQL 的 ' 与 " 认反斜杠；PG 只认 E'' 前缀的 '';
// 反引号两边都不认反斜杠。
func scanQuoted(sqlText string, start int, hash bool) (next int, closed bool, at int) {
	c := sqlText[start]
	backslash := (hash && c != '`') || (!hash && c == '\'' && start > 0 &&
		(sqlText[start-1] == 'e' || sqlText[start-1] == 'E') &&
		(start-1 == 0 || !isIdentByte(sqlText[start-2])))
	j := start + 1
	for j < len(sqlText) {
		if sqlText[j] == c {
			// 双写转义：'' / "" / ``
			if j+1 < len(sqlText) && sqlText[j+1] == c {
				j += 2
				continue
			}
			return j + 1, true, start
		}
		if backslash && sqlText[j] == '\\' && j+1 < len(sqlText) {
			j += 2
			continue
		}
		j++
	}
	return len(sqlText), false, start
}

func quoteUnclosedMessage(c byte, hash bool) string {
	switch {
	case c == '`':
		return "反引号标识符没有闭合"
	case hash:
		return fmt.Sprintf("字符串引号 %c 没有闭合", c)
	case c == '"':
		// PG 里双引号是标识符，不是字符串：说清楚，否则用户会去检查“字符串”
		return "双引号标识符没有闭合"
	default:
		return "字符串引号 ' 没有闭合"
	}
}

// quoteUnclosedHint 针对最常见的两种成因给提示，其余不猜。
//
// 反斜杠是这里最值得多说一句的：同一份语句在 MySQL 里 `'\'` 是闭合的、
// 在 PostgreSQL 里是**没闭合**的（标准字符串不认反斜杠转义）。用户从 MySQL
// 迁过来的语句十次有九次踩这个坑，但平台不能替他改（改了语义就变了）。
func quoteUnclosedHint(sqlText string, pos int) string {
	body := sqlText[pos+1:]
	if strings.Contains(body, `\'`) || strings.Contains(body, `\"`) {
		return "句子里出现了反斜杠转义：MySQL 认 \\' 转义，PostgreSQL 的普通字符串不认（要写成 '' 或 E'...'）。" +
			"请按目标库的方言改，或改用引号双写"
	}
	if strings.Count(body, "'")%2 == 1 {
		return "检查是否漏了一个单引号；字符串里的单引号要写成两个（''）"
	}
	return ""
}

func bracketMatch(open, close byte) bool {
	return (open == '(' && close == ')') || (open == '[' && close == ']') || (open == '{' && close == '}')
}

func matchingBracket(open byte) byte {
	switch open {
	case '(':
		return ')'
	case '[':
		return ']'
	case '{':
		return '}'
	}
	return '?'
}

// skipLine 跳到本行结尾（不含换行符本身）。
func skipLine(sqlText string, i int) int {
	if end := strings.IndexByte(sqlText[i:], '\n'); end >= 0 {
		return i + end
	}
	return len(sqlText)
}

// 需要在后面跟一个「东西」的子句关键字。
//
// 只列「后面必须跟标识符 / 表达式」的那些：WHERE、SET、GROUP BY 之类
// 后面缺内容时数据库报的是「语法错误」，但那种形态可能是用户正写到一半，
// 报出来价值不大（而且 HAVING 1 这种也算合法）。
var (
	// 后面必须跟表引用
	needTableKeywords = []string{"FROM", "JOIN", "INTO", "UPDATE"}
	// 后面必须跟表达式
	//
	// ON 不在里面：`CREATE INDEX ... ON t (...)` 与 `CREATE TABLE ... ON COMMIT ...`
	// 也以 ON 开头，判不了——只靠后缀判会误报。
	needExprKeywords = []string{"WHERE", "SET", "HAVING"}
)

// checkMissingClause 在已遮罩的代码文本上判「关键字后面什么都没有」。
//
// masked 里字符串与注释已变空白，只留代码；下标与原文一致。
// 判据：关键字之后除空白外没有别的代码字符（即语句在此结束）。
// 只判「到结尾都没有内容」这一种——`WHERE 1 ORDER BY 2` 之类交给数据库。
func checkMissingClause(masked string) *SyntaxIssue {
	code := strings.TrimRight(masked, " \t\r\n")
	if code == "" {
		return nil
	}
	// 去掉结尾的分号与分号前的空白，再判
	for {
		trimmed := strings.TrimRight(code, " \t\r\n")
		if strings.HasSuffix(trimmed, ";") {
			code = strings.TrimRight(trimmed[:len(trimmed)-1], " \t\r\n")
			continue
		}
		code = trimmed
		break
	}
	if code == "" {
		return nil
	}
	// 结尾必须是一个「词」的末尾：取最后一个标识符
	last, ok := lastWord(code)
	if !ok {
		return nil
	}
	upper := strings.ToUpper(last.word)
	for _, kw := range needTableKeywords {
		if upper == kw {
			return &SyntaxIssue{
				Message: fmt.Sprintf("%s 后面缺少表名", kw),
				Offset:  last.pos,
			}
		}
	}
	for _, kw := range needExprKeywords {
		if upper == kw {
			return &SyntaxIssue{
				Message: fmt.Sprintf("%s 后面缺少条件或表达式", kw),
				Offset:  last.pos,
			}
		}
	}
	return nil
}

type wordAt struct {
	word string
	pos  int
}

// lastWord 取字符串末尾的最后一个标识符（字母、数字、下划线；不以数字开头）。
// ok=false 表示末尾不是标识符（例如以右括号或字面量结尾）。
func lastWord(s string) (wordAt, bool) {
	end := len(s)
	i := end
	for i > 0 {
		c := s[i-1]
		if isIdentByte(c) {
			i--
			continue
		}
		break
	}
	if i == end {
		return wordAt{}, false
	}
	return wordAt{word: s[i:end], pos: i}, true
}

// LintErrors 把多处问题汇总成一条 error（给调用方统一用 error 返回）。
//
// 与 ValidateChangeSQL 的 error 口径不同：那边的 error 带哨兵供 errors.Is 判定，
// 这里只给「给人看的说明」，调用方不需要按类型分流（前端一律显示原文）。
func LintErrors(issues []SyntaxIssue) error {
	if len(issues) == 0 {
		return nil
	}
	parts := make([]string, 0, len(issues))
	for _, it := range issues {
		parts = append(parts, it.Message)
	}
	return errors.New(strings.Join(parts, "；"))
}
