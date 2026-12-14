package store

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
)

// 建号时写进去的姓名必须读得回来（Get 与 List 两条路径都要覆盖：
// 它们各自拼 SQL，漏改一处就是「页面上没有姓名」而接口看着正常）。
//
// 变异哨兵：把 Create 的 INSERT 里去掉 display_name，或 userSelect / scanUserView
// 漏掉这一列 → 本用例红。
func TestUserStore_DisplayNameRoundTrip(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	us := NewUserStore(pool)

	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	hash, err := auth.HashPassword("P@ssw0rd!")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	uid, err := us.Create(ctx, &model.User{
		Username: "dn-" + uniq, DisplayName: "张三", PasswordHash: hash,
		Role: model.RoleDeveloper, Status: model.StatusActive,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := us.Get(ctx, uid)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.DisplayName != "张三" {
		t.Errorf("Get display_name = %q, want 张三", got.DisplayName)
	}

	items, err := us.List(ctx, UserFilter{Keyword: "dn-" + uniq})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("list returned %d rows, want 1", len(items))
	}
	if items[0].DisplayName != "张三" {
		t.Errorf("List display_name = %q, want 张三", items[0].DisplayName)
	}
}

// 关键字搜索必须也能按姓名命中：列表页的搜索框是超管找人的主要入口，
// 而钉钉建出来的账号 username 是手机号，只搜用户名等于没法找。
//
// 变异哨兵：把 List 的 Keyword 条件里去掉 u.display_name ILIKE → 本用例红。
func TestUserStore_ListKeywordMatchesDisplayName(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	us := NewUserStore(pool)

	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	name := "王五" + uniq
	hash, _ := auth.HashPassword("P@ssw0rd!")
	if _, err := us.Create(ctx, &model.User{
		Username: "kw-" + uniq, DisplayName: name, PasswordHash: hash,
		Role: model.RoleDeveloper, Status: model.StatusActive,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	items, err := us.List(ctx, UserFilter{Keyword: name})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 || items[0].DisplayName != name {
		t.Fatalf("按姓名搜不到人：got %d rows", len(items))
	}
}

// UpdateProfile 改姓名；传空串表示清空（与邮箱同一口径：整体替换）。
//
// 变异哨兵：把 UPDATE 里的 display_name = $1 去掉 → 姓名原样保留，断言红。
func TestUserStore_UpdateProfileSetsAndClearsDisplayName(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	us := NewUserStore(pool)

	uid := newUser(t, us, "dnupd-"+strconv.FormatInt(time.Now().UnixNano(), 36), model.RoleDeveloper)

	if err := us.UpdateProfile(ctx, uid, "a@b.c", model.RoleDeveloper, nil, "李四"); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, _ := us.Get(ctx, uid)
	if got.DisplayName != "李四" {
		t.Fatalf("display_name = %q, want 李四", got.DisplayName)
	}

	if err := us.UpdateProfile(ctx, uid, "a@b.c", model.RoleDeveloper, nil, ""); err != nil {
		t.Fatalf("clear: %v", err)
	}
	got, _ = us.Get(ctx, uid)
	if got.DisplayName != "" {
		t.Fatalf("display_name = %q, want 空（传空串即清空）", got.DisplayName)
	}
}
