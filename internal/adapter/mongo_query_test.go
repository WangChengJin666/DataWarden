package adapter

import (
	"errors"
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
	// 错误必须可被上层识别为「用户能改」：httpapi 会 errors.As 到 UserInputError
	// 后原样回给模型；不包的话会落进脱敏截断的通用分支，模型无从下手。
	for _, in := range cases {
		_, err := parseMongoCallArgs(in, "find")
		var uie *UserInputError
		if !errors.As(err, &uie) {
			t.Errorf("parseMongoCallArgs(%q) error = %T, want wrapped *UserInputError", in, err)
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

// 回归测试：distinct 分支必须拒绝链式调用、正确取字段名/过滤文档。
//
// 变异哨兵：把 parseMongoDistinctArgs 里的 splitMongoChain 拒绝分支删掉，
// 这条会红（.sort(...) 不再被拒，被当字段名扔给 mongod）。
func TestParseMongoDistinctArgs(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		field   string
		hasFilter bool
		wantErr string
	}{
		{name: "普通 distinct", in: `("city")`, field: "city"},
		{name: "带过滤文档", in: `("city", {"status":"active"})`, field: "city", hasFilter: true},
		{name: "带空格与过滤文档", in: `("city" , {"a":1})`, field: "city", hasFilter: true},
		{name: "空参数", in: ``, wantErr: "distinct 需要指定字段名"},
		{name: "链式 sort 拒绝", in: `("city").sort({"_id":-1})`, wantErr: "不支持链式调用"},
		{name: "链式 limit 拒绝", in: `("city").limit(10)`, wantErr: "不支持链式调用"},
		{name: "缺字段名", in: `()`, wantErr: "distinct 需要指定字段名"},
		{name: "括号不配对", in: `("city"`, wantErr: "括号不配对"},
		{name: "过滤条件非法", in: `("city", not-json)`, wantErr: "过滤条件不是合法的 JSON"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			field, filter, err := parseMongoDistinctArgs(c.in, "distinct")
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("parseMongoDistinctArgs(%q) err = %v, want 含 %q", c.in, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseMongoDistinctArgs(%q): %v", c.in, err)
			}
			if field != c.field {
				t.Errorf("field = %q, want %q", field, c.field)
			}
			if (len(filter) > 0) != c.hasFilter {
				t.Errorf("filter len = %d, want hasFilter=%v", len(filter), c.hasFilter)
			}
		})
	}
}

// 回归测试：count 系列拒绝链式 sort/limit 与投影（拒绝文案不误导）。
//
// 变异哨兵：删掉 parseMongoCountArgs 里任一拒绝分支，对应子用例会红。
func TestParseMongoCountArgs(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantErr string
	}{
		{name: "普通 count", in: `({"a":1})`},
		{name: "空参数", in: ``},
		{name: "链式 sort 拒绝", in: `({}).sort({"_id":-1})`, wantErr: "不支持链式 sort / limit"},
		{name: "链式 limit 拒绝", in: `({}).limit(10)`, wantErr: "不支持链式 sort / limit"},
		{name: "投影拒绝", in: `({}, {"a":1})`, wantErr: "不接受投影参数"},
		{name: "未知链式方法", in: `({}).skip(5)`, wantErr: "不支持的链式方法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseMongoCountArgs(c.in, "countDocuments")
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("parseMongoCountArgs(%q): %v", c.in, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("parseMongoCountArgs(%q) err = %v, want 含 %q", c.in, err, c.wantErr)
			}
		})
	}
}
