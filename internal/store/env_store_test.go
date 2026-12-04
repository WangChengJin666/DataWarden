package store

import (
	"context"
	"errors"
	"testing"

	"github.com/opensourceprj/datawarden/internal/model"
)

// cleanupEnvsAndGroups 清空环境与实例组表。
//
// 必须在 datasource 清空之后：datasource.env_id / group_id 是外键引用，
// 先删环境会因为「仍有数据源引用」而失败——而 setupPool 只清业务表。
// 内置「未分类」行删掉后由下一次 db.Migrate 重新种回来（setupPool 里会调）。
func cleanupEnvsAndGroups(t *testing.T) {
	t.Helper()
	pool := setupPool(t)
	ctx := context.Background()
	for _, stmt := range []string{
		"UPDATE datasource SET env_id = NULL, group_id = NULL",
		"DELETE FROM change_ticket_promotion",
		"DELETE FROM datasource_env WHERE builtin = false",
		"DELETE FROM ds_group",
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("clean fixture (%s): %v", stmt, err)
		}
	}
	pool.Close()
}

func TestEnvStore_CreateListUpdateDelete(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewEnvStore(pool)
	cleanupEnvsAndGroups(t)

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
	cleanupEnvsAndGroups(t)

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
	cleanupEnvsAndGroups(t)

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
	ds := NewDatasourceStore(pool)
	cleanupEnvsAndGroups(t)

	envID, err := s.Create(ctx, &model.DatasourceEnv{Name: "预发", Sort: 20})
	if err != nil {
		t.Fatalf("create env: %v", err)
	}
	// 这里刻意不依赖 DatasourceStore.Create 会不会写 env_id（那是数据源接口那一环的
	// 职责，见「数据源接口接受 env_id / group_id」）：本测试只验证「被引用就不能删」，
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
