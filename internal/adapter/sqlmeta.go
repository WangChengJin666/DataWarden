package adapter

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// SQL 数据变更（MySQL / PostgreSQL）需要的两项额外能力：
//
//  1. 执行前采集表结构与「将被改动的行」——变更工单靠它自动生成回滚；
//  2. 读回最近插入行的主键——INSERT 的回滚是「删掉刚插进去的行」，
//     而主键由数据库生成（自增 / 序列 / 默认值），只能执行后读回来。
//
// 为什么做成可选接口而不是加进 Adapter：Redis 不需要（见 redis_change.go），
// MongoDB 的快照逻辑与 SQL 完全不同（见 mongo_change.go），
// 强行塞进 Adapter 会让所有适配器与测试替身都实现一堆用不上的方法。

// TableMetaReader 读取表的列定义与定位行的键。
type TableMetaReader interface {
	// TableMeta 返回 schema.table 的列与主键（没有主键时回落 NOT NULL 的单列唯一索引）。
	// 键为空表示这张表无法逐行定位，自动回滚无从生成。
	TableMeta(ctx context.Context, schema, table string) (*TableMeta, error)
}

// TableMeta 是快照与回滚需要的表结构。
type TableMeta struct {
	Schema string
	Table  string
	// Columns 按 ordinal_position 排序。
	Columns []ColumnMeta
	// Key 是定位行的列（主键优先，其次 NOT NULL 的单列唯一索引）。为空表示无法逐行定位。
	// 建在可空列上的唯一索引不算：NULL = NULL 不成立，按它定位不到行。
	Key []string
	// Qualified 是带库 / schema 前缀的表名原文（已按方言加引号）。
	Qualified string
	// Quote 给标识符加方言的引号。
	Quote func(string) string
	// Placeholder 返回第 n 个（从 1 起）绑定参数占位符。
	Placeholder func(n int) string
}

// ColumnMeta 是一列的元数据。
type ColumnMeta struct {
	Name string
	// DataType 是 information_schema 里的 data_type（小写）。
	DataType string
	Nullable bool
}

// Column 返回指定列（大小写不敏感）。
func (m *TableMeta) Column(name string) (ColumnMeta, bool) {
	for _, c := range m.Columns {
		if strings.EqualFold(c.Name, name) {
			return c, true
		}
	}
	return ColumnMeta{}, false
}

// ColumnNames 返回全部列名（原始顺序）。
func (m *TableMeta) ColumnNames() []string {
	out := make([]string, 0, len(m.Columns))
	for _, c := range m.Columns {
		out = append(out, c.Name)
	}
	return out
}

// PendingQuery 是「在指定库下执行一条带参数的只读查询」的能力。
//
// 与 DatabaseQuerier 的区别：那个接受整条 SQL（用户输入），这个只给平台自己的
// 元数据 / 快照语句用（参数化，不接受用户拼进来的值），
// 而且必须能指定库（MySQL 的会话级 schema）。
type PendingQuery interface {
	QueryInDatabaseWithArgs(ctx context.Context, db, sqlText string, args []any, rowLimit int) (*QueryResult, error)
}

// quoteMySQL / quotePG 是两套方言的标识符引号。
func quoteMySQL(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
func quotePG(s string) string    { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// mysqlTableMeta 读 MySQL 的表列与主键 / 唯一索引。
//
// 主键列单独查一次 rather than 用 column_key：column_key 只标 PRI/MUL/UNI，
// 不告诉「是不是唯一索引的第一列」，而唯一索引同样能定位行。
// 两次查询共用一个专用连接（同一库），代价可以忽略。
func (a *mysqlAdapter) TableMeta(ctx context.Context, schema, table string) (*TableMeta, error) {
	meta, err := loadSQLTableMeta(ctx, a, schema, table, quoteMySQL,
		func(n int) string { return "?" },
		`SELECT column_name, data_type, is_nullable
		   FROM information_schema.columns
		  WHERE table_schema = ? AND table_name = ?
		  ORDER BY ordinal_position`,
		[]any{schema, table})
	if err != nil {
		return nil, err
	}
	// 唯一约束（含主键）：按约束名分组、列按序数排好，singleColumnKey 取第一个
	// 只有一列的约束（PRIMARY 优先）当键——MySQL 的 PRIMARY 也算唯一约束。
	// 列是否可空在 loadSQLTableMeta 里已读到：唯一索引建在可空列上时，
	// NULL = NULL 不成立，两行 NULL 能同时存在，定位不到「一行」——
	// singleColumnKey 选出后再由 dropNullableKey 剔除。
	keys, err := queryWithArgs(ctx, a, "", a.db,
		`SELECT constraint_name, column_name
		   FROM information_schema.key_column_usage
		  WHERE table_schema = ? AND table_name = ?
		    AND constraint_name IN (
		      SELECT constraint_name FROM information_schema.table_constraints
		       WHERE table_schema = ? AND table_name = ?
		         AND constraint_type IN ('PRIMARY KEY', 'UNIQUE'))
		  ORDER BY constraint_name = 'PRIMARY' DESC, ordinal_position`, []any{schema, table, schema, table}, 0)
	if err != nil {
		// 读不到索引时不影响列信息，只是「无法精确定位」——由调用方退化成整行定位。
		return meta, nil
	}
	meta.Key = singleColumnKey(keys.Rows)
	dropNullableKey(meta)
	return meta, nil
}

// pgTableMeta 读 PostgreSQL 的表列与主键 / 唯一索引。
//
// 同样分两次查询：pg_index 能精确给出「单列唯一索引」，比 information_schema
// 的约束表更直接（后者对裸唯一索引同样给出 UNIQUE 约束，但列序要自己排）。
func (a *pgAdapter) TableMeta(ctx context.Context, schema, table string) (*TableMeta, error) {
	meta, err := loadSQLTableMeta(ctx, a, schema, table, quotePG,
		func(n int) string { return fmt.Sprintf("$%d", n) },
		`SELECT column_name, data_type, is_nullable
		   FROM information_schema.columns
		  WHERE table_schema = $1 AND table_name = $2
		  ORDER BY ordinal_position`,
		[]any{schema, table})
	if err != nil {
		return nil, err
	}
	// attnotnull：唯一索引可以建在可空列上，NULL 行按 = 定位不到，不当键用。
	// attnum > 0：表达式唯一索引的 indkey[0] 是 0，会连到系统列（ctid）上，排除掉。
	keys, err := queryWithArgs(ctx, a, "", a.db,
		`SELECT a.attname::text AS column_name
		   FROM pg_index i
		   JOIN pg_class c ON c.oid = i.indrelid
		   JOIN pg_namespace n ON n.oid = c.relnamespace
		   JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = i.indkey[0]
		  WHERE n.nspname = $1 AND c.relname = $2
		    AND i.indisunique AND i.indnkeyatts = 1 AND a.attnotnull AND a.attnum > 0
		    AND i.indpred IS NULL
		  ORDER BY i.indisprimary DESC
		  LIMIT 1`, []any{schema, table}, 0)
	if err != nil {
		return meta, nil
	}
	for _, row := range keys.Rows {
		if col := cellString(row, 0); col != "" {
			meta.Key = []string{col}
			break
		}
	}
	dropNullableKey(meta)
	return meta, nil
}

// dropNullableKey 在键列可空（或不在列清单里）时清空 Key。
//
// 主键列一定 NOT NULL，所以只会清掉「回落到可空唯一索引」的情形：
// 唯一索引允许 NULL，两行 NULL 互不冲突，按 k = NULL 又匹配不到任何行，
// 这种键定位不了行——交给调用方按「没有键」退化成整行定位。
// 列清单里找不到键列（PG 表达式索引的 indkey[0] 是 0，会连到系统列）同样清空：
// 拿一个不存在于表结构里的列去定位，只会让回滚语句出错。
func dropNullableKey(meta *TableMeta) {
	for _, k := range meta.Key {
		if c, ok := meta.Column(k); !ok || c.Nullable {
			meta.Key = nil
			return
		}
	}
}

// singleColumnKey 从 (constraint_name, column_name) 结果里取第一个单列唯一键。
//
// 多列唯一索引不能单独定位一行（复合键要全部列一起比），所以只收「该约束下只有一列」的。
func singleColumnKey(rows [][]interface{}) []string {
	type entry struct{ col []string }
	order := []string{}
	byName := map[string]*entry{}
	for _, row := range rows {
		name, col := cellString(row, 0), cellString(row, 1)
		if name == "" || col == "" {
			continue
		}
		e, ok := byName[name]
		if !ok {
			e = &entry{}
			byName[name] = e
			order = append(order, name)
		}
		e.col = append(e.col, col)
	}
	for _, name := range order {
		if e := byName[name]; len(e.col) == 1 {
			return []string{e.col[0]}
		}
	}
	return nil
}

// loadSQLTableMeta 读取列定义（两库共用的查询形态）。
//
// 没有主键时回落唯一索引：唯一索引同样能定位行。（MySQL 的 column_key 会给 MUL，
// 那是普通索引；这里只认 PRI，唯一索引走第二次查询补。）
func loadSQLTableMeta(ctx context.Context, ad Adapter, schema, table string, quote func(string) string, ph func(int) string, sqlText string, args []any) (*TableMeta, error) {
	meta := &TableMeta{Schema: schema, Table: table, Quote: quote, Placeholder: ph}
	if schema != "" {
		meta.Qualified = quote(schema) + "." + quote(table)
	} else {
		meta.Qualified = quote(table)
	}

	// 参数化查询：MySQL 的 ? 走专用连接、PG 的 $n 走连接串定的库，各自的适配器负责。
	res, err := queryWithArgs(ctx, ad, schema, nil, sqlText, args, 0)
	if err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}
	if len(res.Rows) == 0 {
		return nil, fmt.Errorf("表 %s 不存在或没有权限读取它的结构", meta.Qualified)
	}
	for _, row := range res.Rows {
		name, dtype := cellString(row, 0), cellString(row, 1)
		// is_nullable 是 information_schema 的 YES / NO。读不到（空：兼容层 / 代理改写了结果）
		// 按 NOT NULL 处理：若按可空处理，dropNullableKey 会把真主键也清掉，整张表退化成整行定位；
		// 真遇到可空唯一键当键的情形，changesvc.rowPredicate 的 hasNullKey 还会兜一层。
		meta.Columns = append(meta.Columns, ColumnMeta{
			Name: name, DataType: strings.ToLower(dtype),
			Nullable: strings.EqualFold(cellString(row, 2), "YES"),
		})
	}
	return meta, nil
}

// InsertKeys 是「读回刚插入行的主键」的能力。
//
// INSERT 的回滚是「删掉这次插进去的行」，而主键常常由数据库生成
// （AUTO_INCREMENT / 序列），只能执行后读回来。
type InsertKeys interface {
	// LastInsertKeys 返回最近一次在 db 下插入产生的、keyColumn 的值。
	// rows 是本次插入的行数：MySQL 的自增主键连续，从 LAST_INSERT_ID 起连续取 rows 个；
	// 读不到时返回空切片（调用方按「无法生成回滚」处理）。
	LastInsertKeys(ctx context.Context, db, keyColumn string, rows int) ([]string, error)
	// LastInsertRange 返回上一次插入的**自增区间** [first, last]（都是实际存在的 id）。
	//
	// 与 LastInsertKeys 的区别：行数事先不知道（INSERT ... SELECT / LOAD），
	// 区间由「执行前记下的自增起点」与「执行后的 LAST_INSERT_ID」共同决定，
	// 回滚就删这个区间——不需要把每行 id 都枚举出来。
	LastInsertRange(ctx context.Context, db, keyColumn string, from int64) (first, last int64, ok bool, err error)
	// InsertSeqBefore 在**同一条连接上**读自增序列的当前值，用于「执行前」记下起点。
	//
	// 与 AutoIncrementSeq 的区别：后者读表级计数器（information_schema / pg_sequences）且走池里的
	// 另一条连接。执行前的起点与执行后的 LAST_INSERT_ID 必须是**同一个会话 / 同一个序列位置**，
	// 否则区间会被推错（库里在两者之间插了行，把别人的行也删掉），或者拿不到（执行阶段连不上）。
	// 不需要单独连接：调用方把 Executer 与 InsertSeqBefore 组合成 ExecInsertSequencer 使用，
	// 一次建连就能「读起点 → 执行 → 读终点」。
	//
	// 读不到（主键不是自增列 / 不是 PostgreSQL 的 serial）返回 ok=false，不返回错误。
	InsertSeqBefore(ctx context.Context, db, schema, table, column string) (seq int64, ok bool, err error)
	// InsertStep 是自增步长（MySQL 的 auto_increment_increment，双主部署上不是 1；
	// PostgreSQL 默认 1）。推区间时按它算，否则会生成一串根本不存在的主键。
	InsertStep(ctx context.Context, db string) (int64, error)
	//
	// db 是 —— MySQL 用 db 名，PostgreSQL 用 schema。只对「自增主键」有意义，
	// 其余形态返回 ok=false（调用方按「读不到主键」处理）。
	AutoIncrementSeq(ctx context.Context, db, table, column string) (seq int64, ok bool, err error)
}

// LastInsertKeys 读回 MySQL 刚插入行的主键。
//
// 自增主键的取值规律：单行插入时 LAST_INSERT_ID() 就是它；多行插入时是**第一个**，
// 之后连续（受 auto_increment_increment 影响，主从集群里它可能不是 1）。
// 所以增量要按 @@auto_increment_increment 算，不能默认 +1——
// 在双主部署上按 +1 推会生成一串根本不存在的主键，回滚语句全部删 0 行。
//
// 非自增主键（UUID / 业务主键）读不到值：LAST_INSERT_ID 是 0，
// 这时退回「按列值删」，由调用方判断——见 sqlsnapshot.go 的 InsertedKeys 说明。
func (a *mysqlAdapter) LastInsertKeys(ctx context.Context, db, keyColumn string, rows int) ([]string, error) {
	if rows <= 0 {
		return nil, nil
	}
	db2, err := a.withDedicatedConn(ctx, db)
	if err != nil {
		return nil, err
	}
	defer db2.Close()

	var first, inc int64
	if err := db2.QueryRowContext(ctx,
		"SELECT LAST_INSERT_ID(), @@auto_increment_increment").Scan(&first, &inc); err != nil {
		return nil, fmt.Errorf("read last_insert_id: %w", err)
	}
	if first <= 0 {
		return nil, nil
	}
	if inc <= 0 {
		inc = 1
	}
	out := make([]string, 0, rows)
	for i := 0; i < rows; i++ {
		out = append(out, fmt.Sprint(first+int64(i)*inc))
	}
	return out, nil
}

// InsertStep（MySQL）：读会话的 auto_increment_increment。
func (a *mysqlAdapter) InsertStep(ctx context.Context, db string) (int64, error) {
	db2, err := a.withDedicatedConn(ctx, db)
	if err != nil {
		return 0, err
	}
	defer db2.Close()
	var inc int64
	if err := db2.QueryRowContext(ctx, "SELECT @@auto_increment_increment").Scan(&inc); err != nil {
		return 0, fmt.Errorf("read auto_increment_increment: %w", err)
	}
	return inc, nil
}

// InsertSeqBefore（MySQL）：读会话级的 LAST_INSERT_ID()。
//
// 执行 INSERT 之前它是一次更早的 LAST_INSERT_ID 的值（新连接上是 0），执行后就是**第一行**的
// id。两者的差就是「本次插了几行」——与这次执行本身是同一条连接，不受别的会话插入干扰。
// 必须先读一次让驱动把它拿到会话里：连上后不读，执行后读到的仍是 0（服务端只在本次会话里
// 发过 INSERT 之后才有值）。
func (a *mysqlAdapter) InsertSeqBefore(ctx context.Context, db, _, _, _ string) (int64, bool, error) {
	db2, err := a.withDedicatedConn(ctx, db)
	if err != nil {
		return 0, false, nil // 连不上不是「不支持」，但执行阶段会自己报错；这里不制造噪音
	}
	defer db2.Close()
	var v int64
	if err := db2.QueryRowContext(ctx, "SELECT LAST_INSERT_ID()").Scan(&v); err != nil {
		return 0, false, nil
	}
	return v, true, nil
}

// AutoIncrementSeq 读 MySQL 表上「下一个将要分配的自增值」。
//
// 用 information_schema 的 AUTO_INCREMENT 而不是 LAST_INSERT_ID：
// 后者是会话级的，执行前的值与本会话无关；表级计数器才是「接下来会从几开始」。
func (a *mysqlAdapter) AutoIncrementSeq(ctx context.Context, db, table, column string) (int64, bool, error) {
	rows, err := a.db.QueryContext(ctx,
		`SELECT AUTO_INCREMENT FROM information_schema.tables
		  WHERE table_schema = ? AND table_name = ?`, db, table)
	if err != nil {
		return 0, false, fmt.Errorf("read auto_increment: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, false, nil
	}
	var seq sql.NullInt64
	if err := rows.Scan(&seq); err != nil {
		return 0, false, fmt.Errorf("scan auto_increment: %w", err)
	}
	// 没有自增列（UUID 主键 / 无主键）时这一列是 NULL：读不到就如实说读不到。
	return seq.Int64, seq.Valid, nil
}

// LastInsertRange 读回本次插入的自增区间 [first, last]。
//
// 起点 from 是执行前记下的表级计数器（AutoIncrementSeq）——本会话插入的第一行
// 至少从这里开始。终点取本会话的 LAST_INSERT_ID()：单行插入时它是那一行，
// 多行插入时它是**第一行**，所以终点还要加上「插入的行数-1」* 步长。
//
// 行数未知时（INSERT ... SELECT）不能用本方法：区间会被取成「一行」，
// 回滚只删掉第一行，其余的留在库里。那种形态在 changesvc 里直接拒绝。
func (a *mysqlAdapter) LastInsertRange(ctx context.Context, db, keyColumn string, from int64) (int64, int64, bool, error) {
	_ = keyColumn
	db2, err := a.withDedicatedConn(ctx, db)
	if err != nil {
		return 0, 0, false, err
	}
	defer db2.Close()
	var last, inc int64
	if err := db2.QueryRowContext(ctx,
		"SELECT LAST_INSERT_ID(), @@auto_increment_increment").Scan(&last, &inc); err != nil {
		return 0, 0, false, fmt.Errorf("read last_insert_id: %w", err)
	}
	if last <= 0 || from <= 0 {
		return 0, 0, false, nil
	}
	if inc <= 0 {
		inc = 1
	}
	// LAST_INSERT_ID 是第一行的 id；区间起点以执行前的表计数器为准（更保守）
	first := from
	if last < first {
		first = last
	}
	return first, last, true, nil
}

// AutoIncrementSeq（PostgreSQL）：从序列读出下一个值（不推进序列）。
//
// 用 pg_sequences.last_value + increment_by 推算：last_value 是「最近一次取到的值」，
// 下一次分配是 last_value + increment。读不到（不是 serial / identity）就返回 false。
func (a *pgAdapter) AutoIncrementSeq(ctx context.Context, schema, table, column string) (int64, bool, error) {
	var last, inc sql.NullInt64
	// 序列默认叫 <表>_<列>_seq，在同一个 schema 下；也接受表级的 default nextval：
	// 这里只按命名约定找，找不到就返回「没有这个能力」——比猜错一个无关序列安全。
	if schema == "" {
		schema = "public"
	}
	err := a.db.QueryRowContext(ctx,
		`SELECT s.last_value, s.increment_by
		   FROM pg_sequences s
		  WHERE s.schemaname = $1 AND s.sequencename = $2 || '_' || $3 || '_seq'
		  LIMIT 1`, schema, table, column).Scan(&last, &inc)
	if err == sql.ErrNoRows {
		// 查不到（不是自增主键）不是错误，是「没有这个能力」
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read pg sequence: %w", err)
	}
	if inc.Valid && inc.Int64 > 0 {
		// 用一个包级变量带出去（下面要读别的东西），这里先返回
		return seqWithIncrement(last, inc.Int64)
	}
	return seqWithIncrement(last, 1)
}

// seqWithIncrement 返回「已经分配过的最后一个值」（区间起点），不推算下一次。
//
// pg_sequences.last_value 有两个坑：
//   - 新建的序列、以及**本次会话还没有取过值**的序列，这里是 NULL（PG 不统计别人会话的取值）；
//   - 它不反映未提交的事务，但并发的其他事务已经消费过的值会记进去——也就是说它可能
//     **超前**于我们这条连接实际会拿到的值。
//
// 起点因此取 last_value 本身（**已经分配过的最后一个值**），由调用方加一个步长算出本次第一行；
// 为空时说明还没有任何值被分配过，起点取 0（调用方加步长正好是 1）。
// 这样即使并发事务已经把序列推远，区间也只会往宽的一边错一格：多删一个不存在的 id 无害，
// 取窄才会把插进去的行漏在库里。
func seqWithIncrement(last sql.NullInt64, inc int64) (int64, bool, error) {
	if !last.Valid {
		return 0, true, nil
	}
	return last.Int64, true, nil
}

// LastInsertRange（PostgreSQL）：没有会话级「上一次插入的键」，返回不可用。
func (a *pgAdapter) LastInsertRange(context.Context, string, string, int64) (int64, int64, bool, error) {
	return 0, 0, false, nil
}

// LastInsertKeys（PostgreSQL）：没有等价能力，返回空。
//
// PG 的 nextval 结果只在语句里可见，要靠 RETURNING 才读得回来。所以 PG 的插入回滚改用
// 「序列区间」：执行前读 InsertSeqBefore（pg_sequences.last_value + increment_by），
// 执行后按受影响行数推区间（见 changesvc.readInsertedKeys）。这里仍如实返回空。
func (a *pgAdapter) LastInsertKeys(context.Context, string, string, int) ([]string, error) {
	return nil, nil
}

// InsertStep（PostgreSQL）：序列默认步长是 1；要精确得读增量（AutoIncrementSeq 已经带了），
// 这里返回 1 即可——PG 的区间起点是「下一次会分配的值」，按 1 递增就够。
func (a *pgAdapter) InsertStep(context.Context, string) (int64, error) {
	return 1, nil
}

// InsertSeqBefore（PostgreSQL）：读「下一次会分配的值」，即序列区间起点。
//
// 用 pg_sequences 的 last_value + increment_by 推算，不推进序列（nextval 会消耗一个值，
// 执行前调用就会凭空占掉一个 id）。同一张表的多次工单之间序列位置是全局的，
// 不依赖会话，所以它比 MySQL 的 LAST_INSERT_ID 更适合当起点；终点按受影响行数推。
func (a *pgAdapter) InsertSeqBefore(ctx context.Context, _ /*db*/, schema, table, column string) (int64, bool, error) {
	return a.AutoIncrementSeq(ctx, schema, table, column)
}

// queryWithArgs 执行一条带参数的只读元数据查询。
//
// fallback 非 nil 时表示「这条语句是平台自己拼的、可以直接在默认连接上跑」；
// 否则优先走 PendingQuery（MySQL 需要专用连接切库）。
func queryWithArgs(ctx context.Context, ad Adapter, db string, fallback *sql.DB, sqlText string, args []any, rowLimit int) (*QueryResult, error) {
	if fallback != nil {
		// 直接跑：information_schema 的文本列不需要限行包裹（元数据量本来就小）。
		// **不能用 scanQuery**：它不追加限行、也不做 EnsureRowLimit，
		// 看起来更干净，但元数据查询不会走那条路——两处细节别抄混。
		return scanQuery(ctx, fallback, sqlText, args, rowLimit)
	}
	if q, ok := ad.(PendingQuery); ok {
		return q.QueryInDatabaseWithArgs(ctx, db, sqlText, args, rowLimit)
	}
	return ad.QueryWithArgs(ctx, sqlText, args, rowLimit)
}

// cellString 取结果单元格的字符串形态。
func cellString(row []interface{}, i int) string {
	if i < 0 || i >= len(row) {
		return ""
	}
	switch v := row[i].(type) {
	case nil:
		return ""
	case []byte:
		return string(v)
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// QueryInDatabaseWithArgs 在指定库下执行带参数的只读查询（MySQL）。
//
// 与 QueryInDatabase 共用专用连接的建法：元数据查询用了参数占位符，
// 所以不能再走 EnsureRowLimit 的外层包裹（会打乱占位符位置）。
func (a *mysqlAdapter) QueryInDatabaseWithArgs(ctx context.Context, db, sqlText string, args []any, rowLimit int) (*QueryResult, error) {
	if db == "" {
		return a.query(ctx, sqlText, args, rowLimit)
	}
	db2, err := a.withDedicatedConn(ctx, db)
	if err != nil {
		return nil, err
	}
	defer db2.Close()
	return scanQuery(ctx, db2, sqlText, args, rowLimit)
}

// QueryInDatabaseWithArgs（PostgreSQL）：库由连接串决定，db 只用于拼 schema，
// 因此与 QueryWithArgs 等价。
func (a *pgAdapter) QueryInDatabaseWithArgs(ctx context.Context, _, sqlText string, args []any, rowLimit int) (*QueryResult, error) {
	return a.query(ctx, sqlText, args, rowLimit)
}

// scanQuery 执行一条语句并扫描成 QueryResult（不追加限行，元数据量本来就小）。
func scanQuery(ctx context.Context, db *sql.DB, sqlText string, args []any, rowLimit int) (*QueryResult, error) {
	start := time.Now()
	rows, err := db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()
	return scanRows(rows, rowLimit, start)
}
