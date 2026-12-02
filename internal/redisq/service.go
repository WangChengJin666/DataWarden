package redisq

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ParseDBIndex 解析 Redis 的 db 号。
// 工单的 database 字段对 Redis 存的是 db index（如 "37"），也兼容 "host:port/37" 的写法。
// 空值视为 db 0。数据源本身不再绑定 db，查询 / 导出的 db 号是整数，不经过这里。
func ParseDBIndex(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	// 兼容 "0" 与 "x/3" 两种写法，取最后一段
	if idx := strings.LastIndex(raw, "/"); idx >= 0 {
		raw = raw[idx+1:]
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid redis db index %q: %w", raw, err)
	}
	// 不校验上限：Redis 的 databases 数量可配置（默认 16，但可以改大），
	// 硬编码 15 会误拒合法的 db 号。越界时 SELECT 命令本身会报错。
	if n < 0 {
		return 0, fmt.Errorf("redis db index must be non-negative, got %d", n)
	}
	return n, nil
}

// QueryRequest 是一次 Redis 查询请求。
// 精确查询只看 Key；模糊查询只看 Pattern。
type QueryRequest struct {
	// Key 非空表示精确查询单个 key
	Key string
	// Pattern 非空表示模糊查询，必须带足够长的前缀
	Pattern string
	// RowLimit 控制模糊查询最多返回多少个 key
	RowLimit int
}

// QueryResponse 是 Redis 查询结果。
type QueryResponse struct {
	// Exact 为 true 时 Items 只有一条
	Exact     bool        `json:"exact"`
	Items     []*KeyValue `json:"items"`
	Truncated bool        `json:"truncated"`
	ElapsedMs int64       `json:"elapsed_ms"`
	// DB 是这次查询实际落在的 db 号，由 HTTP 层回填（客户端本身不记这个）。
	// 数据源不绑定 db，结果必须自带 db 号，用户才知道看到的是哪个库的数据。
	DB int `json:"db"`
}

// Queryer 是 Redis 查询的最小接口，便于在 HTTP 层注入替身。
type Queryer interface {
	Query(ctx context.Context, req QueryRequest) (*QueryResponse, error)
	// FetchKey 取单个 key 的值、剩余过期时间（毫秒）与元素总数，供工单「取值」用。
	//
	// 与 Query 分开而不是让调用方断言到 *Client：HTTP 层只依赖这个接口，
	// 多一个方法比多一处类型断言安全（断言失败会变成运行期 500）。
	//
	// ttlMs 语义与 PTTL 一致：-1 永不过期、-2 key 不存在、>0 剩余毫秒；
	// 另有 -3 表示「PTTL 本身失败，没读到」——它与 -1 必须分开，
	// 混同会让调用方把「不知道」当成「不会过期」，进而用不带 KEEPTTL 的 SET 清掉真实 TTL。
	// 不复用 KeyValue.TTL——它来自 TTL（秒），0 无法区分「马上过期」与「永不过期」。
	//
	// elementCount 是集合元素总数（list/set/zset）。**-1 表示未知**（计数命令失败），
	// 不能当成 0：0 是合法的「空集合」，两者混同会让界面把读失败显示成「共 0 项」。
	FetchKey(ctx context.Context, key string) (kv *KeyValue, ttlMs int64, elementCount int64, err error)
}

// QueryService 编排 Redis 查询：模式校验 → 执行 → 限制数量。
type QueryService struct {
	Client  *Client
	MaxKeys int
}

// NewQueryService 构造服务。maxKeys 为 0 时用 200。
func NewQueryService(c *Client, maxKeys int) *QueryService {
	if maxKeys <= 0 {
		maxKeys = 200
	}
	return &QueryService{Client: c, MaxKeys: maxKeys}
}

// ListDBs 探测实例的 db 情况（见 Client.ListDBs），HTTP 层经 RedisTarget.Query 调用。
func (s *QueryService) ListDBs(ctx context.Context) (*DBInfo, error) {
	if s == nil || s.Client == nil {
		return nil, errors.New("redis client not configured")
	}
	info, err := s.Client.ListDBs(ctx)
	if err != nil {
		return nil, err
	}
	// 以服务层的 MaxKeys 为准（它才是 Query 实际封顶用的值）
	if s.MaxKeys > 0 {
		info.ScanMaxKeys = s.MaxKeys
	}
	return info, nil
}

// Query 执行查询。精确与模糊二选一，都填或都不填都报错。
func (s *QueryService) Query(ctx context.Context, req QueryRequest) (*QueryResponse, error) {
	start := time.Now()

	key := strings.TrimSpace(req.Key)
	pattern := strings.TrimSpace(req.Pattern)

	if key != "" && pattern != "" {
		return nil, fmt.Errorf("key and pattern are mutually exclusive")
	}
	if key == "" && pattern == "" {
		return nil, fmt.Errorf("either key or pattern is required")
	}

	if key != "" {
		if !IsExactKey(key) {
			return nil, fmt.Errorf("exact query does not accept wildcards; use pattern instead")
		}
		kv, err := s.Client.Fetch(ctx, key)
		if err != nil {
			return nil, err
		}
		return &QueryResponse{Exact: true, Items: []*KeyValue{kv}, ElapsedMs: time.Since(start).Milliseconds()}, nil
	}

	// 模糊查询：先校验模式，避免宽泛扫描
	if err := ValidatePattern(pattern); err != nil {
		return nil, err
	}

	// limit 是本次最多返回多少个 key（RowLimit 只对模糊查询有意义：精确 key 恒为 1 条，
	// 集合内的元素数另由 maxItemsPerCollection 限制）。封顶 MaxKeys（REDIS_SCAN_MAX_KEYS），
	// 并在 SCAN 循环里生效，不是扫满再切。
	limit := req.RowLimit
	if limit <= 0 || limit > s.MaxKeys {
		limit = s.MaxKeys
	}

	keys, truncated, err := s.Client.ScanLimit(ctx, pattern, limit)
	if err != nil {
		return nil, err
	}

	if len(keys) > limit {
		keys = keys[:limit]
		truncated = true
	}

	items := make([]*KeyValue, 0, len(keys))
	for _, k := range keys {
		kv, err := s.Client.Fetch(ctx, k)
		if err != nil {
			// 单个 key 读取失败（并发删除等）不应让整批失败
			items = append(items, &KeyValue{Key: k, Type: "error"})
			continue
		}
		items = append(items, kv)
	}
	return &QueryResponse{
		Exact:     false,
		Items:     items,
		Truncated: truncated,
		ElapsedMs: time.Since(start).Milliseconds(),
	}, nil
}

// TTLUnknown 表示「这次没读到过期时间」（PTTL 调用失败）。
//
// 它与 -1（永不过期）必须分开：前者是读失败，后者是明确没有过期时间。
// 混在一起会让界面把「不知道」显示成「永不过期」，并让改值走 `SET k v`
// （不带 KEEPTTL）把真实的过期时间清掉。
const TTLUnknown int64 = -3

// ErrUnsupportedValueType 表示 key 的类型能被识别、但读不出可编辑的值
// （stream / geo 等）。它是「这类 key 不支持界面编辑」，不是服务端故障。
var ErrUnsupportedValueType = errors.New("redis value type is not editable in the UI")

// FetchKey 取单个 key 的完整状态，供数据更新工单的「界面编辑值」使用。
//
// 元素总数单独查：Fetch 的 list/set/zset 列表被 maxItemsPerCollection（1000）截断，
// 而界面要告诉用户「共 N 个，只展示前 1000 个」，否则用户会以为改完就全了。
// 被截断的是列表，不是计数——LLEN/SCARD/ZCARD 拿到的是真实总数。
//
// 只读：这里绝不出现任何写命令。
func (s *QueryService) FetchKey(ctx context.Context, key string) (*KeyValue, int64, int64, error) {
	if s == nil || s.Client == nil {
		return nil, 0, 0, errors.New("redis client not configured")
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, 0, 0, fmt.Errorf("key is required")
	}
	if !IsExactKey(key) {
		return nil, 0, 0, fmt.Errorf("工单只能针对单个精确 key，%q 里带了通配符", key)
	}

	kv, err := s.Client.Fetch(ctx, key)
	if err != nil {
		// stream / geo 这类 Fetch 读不出值的类型：不是服务端故障，是「界面改不了」。
		// 换成哨兵错误，让 HTTP 层回 200 + 明确类型，前端才能显示「请切到命令模式」，
		// 而不是弹一个 unsupported redis type 的 500。
		if errors.Is(err, ErrUnsupportedValueType) {
			// 类型名单独问一次：TYPE 是白名单里的只读命令，比从错误文本里抠更稳。
			//
			// TYPE 也失败（网络断 / ACL 拒）时必须回原始错误，不能回落成 "unknown"
			// 去伪装成「类型不支持」——那会把一次真实故障报成 200 + unsupported_type，
			// 用户看到「unknown 类型改不了」，永远查不到真正的原因。
			v, terr := s.Client.Read(ctx, "TYPE", key)
			if terr != nil {
				return nil, 0, 0, terr
			}
			typ, _ := v.(string)
			if typ == "" || typ == "none" {
				// 探测期间 key 被删了：按「不存在」处理，不是类型不支持
				return &KeyValue{Key: key, Type: "none"}, -2, 0, nil
			}
			return &KeyValue{Key: key, Type: typ}, -2, 0, ErrUnsupportedValueType
		}
		return nil, 0, 0, err
	}
	if kv.Type == "none" {
		return kv, -2, 0, nil
	}

	// PTTL 而不是 TTL：秒级返回 0 时无法区分「马上过期」与参数问题。
	//
	// 三态之外还有一个「未知」：PTTL 本身失败（网络、ACL 只给了部分命令）时
	// 不能当成 -1（永不过期）——那样界面会显示「永不过期」，而且前端据此生成的
	// `SET k v` 不带 KEEPTTL，会把 key 真实的过期时间清掉。
	// 用 -3 明确表示「这个值没读到」，前端据此既不显示「永不过期」，
	// 也在改值时保守地用 KEEPTTL。
	ttlMs := int64(TTLUnknown)
	if v, err := s.Client.Read(ctx, "PTTL", key); err == nil {
		if n, ok := v.(int64); ok {
			ttlMs = n // -1 / -2 / 毫秒，原样透出
		}
	}

	var count int64
	switch kv.Type {
	case "list":
		count = s.readInt(ctx, "LLEN", key)
	case "set":
		count = s.readInt(ctx, "SCARD", key)
	case "zset":
		count = s.readInt(ctx, "ZCARD", key)
	case "hash":
		// HLEN 没进只读白名单，但 Fetch 的 hash 分支是全量 HGETALL（不像
		// list/set/zset 那样按 maxItemsPerCollection 截断），所以 len 就是精确总数。
		// 代价是大 hash 本来就会整份读出来——那是 Fetch 既有的行为，不是这里引入的。
		count = int64(len(kv.Fields))
	}
	return kv, ttlMs, count, nil
}

// readInt 读一个返回整数的只读命令，失败返回 -1（**未知**，不是 0）。
//
// 为什么不用 0 兜错：0 是合法的元素总数（空集合）。用 0 兜失败会让界面把
// 「读不到总数」显示成「共 0 项」，而屏幕上明明列着 1000 个元素——
// 两个数字一个真一个假，用户无从判断哪个可信。
// 计数失败不该让整个「取值」失败（界面还能编辑），但也得让前端知道「总数未知」。
func (s *QueryService) readInt(ctx context.Context, name string, args ...string) int64 {
	v, err := s.Client.Read(ctx, name, args...)
	if err != nil {
		return -1
	}
	if n, ok := v.(int64); ok {
		return n
	}
	return -1
}

// SnapshotClient 返回底层的只读客户端（可能为 nil）。
//
// 变更链路要从「为查询准备的 QueryService」里拿到同一个连接去采集快照
// 与发写命令：连接池、AUTH、db 号必须与查询一致，另建一个客户端会落到
// 不同的 db 上。给一个显式方法而不是让调用方断言具体类型——
// 后者会把「包了一层」的实现（测试替身）判成不可用。
func (s *QueryService) SnapshotClient() *Client {
	if s == nil {
		return nil
	}
	return s.Client
}
