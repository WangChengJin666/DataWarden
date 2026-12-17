package adapter

import (
	"strings"
	"testing"
)

func TestParseMongoQuery_ShellForm(t *testing.T) {
	cases := []struct {
		in       string
		op       string
		coll     string
		wantErr  bool
		filterJS string
	}{
		{in: `db.users.find({"status":"active"})`, op: "find", coll: "users", filterJS: `{"status":"active"}`},
		{in: `db.users.findOne({ _id: 1 })`, op: "findOne", coll: "users"},
		{in: `db.users.find()`, op: "find", coll: "users"},
		{in: `db.users.countDocuments({"age":{"$gt":18}})`, op: "countDocuments", coll: "users"},
		{in: `db.users.distinct("city")`, op: "distinct", coll: "users"},
		{in: `db.users.aggregate([{"$match":{"a":1}}])`, op: "aggregate", coll: "users"},
		// 允许 db.getCollection("带点名字").find()
		{in: `db.getCollection("sys.log").find({})`, op: "find", coll: "sys.log"},
		// 分号结尾
		{in: `db.users.find({}).limit(10);`, op: "find", coll: "users"},
		// 带 db 前缀的完整写法
		{in: `db.shop.users.find({})`, op: "find", coll: "shop.users"},
	}

	for _, c := range cases {
		q, err := ParseMongoQuery(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("input %q should be rejected", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("input %q should parse, got %v", c.in, err)
			continue
		}
		if q.Op != c.op {
			t.Errorf("input %q op = %q, want %q", c.in, q.Op, c.op)
		}
		if q.Collection != c.coll {
			t.Errorf("input %q collection = %q, want %q", c.in, q.Collection, c.coll)
		}
	}
}

func TestParseMongoQuery_RejectsWrites(t *testing.T) {
	bad := []string{
		`db.users.insertOne({a:1})`,
		`db.users.insertMany([{a:1}])`,
		`db.users.updateOne({a:1},{$set:{b:2}})`,
		`db.users.updateMany({},{$set:{b:2}})`,
		`db.users.replaceOne({a:1},{b:2})`,
		`db.users.deleteOne({a:1})`,
		`db.users.deleteMany({})`,
		`db.users.remove({})`,
		`db.users.drop()`,
		`db.dropDatabase()`,
		`db.users.createIndex({a:1})`,
		`db.users.dropIndex("a_1")`,
		`db.users.renameCollection("x")`,
		`db.createCollection("x")`,
		// $out / $merge 会写库
		`db.users.aggregate([{"$match":{}},{"$out":"copy"}])`,
		`db.users.aggregate([{"$merge":{"into":"copy"}}])`,
		// 非 db. 开头
		`show collections`,
		`users.find({})`,
		``,
	}

	for _, in := range bad {
		if q, err := ParseMongoQuery(in); err == nil {
			t.Errorf("input %q must be rejected, but parsed as op=%s coll=%s", in, q.Op, q.Collection)
		}
	}
}

// 写关键字藏在字符串常量里时不应误判，但藏在 JSON 里的 $out 必须拦住。
func TestParseMongoQuery_OutInsideString(t *testing.T) {
	// 查询内容里出现 "delete" 字样不应被当成写操作
	in := `db.logs.find({"msg":"delete failed"})`
	if _, err := ParseMongoQuery(in); err != nil {
		t.Fatalf("string literal containing 'delete' must not be rejected: %v", err)
	}
}

func TestParseMongoQuery_Signature(t *testing.T) {
	q, err := ParseMongoQuery(`db.users.find({"a":1})`)
	if err != nil {
		t.Fatal(err)
	}
	// 签名应包含集合与操作，用于审计
	if !strings.Contains(q.Signature(), "users.find") {
		t.Errorf("signature = %q, should contain users.find", q.Signature())
	}
}

// 回归测试：Args 必须从「操作名后面的括号」开始，而不是整串里的第一个括号。
//
// 曾经用 strings.Index(input, "(") 截取，遇到 db.getCollection("x").find(...)
// 时把 getCollection 的括号当成了起点，Args 变成 ("x").find(...)，
// 下游把 "x" 当过滤条件解析并报「不是合法的 JSON」。
func TestParseMongoQuery_ArgsStartAtOpParen(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`db.users.find({"a":1})`, `({"a":1})`},
		{`db.getCollection("users").find({"a":1})`, `({"a":1})`},
		{`db.getCollection("sys.log").find({})`, `({})`},
		{`db.getCollection("sys.log").find({}).limit(5)`, `({}).limit(5)`},
		{`db.shop.users.find({"a":1})`, `({"a":1})`},
	}
	for _, c := range cases {
		q, err := ParseMongoQuery(c.in)
		if err != nil {
			t.Errorf("%s: unexpected error %v", c.in, err)
			continue
		}
		if q.Args != c.want {
			t.Errorf("%s: args = %q, want %q", c.in, q.Args, c.want)
		}
	}
}

// getCollection 形式的过滤条件必须能被真正解析成 bson，而不是止步于正则。
func TestParseMongoQuery_GetCollectionFilterParses(t *testing.T) {
	q, err := ParseMongoQuery(`db.getCollection("users").find({"status":"active"})`)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseMongoCallArgs(q.Args, q.Op)
	if err != nil {
		t.Fatalf("filter should parse: %v", err)
	}
	if len(parsed.Filter) != 1 || parsed.Filter[0].Key != "status" {
		t.Fatalf("filter = %v, want status key", parsed.Filter)
	}
}

// 回归测试：find 的链式 .sort({...}) / .limit(n) 必须被解析并保留。
//
// 曾经 parseMongoCallArgs 直接截掉链式调用（注释写着「去掉末尾的 ) 与链式调用」），
// .sort({_id:-1}) 被静默丢弃——查询仍返回数据，但顺序完全不对，且不报错。
func TestParseMongoCallArgs_ChainSortLimit(t *testing.T) {
	parsed, err := parseMongoCallArgs(`({"status":"active"}).sort({"_id":-1}).limit(10)`, "find")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(parsed.Sort) != 1 || parsed.Sort[0].Key != "_id" {
		t.Fatalf("sort = %v, want _id", parsed.Sort)
	}
	if v, ok := parsed.Sort[0].Value.(int32); !ok || v != -1 {
		t.Fatalf("sort _id direction = %v (%T), want int32 -1", parsed.Sort[0].Value, parsed.Sort[0].Value)
	}
	if parsed.Limit != 10 {
		t.Fatalf("limit = %d, want 10", parsed.Limit)
	}
}

// 多字段排序与投影同时出现。
func TestParseMongoCallArgs_ChainSortMultiField(t *testing.T) {
	parsed, err := parseMongoCallArgs(`({"a":1},{"b":0}).sort({"a":1,"b":-1}).limit(5)`, "find")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(parsed.Projection) != 1 || parsed.Projection[0].Key != "b" {
		t.Fatalf("projection = %v, want b", parsed.Projection)
	}
	if len(parsed.Sort) != 2 || parsed.Sort[0].Key != "a" || parsed.Sort[1].Key != "b" {
		t.Fatalf("sort = %v, want a then b", parsed.Sort)
	}
	if parsed.Limit != 5 {
		t.Fatalf("limit = %d, want 5", parsed.Limit)
	}
}

// 不合法的链式调用要报错，不能静默忽略。
func TestParseMongoCallArgs_ChainErrors(t *testing.T) {
	cases := []string{
		`({}).sort()`,
		`({}).sort({})`,
		`({}).sort({"a": 2})`,
		`({}).sort("x")`,
		`({}).limit(0)`,
		`({}).limit("10")`,
		`({}).skip(5)`,
	}
	for _, in := range cases {
		if _, err := parseMongoCallArgs(in, "find"); err == nil {
			t.Errorf("parseMongoCallArgs(%q) should fail", in)
		}
	}
}

// 命令里的链式调用经过 ParseMongoQuery → parseMongoCallArgs 全链路仍能解析。
func TestMongoChain_EndToEnd(t *testing.T) {
	q, err := ParseMongoQuery(`db.users.find({"a":1}).sort({"_id":-1}).limit(10)`)
	if err != nil {
		t.Fatalf("ParseMongoQuery: %v", err)
	}
	parsed, err := parseMongoCallArgs(q.Args, q.Op)
	if err != nil {
		t.Fatalf("parseMongoCallArgs: %v", err)
	}
	if len(parsed.Sort) != 1 || parsed.Sort[0].Key != "_id" {
		t.Fatalf("sort = %v", parsed.Sort)
	}
	if parsed.Limit != 10 {
		t.Fatalf("limit = %d", parsed.Limit)
	}
}
