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
	datasources := store.NewDatasourceStore(pool)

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
	if err := syncAuthz(ctx, e, store.NewUserStore(pool), store.NewGrantStore(pool), store.NewDatasourceStore(pool)); err == nil {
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
