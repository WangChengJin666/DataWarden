package store

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// newOpenFixture 建一个开发者与两个数据源：一个开了「免申请查询」，一个没开。
func newOpenFixture(t *testing.T) (pool *pgxpool.Pool, uid, openID, closedID int64) {
	t.Helper()
	p := setupPool(t)
	us := NewUserStore(p)
	ds := NewDatasourceStore(p)
	ctx := context.Background()

	uid = newUser(t, us, "open-dev", model.RoleDeveloper)

	mk := func(name string, open bool) int64 {
		id, err := ds.Create(ctx, &model.Datasource{
			Name: name, Type: model.TypePostgreSQL, Host: "127.0.0.1", Port: 5432,
			Database: "shop", Username: "ro", Password: "pw", OpenQuery: open,
		})
		if err != nil {
			t.Fatalf("create datasource %s: %v", name, err)
		}
		return id
	}
	openID = mk("pg-open", true)
	closedID = mk("pg-closed", false)
	return p, uid, openID, closedID
}

// 开关必须真的落库、能读回、且能被 Update 改掉。
//
// 变异哨兵：Create / Update / datasourceSelect+scan 三处任意一处漏掉
// open_query，这条都会红（读回 false）。
func TestDatasourceStore_OpenQueryRoundTrip(t *testing.T) {
	pool, _, openID, closedID := newOpenFixture(t)
	ctx := context.Background()
	ds := NewDatasourceStore(pool)

	got, err := ds.Get(ctx, openID)
	if err != nil {
		t.Fatalf("get open: %v", err)
	}
	if !got.OpenQuery {
		t.Error("Create 写入的 open_query=true 应能读回")
	}
	closed, err := ds.Get(ctx, closedID)
	if err != nil {
		t.Fatalf("get closed: %v", err)
	}
	if closed.OpenQuery {
		t.Error("未开启的数据源必须读回 false")
	}

	// 关掉开关后必须立刻读回 false（Update 那一列写错的话这里会红）。
	got.OpenQuery = false
	if err := ds.Update(ctx, got); err != nil {
		t.Fatalf("update: %v", err)
	}
	after, err := ds.Get(ctx, openID)
	if err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if after.OpenQuery {
		t.Error("Update 关掉开关后必须读回 false")
	}

	// 列表接口同样要带出这一列。
	items, err := ds.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, it := range items {
		if it.ID == openID && it.OpenQuery {
			t.Error("List 不应把已关闭的数据源报成开启")
		}
	}
}

// OpenDatasourceIDs 只返回开了开关的数据源。
func TestDatasourceStore_OpenDatasourceIDs(t *testing.T) {
	pool, _, openID, closedID := newOpenFixture(t)
	ds := NewDatasourceStore(pool)

	ids, err := ds.OpenDatasourceIDs(context.Background())
	if err != nil {
		t.Fatalf("open ids: %v", err)
	}
	found := map[int64]bool{}
	for _, id := range ids {
		found[id] = true
	}
	if !found[openID] {
		t.Error("开了开关的数据源应在列表里")
	}
	if found[closedID] {
		t.Error("没开开关的数据源不应在列表里")
	}
}

// 免申请数据源必须出现在开发者的下拉里（没有任何 grant_record），
// 且标注 Open、范围为「整数据源」、可导出。
//
// 与执行侧必须同口径：策略层已放行，下拉里看不到就等于「平台坏了」。
//
// 变异哨兵：把 MyDatasources 里的合并去掉 → open 那条断言红。
func TestGrantStore_MyDatasources_IncludesOpenDatasource(t *testing.T) {
	pool, uid, openID, closedID := newOpenFixture(t)
	ctx := context.Background()
	gs := NewGrantStore(pool)

	// 给未开放的数据源一条真实授权，证明两者能共存且各自标注正确。
	if _, err := gs.Create(ctx, &model.Grant{
		UserID: uid, DatasourceID: closedID, Scope: "*", Action: "read",
		CanExport: false, ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("create grant: %v", err)
	}

	items, err := gs.MyDatasources(ctx, uid)
	if err != nil {
		t.Fatalf("my datasources: %v", err)
	}
	byID := map[int64]model.DatasourceBrief{}
	for _, b := range items {
		byID[b.ID] = b
	}

	open, ok := byID[openID]
	if !ok {
		t.Fatal("免申请数据源必须出现在 grants/mine 里")
	}
	if !open.Open {
		t.Error("免申请数据源必须标注 Open")
	}
	if !open.CanExport {
		t.Error("免申请开关覆盖导出：CanExport 应为 true")
	}
	if len(open.Scopes) != 1 || open.Scopes[0].Database != "*" {
		t.Errorf("Scopes 应为「整数据源」一档，实际 %+v", open.Scopes)
	}

	closed, ok := byID[closedID]
	if !ok {
		t.Fatal("有授权的数据源必须出现在列表里")
	}
	if closed.Open {
		t.Error("未开开关的数据源不应标注 Open")
	}
	if closed.CanExport {
		t.Error("授权没批导出时 CanExport 必须为 false（展示层口径不能被免申请逻辑污染）")
	}
}

// 免申请数据源在**没有任何授权**时也允许导出；未开开关的仍然拒绝。
//
// 变异哨兵：把 CanExportDatabase 里的 open 分支删掉 → 第一条断言红；
// 把空库名的 fail-closed 提前到 open 分支之前删掉 → 空库名用例红。
func TestGrantStore_CanExportDatabase_OpenDatasource(t *testing.T) {
	pool, uid, openID, closedID := newOpenFixture(t)
	ctx := context.Background()
	gs := NewGrantStore(pool)

	ok, err := gs.CanExportDatabase(ctx, uid, openID, "shop")
	if err != nil {
		t.Fatalf("can export open: %v", err)
	}
	if !ok {
		t.Error("免申请数据源应允许导出（开关语义等同整源授权）")
	}

	ok, err = gs.CanExportDatabase(ctx, uid, closedID, "shop")
	if err != nil {
		t.Fatalf("can export closed: %v", err)
	}
	if ok {
		t.Error("未开开关且无授权的数据源必须拒绝导出")
	}

	// 空库名仍然 fail-closed：免申请不能成为绕过「先选库」的入口。
	ok, err = gs.CanExportDatabase(ctx, uid, openID, "  ")
	if err != nil {
		t.Fatalf("can export empty db: %v", err)
	}
	if ok {
		t.Error("库名为空时必须拒绝，即使数据源开了免申请")
	}
}

// 停用账号不能靠免申请开关导出。
//
// 查询侧的口径：免申请策略经 g 段生效，而 AllRoles 只取 status='active'，
// 停用账号查不了。导出侧若只判 open_query，就会出现「查不了却能导出」
// ——停用后已签发的 token 在 12 小时内仍然可用，这是真实可达路径。
//
// 变异哨兵：把 openDatasourceForActiveUser 里的 EXISTS 子句去掉 → 这条红。
func TestGrantStore_CanExportDatabase_OpenDatasourceRejectsDisabledUser(t *testing.T) {
	pool, uid, openID, _ := newOpenFixture(t)
	ctx := context.Background()
	gs := NewGrantStore(pool)
	us := NewUserStore(pool)

	ok, err := gs.CanExportDatabase(ctx, uid, openID, "shop")
	if err != nil || !ok {
		t.Fatalf("前置条件：active 用户应可导出，got (%v, %v)", ok, err)
	}

	if err := us.SetStatus(ctx, uid, model.StatusDisabled); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	ok, err = gs.CanExportDatabase(ctx, uid, openID, "shop")
	if err != nil {
		t.Fatalf("can export after disable: %v", err)
	}
	if ok {
		t.Error("停用账号不能凭免申请开关导出（查询侧同样查不了）")
	}
}

// 数据源不存在时，导出判定必须回 false 且不报错（不是故障）。
func TestGrantStore_CanExportDatabase_UnknownDatasource(t *testing.T) {
	pool, uid, _, _ := newOpenFixture(t)
	gs := NewGrantStore(pool)

	ok, err := gs.CanExportDatabase(context.Background(), uid, 987654321, "shop")
	if err != nil {
		t.Fatalf("不存在的数据源不应报错：%v", err)
	}
	if ok {
		t.Error("不存在的数据源必须拒绝导出")
	}
}
