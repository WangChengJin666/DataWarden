package main

import (
	"context"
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
