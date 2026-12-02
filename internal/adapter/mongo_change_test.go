package adapter

import (
	"fmt"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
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

// 生成的回滚语句必须**能被平台自己解析**——执行回滚的第一件事就是 ParseMongoChange。
//
// 回归点：update 的回滚生成的是 replaceOne，而 replaceOne 一度不在白名单里，
// 于是「updateOne 变更能提交能执行，点回滚一定失败」（报 replaceOne 不受支持）。
// 这类错在生成侧看起来完全正常，只有把生成物再喂回解析器才暴露得出来，
// 所以这里按「提交 → 快照 → 生成回滚 → 解析回滚」整条链走一遍。
func TestMongoRollbackRoundTrip(t *testing.T) {
	origDoc := `{"_id":{"$oid":"66f0c1aa2b1e4c0012a3b4c5"},"order_no":"SO20261202001",` +
		`"status":"pending","amount":{"$numberDecimal":"99.50"},"tags":["vip","new"],` +
		`"created_at":{"$date":"2026-12-02T07:30:00Z"}}`
	snap := &MongoChangeSnapshot{
		Database:   "shop",
		Collection: "orders",
		Existed:    true,
		Docs: []MongoDocSnapshot{
			{ID: `{"$oid":"66f0c1aa2b1e4c0012a3b4c5"}`, Doc: origDoc},
		},
	}

	// 改动语句用的是 mongosh 写法和 $set；回滚是对整条文档的 replaceOne
	changes := []string{
		`db.orders.updateOne({"_id": ObjectId("66f0c1aa2b1e4c0012a3b4c5")}, {"$set": {"order_no": "SO20261202001-X", "note": "改单"}})`,
		`db.orders.replaceOne({"_id": ObjectId("66f0c1aa2b1e4c0012a3b4c5")}, {"_id": ObjectId("66f0c1aa2b1e4c0012a3b4c5"), "order_no": "X"})`,
	}
	for _, raw := range changes {
		ch, err := ParseMongoChange(raw)
		if err != nil {
			t.Fatalf("%s: parse: %v", raw, err)
		}
		cmds, warn := BuildMongoRollback(ch, snap, nil)
		if warn != "" || len(cmds) != 1 {
			t.Fatalf("%s: rollback = %v (warn %q)", raw, cmds, warn)
		}
		if _, err := ParseMongoChange(cmds[0]); err != nil {
			t.Fatalf("%s: 生成的回滚无法被解析（执行回滚一定会失败）：%v\n回滚语句：%s", raw, err, cmds[0])
		}
	}
}

// drop 的回滚清单第 1 条是 db.createCollection("集合")，它是**库级**命令
// （db 后面直接跟方法名），mongoShellRe 匹配不到。白名单里没有它时，
// 回滚在**第 1 条**就报「期望 db.<集合>.<操作>(...)」，后面 insertOne / createIndex 都不会执行。
//
// 用户报的形态：7 条回滚全部无法执行（drop 一个含 6 个文档的集合）。
// 与 replaceOne 那次是同一类错：生成侧产出什么，解析白名单就必须认什么。
func TestMongoDropRollbackRoundTrip(t *testing.T) {
	docs := []MongoDocSnapshot{
		{ID: `{"$oid":"66f0c1aa2b1e4c0012a3b4c6"}`, Doc: `{"_id":{"$oid":"66f0c1aa2b1e4c0012a3b4c6"},"order_no":"SO-1","status":"pending"}`},
		{ID: `{"$oid":"66f0c1aa2b1e4c0012a3b4c7"}`, Doc: `{"_id":{"$oid":"66f0c1aa2b1e4c0012a3b4c7"},"order_no":"SO-2","note":"111"}`},
		{ID: `9007199254740993`, Doc: `{"_id":9007199254740993,"order_no":"SO-big"}`},
		{ID: `{"tenant":1,"no":2}`, Doc: `{"_id":{"tenant":1,"no":2},"order_no":"SO-comp"}`},
		{ID: `{"$oid":"66f0c1aa2b1e4c0012a3b4c5"}`, Doc: `{"_id":{"$oid":"66f0c1aa2b1e4c0012a3b4c5"},"amount":{"$numberDecimal":"99.50"},"created_at":{"$date":"2026-12-02T07:30:00Z"}}`},
	}
	drop, err := ParseMongoChange(`db.orders.drop()`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	snap := &MongoChangeSnapshot{
		Collection: "orders",
		Existed:    true,
		Docs:       docs,
		Indexes:    []string{`{"key":{"status":1},"name":"status_1"}`},
	}
	cmds, warn := BuildMongoRollback(drop, snap, nil)
	if warn != "" {
		t.Fatalf("warn = %q", warn)
	}
	if len(cmds) != len(docs)+2 {
		t.Fatalf("回滚条数 = %d，want %d：%v", len(cmds), len(docs)+2, cmds)
	}
	// 整段脚本必须能被逐条拆开并逐条解析——执行回滚就是这个路径
	stmts := SplitMongoStatements(strings.Join(cmds, ";\n"))
	if len(stmts) != len(cmds) {
		t.Fatalf("拆分后 %d 条，want %d", len(stmts), len(cmds))
	}
	// 回滚执行走 parseMongoChange(..., true)：createCollection / createIndex 只在这条路径放行
	first, err := ParseMongoRollback(stmts[0])
	if err != nil {
		t.Fatalf("第 1 条（createCollection）无法解析：%v\n语句：%s", err, stmts[0])
	}
	if first.Op != MongoCreateColl || first.Collection != "orders" {
		t.Fatalf("第 1 条 = %s.%s，want orders.createCollection", first.Collection, first.Op)
	}
	for i := 1; i < len(stmts)-1; i++ {
		ch, err := ParseMongoRollback(stmts[i])
		if err != nil {
			t.Fatalf("第 %d 条无法解析：%v\n语句：%s", i+1, err, stmts[i])
		}
		if ch.Op != MongoInsertOne || ch.Collection != "orders" {
			t.Fatalf("第 %d 条 = %s.%s，want orders.insertOne", i+1, ch.Collection, ch.Op)
		}
	}
	// 最后一条是重建索引：createIndex 必须也在（回滚路径的）解析白名单里，
	// 否则「数据恢复了、索引丢了」且回滚整体标成失败。
	last, err := ParseMongoRollback(stmts[len(stmts)-1])
	if err != nil {
		t.Fatalf("最后一条（createIndex）无法解析：%v\n语句：%s", err, stmts[len(stmts)-1])
	}
	if last.Op != MongoCreateIndex || last.Collection != "orders" {
		t.Fatalf("最后一条 = %s.%s，want orders.createIndex", last.Collection, last.Op)
	}
	// 索引的**键**不能被选项污染（name / unique 是选项，不是被索引的字段）
	keys, opts, err := splitMongoIndexModel(last.IndexKeys)
	if err != nil {
		t.Fatalf("索引拆分失败：%v", err)
	}
	if len(keys) != 1 || keys[0].Key != "status" {
		t.Fatalf("索引键应只有 status，实际 %v", keys)
	}
	if opts == nil {
		t.Fatal("name 选项丢失：重建出来的索引名会变")
	}
}

// 集合名里带点时，drop 回滚的所有语句必须指向同一个集合（库名不能被点号拆走）。
//
// 回归点：createCollection 的参数曾被 SplitDBCollection 按点拆库，
// "sys.log" 变成 sys 库里的 log —— 集合建到了错误的库，数据写进另一个库。
func TestMongoDropRollbackDottedCollection(t *testing.T) {
	drop, err := ParseMongoChange(`db.getCollection("sys.log").drop()`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if drop.Collection != "sys.log" {
		t.Fatalf("collection = %q，want sys.log", drop.Collection)
	}
	snap := &MongoChangeSnapshot{
		Collection: "sys.log",
		Existed:    true,
		Docs:       []MongoDocSnapshot{{ID: `1`, Doc: `{"_id":1}`}},
		Indexes:    []string{`{"status":1,"name":"st"}`},
	}
	cmds, warn := BuildMongoRollback(drop, snap, nil)
	if warn != "" {
		t.Fatalf("warn = %q", warn)
	}
	for i, c := range cmds {
		ch, err := ParseMongoRollback(c)
		if err != nil {
			t.Fatalf("第 %d 条无法解析：%v\n语句：%s", i+1, err, c)
		}
		if ch.Collection != "sys.log" {
			t.Fatalf("第 %d 条指向了 %q（应为 sys.log）：%s", i+1, ch.Collection, c)
		}
		if ch.Database != "" {
			t.Fatalf("第 %d 条带上了库前缀 %q（应为空，由工单目标库决定）：%s", i+1, ch.Database, c)
		}
	}
}

// createCollection 的解析边界：只认 db.createCollection("名称")。
func TestParseCreateCollection(t *testing.T) {
	// 回滚路径（rollback=true）才允许解析它——用户不能直接提交
	ok := []struct{ in, coll string }{
		{`db.createCollection("orders")`, "orders"},
		{`db.createCollection('orders')`, "orders"},
		{`db.createCollection( "orders" )`, "orders"},
		{`db.createCollection("orders");`, "orders"},
		// 点号属于集合名本身：mongosh 建的就是名叫 "sys.log" 的集合，
		// 不是 sys 库里的 log（与 getCollection("sys.log") 同一口径）
		{`db.createCollection("sys.log")`, "sys.log"},
		{`db.createCollection("a.b.c")`, "a.b.c"},
		// db 与方法名之间有空白在 JS 里合法
		{`db . createCollection("orders")`, "orders"},
		// JS 转义要解：mongosh 实际建的是 orders
		{`db.createCollection("\u006frders")`, "orders"},
	}
	for _, c := range ok {
		ch, err := ParseMongoRollback(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if ch.Op != MongoCreateColl {
			t.Fatalf("%s: op = %s", c.in, ch.Op)
		}
		if ch.Collection != c.coll {
			t.Fatalf("%s: collection = %q，want %q", c.in, ch.Collection, c.coll)
		}
	}

	bad := []string{
		`db.createCollection("orders", {"capped": true, "size": 1024})`,
		`db.createCollection()`,
		`db.createCollection(orders)`,
		`db.createCollection("a\")`,
		`db.users.createCollection("x")`,
		`db.createCollectionX("x")`,
	}
	for _, in := range bad {
		if _, err := ParseMongoRollback(in); err == nil {
			t.Fatalf("%s 必须被拒绝", in)
		}
	}

	// 用户提交入口一律拒绝：它是平台生成的回滚语句，不是用户的变更
	if _, err := ParseMongoChange(`db.createCollection("orders")`); err == nil {
		t.Fatal(`db.createCollection("orders") 不能由用户直接提交`)
	}
	// createIndex 则允许用户提交，但必须写索引名（见 TestParseMongoChangeCreateIndex）
	if _, err := ParseMongoChange(`db.orders.createIndex({"a":1})`); err == nil ||
		!strings.Contains(err.Error(), "必须显式写索引名") {
		t.Fatalf("不写索引名的 createIndex 必须被拒，err = %v", err)
	}
}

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

// 端到端：从 ListIndexes 的原始结果一路到「回滚脚本能被解析、能被拆成 IndexModel」。
//
// 前面几轮都是只测半段（只测生成、或只测手写 spec），漏掉了两个 High：
//   - 采到了执行时重建不了的索引（collation / weights / 2dsphereIndexVersion）→ 回滚跑到那条就中止，
//     前面的文档恢复、后面的索引一个不建，整单标成回滚失败；
//   - 「只有选项没有键」的坏索引被当成合法 spec 输出，执行期才报错。
func TestMongoIndexSpecsOnlyEmitsRebuildable(t *testing.T) {
	items := []bson.D{
		{{Key: "v", Value: int32(2)}, {Key: "key", Value: bson.D{{Key: "_id", Value: int32(1)}}}, {Key: "name", Value: "_id_"}},
		{{Key: "v", Value: int32(2)}, {Key: "key", Value: bson.D{{Key: "status", Value: int32(1)}}}, {Key: "name", Value: "status_1"}},
		{{Key: "v", Value: int32(2)}, {Key: "key", Value: bson.D{{Key: "loc", Value: "2dsphere"}}}, {Key: "name", Value: "geo"}, {Key: "2dsphereIndexVersion", Value: int32(3)}},
		{{Key: "v", Value: int32(2)}, {Key: "key", Value: bson.D{{Key: "txt", Value: "text"}}}, {Key: "name", Value: "text_idx"}, {Key: "weights", Value: bson.D{{Key: "txt", Value: int32(10)}}}},
		{{Key: "v", Value: int32(2)}, {Key: "name", Value: "broken_no_key"}},
	}
	specs, skipped := mongoIndexSpecsWithSkipped(items)
	if len(specs) != 1 || !strings.Contains(specs[0], `"status"`) {
		t.Fatalf("只应输出可重建的那一条，实际 %v", specs)
	}
	if len(skipped) != 3 {
		t.Fatalf("三个重建不了的索引都要进 skipped（要告警，不能静默），实际 %v", skipped)
	}
	// 生成即能执行：每条 spec 都能拆成 IndexModel
	for _, s := range specs {
		if _, _, err := splitMongoIndexModel(s); err != nil {
			t.Fatalf("生成侧放过了执行侧重建不了的索引 %s：%v", s, err)
		}
	}
	// 有跳过的索引时，drop 回滚必须告警
	drop, _ := ParseMongoChange(`db.orders.drop()`)
	cmds, warn := BuildMongoRollback(drop, &MongoChangeSnapshot{
		Collection: "orders", Existed: true,
		Docs:           []MongoDocSnapshot{{ID: `1`, Doc: `{"_id":1}`}},
		Indexes:        specs,
		IndexesSkipped: skipped,
	}, nil)
	if !strings.Contains(warn, "手工重建") {
		t.Fatalf("少建索引必须告警，warn=%q", warn)
	}
	for _, c := range cmds {
		if _, err := ParseMongoRollback(c); err != nil {
			t.Fatalf("回滚语句无法解析：%v\n%s", err, c)
		}
	}
}

// 零命中的空操作回滚也必须用对集合写法：带点的集合名要先走 getCollection。
//
// 回归点（第二轮复核的 Critical）：mongoNoopRollback 曾自己拼 `db.<库>.<集合>`，
// 名为 "sys.log" 的集合被写成 `db.sys.log.deleteMany(...)` —— 回滚跑到 sys 库去了。
func TestMongoNoopRollbackDottedCollection(t *testing.T) {
	del, err := ParseMongoChange(`db.getCollection("sys.log").deleteMany({"status":"x"})`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cmds, warn := BuildMongoRollback(del, &MongoChangeSnapshot{Collection: "sys.log", Existed: true}, nil)
	if len(cmds) != 1 || warn == "" {
		t.Fatalf("零命中要有一条空操作回滚 + 说明：cmds=%v warn=%q", cmds, warn)
	}
	if !strings.Contains(cmds[0], `getCollection("sys.log")`) {
		t.Fatalf("带点集合名必须走 getCollection，不能拼成 db.sys.log：%s", cmds[0])
	}
	back, err := ParseMongoRollback(cmds[0])
	if err != nil {
		t.Fatalf("空操作回滚无法解析：%v", err)
	}
	if back.Collection != "sys.log" || back.Database != "" {
		t.Fatalf("解析回来指向了 %q/%q，应为 sys.log（库由工单决定）", back.Database, back.Collection)
	}
}

// 执行侧不能把集合名里的点再当成库前缀拆一次。
//
// MongoChangeTarget / mongoNamespace 的入参是 ParseMongoChange 拆好的
// (Database, Collection)，早先它们又调了一次 SplitDBCollection，
// 于是名为 "sys.log" 的集合在**执行时**变成「sys 库里的 log」：
// 变更落到错的库，而回滚语句写的是 sys.log，两边指向不同集合。
func TestMongoChangeTargetKeepsDottedCollection(t *testing.T) {
	ch, err := ParseMongoChange(`db.getCollection("sys.log").deleteOne({"_id": 1})`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ch.Collection != "sys.log" || ch.Database != "" {
		t.Fatalf("解析结果 db=%q coll=%q，want db=\"\" coll=\"sys.log\"", ch.Database, ch.Collection)
	}
	// 入参原样透传：这里断言的是「不再二次拆分」这一契约
	ad := &mongoAdapter{}
	target, err := MongoChangeTarget(ad, ch.Database, ch.Collection)
	if err == nil && target != nil {
		if target.Collection != "sys.log" || target.Database == "sys" {
			t.Fatalf("执行目标 db=%q coll=%q，集合名里的点被当成了库前缀", target.Database, target.Collection)
		}
	}
}

// drop 一个**不存在**的集合：回滚不能把集合建出来。
//
// deleteMany / insertOne 这类写操作作用在不存在的集合上会**隐式创建空集合**，
// 用它当空操作语句等于「回滚反而造出一个原本不存在的集合」。这里改用
// updateMany（upsert 默认 false），匹配 0 条且不建集合。
func TestMongoDropMissingCollectionRollbackDoesNotCreate(t *testing.T) {
	drop, err := ParseMongoChange(`db.orders.drop()`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cmds, warn := BuildMongoRollback(drop, &MongoChangeSnapshot{Collection: "orders", Existed: false}, nil)
	if len(cmds) != 1 || warn == "" {
		t.Fatalf("cmds=%v warn=%q", cmds, warn)
	}
	if strings.Contains(cmds[0], "insertOne") || strings.Contains(cmds[0], "deleteMany") ||
		strings.Contains(cmds[0], "createCollection") {
		t.Fatalf("会隐式创建集合的语句不能用作空操作回滚：%s", cmds[0])
	}
	back, err := ParseMongoRollback(cmds[0])
	if err != nil {
		t.Fatalf("空操作回滚无法解析：%v", err)
	}
	if back.Op != MongoUpdateMany {
		t.Fatalf("空操作应为 updateMany，实际 %s", back.Op)
	}
}

// 名字里的点号：集合名合法（sys.log），但「库前缀 + 带点名」有歧义，必须拒绝。
//
// 执行侧拿到 (Database="", Collection="shop.sys.log")；若任何一处再按最后一个点
// 拆库，就会变成「shop.sys 库里的 log」——与回滚语句里的同名写法解释不同。
func TestParseMongoChangeAmbiguousNamespace(t *testing.T) {
	ok := map[string]struct{ db, coll string }{
		`db.getCollection("sys.log").drop()`: {"", "sys.log"},
		`db.shop.orders.drop()`:              {"shop", "orders"},
		`db.orders.drop()`:                   {"", "orders"},
	}
	for in, want := range ok {
		ch, err := ParseMongoChange(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if ch.Database != want.db || ch.Collection != want.coll {
			t.Fatalf("%s => db=%q coll=%q，want db=%q coll=%q", in, ch.Database, ch.Collection, want.db, want.coll)
		}
	}
	bad := []string{
		`db.getCollection("shop.sys.log").drop()`, // 库前缀 + 带点名，歧义
		`db.a.b.c.drop()`,                         // 三段以上裸名
	}
	for _, in := range bad {
		if _, err := ParseMongoChange(in); err == nil {
			t.Fatalf("%s 有歧义，必须拒绝（否则前向与回滚可能落到不同库）", in)
		}
	}
}

// 用户提交的 createIndex：两种 mongosh 写法都要认，且索引名必须显式写出来。
//
// 平台回滚按索引名 dropIndex，让服务端自动命名会带上服务端自己的规则与后缀，
// 回滚时无法确定删哪个（与 SQL 侧「索引必须显式写名字」同一口径）。
func TestParseMongoChangeCreateIndex(t *testing.T) {
	ok := []struct{ in, coll, name string }{
		// 选项写在第二个参数（mongosh 最常见的写法）
		{`db.users.createIndex({"status": 1}, {"name": "idx_status", "unique": true})`, "users", "idx_status"},
		// 键与选项同层
		{`db.users.createIndex({"status": 1, "name": "idx_status"})`, "users", "idx_status"},
		// 复合索引 + 降序
		{`db.users.createIndex({"a": 1, "b": -1}, {"name": "idx_ab"})`, "users", "idx_ab"},
		{`db.users.createIndex({"a": 1, "b": -1, "name": "idx_ab"})`, "users", "idx_ab"},
		// 文本 / 哈希索引的类型取值
		{`db.users.createIndex({"msg": "text"}, {"name": "idx_text"})`, "users", "idx_text"},
		{`db.users.createIndex({"uid": "hashed"}, {"name": "idx_hash"})`, "users", "idx_hash"},
		// TTL / 部分索引：选项必须被保留（丢一个索引语义就变了）
		{`db.users.createIndex({"at": 1}, {"name": "idx_ttl", "expireAfterSeconds": 3600})`, "users", "idx_ttl"},
		// 写库前缀同样成立
		{`db.shop.users.createIndex({"a": 1}, {"name": "ia"})`, "shop.users", "ia"},
		// 嵌套路径里出现选项名不冲突：它是一整段路径，不会被切成选项
		{`db.users.createIndex({"a.name": 1}, {"name": "idx_an"})`, "users", "idx_an"},
		{`db.users.createIndex({"meta.unique": -1}, {"name": "idx_mu"})`, "users", "idx_mu"},
	}
	for _, c := range ok {
		ch, err := ParseMongoChange(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if ch.Op != MongoCreateIndex {
			t.Fatalf("%s: op = %s", c.in, ch.Op)
		}
		if ch.IndexName != c.name {
			t.Fatalf("%s: name = %q，want %q", c.in, ch.IndexName, c.name)
		}
		// IndexKeys 必须是「键 + 选项同层」的扁平文档：执行侧靠它拆 IndexModel
		keys, opts, err := splitMongoIndexModel(ch.IndexKeys)
		if err != nil {
			t.Fatalf("%s: 执行侧拆不开：%v", c.in, err)
		}
		if len(keys) == 0 {
			t.Fatalf("%s: 键定义丢了：%s", c.in, ch.IndexKeys)
		}
		for _, kv := range keys {
			if isMongoIndexOption(kv.Key) {
				t.Fatalf("%s: 选项 %s 混进了键定义（会建出错索引）：%s", c.in, kv.Key, ch.IndexKeys)
			}
		}
		if opts == nil {
			t.Fatalf("%s: name 选项丢了，重建出来的索引名会变：%s", c.in, ch.IndexKeys)
		}
	}

	bad := []struct{ in, want string }{
		// 不写名字：服务端自动命名，回滚删不准
		{`db.users.createIndex({"status": 1})`, "必须显式写索引名"},
		{`db.users.createIndex({"status": 1}, {"unique": true})`, "必须显式写索引名"},
		// 名字写空 / 类型不对：都按「没写名字」处理（空名的索引不存在）
		{`db.users.createIndex({"status": 1}, {"name": ""})`, "必须是非空字符串"},
		{`db.users.createIndex({"status": 1}, {"name": 7})`, "必须是非空字符串"},
		// 键的取值服务端不认
		{`db.users.createIndex({"status": 0}, {"name": "x"})`, "索引类型不支持"},
		{`db.users.createIndex({"status": "asc"}, {"name": "x"})`, "索引类型不支持"},
		// 两处都写同一个选项：无法判断以哪处为准
		{`db.users.createIndex({"status": 1, "unique": false}, {"name": "x", "unique": true})`, "只保留一处"},
		// 平台重建不了的选项（会改变索引语义）
		{`db.users.createIndex({"a": 1}, {"name": "x", "collation": {"locale": "zh"}})`, "暂不支持"},
		// 选项里夹操作符
		{`db.users.createIndex({"a": 1}, {"name": "x", "$comment": "y"})`, "不能有"},
		// 不认识的选项
		{`db.users.createIndex({"a": 1}, {"name": "x", "foo": 1})`, "不支持的索引选项"},
		// 键定义不是文档 / 为空
		{`db.users.createIndex([{"a": 1}], {"name": "x"})`, "索引键定义不合法"},
		{`db.users.createIndex({}, {"name": "x"})`, "没有可索引的字段"},
		// 只写了选项、没有任何键定义（不是「字段名叫 name」，文案要能区分开）
		{`db.users.createIndex({"name": "x"})`, "没有可索引的字段"},
		// 选项取值类型不对：以前要到执行时（splitMongoIndexModel）才报，提交能过
		{`db.users.createIndex({"a": 1}, {"name": "x", "unique": "false"})`, "必须是布尔值"},
		{`db.users.createIndex({"a": 1, "unique": "false", "name": "x"})`, "必须是布尔值"},
		{`db.users.createIndex({"a": 1}, {"name": "x", "sparse": 1})`, "必须是布尔值"},
		{`db.users.createIndex({"a": 1}, {"name": "x", "hidden": "yes"})`, "必须是布尔值"},
		{`db.users.createIndex({"a": 1}, {"name": "x", "expireAfterSeconds": "3600"})`, "必须是数字"},
		{`db.users.createIndex({"a": 1}, {"name": "x", "expireAfterSeconds": 1.5})`, "整数秒"},
		{`db.users.createIndex({"a": 1}, {"name": "x", "expireAfterSeconds": -1})`, "不能是负数"},
		{`db.users.createIndex({"a": 1}, {"name": "x", "partialFilterExpression": "a>1"})`, "必须是文档"},
		// 第三个参数：留着不生效（commitQuorum / 老式 callback），也容易被当成「多写一个选项」
		{`db.users.createIndex({"a": 1}, {"name": "x"}, {"unique": true})`, "只接受两个参数"},
		{`db.users.createIndex({"a": 1}, {"name": "x"}, "majority")`, "只接受两个参数"},
		{`db.users.createIndex({"a": 1}, {"name": "x"}, function(){ return 1 })`, "只接受两个参数"},
		// 键与选项同层的写法同样要校验取值类型（合并分支必须过同一套校验）
		{`db.users.createIndex({"a": 1, "expireAfterSeconds": -1, "name": "x"})`, "不能是负数"},
		{`db.users.createIndex({"a": 1, "partialFilterExpression": "a>1", "name": "x"})`, "必须是文档"},
		// 重复字段：bson.D 允许，服务端不接受；平台各处取第一个、mongosh 取最后一个
		{`db.users.createIndex({"a": 1, "a": -1}, {"name": "x"})`, "写了多次"},
		{`db.users.createIndex({"a": 1}, {"name": "x", "name": "y"})`, "写了多次"},
		{`db.users.createIndex({"a": 1}, {"name": "x", "unique": true, "unique": false})`, "写了多次"},
		// 用户提交不接受 ListIndexes 的 {"key": …} 形态（回滚路径才兼容）
		{`db.users.createIndex({"key": {"status": 1}, "name": "st"})`, "不要套一层"},
		{`db.users.createIndex({"key": {"status": 1}, "name": "st", "unique": true})`, "不要套一层"},
		// 字段名与索引选项同名：平台分不出「键」还是「选项」，明确拒绝并交出出路
		// （不能靠取值猜类型——{"name":"text"} 会被读成索引名 "text"，建出语义不同的索引）
		{`db.users.createIndex({"name": 1})`, "字段名与索引选项同名"},
		{`db.users.createIndex({"name": 1}, {"name": "idx_name"})`, "请只保留一处"},
		{`db.users.createIndex({"name": "text"}, {"name": "idx_name"})`, "请只保留一处"},
		{`db.users.createIndex({"unique": 1}, {"name": "idx_u"})`, "字段名与索引选项同名"},
		{`db.users.createIndex({"sparse": 1, "hidden": 1}, {"name": "idx_s"})`, "字段名与索引选项同名"},
		// 区分「同名歧义」与「压根没写键」：name 的取值是**字符串**说明用户写的是索引名
		// （本该放第二个参数或同层），要报「没有可索引的字段」并提示补字段，
		// 而不是报「字段名叫 name」。这两个 case 曾经互相误判，是同一处判据的两面。
		{`db.users.createIndex({"name": "idx_x"})`, "没有可索引的字段"},
		{`db.users.createIndex({}, {"name": "x"})`, "没有可索引的字段"},
		// 注意 {"name": "-1"} 不算「没写键」：indexKeyValueText 对数字 -1 返回 "-1"，
		// 所以字符串 "-1" 在平台看来是合法键值，仍按「同名歧义」处理（见上面的判据）。
	}
	for _, c := range bad {
		_, err := ParseMongoChange(c.in)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s => err = %v，want 包含 %q", c.in, err, c.want)
		}
	}

	// 键值写成 double（1.0）与 int（1）在 createIndex 里等价，平台必须同样接受：
	// BSON 解出来是 float64，走 indexKeyValueText 的 float64 分支（mongoIndexValues 只认 "1"/"-1"）。
	// 这条分支以前零覆盖，删掉它不会有任何测试变红。
	dbl, err := ParseMongoChange(`db.users.createIndex({"a": 1.0}, {"name": "idx_dbl"})`)
	if err != nil {
		t.Fatalf("1.0（double）写法必须被接受：%v", err)
	}
	if dbl.IndexName != "idx_dbl" {
		t.Fatalf("name = %q", dbl.IndexName)
	}
	if _, _, err := splitMongoIndexModel(dbl.IndexKeys); err != nil {
		t.Fatalf("1.0 的索引定义执行侧拆不开：%v", err)
	}
	if _, err := ParseMongoChange(`db.users.createIndex({"a": 1.5}, {"name": "idx_f"})`); err == nil ||
		!strings.Contains(err.Error(), "索引类型不支持") {
		t.Fatalf("1.5 不是合法索引方向，必须被拒，err = %v", err)
	}
}

// dropIndex 只能由平台在「建索引」工单的回滚里生成，用户提交必须被拒。
//
// 删索引要重建就得知道执行前的索引定义，而平台不采集它（删完就没了），
// 所以回滚无从谈起——与 SQL 侧拒绝 DROP INDEX 同一口径。
// 这条护栏以前没有任何测试：删掉 parseMongoChange 里的 `if !rollback` 测试全绿。
func TestParseMongoChangeRejectsDropIndex(t *testing.T) {
	bad := []string{
		`db.users.dropIndex("idx_status")`,
		`db.users.dropIndex({"status": 1})`, // 按键定义删同样不收
		`db.users.dropIndexes()`,
	}
	for _, in := range bad {
		if _, err := ParseMongoChange(in); err == nil {
			t.Fatalf("%s 不能由用户直接提交", in)
		}
	}

	// 回滚路径必须认它（生成侧产出的就是这个名字形态），否则建索引工单永远回滚不了
	back, err := ParseMongoRollback(`db.users.dropIndex("idx_status")`)
	if err != nil {
		t.Fatalf("回滚路径必须放行 dropIndex：%v", err)
	}
	if back.Op != MongoDropIndex || back.IndexName != "idx_status" || back.Collection != "users" {
		t.Fatalf("dropIndex 解析成 %s.%s(%s)", back.Collection, back.Op, back.IndexName)
	}
	// 按键定义删、空参数在回滚路径里也不认：生成侧只会产出「一个字符串名字」
	for _, in := range []string{`db.users.dropIndex({"status": 1})`, `db.users.dropIndex()`} {
		if _, err := ParseMongoRollback(in); err == nil || !strings.Contains(err.Error(), "索引名") {
			t.Fatalf("%s 在回滚路径也必须被拒，err = %v", in, err)
		}
	}
}

// 建索引的回滚是 dropIndex，且「生成 → 喂回解析器」必须闭合。
//
// 这是本项目反复踩过的坑：生成侧产出什么命令形态，解析白名单就必须认什么，
// 否则「工单能提交能执行、点回滚一定失败」。dropIndex 以前只在回滚清单里出现，
// 现在用户也能提交 createIndex，回滚同样走这条解析路径。
func TestMongoCreateIndexRollbackRoundTrip(t *testing.T) {
	ch, err := ParseMongoChange(`db.users.createIndex({"status": 1}, {"name": "idx_status", "unique": true})`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	// 名字没被占用：回滚删的就是这个名字
	cmds, warn := BuildMongoRollback(ch, &MongoChangeSnapshot{Collection: "users", Existed: true}, nil)
	if warn != "" {
		t.Fatalf("warn = %q", warn)
	}
	if len(cmds) != 1 || cmds[0] != `db.users.dropIndex("idx_status")` {
		t.Fatalf("建索引的回滚 = %v", cmds)
	}
	back, err := ParseMongoRollback(cmds[0])
	if err != nil {
		t.Fatalf("回滚语句无法被解析（执行回滚一定失败）：%v\n%s", err, cmds[0])
	}
	if back.Op != MongoDropIndex || back.Collection != "users" || back.IndexName != "idx_status" {
		t.Fatalf("回滚解析成 %s.%s(%s)", back.Collection, back.Op, back.IndexName)
	}

	// 撞名改名：执行侧把实际建成的名字回报进快照（IndexNameUsed），
	// 回滚必须删改名后的那个，不能误删执行前就在的同名索引。
	// 不再按「提交时快照里有没有同名索引」推断——那是本次修掉的缺陷。
	renamed := &MongoChangeSnapshot{
		Collection:    "users",
		Existed:       true,
		IndexNameUsed: "idx_status" + mongoRollbackIndexSuffix,
	}
	cmds, warn = BuildMongoRollback(ch, renamed, nil)
	if len(cmds) != 1 || cmds[0] != `db.users.dropIndex("idx_status`+mongoRollbackIndexSuffix+`")` {
		t.Fatalf("撞名时的回滚 = %v", cmds)
	}
	if !strings.Contains(warn, "改名") && !strings.Contains(warn, "本次建成的是") {
		t.Fatalf("改名必须告警（审批人要知道执行后的索引名变了），warn=%q", warn)
	}
	if _, err := ParseMongoRollback(cmds[0]); err != nil {
		t.Fatalf("撞名时的回滚无法解析：%v\n%s", err, cmds[0])
	}

	// 生成侧与执行侧必须给出同一个名字：freeIndexNameFrom 是两处唯一的拼接规则
	if got := freeIndexNameFrom(true, "idx_status"); got != "idx_status"+mongoRollbackIndexSuffix {
		t.Fatalf("freeIndexNameFrom(true) = %q", got)
	}
	if got := freeIndexNameFrom(false, "idx_status"); got != "idx_status" {
		t.Fatalf("freeIndexNameFrom(false) = %q", got)
	}

	// 带点的集合名要按 getCollection 写（否则回滚删的是另一个集合的索引）
	dotted, err := ParseMongoChange(`db.getCollection("sys.log").createIndex({"a": 1}, {"name": "ia"})`)
	if err != nil {
		t.Fatalf("parse dotted: %v", err)
	}
	cmds, _ = BuildMongoRollback(dotted, &MongoChangeSnapshot{Collection: "sys.log", Existed: true}, nil)
	if len(cmds) != 1 || !strings.Contains(cmds[0], `getCollection("sys.log")`) {
		t.Fatalf("带点集合名的回滚 = %v", cmds)
	}
	back, err = ParseMongoRollback(cmds[0])
	if err != nil || back.Collection != "sys.log" || back.Database != "" {
		t.Fatalf("带点集合名的回滚解析不回来：%v %+v", err, back)
	}
}

// dropIndex 回滚的目标「索引已经不在」时按成功处理：回滚是幂等的。
//
// 判据靠服务端错误码（27 IndexNotFound）而不是英文文案；其它错误（权限 / 网络）
// 必须照常报出来，不能被当成「已经删了」。这里直接喂构造出来的 CommandError。
func TestMongoIndexNotFoundIsOnlyIndexNotFound(t *testing.T) {
	notFound := mongo.CommandError{Code: 27, Name: "IndexNotFound", Message: "index not found with name [idx_status]"}
	if !mongoIndexNotFound(notFound) {
		t.Fatalf("错误码 27 必须被识别为 IndexNotFound")
	}
	// 驱动会把命令错误包一层（例如 %w 包装），errors.As 要能穿透
	if !mongoIndexNotFound(fmt.Errorf("mongo dropIndex: %w", notFound)) {
		t.Fatalf("包装后的 IndexNotFound 也必须被识别")
	}
	for _, other := range []mongo.CommandError{
		{Code: 13, Name: "Unauthorized"},
		{Code: 26, Name: "NamespaceNotFound"},
		{Code: 8000, Name: "AtlasError"},
	} {
		if mongoIndexNotFound(other) {
			t.Fatalf("%s（code %d）不能被当成「索引已不存在」", other.Name, other.Code)
		}
	}
	if mongoIndexNotFound(nil) || mongoIndexNotFound(fmt.Errorf("network timeout")) {
		t.Fatalf("非命令错误不能命中 IndexNotFound")
	}
}

// isMongoIndexOption 与 splitMongoIndexModel 的 switch 必须一一对应。
//
// 这条约定以前只写在 AGENTS.md 里靠人守：新增一个索引选项时若只改了白名单、
// 忘了执行侧的 switch，splitMongoIndexModel 的 default 分支会在**运行期**才报
// 「未知索引选项」——提交时一切正常，审批通过后执行必败。
// 这里对白名单里的每个选项喂一个合法值，断言执行侧都能建出 IndexModel。
func TestMongoIndexOptionsAreAllExecutable(t *testing.T) {
	// 每个选项的合法取值，键名与白名单保持同一份清单
	cases := map[string]string{
		"name":                    `"idx_x"`,
		"unique":                  `true`,
		"sparse":                  `true`,
		"hidden":                  `true`,
		"expireAfterSeconds":      `3600`,
		"partialFilterExpression": `{"status": {"$exists": true}}`,
	}
	for opt, val := range cases {
		if !isMongoIndexOption(opt) {
			t.Fatalf("用例里的 %s 已不在白名单里，请同步本测试", opt)
		}
		spec := `{"a": 1, "` + opt + `": ` + val + `}`
		keys, opts, err := splitMongoIndexModel(spec)
		if err != nil {
			t.Fatalf("白名单里的选项 %s 执行侧重建不了（提交能过、执行必败）：%v", opt, err)
		}
		if len(keys) != 1 || keys[0].Key != "a" {
			t.Fatalf("选项 %s 混进了键定义：%v", opt, keys)
		}
		if opts == nil {
			t.Fatalf("选项 %s 没被设置上去（重建出来的索引会丢这个语义）", opt)
		}
	}
	// 反向：白名单里的每个选项都必须被 validateMongoIndexOptions 覆盖到类型校验。
	// 用一个「类型错误」的值喂进去，能被拒才说明它真的在管这个选项。
	for opt := range cases {
		if err := validateMongoIndexOptions(bson.D{{Key: opt, Value: bson.A{}}}); err == nil {
			t.Fatalf("选项 %s 的类型校验缺失：数组值应当被拒", opt)
		}
	}
}

// 撞名时：键相同**不改名**（交给服务端幂等 / 报选项冲突），键不同才改名。
//
// 回归点：只看名字就改名会把用户的「确认这里有个同名索引」变成「再建一个键完全
// 相同的重复索引」——MongoDB 允许，但多占存储、多一份写放大，而用户毫不知情。
func TestMongoKeysEqual(t *testing.T) {
	cases := []struct {
		a, b bson.D
		want bool
	}{
		{bson.D{{Key: "a", Value: int32(1)}}, bson.D{{Key: "a", Value: int32(1)}}, true},
		// 服务端读回来是 int32、用户写 int64 / double：语义相同
		{bson.D{{Key: "a", Value: int32(1)}}, bson.D{{Key: "a", Value: int64(1)}}, true},
		{bson.D{{Key: "a", Value: int32(1)}}, bson.D{{Key: "a", Value: float64(1)}}, true},
		// 方向不同
		{bson.D{{Key: "a", Value: int32(1)}}, bson.D{{Key: "a", Value: int32(-1)}}, false},
		// 字段不同
		{bson.D{{Key: "a", Value: int32(1)}}, bson.D{{Key: "b", Value: int32(1)}}, false},
		// 复合索引字段顺序不同（MongoDB 视为不同索引）
		{bson.D{{Key: "a", Value: int32(1)}, {Key: "b", Value: int32(1)}},
			bson.D{{Key: "b", Value: int32(1)}, {Key: "a", Value: int32(1)}}, false},
		// 长度不同
		{bson.D{{Key: "a", Value: int32(1)}}, bson.D{{Key: "a", Value: int32(1)}, {Key: "b", Value: int32(1)}}, false},
	}
	for _, c := range cases {
		if got := mongoKeysEqual(c.a, c.b); got != c.want {
			t.Fatalf("%v vs %v => %v，want %v", c.a, c.b, got, c.want)
		}
	}
}
