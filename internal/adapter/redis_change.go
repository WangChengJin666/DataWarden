package adapter

import (
	"context"
	"errors"

	"github.com/opensourceprj/datawarden/internal/redisq"
)

// redisMetaAdapter 把 RedisExecutor 包装成 Adapter 形态，只为复用 ProbeWrite。
//
// 变更链路里 Redis 不是 Adapter（没有 SQL 连接），但「探测账号能不能写」
// 走的是同一个 WriteProber 接口。包一层而不是让 httpapi 自己 switch：
// 那种 switch 迟早会漏掉一种类型（漏了的表现就是「探测被跳过」，最危险）。
type redisMetaAdapter struct {
	*RedisExecutor
}

func (redisMetaAdapter) Ping(context.Context) error                           { return nil }
func (redisMetaAdapter) ListDatabases(context.Context) ([]string, error)      { return nil, nil }
func (redisMetaAdapter) ListTables(context.Context, string) ([]string, error) { return nil, nil }
func (redisMetaAdapter) Query(context.Context, string, int) (*QueryResult, error) {
	return nil, ErrWriteUnsupported
}
func (redisMetaAdapter) QueryWithArgs(context.Context, string, []any, int) (*QueryResult, error) {
	return nil, ErrWriteUnsupported
}
func (redisMetaAdapter) Close() error { return nil }

// AsAdapter 返回可用于 ProbeWrite 的 Adapter 形态。
func (r *RedisExecutor) AsAdapter() Adapter {
	if r == nil {
		return nil
	}
	return redisMetaAdapter{r}
}

// RedisExecutor 把 redisq 的写能力包装成「变更执行」的通用形态。
//
// 为什么不把它做成 Adapter：Adapter 是「SQL 类数据源的统一入口」，
// 带上 ExecRedisCommands 之后，PG / MySQL / Mongo 的适配器与测试替身
// 都要实现一个对它们毫无意义的方法。变更链路因此改为「拿到一个可选的
// 执行器」，由工厂按数据源类型决定接哪个。
//
// 与 RedisHandler 的 Queryer 分工一致：查询走只读通道（redisq.Client 的
// Fetch/Scan），变更走这里的白名单执行器，两条路不共用代码路径。
type RedisExecutor struct {
	// Exec 是执行器（redisq.Executor），保留接口形态便于测试注入。
	Exec RedisChangeExecer
	// Snapshot 采集一组 key 的前置状态。
	Snapshot RedisSnapshotter
	// Probe 探测账号是否有写权限。
	Probe func(ctx context.Context) error
}

// RedisChangeExecer 是执行变更命令清单的能力。
type RedisChangeExecer interface {
	Exec(ctx context.Context, cmds []redisq.RedisCommand) (redisq.ExecResult, error)
}

// RedisSnapshotter 是采集前置状态的能力。
type RedisSnapshotter interface {
	SnapshotKeys(ctx context.Context, keys []string) ([]redisq.RedisSnapshot, error)
}

// ProbeWrite 实现 WriteProber：账号没有任何写权限时返回 ErrReadOnlyAccount。
func (r *RedisExecutor) ProbeWrite(ctx context.Context) error {
	if r.Probe == nil {
		return nil
	}
	if err := r.Probe(ctx); err != nil {
		if errors.Is(err, redisq.ErrReadOnlyAccount) {
			return ErrReadOnlyAccount
		}
		return err
	}
	return nil
}

// ExecRedis 执行变更命令清单。
func ExecRedis(ctx context.Context, r *RedisExecutor, cmds []redisq.RedisCommand) (int64, error) {
	if r == nil || r.Exec == nil {
		return 0, ErrWriteUnsupported
	}
	res, err := r.Exec.Exec(ctx, cmds)
	return res.Affected, err
}

// SnapshotRedis 采集前置状态。
//
// 连接未配置（Snapshot 为 nil）时返回空快照而不是错误：
// 提交工单不该因为「Redis 客户端没装配」被打回，只是这条路没有自动回滚——
// 与「读不到原值」同一个口径（见 changesvc.SnapshotChange）。
func SnapshotRedis(ctx context.Context, r *RedisExecutor, keys []string) ([]redisq.RedisSnapshot, error) {
	if r == nil || r.Snapshot == nil {
		return nil, nil
	}
	return r.Snapshot.SnapshotKeys(ctx, keys)
}

// NewRedisExecutor 由 redisq 客户端构造执行器。
//
// 与查询共用同一个客户端（连接池、AUTH、db 号都一致），但只用白名单命令。
func NewRedisExecutor(c *redisq.Client) *RedisExecutor {
	return &RedisExecutor{
		Exec:     redisq.NewExecutor(c),
		Snapshot: c,
		Probe:    c.WriteProber,
	}
}

