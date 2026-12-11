package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
)

// newDingTalkFixture 返回一个干净的 store 与一个「与钉钉无关的老密码账号」。
func newDingTalkFixture(t *testing.T) (*DingTalkLoginStore, *UserStore) {
	t.Helper()
	pool := setupPool(t)
	return NewDingTalkLoginStore(pool), NewUserStore(pool)
}

func mustCreateUser(t *testing.T, us *UserStore, username, role string) int64 {
	t.Helper()
	hash, err := auth.HashPassword("P@ssw0rd!")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	id, err := us.Create(context.Background(), &model.User{
		Username:     username,
		PasswordHash: hash,
		Role:         model.Role(role),
		Status:       model.StatusActive,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return id
}

// TestDingTalkResolveLogin_CreatesAccount 守住自动建号的三个事实：
// 用户名 = 手机号、角色 developer、密码是哨兵（不能密码登录）。
//
// 变异哨兵：把哨兵换成空串或真哈希，下面 PasswordSet 断言会红。
func TestDingTalkResolveLogin_CreatesAccount(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	res, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-1", Mobile: "13800000001", Name: "张三",
	})
	if err != nil {
		t.Fatalf("ResolveLogin: %v", err)
	}
	if !res.Created || res.Bound {
		t.Fatalf("应为新建账号，实际 %+v", res)
	}
	if res.Username != "13800000001" {
		t.Errorf("username = %q, want 手机号", res.Username)
	}
	if res.Role != string(model.RoleDeveloper) {
		t.Errorf("role = %q, want developer", res.Role)
	}
	if res.PasswordSet {
		t.Error("新建账号不应有密码")
	}
}

// TestDingTalkResolveLogin_SecondLoginHitsExisting 守住「同一 unionId 再扫一次
// 不会建出第二个账号」。
//
// 变异哨兵：把分支 1 的查询删掉，第二次会走到分支 3 并撞唯一索引。
func TestDingTalkResolveLogin_SecondLoginHitsExisting(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	id := model.DingTalkIdentity{UnionID: "union-1", Mobile: "13800000001"}
	first, err := s.ResolveLogin(context.Background(), id)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := s.ResolveLogin(context.Background(), id)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.UserID != first.UserID || second.Created || second.Bound {
		t.Fatalf("第二次登录应命中同一账号且不新建，实际 %+v", second)
	}
}

// TestDingTalkResolveLogin_BindsExistingPasswordAccount 守住「手机号命中未绑定的
// 老账号时绑定它，而不是新建一个」。
//
// 变异哨兵：把分支 2 改成直接建号，断言 UserID 会红。
func TestDingTalkResolveLogin_BindsExistingPasswordAccount(t *testing.T) {
	s, us := newDingTalkFixture(t)
	existing := mustCreateUser(t, us, "13800000002", "dba")

	res, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-2", Mobile: "13800000002",
	})
	if err != nil {
		t.Fatalf("ResolveLogin: %v", err)
	}
	if res.UserID != existing {
		t.Fatalf("应绑定到已有账号 %d，实际 %d", existing, res.UserID)
	}
	if !res.Bound || res.Created {
		t.Fatalf("应为绑定而非新建，实际 %+v", res)
	}
	if res.Role != "dba" {
		t.Errorf("绑定不应改角色，实际 %q", res.Role)
	}
	if !res.PasswordSet {
		t.Error("已有密码的账号绑定后 PasswordSet 应为 true")
	}
}

// TestDingTalkResolveLogin_RejectsMobileBoundToOther 守住号码二次放号。
//
// 变异哨兵：去掉「已绑定其他 unionId 就拒绝」的判断，账号会被新主人继承。
func TestDingTalkResolveLogin_RejectsMobileBoundToOther(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	if _, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-old", Mobile: "13800000003",
	}); err != nil {
		t.Fatalf("first: %v", err)
	}

	_, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-new", Mobile: "13800000003",
	})
	if !errors.Is(err, model.ErrDingTalkMobileBoundToOther) {
		t.Fatalf("want ErrDingTalkMobileBoundToOther, got %v", err)
	}
}

// TestDingTalkResolveLogin_RejectsEmptyMobile 守住「不造无名账号」。
func TestDingTalkResolveLogin_RejectsEmptyMobile(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	_, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{UnionID: "union-4"})
	if !errors.Is(err, model.ErrDingTalkMobileRequired) {
		t.Fatalf("want ErrDingTalkMobileRequired, got %v", err)
	}
}

// TestDingTalkResolveLogin_InactiveAccount 守住停用账号不能靠扫码复活。
//
// 变异哨兵：去掉状态判断，被停用的人扫一次码就能查生产库。
func TestDingTalkResolveLogin_InactiveAccount(t *testing.T) {
	s, us := newDingTalkFixture(t)
	uid := mustCreateUser(t, us, "13800000005", "developer")
	if _, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-5", Mobile: "13800000005",
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := us.SetStatus(context.Background(), uid, model.StatusDisabled); err != nil {
		t.Fatalf("disable: %v", err)
	}

	_, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-5", Mobile: "13800000005",
	})
	if !errors.Is(err, model.ErrLoginAccountInactive) {
		t.Fatalf("want ErrLoginAccountInactive, got %v", err)
	}
}

// TestDingTalkState_OneTime 守住 state 只能消费一次。
//
// 变异哨兵：把 ConsumeState 改成 SELECT 存在性判断，同一个 state 就能被无限复用。
func TestDingTalkState_OneTime(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	state, err := s.NewState(context.Background())
	if err != nil {
		t.Fatalf("NewState: %v", err)
	}
	if err := s.ConsumeState(context.Background(), state); err != nil {
		t.Fatalf("first consume: %v", err)
	}
	if err := s.ConsumeState(context.Background(), state); !errors.Is(err, model.ErrOAuthStateInvalid) {
		t.Fatalf("第二次消费必须失败，实际 %v", err)
	}
	if err := s.ConsumeState(context.Background(), "never-existed"); !errors.Is(err, model.ErrOAuthStateInvalid) {
		t.Fatalf("不存在的 state 必须失败，实际 %v", err)
	}
}

// TestDingTalkBoundActiveUsers_ExcludesUnbound 守住同步任务不会误伤老账号。
//
// 变异哨兵：去掉 `dingtalk_unionid IS NOT NULL`，所有老密码账号都会出现在
// 名单里，同步一次就把他们全部停用。
func TestDingTalkBoundActiveUsers_ExcludesUnbound(t *testing.T) {
	s, us := newDingTalkFixture(t)
	mustCreateUser(t, us, "legacy-user", "developer")
	if _, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-6", Mobile: "13800000006",
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	bound, err := s.BoundActiveUsers(context.Background())
	if err != nil {
		t.Fatalf("BoundActiveUsers: %v", err)
	}
	if len(bound) != 1 || bound[0].UnionID != "union-6" {
		t.Fatalf("应只包含已绑定的账号，实际 %+v", bound)
	}
}

// TestDingTalkDisableByUnionID 守住「只停用、不删除、只改 active」。
func TestDingTalkDisableByUnionID(t *testing.T) {
	s, us := newDingTalkFixture(t)
	uid := mustCreateUser(t, us, "13800000007", "developer")
	if _, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-7", Mobile: "13800000007",
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}

	changed, err := s.DisableByUnionID(context.Background(), "union-7")
	if err != nil || !changed {
		t.Fatalf("disable: changed=%v err=%v", changed, err)
	}
	u, err := us.Get(context.Background(), uid)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if u.Status != model.StatusDisabled {
		t.Fatalf("status = %q, want disabled", u.Status)
	}
	if u.Username != "13800000007" {
		t.Fatalf("停用不应改写用户名，实际 %q", u.Username)
	}

	// 已停用后再调一次不应再报「改成功」，避免同步任务重复写审计。
	changed, err = s.DisableByUnionID(context.Background(), "union-7")
	if err != nil || changed {
		t.Fatalf("重复停用应返回 false，实际 changed=%v err=%v", changed, err)
	}
}

// TestDingTalkSetInitialPassword_OnlyOnce 守住首次设密码是一次性入口。
//
// 变异哨兵：去掉 WHERE 里的哨兵条件，任何人拿到 JWT 就能覆盖别人的密码。
func TestDingTalkSetInitialPassword_OnlyOnce(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	res, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-8", Mobile: "13800000008",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	hash, err := auth.HashPassword("NewP@ssw0rd!")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	ok, err := s.SetInitialPassword(context.Background(), res.UserID, hash)
	if err != nil || !ok {
		t.Fatalf("首次设置应成功：ok=%v err=%v", ok, err)
	}

	other, err := auth.HashPassword("AttackerP@ss1")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	ok, err = s.SetInitialPassword(context.Background(), res.UserID, other)
	if err != nil || ok {
		t.Fatalf("已有密码的账号不能再走首次设置：ok=%v err=%v", ok, err)
	}
}

// TestDingTalkSettings_EmptyCredentialMeansKeep 守住「留空 = 不修改」。
//
// 变异哨兵：把 CASE WHEN 去掉，管理员只改回调地址就会把凭据抹掉。
func TestDingTalkSettings_EmptyCredentialMeansKeep(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()

	if err := s.UpdateSettings(ctx, &model.DingTalkLoginSettings{
		Enabled: true, AppKey: "key-1", AppSecret: "secret-1",
		RedirectURI: "https://dw.example.com/login/dingtalk/callback",
		SyncHour:    3,
	}, 1); err != nil {
		t.Fatalf("first update: %v", err)
	}

	// 只改回调地址，凭据留空。
	if err := s.UpdateSettings(ctx, &model.DingTalkLoginSettings{
		Enabled: true, RedirectURI: "https://new.example.com/cb", SyncHour: 3,
	}, 1); err != nil {
		t.Fatalf("second update: %v", err)
	}

	got, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.AppKey != "key-1" || got.AppSecret != "secret-1" {
		t.Fatalf("留空不应清空凭据，实际 key=%q secret=%q", got.AppKey, got.AppSecret)
	}
	if got.RedirectURI != "https://new.example.com/cb" {
		t.Fatalf("redirect_uri = %q", got.RedirectURI)
	}
	if !got.Active() {
		t.Error("凭据与回调地址齐全时应为 Active")
	}
}

// TestDingTalkSettings_ClearCredentials 守住清空会把开关一起关掉，
// **并且**同一次调用里的非凭据字段必须落库。
//
// 变异哨兵：把 SQL 里的 redirect_uri / sync_enabled / sync_hour 去掉，
// 这条会红——页面上「清空凭据」发的是完整表单，只清凭据会把管理员刚改过的
// 回调地址与同步配置静默回滚，而接口照样回 200。
func TestDingTalkSettings_ClearCredentials(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()
	if err := s.UpdateSettings(ctx, &model.DingTalkLoginSettings{
		Enabled: true, AppKey: "k", AppSecret: "s", RedirectURI: "https://x/cb",
		SyncEnabled: true, SyncHour: 2,
	}, 1); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := s.ClearCredentials(ctx, &model.DingTalkLoginSettings{
		RedirectURI: "https://moved.example.com/cb", SyncEnabled: true, SyncHour: 5,
	}, 1); err != nil {
		t.Fatalf("clear: %v", err)
	}
	got, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.AppKey != "" || got.AppSecret != "" || got.Enabled {
		t.Fatalf("清空后应无凭据且关闭，实际 %+v", got)
	}
	if got.RedirectURI != "https://moved.example.com/cb" || got.SyncHour != 5 || !got.SyncEnabled {
		t.Fatalf("同请求的非凭据字段必须一起落库，实际 %+v", got)
	}
	if got.Active() {
		t.Error("清空后不应为 Active")
	}
}

// TestDingTalkSaveSyncResult 守住 fail-safe 判据能落库。
func TestDingTalkSaveSyncResult(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()
	at := time.Now().Truncate(time.Second)
	if err := s.SaveSyncResult(ctx, at, 42); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.LastSyncCount != 42 {
		t.Fatalf("last_sync_count = %d, want 42", got.LastSyncCount)
	}
	if got.LastSyncAt == nil || !got.LastSyncAt.Equal(at) {
		t.Fatalf("last_sync_at = %v, want %v", got.LastSyncAt, at)
	}
}

// TestDingTalkSaveSyncResult_KeepsUpdatedAt 守住同步**不是配置变更**。
//
// 变异哨兵：给 SaveSyncResult 的 UPDATE 加回 `updated_at = now()`，这条会红。
// 配置页的「最后更新时间」回答的是「谁在什么时候改过这份配置」，同步是系统
// 每天自己在跑；写进去会让那个时间每天凌晨自己往前跳，管理员据此判断
// 「配置有没有被人动过」就失效了。
func TestDingTalkSaveSyncResult_KeepsUpdatedAt(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()
	if err := s.UpdateSettings(ctx, &model.DingTalkLoginSettings{
		Enabled: true, AppKey: "k", AppSecret: "s", RedirectURI: "https://x/cb",
	}, 1); err != nil {
		t.Fatalf("update: %v", err)
	}
	before, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := s.SaveSyncResult(ctx, time.Now().Truncate(time.Second), 7); err != nil {
		t.Fatalf("save: %v", err)
	}
	after, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("同步不应顶掉 updated_at：before=%v after=%v", before.UpdatedAt, after.UpdatedAt)
	}
}

// TestDingTalkPurgeExpiredStates 守住过期 state 会被清理。
func TestDingTalkPurgeExpiredStates(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()
	// 先清掉历史用例留下的过期行，否则「清理了几条」的断言会被残留污染。
	if _, err := s.PurgeExpiredStates(ctx); err != nil {
		t.Fatalf("pre purge: %v", err)
	}
	if _, err := s.NewState(ctx); err != nil {
		t.Fatalf("new state: %v", err)
	}
	n, err := s.PurgeExpiredStates(ctx)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if n != 0 {
		t.Fatalf("未过期的 state 不应被清理，实际清理了 %d 条", n)
	}
}

// TestResolveLogin_RequiresUnionID 守住 unionId 缺失时**一个查询都不发**。
//
// pool 刻意留 nil：只要代码真的去碰库就会 panic，等于把「先判空再查库」
// 这条顺序钉死。变异哨兵：把 ResolveLogin 开头的 unionID 判空删掉，
// 这条会 panic 而失败。
//
// 用独立的哨兵而不是复用手机号那条：两者的修法完全不同（一个要开通讯录权限，
// 一个要开个人信息读权限），共用会让管理员照着错误的提示去排查。
func TestResolveLogin_RequiresUnionID(t *testing.T) {
	s := &DingTalkLoginStore{}
	_, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "   ", Mobile: "13800000000",
	})
	if !errors.Is(err, model.ErrDingTalkUnionIDRequired) {
		t.Fatalf("want ErrDingTalkUnionIDRequired, got %v", err)
	}
}

// TestDingTalkResolveLogin_InactiveWinsOverBoundToOther 守住分支 2 的判据顺序：
// **先判状态，再判「绑没绑过别人」**。
//
// 停用账号连「它绑没绑过钉钉」都不该对外说——回 409 等于告诉来访者
// 「这个手机号在平台上有账号，且绑过另一个钉钉身份」，而设计表里停用统一回 401
// （让用户去找管理员）。
//
// 变异哨兵：把状态判断挪到 bound 判断之后，这条会红（拿到
// ErrDingTalkMobileBoundToOther，handler 会回 409）。
func TestDingTalkResolveLogin_InactiveWinsOverBoundToOther(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	uid := mustCreateUser(t, us, "13800000009", "developer")
	if _, err := s.ResolveLogin(ctx, model.DingTalkIdentity{
		UnionID: "union-old", Mobile: "13800000009",
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := us.SetStatus(ctx, uid, model.StatusDisabled); err != nil {
		t.Fatalf("disable: %v", err)
	}

	_, err := s.ResolveLogin(ctx, model.DingTalkIdentity{
		UnionID: "union-new", Mobile: "13800000009",
	})
	if !errors.Is(err, model.ErrLoginAccountInactive) {
		t.Fatalf("停用账号必须先按 401 拒绝，实际 %v", err)
	}
	if errors.Is(err, model.ErrDingTalkMobileBoundToOther) {
		t.Fatal("停用账号不该泄露「它绑过另一个钉钉身份」")
	}
}

// TestDingTalkResolveLogin_BindsAccountWithEmptyUnionID 守住写路径把空串当「从未绑定」。
//
// 读路径（分支 2 上面的判据）早已用 `bound != nil && *bound != ""` 认「绑过别人没有」，
// 写路径的守卫若只认 NULL，一个被手工写成空串的账号会命中 0 行 → errBindRaced →
// 三次重试全部同样失败 → 500，也就是**永久绑不上**。
//
// 变异哨兵：把守卫改回 `WHERE id = $2 AND dingtalk_unionid IS NULL`，这条会红。
func TestDingTalkResolveLogin_BindsAccountWithEmptyUnionID(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	uid := mustCreateUser(t, us, "13800000010", "developer")
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_user SET dingtalk_unionid = '' WHERE id = $1`, uid); err != nil {
		t.Fatalf("写空串: %v", err)
	}

	res, err := s.ResolveLogin(ctx, model.DingTalkIdentity{
		UnionID: "union-empty", Mobile: "13800000010",
	})
	if err != nil {
		t.Fatalf("空串账号必须能绑定，实际 %v", err)
	}
	if !res.Bound || res.Created || res.UserID != uid {
		t.Fatalf("应绑定到已有账号 %d，实际 %+v", uid, res)
	}
}

// TestDingTalkUnionIDIndex_AllowsMultipleEmpty 钉住迁移 0030 的索引谓词。
//
// 0029 建的唯一索引谓词只判 `IS NOT NULL`，空串会被当成一个「已绑定的 unionId」：
// 两个空串不能并存（一个被手工写空就占住了唯一槽位），而读 / 写路径早已把空串
// 当「从未绑定」，三处口径不一致。0030 把谓词换成 `IS NOT NULL AND <> ''`。
//
// 变异哨兵：把 0030 的谓词改回 `IS NOT NULL`（或把 0030 整个删掉），第二条
// UPDATE 会撞 23505 而红。
func TestDingTalkUnionIDIndex_AllowsMultipleEmpty(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	a := mustCreateUser(t, us, "empty-unionid-1", "developer")
	b := mustCreateUser(t, us, "empty-unionid-2", "developer")

	for _, id := range []int64{a, b} {
		if _, err := s.pool.Exec(ctx,
			`UPDATE app_user SET dingtalk_unionid = '' WHERE id = $1`, id); err != nil {
			t.Fatalf("写空串（id=%d）必须能并存：%v", id, err)
		}
	}

	// 对照组：一个真 unionId 的账号必须**在**名单里。少了它，
	// 「名单里没有空串账号」在名单为空时恒真（把 BoundActiveUsers 的 WHERE
	// 改成永假，这条断言照样绿）。
	ctl := mustCreateUser(t, us, "empty-unionid-ctl", "developer")
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_user SET dingtalk_unionid = 'union-ctl' WHERE id = $1`, ctl); err != nil {
		t.Fatalf("写对照组: %v", err)
	}

	// 空串账号不该出现在同步名单里：否则它每晚都会因为 members[""] 查不到
	// 而被反复停用（读路径与索引谓词必须同口径）。
	bound, err := s.BoundActiveUsers(ctx)
	if err != nil {
		t.Fatalf("BoundActiveUsers: %v", err)
	}
	foundCtl := false
	for _, u := range bound {
		if u.UnionID == "union-ctl" {
			foundCtl = true
		}
		if u.UnionID == "" {
			t.Fatalf("空串账号不应进同步名单：%+v", u)
		}
	}
	if !foundCtl {
		t.Fatalf("对照组必须在名单里（否则上面那条断言是空转）：%+v", bound)
	}
}

// TestDingTalkNewState_PurgesExpiredRows 守住 NewState 顺带清理过期行。
//
// 清理必须挂在这里：state 表的另一个清理入口在离职同步的 tick 里，而那条路径
// 要求「开了同步 + 到了同步小时 + 今天还没同步过」。管理员完全可以只开扫码登录、
// 不开离职同步——那时过期行永远没人清，而 /auth/dingtalk/config 是**公开无鉴权**
// 接口，未登录循环调用就能把表撑爆。
//
// 变异哨兵：把 NewState 里的 `WITH purge AS (DELETE ...)` 去掉，这条会红。
func TestDingTalkNewState_PurgesExpiredRows(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()

	// 直接插一条已过期的行。state 是主键，用 ON CONFLICT 覆盖历史残留
	// （dingtalk_oauth_state 不在 setupPool 的清理列表里）。
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO dingtalk_oauth_state (state, expires_at)
		 VALUES ('dwtest-expired', now() - interval '1 min')
		 ON CONFLICT (state) DO UPDATE SET expires_at = EXCLUDED.expires_at`); err != nil {
		t.Fatalf("构造过期行: %v", err)
	}
	if _, err := s.NewState(ctx); err != nil {
		t.Fatalf("NewState: %v", err)
	}

	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM dingtalk_oauth_state WHERE state = 'dwtest-expired'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatal("过期行必须被 NewState 顺带清掉")
	}

	// 清理不能删过头：新生成的那条必须还在（否则就是把整表删了）。
	var fresh int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM dingtalk_oauth_state WHERE expires_at > now()`).Scan(&fresh); err != nil {
		t.Fatalf("count fresh: %v", err)
	}
	if fresh == 0 {
		t.Fatal("新生成的 state 不应被清掉")
	}
}

// TestDingTalkDisableByUnionID_IgnoresBlank 守住写路径与读路径同口径地排除空白串。
//
// 0030 之后空串 / 纯空白串可以无限并存。DisableByUnionID 若不排除它们，
// 将来任何传空串的调用方都会**一次性停用全部空串账号**。
//
// 变异哨兵：把 DisableByUnionID 的 `btrim(dingtalk_unionid) <> ''` 去掉，
// 这条会红。
func TestDingTalkDisableByUnionID_IgnoresBlank(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	empty := mustCreateUser(t, us, "blank-unionid-1", "developer")
	spaces := mustCreateUser(t, us, "blank-unionid-2", "developer")
	spaces2 := mustCreateUser(t, us, "blank-unionid-3", "developer")
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_user SET dingtalk_unionid = '' WHERE id = $1`, empty); err != nil {
		t.Fatalf("写空串: %v", err)
	}
	// 两条纯空白串必须能并存：索引谓词（迁移 0030）若只排除 '' 不排除 btrim 后的空，
	// 第二条会撞 23505 —— 而读 / 写路径都把它们当「从未绑定」，三处必须同口径。
	for _, id := range []int64{spaces, spaces2} {
		if _, err := s.pool.Exec(ctx,
			`UPDATE app_user SET dingtalk_unionid = '   ' WHERE id = $1`, id); err != nil {
			t.Fatalf("写空白串（id=%d）必须能并存：%v", id, err)
		}
	}

	// 对照组：真 unionId 的账号必须在名单里，否则下面那条断言在名单为空时恒真。
	ctl := mustCreateUser(t, us, "blank-unionid-ctl", "developer")
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_user SET dingtalk_unionid = 'union-ctl2' WHERE id = $1`, ctl); err != nil {
		t.Fatalf("写对照组: %v", err)
	}

	// 读路径：两种都不该进同步名单。
	bound, err := s.BoundActiveUsers(ctx)
	if err != nil {
		t.Fatalf("BoundActiveUsers: %v", err)
	}
	foundCtl := false
	for _, u := range bound {
		if u.UnionID == "union-ctl2" {
			foundCtl = true
		}
		if strings.TrimSpace(u.UnionID) == "" {
			t.Fatalf("空白 unionId 不应进同步名单：%+v", u)
		}
	}
	if !foundCtl {
		t.Fatalf("对照组必须在名单里（否则上面那条断言是空转）：%+v", bound)
	}

	// 写路径：传空串 / 空白串都必须命中 0 行。
	for _, id := range []string{"", "   "} {
		changed, err := s.DisableByUnionID(ctx, id)
		if err != nil {
			t.Fatalf("DisableByUnionID(%q): %v", id, err)
		}
		if changed {
			t.Fatalf("DisableByUnionID(%q) 绝不能停用任何账号", id)
		}
	}
	for _, uid := range []int64{empty, spaces, spaces2} {
		u, err := us.Get(ctx, uid)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if u.Status != model.StatusActive {
			t.Fatalf("空白 unionId 的账号被停用了：id=%d status=%q", uid, u.Status)
		}
	}
}

// TestDingTalkResolveLogin_BindsAccountWithBlankUnionID 守住纯空白串与空串同口径。
//
// 变异哨兵：把分支 2 的读判据改回 `*bound != ""`，或把守卫改回 `= ''`，
// 这条会红。
func TestDingTalkResolveLogin_BindsAccountWithBlankUnionID(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	uid := mustCreateUser(t, us, "13800000011", "developer")
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_user SET dingtalk_unionid = '   ' WHERE id = $1`, uid); err != nil {
		t.Fatalf("写空白串: %v", err)
	}

	res, err := s.ResolveLogin(ctx, model.DingTalkIdentity{
		UnionID: "union-blank", Mobile: "13800000011",
	})
	if err != nil {
		t.Fatalf("空白串账号必须能绑定，实际 %v", err)
	}
	if !res.Bound || res.Created || res.UserID != uid {
		t.Fatalf("应绑定到已有账号 %d，实际 %+v", uid, res)
	}
}

// TestDingTalkNewState_TTLIsFiveMinutes 守住过期时间用**数据库时钟**算且是 5 分钟。
//
// 用应用时钟写 state，在两端时钟偏差超过 5 分钟时会刚生成就「已过期」，
// 表现为用户扫码必然失败且没有任何线索。
//
// 变异哨兵：把 `now() + make_interval(secs => $2)` 改成应用侧算好的时间，
// 或把 TTL 改掉，这条会红。
func TestDingTalkNewState_TTLIsFiveMinutes(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()
	state, err := s.NewState(ctx)
	if err != nil {
		t.Fatalf("NewState: %v", err)
	}
	var secs float64
	if err := s.pool.QueryRow(ctx,
		`SELECT extract(epoch FROM (expires_at - now())) FROM dingtalk_oauth_state WHERE state = $1`,
		state).Scan(&secs); err != nil {
		t.Fatalf("read expires_at: %v", err)
	}
	if secs < 290 || secs > 310 {
		t.Fatalf("TTL 应为 5 分钟（300s ± 10s），实际 %.1fs", secs)
	}
}

// TestDingTalkResetSyncBaseline 守住「判据失效」之后唯一受支持的恢复路径。
//
// 变异哨兵：把 ResetSyncBaseline 的 UPDATE 去掉 last_sync_at / last_sync_count，
// 这条会红。
func TestDingTalkResetSyncBaseline(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()
	if err := s.SaveSyncResult(ctx, time.Now().Truncate(time.Second), 120); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := s.ResetSyncBaseline(ctx, 7); err != nil {
		t.Fatalf("reset: %v", err)
	}
	got, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.LastSyncAt != nil || got.LastSyncCount != 0 {
		t.Fatalf("基线必须被清空：at=%v count=%d", got.LastSyncAt, got.LastSyncCount)
	}
	if got.UpdatedBy == nil || *got.UpdatedBy != 7 {
		t.Fatalf("重置是管理员的显式操作，必须记 updated_by：%+v", got.UpdatedBy)
	}
}

// TestDingTalkResetSyncBaseline_ReportsMissingSeedRow 守住「种子行缺失」与
// 「没有基线」在 store 这一层就能分开。
//
// 命中 0 行只有两种可能，而它们给管理员的指引完全不同：种子行缺失是
// 「迁移没跑完整」，要去查迁移；回「没有基线，无需重置」会让他以为一切正常，
// 而配置行根本不在——之后的保存与同步都会失败。
//
// 变异哨兵：把 ResetSyncBaseline 里那段 EXISTS 探测删掉（直接回
// ErrDingTalkBaselineMissing），这条会红。
func TestDingTalkResetSyncBaseline_ReportsMissingSeedRow(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()

	if _, err := s.pool.Exec(ctx, `DELETE FROM dingtalk_login_settings`); err != nil {
		t.Fatalf("删种子行: %v", err)
	}
	resetErr := s.ResetSyncBaseline(ctx, 1)
	if !errors.Is(resetErr, ErrDingTalkSettingsRowMissing) {
		t.Fatalf("种子行缺失必须回 ErrDingTalkSettingsRowMissing，实际 %v", resetErr)
	}
	if errors.Is(resetErr, ErrDingTalkBaselineMissing) {
		t.Fatal("种子行缺失不能同时满足 ErrDingTalkBaselineMissing，否则上层无法区分")
	}
	exists, err := s.SettingsRowExists(ctx)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if exists {
		t.Fatal("行已被删掉，探针必须回 false")
	}
}

// TestDingTalkResolveLogin_UnknownUniqueViolationHidesDetail 守住「认不出撞了哪个
// 唯一索引」时不把裸 pgx 错误抛给上层。
//
// 23505 的 DETAIL 里带着表名、用户名与 unionId；handler 的 default 分支只回一句
// 固定文案，但错误本身若 wrap 了 pgx，日志与上层断言都可能被污染。
//
// 变异哨兵：把 `return nil, errResolveConflict` 改回 `fmt.Errorf("...: %w", err)`，
// 这条会因为错误文本里出现约束名而红。
func TestDingTalkResolveLogin_UnknownUniqueViolationHidesDetail(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	mustCreateUser(t, us, "seed-for-email-uniq", "developer")

	// 造一个 ResolveLogin 不认识的唯一索引：分支 3 插入的 email 恒为 ''，
	// 会撞上上面那个账号。
	if _, err := s.pool.Exec(ctx,
		`CREATE UNIQUE INDEX IF NOT EXISTS dwtest_tmp_email_uniq ON app_user (email)`); err != nil {
		t.Fatalf("建临时唯一索引: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `DROP INDEX IF EXISTS dwtest_tmp_email_uniq`)
	})

	_, err := s.ResolveLogin(ctx, model.DingTalkIdentity{
		UnionID: "union-unknown-constraint", Mobile: "13800000099",
	})
	if err == nil {
		t.Fatal("撞上未知唯一索引时必须报错")
	}
	if errors.Is(err, model.ErrDingTalkMobileBoundToOther) {
		t.Fatalf("未知约束不该被误判成「手机号已绑别人」：%v", err)
	}
	msg := err.Error()
	for _, leak := range []string{"23505", "dwtest_tmp_email_uniq", "app_user", "DETAIL"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("错误文本泄露了内部细节 %q：%s", leak, msg)
		}
	}
}

// TestDingTalkBlankUnionID_UnicodeWhitespaceMatchesGo 守住 SQL 的 btrim 与 Go 的
// strings.TrimSpace 在 **Unicode 空白**上同口径。
//
// 默认的 `btrim(x)` 只裁 ASCII 空格：实测 btrim('\t')、btrim('\n')、btrim(U+00A0)、
// btrim(U+3000) 的长度都是 1，`btrim(v) <> ''` 为 true；而 Go 的 TrimSpace 把它们
// 全当空。分叉的表现是永久 500：Go 判「从未绑定」→ 继续 UPDATE → SQL 守卫判
// 「已绑定」→ 命中 0 行 → 三次重试同样失败。
//
// 变异哨兵：把 store 里三处谓词或迁移 0030 的索引谓词改回不带第二参数的
// `btrim(dingtalk_unionid)`，这条会红（并存时撞 23505 / BoundActiveUsers 命中 /
// 绑定时报 500）。
func TestDingTalkBlankUnionID_UnicodeWhitespaceMatchesGo(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()

	// 制表符 / 换行 / 不换行空格 / 全角空格。
	blanks := []string{"\t", "\n", "\u00a0", "\u3000"}
	names := []string{"13900000001", "13900000002", "13900000003", "13900000004"}
	ids := make([]int64, 0, len(blanks))
	for i, b := range blanks {
		uid := mustCreateUser(t, us, names[i], "developer")
		// 必须能**并存**：索引谓词若用默认 btrim，这些行会互相撞 23505。
		if _, err := s.pool.Exec(ctx,
			`UPDATE app_user SET dingtalk_unionid = $1 WHERE id = $2`, b, uid); err != nil {
			t.Fatalf("写 Unicode 空白串 %q 必须能落库（索引谓词要排除它）：%v", b, err)
		}
		ids = append(ids, uid)
	}
	// 同值的两条 Unicode 空白串必须能并存：索引谓词若只排除 '' 与 ASCII 空格，
	// 第二条会撞 23505 —— 而读 / 写路径都把它们当「从未绑定」，三处必须同口径。
	dup := mustCreateUser(t, us, "13900000005", "developer")
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_user SET dingtalk_unionid = $1 WHERE id = $2`, blanks[0], dup); err != nil {
		t.Fatalf("两条相同的 Unicode 空白串 %q 必须能并存（索引谓词要排除它）：%v", blanks[0], err)
	}

	// 对照组：一个真 unionId 的账号必须**在**名单里。
	// 少了它，「名单里没有空白账号」在名单为空时恒真（空转）。
	ctl := mustCreateUser(t, us, "13900000009", "developer")
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_user SET dingtalk_unionid = 'union-control' WHERE id = $1`, ctl); err != nil {
		t.Fatalf("写对照组: %v", err)
	}

	bound, err := s.BoundActiveUsers(ctx)
	if err != nil {
		t.Fatalf("BoundActiveUsers: %v", err)
	}
	got := map[string]bool{}
	for _, u := range bound {
		got[u.UnionID] = true
	}
	if !got["union-control"] {
		t.Fatalf("对照组必须在名单里（否则下面「没有空白账号」恒真）：%+v", bound)
	}
	for _, b := range blanks {
		if got[b] {
			t.Fatalf("Unicode 空白 unionId %q 不应进同步名单：%+v", b, bound)
		}
	}

	// 写路径：传这些值必须命中 0 行，绝不能一次性停用全部空白账号。
	for _, b := range blanks {
		changed, err := s.DisableByUnionID(ctx, b)
		if err != nil {
			t.Fatalf("DisableByUnionID(%q): %v", b, err)
		}
		if changed {
			t.Fatalf("DisableByUnionID(%q) 绝不能停用任何账号", b)
		}
	}
	for _, uid := range ids {
		u, err := us.Get(ctx, uid)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if u.Status != model.StatusActive {
			t.Fatalf("Unicode 空白 unionId 的账号被停用了：id=%d status=%q", uid, u.Status)
		}
	}

	// 分支 2：Go 读判据认为「从未绑定」→ 必须真的绑得上。
	res, err := s.ResolveLogin(ctx, model.DingTalkIdentity{
		UnionID: "union-uni", Mobile: names[0],
	})
	if err != nil {
		t.Fatalf("Unicode 空白串账号必须能绑定，实际 %v", err)
	}
	if !res.Bound || res.Created || res.UserID != ids[0] {
		t.Fatalf("应绑定到已有账号 %d，实际 %+v", ids[0], res)
	}
}

// parseBlankLiteral 从 `U&'\0009\000A...'` 里解出码点集合。
func parseBlankLiteral(t *testing.T, lit string) map[rune]bool {
	t.Helper()
	if !strings.HasPrefix(lit, "U&'") || !strings.HasSuffix(lit, "'") {
		t.Fatalf("字面量形态不对（应为 U&'...'）：%s", lit)
	}
	body := strings.TrimSuffix(strings.TrimPrefix(lit, "U&'"), "'")
	out := map[rune]bool{}
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			t.Fatalf("字面量里出现非转义字符 %q：%s", body[i], lit)
		}
		if i+5 > len(body) {
			t.Fatalf("转义不完整：%s", lit)
		}
		v, err := strconv.ParseUint(body[i+1:i+5], 16, 32)
		if err != nil {
			t.Fatalf("解析转义失败：%v（%s）", err, lit)
		}
		out[rune(v)] = true
		i += 4
	}
	return out
}

// TestDingTalkBlankChars_CoversUnicodeIsSpace 守住 SQL 的空白集与 Go 的
// strings.TrimSpace **逐字符**同口径。
//
// 早先的用例只覆盖 4 个字符（\t \n U+00A0 U+3000）：把字面量里的 \2028 或
// \000B 删掉，全部测试仍然绿，但只含该字符的 unionId 会重现永久 500——
// Go 判「从未绑定」→ 继续 UPDATE → SQL 守卫判「已绑定」→ 命中 0 行 →
// 三次重试同样失败。
//
// 变异哨兵：从 dingtalkBlankChars 里删掉任意一个转义（或多加一个），这条会红。
func TestDingTalkBlankChars_CoversUnicodeIsSpace(t *testing.T) {
	got := parseBlankLiteral(t, dingtalkBlankChars)
	want := map[rune]bool{}
	for r := rune(0); r <= 0x10FFFF; r++ {
		if unicode.IsSpace(r) {
			want[r] = true
		}
	}
	for r := range want {
		if !got[r] {
			t.Errorf("Go 的 TrimSpace 认 %U 为空白，SQL 字面量里没有它", r)
		}
	}
	for r := range got {
		if !want[r] {
			t.Errorf("SQL 字面量里的 %U 不是 Go 的空白", r)
		}
	}
}

// TestDingTalkBlankChars_MatchesMigration0030 守住两处字面量逐字相同。
//
// 迁移 0030 的索引谓词与 store 的四处判据必须用同一份空白集；改一处漏一处，
// 就是「读路径与索引谓词分叉」的新变种，而那种分叉只在真机上以永久 500 现身。
//
// 变异哨兵：把 0030 里的字面量改掉任何一个字符，这条会红。
func TestDingTalkBlankChars_MatchesMigration0030(t *testing.T) {
	path := filepath.Join("..", "db", "migrations", "0030_dingtalk_unionid_empty.sql")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读迁移文件: %v", err)
	}
	if !strings.Contains(string(raw), dingtalkBlankChars) {
		t.Fatalf("0030 里的空白集字面量与 store 的 dingtalkBlankChars 不一致——改一处必须改另一处")
	}
}

// TestDingTalkBlankUnionID_AllUnicodeSpaceRunes 用**全量** Unicode 空白逐个验证：
// 每个字符都必须能落库、能与同值并存、不进同步名单、不能被 DisableByUnionID 命中。
//
// 「同值并存」是关键：不同的空白值彼此不会撞唯一索引，只有同值的两条才会，
// 所以它才是索引谓词是否真的排除了该字符的判据。
//
// 变异哨兵：把 store 的谓词或 0030 的索引谓词改回不带第二参数的 btrim，
// 这条会红。
func TestDingTalkBlankUnionID_AllUnicodeSpaceRunes(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()

	var blanks []string
	for r := rune(0); r <= 0x10FFFF; r++ {
		if unicode.IsSpace(r) {
			blanks = append(blanks, string(r))
		}
	}
	if len(blanks) < 20 {
		t.Fatalf("夹具不对：unicode.IsSpace 应该给出 20+ 个字符，实际 %d", len(blanks))
	}

	for i, b := range blanks {
		// 两条**同值**的空白 unionId 必须能并存。
		for j := 0; j < 2; j++ {
			uid := mustCreateUser(t, us, fmt.Sprintf("139%08d", i*2+j), "developer")
			if _, err := s.pool.Exec(ctx,
				`UPDATE app_user SET dingtalk_unionid = $1 WHERE id = $2`, b, uid); err != nil {
				t.Fatalf("写空白串 %U 必须能落库并与同值并存（索引谓词要排除它）：%v", []rune(b)[0], err)
			}
		}
	}

	ctl := mustCreateUser(t, us, "13999999999", "developer")
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_user SET dingtalk_unionid = 'union-all-ctl' WHERE id = $1`, ctl); err != nil {
		t.Fatalf("写对照组: %v", err)
	}

	bound, err := s.BoundActiveUsers(ctx)
	if err != nil {
		t.Fatalf("BoundActiveUsers: %v", err)
	}
	got := map[string]bool{}
	for _, u := range bound {
		got[u.UnionID] = true
	}
	if !got["union-all-ctl"] {
		t.Fatalf("对照组必须在名单里（否则下面「没有空白账号」恒真）：%+v", bound)
	}
	for _, b := range blanks {
		if got[b] {
			t.Fatalf("空白 unionId %U 不应进同步名单", []rune(b)[0])
		}
		changed, err := s.DisableByUnionID(ctx, b)
		if err != nil {
			t.Fatalf("DisableByUnionID(%U): %v", []rune(b)[0], err)
		}
		if changed {
			t.Fatalf("DisableByUnionID(%U) 绝不能停用任何账号", []rune(b)[0])
		}
	}
}

// TestDingTalkResetSyncBaseline_RejectsWhenNoBaseline 守住「无需重置」的判定
// 落在 SQL 的 WHERE 里。
//
// 只靠 handler 的前置检查是 check-then-act：读到 nil 之后、返回 409 之前，
// 一轮同步刚好写入了基线，管理员看到「无需重置」而同步仍永久停摆。
//
// 变异哨兵：把 ResetSyncBaseline 的 `AND last_sync_at IS NOT NULL` 去掉，这条会红。
func TestDingTalkResetSyncBaseline_RejectsWhenNoBaseline(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()

	if _, err := s.pool.Exec(ctx,
		`UPDATE dingtalk_login_settings SET last_sync_at = NULL, last_sync_count = 0`); err != nil {
		t.Fatalf("清空基线: %v", err)
	}
	if err := s.ResetSyncBaseline(ctx, 1); !errors.Is(err, ErrDingTalkBaselineMissing) {
		t.Fatalf("没有基线时必须回哨兵，实际 %v", err)
	}

	if _, err := s.pool.Exec(ctx,
		`UPDATE dingtalk_login_settings SET last_sync_at = now(), last_sync_count = 42`); err != nil {
		t.Fatalf("造基线: %v", err)
	}
	if err := s.ResetSyncBaseline(ctx, 1); err != nil {
		t.Fatalf("有基线时必须成功: %v", err)
	}
	var cnt int
	var atNull bool
	if err := s.pool.QueryRow(ctx,
		`SELECT last_sync_count, (last_sync_at IS NULL) FROM dingtalk_login_settings`).Scan(&cnt, &atNull); err != nil {
		t.Fatalf("读回: %v", err)
	}
	if cnt != 0 || !atNull {
		t.Fatalf("重置后基线必须清空：count=%d last_sync_at IS NULL=%v", cnt, atNull)
	}
}
