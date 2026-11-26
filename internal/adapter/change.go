package adapter

import (
	"context"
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

// ExecChange 在数据源的目标库下执行一条变更语句。
// 不支持的数据源类型返回 ErrWriteUnsupported。
func ExecChange(ctx context.Context, ad Adapter, db, sql string) (int64, error) {
	e, ok := ad.(Executer)
	if !ok {
		return 0, ErrWriteUnsupported
	}
	return e.ExecInDatabase(ctx, db, sql)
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
