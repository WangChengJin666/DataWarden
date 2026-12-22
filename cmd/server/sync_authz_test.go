package main

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"

	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/authz"
	"github.com/opensourceprj/datawarden/internal/db"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/secret"
	"github.com/opensourceprj/datawarden/internal/store"
	"github.com/opensourceprj/datawarden/internal/testutil"
)

// syncAuthz 必须把「免申请查询」的数据源变成 developer 的整源策略，
// 并且**关掉开关后立刻失效**。
//
// 这条守的是装配本身：authz / store / handler 三层各自都有用例，
// 但「main 里到底有没有把开关接进策略重建、顺序对不对」只有这里能钉住。
//
// 变异哨兵：
//   - 把 syncAuthz 里的 AddOpenDatasourcePolicies 删掉 → 第一段红；
//   - 把它挪到 SyncGrants 之前 → 第一段红（策略被清空）；
//   - 改成只在启动时加一次、之后不清 → 第二段（关掉开关）红。
func TestSyncAuthz_OpenDatasourceFollowsSwitch(t *testing.T) {
	testutil.SkipIfShort(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, stmt := range []string{
		"DELETE FROM grant_request",
		"DELETE FROM grant_record",
		"DELETE FROM datasource",
		"DELETE FROM app_user",
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("clean fixture (%s): %v", stmt, err)
		}
	}

	users := store.NewUserStore(pool)
	grants := store.NewGrantStore(pool)
	datasources := store.NewDatasourceStore(pool, testCipher(t))

	hash, err := auth.HashPassword("P@ssw0rd!")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	uid, err := users.Create(ctx, &model.User{
		Username: "sync-open-dev", Email: "sync-open@example.com",
		PasswordHash: hash, Role: model.RoleDeveloper,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	dsID, err := datasources.Create(ctx, &model.Datasource{
		Name: "sync-open-pg", Type: model.TypePostgreSQL, Host: "127.0.0.1", Port: 5432,
		Database: "shop", Username: "ro", Password: "pw", OpenQuery: true,
	})
	if err != nil {
		t.Fatalf("create datasource: %v", err)
	}

	e, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	subject := "u:" + strconv.FormatInt(uid, 10)

	if err := syncAuthz(ctx, e, users, grants, datasources); err != nil {
		t.Fatalf("sync authz: %v", err)
	}
	if !e.Enforce(subject, "ds:"+strconv.FormatInt(dsID, 10)+":shop:orders", "read") {
		t.Fatal("开关打开时 developer 应可查该数据源")
	}

	// 关掉开关后重建：必须立刻失效（策略按当前列值重算，不留残留）。
	ds, err := datasources.Get(ctx, dsID)
	if err != nil {
		t.Fatalf("get datasource: %v", err)
	}
	ds.OpenQuery = false
	if err := datasources.Update(ctx, ds); err != nil {
		t.Fatalf("update datasource: %v", err)
	}
	if err := syncAuthz(ctx, e, users, grants, datasources); err != nil {
		t.Fatalf("sync authz again: %v", err)
	}
	if e.Enforce(subject, "ds:"+strconv.FormatInt(dsID, 10)+":shop:orders", "read") {
		t.Error("开关关掉后必须立刻失效")
	}
}

// 平台库整体不可读时 syncAuthz 必须返回 error。
//
// 注意这条守的是「任何一次读失败都报错」，**不是** OpenDatasourceIDs 专属：
// 连接池关掉后 AllRoles 就会先失败，所以把 openIDs 的 err 吞掉这条也照样绿
// （实测）。免申请列表自己的 err 分支与「读失败不能动已有策略」由
// TestSyncAuthz_OpenReadFailureLeavesPoliciesIntact 钉住。
func TestSyncAuthz_FailsWhenDatabaseUnreadable(t *testing.T) {
	testutil.SkipIfShort(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// 关掉连接池：之后每一次查询都会失败。
	pool.Close()

	e, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	if err := syncAuthz(ctx, e, store.NewUserStore(pool), store.NewGrantStore(pool), store.NewDatasourceStore(pool, testCipher(t))); err == nil {
		t.Fatal("平台库不可读时 syncAuthz 必须返回 error")
	}
}

// 数据源 handler 必须装上 OnChange：关掉「免申请查询」开关等于收回权限，
// 等 AUTHZ_REFRESH_SEC（默认 60s）的定时刷新不可接受。
//
// 这条守的是装配：handler 层用例自己注入 OnChange 计数器，syncAuthz 用例直接
// 调 syncAuthz，都不经过 main——把 main 里的 OnChange 删掉（保持 nil）时
// 其它用例会全部保持绿。
//
// 变异哨兵（已实测，改坏会红）：把 newDatasourceHandler 里的 OnChange 去掉
// → 这条红。
func TestNewDatasourceHandler_WiresOnChange(t *testing.T) {
	called := 0
	h := newDatasourceHandler(nil, nil, func(context.Context) { called++ })
	if h.OnChange == nil {
		t.Fatal("OnChange 必须非 nil：开关变更要立刻重建策略")
	}
	h.OnChange(context.Background())
	if called != 1 {
		t.Errorf("OnChange 必须转发到策略重建，实际调用 %d 次", called)
	}
}

// OnChange 必须脱离请求 ctx：策略重建中途被取消（客户端断开 / 请求超时）
// 会留下「p 段已清空但策略不全」的中间态。
//
// 变异哨兵（已实测，改坏会红）：把 WithoutCancel 去掉（直接用请求 ctx）→ 这条红。
func TestNewDatasourceHandler_OnChangeSurvivesRequestCancel(t *testing.T) {
	// 必须在 refresh **执行时**取 Err()：OnChange 返回时会 cancel 自己那个超时 ctx，
	// 事后再查会把「超时 ctx 正常收尾」误判成「带了取消信号」。
	called := false
	var ctxErr error
	h := newDatasourceHandler(nil, nil, func(ctx context.Context) {
		called = true
		ctxErr = ctx.Err()
	})

	reqCtx, cancel := context.WithCancel(context.Background())
	cancel() // 模拟 DBA 浏览器断开
	h.OnChange(reqCtx)

	if !called {
		t.Fatal("refresh 必须被调用")
	}
	if ctxErr != nil {
		t.Errorf("策略重建执行期间 ctx 不能带取消信号，实际 err = %v", ctxErr)
	}
}

// failingOpenLister 让「只有免申请列表读失败」这一种故障可注入。
type failingOpenLister struct{}

func (failingOpenLister) OpenDatasourceIDs(ctx context.Context) ([]int64, error) {
	return nil, errors.New("open datasource query failed")
}

// 免申请列表读失败时必须报错，且**不能动已经生效的策略**。
//
// 这是本轮复核的 High：最初 OpenDatasourceIDs 排在 SyncGrants 之后，一旦平台库
// 瞬断，p 段已被清空并只重建了普通授权，调用方又因为拿到 error 而跳过
// reAddBuiltinPolicies → dba / superadmin 全线 403 直到下一次刷新成功。
// 现在三份数据先读齐再动策略，这条用例钉住这个顺序。
//
// 变异哨兵（已实测，改坏会红）：
//   - 把 OpenDatasourceIDs 的 err 吞掉（`openIDs, _ :=`）→ 「必须报错」红；
//   - 把它挪回 SyncGrants 之后 → 「已有策略不应被清掉」红。
func TestSyncAuthz_OpenReadFailureLeavesPoliciesIntact(t *testing.T) {
	testutil.SkipIfShort(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	users := store.NewUserStore(pool)
	grants := store.NewGrantStore(pool)

	e, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	// 先放一条普通授权策略，代表「当前生效的策略」。
	if err := e.SyncGrants([]authz.GrantPolicy{
		{UserID: 1, DatasourceID: 1, Scope: "*", Action: "read"},
	}); err != nil {
		t.Fatalf("seed grants: %v", err)
	}
	if !e.Enforce("u:1", "ds:1:shop:orders", "read") {
		t.Fatal("前置条件：种子策略应已生效")
	}

	if err := syncAuthz(ctx, e, users, grants, failingOpenLister{}); err == nil {
		t.Fatal("免申请列表读失败时 syncAuthz 必须返回 error（不能当成「没有开放的数据源」）")
	}
	if !e.Enforce("u:1", "ds:1:shop:orders", "read") {
		t.Error("读失败必须发生在清空 p 段之前：已有策略不应被清掉")
	}
}

// —— 以下用例不依赖数据库：三个读依赖都注入替身 ——

type stubRoles struct {
	roles map[int64]string
	err   error
}

func (s stubRoles) AllRoles(ctx context.Context) (map[int64]string, error) {
	return s.roles, s.err
}

type stubGrants struct {
	grants []model.Grant
	err    error
}

func (s stubGrants) ActiveGrants(ctx context.Context) ([]model.Grant, error) {
	return s.grants, s.err
}

type stubOpen struct {
	ids []int64
	err error
}

func (s stubOpen) OpenDatasourceIDs(ctx context.Context) ([]int64, error) {
	return s.ids, s.err
}

// 任意一次读失败都不得动已有策略。
//
// 这是本轮 High 的核心约束，之前只由一条依赖数据库的用例钉住；这里用纯替身
// 覆盖三个读依赖各自的失败，**不需要 TEST_DATABASE_URL**。
//
// 变异哨兵（已实测，改坏会红）：把任一读操作挪到 SyncGrants 之后 → 对应子用例的
// 「已有策略不应被清掉」红。
func TestSyncAuthz_ReadFailureNeverTouchesPolicies(t *testing.T) {
	cases := []struct {
		name  string
		roles rolesLister
		grant activeGrantsLister
		open  openDatasourceLister
	}{
		{"roles 读失败", stubRoles{err: errors.New("boom")}, stubGrants{}, stubOpen{}},
		{"grants 读失败", stubRoles{roles: map[int64]string{}}, stubGrants{err: errors.New("boom")}, stubOpen{}},
		{"open 读失败", stubRoles{roles: map[int64]string{}}, stubGrants{}, stubOpen{err: errors.New("boom")}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, err := authz.NewEnforcer()
			if err != nil {
				t.Fatalf("new enforcer: %v", err)
			}
			if err := e.SyncGrants([]authz.GrantPolicy{
				{UserID: 1, DatasourceID: 1, Scope: "*", Action: "read"},
			}); err != nil {
				t.Fatalf("seed grants: %v", err)
			}
			if !e.Enforce("u:1", "ds:1:shop:orders", "read") {
				t.Fatal("前置条件：种子策略应已生效")
			}

			if err := syncAuthz(context.Background(), e, c.roles, c.grant, c.open); err == nil {
				t.Fatal("读失败时必须返回 error")
			}
			if !e.Enforce("u:1", "ds:1:shop:orders", "read") {
				t.Error("读失败必须发生在清空 p 段之前：已有策略不应被清掉")
			}
		})
	}
}

// 重建失败时也必须补回内置策略，否则 dba / superadmin 全线 403 直到下次刷新成功。
//
// 变异哨兵（已实测，改坏会红）：把 refreshAuthzOnce 里的 reAddBuiltinPolicies
// 挪到 `if err != nil { return err }` 之后 → 这条红。
func TestRefreshAuthzOnce_RestoresBuiltinPoliciesOnFailure(t *testing.T) {
	e, err := authz.NewEnforcer()
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	// 手动清空 p 段，模拟「SyncGrants 已经清空、随后失败」的中间态。
	// （现在读失败发生在清空之前，所以要自己造这个状态，否则前置条件就是
	//   「内置策略还在」，补不补都测不出来。）
	if err := e.SyncGrants(nil); err != nil {
		t.Fatalf("clear policies: %v", err)
	}
	if e.Enforce(string(model.RoleDBA), authz.BuiltinPolicyObject, "read") {
		t.Fatal("前置条件：内置策略应已被清空")
	}

	err = refreshAuthzOnce(context.Background(), e,
		stubRoles{roles: map[int64]string{1: string(model.RoleDBA)}},
		stubGrants{},
		stubOpen{err: errors.New("boom")})
	if err == nil {
		t.Fatal("读失败时必须返回 error")
	}
	// 内置策略的 subject 是角色名本身（见 reAddBuiltinPolicies），
	// 这里直接用角色名断言，不依赖 g 段绑定。
	if !e.Enforce(string(model.RoleDBA), authz.BuiltinPolicyObject, "read") {
		t.Error("重建失败时也必须补回内置策略，否则管理角色全线 403")
	}
}

// 装配完整性：Store / Envs / Tester 必须都装上。
//
// Envs 不装的后果是「指向已删环境」的保存撞外键变 500（见 main 注释）；
// Tester 不装则测试连接接口回 503。写成内联字面量时删掉任一项不会有用例变红。
// testCipher 是测试用的密码加解密器（固定密钥）。
func testCipher(t *testing.T) *secret.Cipher {
	t.Helper()
	key := make([]byte, secret.KeyLen)
	for i := range key {
		key[i] = byte(i * 5)
	}
	c, err := secret.NewCipher(key)
	if err != nil {
		t.Fatalf("new test cipher: %v", err)
	}
	return c
}

func TestNewDatasourceHandler_WiresDependencies(t *testing.T) {
	h := newDatasourceHandler(store.NewDatasourceStore(nil, testCipher(t)), store.NewEnvStore(nil),
		func(context.Context) {})
	if h.Store == nil {
		t.Error("Store 必须装上")
	}
	if h.Envs == nil {
		t.Error("Envs 必须装上：否则指向已删环境的保存会撞外键变 500")
	}
	if h.Tester == nil {
		t.Error("Tester 必须装上：否则测试连接接口回 503")
	}
}

// OnChange 传给策略重建的 ctx 必须：脱离请求的取消信号、**带独立超时**、
// 且保留 ctx 里的值（trace / 租户信息）。
//
// 只断言「不带取消信号」不够：把 WithTimeout 去掉（refresh 可无限挂死）
// 或换成 context.Background()（丢值）都测不出来。
func TestNewDatasourceHandler_OnChangeContextShape(t *testing.T) {
	type ctxKey struct{}
	var (
		called     bool
		hasTimeout bool
		value      any
	)
	h := newDatasourceHandler(nil, nil, func(ctx context.Context) {
		called = true
		_, hasTimeout = ctx.Deadline()
		value = ctx.Value(ctxKey{})
	})

	reqCtx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "trace-1"))
	cancel() // 模拟 DBA 浏览器断开
	h.OnChange(reqCtx)

	if !called {
		t.Fatal("refresh 必须被调用")
	}
	if !hasTimeout {
		t.Error("必须带独立超时，否则策略重建可能无限挂死")
	}
	if value != "trace-1" {
		t.Errorf("必须保留请求 ctx 里的值（WithoutCancel 而非 Background），实际 %#v", value)
	}
}
