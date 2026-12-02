package changesvc

import (
	"context"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
)

// mongoIndexFake 是「建索引」链路的测试替身。
//
// 只实现 Adapter 的其余方法（不走）与 MongoIndexCreator——本组用例验证的是
// 「执行期回报实际索引名 → ExecuteChange 用它重写回滚语句」这条链路，
// 真连库没法构造「执行前一刻才发现同名索引」的场景。
type mongoIndexFake struct {
	adapter.Adapter

	// renamed 为 true 表示执行时发现名字被占用、改用了 <名字>_dwrollback
	renamed bool
	// calls 记录 ExecMongoChangeIndexed 被调用的次数：
	// 必须恰好 1 次（重复执行会真的再建一次索引）。
	calls int
}

func (f *mongoIndexFake) ExecIndexed(_ context.Context, _ string, script string) (int64, *adapter.MongoIndexCreation, error) {
	f.calls++
	// 从脚本里取语句写的索引名，按 renamed 决定实际建成的名字
	ch, err := adapter.ParseMongoChange(script)
	if err != nil {
		return 0, nil, err
	}
	use := ch.IndexName
	if f.renamed {
		use = ch.IndexName + "_dwrollback"
	}
	return 0, &adapter.MongoIndexCreation{WantName: ch.IndexName, UseName: use}, nil
}

// 执行期改了名 → 回滚必须删改名后的索引，而不是语句里写的那个。
//
// 这是 Critical 的回归位：以前回滚语句在提交时按快照生成、执行期不回报实际名字，
// 于是「提交时集合里没有同名索引、审批期间别人建了」这一常见时序会让回滚去删
// **别人执行前就有的索引**，本次建的 `_dwrollback` 则永远留在库里。
func TestExecuteChangeCreateIndexUsesActualIndexName(t *testing.T) {
	sql := `db.users.createIndex({"status": 1}, {"name": "idx_status"})`
	fake := &mongoIndexFake{renamed: true}
	b := &Backend{SQL: fake}
	target := Target{DatasourceID: 1, Type: model.TypeMongoDB, Database: "shop"}

	// 提交时的快照：集合已存在、IndexNameUsed 为空（那时还没执行）
	snap := &Snapshot{
		Kind:  "mongodb",
		Mongo: &adapter.MongoChangeSnapshot{Database: "shop", Collection: "users", Existed: true},
	}

	out := (&Service{}).ExecuteChange(context.Background(), target, b, sql, snap)
	if out.Err != nil {
		t.Fatalf("执行失败：%v", out.Err)
	}
	if got, want := out.RollbackSQL, `db.users.dropIndex("idx_status_dwrollback")`; got != want {
		t.Fatalf("回滚语句 = %q，want %q", got, want)
	}
	// 必须只执行一次：这条语句建了索引，执行两次就是两个索引
	if fake.calls != 1 {
		t.Fatalf("执行了 %d 次，必须是 1 次", fake.calls)
	}
	// 改名必须告知审批人（否则看到库里多出 _dwrollback 会以为建错了）
	if !strings.Contains(out.RollbackWarning, "idx_status_dwrollback") {
		t.Fatalf("改名必须写进告警，实际 %q", out.RollbackWarning)
	}
	// 原快照不能被改写：它随后要被 handler 落库，写进实际名字会让「提交时状态」失真
	if snap.Mongo.IndexNameUsed != "" {
		t.Fatalf("不该改写调用方传进来的快照，实际 IndexNameUsed=%q", snap.Mongo.IndexNameUsed)
	}
}

// 没改名时回滚删原名，且不应有告警。
func TestExecuteChangeCreateIndexUnchanged(t *testing.T) {
	sql := `db.users.createIndex({"status": 1}, {"name": "idx_status"})`
	fake := &mongoIndexFake{}
	b := &Backend{SQL: fake}
	target := Target{DatasourceID: 1, Type: model.TypeMongoDB, Database: "shop"}

	out := (&Service{}).ExecuteChange(context.Background(), target, b, sql, nil)
	if out.Err != nil {
		t.Fatalf("执行失败：%v", out.Err)
	}
	if got, want := out.RollbackSQL, `db.users.dropIndex("idx_status")`; got != want {
		t.Fatalf("回滚语句 = %q，want %q", got, want)
	}
	if out.RollbackWarning != "" {
		t.Fatalf("没改名不该有告警，实际 %q", out.RollbackWarning)
	}
	if fake.calls != 1 {
		t.Fatalf("执行了 %d 次，必须是 1 次", fake.calls)
	}
}

// 适配器没实现 MongoIndexCreator 时，createIndex 不能静默执行完却给出错的回滚。
//
// executeRaw 只在 createIndex 且适配器实现回报接口时才走那条路；否则退回
// ExecMongoScript → MongoChangeTarget 要求真 mongo adapter → 报错。
// 结果是「语句没发出去、明确报错」，而不是「执行了但回滚指向错误名字」。
func TestExecuteChangeCreateIndexWithoutReporter(t *testing.T) {
	sql := `db.users.createIndex({"status": 1}, {"name": "idx_status"})`
	// plainAdapter 只实现 Adapter（嵌入 nil 接口），**不**实现 MongoIndexCreator
	plain := &plainAdapter{}
	b := &Backend{SQL: plain}

	out := (&Service{}).ExecuteChange(context.Background(),
		Target{DatasourceID: 1, Type: model.TypeMongoDB, Database: "shop"}, b, sql, nil)
	if out.Err == nil {
		t.Fatal("没有回报能力时应当明确报错，不能静默成功")
	}
	if out.RollbackSQL != "" {
		t.Fatalf("报错时不该产出回滚语句，实际 %q", out.RollbackSQL)
	}
}

// plainAdapter 是最小替身：不实现 MongoIndexCreator。
// ExecuteChange 的兜底分支会因此拿不到 indexUsed，必须报错而不是继续。
type plainAdapter struct{ adapter.Adapter }

// 只有 createIndex 才允许走带回报的执行路径。
//
// 回归点（第二轮 Critical）：那条路径会为**每条命令**调一次 MongoChangeTarget，
// 数据源配了 readPreference 时它每次都 newMongo 造新客户端（见 adapter.DirectClient）。
// 回滚清单动辄上千条 dropIndex / deleteOne，无条件走那条路会把回滚拖慢几十倍、
// 还可能打满连接池。所以 executeRaw 先解析语句、只在 Op == createIndex 时分派。
//
// 用「ExecIndexed 被调就计数」的替身断言：非建索引语句必须不命中它。
func TestOnlyCreateIndexUsesIndexedPath(t *testing.T) {
	cases := []struct {
		sql      string
		wantCall bool
	}{
		{`db.users.createIndex({"a": 1}, {"name": "idx_a"})`, true},
		{`db.users.insertOne({"_id": 1, "a": 2})`, false},
		{`db.users.updateOne({"_id": 1}, {"$set": {"a": 2}})`, false},
		{`db.users.deleteMany({"a": 1})`, false},
		// 回滚语句：即使来自回滚清单，也不能走带回报的路径
		{`db.users.dropIndex("idx_a")`, false},
		// 多语句（回滚脚本形态）：ParseMongoChange 会报错，必须安全回落到普通路径
		{`db.users.dropIndex("a"); db.users.dropIndex("b")`, false},
	}
	for _, c := range cases {
		fake := &mongoIndexFake{}
		b := &Backend{SQL: fake}
		// ExecuteRaw 不推导回滚，纯粹验证「怎么把语句发下去」
		_ = (&Service{}).ExecuteRaw(context.Background(),
			Target{DatasourceID: 1, Type: model.TypeMongoDB, Database: "shop"}, b, c.sql)
		if got := fake.calls > 0; got != c.wantCall {
			t.Fatalf("%s => 走了带回报的路径 = %v，want %v（calls=%d）", c.sql, got, c.wantCall, fake.calls)
		}
	}
}
