package authz

import "testing"

// newOpenEnforcer 造一个带角色绑定的 enforcer：
//
//	u:1 → developer（免申请策略的目标角色）
//	u:2 → dba（管理角色，**不**应该被免申请策略覆盖）
//	u:3 → 无角色绑定（模拟「角色被停用 / 未同步」）
func newOpenEnforcer(t *testing.T) *Enforcer {
	t.Helper()
	e, err := NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	if err := e.AddRoleForUser("u:1", "developer"); err != nil {
		t.Fatalf("bind developer: %v", err)
	}
	if err := e.AddRoleForUser("u:2", "dba"); err != nil {
		t.Fatalf("bind dba: %v", err)
	}
	return e
}

// 免申请策略必须与「整源授权」等价：任意库、任意表都放行，
// 且不跨数据源、不跨动作、不外溢到别的角色。
//
// 变异哨兵（已实测，改坏会红）：
//   - 把 object 钉死成某一个库（ds:<id>:shop:*）→ 「任意库」那几条断言红；
//   - 把 subject 换成别的角色名（dba）→ u:2 被误放行，断言红；
//   - 把 action 写成 write → read 判定全部变 false，断言红。
//
// 如实说明两条**不会**让本用例变红的写法，避免下一个人误以为它们被守住了：
//   - object 少写一段（ds:<id>:*）：keyMatch 取第一个 * 之前的前缀做字节比较，
//     前缀仍是 "ds:<id>:"，对 read 判定等价。保持四段是为了与普通授权同形，
//     不是因为少一段会失效。
//   - subject 写成 "*"：matcher 是 `r.sub == p.sub || g(r.sub, p.sub)`，
//     "*" 既不等于 "u:2" 也不是它的角色，仍然拒绝。
func TestOpenDatasourcePolicy_MatchesWholeDatasourceGrant(t *testing.T) {
	e := newOpenEnforcer(t)
	if err := e.AddOpenDatasourcePolicies([]int64{7}); err != nil {
		t.Fatalf("add open policies: %v", err)
	}

	// 与整源授权同形：任意库、任意表。
	for _, obj := range []string{
		"ds:7:shop:orders",
		"ds:7:shop:*",
		"ds:7:any_db:any_table",
		"ds:7:0:*", // Redis 的 db 号形态
	} {
		if !e.Enforce("u:1", obj, "read") {
			t.Errorf("developer 应可读 %s（等同整源授权）", obj)
		}
	}

	if e.Enforce("u:1", "ds:8:shop:orders", "read") {
		t.Error("免申请策略不能跨数据源：ds:8 未开启开关")
	}
	if e.Enforce("u:1", "ds:7:shop:orders", "write") {
		t.Error("免申请策略只放行 read")
	}
	if e.Enforce("u:2", "ds:7:shop:orders", "read") {
		t.Error("dba 不该由免申请策略放行（它走内置策略 ds:*:*:*）")
	}
	if e.Enforce("u:3", "ds:7:shop:orders", "read") {
		t.Error("没有角色绑定的用户不能被免申请策略放行")
	}
}

// 免申请策略必须在 SyncGrants **之后**补挂：SyncGrants 会清空整个 p 段。
//
// 如实说明这条用例守的是什么、不守什么：
//   - 守「SyncGrants 会清空 p 段」这个**前提**（改动前就成立的行为）。
//   - **不守装配顺序**：本用例只调 AddOpenDatasourcePolicies + SyncGrants，
//     根本不经过 syncAuthz，main 里把顺序写错它照样绿。
//     顺序由 cmd/server/sync_authz_test.go 的 TestSyncAuthz_OpenDatasourceFollowsSwitch
//     钉住（那条把策略挪到 SyncGrants 之前会红）。别因为看到这条就以为顺序已被守住。
func TestOpenDatasourcePolicy_IsClearedBySyncGrants(t *testing.T) {
	e := newOpenEnforcer(t)
	if err := e.AddOpenDatasourcePolicies([]int64{7}); err != nil {
		t.Fatalf("add open policies: %v", err)
	}
	if !e.Enforce("u:1", "ds:7:shop:orders", "read") {
		t.Fatal("前置条件：策略应已生效")
	}

	if err := e.SyncGrants(nil); err != nil {
		t.Fatalf("sync grants: %v", err)
	}
	if e.Enforce("u:1", "ds:7:shop:orders", "read") {
		t.Error("SyncGrants 会清空 p 段：免申请策略必须在其之后重新补挂")
	}

	// 补挂后恢复，且重复补挂是幂等的。
	for i := 0; i < 2; i++ {
		if err := e.AddOpenDatasourcePolicies([]int64{7}); err != nil {
			t.Fatalf("re-add open policies: %v", err)
		}
	}
	if !e.Enforce("u:1", "ds:7:shop:orders", "read") {
		t.Error("补挂后策略应重新生效")
	}
}

// 多个开放数据源互不影响，且空列表不产生任何策略。
func TestOpenDatasourcePolicy_MultipleAndEmpty(t *testing.T) {
	e := newOpenEnforcer(t)

	if err := e.AddOpenDatasourcePolicies(nil); err != nil {
		t.Fatalf("add empty: %v", err)
	}
	if e.Enforce("u:1", "ds:7:shop:orders", "read") {
		t.Error("空列表不应产生任何策略")
	}

	if err := e.AddOpenDatasourcePolicies([]int64{7, 9}); err != nil {
		t.Fatalf("add open policies: %v", err)
	}
	if !e.Enforce("u:1", "ds:7:shop:orders", "read") || !e.Enforce("u:1", "ds:9:crm:users", "read") {
		t.Error("两个开放数据源都应放行")
	}
	if e.Enforce("u:1", "ds:8:shop:orders", "read") {
		t.Error("未开启的数据源仍然拒绝")
	}
}
