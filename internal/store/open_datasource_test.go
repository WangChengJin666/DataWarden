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
	ds := NewDatasourceStore(p, testCipher(t))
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
	ds := NewDatasourceStore(pool, testCipher(t))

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
	ds := NewDatasourceStore(pool, testCipher(t))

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

// 停用账号不能在 grants/mine 里看到免申请数据源。
//
// 免申请策略经 g 段生效，而 AllRoles 只取 status='active'；AuthMiddleware 只验
// JWT，停用后已签发的 token 在 12 小时内仍然可用。若下拉不过滤账号状态，
// 停用账号会「能选一点就 403」，还会看到数据源名称与库名。
//
// 变异哨兵（已实测，改坏会红）：把 OpenDatasources 里的 EXISTS 子句去掉 → 这条红。
func TestGrantStore_MyDatasources_OpenDatasourceRejectsDisabledUser(t *testing.T) {
	pool, uid, openID, _ := newOpenFixture(t)
	ctx := context.Background()
	gs := NewGrantStore(pool)
	us := NewUserStore(pool)

	items, err := gs.MyDatasources(ctx, uid)
	if err != nil {
		t.Fatalf("my datasources: %v", err)
	}
	if len(items) == 0 {
		t.Fatal("前置条件：active 用户应能看到免申请数据源")
	}

	if err := us.SetStatus(ctx, uid, model.StatusDisabled); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	items, err = gs.MyDatasources(ctx, uid)
	if err != nil {
		t.Fatalf("my datasources after disable: %v", err)
	}
	for _, b := range items {
		if b.ID == openID {
			t.Error("停用账号不应在 grants/mine 里看到免申请数据源（执行侧同样查不了）")
		}
	}
}

// 同一数据源「既开开关、又有生效授权」时，展示必须跟随执行侧：
// 策略层给的是整源（ds:<id>:*:*）且导出放行，下拉若仍按授权子集展示，
// 就会出现「写着只能查 shop，其实哪个库都能查」与「can_export=false 隐藏了
// 导出按钮、后端却放行」。
//
// 变异哨兵（已实测，改坏会红）：把合并分支里的 Scopes / CanExport 归一去掉
// → 这条红。
func TestGrantStore_MyDatasources_OpenOverridesGrantScopeAndExport(t *testing.T) {
	pool, uid, openID, _ := newOpenFixture(t)
	ctx := context.Background()
	gs := NewGrantStore(pool)

	// 一条只覆盖单库、且没批导出的授权。
	if _, err := gs.Create(ctx, &model.Grant{
		UserID: uid, DatasourceID: openID, Scope: "shop", Action: "read",
		CanExport: false, ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("create grant: %v", err)
	}

	items, err := gs.MyDatasources(ctx, uid)
	if err != nil {
		t.Fatalf("my datasources: %v", err)
	}
	var got *model.DatasourceBrief
	for i := range items {
		if items[i].ID == openID {
			got = &items[i]
		}
	}
	if got == nil {
		t.Fatal("数据源必须出现在列表里")
	}
	if !got.Open {
		t.Error("开了开关的数据源必须标注 Open")
	}
	if len(got.Scopes) != 1 || got.Scopes[0].Database != "*" {
		t.Errorf("Scopes 必须归一为「整数据源」，实际 %+v", got.Scopes)
	}
	if !got.CanExport {
		t.Error("CanExport 必须为 true：导出闸门对免申请数据源放行，展示不能更窄")
	}
}

// ListApplyable（申请页列表）也必须带出 open_query：申请页靠它把按钮置灰。
//
// 它与 Get / List 共用 datasourceSelect + scanDatasource，但单独写 SELECT
// 漏掉这一列时，Get / List 的用例都察觉不到，而申请页按钮会一直可点。
func TestDatasourceStore_ListApplyable_CarriesOpenQuery(t *testing.T) {
	pool, _, openID, closedID := newOpenFixture(t)
	ds := NewDatasourceStore(pool, testCipher(t))

	// 申请页只列开放申请的数据源。
	for _, id := range []int64{openID, closedID} {
		d, err := ds.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("get %d: %v", id, err)
		}
		d.ApplyEnabled = true
		if err := ds.Update(context.Background(), d); err != nil {
			t.Fatalf("enable apply %d: %v", id, err)
		}
	}

	items, err := ds.ListApplyable(context.Background())
	if err != nil {
		t.Fatalf("list applyable: %v", err)
	}
	got := map[int64]bool{}
	for _, it := range items {
		got[it.ID] = it.OpenQuery
	}
	if v, ok := got[openID]; !ok || !v {
		t.Errorf("开了开关的数据源必须读回 true，实际 %#v", got[openID])
	}
	if v, ok := got[closedID]; !ok || v {
		t.Errorf("未开开关的数据源必须读回 false，实际 %#v", got[closedID])
	}
}

// 合并后的列表必须按名称排序：授权部分原本就是 ORDER BY d.name，
// 免申请部分不能插到前面把顺序打乱（用户按名字找数据源）。
//
// 变异哨兵（已实测，改坏会红）：去掉合并后的 sort.Slice → 这条红。
func TestGrantStore_MyDatasources_SortedByName(t *testing.T) {
	pool, uid, _, closedID := newOpenFixture(t)
	ctx := context.Background()
	gs := NewGrantStore(pool)

	// 让未开开关的那个也出现（靠授权），否则列表只有一个元素、排序无从断言。
	if _, err := gs.Create(ctx, &model.Grant{
		UserID: uid, DatasourceID: closedID, Scope: "*", Action: "read",
		CanExport: false, ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("create grant: %v", err)
	}
	// 再加一个**名字更小**的免申请数据源：合并是「授权部分在前、免申请部分
	// 追加在后」，若两段各自有序而拼接后恰好仍有序，去掉 sort.Slice 根本测不出来
	// （实测踩过：只有 pg-open / pg-closed 时这条变异仍绿）。
	dds := NewDatasourceStore(pool, testCipher(t))
	if _, err := dds.Create(ctx, &model.Datasource{
		Name: "aaa-open", Type: model.TypePostgreSQL, Host: "127.0.0.1", Port: 5432,
		Database: "shop", Username: "ro", Password: "pw", OpenQuery: true,
	}); err != nil {
		t.Fatalf("create aaa-open: %v", err)
	}

	items, err := gs.MyDatasources(ctx, uid)
	if err != nil {
		t.Fatalf("my datasources: %v", err)
	}
	if len(items) < 2 {
		t.Fatalf("前置条件：至少两个数据源，实际 %d 个", len(items))
	}
	for i := 1; i < len(items); i++ {
		if items[i-1].Name > items[i].Name {
			t.Errorf("列表必须按名称升序：%q 出现在 %q 之前", items[i-1].Name, items[i].Name)
		}
	}
}

// 免申请的口径是「active 的 developer」，不是「任何登录用户」。
//
// 免申请策略发给 developer 角色并靠 g 段生效，而 AllRoles 只取 status='active'
// 的用户、按其角色绑定。所以一个 active 的 dba 用户拿不到这条策略（他靠内置
// ds:*:*:*，走的是 AllDatasources 而不是 grants/mine），这里必须同样不放行，
// 否则下拉与导出都会比执行侧宽。
//
// 变异哨兵（已实测，改坏会红）：把 OpenDatasources / openDatasourceForActiveUser
// 里的 `u.role = $N` 条件删掉 → 这条红。
func TestGrantStore_OpenDatasourceRejectsNonDeveloperRole(t *testing.T) {
	pool, _, openID, _ := newOpenFixture(t)
	ctx := context.Background()
	gs := NewGrantStore(pool)
	us := NewUserStore(pool)

	dbaID := newUser(t, us, "open-dba", model.RoleDBA)

	items, err := gs.MyDatasources(ctx, dbaID)
	if err != nil {
		t.Fatalf("my datasources: %v", err)
	}
	for _, b := range items {
		if b.ID == openID {
			t.Error("非 developer 角色不应在 grants/mine 里看到免申请数据源（该接口只服务开发者）")
		}
	}

	ok, err := gs.CanExportDatabase(ctx, dbaID, openID, "shop")
	if err != nil {
		t.Fatalf("can export: %v", err)
	}
	if ok {
		t.Error("非 developer 角色不应凭免申请开关导出（管理角色走自己的全量路径）")
	}
}
