package adapter

import (
	"strings"
	"testing"
)

// 支持的写操作都能被解析成「集合 + 操作 + 条件」。
func TestParseMongoChange(t *testing.T) {
	cases := []struct {
		in     string
		op     MongoWriteOp
		coll   string
		db     string
		filter string
	}{
		{`db.users.insertOne({"_id": 1, "name": "a"})`, MongoInsertOne, "users", "", ""},
		{`db.shop.users.insertMany([{"_id": 1}, {"_id": 2}])`, MongoInsertMany, "users", "shop", ""},
		{`db.users.updateOne({"status": "a"}, {"$set": {"status": "b"}})`, MongoUpdateOne, "users", "", `{"status": "a"}`},
		{`db.users.updateMany({ "v": NumberLong("9007199254740993") }, {"$inc": {"n": 1}})`, MongoUpdateMany, "users", "", `{ "v": NumberLong("9007199254740993") }`},
		{`db.users.deleteOne({"_id": ObjectId("5f1f1b2b9b0e0a1f8c8b4567")})`, MongoDeleteOne, "users", "", ""},
		{`db.users.deleteMany({"obsolete": true});`, MongoDeleteMany, "users", "", ""},
		{`db.users.drop()`, MongoDrop, "users", "", ""},
		// 集合名里的点属于集合名本身（只有 drop 才把前缀当库）
		{`db.getCollection("sys.log").deleteOne({"_id": 1})`, MongoDeleteOne, "sys.log", "", ""},
		{`db.shop.users.drop()`, MongoDrop, "users", "shop", ""},
	}
	for _, c := range cases {
		ch, err := ParseMongoChange(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		if ch.Op != c.op || ch.Collection != c.coll || ch.Database != c.db {
			t.Errorf("%s => op=%s coll=%q db=%q", c.in, ch.Op, ch.Collection, ch.Database)
		}
		if c.filter != "" && ch.Filter != c.filter {
			t.Errorf("%s => filter %q, want %q", c.in, ch.Filter, c.filter)
		}
	}
}

// 不受支持 / 危险的写法必须在提交时就被拒，并说清为什么。
func TestParseMongoChange_Rejects(t *testing.T) {
	cases := []struct{ in, want string }{
		{"db.users.aggregate([{\"$match\": {}}])", "只支持"},
		{"db.users.bulkWrite([])", "只支持"},
		{"db.users.dropDatabase()", "只支持"},
		{"db.users.deleteMany({})", "必须带查询条件"},
		{"db.users.updateMany()", "必须带查询条件"},
		// 插入不带 _id：平台读不回本次插入的 id，回滚无从定位
		{"db.users.insertOne({\"a\": 1})", "必须显式写 _id"},
		{"db.users.insertMany([{\"_id\": 1}, {\"a\": 2}])", "必须显式写 _id"},
		{"db.users.updateOne({\"_id\": 1})", "第二个参数"},
		{"db.users.updateOne({\"_id\": 1}, {\"$set\": })", "不合法"},
		{"db.users.insertMany([])", "不能为空"},
		{"db.users.insertOne([1,2])", "不合法"},
		{"users.find({})", "期望 db."},
	}
	for _, c := range cases {
		_, err := ParseMongoChange(c.in)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q => err = %v, want contains %q", c.in, err, c.want)
		}
	}
}

// 插入语句自带的 _id 才能拿来生成回滚；缺一个就整条降级。
func TestInsertedIDs(t *testing.T) {
	ch, err := ParseMongoChange(`db.users.insertOne({"_id": ObjectId("5f1f1b2b9b0e0a1f8c8b4567"), "a": 1})`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ids := InsertedIDs(ch)
	if len(ids) != 1 || !strings.Contains(ids[0], "$oid") {
		t.Fatalf("ids = %v", ids)
	}

	// 缺 _id 的写法在解析阶段就会被拒（见 TestParseMongoChange_Rejects）
	if _, err := ParseMongoChange(`db.users.insertMany([{"_id": 1}, {"a": 2}])`); err == nil {
		t.Fatal("insertMany 里有文档缺 _id 必须被拒绝")
	}
}

// 回滚生成：更新 / 删除按 _id 还原，插入按 _id 删，drop 重建集合与索引。
func TestBuildMongoRollback(t *testing.T) {
	snap := &MongoChangeSnapshot{
		Database:   "shop",
		Collection: "users",
		Existed:    true,
		Docs: []MongoDocSnapshot{
			{ID: `{"$oid":"5f1f1b2b9b0e0a1f8c8b4567"}`, Doc: `{"_id":{"$oid":"5f1f1b2b9b0e0a1f8c8b4567"},"a":1}`},
		},
	}

	upd, err := ParseMongoChange(`db.users.updateOne({"_id": 1}, {"$set": {"a": 2}})`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cmds, warn := BuildMongoRollback(upd, snap, nil)
	// 命令里没写库前缀，回滚也就用裸集合名（执行时由工单的目标库决定）
	if warn != "" || len(cmds) != 1 || !strings.HasPrefix(cmds[0], `db.users.replaceOne({"_id": {"$oid":"5f1f`) {
		t.Fatalf("update rollback = %v (warn %q)", cmds, warn)
	}

	del, _ := ParseMongoChange(`db.users.deleteMany({"a": 1})`)
	cmds, _ = BuildMongoRollback(del, snap, nil)
	if len(cmds) != 1 || !strings.HasPrefix(cmds[0], `db.users.insertOne({"_id":`) {
		t.Fatalf("delete rollback = %v", cmds)
	}

	ins, _ := ParseMongoChange(`db.users.insertOne({"_id": 1})`)
	cmds, _ = BuildMongoRollback(ins, &MongoChangeSnapshot{Existed: false}, []string{"1", "2"})
	if len(cmds) != 2 || cmds[0] != `db.users.deleteOne({"_id": 1})` {
		t.Fatalf("insert rollback = %v", cmds)
	}

	drop, _ := ParseMongoChange(`db.users.drop()`)
	cmds, _ = BuildMongoRollback(drop, &MongoChangeSnapshot{
		Database: "shop", Collection: "users", Existed: true,
		Docs:    snap.Docs,
		Indexes: []string{`{"key":{"a":1},"name":"a_1"}`},
	}, nil)
	if len(cmds) != 3 || cmds[0] != `db.createCollection("users")` || !strings.HasPrefix(cmds[2], `db.users.createIndex(`) {
		t.Fatalf("drop rollback = %v", cmds)
	}
}

// 快照不完整时不能生成半截回滚。
func TestBuildMongoRollback_Truncated(t *testing.T) {
	upd, _ := ParseMongoChange(`db.users.updateMany({"a": 1}, {"$set": {"a": 2}})`)
	cmds, warn := BuildMongoRollback(upd, &MongoChangeSnapshot{Existed: true, Truncated: true}, nil)
	if len(cmds) != 0 || !strings.Contains(warn, "超过") {
		t.Fatalf("cmds=%v warn=%q", cmds, warn)
	}
}
