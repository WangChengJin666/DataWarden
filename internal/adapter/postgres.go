package adapter

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

type pgAdapter struct {
	db  *sql.DB
	cfg ConnConfig
}

// pgBootstrapDB 是引导库：数据源没填库名、调用方也没指定 database 时用它连上
// 实例。几乎所有 PostgreSQL 实例都有它，且不需要业务权限。
//
// 它只用于**探路**（测试连接、列库），不参与查询语义——用户查询走
// AdapterFactory 显式传入的 database。
const pgBootstrapDB = "postgres"

func newPostgres(cfg ConnConfig) (*pgAdapter, error) {
	// sslmode 之前硬编码成 disable：云厂商的 PG（RDS / ApsaraDB / TencentDB）
	// 基本强制 SSL，这条写死的 disable 会让它们一律连不上，
	// 报错还很难懂（server does not support SSL ... 的反向版本）。
	// 现在默认仍是 disable（内网直连最常见），但允许通过高级参数覆盖。
	sslMode := cfg.Options["sslmode"]
	if sslMode == "" {
		sslMode = "disable"
	}
	switch sslMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
		// 合法的 libpq sslmode
	default:
		return nil, fmt.Errorf(
			"sslmode 只支持 disable / allow / prefer / require / verify-ca / verify-full，当前为 %q", sslMode)
	}

	// 连接到的 database。优先级：高级参数 connect_db > 调用方指定的 database
	// > 数据源配置的引导库 > postgres。
	//
	// 多库之后（迁移 0042）数据源的 db_name 只是**引导库**，而查询 / 工单真正
	// 落在哪个 database 由调用方通过 ConnConfig.Database 传进来（AdapterFactory
	// 的第二个参数）。全部留空时回落到 postgres——几乎所有实例都有它，且不需要
	// 业务权限。
	//
	// 为什么必须在**构造连接时**一次定死，而不是让每个方法各自带一个 database
	// 参数：后者一旦某个调用点漏传，就会静默地连到引导库上执行用户的语句——
	// 那正是「改错库」的生产事故，而且没有任何编译期信号。走工厂参数的话，
	// 签名一变，编译器会把全部调用点逐个指出来。
	//
	// **connect_db 只在调用方没有指定 database 时才生效**（优先级反过来）。
	//
	// 多库之后调用方指定的 database 是鉴权对象的一部分
	// （ds:<id>:<db>:<schema>:<表>），库白名单闸门也按它判。若 connect_db
	// 仍然优先，语句会落在另一个库上——鉴权对象与执行目标不一致，
	// 白名单形同虚设，而界面上完全看不出来。
	// （数据源层面也会拒绝 PG 配 connect_db，见 httpapi.validateDatasource；
	// 这里是第二道防线，防止手工改库 / 旧数据绕过。）
	connectDB := cfg.Database
	if connectDB == "" {
		connectDB = cfg.Options["connect_db"]
	}
	if connectDB == "" {
		connectDB = pgBootstrapDB
	}

	// 用 key=value 形式而不是 URL：密码里出现 @ / : / ? 时 URL 需要转义，
	// 拼字符串很容易拼出连不上的 DSN，而 key=value 只需转义引号和反斜杠。
	dsn := fmt.Sprintf(
		"host=%s port=%d dbname=%s user=%s password=%s sslmode=%s",
		quoteDSNValue(cfg.Host), cfg.Port, quoteDSNValue(connectDB),
		quoteDSNValue(cfg.User), quoteDSNValue(cfg.Password), sslMode,
	)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	return &pgAdapter{db: db, cfg: cfg}, nil
}

// quoteDSNValue 给 key=value 形式的 DSN 值加引号并转义。
//
// libpq 的规则是：值里含空格或引号时用单引号包裹，内部单引号和反斜杠
// 用反斜杠转义。不处理的话，密码里有空格就解析失败。
func quoteDSNValue(v string) string {
	if v == "" {
		return "''"
	}
	if !strings.ContainsAny(v, " '\\") {
		return v
	}
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	return "'" + r.Replace(v) + "'"
}

func (a *pgAdapter) Ping(ctx context.Context) error {
	return a.db.PingContext(ctx)
}

// ListDatabases 列出当前账号可 CONNECT 的 **database**。
//
// 多库之后（迁移 0042）这里返回的是真正的 database，不再是 schema——schema
// 改由 ListSchemas 提供。这与 MySQL 的语义终于对齐了（那边 ListDatabases
// 一直就是库名）。
//
// ## 为什么必须自己加 has_database_privilege
//
// MySQL 的 SHOW DATABASES 自带权限过滤，而 pg_database 是**共享目录**：
// 任何连得上的账号都能看到实例上全部库名，与它有没有权限无关。不加这一句
// 等于把「这个实例上有哪些业务库」（工资库、人事库……）泄露给每一个能连上
// 的账号。
//
// ## 它不保证什么
//
// 只说明「能连上」，**不说明「库里有表可读」**——表 / 列权限必须连进那个库
// 查 information_schema 才知道。所以它只是候选列表，不能当授权判据；
// 真正的判定在 querysvc 的 Casbin。
//
// 排除 datallowconn = false 的库（template0）与模板库：它们连不上，列出来
// 只会让用户选一个必然报错的项。
func (a *pgAdapter) ListDatabases(ctx context.Context) ([]string, error) {
	rows, err := a.db.QueryContext(ctx,
		`SELECT datname FROM pg_database
		 WHERE datallowconn
		   AND NOT datistemplate
		   AND has_database_privilege(datname, 'CONNECT')
		 ORDER BY datname`)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// ListSchemas 列出**当前连接所在 database** 下可访问的 schema。
//
// 它是迁移 0042 之前 ListDatabases 的实现：那时「库」这一层在 PG 上指的
// 就是 schema。现在 database 归 ListDatabases，schema 归这里。
//
// 调用方必须用「已经连到目标 database」的适配器来调（AdapterFactory 的
// 第二个参数传目标库）——schema 清单是**每个 database 各一份**的，
// 在 A 库上查不到 B 库的 schema。
//
// 排除 pg_catalog / information_schema：它们是系统 schema，在补全里列出来
// 只会干扰用户（且基本都是无关内容）。
func (a *pgAdapter) ListSchemas(ctx context.Context) ([]string, error) {
	rows, err := a.db.QueryContext(ctx,
		`SELECT nspname FROM pg_namespace
		 WHERE nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
		   AND nspname NOT LIKE 'pg_temp%'
		   AND nspname NOT LIKE 'pg_toast_temp%'
		 ORDER BY nspname`)
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// ListTables 列出指定 schema 下的表与视图。
//
// db 参数语义是 **schema**（与 ListSchemas 的返回值一致，不是 ListDatabases）。
// 表在哪个 database 由适配器连的那个库决定——调用方必须用连到目标 database
// 的适配器来调。
//
// 显式限定 table_type：只排除系统表，保留 VIEW / MATERIALIZED VIEW，
// 因为只读查询里查视图是常态，补全列表里没有它反而奇怪。
func (a *pgAdapter) ListTables(ctx context.Context, db string) ([]string, error) {
	rows, err := a.db.QueryContext(ctx,
		`SELECT table_name FROM information_schema.tables
		 WHERE table_schema = $1
		   AND table_type IN ('BASE TABLE', 'VIEW', 'MATERIALIZED VIEW')
		 ORDER BY table_name`, db)
	if err != nil {
		return nil, fmt.Errorf("list tables: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// ListSchema 一次性返回指定 schema 下所有表（含视图）的字段名。
//
// 查询页的 SQL 编辑器要靠它做 `别名.` 的字段补全：别名指向哪张表只有
// 解析完语句才知道，逐表按需请求跟不上输入。这里一条 information_schema
// 查询就能覆盖整个 schema，代价远低于循环调用 Columns。
func (a *pgAdapter) ListSchema(ctx context.Context, db string) ([]TableColumns, error) {
	rows, err := a.db.QueryContext(ctx,
		`SELECT table_name, column_name FROM information_schema.columns
		 WHERE table_schema = $1
		 ORDER BY table_name, ordinal_position`, db)
	if err != nil {
		return nil, fmt.Errorf("list schema: %w", err)
	}
	defer rows.Close()

	return scanSchemaRows(rows)
}

// ListTableSchema 只取**一张**表的字段名（部分表授权时用，见 adapter.SchemaReader）。
//
// 必须按 table_schema 过滤：两个 schema 下都有 orders 时，只按表名查会把
// 两套列名合并返回，既出现重复项，也泄露了另一个 schema 的列名。
// 表不存在返回空切片而非错误（授权记录是历史快照，表可能已被删改）。
func (a *pgAdapter) ListTableSchema(ctx context.Context, db, table string) ([]string, error) {
	rows, err := a.db.QueryContext(ctx,
		`SELECT column_name FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = $2
		 ORDER BY ordinal_position`, db, table)
	if err != nil {
		return nil, fmt.Errorf("list table schema: %w", err)
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func (a *pgAdapter) Query(ctx context.Context, sqlText string, rowLimit int) (*QueryResult, error) {
	return a.query(ctx, sqlText, nil, rowLimit)
}

// QueryWithArgs 执行带参数的查询，仅用于元数据查询。
func (a *pgAdapter) QueryWithArgs(ctx context.Context, sqlText string, args []any, rowLimit int) (*QueryResult, error) {
	return a.query(ctx, sqlText, args, rowLimit)
}

func (a *pgAdapter) query(ctx context.Context, sqlText string, args []any, rowLimit int) (*QueryResult, error) {
	start := time.Now()
	stmt := sqlText
	// 带参数的语句不追加外层包裹：占位符绑定发生在最外层语句上，
	// 包一层子查询后 pgx 的 $1 解析会错位。
	if len(args) == 0 {
		l := rowLimit
		if l <= 0 {
			// 元数据查询用的是 0（不设上限）：不加这里会变成 LIMIT 1，
			// 表结构只剩第一列，主键列不在里面，自动回滚直接失效。
			l = 1000
		}
		stmt = EnsureRowLimit(sqlText, l+1)
	}

	rows, err := a.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("columns: %w", err)
	}
	cols = dedupeColumnNames(cols)

	// 空结果也必须序列化成 [] 而不是 null。
	//
	// Go 的 nil 切片在 JSON 里是 null，而前端把 rows 当数组用
	// （result.rows.map），拿到 null 直接抛 TypeError，整页白屏。
	// 零行是极常见的情况（条件不匹配、表为空），不能让它变成崩溃。
	res := &QueryResult{Columns: cols, Rows: make([][]interface{}, 0)}
	for rows.Next() {
		if rowLimit > 0 && len(res.Rows) >= rowLimit {
			res.Truncated = true
			break
		}
		vals := make([]interface{}, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("scan row: %w", err)
		}
		res.Rows = append(res.Rows, normalizeRow(vals))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate rows: %w", err)
	}
	res.RowCount = len(res.Rows)
	res.ElapsedMs = elapsed(start)
	return res, nil
}

func (a *pgAdapter) Close() error { return a.db.Close() }

// dedupeColumnNames 给重复的列名加序号前缀，让每一列都能在结果表里被区分。
//
// 为什么必须做：PostgreSQL 的结果集**允许有同名的列**。
// `SELECT * FROM app_user a INNER JOIN audit_log t ON a.id = t.actor_id`
// 会返回两个 id、两个 created_at。前端把它当 React key 用，重复键下
// 有一列渲染不出来；用户也无从知道哪个 id 属于哪张表。
//
// 为什么加序号而不是表名：database/sql 只给出列名（rows.Columns()），
// 拿不到来源表；而列名按位置一一对应，所以按位置打序号（"1.id"、"3.created_at"）是唯一
// 确定且不改动原名的做法。只给重名的列加前缀，其余列名保持原样——
// 大面积改名会让用户对着结果表找不到熟悉的列名。
func dedupeColumnNames(cols []string) []string {
	counts := make(map[string]int, len(cols))
	for _, c := range cols {
		counts[c]++
	}
	hasDup := false
	for _, n := range counts {
		if n > 1 {
			hasDup = true
			break
		}
	}
	if !hasDup {
		return cols
	}

	out := make([]string, len(cols))
	used := make(map[string]bool, len(cols))
	for i, c := range cols {
		name := c
		if counts[c] > 1 {
			// 序号用 1 起的位置编号，重名列之间天然不同；
			// 再加 while 兜住「库里本来就有叫 1.id 的列」这种极端情况。
			for suffix := i + 1; ; suffix++ {
				name = fmt.Sprintf("%d.%s", suffix, c)
				if !used[name] {
					break
				}
			}
		}
		used[name] = true
		out[i] = name
	}
	return out
}
