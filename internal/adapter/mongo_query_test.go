package adapter

import (
	"errors"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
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
		`({}).skip(-1)`,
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

// distinct 的参数解析：字段名 + 可选过滤文档 + 链式（sort/limit/skip 各归各的字段）。
//
// 链式 sort / limit / skip 在 mongosh 里对 distinct 是合法写法，平台接受并
// 由 QueryMongo 的 distinct 分支按解析结果生效，不再一律拒绝。
func TestParseMongoDistinctArgs(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		field     string
		hasFilter bool
		wantErr   string
	}{
		{name: "普通 distinct", in: `("city")`, field: "city"},
		{name: "带过滤文档", in: `("city", {"status":"active"})`, field: "city", hasFilter: true},
		{name: "带空格与过滤文档", in: `("city" , {"a":1})`, field: "city", hasFilter: true},
		{name: "空参数", in: ``, wantErr: "distinct 需要指定字段名"},
		{name: "缺字段名", in: `()`, wantErr: "distinct 需要指定字段名"},
		{name: "括号不配对", in: `("city"`, wantErr: "括号不配对"},
		{name: "过滤条件非法", in: `("city", not-json)`, wantErr: "过滤条件不是合法的 JSON"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			field, filter, _, err := parseMongoDistinctArgs(c.in, "distinct")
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

// 回归测试：mongosh 粘贴的真实命令里 .pretty() 几乎总在末尾。
// 以前它被当成「不支持的链式方法」直接拒绝（用户反馈 db.xxx.find(...).sort(...).pretty()
// 报错），现在壳式辅助方法被剥离记录，不再拦截。
//
// 变异哨兵：删掉 stripAuxChainCalls 的调用或让壳式方法不再被剥离，本用例会红。
func TestParseMongo_RealUserCommandWithPretty(t *testing.T) {
	q, err := ParseMongoQuery(`db.dynamicPreciseGovernance.find({taskId: NumberLong("2132719110602231808")},{taskId: 1, createTime: 1, updateTime: 1, status: 1, jsFlowStatus: 1, corpName: 1, projectId: 1}).sort({createTime: 1}).pretty()`)
	if err != nil {
		t.Fatalf("ParseMongoQuery: %v", err)
	}
	if q.Collection != "dynamicPreciseGovernance" || q.Op != "find" {
		t.Fatalf("collection=%q op=%q", q.Collection, q.Op)
	}
	parsed, err := parseMongoCallArgs(q.Args, q.Op)
	if err != nil {
		t.Fatalf("parseMongoCallArgs: %v", err)
	}
	if len(parsed.Sort) != 1 || parsed.Sort[0].Key != "createTime" {
		t.Fatalf("sort = %v, want createTime", parsed.Sort)
	}
	if len(parsed.Filter) != 1 || parsed.Filter[0].Key != "taskId" {
		t.Fatalf("filter = %v, want taskId", parsed.Filter)
	}
	if len(parsed.Projection) != 7 {
		t.Fatalf("projection 字段数 = %d, want 7", len(parsed.Projection))
	}
	if len(parsed.AuxMethods) != 1 || parsed.AuxMethods[0] != "pretty" {
		t.Fatalf("aux = %v, want [pretty]", parsed.AuxMethods)
	}
}

// 链式方法集：sort / limit / skip / batchSize / comment / hint / allowDiskUse 解析到对应字段；
// 未知方法仍报「不支持的链式方法」（不静默忽略）；壳式辅助方法在链式中间也能被剥离。
func TestParseMongoCallArgs_MoreChainMethods(t *testing.T) {
	parsed, err := parseMongoCallArgsCtx(`({"a":1}).sort({"a":-1}).skip(5).limit(10).batchSize(200).comment("slow-query").hint({"a":1}).allowDiskUse(true)`, "find")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if parsed.Skip != 5 || parsed.Limit != 10 || parsed.BatchSize != 200 {
		t.Fatalf("skip=%d limit=%d batchSize=%d, want 5/10/200", parsed.Skip, parsed.Limit, parsed.BatchSize)
	}
	if parsed.Comment != "slow-query" {
		t.Fatalf("comment = %q, want slow-query", parsed.Comment)
	}
	if hintValue(parsed.Hint) == nil {
		t.Fatal("hint({a:1}) 应解析出非空提示")
	}
	if !parsed.AllowDiskUse {
		t.Fatal("allowDiskUse(true) 应解析为 true")
	}
	// 索引名字符串形式
	parsed2, err := parseMongoCallArgsCtx(`({}).hint("a_1").comment("x")`, "find")
	if err != nil {
		t.Fatalf("parse hint name: %v", err)
	}
	if name, ok := hintValue(parsed2.Hint).(string); !ok || name != "a_1" {
		t.Fatalf("hintValue = %v (%T), want string a_1", hintValue(parsed2.Hint), hintValue(parsed2.Hint))
	}
	// 链式中间出现壳式辅助方法：剥离后顺序仍保留
	parsed3, err := parseMongoCallArgsCtx(`({"a":1}).sort({"a":-1}).pretty().limit(3)`, "find")
	if err != nil {
		t.Fatalf("parse with mid pretty: %v", err)
	}
	if parsed3.Limit != 3 || len(parsed3.Sort) != 1 {
		t.Fatalf("limit=%d sort=%v, want 3 / a", parsed3.Limit, parsed3.Sort)
	}
	if len(parsed3.AuxMethods) != 1 || parsed3.AuxMethods[0] != "pretty" {
		t.Fatalf("aux = %v, want [pretty]", parsed3.AuxMethods)
	}
	// 未知方法与语义类方法（explain/collation/maxTimeMS）一律拒绝，且文案要指明方法名
	for _, in := range []struct{ src, name string }{
		{`({}).nosuchmethod(1)`, "nosuchmethod"},
		{`({}).explain()`, "explain"},
		{`({}).collation({"locale":"zh"})`, "collation"},
		{`({}).maxTimeMS(1000)`, "maxTimeMS"},
	} {
		_, err := parseMongoCallArgsCtx(in.src, "find")
		if err == nil {
			t.Errorf("%s 应当报错，不能静默忽略", in.src)
			continue
		}
		if !strings.Contains(err.Error(), in.name) {
			t.Errorf("%s 报错文案 = %q，未指明方法名 %q", in.src, err.Error(), in.name)
		}
	}
	// 非法参数值
	for _, in := range []string{`({}).batchSize(0)`, `({}).batchSize("x")`, `({}).allowDiskUse("maybe")`, `({}).comment(123)`, `({}).hint(123)`} {
		if _, err := parseMongoCallArgsCtx(in, "find"); err == nil {
			t.Errorf("%s 应当报错", in)
		}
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
		{name: "链式 sort 拒绝", in: `({}).sort({"_id":-1})`, wantErr: "不支持链式 sort / limit / skip"},
		{name: "链式 limit 拒绝", in: `({}).limit(10)`, wantErr: "不支持链式 sort / limit / skip"},
		{name: "链式 skip 拒绝", in: `({}).skip(5)`, wantErr: "不支持链式 sort / limit / skip"},
		{name: "投影拒绝", in: `({}, {"a":1})`, wantErr: "不接受投影参数"},
		{name: "未知链式方法", in: `({}).nosuchmethod(5)`, wantErr: "不支持的链式方法"},
		{name: "壳式辅助方法不报错", in: `({"a":1}).pretty()`, wantErr: ""},
		{name: "语义类方法拒绝", in: `({}).explain()`, wantErr: "不支持链式方法"},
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

// aggregate 管道 + 链式：mongosh 里 db.coll.aggregate([...]).sort(...).skip(...).limit(n)
// 必须被解析（以前 aggregate 分支根本不走链式解析，管道后跟链式会因残留文本被当管道解析失败）。
//
// 变异哨兵：去掉 aggregate 分支的 splitChainText 调用 → sort/limit/skip 都为空，本用例红。
func TestParseMongoCallArgs_AggregateChain(t *testing.T) {
	args := `([{"$match":{"a":1}}]).sort({"b":-1}).skip(2).limit(5)`
	parsed, err := parseMongoCallArgsCtx(args, "aggregate")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(parsed.Sort) != 1 || parsed.Sort[0].Key != "b" {
		t.Fatalf("sort = %v, want b", parsed.Sort)
	}
	if parsed.Skip != 2 {
		t.Fatalf("skip = %d, want 2", parsed.Skip)
	}
	if parsed.Limit != 5 {
		t.Fatalf("limit = %d, want 5", parsed.Limit)
	}
	if !strings.HasPrefix(parsed.Pipeline, "[") {
		t.Fatalf("pipeline = %q, want [...] 原文", parsed.Pipeline)
	}
	// 直接 [...] 形态（不经 ParseMongoQuery 的 "(...)" 外壳）同样支持
	parsed2, err := parseMongoCallArgsCtx(`[{"$match":{"a":1}}].sort({"b":1}).limit(3)`, "aggregate")
	if err != nil {
		t.Fatalf("parse direct [...]: %v", err)
	}
	if parsed2.Limit != 3 || len(parsed2.Sort) != 1 {
		t.Fatalf("direct [...] parse: limit=%d sort=%v", parsed2.Limit, parsed2.Sort)
	}
}

// aggregate 非数组管道给明确报错（不是通用「应以 ( 开头」；
// 对象形态 `{"pipeline":[...]}` 也不能被 Index 穿透成「静默截取管道」）。
//
// 断言文案本身：防止哪天又改回「参数格式错误：应以 ( 开头」这类误导性提示。
func TestParseMongoCallArgs_AggregateRequiresArray(t *testing.T) {
	for _, in := range []string{`({})`, `({"pipeline":[{"$match":{}}]})`} {
		_, err := parseMongoCallArgsCtx(in, "aggregate")
		if err == nil {
			t.Errorf("aggregate 管道不是数组应当报错: %q", in)
			continue
		}
		if !strings.Contains(err.Error(), "聚合管道必须是数组") {
			t.Errorf("aggregate 非数组报错文案 = %q, want 含「聚合管道必须是数组」", err.Error())
		}
	}
}

// buildAggregatePipeline 把链式 sort/skip/limit 追加为管道末尾的 $sort/$skip/$limit，
// 顺序固定（$sort → $skip → $limit）。
//
// 变异哨兵：删掉 buildAggregatePipeline 里任一 append → 对应阶段缺失，本用例红。
func TestBuildAggregatePipeline_AppendsChainStages(t *testing.T) {
	parsed := mongoCallArgs{
		Sort:  bson.D{{Key: "b", Value: int32(-1)}},
		Skip:  2,
		Limit: 5,
	}
	p, err := buildAggregatePipeline(`[{"$match":{"a":1}}]`, parsed)
	if err != nil {
		t.Fatalf("buildAggregatePipeline: %v", err)
	}
	if len(p) != 4 {
		t.Fatalf("pipeline 阶段数 = %d, want 4（$match + $sort + $skip + $limit）", len(p))
	}
	for i, want := range []string{"$match", "$sort", "$skip", "$limit"} {
		if len(p[i]) != 1 || p[i][0].Key != want {
			t.Fatalf("第 %d 阶段 = %v, want %s", i, p[i], want)
		}
	}
	// 无链式时不追加任何阶段
	p2, err := buildAggregatePipeline(`[{"$match":{"a":1}}]`, mongoCallArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p2) != 1 {
		t.Fatalf("无链式时阶段数 = %d, want 1", len(p2))
	}
}

// distinct 链式 sort / limit / skip 在 applyDistinctChain 上生效：
// 裸值（字符串/数字）排序、偏移、截断；文档型值按字段排序。
func TestApplyDistinctChain(t *testing.T) {
	// 裸值：按本身排序
	out := applyDistinctChain([]interface{}{3, 1, 2}, mongoCallArgs{
		Sort: bson.D{{Key: "_id", Value: int32(1)}},
	})
	if len(out) != 3 || out[0] != 1 || out[1] != 2 || out[2] != 3 {
		t.Fatalf("裸值排序 = %v, want [1 2 3]", out)
	}
	// limit / skip
	out = applyDistinctChain([]interface{}{"a", "b", "c", "d"}, mongoCallArgs{Skip: 1, Limit: 2})
	if len(out) != 2 || out[0] != "b" || out[1] != "c" {
		t.Fatalf("skip+limit = %v, want [b c]", out)
	}
	// 文档型值按字段排序（文档里的 age 字段）
	docs := []interface{}{
		map[string]interface{}{"name": "c", "age": 30},
		map[string]interface{}{"name": "a", "age": 10},
		map[string]interface{}{"name": "b", "age": 20},
	}
	out = applyDistinctChain(docs, mongoCallArgs{Sort: bson.D{{Key: "age", Value: int32(1)}}})
	if got := out[0].(map[string]interface{})["name"]; got != "a" {
		t.Fatalf("字段排序首位 = %v, want a", got)
	}
	// 负序
	out = applyDistinctChain(docs, mongoCallArgs{Sort: bson.D{{Key: "age", Value: int32(-1)}}})
	if got := out[0].(map[string]interface{})["name"]; got != "c" {
		t.Fatalf("负序首位 = %v, want c", got)
	}
	// 多字段排序：主键升序、次键降序
	multi := []interface{}{
		map[string]interface{}{"k": 2, "v": "a"},
		map[string]interface{}{"k": 1, "v": "x"},
		map[string]interface{}{"k": 1, "v": "y"},
	}
	out = applyDistinctChain(multi, mongoCallArgs{
		Sort: bson.D{{Key: "k", Value: int32(1)}, {Key: "v", Value: int32(-1)}},
	})
	if out[0].(map[string]interface{})["v"] != "y" || out[2].(map[string]interface{})["v"] != "a" {
		t.Fatalf("多字段排序 = %v, want [y x a]", out)
	}
	// 文档型值 + skip + limit
	out = applyDistinctChain(docs, mongoCallArgs{
		Sort:  bson.D{{Key: "age", Value: int32(1)}},
		Skip:  1,
		Limit: 1,
	})
	if len(out) != 1 || out[0].(map[string]interface{})["name"] != "b" {
		t.Fatalf("文档型 skip+limit = %v, want [b]", out)
	}
	// Skip >= len 返回空
	out = applyDistinctChain([]interface{}{"a", "b"}, mongoCallArgs{Skip: 5})
	if len(out) != 0 {
		t.Fatalf("Skip >= len 应返回空, got %v", out)
	}
	// 数组型值（bson.A）按元素逐位比较：不是按 fmt.Sprint 的文本序。
	// 注：Go 类型不同（int32/int64）的 fmt.Sprint 输出不同，刚好凑出期望顺序，
	// 所以这里用同类型 + 前后矛盾的两组数据来钉住比较逻辑。
	out = applyDistinctChain([]interface{}{bson.A{int32(10)}, bson.A{int32(2)}}, mongoCallArgs{
		Sort: bson.D{{Key: "_id", Value: int32(1)}},
	})
	if a, ok := out[0].(bson.A); !ok || len(a) != 1 || a[0].(int32) != 2 {
		t.Fatalf("bson.A 数值比较首位 = %v, want [2]（数值序 2 < 10，而非文本序）", out[0])
	}
	// 数组元素逐位 + 长度次序：{1,2} < {1,3}；{1} < {1,2}
	out = applyDistinctChain([]interface{}{bson.A{int32(1), int32(3)}, bson.A{int32(1), int32(2)}, bson.A{int32(1)}}, mongoCallArgs{
		Sort: bson.D{{Key: "_id", Value: int32(1)}},
	})
	if len(out) != 3 {
		t.Fatalf("bson.A 排序长度 = %d", len(out))
	}
	w0, _ := out[0].(bson.A)
	w1, _ := out[1].(bson.A)
	w2, _ := out[2].(bson.A)
	if len(w0) != 1 || w0[0].(int32) != 1 || len(w1) != 2 || w1[1].(int32) != 2 || len(w2) != 2 || w2[1].(int32) != 3 {
		t.Fatalf("bson.A 排序 = %v，want [{1} {1,2} {1,3}]", out)
	}
}
