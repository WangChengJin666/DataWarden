package store

import (
	"context"
	"errors"
	"testing"
	"time"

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

// TestDingTalkSettings_ClearCredentials 守住清空会把开关一起关掉。
func TestDingTalkSettings_ClearCredentials(t *testing.T) {
	s, _ := newDingTalkFixture(t)
	ctx := context.Background()
	if err := s.UpdateSettings(ctx, &model.DingTalkLoginSettings{
		Enabled: true, AppKey: "k", AppSecret: "s", RedirectURI: "https://x/cb",
	}, 1); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := s.ClearCredentials(ctx, 1); err != nil {
		t.Fatalf("clear: %v", err)
	}
	got, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.AppKey != "" || got.AppSecret != "" || got.Enabled {
		t.Fatalf("清空后应无凭据且关闭，实际 %+v", got)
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
