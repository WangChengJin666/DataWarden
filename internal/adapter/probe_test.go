package adapter

import (
	"context"
	"strings"
	"testing"
	"time"
)

// PostgreSQL 的库名（引导库）留空时**不再被前置拦截**（迁移 0042）：
// newPostgres 回落到 postgres，测试连接必须与保存 / 查询同一口径，
// 否则会出现「保存能成功、查询能跑，唯独测试连接说不可能」的两套事实。
//
// 变异哨兵：把 probe.go 里那段 PG 空库名拦截加回去 → 这条用例会红
//（错误文案里又会出现「必须填写库名」）。
func TestProbe_PostgresAllowsEmptyDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 用不存在的端口：它会因「连不上」失败，而不是因「库名为空」失败。
	_, err := Probe(ctx, ProbeConfig{
		Type: "postgresql", Host: "127.0.0.1", Port: 5998,
		Database: "", User: "u", Password: "p",
	})
	if err == nil {
		t.Fatal("expected connection error on unused port")
	}
	if strings.Contains(err.Error(), "必须填写库名") {
		t.Errorf("postgres must not require a database, got %v", err)
	}
	// 刻意**不**断言驱动错误里带 "postgres" / 端口：那取决于驱动版本与
	// 端口是否被占用，断言它们会让用例假红 / 假绿。这条只钉一件事：
	// 缺库名不再被前置拦截。
}

// MySQL 允许不指定库，因此不能因为库名为空就在探测阶段直接拒绝。
// 这里用不存在的端口验证：它会因「连不上」失败，而不是因「库名为空」失败。
func TestProbe_MySQLAllowsEmptyDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := Probe(ctx, ProbeConfig{
		Type: "mysql", Host: "127.0.0.1", Port: 5999,
		Database: "", User: "u", Password: "p",
	})
	if err == nil {
		t.Fatal("expected connection error on unused port")
	}
	if strings.Contains(err.Error(), "必须填写库名") {
		t.Errorf("mysql must not require a database, got %v", err)
	}
}

// Redis 的 database 字段是 db 号，非整数要明确拒绝。
func TestProbe_RedisRejectsNonNumericDB(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := Probe(ctx, ProbeConfig{
		Type: "redis", Host: "127.0.0.1", Port: 6379,
		Database: "abc",
	})
	if err == nil {
		t.Fatal("expected error for non-numeric db")
	}
	if !strings.Contains(err.Error(), "必须是整数") {
		t.Errorf("unexpected error: %v", err)
	}
}

// MongoDB 现在已支持探测，但默认库必填：不指定库无法确定查哪个库。
func TestProbe_MongoDBRequiresDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := Probe(ctx, ProbeConfig{
		Type: "mongodb", Host: "127.0.0.1", Port: 27017,
	})
	if err == nil {
		t.Fatal("mongodb probe without database must fail")
	}
	if !strings.Contains(err.Error(), "默认库") {
		t.Errorf("error should mention the missing database, got: %v", err)
	}
}

// 连不上时必须返回错误，不能假装成功。
func TestProbe_MongoDBUnreachableIsError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping network probe in -short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// 用一个几乎不可能有 MongoDB 的端口
	_, err := Probe(ctx, ProbeConfig{
		Type: "mongodb", Host: "127.0.0.1", Port: 5999, Database: "test",
	})
	if err == nil {
		t.Fatal("mongodb probe against a dead port must not succeed")
	}
}

func TestProbe_RejectsUnknownType(t *testing.T) {
	ctx := context.Background()
	_, err := Probe(ctx, ProbeConfig{Type: "oracle"})
	if err == nil {
		t.Fatal("expected error for unknown type")
	}
}
