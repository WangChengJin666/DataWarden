package redisq

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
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
	if info.ConfigDenied && info.Count != len(info.NonEmpty) {
		t.Errorf("CONFIG 不可用时候选应恰好是非空 db：Count=%d NonEmpty=%v", info.Count, info.NonEmpty)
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
}
