package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// 数据变更相关的哨兵错误。handler 据此给出面向用户的提示。
var (
	// ErrWriteUnsupported 表示该类型的数据源不支持变更工单（Redis / MongoDB）。
	ErrWriteUnsupported = errors.New("datasource type does not support change tickets")
	// ErrTargetDatabase 表示连不上或选不到目标库（MySQL 的 USE 失败、工单没填目标库），
	// 语句一条都没发出去。调用方据此区分「没执行」与「执行了但失败」。
	ErrTargetDatabase = errors.New("cannot select target database")
	// ErrReadOnlyAccount 表示数据源账号没有任何写权限。
	//
	// 由 ProbeWrite 在解析权限后返回。它只是「申请时」的提前拦截：
	// 权限随时可能被改，真正的兜底是执行失败——失败原文会记在工单上。
	ErrReadOnlyAccount = errors.New("datasource account has no write privilege")
)

// WriteProber 是「探测当前账号能否写」的可选能力。
//
// 四种数据源各有一套判定方式（MySQL 的 SHOW GRANTS、PostgreSQL 的角色与授权、
// MongoDB 的 connectionStatus 角色、Redis 的 ACL 列表），但对外只有
// 「能不能写」一个结论，所以做成同一个接口。
//
// 做成可选接口而不是加进 Adapter：Redis 根本不是 Adapter（没有 SQL 连接），
// 强行塞进去会让 PG / MySQL / Mongo 的测试替身都实现一个用不上的方法。
type WriteProber interface {
	// ProbeWrite 在账号没有任何写权限时返回 ErrReadOnlyAccount。
	ProbeWrite(ctx context.Context) error
}

// Executer 是「在指定库下执行一条变更语句」的可选能力。
//
// 与 Query 严格分开：Query 只接受只读语句（querysvc 的白名单），
// 变更语句永远不能从那条路走。这里**不做权限判定**，权限在 handler
// （谁能提工单、谁能执行）——adapter 只管连库执行。
type Executer interface {
	// ExecInDatabase 返回受影响行数。DDL 的返回值因驱动而异（可能为 0），不保证有意义。
	ExecInDatabase(ctx context.Context, db, sql string) (int64, error)
}

// ProbeWrite 探测数据源账号是否有写权限。不支持的数据源类型返回 ErrWriteUnsupported。
func ProbeWrite(ctx context.Context, ad Adapter) error {
	p, ok := ad.(WriteProber)
	if !ok {
		return ErrWriteUnsupported
	}
	return p.ProbeWrite(ctx)
}

// ProbeWriteWith 对任意实现了 WriteProber 的对象探测写权限。
//
// 单独一个入口是因为变更链路里 Redis 不是一个 Adapter（它是 RedisExecutor），
// 而「探测失败时给出同一句提示」这件事与具体类型无关。
func ProbeWriteWith(ctx context.Context, p WriteProber) error {
	if p == nil {
		return ErrWriteUnsupported
	}
	return p.ProbeWrite(ctx)
}

// ExecInsertSequencer 是「执行一条 INSERT，并同时拿到自增区间」的能力。
//
// 普通的 ExecChange 只回受影响行数。INSERT 的回滚要删掉这次插进来的行，而主键由数据库生成，
// 只能「执行前记起点、执行后读终点」——两步必须落在**同一条连接 / 同一个序列位置**上。
// 而专用连接在 ExecInDatabase 返回时就被关掉了，调用方再另开一条连接去读
// LAST_INSERT_ID 只会拿到 0（第四轮审查发现的老缺陷：那条路永远读不回主键）。
// 所以这里把「读起点 → 执行」合成一步，终点由调用方按 rows 推。
type ExecInsertSequencer interface {
	// ExecInsertAndSeq 执行 sqlText，返回受影响行数与**本次插入第一行主键的区间起点**。
	//
	// 起点语义（两种方言一致）：本次插入第一行的 id；seqOK=false 表示主键不是自增列
	// （或读不到），调用方按「无法生成回滚」处理。
	ExecInsertAndSeq(ctx context.Context, db, sqlText, schema, table, keyColumn string) (rows int64, first int64, seqOK bool, err error)
}

// ExecInsertAndSeq 在目标库下执行一条 INSERT 并返回执行前的自增序列值。
// adapter 不支持时返回 ok=false，调用方退回普通执行（并把「读不回主键」如实告警）。
func ExecInsertAndSeq(ctx context.Context, ad Adapter, db, sqlText, schema, table, keyColumn string) (int64, int64, bool, bool, error) {
	s, ok := ad.(ExecInsertSequencer)
	if !ok {
		return 0, 0, false, false, nil
	}
	n, seq, seqOK, err := s.ExecInsertAndSeq(ctx, db, sqlText, schema, table, keyColumn)
	return n, seq, seqOK, true, err
}

// ExecChange 在数据源的目标库下执行一条变更语句。
// 不支持的数据源类型返回 ErrWriteUnsupported。
func ExecChange(ctx context.Context, ad Adapter, db, sql string) (int64, error) {
	e, ok := ad.(Executer)
	if !ok {
		return 0, ErrWriteUnsupported
	}
	return e.ExecInDatabase(ctx, db, sql)
}

// BatchExecuter 是「在目标库下依次执行多条语句」的可选能力。
//
// 平台生成的回滚语句是逐行一条的（一条 DELETE 的回滚可能是上万条 INSERT，
// 用分号连接）。整段一次发送有两个问题：MySQL 连接默认不允许一次发多条语句
// （报 1064），以及中途失败时前面几条已经生效、再点一次回滚会在已补回的行上
// 撞主键冲突。实现方因此必须**在一个事务里**按条执行：任一条失败就整体撤回，
// 目标库停在回滚前的状态，可以放心重试。
type BatchExecuter interface {
	// ExecManyInDatabase 依次执行 stmts，返回受影响行数之和。
	// 任一条失败时返回错误，且不得留下已生效的部分。
	ExecManyInDatabase(ctx context.Context, db string, stmts []string) (int64, error)
}

// ExecMany 在目标库下依次执行多条语句（见 BatchExecuter）。
// adapter 不支持时返回 ok=false，调用方退回整段一次发送。
func ExecMany(ctx context.Context, ad Adapter, db string, stmts []string) (int64, bool, error) {
	b, ok := ad.(BatchExecuter)
	if !ok {
		return 0, false, nil
	}
	n, err := b.ExecManyInDatabase(ctx, db, stmts)
	return n, true, err
}

// batchExec 在一个 database/sql 事务里逐条执行语句，返回受影响行数之和。
//
// 两种 SQL 数据源共用：MySQL 用专用连接（池大小 1，事务是连接级的），
// PostgreSQL 用 BeginTx。begin / commit 由调用方按方言决定，这里只管循环与回滚：
// 第 i 条失败时整个事务撤回，错误里带上序号——回滚语句动辄上万条，
// 只给一个 1062 没人找得到是哪一行。
//
// 超时 / 取消时不宣称「已撤回」：连接被中断后目标库确实会回滚未提交的事务，
// 但 COMMIT 是否已经发出 platform 不知道，交给调用方按「结果未定」处理。
func batchExec(ctx context.Context, db *sql.DB, stmts []string) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	total, err := execInTx(ctx, tx, stmts)
	if err != nil {
		// Rollback 不带 ctx：超时场景下 database/sql 已在 awaitDone 里把连接丢弃
		// （丢弃即回滚），这里再调一次只是兜底，失败也无需上报。
		_ = tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return total, nil
}

// execInTx 在已开启的事务里逐条执行。失败时调用方负责回滚。
func execInTx(ctx context.Context, tx *sql.Tx, stmts []string) (int64, error) {
	var total int64
	for i, stmt := range stmts {
		res, err := tx.ExecContext(ctx, stmt)
		if err != nil {
			if ctx.Err() != nil {
				return 0, fmt.Errorf("第 %d/%d 条语句执行超时或被取消，没有拿到目标库的结果: %w",
					i+1, len(stmts), err)
			}
			return 0, fmt.Errorf("第 %d/%d 条语句执行失败，本组语句已整体撤回: %w", i+1, len(stmts), err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			total += n
		}
	}
	return total, nil
}

// ---------------------------------------------------------------------------
// MySQL
// ---------------------------------------------------------------------------

// writePrivilegeRe 匹配 SHOW GRANTS 输出里任意一种写权限。
//
// 只认「权限列表里的词」：GRANT <权限,...> ON <对象> TO ... 的权限段
// 全是大写关键字，用词边界匹配即可。ALL PRIVILEGES 单独算，
// 因为它不代表任何具体的写权限名，却包含全部。
var mysqlWritePrivileges = []string{
	"INSERT", "UPDATE", "DELETE", "ALTER", "CREATE", "DROP", "TRUNCATE",
	"REPLACE", "LOAD", "FILE", "SUPER",
}

var grantWordRe = regexp.MustCompile(`[A-Z_]+`)

// mysqlGrantsAllowWrite 判断 SHOW GRANTS 的若干行里是否有写权限。
//
// 为什么看第一段而不是整行：行尾的账号名可能叫
// `update`、`creator`，整行做词匹配会把它当成权限。SHOW GRANTS 的格式是
//
//	GRANT <权限列表> ON <对象> TO <账号>
//
// 取 "GRANT " 之后到 " ON " 之前的权限段，只在这一段里找权限词。
func mysqlGrantsAllowWrite(lines []string) bool {
	for _, line := range lines {
		upper := strings.ToUpper(strings.TrimSpace(line))
		if !strings.HasPrefix(upper, "GRANT ") {
			continue
		}
		rest := upper[len("GRANT "):]
		if i := strings.Index(rest, " ON "); i >= 0 {
			rest = rest[:i]
		}
		// 动态权限形如 GRANT BACKUP_ADMIN ON *.* TO ...，或带 WITH GRANT OPTION 后缀；
		// 权限段内不含 " ON"，上面的截取已经把它与账号段分开。
		if strings.Contains(rest, "ALL PRIVILEGES") {
			return true
		}
		for _, w := range grantWordRe.FindAllString(rest, -1) {
			for _, p := range mysqlWritePrivileges {
				if w == p {
					return true
				}
			}
		}
	}
	return false
}

// ProbeWrite 解析 SHOW GRANTS FOR CURRENT_USER()，判断是否有任何写权限。
//
// 这是「尽力而为」的判断：列级权限（GRANT UPDATE (col) ON t）也会被判为可写，
// 真正执行时才会失败——那种失败会原样记到工单上，DBA 能看到。
func (a *mysqlAdapter) ProbeWrite(ctx context.Context) error {
	rows, err := a.db.QueryContext(ctx, "SHOW GRANTS FOR CURRENT_USER()")
	if err != nil {
		return fmt.Errorf("show grants: %w", err)
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return fmt.Errorf("scan grant: %w", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate grants: %w", err)
	}
	if !mysqlGrantsAllowWrite(lines) {
		return ErrReadOnlyAccount
	}
	return nil
}

// ExecInDatabase 在已 USE 到 db 的专用连接上执行变更语句。
//
// 与 QueryInDatabase 同样走专用连接（池化连接的会话状态不隔离，
// 在池里 USE 会互相切库）。不同点：不设 ReadTimeout，长 DDL 只受 ctx 约束——
// 查询 30 秒够用，给一张大表加索引不够。
func (a *mysqlAdapter) ExecInDatabase(ctx context.Context, db, sqlText string) (int64, error) {
	if db == "" {
		// 变更语句没有「默认库」可回落：连上后不带库执行，裸表名会报 1046，
		// 而一个带库前缀的语句又会在错误的假设下执行。直接拒绝。
		return 0, fmt.Errorf("%w: 工单没有填目标库", ErrTargetDatabase)
	}
	db2, err := a.dedicatedConn(ctx, db, 0)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrTargetDatabase, err)
	}
	defer db2.Close()
	// database/sql 的连接是惰性建立的：dedicatedConn 只造了连接串，真正连上去是在
	// 第一次用到连接时。目标库不存在 / 无权限时错误会从那一步冒出来，且看起来
	// 像「语句执行失败」。这里显式 Ping 一次，把它归成「选不到目标库」——
	// 语句一条都没发出去，与执行失败是两回事。
	if err := db2.PingContext(ctx); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrTargetDatabase, err)
	}

	res, err := db2.ExecContext(ctx, sqlText)
	if err != nil {
		return 0, fmt.Errorf("exec: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ExecInsertAndSeq 在同一条专用连接上执行 INSERT 并读出本次插入的第一行 id（见 ExecInsertSequencer）。
//
// 执行后立刻读 LAST_INSERT_ID()：它是**本会话**这条语句插进去的第一行 id，精确、不含别人
// 并发插的行——所以区间取 [last, last + (rows-1)×步长] 是准的，不需要「多算一格」。
// （拿执行前的 LAST_INSERT_ID 当起点再 +步长 是不行的：同一个连接上后面还有人用，起点会漂。）
func (a *mysqlAdapter) ExecInsertAndSeq(ctx context.Context, db, sqlText, _, _, _ string) (int64, int64, bool, error) {
	if db == "" {
		return 0, 0, false, fmt.Errorf("%w: 工单没有填目标库", ErrTargetDatabase)
	}
	db2, err := a.dedicatedConn(ctx, db, 0)
	if err != nil {
		return 0, 0, false, fmt.Errorf("%w: %w", ErrTargetDatabase, err)
	}
	defer db2.Close()
	if err := db2.PingContext(ctx); err != nil {
		return 0, 0, false, fmt.Errorf("%w: %w", ErrTargetDatabase, err)
	}
	res, err := db2.ExecContext(ctx, sqlText)
	if err != nil {
		return 0, 0, false, fmt.Errorf("exec: %w", err)
	}
	n, _ := res.RowsAffected()
	// 同一条连接上紧接着读：驱动保证会话不换（池大小 1）
	var first int64
	if err := db2.QueryRowContext(ctx, "SELECT LAST_INSERT_ID()").Scan(&first); err != nil {
		return n, 0, false, nil // 读不到就如实说「无法生成回滚」，不影响前向已生效
	}
	return n, first, first > 0, nil
}

// ExecManyInDatabase 在同一条专用连接上、一个事务里逐条执行语句（见 BatchExecuter）。
//
// 与 ExecInDatabase 一样先 USE 目标库并 Ping（连不上归成「没有执行」）。
// 事务用 database/sql 的 BeginTx：池大小为 1，事务期间不会有第二条连接插进来，
// 驱动在该连接上发 START TRANSACTION / COMMIT。
func (a *mysqlAdapter) ExecManyInDatabase(ctx context.Context, db string, stmts []string) (int64, error) {
	if len(stmts) == 0 {
		return 0, nil
	}
	if db == "" {
		return 0, fmt.Errorf("%w: 工单没有填目标库", ErrTargetDatabase)
	}
	db2, err := a.dedicatedConn(ctx, db, 0)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrTargetDatabase, err)
	}
	defer db2.Close()
	if err := db2.PingContext(ctx); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrTargetDatabase, err)
	}
	return batchExec(ctx, db2, stmts)
}

// ---------------------------------------------------------------------------
// PostgreSQL
// ---------------------------------------------------------------------------

// pgWriteProbeSQL 判断当前账号是否有任何写能力。
//
// 三个来源取「或」：
//   - superuser / createdb：什么都能做
//   - role_table_grants 里有 INSERT/UPDATE/DELETE/TRUNCATE：账号是某张表的主人或被授权
//   - 对当前 database 有 CREATE 权限：能建表、建 schema
//
// 看不出列级权限与 ALTER（ALTER 随表所有权走，而表所有权已经体现在
// role_table_grants 里）。判断只用于申请时拦截，执行失败才是最终裁决。
const pgWriteProbeSQL = `
	SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = current_user AND (rolsuper OR rolcreatedb))
	    OR EXISTS (SELECT 1 FROM information_schema.role_table_grants
	                WHERE grantee = current_user
	                  AND privilege_type IN ('INSERT', 'UPDATE', 'DELETE', 'TRUNCATE'))
	    OR has_database_privilege(current_user, current_database(), 'CREATE')`

func (a *pgAdapter) ProbeWrite(ctx context.Context) error {
	var can bool
	if err := a.db.QueryRowContext(ctx, pgWriteProbeSQL).Scan(&can); err != nil {
		return fmt.Errorf("probe write privilege: %w", err)
	}
	if !can {
		return ErrReadOnlyAccount
	}
	return nil
}

// ExecInDatabase 执行变更语句。db 参数是 schema，不参与执行：
// PostgreSQL 一条连接绑定一个 database，工单 SQL 里的表名需要自己带 schema 前缀。
//
// 不带参数的 Exec 在 pgx 里走简单查询协议，DDL 可以直接执行
// （扩展协议的预编译语句不支持 CREATE INDEX CONCURRENTLY 这类语句）。
func (a *pgAdapter) ExecInDatabase(ctx context.Context, _, sqlText string) (int64, error) {
	res, err := a.db.ExecContext(ctx, sqlText)
	if err != nil {
		return 0, fmt.Errorf("exec: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ExecInsertAndSeq 执行 INSERT 后读 currval 得到本次插入的第一行 id（见 ExecInsertSequencer）。
//
// 为什么不用 pg_sequences.last_value：那是**全局**位置，别的会话 / 未提交事务都在推它，
// 拿它当起点会盖住并发插进来的行（回滚会删别人的数据）。currval 是本会话这条语句的结果，
// 精确对应本次插入。两个实现细节：
//   - currval 只在同一连接上有效，所以「执行 + currval」必须在同一条逻辑连接上。这里**不开事务**，
//     而是从池里取一条连接自己用（pgx 的 Exec/QueryRow 各自取连接，不能保证是同一条）。
//   - 会话里没调用过 nextval 时 currval 会**报错**，而 PG 一旦报错，所在的显式事务就作废、
//     COMMIT 变成 ROLLBACK（前向语句白干）。所以不开事务；报错只当「读不到」处理。
func (a *pgAdapter) ExecInsertAndSeq(ctx context.Context, _, sqlText, schema, table, keyColumn string) (int64, int64, bool, error) {
	seqName := schema
	if seqName == "" {
		seqName = "public"
	}
	seqName += "." + table + "_" + keyColumn + "_seq"
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return 0, 0, false, fmt.Errorf("acquire conn: %w", err)
	}
	defer conn.Close()
	res, xerr := conn.ExecContext(ctx, sqlText)
	if xerr != nil {
		return 0, 0, false, fmt.Errorf("exec: %w", xerr)
	}
	n, _ := res.RowsAffected()
	// 同一条连接上的 currval：它是本次插入**最后一行**的 id（多行时 nextval 逐行推进）
	var last int64
	if err := conn.QueryRowContext(ctx, "SELECT currval($1::regclass)", seqName).Scan(&last); err != nil || last <= 0 {
		// 不是自增主键（没有这个序列 / 本次没调用 nextval）：如实说「无法生成回滚」。
		// 前向语句已经生效，这里不能报错——错误会让调用方以为没执行、再点一次。
		return n, 0, false, nil
	}
	// 第一行按行数与序列步长反推（步长不一定是 1）
	first := last - (n-1)*a.seqIncrement(ctx, seqName, 1)
	if first <= 0 {
		first = last
	}
	return n, first, true, nil
}

// seqIncrement 读序列的步长；读不到时用 fallback（1）。
func (a *pgAdapter) seqIncrement(ctx context.Context, seqName string, fallback int64) int64 {
	var inc sql.NullInt64
	if err := a.db.QueryRowContext(ctx,
		`SELECT s.increment_by FROM pg_sequences s
		  WHERE s.schemaname || '.' || s.sequencename = $1
		  LIMIT 1`, seqName).Scan(&inc); err != nil || !inc.Valid || inc.Int64 <= 0 {
		return fallback
	}
	return inc.Int64
}

// ExecManyInDatabase 在一个事务里逐条执行语句（见 BatchExecuter）。
// 与 ExecInDatabase 一样忽略 db：PG 的 schema 由语句自己带前缀。
func (a *pgAdapter) ExecManyInDatabase(ctx context.Context, _ string, stmts []string) (int64, error) {
	if len(stmts) == 0 {
		return 0, nil
	}
	return batchExec(ctx, a.db, stmts)
}
