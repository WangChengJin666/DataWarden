package adapter

import (
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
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
	for _, in := range []string{`db.createCollection("orders")`, `db.orders.createIndex({"a":1})`} {
		if _, err := ParseMongoChange(in); err == nil {
			t.Fatalf("%s 不能由用户直接提交", in)
		}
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
