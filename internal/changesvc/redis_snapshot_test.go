package changesvc

import (
	"context"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

// fakeSnap 是可控的 Redis 快照采集替身。
type fakeSnap struct {
	snaps []redisq.RedisSnapshot
	err   error
}

func (f fakeSnap) SnapshotKeys(context.Context, []string) ([]redisq.RedisSnapshot, error) {
	return f.snaps, f.err
}

// 只要有一个 key 没采到，整条变更就不能生成回滚语句。
//
// 这是 set 变更回滚成裸 DEL 的根因：半套快照里，没采到的 key 会被 BuildRollback
// 当成「原本不存在」，生成的 DEL 一执行就把业务数据删了。所以这里要求
// 回滚为空 + 明确告警，而不是给出一份看着完整、其实只覆盖一部分的清单。
func TestSnapshotChange_PartialRedisSnapshotRefusesRollback(t *testing.T) {
	svc := &Service{}
	b := &Backend{Redis: &adapter.RedisExecutor{Snapshot: fakeSnap{snaps: []redisq.RedisSnapshot{
		{Key: "a", Type: "unknown", Truncated: true},
		{Key: "h", Type: "hash"},
	}}}}
	snap, rb := svc.SnapshotChange(context.Background(),
		Target{Type: model.TypeRedis, Database: "0"}, b, "SET a 1\nHSET h f v")
	if rb != "" {
		t.Fatalf("有 key 没采到时不能生成回滚语句，实际:\n%s", rb)
	}
	if snap == nil || !snap.Truncated || !strings.Contains(snap.Warning, "没读到") {
		t.Fatalf("应标成不可回滚并给出原因，实际 %+v", snap)
	}
}

// 全部 key 都采到（哪怕原本不存在）时才生成回滚。
func TestSnapshotChange_FullRedisSnapshotBuildsRollback(t *testing.T) {
	svc := &Service{}
	b := &Backend{Redis: &adapter.RedisExecutor{Snapshot: fakeSnap{snaps: []redisq.RedisSnapshot{
		{Key: "s", Type: "set", Items: []string{"m1", "m2"}},
	}}}}
	_, rb := svc.SnapshotChange(context.Background(),
		Target{Type: model.TypeRedis, Database: "0"}, b, "SADD s m3")
	want := "DEL s\nSADD s m1 m2\nPERSIST s"
	if rb != want {
		t.Fatalf("got %q, want %q", rb, want)
	}
}

// 连接未装配（快照采集完全没有结果）时，沿用「没有自动回滚」的口径：
// 回滚语句为空、告警说明原因，调用方据此拒绝提交。
func TestSnapshotChange_NoRedisSnapshotMeansNoRollback(t *testing.T) {
	svc := &Service{}
	b := &Backend{Redis: &adapter.RedisExecutor{}}
	snap, msg := svc.SnapshotChange(context.Background(),
		Target{Type: model.TypeRedis, Database: "0"}, b, "SET a 1")
	// 第二个返回值是「没有回滚语句」的原因，必须非空——空的会被调用方
	// 报成笼统的「这条变更无法生成回滚语句」，用户看不出是连不上。
	if msg == "" {
		t.Fatalf("没有快照时必须给出不能回滚的原因")
	}
	if snap == nil || snap.Warning != msg {
		t.Fatalf("快照上的告警应与返回值一致，实际 %+v / %q", snap, msg)
	}
}
