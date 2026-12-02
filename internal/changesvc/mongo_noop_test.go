package changesvc

import (
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
)

// 「命中 0 条文档」的 MongoDB 变更：提交必须成功，且回滚语句**非空**。
//
// 回归点（两轮）：
//  1. 最初零命中被报成「第 2 条：这条变更无法生成回滚语句」——把「没有可改的数据」
//     说成了「语句形态不被支持」；
//  2. 第一版修法是「回滚留空 + 额外放行」，这更危险：空回滚是平台上
//     「这条没有回滚手段」的哨兵，整单回滚走到它什么都不会执行，
//     而执行时若因为审批期间数据漂移真的删改了 N 条，数据就再也回不来。
//
// 现在的口径与 SQL 侧一致：零命中也产出一条**无害的空操作语句**
// （deleteMany 匹配空 _id 集合），非空、可解析、执行时影响 0 条。
func TestMongoZeroMatchRollbackIsNoopStatement(t *testing.T) {
	del, err := adapter.ParseMongoChange(`db.orders.deleteMany({"status": "canceled", "amount": {"$lt": NumberDecimal("1.00")}})`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	snap := &adapter.MongoChangeSnapshot{Collection: "orders", Existed: true}
	cmds, warn := adapter.BuildMongoRollback(del, snap, nil)
	if len(cmds) != 1 {
		t.Fatalf("零命中也要有一条回滚语句（空回滚会被当成「无法回滚」）：%v", cmds)
	}
	if warn == "" {
		t.Fatal("零命中必须给出原因说明，审批人要知道为什么会是一条空操作")
	}
	// 回滚语句必须能在白名单内被解析（执行回滚走的就是这条路径）
	rb, err := adapter.ParseMongoChange(cmds[0])
	if err != nil {
		t.Fatalf("生成的回滚无法解析：%v\n语句：%s", err, cmds[0])
	}
	if rb.Op != adapter.MongoDeleteMany {
		t.Fatalf("空操作回滚应为 deleteMany，实际 %s", rb.Op)
	}
	// 条件必须是「_id 属于空集合」——保证一条都匹配不到
	if !strings.Contains(cmds[0], `{"$in": []}`) {
		t.Fatalf("空操作回滚的条件必须匹配不到任何文档：%s", cmds[0])
	}

	upd, _ := adapter.ParseMongoChange(`db.orders.updateMany({"status": "canceled"}, {"$set": {"note": "x"}})`)
	cmds2, warn2 := adapter.BuildMongoRollback(upd, snap, nil)
	if len(cmds2) != 1 || warn2 == "" {
		t.Fatalf("零命中的 updateMany 同样要有一条空操作回滚：cmds=%v warn=%q", cmds2, warn2)
	}
	if _, err := adapter.ParseMongoChange(cmds2[0]); err != nil {
		t.Fatalf("updateMany 的空操作回滚无法解析：%v", err)
	}
}

// 有命中文档时必须真的按快照生成回滚，不能被「零命中」逻辑吞掉。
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
}

// 快照缺失 / 被截断时**仍然**不能生成回滚：那是「说不清」，不是「没事可做」。
func TestMongoRollbackRefusesUnclearSnapshot(t *testing.T) {
	del, _ := adapter.ParseMongoChange(`db.orders.deleteMany({"a": 1})`)

	cmds, warn := adapter.BuildMongoRollback(del, nil, nil)
	if len(cmds) != 0 || warn == "" {
		t.Fatalf("nil 快照不能生成回滚：cmds=%v warn=%q", cmds, warn)
	}

	cmds, warn = adapter.BuildMongoRollback(del, &adapter.MongoChangeSnapshot{Existed: true, Truncated: true}, nil)
	if len(cmds) != 0 || !strings.Contains(warn, "超过") {
		t.Fatalf("截断必须拒并说明原因：cmds=%v warn=%q", cmds, warn)
	}
}
