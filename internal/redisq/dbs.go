package redisq

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// DBInfo 描述一个 Redis 实例的 db 情况，供前端把「手填 db 号」换成可选列表。
//
// Redis 没有「列出所有 db」的命令，这里的信息来自三条命令，各有盲区：
//   - INFO server  → cluster_enabled：集群模式只有 db 0，其他号一律 SELECT 失败
//   - INFO keyspace → 当前**非空**的 db；空库不会出现，key 过期后会「消失」
//   - CONFIG GET databases → 实例配置的 db 数量（默认 16）；ACL 收掉 config 权限、
//     rename-command / 托管服务禁用时会失败，此时改用逐 db SELECT 探测（见 probeDBCount）
//
// 因此 Count 始终是「可用的 db 数量」，NonEmpty 是其中当前有数据的那些。
// 前端据此做成「可选可填」：探测有上限，不能做成只能选的下拉。
type DBInfo struct {
	// Count 是实例配置的 db 数量；拿不到时为 0（见 ConfigDenied）。
	Count int
	// NonEmpty 是当前有 key 的 db 号，升序去重。
	NonEmpty []int
	// Cluster 表示集群模式实例：只有 db 0 可用。
	Cluster bool
	// ConfigDenied 表示 CONFIG GET 不可用，Count 来自 SELECT 探测。
	ConfigDenied bool
	// ScanMaxKeys 是模糊查询单次最多返回的 key 数（REDIS_SCAN_MAX_KEYS），
	// 前端据此给「限 N 行」输入框设上限，免得用户填了 1000 却只拿到 200 以为是 bug。
	ScanMaxKeys int
}

// ListDBs 探测实例的 db 情况。
//
// INFO 与 CONFIG 都是实例级命令，与当前连接 SELECT 到哪个 db 无关，
// 调用方用任意 db 的连接都行。INFO 失败直接报错（没有它什么都判断不了）；
// CONFIG 失败只记在 ConfigDenied 里，不算错误。
func (c *Client) ListDBs(ctx context.Context) (*DBInfo, error) {
	info := &DBInfo{NonEmpty: []int{}, ScanMaxKeys: c.maxKeys}

	if srv, err := c.rdb.Info(ctx, "server").Result(); err == nil {
		info.Cluster = parseInfoField(srv, "cluster_enabled") == "1"
	}

	ks, err := c.rdb.Info(ctx, "keyspace").Result()
	if err != nil {
		return nil, fmt.Errorf("redis info keyspace: %w", err)
	}
	nonEmpty := parseKeyspaceDBs(ks)

	if info.Cluster {
		info.Count = 1
		for _, n := range nonEmpty {
			if n == 0 {
				info.NonEmpty = append(info.NonEmpty, 0)
			}
		}
		return info, nil
	}

	// 候选要与 NonEmpty 取并集：CONFIG 的数量在运行期可改（CONFIG SET databases），
	// 以实际有数据的 db 为准补上超出范围的号，总比漏掉强。
	cfg, err := c.rdb.ConfigGet(ctx, "databases").Result()
	if err != nil {
		info.ConfigDenied = true
	} else if n, perr := strconv.Atoi(strings.TrimSpace(cfg["databases"])); perr != nil {
		info.ConfigDenied = true
	} else {
		info.Count = n
	}

	if info.ConfigDenied {
		// CONFIG 不可用时不退化成「只列非空 db」：那是把「空库」和「不存在」混在一起，
		// 用户会以为实例只有这几个 db。改为逐 db SELECT 探测——Redis 对越界 db 返回
		// "ERR DB index is out of range"，这是唯一不依赖 CONFIG 的权威答案。
		info.Count = probeDBCount(ctx, c.rdb.Options(), info.NonEmpty)
	}
	for _, n := range info.NonEmpty {
		if n >= info.Count {
			info.Count = n + 1
		}
	}
	info.NonEmpty = nonEmpty
	return info, nil
}

// probeMaxCount 是 SELECT 探测的 db 上限。实例配置超过它的极少（默认 16）；
// 探测本身对每个 db 建一次连接，不设上限会在异常实例上把请求拖死。
const probeMaxCount = 256

// probeDBCount 用「新连接 + SELECT n + PING」逐个探测，返回第一个越界的 db 号
// （即可用的 db 数量）。从 known 中最大的 db 号 + 1 开始探：INFO 已证明它们存在，
// 跳过能省掉绝大部分建连；下限 1，db 0 总存在。
//
// 探测串行：每次成功只是建连 + PING，几毫秒；越界立刻返回，正常实例 16 次就结束。
func probeDBCount(ctx context.Context, opts *redis.Options, known []int) int {
	// floor 是返回值的下限：db 0 总是存在（至少 1），INFO 已知有数据的 db 也一定存在
	floor := 1
	for _, n := range known {
		if n+1 > floor {
			floor = n + 1
		}
	}
	// 从 floor 开始探测：已知存在的 db 不用再探（known 最大的那个以下全在）
	n := floor
	for ; n < probeMaxCount; n++ {
		if !probeSelect(ctx, opts, n) {
			break
		}
	}
	return n
}

// probeSelect 是 selectWorks 的可替换入口，便于在单测里伪造「越界」而不连真实实例。
var probeSelect = selectWorks

// selectWorks 判断 db 号是否可用：建连 → PING（驱动在建连后发 SELECT，越界在此报错）→ 关闭。
func selectWorks(ctx context.Context, opts *redis.Options, db int) bool {
	o := *opts
	o.DB = db
	c := redis.NewClient(&o)
	defer c.Close()
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return c.Ping(pctx).Err() == nil
}

// parseKeyspaceDBs 解析 INFO keyspace 的输出，取出有 key 的 db 号。
//
// 行形如 `db0:keys=12,expires=3,avg_ttl=0`；集群模式下每行前带 shard 前缀
// （`db0:keys=...` 仍以 `db<N>:` 开头），# Header 行与空行跳过。
func parseKeyspaceDBs(info string) []int {
	seen := map[int]bool{}
	var out []int
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "db") {
			continue
		}
		colon := strings.Index(line, ":")
		if colon < 0 {
			continue
		}
		n, err := strconv.Atoi(line[2:colon])
		if err != nil || n < 0 || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	// INFO 按 db 号升序输出，但不依赖这一点：多次 INFO 或代理解析后顺序没有保证
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// parseInfoField 取 INFO 输出里某个字段的值（`cluster_enabled:0`），找不到返回空串。
func parseInfoField(info, field string) string {
	prefix := field + ":"
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(line[len(prefix):])
		}
	}
	return ""
}
