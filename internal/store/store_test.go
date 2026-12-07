package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/db"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/testutil"
)

func setupPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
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
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 清理业务表，保证可重复执行。audit_log 有触发器，不清理。
	//
	// 顺序必须按外键依赖来：grant_request 与 grant_record 都引用 app_user，
	// datasource 又被 grant_record / grant_request 引用。
	// 之前漏了 grant_request，只要某个用例建过申请单，DELETE FROM app_user
	// 就会因外键失败——而错误被 `_` 吞掉，后续用例变成「用户名已存在」，
	// 报错点与真正原因隔着好几层，极难排查。
	//
	// 这里改为失败即 fatalf：清理失败必须立刻暴露，
	// 否则后续每个断言都会给出一个错误的失败原因。
	for _, stmt := range []string{
		"DELETE FROM access_token",
		"DELETE FROM change_ticket_item",
		"DELETE FROM change_ticket_promotion",
		"DELETE FROM change_ticket",
		"DELETE FROM grant_request",
		"DELETE FROM grant_record",
		"DELETE FROM datasource",
		"DELETE FROM app_user",
		"DELETE FROM datasource_env WHERE builtin = false",
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("clean fixture (%s): %v", stmt, err)
		}
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestUserStore_CreateAndFind(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewUserStore(pool)

	hash, _ := auth.HashPassword("P@ssw0rd!")
	uid, err := s.Create(ctx, &model.User{
		Username:     "alice",
		Email:        "alice@example.com",
		PasswordHash: hash,
		Role:         model.RoleDBA,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if uid == 0 {
		t.Fatal("expected non-zero id")
	}

	id, gotHash, role, err := s.FindByUsername(ctx, "alice")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if id != uid {
		t.Errorf("id = %d, want %d", id, uid)
	}
	if !auth.VerifyPassword(gotHash, "P@ssw0rd!") {
		t.Error("stored hash should verify")
	}
	if role != string(model.RoleDBA) {
		t.Errorf("role = %q, want dba", role)
	}
}

func TestUserStore_FindMissingReturnsError(t *testing.T) {
	pool := setupPool(t)
	s := NewUserStore(pool)

	if _, _, _, err := s.FindByUsername(context.Background(), "nobody"); err == nil {
		t.Fatal("expected error for missing user")
	}
}

func TestUserStore_DuplicateUsernameRejected(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewUserStore(pool)

	hash, _ := auth.HashPassword("x")
	_, err := s.Create(ctx, &model.User{Username: "bob", PasswordHash: hash, Role: model.RoleDeveloper})
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	if _, err := s.Create(ctx, &model.User{Username: "bob", PasswordHash: hash, Role: model.RoleDeveloper}); err == nil {
		t.Fatal("duplicate username must be rejected")
	}
}

func TestUserStore_AllRoles(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewUserStore(pool)

	hash, _ := auth.HashPassword("x")
	id1, _ := s.Create(ctx, &model.User{Username: "u1", PasswordHash: hash, Role: model.RoleDBA})
	id2, _ := s.Create(ctx, &model.User{Username: "u2", PasswordHash: hash, Role: model.RoleDeveloper})

	roles, err := s.AllRoles(ctx)
	if err != nil {
		t.Fatalf("all roles: %v", err)
	}
	if roles[id1] != string(model.RoleDBA) {
		t.Errorf("u1 role = %q", roles[id1])
	}
	if roles[id2] != string(model.RoleDeveloper) {
		t.Errorf("u2 role = %q", roles[id2])
	}
}

func TestDatasourceStore_CreateAndList(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool)

	id, err := s.Create(ctx, &model.Datasource{
		Name:     "shop-prod",
		Type:     model.TypePostgreSQL,
		Host:     "10.0.0.5",
		Port:     5432,
		Database: "shop",
		Username: "readonly",
		Password: "plain-pass",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	items, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 datasource, got %d", len(items))
	}
	if items[0].ID != id || items[0].Name != "shop-prod" {
		t.Errorf("unexpected datasource: %+v", items[0])
	}
	if items[0].Type != model.TypePostgreSQL {
		t.Errorf("type = %q", items[0].Type)
	}

	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Host != "10.0.0.5" {
		t.Errorf("host = %q", got.Host)
	}
}

// 「查不到」必须回哨兵 ErrDatasourceNotFound——HTTP 层靠 errors.Is 区分它
// 与其他错误（平台库瞬断），再决定回 409「不存在」还是 5xx。
//
// **原来这条只断言 err != nil**，于是把哨兵换回普通 error 全绿：上层随即
// 把「读不出来」也当成「不存在」，用户看到「数据源不存在」被引去重建
// 数据源，而真相是数据库连不上（第 13 轮复核：上一轮修的 bug 可以无声回滚）。
func TestDatasourceStore_GetMissing(t *testing.T) {
	pool := setupPool(t)
	s := NewDatasourceStore(pool)
	_, err := s.Get(context.Background(), 999999)
	if err == nil {
		t.Fatal("expected error for missing datasource")
	}
	if !errors.Is(err, ErrDatasourceNotFound) {
		t.Fatalf("err = %v，查不到必须回 ErrDatasourceNotFound（上层靠它区分「不存在」与「读失败」）", err)
	}
}

func TestGrantStore_ActiveGrantsExcludesExpired(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()

	users := NewUserStore(pool)
	uid, _ := users.Create(ctx, &model.User{Username: "bob", PasswordHash: "x", Role: model.RoleDeveloper})

	dss := NewDatasourceStore(pool)
	dsID, _ := dss.Create(ctx, &model.Datasource{
		Name: "ds1", Type: model.TypePostgreSQL, Host: "h", Port: 5432, Username: "u", Password: "e",
	})

	gs := NewGrantStore(pool)

	if _, err := gs.Create(ctx, &model.Grant{
		UserID: uid, DatasourceID: dsID, Scope: "shop:*", Action: "read",
		ExpiresAt: futureTime(),
	}); err != nil {
		t.Fatalf("create active: %v", err)
	}
	if _, err := gs.Create(ctx, &model.Grant{
		UserID: uid, DatasourceID: dsID, Scope: "other:*", Action: "read",
		ExpiresAt: pastTime(),
	}); err != nil {
		t.Fatalf("create expired: %v", err)
	}

	active, err := gs.ActiveGrants(ctx)
	if err != nil {
		t.Fatalf("active: %v", err)
	}
	if len(active) != 1 {
		t.Fatalf("expected 1 active grant, got %d", len(active))
	}
	if active[0].Scope != "shop:*" {
		t.Errorf("scope = %q", active[0].Scope)
	}
}

func TestGrantStore_RevokeIdempotent(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()

	users := NewUserStore(pool)
	uid, _ := users.Create(ctx, &model.User{Username: "carol", PasswordHash: "x", Role: model.RoleDeveloper})
	dss := NewDatasourceStore(pool)
	dsID, _ := dss.Create(ctx, &model.Datasource{
		Name: "ds2", Type: model.TypePostgreSQL, Host: "h", Port: 5432, Username: "u", Password: "e",
	})

	gs := NewGrantStore(pool)
	gid, _ := gs.Create(ctx, &model.Grant{
		UserID: uid, DatasourceID: dsID, Scope: "shop:*", Action: "read", ExpiresAt: futureTime(),
	})

	if err := gs.Revoke(ctx, gid); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	// 二次撤销不应报错
	if err := gs.Revoke(ctx, gid); err != nil {
		t.Fatalf("revoke should be idempotent: %v", err)
	}

	active, _ := gs.ActiveGrants(ctx)
	if len(active) != 0 {
		t.Errorf("revoked grant must not be active, got %d", len(active))
	}
}

func futureTime() time.Time { return time.Now().Add(24 * time.Hour) }
func pastTime() time.Time   { return time.Now().Add(-24 * time.Hour) }
