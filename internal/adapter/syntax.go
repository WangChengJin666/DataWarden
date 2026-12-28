package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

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

// probeTimeout 是单条语句做连库校验的时间上限。
//
// 为什么必须有：校验发生在用户「还在写」的时候，一次请求挂住几分钟是灾难。
// 而探测手段本身可能等很久——MySQL 的 `EXPLAIN` 要拿元数据锁，
// 目标表上有长事务时会排队；PG 的 `PREPARE` 也要等同样的锁。
// 没有上限时，一个卡住的探测会占住一条目标库连接与一个请求 goroutine，
// 用户反复重试就把目标库的可用连接数吃光。
//
// 3 秒是「够慢库用、又不至于让人以为页面卡死」的折中。超时按**探测失败**处理
// （见 ProbeSyntax 的 ErrProbeTimeout），由调用方降级为只做离线检查，
// 不能报成「你的语句有错」。
const probeTimeout = 3 * time.Second

// probeScriptBudget 是多语句校验的**总**时间预算。
//
// 单条 3 秒 × 100 条 = 5 分钟，而一次校验请求不该挂那么久（前端 600ms 防抖、
// 用户还在打字）。超出预算后剩下的语句不再探测，整批按「没验成」降级——
// 已探测的那部分结论仍然有效（ProbeScript 是遇到第一条失败就返回）。
//
// 取 6 秒：够两条慢语句串行跑完，又不会让请求长到用户以为卡死。
const probeScriptBudget = 6 * time.Second

// ErrProbeTimeout 表示探测超时：目标库在时限内没给出结论。
//
// 与业务错误分开：它不是「语句错」，也不是「连不上」，
// 而是「这次没验成」。前端据此降级为「基础检查通过」而不是「校验失败」。
var ErrProbeTimeout = errors.New("syntax probe timeout")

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
//
// **连接按批复用，不按语句重建**：MySQL 侧的探测要一条「USE 到目标库」的连接，
// 早期每条语句都 `sql.OpenDB` 新建一个池（再加一条 TCP 连接）。
// 一次校验最多 100 条语句时，那就是 100 个池 + 100 次握手——既慢，
// 又会在目标库上瞬间占住 100 条连接（早期版本没有上限，更糟）。
// 这里把池的创建提到循环外，所有语句共用一条池（MaxOpenConns=1 串行）。
func ProbeScript(ctx context.Context, ad Adapter, db string, stmts []string) (index int, err error) {
	return ProbeScriptInSchema(ctx, ad, db, "", stmts)
}

// ProbeScriptInSchema 与 ProbeScript 相同，但额外声明语句解析时要落在哪个
// PostgreSQL schema 上。
//
// 为什么需要：PG 的 PREPARE 在**连接的 search_path** 上解析裸表名，而
// 校验用的连接默认 search_path 只有 public。用户在非 public 的 schema 上
// 写裸表名（工单页的 PG 提示一直说「表名请自行带上前缀」，但裸表名配合
// search_path 是合法写法）时，校验会报「数据库拒绝了这条语句」——
// 把一条真实执行没问题的语句判死，直接挡住提交。
//
// schema 为空时行为与 ProbeScript 完全一致（其它类型不实现该能力，自动回落）。
func ProbeScriptInSchema(ctx context.Context, ad Adapter, db, schema string, stmts []string) (index int, err error) {
	// 总预算：单条 3 秒 × 100 条 = 5 分钟，一次校验请求不该挂那么久。
	// 用完预算后剩下的语句不再探测，整批降级为「没验成」——
	// 已探到的那部分结论仍然有意义（这里遇到第一条失败就返回）。
	ctx, budgetCancel := context.WithTimeout(ctx, probeScriptBudget)
	defer budgetCancel()

	// 支持批量复用的实现走这条：一次建池，逐条复用。
	if bp, ok := ad.(batchSyntaxProber); ok {
		// 先看有没有一条值得探测的：整段都是 DDL / SET 时一条都不探，
		// 不该为了「什么都不做」先建一条连接出去。
		needProbe := false
		for _, s := range stmts {
			if bp.probeNeeded(s) {
				needProbe = true
				break
			}
		}
		var pool *sql.DB
		if needProbe {
			pool, err = bp.probePool(ctx, db)
			if err != nil {
				return -1, err
			}
			// 实现可能返回 nil 池（例如替身 / 将来某种「不需要真连」的实现），
			// 无条件 defer pool.Close() 会在这里 nil 解引用。
			if pool != nil {
				defer pool.Close()
			}
		}
		for i, stmt := range stmts {
			if err := ctx.Err(); err != nil {
				// 预算用完了：不再继续探测，按「没验成」上报。
				return -1, fmt.Errorf("%w: 一次校验的探测时间用尽（已检查前 %d 条）", ErrProbeTimeout, i)
			}
			if perr := bp.probeOn(ctx, pool, db, stmt); perr != nil {
				if errors.Is(perr, ErrSyntaxProbeUnsupported) {
					return -1, perr
				}
				return i, perr
			}
		}
		return -1, nil
	}
	// 其余实现（PG）本来就复用 adapter 自带的池，逐条调用即可。
	//
	// 实现 SchemaBatchProber 且给了 schema 时**优先走批量**（PG）：
	// 逐条走 SchemaSyntaxProber 的话，每条语句都要 ensureSchemaUsable +
	// set_config + RESET 各一次往返，100 条 = 600 次；probeScriptBudget 只有 6s，
	// RTT 稍高就耗尽 → ErrProbeTimeout → 整批降级为「没验成」而且**没有 error**，
	// 前端显示「基础检查通过」放行提交——连库校验静默消失（fail-open）。
	//
	// 批量实现把「建连 + 校验 schema + 设 search_path」各做一次，只循环 PREPARE。
	if sbp, ok := ad.(SchemaBatchProber); ok && schema != "" {
		return sbp.ProbeScriptInSchema(ctx, schema, stmts)
	}
	// 实现 SchemaSyntaxProber 且给了 schema 时走它：PG 需要先把 search_path
	// 切到目标 schema，否则裸表名会在 public 上解析并被误判成语句错。
	ssp, _ := ad.(SchemaSyntaxProber)
	for i, stmt := range stmts {
		if err := ctx.Err(); err != nil {
			return -1, fmt.Errorf("%w: 一次校验的探测时间用尽（已检查前 %d 条）", ErrProbeTimeout, i)
		}
		var perr error
		if ssp != nil && schema != "" {
			perr = ssp.ProbeSyntaxInSchema(ctx, schema, stmt)
		} else {
			perr = ProbeSyntax(ctx, ad, db, stmt)
		}
		if perr != nil {
			if errors.Is(perr, ErrSyntaxProbeUnsupported) {
				return -1, perr
			}
			return i, perr
		}
	}
	return -1, nil
}

// SchemaBatchProber 是「一次连接、一次设置、循环探测」的可选能力（只有 PostgreSQL 实现）。
//
// 单条路径（SchemaSyntaxProber）每条语句都要重新建连 + 校验 schema + 设 search_path
// + RESET，100 条语句就是 600 次往返，会把 probeScriptBudget 耗尽并让整批连库校验
// 静默降级（fail-open）。批量实现把固定开销摊成一次。
type SchemaBatchProber interface {
	// ProbeScriptInSchema 在指定 schema 上逐条探测，返回第一条失败语句的下标
	//（-1 表示全部通过）；语义与 ProbeScriptInSchema 的返回值一致。
	ProbeScriptInSchema(ctx context.Context, schema string, stmts []string) (int, error)
}

// SchemaSyntaxProber 是「能在指定 schema 上解析语句」的可选能力，只有 PostgreSQL 实现。
//
// 用可选接口而不是改 SyntaxProber 的签名：MySQL 的 db 参数已经是库维度、
// 没有 schema 这一层，改签名会让所有实现与调用点一起动，而收益只在 PG 上。
type SchemaSyntaxProber interface {
	// ProbeSyntaxInSchema 在指定 schema 上让目标库解析 sqlText。
	ProbeSyntaxInSchema(ctx context.Context, schema, sqlText string) error
}

// quotePGIdent 把标识符按 PostgreSQL 规则引用（双引号 + 内部双引号加倍）。
//
// **必须是这个函数**：schema 名来自用户输入，直接拼进 `SET search_path TO ...`
// 就是一条注入通道（`public; DROP TABLE x` 之类）。
func quotePGIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// batchSyntaxProber 是「一次建池、多条语句复用」的可选能力。
//
// 单独抽出来的原因：`ProbeSyntax` 的签名（ctx, db, sqlText）里没有池的位置，
// 而 MySQL 的探测必须落在一条 USE 到目标库的连接上。让 ProbeScript
// 先问一次池，就能把「建连」与「逐条探测」分开——
// 不这么做就只能每条语句重建一个池（见 ProbeScript 的注释）。
type batchSyntaxProber interface {
	// probeNeeded 报告这条语句是否真的需要连库（false = 探测手段不支持，直接放过）。
	probeNeeded(sqlText string) bool
	// probePool 建本次校验共用的池。
	probePool(ctx context.Context, db string) (*sql.DB, error)
	// probeOn 在给定池上探测一条语句；pool 为 nil 表示本轮不需要连库。
	probeOn(ctx context.Context, pool *sql.DB, db, sqlText string) error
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
	pool, err := a.probePool(ctx, db)
	if err != nil {
		return err
	}
	if pool != nil {
		defer pool.Close()
	}
	return a.probeOn(ctx, pool, db, sqlText)
}

// probePool 建一条 USE 到 db 的池，供本次校验的所有语句共用。
//
// 一次性建池而不是每条语句建一个：早期实现按语句 `sql.OpenDB`，
// 100 条语句就是 100 个池 + 100 次握手，既慢又会在目标库上瞬间占住 100 条连接。
func (a *mysqlAdapter) probePool(ctx context.Context, db string) (*sql.DB, error) {
	if db == "" {
		// 没有目标库：裸表名解析不出来，报的错全是 1046，与语句对错无关。
		return nil, fmt.Errorf("%w: 没有指定目标库，无法连库校验", ErrTargetDatabase)
	}
	pool, err := a.dedicatedConn(ctx, db, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTargetDatabase, err)
	}
	return pool, nil
}

// probeNeeded 报告这条语句是否需要连库：不可 EXPLAIN 的直接放过（见 probeOn）。
func (a *mysqlAdapter) probeNeeded(sqlText string) bool {
	if !mysqlExplainable(sqlText) {
		return false
	}
	return trimForExplain(sqlText) != ""
}

// probeOn 在共用池上探测一条语句。
//
// pool 为 nil 只可能出现在「本轮一条语句都不需要连库」时
// （ProbeScript 用 probeNeeded 判过，不会建池），此时直接放过。
func (a *mysqlAdapter) probeOn(ctx context.Context, pool *sql.DB, db, sqlText string) error {
	// 探测手段本身不支持的语句类型：直接放过，让离线检查的结论生效。
	//
	// 两种成因：
	//   - DDL 不能用 EXPLAIN（`EXPLAIN CREATE TABLE ...` 报 1064）；
	//   - `SET` / `SHOW` / `USE` 这类会话 / 元语句也不能 EXPLAIN。
	// 它们报的都是 1064，与「用户写错了」无法区分，只能按头词白名单放过。
	// 放过是安全的：离线检查仍在，真正执行时数据库也会自己拦。
	if !mysqlExplainable(sqlText) {
		return nil
	}
	// 拼接前先剥掉前导注释，并去掉结尾分号：
	// `EXPLAIN -- c\nSELECT 1` 里 EXPLAIN 会被当成标识符，报的 1064 与语句无关；
	// `EXPLAIN SELECT 1;` 在部分驱动配置下会因多语句报错。
	body := trimForExplain(sqlText)
	if body == "" {
		// 只有注释 / 只有一个分号：没有可解析的内容，放过。
		return nil
	}
	if pool == nil {
		// 走到这里说明 ProbeScript 判过不需要连库却又进了探测，
		// 属于内部不一致；放过而不是 panic，避免把用户的校验请求打成 500。
		return nil
	}

	// 时限放在**建连之前**：建连本身也可能卡住（目标库不可达时 TCP 会重试很久）。
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	if err := pool.PingContext(ctx); err != nil {
		return probeFailure(ctx, err)
	}

	// 行不计：EXPLAIN 的结果对校验无用，只要把结果读空，避免连接归还池时留下未读结果。
	rows, err := pool.QueryContext(ctx, "EXPLAIN "+body)
	if err != nil {
		if isDDLNotExplainable(body, err) {
			return nil
		}
		return probeFailure(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		// 只为把结果读完
	}
	if err := rows.Err(); err != nil {
		return probeFailure(ctx, err)
	}
	return nil
}

// probeFailure 把探测过程中的失败归类。
//
// 超时 / 被取消**不是**用户的语句错，必须翻成 ErrProbeTimeout 让调用方降级；
// 否则用户会看到「数据库拒绝了这条语句」而去反复修改一条完全正确的 SQL。
// 这一层必须做在 adapter 里：上层只拿得到 error，分不清「1064 语法错」
// 与「context deadline exceeded」，两者的处置完全不同。
func probeFailure(ctx context.Context, err error) error {
	// 三种都要覆盖，缺一种就会把「没验成」报成「你的语句错」：
	//   1. ctx 自己到期（Go 1.21+ 的 ctx.Err() 就是 DeadlineExceeded）；
	//   2. 错误本身就是 context.DeadlineExceeded / context.Canceled
	//      （database/sql 在 ctx 到期时可能直接返回它）；
	//   3. **驱动层自己报的错**：MySQL 驱动在 ctx 被取消时 watchCancel
	//      会强制关连接，上层拿到的是 `invalid connection` / `ErrInvalidConn`
	//      这类普通错误，ctx.Err() 也可能因为时序还读不到。
	//      这一支是最容易漏的——漏了就会走下面的 unwrapDriverError，
	//      把它当成语法错报给用户，而用户改一百遍也不会过。
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: 目标库在 %s 内未响应", ErrProbeTimeout, probeTimeout)
	}
	return unwrapDriverError(err)
}

// pgAdapter 实现 SyntaxProber：用 PREPARE / DEALLOCATE 让 PG 解析语句。
//
// 用专用连接（`db.Conn`）而不是池上的 `db.Exec`：PREPARE 的作用域是**会话**，
// 在池上执行时 PREPARE 与 DEALLOCATE 可能落到两条不同连接上。
//
// PG 用 `db.Conn` 把 PREPARE 与 DEALLOCATE 钉在同一条连接上。
//
// ctx **原样使用**（不套 WithoutCancel）：探测是有时限的短操作，加
// probeTimeout 才是对的；用户关页面时让它尽快结束并归还连接，比
// 「继续占用一条连接把没人在意的检查跑完」更合适。取消会被
// probeFailure 翻译成 ErrProbeTimeout，不会被误报成语句错。
func (a *pgAdapter) ProbeSyntax(ctx context.Context, _ string, sqlText string) error {
	return a.ProbeSyntaxInSchema(ctx, "", sqlText)
}

// ProbeSyntaxInSchema 在指定 schema 上探测；schema 为空时不改 search_path
// （与历史行为完全一致）。
func (a *pgAdapter) ProbeSyntaxInSchema(ctx context.Context, schema, sqlText string) error {
	// 探测手段本身不支持的语句类型：放过（理由见 pgPrepareable）。
	if !pgPrepareable(sqlText) {
		return nil
	}
	// 去掉结尾分号与空白后若什么都不剩（`;` / `;;` / 只有注释），
	// 没有可解析的内容。直接放过：拼成 `PREPARE n AS ` 会被 PG 报
	// 42601 语法错，把一条「本来就没有语句」的输入报成用户写错了。
	body := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(sqlText), ";"))
	if body == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	conn, err := a.db.Conn(ctx)
	if err != nil {
		return probeFailure(ctx, err)
	}
	defer conn.Close()

	// 先把 search_path 切到目标 schema：PREPARE 在 search_path 上解析裸表名，
	// 不切的话非 public schema 的裸表名语句会被判成语句错（挡住提交）。
	//
	// 三条讲究：
	//  1. **参数化**（set_config 的第二个参数是绑定参数，不是拼进 SQL）：
	//     schema 来自用户输入，拼进 `SET search_path TO ...` 就是注入通道。
	//  2. **保留 public**：`SET search_path TO "audit"` 会把 public 整个换掉，
	//     用户在非 public schema 上却写了 public 下的裸表名时，校验从「通过」
	//     变成「数据库拒绝了这条语句」——修好一半、反手引入新的误判。
	//  3. **探测前先确认 schema 可用**：PG 允许 search_path 里有不存在的 schema
	//     （SET 不报错），真正的失败会在后面的 PREPARE 上以 42P01 / 42501 冒出来，
	//     于是「schema 不存在 / 无 USAGE」被当成**用户的语句写错了**。那不是
	//     语句错，必须降级成「这次没验成」（ErrTargetDatabase）。
	if schema != "" {
		if err := ensureSchemaUsable(ctx, conn, schema); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx,
			"SELECT set_config('search_path', $1, false)", quotePGIdent(schema)+", public"); err != nil {
			return probeFailure(ctx, err)
		}
		// 连接归还池之前把会话变量复位：同一条连接被复用时（同一 adapter 内
		// 「先探测后执行」），上一次的 search_path 会漏进后面的语句。
		// 与上面 DEALLOCATE 的防护同一理由；失败忽略（连接可能已断）。
		//
		// **必须带超时**：这个 defer 排在 `defer conn.Close()` 之前（LIFO 先执行），
		// 目标库此刻若卡死（网络黑洞 / 等锁），无超时的 RESET 会无限期阻塞，
		// 连接还不了池、请求挂死。用 Background 是因为请求 ctx 可能已取消，
		// 但必须自己套一个短上限。
		//
		// ⚠ **没有变异哨兵**：它需要一条真 PG 连接才能观察到（本仓无 PG 集成覆盖
		// 这条路径）。改动时请人工验证，不要指望测试会红。
		defer func() {
			rctx, rcancel := context.WithTimeout(context.Background(), resetSearchPathTimeout)
			defer rcancel()
			_, _ = conn.ExecContext(rctx, "RESET search_path")
		}()
	}

	// 固定名字 + 先 DEALLOCATE：连接归还池后会被复用，上一次如果 DEALLOCATE
	// 失败（比如被 ctx 取消），残留的 prepared statement 会让这一次的 PREPARE
	// 直接报 42P05「already exists」，把用户一条正确的语句判成错。
	// 先清一次同名，失败也不管——正常路径上它本来就不存在。
	_, _ = conn.ExecContext(ctx, "DEALLOCATE "+probeStmtName)

	if _, err := conn.ExecContext(ctx, "PREPARE "+probeStmtName+" AS "+body); err != nil {
		return probeFailure(ctx, err)
	}
	// 释放失败不报错：语句已经被解析通过，残留只占这条连接的会话内存。
	_, _ = conn.ExecContext(ctx, "DEALLOCATE "+probeStmtName)
	return nil
}

// ensureSchemaUsable 确认目标 schema 存在且当前账号有 USAGE。
//
// 查不到 / 无权限时返回 ErrTargetDatabase（调用方降级为「没验成」），
// **不能**当成语句错：schema 不可用与用户写错语句是两件事，把前者报成后者
// 会让用户去改一条本来正确的语句，而且改多少遍都不会过。
func ensureSchemaUsable(ctx context.Context, conn *sql.Conn, schema string) error {
	var usable bool
	err := conn.QueryRowContext(ctx,
		// 用 oid 重载而不是 (name, text)：语义相同，但避免将来 PG 增加重载时的解析歧义。
		// EXISTS 包裹让「schema 不存在」不报错（子查询无行 → 右侧不求值）。
		`SELECT EXISTS (
		   SELECT 1 FROM pg_namespace
		   WHERE nspname = $1 AND has_schema_privilege(oid, 'USAGE')
		 )`, schema).Scan(&usable)
	if err != nil {
		// 查询本身失败（连接断、权限模型不可用）：同样按「没验成」处理。
		return fmt.Errorf("%w: 无法确认 schema %q 是否可用: %v", ErrTargetDatabase, schema, err)
	}
	if !usable {
		return fmt.Errorf("%w: schema %q 不存在或当前账号没有 USAGE 权限", ErrTargetDatabase, schema)
	}
	return nil
}

// resetSearchPathTimeout 是探测结束后复位 search_path 的上限。
//
// 只用于「善后」：复位失败本来就不影响结论，但不能因此把连接占住不放。
const resetSearchPathTimeout = 2 * time.Second

// ProbeScriptInSchema 是批量版本：一次连接、一次 schema 校验、一次 set_config，
// 只循环 PREPARE/DEALLOCATE，结束时 RESET 一次。
//
// 返回值语义与 ProbeScriptInSchema 相同：第一条失败语句的下标，-1 表示全部通过。
func (a *pgAdapter) ProbeScriptInSchema(ctx context.Context, schema string, stmts []string) (int, error) {
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return -1, probeFailure(ctx, err)
	}
	defer conn.Close()

	if err := ensureSchemaUsable(ctx, conn, schema); err != nil {
		return -1, err
	}
	if _, err := conn.ExecContext(ctx,
		"SELECT set_config('search_path', $1, false)", quotePGIdent(schema)+", public"); err != nil {
		return -1, probeFailure(ctx, err)
	}
	defer func() {
		rctx, rcancel := context.WithTimeout(context.Background(), resetSearchPathTimeout)
		defer rcancel()
		_, _ = conn.ExecContext(rctx, "RESET search_path")
	}()

	for i, stmt := range stmts {
		if err := ctx.Err(); err != nil {
			return -1, fmt.Errorf("%w: 一次校验的探测时间用尽（已检查前 %d 条）", ErrProbeTimeout, i)
		}
		if !pgPrepareable(stmt) {
			continue
		}
		body := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(stmt), ";"))
		if body == "" {
			continue
		}
		// 固定名字 + 先 DEALLOCATE：连接归还池后会被复用，上一次如果 DEALLOCATE
		// 失败（比如被 ctx 取消），残留的 prepared statement 会让这一次的 PREPARE
		// 直接报 42P05，把用户一条正确的语句判成错。
		_, _ = conn.ExecContext(ctx, "DEALLOCATE "+probeStmtName)
		if _, err := conn.ExecContext(ctx, "PREPARE "+probeStmtName+" AS "+body); err != nil {
			return i, probeFailure(ctx, err)
		}
		_, _ = conn.ExecContext(ctx, "DEALLOCATE "+probeStmtName)
	}
	return -1, nil
}

// probeStmtName 是连库校验用的 prepared statement 名字。
// 连接是专用的，固定名字不会与用户语句冲突。
const probeStmtName = "datawarden_syntax_probe"

// probeUnfriendlyHeads 是**探测手段不支持**的语句起始关键字。
//
// 放进来的都是「用 PREPARE / EXPLAIN 无法验证」的语句：它们要么是 utility
// 语句（事务控制、会话设置、维护命令），要么在预编译 / 执行计划里没有位置。
// 对它们做连库校验只会拿到一句与用户无关的语法错误，把一条正确的语句判死。
//
// 注意这是**放过**而不是拒绝：离线检查仍然生效，真正的执行也会由数据库裁定。
var probeUnfriendlyHeads = map[string]bool{
	// 事务与锁
	"BEGIN": true, "START": true, "COMMIT": true, "ROLLBACK": true,
	"SAVEPOINT": true, "RELEASE": true, "SET": true, "USE": true,
	// 维护 / 会话
	"VACUUM": true, "ANALYZE": true, "REINDEX": true, "CLUSTER": true,
	"CHECKPOINT": true, "DISCARD": true, "RESET": true, "SHOW": true,
	"LISTEN": true, "NOTIFY": true, "UNLISTEN": true,
	// 预编译本身
	"PREPARE": true, "DEALLOCATE": true, "EXECUTE": true,
}

// mysqlDDLHeads 是 MySQL 上不能用 EXPLAIN 的语句起始关键字。
//
// `REPLACE` **不在**里面：它是 DML（`REPLACE INTO t VALUES (...)`），
// EXPLAIN 完全支持。早期把它当 DDL 放过了连库校验，于是
// `REPLACE INTO t VALUE (1)` 这类拼写错误只能等到执行时才报。
var mysqlDDLHeads = map[string]bool{
	"CREATE": true, "ALTER": true, "DROP": true, "TRUNCATE": true,
	"RENAME": true, "GRANT": true, "REVOKE": true,
}

// mysqlExplainable 报告这条语句能否用 EXPLAIN 校验。
func mysqlExplainable(sqlText string) bool {
	head := headWordOf(sqlText)
	if head == "" {
		return true // 拿不到头词就交给数据库判，避免自行放过
	}
	return !mysqlDDLHeads[head] && !probeUnfriendlyHeads[head]
}

// pgPrepareable 报告这条语句能否用 PREPARE 校验。
//
// `CREATE INDEX CONCURRENTLY` 单独判：它在 PG 里不能进预编译
// （报 "CREATE INDEX CONCURRENTLY cannot run inside a transaction block"
// 之类的错），而它恰恰是运维工单里最常见的一条语句之一。
func pgPrepareable(sqlText string) bool {
	head := headWordOf(sqlText)
	if head == "" {
		return true
	}
	if probeUnfriendlyHeads[head] {
		return false
	}
	// CREATE INDEX CONCURRENTLY / DROP INDEX CONCURRENTLY：都不能预编译
	if head == "CREATE" || head == "DROP" {
		if strings.Contains(strings.ToUpper(sqlText), "CONCURRENTLY") {
			return false
		}
	}
	return true
}

// trimForExplain 把语句整理成能安全拼在 `EXPLAIN ` 之后的形式：
// 去掉前导注释与结尾分号。
func trimForExplain(sqlText string) string {
	s, ok := stripLeadingComments(sqlText)
	if !ok {
		return strings.TrimSpace(sqlText)
	}
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(s), ";"))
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
//
// MySQL 的可执行版本注释 `/*!40101 ... */` 单独处理：它**不是注释**，
// 里面的语句会被服务器真正执行，头词要取里面的内容。
// stripLeadingComments 会把它当普通块注释整段剥掉，剥完剩空串 →
// mysqlExplainable 返回 true → 拼出 `EXPLAIN `（空）→ 拿回 1064 →
// 用户看到「数据库拒绝了这条语句」，而他的语句一个字都没错。
// 所以必须在剥注释**之前**先看开头是不是 `/*!`。
func headWordOf(sqlText string) string {
	// 先看可执行版本注释：stripLeadingComments 会把它当普通块注释整段剥掉，
	// 剥完剩空串就再也看不出头词了。
	if body, isExec := executableCommentHead(sqlText); isExec {
		return firstWord(body)
	}
	s, ok := stripLeadingComments(sqlText)
	if !ok {
		return ""
	}
	return firstWord(s)
}

// firstWord 取 s 开头的标识符并大写；遇到非标识字符（空白、括号、点）就停。
func firstWord(s string) string {
	s = strings.TrimSpace(s)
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

// executableCommentHead 返回 `/*! ... */` 里的语句正文。
//
// 形态是 `/*!` + 可选版本号（5~6 位数字）+ 语句 + `*/`。
// 只剥**第一段**：`/*!50003 CREATE*/ /*!50017 DEFINER=...*/` 这种
// mysqldump 产物里，第一段的正文就是真正要执行的动作（CREATE / ALTER）。
//
// 允许前面先有普通注释（`-- 说明\n/*!...*/`）：那种写法在 dump 里很常见，
// 而 stripLeadingComments 只认块注释 / 行注释，剥完会连 `/*!` 一起吃掉。
// 不是 `/*!` 开头时返回 ok=false。
func executableCommentHead(s string) (string, bool) {
	t := strings.TrimSpace(s)
	// 跳过前导的普通注释（不含 `/*!`），最多看几层就够了
	for steps := 0; steps < 8; steps++ {
		if strings.HasPrefix(t, "/*!") {
			break
		}
		if strings.HasPrefix(t, "/*") {
			end := strings.Index(t, "*/")
			if end < 0 {
				return "", false
			}
			t = strings.TrimSpace(t[end+2:])
			continue
		}
		if strings.HasPrefix(t, "--") {
			idx := strings.IndexByte(t, '\n')
			if idx < 0 {
				return "", false
			}
			t = strings.TrimSpace(t[idx+1:])
			continue
		}
		// 已经不是注释了：如果到这一步还没遇到 `/*!`，就不是可执行版本注释
		return "", false
	}
	if !strings.HasPrefix(t, "/*!") {
		return "", false
	}
	body := t[3:]
	for len(body) > 0 && body[0] >= '0' && body[0] <= '9' {
		body = body[1:]
	}
	if end := strings.Index(body, "*/"); end >= 0 {
		body = body[:end]
	}
	// 空正文（`/*!*/`、`/*!40101*/`）当作没有可执行内容：
	// 返回 ok=false 让上层落到普通剥注释路径，得到头词 ""，
	// mysqlExplainable 会放过它。若返回 ("", true)，头词为空串 →
	// mysqlExplainable 为 true → 拼出 `EXPLAIN `（空）→ 1064 → 假报错。
	if strings.TrimSpace(body) == "" {
		return "", false
	}
	return body, true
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
