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
	// 清理业务表，保证可重复执行。audit_log 不清理——不是「不能」（0022 已移除
	// 防篡改触发器），而是它是跨用例、跨运行共享的审计流水，清掉会抹掉真实行。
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
	s := NewDatasourceStore(pool, testCipher(t))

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
	s := NewDatasourceStore(pool, testCipher(t))
	_, err := s.Get(context.Background(), 999999)
	if err == nil {
		t.Fatal("expected error for missing datasource")
	}
	if !errors.Is(err, ErrDatasourceNotFound) {
		t.Fatalf("err = %v，查不到必须回 ErrDatasourceNotFound（上层靠它区分「不存在」与「读失败」）", err)
	}
}

// env_id 指向不存在的环境时，Create/Update 必须回 ErrEnvNotFound，
// 而不是一条包装过的 23503。
//
// 这条守的是「外键冲突 → 业务语义」的翻译。把翻译删掉，
// store 只返回 `insert datasource: ERROR: ... violates foreign key constraint
// "datasource_env_id_fkey" (SQLSTATE 23503)`，handler 就只能回 500 ——
// 用户看到英文 SQL 错误与约束名，而真相是「选的环境已经被删了，重选一个」。
//
// ⚠ 这条必须在 **store 层** 断言：handler 测试用的是替身，替身不回真外键错误，
// 于是「翻译被删」在 httpapi 包里不可见（这正是上一轮漏掉它的原因，实测）。
func TestDatasourceStore_EnvForeignKeyTranslated(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	bogus := int64(999999)
	_, err := s.Create(ctx, &model.Datasource{
		Name: "ds-bad-env", Type: model.TypeMySQL, Host: "h", Port: 3306, EnvID: &bogus,
	})
	if !errors.Is(err, ErrEnvNotFound) {
		t.Fatalf("Create err = %v，want ErrEnvNotFound（外键冲突必须翻译成「环境不存在」）", err)
	}

	// Update 那条路径更真实：编辑弹窗打开后环境被别人删掉。
	// 先建一条正常的数据源（不设 env，避免依赖环境表内容），再带着假的 env_id 改它。
	id, err := s.Create(ctx, &model.Datasource{
		Name: "ds-ok", Type: model.TypeMySQL, Host: "h", Port: 3306,
	})
	if err != nil {
		t.Fatalf("create ok: %v", err)
	}
	if err := s.Update(ctx, &model.Datasource{
		ID: id, Name: "ds-ok", Type: model.TypeMySQL, Host: "h", Port: 3306, EnvID: &bogus,
	}); !errors.Is(err, ErrEnvNotFound) {
		t.Fatalf("Update err = %v，want ErrEnvNotFound", err)
	}
}

// 重名必须回 ErrDatasourceNameTaken：名字冲突是用户输入问题，
// 不翻译就是 23505 原文 → handler 回 500，运维被叫去查数据库日志。
func TestDatasourceStore_NameTakenTranslated(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	mk := func() *model.Datasource {
		return &model.Datasource{Name: "dup-name", Type: model.TypeMySQL, Host: "h", Port: 3306}
	}
	if _, err := s.Create(ctx, mk()); err != nil {
		t.Fatalf("create first: %v", err)
	}
	if _, err := s.Create(ctx, mk()); !errors.Is(err, ErrDatasourceNameTaken) {
		t.Fatalf("Create err = %v，want ErrDatasourceNameTaken", err)
	}
}

// 常量 envIDForeignKey 必须与数据库里真实的约束名一致。
//
// 守的是本轮引入的新失败模式：Create/Update 的 23503 翻译靠**约束名**比对
// （`isForeignKeyViolationOn(err, envIDForeignKey)`）。约束名是字符串常量，
// 没有任何编译期校验，写错了（或将来外键被删重建、PG 生成了别的默认名）
// 就永远比不中，翻译静默失效。
//
// `TestDatasourceStore_EnvForeignKeyTranslated` 会因此变红，但它的报错是
// 「want ErrEnvNotFound」，读的人会去查翻译逻辑而不是查常量；本条用例的
// 报错直接打印真实约束名，把原因指出来。两条各管一段，都留着。
func TestDatasourceStore_EnvForeignKeyNameMatchesSchema(t *testing.T) {
	pool := setupPool(t)

	rows, err := pool.Query(context.Background(), `
		SELECT conname
		  FROM pg_constraint
		 WHERE contype = 'f' AND conrelid = 'datasource'::regclass`)
	if err != nil {
		t.Fatalf("query pg_constraint: %v", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate constraints: %v", err)
	}

	for _, n := range names {
		if n == envIDForeignKey {
			return
		}
	}
	t.Fatalf("常量 envIDForeignKey = %q 在 datasource 上找不到对应外键（真实约束：%v）。"+
		"名字对不上会让 Create/Update 的 23503 翻译静默失效", envIDForeignKey, names)
}

// Update 时 EnvID 为 nil 表示「不改环境」，不能把已有环境清成 NULL。
//
// 这条守的是 SQL 里的 `env_id = COALESCE($14, env_id)`。写回 `env_id = $14`
// 时，任何不带 env_id 字段的 PUT 都会把记录的环境悄悄置空——而迁移 0025
// 之后库里的 env_id 本不该出现 NULL（未分类兜底），下次启动那条回填
// UPDATE 又会把它塞回未分类，用户看到的是「我没动它，环境自己变了」。
//
// 前端目前总会带回 env_id，所以这只是接口语义的防线；但只要有人写脚本
// 或旧版客户端漏了这一个字段就会命中，而那种回归没有别的地方能发现。
//
// 变异哨兵：把 COALESCE 改回 `$14`，本条红（实测）。
func TestDatasourceStore_UpdateKeepsEnvWhenNil(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	envID, err := s.Create(ctx, &model.Datasource{
		Name: "ds-env-keep", Type: model.TypeMySQL, Host: "h", Port: 3306,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 先给它挂上一个真实环境（不设内置的未分类，用一个自建环境）。
	envs := NewEnvStore(pool)
	targetEnv, err := envs.Create(ctx, &model.DatasourceEnv{Name: "keep-env", Sort: 60})
	if err != nil {
		t.Fatalf("create env: %v", err)
	}
	if err := s.Update(ctx, &model.Datasource{
		ID: envID, Name: "ds-env-keep", Type: model.TypeMySQL, Host: "h", Port: 3306,
		EnvID: &targetEnv,
	}); err != nil {
		t.Fatalf("update with env: %v", err)
	}

	// 关键一步：不带 EnvID 再改一次（模拟客户端漏传字段）。
	if err := s.Update(ctx, &model.Datasource{
		ID: envID, Name: "ds-env-keep", Type: model.TypeMySQL, Host: "h", Port: 3306,
		EnvID: nil,
	}); err != nil {
		t.Fatalf("update without env: %v", err)
	}

	got, err := s.Get(ctx, envID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.EnvID == nil {
		t.Fatalf("env_id 被清成 NULL 了——nil 必须表示「不改环境」")
	}
	if *got.EnvID != targetEnv {
		t.Fatalf("env_id = %d，want %d（nil 不该改动原环境）", *got.EnvID, targetEnv)
	}
}

// 只有**历史工单**在引用时，Delete 也必须回 ErrDatasourceInUse。
//
// 为什么单独一条：grant 那条（上一条）已经有了，但工单是**另一条完全独立**的
// 引用路径，而它比授权更麻烦——生产代码里没有任何删除工单的路径，
// 工单历史永久保留，所以「提交过一次工单的数据源从此删不掉」。
// 如果这条外键被人去掉（比如为了「让删数据源更顺利」），平台会允许删除
// 一个还有生产变更历史的数据源，审计链上留下孤儿引用；这条用例先红。
//
// ⚠ 关于「怎么验证它有效」：本仓的测试库是**长期复用**的，迁移里删掉外键
// 并不会真正从已有库里 DROP 掉它（`CREATE TABLE IF NOT EXISTS` 与
// `ADD CONSTRAINT IF NOT EXISTS` 都跳过），所以「改迁移 → 本条应红」这种
// 变异在本仓不可复现。要验证它有效，正确做法是在测试库里手工
// `ALTER TABLE change_ticket DROP CONSTRAINT change_ticket_datasource_id_fkey`
// 再跑（会红），跑完重建约束。
func TestDatasourceStore_DeleteBlockedByTicketHistory(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()

	users := NewUserStore(pool)
	uid, err := users.Create(ctx, &model.User{
		Username: "tickethist", PasswordHash: "x", Role: model.RoleDeveloper,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	dss := NewDatasourceStore(pool, testCipher(t))
	dsID, err := dss.Create(ctx, &model.Datasource{
		Name: "ds-ticket-hist", Type: model.TypeMySQL, Host: "h", Port: 3306,
	})
	if err != nil {
		t.Fatalf("create ds: %v", err)
	}
	// 建一条最小工单（0015 之后 change_ticket 是父单表，没有 rollback_sql 列）。
	if _, err := pool.Exec(ctx,
		`INSERT INTO change_ticket
		   (user_id, datasource_id, database, title, sql_text)
		 VALUES ($1, $2, 'shop', 'hist', 'UPDATE t SET a=1 WHERE id=1')`,
		uid, dsID,
	); err != nil {
		t.Fatalf("create ticket: %v", err)
	}

	if err := dss.Delete(ctx, dsID); !errors.Is(err, ErrDatasourceInUse) {
		t.Fatalf("Delete err = %v，want ErrDatasourceInUse"+
			"（工单历史引用也必须翻译成业务拒绝）", err)
	}
}

// 数据源被授权引用时，Delete 必须回 ErrDatasourceInUse（而不是裸的 23503）。
//
// 这条用真实的 grant_record 引用关系触发外键，不靠 mock：
// 一旦迁移里的外键被去掉，这条用例会先红，而不是等到线上删出孤儿授权。
func TestDatasourceStore_DeleteInUseTranslated(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()

	users := NewUserStore(pool)
	uid, err := users.Create(ctx, &model.User{
		Username: "bob", PasswordHash: "x", Role: model.RoleDeveloper,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	dss := NewDatasourceStore(pool, testCipher(t))
	dsID, err := dss.Create(ctx, &model.Datasource{
		Name: "ds-in-use", Type: model.TypePostgreSQL, Host: "h", Port: 5432, Username: "u", Password: "e",
	})
	if err != nil {
		t.Fatalf("create ds: %v", err)
	}
	gs := NewGrantStore(pool)
	if _, err := gs.Create(ctx, &model.Grant{
		UserID: uid, DatasourceID: dsID, Scope: "*", Action: "read",
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("create grant: %v", err)
	}

	if err := dss.Delete(ctx, dsID); !errors.Is(err, ErrDatasourceInUse) {
		t.Fatalf("Delete err = %v，want ErrDatasourceInUse（被授权引用时不能裸报外键错）", err)
	}
}

func TestGrantStore_ActiveGrantsExcludesExpired(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()

	users := NewUserStore(pool)
	uid, _ := users.Create(ctx, &model.User{Username: "bob", PasswordHash: "x", Role: model.RoleDeveloper})

	dss := NewDatasourceStore(pool, testCipher(t))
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
	dss := NewDatasourceStore(pool, testCipher(t))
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
