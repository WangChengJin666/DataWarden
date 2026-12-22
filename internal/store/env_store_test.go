package store

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// cleanupEnvs 清空环境表与流转记录，供测试自行调用。
//
// 传池而不是自己开：多个测试文件都要清这两张表，各开一个池会让
// TEST_DATABASE_URL 的连接数随用例数线性增长，跑全量时容易打满。
// 更重要的一点是——自己开池再 Close，会把调用者正在用的池关掉。
//
// 顺序不能变：datasource 先把引用置空，否则删环境会被外键挡住；
// change_ticket_promotion 必须在 change_ticket 之前删（setupPool 里有那一半）。
func cleanupEnvs(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		"UPDATE datasource SET env_id = NULL",
		"DELETE FROM change_ticket_promotion",
		"DELETE FROM datasource_env WHERE builtin = false",
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("clean fixture (%s): %v", stmt, err)
		}
	}
}

func TestEnvStore_CreateListUpdateDelete(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewEnvStore(pool)
	cleanupEnvs(t, pool)

	id, err := s.Create(ctx, &model.DatasourceEnv{Name: "测试", Sort: 10})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	items, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	// 未分类（sort=0）排前面
	if len(items) != 2 || items[0].Name != "未分类" || items[1].Name != "测试" {
		t.Fatalf("list = %+v", items)
	}

	if err := s.Update(ctx, id, "QA", 20); err != nil {
		t.Fatalf("update: %v", err)
	}
	items, _ = s.List(ctx)
	if items[1].Name != "QA" || items[1].Sort != 20 {
		t.Fatalf("update not applied: %+v", items[1])
	}

	if err := s.Delete(ctx, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	items, _ = s.List(ctx)
	if len(items) != 1 {
		t.Fatalf("env should be gone, got %+v", items)
	}
}

func TestEnvStore_DuplicateNameRejected(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewEnvStore(pool)
	cleanupEnvs(t, pool)

	if _, err := s.Create(ctx, &model.DatasourceEnv{Name: "生产", Sort: 30}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	_, err := s.Create(ctx, &model.DatasourceEnv{Name: "生产", Sort: 40})
	if !errors.Is(err, ErrEnvNameTaken) {
		t.Fatalf("err = %v, want ErrEnvNameTaken", err)
	}
}

// 内置行（未分类）既不能改名也不能删：它是对存量数据的兜底承诺，不是用户资产。
func TestEnvStore_BuiltinProtected(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewEnvStore(pool)
	cleanupEnvs(t, pool)

	items, _ := s.List(ctx)
	if len(items) == 0 || !items[0].Builtin {
		t.Fatalf("builtin env missing: %+v", items)
	}
	id := items[0].ID

	if err := s.Update(ctx, id, "改名试试", 1); !errors.Is(err, ErrEnvBuiltin) {
		t.Errorf("update builtin: err = %v, want ErrEnvBuiltin", err)
	}
	if err := s.Delete(ctx, id); !errors.Is(err, ErrEnvBuiltin) {
		t.Errorf("delete builtin: err = %v, want ErrEnvBuiltin", err)
	}
}

// 有数据源在用的环境不能删：删了它们会变成「没有环境」，
// 而迁移里那条回填 UPDATE 会在下次重启时把它们塞回未分类——
// 用户看到的是「我删了环境，数据源跑到未分类去了」。
func TestEnvStore_InUseRejected(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewEnvStore(pool)
	ds := NewDatasourceStore(pool, testCipher(t))
	cleanupEnvs(t, pool)

	envID, err := s.Create(ctx, &model.DatasourceEnv{Name: "预发", Sort: 20})
	if err != nil {
		t.Fatalf("create env: %v", err)
	}
	// 这里刻意不依赖 DatasourceStore.Create 会不会写 env_id（那是数据源接口那一环的
	// 职责）：本测试只验证「被引用就不能删」，
	// 所以直接建一行再把 env_id 挂上去。用 Create 的话，它此刻还不认识 EnvID，
	// 建出来的行 env_id 是 NULL，删除会「成功」——测试会以一种看似正确的原因失败。
	dsID, err := ds.Create(ctx, &model.Datasource{
		Name: "shop-pre", Type: model.TypeMySQL, Host: "h", Port: 3306,
	})
	if err != nil {
		t.Fatalf("create datasource: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE datasource SET env_id = $1 WHERE id = $2`, envID, dsID); err != nil {
		t.Fatalf("attach env: %v", err)
	}

	if err := s.Delete(ctx, envID); !errors.Is(err, ErrEnvInUse) {
		t.Fatalf("delete in-use env: err = %v, want ErrEnvInUse", err)
	}

	items, _ := s.List(ctx)
	var found bool
	for _, it := range items {
		if it.ID == envID && it.DatasourceCount == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("datasource_count not reported: %+v", items)
	}
}

// 删环境时撞上外键，也必须翻译成 ErrEnvInUse，不能裸报 23503。
//
// 上一条（InUseRejected）走的是 count>0 的**预检**分支，根本到不了 DELETE；
// 本用例专门打 count→DELETE 之间那个竞态窗口：count 那一刻确实没有数据源
// 引用，删之前被别的会话挂了上去，于是只有外键能拦住。
//
// 为什么用「流转记录」而不是「数据源」来制造这个窗口：count 只统计
// datasource（`SELECT count(*) FROM datasource WHERE env_id = $1`），
// 从不看 change_ticket_promotion；而 promotion 的 from_env_id/to_env_id
// 同样 REFERENCES datasource_env(id)（迁移 0025）。所以只要有一条流转记录
// 指着本环境，count 就是 0、DELETE 却撞外键——这个窗口**不需要并发**就能
// 稳定复现，是这条翻译分支最可靠的入口。
//
// 译与不译的用户差别：不译是一条 500 加原始
// `violates foreign key constraint "change_ticket_promotion_from_env_id_fkey"`，
// 用户读不出「还有东西在引用它」；译了才是可以照着做的处置提示。
//
// 变异哨兵：删掉 env_store.go Delete 里的 isForeignKeyViolation 分支，本条红（实测）。
func TestEnvStore_DeleteForeignKeyRaceTranslated(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewEnvStore(pool)
	cleanupEnvs(t, pool)

	envID, err := s.Create(ctx, &model.DatasourceEnv{Name: "竞态环境", Sort: 50})
	if err != nil {
		t.Fatalf("create env: %v", err)
	}

	// 流转记录需要两张真工单：source/target 都是 NOT NULL 外键。
	users := NewUserStore(pool)
	uid, err := users.Create(ctx, &model.User{
		Username: "envrace", PasswordHash: "x", Role: model.RoleDBA,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	dss := NewDatasourceStore(pool, testCipher(t))
	dsID, err := dss.Create(ctx, &model.Datasource{
		Name: "ds-envrace", Type: model.TypeMySQL, Host: "h", Port: 3306,
	})
	if err != nil {
		t.Fatalf("create datasource: %v", err)
	}
	// 直接建两张最小可用的工单行，不经过 submit 流程：
	// 本用例的命题只是「promotion 的外键会挡住删环境」。
	// 注意 0015 之后 change_ticket 是**父单**表，语句与回滚语句在
	// change_ticket_item，所以这里没有 rollback_sql 列可填。
	var srcID, dstID int64
	for i, dst := range []*int64{&srcID, &dstID} {
		title := "env-race-a"
		if i == 1 {
			title = "env-race-b"
		}
		if err := pool.QueryRow(ctx,
			`INSERT INTO change_ticket
			   (user_id, datasource_id, database, title, sql_text)
			 VALUES ($1, $2, 'shop', $3, 'UPDATE t SET a=1 WHERE id=1')
			 RETURNING id`,
			uid, dsID, title,
		).Scan(dst); err != nil {
			t.Fatalf("create ticket %d: %v", i, err)
		}
	}

	// from_env_id 指向待删环境，to_env_id 留空（NULL 不参与外键检查）。
	if _, err := pool.Exec(ctx,
		`INSERT INTO change_ticket_promotion
		   (source_ticket_id, target_ticket_id, from_env_id, promoted_by)
		 VALUES ($1, $2, $3, $4)`,
		srcID, dstID, envID, uid,
	); err != nil {
		t.Fatalf("create promotion: %v", err)
	}

	// 前提确认：count 分支看不到这条引用，否则本用例测的就是预检而不是翻译。
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM datasource WHERE env_id = $1`, envID).Scan(&n); err != nil {
		t.Fatalf("count datasources: %v", err)
	}
	if n != 0 {
		t.Fatalf("夹具不合格：count = %d，want 0（必须只有流转记录在引用，才能走到 DELETE）", n)
	}

	if err := s.Delete(ctx, envID); !errors.Is(err, ErrEnvInUse) {
		t.Fatalf("delete env referenced by promotion: err = %v，want ErrEnvInUse"+
			"（外键冲突必须翻译成业务拒绝，不能裸报 23503）", err)
	}

	// 环境必须还在：翻译成 ErrEnvInUse 的同时绝不能真删掉。
	if _, err := s.Get(ctx, envID); err != nil {
		t.Fatalf("环境被删掉了（翻译不该影响事务结果）: %v", err)
	}
}
