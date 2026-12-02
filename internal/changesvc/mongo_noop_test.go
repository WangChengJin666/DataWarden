package changesvc

import (
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
)

// 「命中 0 条文档」的 MongoDB 更新 / 删除：回滚语句为空是**正确结果**，
// 提交流程必须允许（mongoNoopRollback），并且把原因写在 Warning 里给审批人看。
//
// 回归点：用户提交 deleteMany 时，只要条件当前筛不到文档，就被报成
// 「第 2 条：这条变更无法生成回滚语句，不能提交」——把「没有可改的数据」
// 说成了「语句形态不被支持」，用户改语句也解决不了。
func TestMongoNoopRollback_ZeroDocs(t *testing.T) {
	del, err := adapter.ParseMongoChange(`db.orders.deleteMany({"status": "canceled", "amount": {"$lt": NumberDecimal("1.00")}})`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	snap := &adapter.MongoChangeSnapshot{Collection: "orders", Existed: true}
	cmds, warn := adapter.BuildMongoRollback(del, snap, nil)
	if len(cmds) != 0 {
		t.Fatalf("零命中不该生成回滚：%v", cmds)
	}
	if warn == "" {
		t.Fatal("零命中必须给出说明，否则提交侧只能报「无法生成回滚语句」")
	}
	if !mongoNoopRollback(del, snap) {
		t.Fatalf("零命中必须判为无操作：warn=%q", warn)
	}

	upd, _ := adapter.ParseMongoChange(`db.orders.updateMany({"status": "canceled"}, {"$set": {"note": "x"}})`)
	if !mongoNoopRollback(upd, snap) {
		t.Fatal("零命中的 updateMany 也必须判为无操作")
	}
}

// 快照缺失 / 被截断 / 插入类都不能放行：那是「说不清」，不是「没事可做」。
func TestMongoNoopRollback_RejectsUnclearSnapshots(t *testing.T) {
	del, _ := adapter.ParseMongoChange(`db.orders.deleteMany({"a": 1})`)
	cases := map[string]*adapter.MongoChangeSnapshot{
		"nil 快照": nil,
		"截断":    {Existed: true, Truncated: true},
	}
	for name, snap := range cases {
		if mongoNoopRollback(del, snap) {
			t.Fatalf("%s 不能当作零命中放行", name)
		}
	}

	// 集合存在且有文档时，回滚为空说明生成环节出了问题，必须继续拒绝
	hasDoc := &adapter.MongoChangeSnapshot{Existed: true, Docs: []adapter.MongoDocSnapshot{{ID: "1", Doc: `{"_id":1}`}}}
	if mongoNoopRollback(del, hasDoc) {
		t.Fatal("有命中文档时回滚不该为空，不能按无操作放行")
	}

	// 插入类：回滚要等执行后按 _id 补，走 handler 的 pending 分支，不在这里放行
	ins, _ := adapter.ParseMongoChange(`db.orders.insertOne({"_id": 1, "a": "x"})`)
	empty := &adapter.MongoChangeSnapshot{Existed: true}
	if mongoNoopRollback(ins, empty) {
		t.Fatal("插入类不能走「零命中」放行，它有自己的补回滚路径")
	}
}

// drop 一个不存在的集合也是无操作（回滚什么都不用做）。
func TestMongoNoopRollback_DropMissingCollection(t *testing.T) {
	drop, err := adapter.ParseMongoChange(`db.orders.drop()`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	snap := &adapter.MongoChangeSnapshot{Collection: "orders", Existed: false}
	cmds, warn := adapter.BuildMongoRollback(drop, snap, nil)
	if len(cmds) != 0 || warn == "" {
		t.Fatalf("集合不存在时 cmds=%v warn=%q，应为空回滚 + 说明", cmds, warn)
	}
	if !mongoNoopRollback(drop, snap) {
		t.Fatal("drop 不存在的集合必须判为无操作")
	}
}

// 有命中文档时必须真的生成回滚，不能被「零命中」逻辑误判。
func TestMongoRollbackWithDocs(t *testing.T) {
	del, _ := adapter.ParseMongoChange(`db.orders.deleteOne({"_id": ObjectId("66f0c1aa2b1e4c0012a3b4c5")})`)
	snap := &adapter.MongoChangeSnapshot{
		Collection: "orders",
		Existed:    true,
		Docs: []adapter.MongoDocSnapshot{
			{ID: `{"$oid":"66f0c1aa2b1e4c0012a3b4c5"}`, Doc: `{"_id":{"$oid":"66f0c1aa2b1e4c0012a3b4c5"},"status":"canceled"}`},
		},
	}
	cmds, warn := adapter.BuildMongoRollback(del, snap, nil)
	if warn != "" || len(cmds) != 1 {
		t.Fatalf("cmds=%v warn=%q", cmds, warn)
	}
	if !strings.HasPrefix(cmds[0], `db.orders.insertOne({"_id":`) {
		t.Fatalf("删除的回滚应是用快照整条 insertOne：%s", cmds[0])
	}
	if mongoNoopRollback(del, snap) {
		t.Fatal("有命中文档时不能判为无操作")
	}
}
