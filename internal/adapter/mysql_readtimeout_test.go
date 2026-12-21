package adapter

import (
	"context"
	"testing"
	"time"
)

// 这组用例钉住 queryReadTimeout 的两个分支：
//
//   - 有 ctx 截止时间 → 读超时取「剩余时间 + 2s」，让 ctx 的超时先触发
//     （变异哨兵：把实现改回写死 30s，本条立刻红——那正是修复前的缺陷，
//     QUERY_TIMEOUT_SEC 调多大对 MySQL 都不生效）；
//   - 无截止时间 → 回落 30s（回归保护：保证防御分支不变成无限等待）。

func TestQueryReadTimeout_FromCtxDeadline(t *testing.T) {
	// 截止时间设得比 30s 长：若实现恒返回 30s，这条会因方向不符而红。
	deadline := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	got := queryReadTimeout(ctx)
	// want 用与实现同源的 time.Until 计算，但两次取值有微秒级漂移，
	// 只断言方向与量级：略小于 2m+2s、绝不小于 2m（写死 30s 会落到这个区间外）。
	upper := 2*time.Minute + 2*time.Second
	lower := 2*time.Minute + time.Second
	if got > upper || got < lower {
		t.Fatalf("queryReadTimeout(deadline in ~2m) = %v, want in [%v, %v]", got, lower, upper)
	}
}

func TestQueryReadTimeout_NoDeadline(t *testing.T) {
	if got := queryReadTimeout(context.Background()); got != 30*time.Second {
		t.Fatalf("queryReadTimeout(no deadline) = %v, want 30s", got)
	}
}
