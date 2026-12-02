package adapter

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// ExecMongoScriptError 返回脚本执行失败时的错误文本（测试辅助；空串表示没报错）。
func ExecMongoScriptError(script string) string {
	_, err := ExecMongoScript(context.Background(), &recordingAdapter{}, "", script)
	if err == nil {
		return ""
	}
	return err.Error()
}

// recordingAdapter 是一个只用于「不会真的连库」的 Adapter 替身。
//
// 它不实现 *mongoAdapter，所以 ExecMongoChange 在取客户端那一步就会失败——
// 用来验证前面对条数的判断（报错里「第 N/M 条」的那一段）而不是真连库。
type recordingAdapter struct{}

func (a *recordingAdapter) Ping(context.Context) error                      { return nil }
func (a *recordingAdapter) ListDatabases(context.Context) ([]string, error) { return nil, nil }
func (a *recordingAdapter) ListTables(context.Context, string) ([]string, error) {
	return nil, nil
}
func (a *recordingAdapter) Query(context.Context, string, int) (*QueryResult, error) {
	return nil, nil
}
func (a *recordingAdapter) QueryWithArgs(context.Context, string, []any, int) (*QueryResult, error) {
	return nil, nil
}
func (a *recordingAdapter) Close() error { return nil }

// insertMany 的回滚清单必须每个 _id 一条，且整段能被逐条拆回来。
//
// 这是「插了 2 条、回滚只删 1 条」那个缺陷的上半段：回滚脚本生成是对的
// （两条 deleteOne），坏在执行侧只解析了第一条。
func TestMongoInsertManyRollbackIsMultiStatement(t *testing.T) {
	raw := `db.orders.insertMany([{"_id": ObjectId("66f0c1aa2b1e4c0012a3b4c6"), "order_no": "SO-1", "status": "pending"}, ` +
		`{"_id": ObjectId("66f0c1aa2b1e4c0012a3b4c7"), "order_no": "SO-2", "status": "pending"}])`
	ch, err := ParseMongoChange(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ids := InsertedIDs(ch)
	if len(ids) != 2 {
		t.Fatalf("ids = %v, want 2", ids)
	}
	cmds, warn := BuildMongoRollback(ch, &MongoChangeSnapshot{}, ids)
	if warn != "" {
		t.Fatalf("warning = %q", warn)
	}
	if len(cmds) != 2 {
		t.Fatalf("rollback cmds = %v, want 2", cmds)
	}
	joined := strings.Join(cmds, ";\n")

	stmts := SplitMongoStatements(joined)
	if len(stmts) != 2 {
		t.Fatalf("split = %d 条，want 2：%v", len(stmts), stmts)
	}
	for i, s := range stmts {
		got, err := ParseMongoChange(s)
		if err != nil {
			t.Fatalf("stmt %d parse: %v", i, err)
		}
		if got.Op != MongoDeleteOne || got.Collection != "orders" {
			t.Fatalf("stmt %d = %s.%s", i, got.Collection, got.Op)
		}
		if id := extractDocID(got.Filter); id != ids[i] {
			t.Fatalf("stmt %d filter _id = %q, want %q", i, id, ids[i])
		}
	}
}

// 用户报的形态：两行 insertOne，其中一行的 _id 是 NumberLong、一行是复合文档。
// 拆成两条后各自能解析、各自生成一条 deleteOne 回滚——「只回滚一条」的回归点。
func TestSplitChangeCommandsTwoInsertOne(t *testing.T) {
	script := `db.orders.insertOne({"_id": NumberLong("9007199254740993"), "order_no": "SO-big"})
db.orders.insertOne({"_id": {"tenant": 1, "no": 2}, "order_no": "SO-comp"})`

	stmts := SplitChangeCommands(script)
	if len(stmts) != 2 {
		t.Fatalf("拆出 %d 条，want 2：%q", len(stmts), stmts)
	}
	for i, s := range stmts {
		ch, err := ParseMongoChange(s)
		if err != nil {
			t.Fatalf("第 %d 条解析失败：%v", i+1, err)
		}
		if ch.Op != MongoInsertOne || ch.Collection != "orders" {
			t.Fatalf("第 %d 条 = %s.%s", i+1, ch.Collection, ch.Op)
		}
		ids := InsertedIDs(ch)
		if len(ids) != 1 {
			t.Fatalf("第 %d 条 _id 应为 1 个，实际 %v", i+1, ids)
		}
		cmds, warn := BuildMongoRollback(ch, &MongoChangeSnapshot{}, ids)
		if warn != "" || len(cmds) != 1 {
			t.Fatalf("第 %d 条回滚 = %v (warn=%q)", i+1, cmds, warn)
		}
	}
}

// 把多条命令塞进一条语句必须被拒：ParseMongoChange 只认第一个命令，
// 放过去就会出现「执行了一条、回滚也只回滚一条」，而用户以为两条都改了。
func TestParseMongoChangeRejectsMultipleCommands(t *testing.T) {
	script := `db.orders.insertOne({"_id": 1, "a": "x"})
db.orders.insertOne({"_id": 2, "a": "y"})`
	_, err := ParseMongoChange(script)
	if err == nil {
		t.Fatal("多条命令必须被拒绝，不能被静默截断成第一条")
	}
	if !strings.Contains(err.Error(), "一次只能写一条命令") {
		t.Fatalf("err = %v，应说明只允许一条命令", err)
	}

	// 单条 + 末尾分号仍是单条（不能因为多一个分号就报「2 条」）
	if _, err := ParseMongoChange(`db.a.deleteOne({"_id": 1});`); err != nil {
		t.Fatalf("单条命令带末尾分号应当被接受：%v", err)
	}
}

// 拆脚本：分号与换行都在括号外才算分隔符，字符串里的分号不拆。
func TestSplitMongoStatements(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"单条", `db.a.deleteOne({"_id": 1})`, []string{`db.a.deleteOne({"_id": 1})`}},
		{"分号", "db.a.deleteOne({\"_id\": 1});db.a.deleteOne({\"_id\": 2})", []string{
			`db.a.deleteOne({"_id": 1})`, `db.a.deleteOne({"_id": 2})`,
		}},
		{"换行", "db.a.deleteOne({\"_id\": 1})\ndb.a.deleteOne({\"_id\": 2})", []string{
			`db.a.deleteOne({"_id": 1})`, `db.a.deleteOne({"_id": 2})`,
		}},
		// 字符串值里的分号与换行不是分隔符
		{"字符串里的分号", `db.a.insertOne({"_id": 1, "note": "a;b\nc"})`, []string{
			`db.a.insertOne({"_id": 1, "note": "a;b\nc"})`,
		}},
		// 文档跨行书写（mongosh 里很常见）算同一条
		{"跨行文档", "db.a.updateOne({\"_id\": 1},\n  {\"$set\": {\"v\": 2}})", []string{
			"db.a.updateOne({\"_id\": 1},\n  {\"$set\": {\"v\": 2}})",
		}},
		{"行注释", "// 回滚\ndb.a.deleteOne({\"_id\": 1})\n", []string{`db.a.deleteOne({"_id": 1})`}},
		{"块注释", "/* x;y */ db.a.deleteOne({\"_id\": 1})", []string{`db.a.deleteOne({"_id": 1})`}},
		{"空串", "  \n ; \n", nil},
	}
	for _, c := range cases {
		got := SplitMongoStatements(c.in)
		if len(got) != len(c.want) {
			t.Errorf("%s: got %d 条 %q, want %d 条", c.name, len(got), got, len(c.want))
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: [%d] = %q, want %q", c.name, i, got[i], c.want[i])
			}
		}
	}
}

// 拆出来的每一条都是独立可解析的完整命令——这是「逐条执行」的前提。
// 旧实现把整段脚本一次交给 ParseMongoChange，它只认第一条，后面的被静默丢弃。
func TestExecMongoScriptEveryStatementParses(t *testing.T) {
	script := "db.orders.deleteOne({\"_id\": {\"$oid\":\"66f0c1aa2b1e4c0012a3b4c6\"}});\n" +
		"db.orders.deleteOne({\"_id\": {\"$oid\":\"66f0c1aa2b1e4c0012a3b4c7\"}})"
	stmts := SplitMongoStatements(script)
	if len(stmts) != 2 {
		t.Fatalf("拆出 %d 条，want 2", len(stmts))
	}
	for i, s := range stmts {
		if _, err := ParseMongoChange(s); err != nil {
			t.Fatalf("第 %d 条应当能独立解析：%v", i+1, err)
		}
	}

	// 关键验收点：整段脚本被切成几条、每条被**独立**解析。
	// 旧路径把整段当一条交给 ParseMongoChange（它只认第一个命令），第二条永远不会被看到；
	// 现在报错会点到具体某一「条」（至少证明脚本是按条展开处理的）。
	bad := "db.orders.insertOne({\"_id\": 1})\ndb.orders.bulkWrite([{\"insertOne\": {\"document\": {}}}])"
	got := ExecMongoScriptError(bad)
	if got == "" {
		t.Fatal("含非法命令的脚本必须报错")
	}
	if !strings.Contains(got, "条") {
		t.Fatalf("err = %q，应指出失败的是第几条", got)
	}
}

// 空脚本直接成功、不发任何命令（回滚清单可能为空）。
func TestExecMongoScriptEmpty(t *testing.T) {
	n, err := ExecMongoScript(context.Background(), &recordingAdapter{}, "", "  ")
	if err != nil || n != 0 {
		t.Fatalf("空脚本应当直接成功，n=%d err=%v", n, err)
	}
}

// 命令数超上限时拒绝，避免一条工单发出上万次写操作。
func TestExecMongoScriptTooManyStatements(t *testing.T) {
	script := strings.Repeat("db.a.deleteOne({\"_id\": 1})\n", MaxMongoScriptStatements+1)
	_, err := ExecMongoScript(context.Background(), &recordingAdapter{}, "", script)
	if err == nil || !strings.Contains(err.Error(), "超过上限") {
		t.Fatalf("err = %v，应拒绝超上限的脚本", err)
	}
}

// 返回值必须是**受影响文档数**，不是命令条数。
//
// 回归点：一条 `insertMany([{…}, {…}])` 只有 1 条命令但插入 2 个文档，
// 工单页「影响行数」显示的是后者。第一版按 `done++` 统计命令数，
// 表现就是「插了 2 条，影响行数显示 1」。
func TestExecMongoScriptCountsDocuments(t *testing.T) {
	// 单条 insertMany：1 条命令、2 个文档
	insertMany := `db.orders.insertMany([{"_id": 1, "a": "x"}, {"_id": 2, "a": "y"}])`
	n, err := execMongoScript(insertMany, func(_ int, ch *MongoChange) (int64, error) {
		// 真实执行器返回 len(res.InsertedIDs)，即文档数
		return int64(len(ch.Docs)), nil
	}, "")
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if n != 2 {
		t.Fatalf("insertMany 插 2 个文档，影响行数应为 2，实际 %d", n)
	}

	// 多条命令（回滚清单）：每条返回自己的文档数，合计相加
	rollback := "db.a.deleteOne({\"_id\": 1});\ndb.a.deleteOne({\"_id\": 2})"
	n, err = execMongoScript(rollback, func(int, *MongoChange) (int64, error) { return 1, nil }, "")
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if n != 2 {
		t.Fatalf("两条 deleteOne 各删 1 个文档，合计应为 2，实际 %d", n)
	}
}

// 中途失败时，已生效的文档数仍要带回（部分插入失败时驱动会回已写入的 _id）。
func TestExecMongoScriptCountsOnFailure(t *testing.T) {
	script := "db.a.insertMany([{\"_id\": 1}, {\"_id\": 2}]);\ndb.a.deleteOne({\"_id\": 9})"
	n, err := execMongoScript(script, func(i int, _ *MongoChange) (int64, error) {
		if i == 0 {
			return 2, nil
		}
		return 0, errors.New("boom")
	}, "")
	if err == nil {
		t.Fatal("第 2 条失败必须报错")
	}
	if n != 2 {
		t.Fatalf("第 1 条插了 2 个文档，失败时也要带回 2，实际 %d", n)
	}
}
