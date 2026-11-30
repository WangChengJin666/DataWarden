package redisq

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/opensourceprj/datawarden/internal/testutil"
)

// parseKeyspaceDBs 只认 `db<N>:` 开头的行，且升序去重。
func TestParseKeyspaceDBs(t *testing.T) {
	in := "# Keyspace\r\n" +
		"db0:keys=12,expires=3,avg_ttl=0\r\n" +
		"db10:keys=1,expires=0,avg_ttl=0\r\n" +
		"db2:keys=7,expires=0,avg_ttl=0\r\n" +
		"db2:keys=7,expires=0,avg_ttl=0\r\n" +
		"\r\n" +
		"dbx:keys=1\r\n" +
		"db-1:keys=1\r\n" +
		"db:keys=1\r\n"
	got := parseKeyspaceDBs(in)
	if len(got) != 3 || got[0] != 0 || got[1] != 2 || got[2] != 10 {
		t.Fatalf("parseKeyspaceDBs = %v, want [0 2 10]（升序去重，非法行跳过）", got)
	}
	if out := parseKeyspaceDBs(""); out != nil {
		t.Errorf("空输入应返回 nil，实际 %v", out)
	}
}

func TestParseInfoField(t *testing.T) {
	in := "# Server\r\nredis_version:7.2.4\r\ncluster_enabled:1\r\n\r\n"
	if v := parseInfoField(in, "cluster_enabled"); v != "1" {
		t.Errorf("cluster_enabled = %q, want 1", v)
	}
	if v := parseInfoField(in, "redis_version"); v != "7.2.4" {
		t.Errorf("redis_version = %q", v)
	}
	if v := parseInfoField(in, "nope"); v != "" {
		t.Errorf("缺失字段应返回空串，实际 %q", v)
	}
	// 前缀相同的字段不能串：cluster_enabled 不能匹配到 cluster_enabled_x
	if v := parseInfoField("cluster_enabled_x:9\n", "cluster_enabled"); v != "" {
		t.Errorf("字段名必须完整匹配冒号前缀，实际 %q", v)
	}
}

// 对真实实例探测一次：INFO / CONFIG 在常规部署下都可用，Count 至少为 1、
// 非空 db 一定落在 0..Count-1 内。没有 TEST_REDIS_ADDR 时跳过；
// 密码取 TEST_REDIS_PASSWORD（与 .env.example 一致）。只读命令，不写任何 key。
func TestClient_ListDBs_Integration(t *testing.T) {
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR 未配置，跳过")
	}
	host, dbStr, _ := strings.Cut(addr, "/")
	db := 0
	if dbStr != "" {
		n, err := strconv.Atoi(dbStr)
		if err != nil {
			t.Fatalf("TEST_REDIS_ADDR 的 db 段必须是整数: %v", err)
		}
		db = n
	}
	c, err := NewClient(host, "", os.Getenv("TEST_REDIS_PASSWORD"), db, 10)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info, err := c.ListDBs(ctx)
	if err != nil {
		t.Fatalf("ListDBs: %v", err)
	}
	if info.Count < 1 {
		t.Fatalf("Count = %d, want >= 1", info.Count)
	}
	// CONFIG 不可用时 Count 来自 SELECT 探测，必须覆盖所有非空 db
	if info.Count <= lastNonEmpty(info.NonEmpty) {
		t.Errorf("Count=%d 没有覆盖非空 db %v", info.Count, info.NonEmpty)
	}
	for i, n := range info.NonEmpty {
		if n >= info.Count {
			t.Errorf("非空 db %d 超出 Count=%d", n, info.Count)
		}
		if i > 0 && n <= info.NonEmpty[i-1] {
			t.Errorf("NonEmpty 未升序去重：%v", info.NonEmpty)
		}
	}
	if info.Cluster && (info.Count != 1 || len(info.NonEmpty) > 1) {
		t.Errorf("集群模式应只有 db 0：Count=%d NonEmpty=%v", info.Count, info.NonEmpty)
	}
	t.Logf("db info: count=%d nonEmpty=%v cluster=%v configDenied=%v",
		info.Count, info.NonEmpty, info.Cluster, info.ConfigDenied)
	if info.ScanMaxKeys != 10 {
		t.Errorf("ScanMaxKeys = %d, want 10（NewClient 的 maxKeys）", info.ScanMaxKeys)
	}
	svc := NewQueryService(c, 0)
	if got, _ := svc.ListDBs(ctx); got == nil || got.ScanMaxKeys != 200 {
		t.Errorf("QueryService.ListDBs 的 ScanMaxKeys 应取服务层的 MaxKeys（默认 200），实际 %+v", got)
	}

	// CONFIG 可用时，SELECT 探测必须给出同一个数量：CONFIG 被禁的实例就靠它兜底
	if !info.ConfigDenied && !info.Cluster {
		if got := probeDBCount(ctx, c.rdb.Options(), info.NonEmpty); got != info.Count {
			t.Errorf("SELECT 探测 = %d, CONFIG = %d，两者应一致", got, info.Count)
		}
	}
}

func lastNonEmpty(ns []int) int {
	last := -1
	for _, n := range ns {
		if n > last {
			last = n
		}
	}
	return last
}

// probeDBCount 逐个探测、在第一个越界处停下，且至少覆盖 INFO 已知的 db。
func TestProbeDBCount(t *testing.T) {
	orig := probeSelect
	defer func() { probeSelect = orig }()
	available := 4
	var probed []int
	probeSelect = func(_ context.Context, _ *redis.Options, db int) bool {
		probed = append(probed, db)
		return db < available
	}
	opts := &redis.Options{Addr: "unused"}

	if got := probeDBCount(context.Background(), opts, nil); got != 4 {
		t.Errorf("probeDBCount = %d, want 4", got)
	}
	// db 0 不探（总存在），从 1 探到第一个越界的 4 为止
	if len(probed) != 4 || probed[0] != 1 || probed[3] != 4 {
		t.Errorf("应探测 1..4 并在 4 处停下，实际 %v", probed)
	}

	// INFO 已知 db 37 有数据：37 以下的不再逐个探测（已知存在），结果至少 38
	probed = nil
	if got := probeDBCount(context.Background(), opts, []int{0, 37}); got != 38 {
		t.Errorf("probeDBCount(known 37) = %d, want 38", got)
	}
	if len(probed) != 1 || probed[0] != 38 {
		t.Errorf("已知 db 37 存在时应只探 38 并停下，实际 %v", probed)
	}

	// 只有 db 0 可用：探 1 即越界，结果 1，不返回 0
	available = 1
	if got := probeDBCount(context.Background(), opts, nil); got != 1 {
		t.Errorf("probeDBCount(只有 db 0) = %d, want 1", got)
	}

	// 探测全部成功时受上限约束，不能无限探下去
	available = 1 << 30
	if got := probeDBCount(context.Background(), opts, nil); got != probeMaxCount {
		t.Errorf("probeDBCount(超大实例) = %d, want %d", got, probeMaxCount)
	}
}

// ScanLimit 按调用方的 limit 截断，且不超过 maxKeys；Query 的 RowLimit 走的就是它。
// 对真实实例播种 dwtest: 前缀的 key，用完由 testutil 清理。
func TestScanLimit_Integration(t *testing.T) {
	addr := testutil.RedisAddr(t)
	testutil.CleanTestKeys(t, addr)
	t.Cleanup(func() { testutil.CleanTestKeys(t, addr) })
	ctx := context.Background()
	c, err := NewClient(addr, "", testutil.RedisPassword(), testutil.RedisDB(t), 4)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer c.Close()
	svc := NewQueryService(c, 4)
	for i := 1; i <= 3; i++ {
		if err := c.SetRaw(ctx, testutil.TestKeyPrefix+"lim:"+strconv.Itoa(i), "v", 0); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	pattern := testutil.TestKeyPrefix + "lim:*"

	cases := []struct {
		name     string
		limit    int
		wantKeys int
		wantTrun bool
	}{
		{"只要 1 个", 1, 1, true},
		{"恰好全量", 3, 3, false},
		{"超过实际数量", 10, 3, false},
		{"0 按服务端上限", 0, 3, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := svc.Query(ctx, QueryRequest{Pattern: pattern, RowLimit: tc.limit})
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			if len(res.Items) != tc.wantKeys || res.Truncated != tc.wantTrun {
				t.Errorf("RowLimit=%d → %d keys truncated=%v, want %d/%v", tc.limit, len(res.Items), res.Truncated, tc.wantKeys, tc.wantTrun)
			}
		})
	}

	// 直接调 ScanLimit：limit 超过 maxKeys（4）时按 maxKeys 截断
	keys, truncated, err := c.ScanLimit(ctx, pattern, 5000)
	if err != nil || len(keys) != 3 || truncated {
		t.Errorf("ScanLimit(5000) = %d keys truncated=%v err=%v，应不超过实际 3 个且不截断", len(keys), truncated, err)
	}
	// limit 小于匹配数时在扫描循环里就停：只要 1 个
	if keys, truncated, _ = c.ScanLimit(ctx, pattern, 1); len(keys) != 1 || !truncated {
		t.Errorf("ScanLimit(1) = %d keys truncated=%v", len(keys), truncated)
	}
}
