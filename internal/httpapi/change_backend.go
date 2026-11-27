package httpapi

import (
	"context"
	"fmt"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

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
	// Redis 按数据源 ID + db 号构造 Redis 目标（客户端复用，**不要 Close**）。
	Redis RedisTargetFactory
}

// Open 打开一次变更所需的连接。
//
// database 是工单的目标库：Redis 下是 db 号（数据源不绑定 db，申请人提交时选），
// SQL / MongoDB 下是库名或 schema，目前只有 Redis 的连接依赖它——
// SQL 适配器按数据源建连后由执行器自己 USE 目标库，Mongo 走适配器自带的默认库。
//
// 返回的 close 只会关闭本次新建的连接；复用型客户端（Redis）不动它。
// 调用方必须 defer close()。
func (f *ChangeBackend) Open(ds *model.Datasource, database string) (changesvc.Backend, func(), error) {
	var b changesvc.Backend
	switch ds.Type {
	case model.TypeRedis:
		if f.Redis == nil {
			return b, nil, fmt.Errorf("redis 变更未配置")
		}
		// db 号来自工单：提交时校验过是非负整数，这里仍要处理解析失败——
		// 存量工单或手工改库写进来的值没人保证过。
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
		svc, ok := target.Query.(*redisq.QueryService)
		if !ok {
			return b, nil, fmt.Errorf("redis 客户端不可用")
		}
		b.Redis = adapter.NewRedisExecutor(svc.Client)
		// Redis 客户端是缓存复用的：这里不关闭，否则下一个人拿到的是已关闭的连接
		return b, func() {}, nil

	case model.TypeMongoDB:
		if f.SQL == nil {
			return b, nil, fmt.Errorf("mongodb 变更未配置")
		}
		ad, err := f.SQL(ds.ID)
		if err != nil {
			return b, nil, err
		}
		b.SQL = ad
		return b, func() { _ = ad.Close() }, nil

	default:
		if f.SQL == nil {
			return b, nil, fmt.Errorf("变更执行未配置")
		}
		ad, err := f.SQL(ds.ID)
		if err != nil {
			return b, nil, err
		}
		b.SQL = ad
		return b, func() { _ = ad.Close() }, nil
	}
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
