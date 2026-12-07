package adapter

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// 语句的**连库**语法校验：把语句交给目标库自己解析一次，但不让它生效。
//
// 与 changesvc 里的离线检查分工不同：
//   - 离线检查（`CheckSQLSyntax`）只看文字形态，抓「引号没闭合」「FROM 后面没表名」，
//     不连库、也看不到表名和列名对不对；
//   - 这里借数据库的解析器判「这条语句在它眼里能不能成立」，能抓出
//     `SELEC * FORM t`、表名写错、列名写错、类型不匹配这类只有库才知道的问题。
//
// 为什么不直接执行：校验发生在**用户还在写的时候**，一秒一次都不奇怪。
// 真执行意味着把一条 DELETE 当成「校验」发出去。
//
// 两种方言的「只解析不执行」手段不同：
//   - PostgreSQL：PREPARE 只做解析与计划，不执行；DEALLOCATE 立刻释放。
//     PREPARE 在扩展协议下会拒绝 `CREATE INDEX CONCURRENTLY` 这类不能进预编译的语句，
//     那类语句会被报成语法错误——这是可接受的代价（误报方向是「多报一条，
//     用户点执行就发现没问题」，而不是「挡住了一条本来能跑的语句」把工单提交拦死）。
//   - MySQL：EXPLAIN 会完整解析语句并给出执行计划，但不执行。
//     EXPLAIN 对大多数语句可用；`CREATE TABLE` / `ALTER` 这类 DDL 在 MySQL 上
//     不能用 EXPLAIN（8.0 起 EXPLAIN ANALYZE 也不行），此时退回「只看离线检查」。

// ErrSyntaxProbeUnsupported 表示该数据源类型不支持连库语法校验
// （Redis / MongoDB 不走 SQL 解析器；MongoDB 的语法由驱动在解析时判定）。
var ErrSyntaxProbeUnsupported = errors.New("datasource type does not support syntax probe")

// SyntaxProber 是「让目标库解析一条语句」的可选能力。
//
// 做成可选接口而不是塞进 Adapter：Redis 的 Adapter 根本不存在，
// 而 MySQL / PG 的实现细节（PREPARE / EXPLAIN）对上层没有意义。
type SyntaxProber interface {
	// ProbeSyntax 让目标库解析 sqlText。
	//
	// 返回 nil 表示目标库接受了这条语句（不代表执行一定成功：权限、
	// 锁、运行时约束都不在解析阶段暴露）。
	// 返回的错误里带目标库的原文，调用方应原样展示给用户——用户看
	// 「ERROR 1146: Table 'shop.orders' doesn't exist」比看
	// 「语句有语法错误」有用得多。
	ProbeSyntax(ctx context.Context, db, sqlText string) error
}

// ProbeSyntax 让目标库解析一条语句（见 SyntaxProber）。
//
// db 是目标库：MySQL 需要它（没有默认库时裸表名解析不了），
// PostgreSQL 忽略它（一条连接绑定一个 database）。
func ProbeSyntax(ctx context.Context, ad Adapter, db, sqlText string) error {
	p, ok := ad.(SyntaxProber)
	if !ok {
		return ErrSyntaxProbeUnsupported
	}
	return p.ProbeSyntax(ctx, db, sqlText)
}

// ProbeScript 逐条解析多条语句，返回第一条失败的下标与原因。
//
// 语句之间是独立的：一条失败不影响后面的（用户看到的是「第 3 条错了」，
// 而不是「整段有错」）。返回的 index 从 0 开始，调用方自行 +1 展示。
//
// 不支持连库校验的数据源返回 ErrSyntaxProbeUnsupported，调用方据此
// 只保留离线检查的结论。
func ProbeScript(ctx context.Context, ad Adapter, db string, stmts []string) (index int, err error) {
	for i, stmt := range stmts {
		if perr := ProbeSyntax(ctx, ad, db, stmt); perr != nil {
			if errors.Is(perr, ErrSyntaxProbeUnsupported) {
				return -1, perr
			}
			// MySQL 对 DDL 不支持 EXPLAIN 时会返回 1064 之外的错误（见 mysqlProbe）。
			// 那种情况不该算「用户的语句错」，由各方言的 ProbeSyntax 自己吞掉。
			return i, perr
		}
	}
	return -1, nil
}

// mysqlAdapter 实现 SyntaxProber：用 EXPLAIN 让 MySQL 解析语句。
//
// EXPLAIN 不执行语句，但会做完整的解析与权限检查——所以它同时能报出
// 「表不存在」「列不存在」「没有 SELECT 权限」这几类用户最常踩的问题。
//
// DDL 在 MySQL 上不能用 EXPLAIN（`EXPLAIN CREATE TABLE ...` 报 1064），
// 这时无法连库校验，**不报错**直接放过：让离线检查的结论生效。
// 判据是「错误码 1064 且语句以 DDL 关键字开头」——只看错误码会把真正的
// 语法错（同样是 1064）也放过，所以必须加上头词判定。
func (a *mysqlAdapter) ProbeSyntax(ctx context.Context, db, sqlText string) error {
	if db == "" {
		// 没有目标库：裸表名解析不出来，报的错全是 1046，与语句对错无关。
		return fmt.Errorf("%w: 没有指定目标库，无法连库校验", ErrTargetDatabase)
	}
	db2, err := a.dedicatedConn(ctx, db, 0)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrTargetDatabase, err)
	}
	defer db2.Close()
	if err := db2.PingContext(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrTargetDatabase, err)
	}

	// 行不计：EXPLAIN 的结果对校验无用，扫一行确保驱动把整个结果读掉。
	rows, err := db2.QueryContext(ctx, "EXPLAIN "+sqlText)
	if err != nil {
		if isDDLNotExplainable(sqlText, err) {
			return nil
		}
		return unwrapDriverError(err)
	}
	defer rows.Close()
	for rows.Next() {
		// 只为把结果读完，避免连接被提前还回池时留下未读结果
	}
	if err := rows.Err(); err != nil {
		return unwrapDriverError(err)
	}
	return nil
}

// pgAdapter 实现 SyntaxProber：用 PREPARE / DEALLOCATE 让 PG 解析语句。
//
// 用专用连接（`db.Conn`）而不是池上的 `db.Exec`：PREPARE 的作用域是**会话**，
// 在池上执行时 PREPARE 与 DEALLOCATE 可能落到两条不同连接上，
// DEALLOCATE 会报「prepared statement does not exist」，而那条 PREPARE
// 留在别人的连接里，直到会话结束才消失。
//
// 名字带上调用方的语句哈希没有意义：连接是专用的，固定名字不会撞。
func (a *pgAdapter) ProbeSyntax(ctx context.Context, _, sqlText string) error {
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire conn: %w", err)
	}
	defer conn.Close()

	const stmtName = "datawarden_syntax_probe"
	if _, err := conn.ExecContext(ctx, "PREPARE "+stmtName+" AS "+sqlText); err != nil {
		return unwrapDriverError(err)
	}
	// 释放失败不报错：语句已经被解析通过，残留一条 prepared statement
	// 只占这条连接的会话内存，连接归还池后下一次被复用时 PG 会自己处理。
	_, _ = conn.ExecContext(ctx, "DEALLOCATE "+stmtName)
	return nil
}

// isDDLNotExplainable 判断「EXPLAIN 报 1064 是因为这是 DDL，不是语句写错了」。
//
// 两个条件必须同时成立：错误码是 1064（语法错），且头词是 MySQL 的 DDL 关键字。
// 只看 1064 会把用户真写错的 DDL（`CREATE TABEL x`）也放过；只看头词会把
// 真正的 DDL 语法错（`CREATE TABLE`）报给用户，而它根本没法用 EXPLAIN 验。
//
// 取舍：宁可放过 DDL 的连库校验（离线检查仍在），也不给出「你的 CREATE TABLE
// 有语法错误」这种假警报——那会让用户无论如何都提交不了工单。
func isDDLNotExplainable(sqlText string, err error) bool {
	if !isMySQLSyntaxError(err) {
		return false
	}
	switch headWordOf(sqlText) {
	case "CREATE", "ALTER", "DROP", "TRUNCATE", "RENAME":
		return true
	}
	return false
}

// headWordOf 返回语句第一个词（大写），跳过开头的注释。
// 跳过注释用 IsReadOnlySQL 同一套规则，避免「注释开头」的语句判不出头词。
func headWordOf(sqlText string) string {
	s, ok := stripLeadingComments(sqlText)
	if !ok {
		return ""
	}
	end := 0
	for end < len(s) {
		c := s[end]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80 {
			end++
			continue
		}
		break
	}
	if end == 0 {
		return ""
	}
	return strings.ToUpper(s[:end])
}

// isMySQLSyntaxError 判断驱动返回的是不是 MySQL 的 1064（语法错误）。
//
// 必须走类型断言：错误原文里带 "Error 1064" 也满足，但拿不到码时
// 字符串匹配容易把「消息里恰好提到 1064」的别的情况算进来。
func isMySQLSyntaxError(err error) bool {
	var me *mysql.MySQLError
	if !errors.As(err, &me) {
		return false
	}
	// 1064 = ER_PARSE_ERROR。1149 等也算「语法类」，但它们是驱动层
	// 的多语句限制，不属于「这条语句写错了」，留在这里不覆盖。
	return me.Number == 1064
}

// unwrapDriverError 把驱动的错误拍平成一句给用户看的话。
//
// 不能只 return err：pgx 的语法错误包成 *pgconn.PgError，原文里含
// "ERROR: syntax error at or near "SELEC" (SQLSTATE 42601)"，前端展示时
// 这一整串是可读的；而 database/sql 会在前面再套一层 "query: "，纯噪音。
// 这里只摘掉最外层的操作前缀，其余原样保留。
func unwrapDriverError(err error) error {
	if err == nil {
		return nil
	}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return fmt.Errorf("%s (Error %d)", me.Message, me.Number)
	}
	msg := err.Error()
	// database/sql 的前缀形如 "query: " / "exec: " / "prepare: "
	for _, prefix := range []string{"query: ", "exec: ", "prepare: ", "sql: "} {
		if strings.HasPrefix(msg, prefix) {
			return errors.New(strings.TrimPrefix(msg, prefix))
		}
	}
	return err
}
