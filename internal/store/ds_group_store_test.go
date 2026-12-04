package store

import (
	"context"
	"errors"
	"testing"

	"github.com/opensourceprj/datawarden/internal/model"
)

func TestDSGroupStore_CreateListUpdateDelete(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDSGroupStore(pool)
	cleanupEnvsAndGroups(t, pool)

	id, err := s.Create(ctx, &model.DSGroup{Name: "shop", Description: "商城"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	items, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 || items[0].Name != "shop" || items[0].DatasourceCount != 0 {
		t.Fatalf("list = %+v", items)
	}
	if items[0].Types == nil {
		t.Error("Types should be empty non-nil, got nil")
	}

	if err := s.Update(ctx, id, "shop-v2", "改过"); err != nil {
		t.Fatalf("update: %v", err)
	}
	items, _ = s.List(ctx)
	if items[0].Name != "shop-v2" || items[0].Description != "改过" {
		t.Fatalf("update not applied: %+v", items[0])
	}

	if err := s.Delete(ctx, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	items, _ = s.List(ctx)
	if len(items) != 0 {
		t.Fatalf("group should be gone, got %+v", items)
	}
}

func TestDSGroupStore_DuplicateNameRejected(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDSGroupStore(pool)
	cleanupEnvsAndGroups(t, pool)

	if _, err := s.Create(ctx, &model.DSGroup{Name: "crm"}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	if _, err := s.Create(ctx, &model.DSGroup{Name: "crm"}); !errors.Is(err, ErrDSGroupNameTaken) {
		t.Fatalf("err = %v, want ErrDSGroupNameTaken", err)
	}
}

// 组被数据源引用时不能删：删了那些数据源 group_id 会被置空（外键 SET NULL），
// 流转弹窗里它们就悄悄从配对里消失，而没人会收到任何提示。
func TestDSGroupStore_InUseRejected(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDSGroupStore(pool)
	ds := NewDatasourceStore(pool)
	cleanupEnvsAndGroups(t, pool)

	gid, err := s.Create(ctx, &model.DSGroup{Name: "order"})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	// 不用 ds.Create 传 GroupID：「带 group_id 建数据源」是数据源接口那一环的职责，
	// 本测试只验证「组被引用就不能删」，所以建行后直接 UPDATE 挂上。
	dsID, err := ds.Create(ctx, &model.Datasource{
		Name: "order-test", Type: model.TypeMySQL, Host: "h", Port: 3306,
	})
	if err != nil {
		t.Fatalf("create datasource: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE datasource SET group_id = $1 WHERE id = $2`, gid, dsID); err != nil {
		t.Fatalf("attach group: %v", err)
	}

	if err := s.Delete(ctx, gid); !errors.Is(err, ErrDSGroupInUse) {
		t.Fatalf("delete in-use group: err = %v, want ErrDSGroupInUse", err)
	}

	items, _ := s.List(ctx)
	if len(items) != 1 || items[0].DatasourceCount != 1 {
		t.Fatalf("datasource_count not reported: %+v", items)
	}
	if len(items[0].Types) != 1 || items[0].Types[0] != model.TypeMySQL {
		t.Fatalf("types = %+v, want [mysql]", items[0].Types)
	}
}

// 组内类型必须一致：这是跨环境流转的前提，也是本功能唯一一条硬约束。
func TestCheckGroupType(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	gs := NewDSGroupStore(pool)
	ds := NewDatasourceStore(pool)
	cleanupEnvsAndGroups(t, pool)

	gid, err := gs.Create(ctx, &model.DSGroup{Name: "app"})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	first, err := ds.Create(ctx, &model.Datasource{
		Name: "app-mysql", Type: model.TypeMySQL, Host: "h", Port: 3306,
	})
	if err != nil {
		t.Fatalf("create first datasource: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE datasource SET group_id = $1 WHERE id = $2`, gid, first); err != nil {
		t.Fatalf("attach group: %v", err)
	}

	// 同类型：通过
	if err := ds.CheckGroupType(ctx, &gid, model.TypeMySQL, 0); err != nil {
		t.Errorf("same type should pass, got %v", err)
	}
	// 不同类型：拒绝
	if err := ds.CheckGroupType(ctx, &gid, model.TypePostgreSQL, 0); !errors.Is(err, ErrDSGroupType) {
		t.Errorf("diff type: err = %v, want ErrDSGroupType", err)
	}
	// 更新自己时排除自己：把已有那条改描述，不能因为「组里已有 mysql」而失败
	if err := ds.CheckGroupType(ctx, &gid, model.TypeMySQL, first); err != nil {
		t.Errorf("update self should pass, got %v", err)
	}
	// 未进组（nil）：直接通过
	if err := ds.CheckGroupType(ctx, nil, model.TypeRedis, 0); err != nil {
		t.Errorf("nil group should pass, got %v", err)
	}
}
