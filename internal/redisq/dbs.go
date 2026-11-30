package redisq

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// DBInfo 描述一个 Redis 实例的 db 情况，供前端把「手填 db 号」换成可选列表。
//
// Redis 没有「列出所有 db」的命令，这里的信息来自三条命令，各有盲区：
//   - INFO server  → cluster_enabled：集群模式只有 db 0，其他号一律 SELECT 失败
//   - INFO keyspace → 当前**非空**的 db；空库不会出现，key 过期后会「消失」
//   - CONFIG GET databases → 实例配置的 db 数量（默认 16）；ACL 收掉 config 权限、
//     rename-command / 托管服务禁用时会失败，此时 Count 为 0 且 ConfigDenied 为 true
//
// 因此 Count 未知时只能给出非空 db，**空库无法区分「存在但空」和「不存在」**。
// 前端据此做成「可选可填」，不能做成纯下拉。
type DBInfo struct {
	// Count 是实例配置的 db 数量；拿不到时为 0（见 ConfigDenied）。
	Count int
	// NonEmpty 是当前有 key 的 db 号，升序去重。
	NonEmpty []int
	// Cluster 表示集群模式实例：只有 db 0 可用。
	Cluster bool
	// ConfigDenied 表示 CONFIG GET 不可用，Count 不可信。
	ConfigDenied bool
}

// ListDBs 探测实例的 db 情况。
//
// INFO 与 CONFIG 都是实例级命令，与当前连接 SELECT 到哪个 db 无关，
// 调用方用任意 db 的连接都行。INFO 失败直接报错（没有它什么都判断不了）；
// CONFIG 失败只记在 ConfigDenied 里，不算错误。
func (c *Client) ListDBs(ctx context.Context) (*DBInfo, error) {
	info := &DBInfo{NonEmpty: []int{}}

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

	for _, n := range nonEmpty {
		if n >= info.Count {
			info.Count = n + 1
		}
	}
	info.NonEmpty = nonEmpty
	return info, nil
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
