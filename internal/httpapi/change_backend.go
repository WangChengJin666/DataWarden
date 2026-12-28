package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

// ErrChangeBackendNotConfigured 表示变更后端（SQL / Redis）没有装配。
//
// 这是**部署缺陷**而不是用户输入问题：用 errors.Is 判它，
// 不要靠匹配错误文案——文案一改就静默失效，而失效的表现是
// 「部署没配好却提示用户检查语句」，排障方向完全错。
var ErrChangeBackendNotConfigured = errors.New("变更执行未配置")

// ChangeBackend 按数据源与目标库装配变更链路要用的连接。
//
// 四种数据源共用一套状态机，但连接形态完全不同：
//   - MySQL / PostgreSQL：复用查询的适配器（ExecInDatabase / QueryInDatabase）
//   - MongoDB：复用适配器，但写必须打主节点，所以执行时另建 direct client
//   - Redis：不走 adapter.New（没有 SQL 连接），用缓存复用的客户端建写执行器
//
// 做成结构体方法而不是 handler 里内联，是因为「在哪断开连接」必须与「在哪建」
// 写在同一个函数里：Redis 与 Mongo 的客户端是复用 / 新建的，
// 而 SQL 适配器是每次新建的——如果调用方统一 close，会把复用的客户端关掉。
type ChangeBackend struct {
	// SQL 按数据源 ID 构造适配器（每次新建，调用方负责 Close）。
	SQL AdapterFactory
	// SQLRollback 是回滚专用的工厂（不校验 PG 库白名单）。nil 时回落 SQL。
	SQLRollback AdapterFactory
	// Redis 按数据源 ID + db 号构造 Redis 目标（客户端复用，**不要 Close**）。
	Redis RedisTargetFactory
}

// Open 打开一次变更所需的连接。
//
// database 是工单的目标库：Redis 下是 db 号（数据源不绑定 db，申请人提交时选），
// MySQL 下是库名（执行器自己 USE），PostgreSQL 下是 **schema**，MongoDB 下是库名。
//
// dbName 是 PostgreSQL 的目标 **database**（迁移 0042 的 change_ticket.db_name）：
// PG 一条连接只绑一个 database，连哪个库必须在建连接时定死，所以它单独一个参数，
// 不能与 database（schema）混用。其它类型传空串，工厂不会覆盖它们的默认库。
//
// 返回的 close 只会关闭本次新建的连接；复用型客户端（Redis）不动它。
// 调用方必须 defer close()。
func (f *ChangeBackend) Open(ds *model.Datasource, database, dbName string, rollback bool) (changesvc.Backend, func(), error) {
	var b changesvc.Backend
	// 回滚走不校验白名单的工厂（若装配了）：白名单被收窄后，
	// 已执行的工单仍然必须能撤回。
	sqlFactory := f.SQL
	if rollback && f.SQLRollback != nil {
		sqlFactory = f.SQLRollback
	}
	if rollback {
		logLegacyPGRollback(ds, dbName)
	}
	switch ds.Type {
	case model.TypeRedis:
		if f.Redis == nil {
			return b, nil, ErrChangeBackendNotConfigured
		}
		// db 号来自工单。执行路径在 runItem 里已经过 checkTicketRedisDB 核过，
		// 走到这里的一定是规范十进制；这里仍要处理解析失败——回滚路径不拦
		// 存量工单，"x/3" 这类旧写法仍用宽松的 ParseDBIndex 取尾段去连。
		db, err := redisq.ParseDBIndex(database)
		if err != nil {
			return b, nil, fmt.Errorf("工单的 redis db 号不合法（%q）：%w", database, err)
		}
		target, err := f.Redis(context.Background(), ds.ID, db)
		if err != nil {
			return b, nil, err
		}
		// RedisTarget.Query 在生产环境是 redisq.QueryService 包着复用的客户端。
		// 这里只取客户端本身：变更链路需要的是「能发写命令的连接」，
		// 而写命令的白名单在 redisq 里（见 redisq/write.go）。
		//
		// 用接口断言而不是具体类型：快照采集与写命令执行只依赖 redisq.Client，
		// 具体类型断言会把「包了一层」的实现判成不可用。客户端为 nil 时
		// redisq 自己会返回「连接未配置」，由调用方按「没有自动回滚」处理。
		svc, ok := target.Query.(interface{ SnapshotClient() *redisq.Client })
		if !ok {
			return b, nil, fmt.Errorf("redis 客户端不可用")
		}
		b.Redis = adapter.NewRedisExecutor(svc.SnapshotClient())
		// Redis 客户端是缓存复用的：这里不关闭，否则下一个人拿到的是已关闭的连接
		return b, func() {}, nil

	case model.TypeMongoDB:
		if sqlFactory == nil {
			return b, nil, ErrChangeBackendNotConfigured
		}
		ad, _, err := sqlFactory(ds.ID, "")
		if err != nil {
			return b, nil, err
		}
		b.SQL = ad
		return b, func() { _ = ad.Close() }, nil

	default:
		if sqlFactory == nil {
			return b, nil, ErrChangeBackendNotConfigured
		}
		// 只有 PG 需要按 dbName 连库：MySQL 的库由执行器 USE 切换，
		// 传值过去反而会覆盖数据源配置的默认库（见 makeAdapterFactory）。
		connectDB := ""
		if ds.Type == model.TypePostgreSQL {
			connectDB = dbName
		}
		ad, _, err := sqlFactory(ds.ID, connectDB)
		if err != nil {
			return b, nil, err
		}
		b.SQL = ad
		return b, func() { _ = ad.Close() }, nil
	}
}

// normalizeTicketRedisDB 校验并归一工单里填的 Redis db 号，返回可直接用于
// 授权对象与落库的十进制字符串。
//
// 只接受纯十进制非负整数，刻意比 redisq.ParseDBIndex 严格：后者为了兼容
// "host:port/37" 会取最后一个 "/" 之后的尾段，而工单的 database 还要原样
// 拼进鉴权对象 ds:<id>:<database>:*——"3:x/5" 若被放行，授权按 db 3 判、
// 连接却落在 db 5。归一之后授权对象、工单展示、建连接三者是同一个值。
func normalizeTicketRedisDB(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("Redis 的目标库是 db 号，必须是非负整数")
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return "", fmt.Errorf("Redis 的目标库是 db 号，必须是非负整数，当前为「%s」", raw)
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return "", fmt.Errorf("Redis 的 db 号超出范围，当前为「%s」", raw)
	}
	return strconv.Itoa(n), nil
}

// checkTicketRedisDB 是执行前的第二道闸：数据源是 Redis 且不是回滚时，
// 工单记录的 db 号必须已经是规范写法（normalizeTicketRedisDB 的原样输出）。
//
// 提交入口已经归一过，所以正常工单一定通过；会走到错误分支的只有存量工单、
// 手工改库写进来的值。这种情况不能替用户修正后继续——授权判定与快照记录
// 都是按原串做的，静默换成规范值去连等于改了目标；只能按「没有执行」停下。
// 回滚路径刻意不拦：数据已经改进去了，无论当初怎么记的，必须还能撤回。
//
// 数据源读不到（dsErr != nil）时交回调用方原有的「没有执行」处理，这里不重复报。
func checkTicketRedisDB(ds *model.Datasource, dsErr error, rollback bool, database string) error {
	if dsErr != nil || rollback || ds.Type != model.TypeRedis {
		return nil
	}
	if canonical, err := normalizeTicketRedisDB(database); err != nil || canonical != database {
		return fmt.Errorf("[没有执行] 工单记录的 Redis db 号「%s」不是规范的非负整数，语句没有发出去。"+
			"请重新提交工单，在「目标 db 号」里填写 0 或正整数", database)
	}
	return nil
}

// checkTicketPGDB 是执行前的第二道闸：PostgreSQL 工单必须记着目标 database。
//
// 存量工单（迁移 0042 之前提交的）这一列是空的。**执行**必须拒：回落引导库
// 等于把语句落在建单时根本没打算改的库上——那正是「改错库」的生产事故，
// 而且它会在没有任何报错的情况下生效。
//
// 回滚**不拦**：存量单当初就是在数据源配置的那个库上执行的，回滚落回同一个库
// 恰好是对的；拦住它等于让已经改进去的数据无法撤回。这与 checkTicketRedisDB
// 「回滚路径刻意不拦」是同一条理由。
//
// 数据源读不到（dsErr != nil）时交回调用方原有的「没有执行」处理，这里不重复报。
func checkTicketPGDB(ds *model.Datasource, dsErr error, rollback bool, dbName string) error {
	if dsErr != nil || rollback || ds.Type != model.TypePostgreSQL {
		return nil
	}
	if strings.TrimSpace(dbName) == "" {
		return fmt.Errorf("[没有执行] 这张工单没有记录目标 database（迁移 0042 之前提交的存量工单），" +
			"语句没有发出去。请重新提交工单并选择目标库")
	}
	return nil
}

// logLegacyPGRollback 在回滚一张存量 PG 工单（db_name 为空）时留一行日志。
//
// 回滚刻意不拦（见 checkTicketPGDB），此时工厂会用数据源**当前**配置的引导库；
// 若 DBA 后来把引导库清空了，adapter 会回落到 postgres，回滚语句大概率 42P01。
// 这不是能在拦截层解决的问题（拦住等于让已改数据无法撤回），但必须留痕，
// 否则「回滚失败」查不出与引导库被改过有关。
func logLegacyPGRollback(ds *model.Datasource, dbName string) {
	if ds == nil || ds.Type != model.TypePostgreSQL || strings.TrimSpace(dbName) != "" {
		return
	}
	log.Printf("change ticket rollback: 存量 PG 工单没有 db_name，回滚落在数据源当前引导库 %q 上"+
		"（若它已被清空，会回落到 postgres）", ds.Database)
}

// ChangedTypes 是支持数据变更工单的数据源类型。
//
// 四种全支持：SQL 走行快照回滚，MongoDB 走文档快照回滚，Redis 走 key 快照回滚。
// 差异只体现在「有没有自动回滚」上（DDL 与无主键的表仍需手写），
// 而不是「能不能提交」——此前 Redis / Mongo 直接被拒，用户只能绕开平台改数据。
var ChangedTypes = []model.DatasourceType{
	model.TypeMySQL, model.TypePostgreSQL, model.TypeMongoDB, model.TypeRedis,
}

// ChangeTypeSupported 判断数据源类型是否支持变更工单。
func ChangeTypeSupported(t model.DatasourceType) bool {
	for _, x := range ChangedTypes {
		if x == t {
			return true
		}
	}
	return false
}
