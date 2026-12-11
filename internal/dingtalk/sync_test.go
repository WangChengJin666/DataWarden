package dingtalk

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
)

type fakeSettings struct {
	cfg      model.DingTalkLoginSettings
	saved    bool
	savedAt  time.Time
	savedCnt int
	saveErr  error
}

func (f *fakeSettings) GetSettings(context.Context) (*model.DingTalkLoginSettings, error) {
	c := f.cfg
	return &c, nil
}

func (f *fakeSettings) SaveSyncResult(_ context.Context, at time.Time, count int) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.saved, f.savedAt, f.savedCnt = true, at, count
	return nil
}

type fakeMembers struct {
	out map[string]struct{}
	err error
}

func (f fakeMembers) ListActiveUnionIDs(context.Context) (map[string]struct{}, error) {
	return f.out, f.err
}

type fakeAccounts struct {
	bound        []BoundAccount
	disabled     []string
	disableErr   error
	disableAfter int // 第 N 次调用后开始失败；0 表示从不失败
	calls        int
}

func (f *fakeAccounts) BoundActiveUsers(context.Context) ([]BoundAccount, error) {
	return f.bound, nil
}

func (f *fakeAccounts) DisableByUnionID(_ context.Context, unionID string) (bool, error) {
	f.calls++
	if f.disableAfter > 0 && f.calls > f.disableAfter {
		return false, f.disableErr
	}
	f.disabled = append(f.disabled, unionID)
	return true, nil
}

func enabledSettings() model.DingTalkLoginSettings {
	return model.DingTalkLoginSettings{SyncEnabled: true, SyncHour: 2}
}

func newSyncer(s *fakeSettings, m MemberLister, a SyncAccountStore) *Syncer {
	return &Syncer{Settings: s, Members: m, Accounts: a}
}

// TestSync_DisabledWhenOff 守住「没开同步就什么都不做」。
func TestSync_DisabledWhenOff(t *testing.T) {
	s := &fakeSettings{cfg: model.DingTalkLoginSettings{SyncEnabled: false}}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	n, err := newSyncer(s, fakeMembers{out: map[string]struct{}{"x": {}}}, a).RunOnce(context.Background())
	if err != nil || n != 0 || len(a.disabled) != 0 {
		t.Fatalf("未启用时不应有任何动作：n=%d err=%v disabled=%v", n, err, a.disabled)
	}
}

// TestSync_ZeroChangeWhenListFails 是 fail-safe 1 的**独立**用例。
//
// 变异哨兵：把 RunOnce 里「拉取失败直接返回」改成继续走差集，
// 这条会红——拉不到名单时把所有人停用，是本功能最严重的事故形态。
func TestSync_ZeroChangeWhenListFails(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "union-1"}}}
	boom := errors.New("boom")

	n, err := newSyncer(s, fakeMembers{err: boom}, a).RunOnce(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}
	if n != 0 || len(a.disabled) != 0 {
		t.Fatalf("拉取失败必须零改动：n=%d disabled=%v", n, a.disabled)
	}
	if s.saved {
		t.Error("失败时不能写 last_sync_*，否则会污染下一次的骤降判据")
	}
}

// TestSync_ZeroChangeWhenListEmpty 是 fail-safe 2a 的**独立**用例。
//
// 变异哨兵：去掉「名单为空就拒」，接口回空列表时全员被停用。
func TestSync_ZeroChangeWhenListEmpty(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "union-1"}}}

	_, err := newSyncer(s, fakeMembers{out: map[string]struct{}{}}, a).RunOnce(context.Background())
	if !errors.Is(err, ErrSyncSuspicious) {
		t.Fatalf("want ErrSyncSuspicious, got %v", err)
	}
	if len(a.disabled) != 0 {
		t.Fatalf("名单为空必须零改动，实际停用了 %v", a.disabled)
	}
}

// TestSync_ZeroChangeWhenListHalved 是 fail-safe 2b 的**独立**用例。
//
// 变异哨兵：去掉骤降判断，残缺名单（少了一半）会把一半的人停用。
func TestSync_ZeroChangeWhenListHalved(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()}
	s.cfg.LastSyncCount = 100
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "union-1"}}}

	// 49 < 100/2 → 视为异常。
	members := map[string]struct{}{}
	for i := 0; i < 49; i++ {
		members[string(rune('a'+i%26))+string(rune('0'+i/26))] = struct{}{}
	}
	_, err := newSyncer(s, fakeMembers{out: members}, a).RunOnce(context.Background())
	if !errors.Is(err, ErrSyncSuspicious) {
		t.Fatalf("want ErrSyncSuspicious, got %v", err)
	}
	if len(a.disabled) != 0 {
		t.Fatalf("骤降必须零改动，实际停用了 %v", a.disabled)
	}
}

// TestSync_DisablesDeparted 守住正常路径：不在名单里的已绑定账号被停用。
func TestSync_DisablesDeparted(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()}
	s.cfg.LastSyncCount = 2
	a := &fakeAccounts{bound: []BoundAccount{
		{UserID: 1, Username: "在职", UnionID: "union-stay"},
		{UserID: 2, Username: "离职", UnionID: "union-gone"},
	}}
	members := map[string]struct{}{"union-stay": {}, "union-other": {}}

	var audited []string
	sy := newSyncer(s, fakeMembers{out: members}, a)
	sy.OnDisabled = func(_ context.Context, acc BoundAccount) { audited = append(audited, acc.Username) }
	sy.Now = func() time.Time { return time.Unix(1700000000, 0).UTC() }

	n, err := sy.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if n != 1 || len(a.disabled) != 1 || a.disabled[0] != "union-gone" {
		t.Fatalf("应只停用离职账号，实际 n=%d disabled=%v", n, a.disabled)
	}
	if len(audited) != 1 || audited[0] != "离职" {
		t.Fatalf("停用必须留痕，实际 %v", audited)
	}
	if !s.saved || s.savedCnt != 2 {
		t.Fatalf("成功同步必须记录人数，实际 saved=%v count=%d", s.saved, s.savedCnt)
	}
}

// TestSync_NeverReEnables 守住「不自动恢复」。
//
// 变异哨兵：若将来有人加「名单里有、账号是 disabled 就启用」的逻辑，
// 误禁用会在下一晚被悄悄撤销。这条用例目前只能靠阅读保证，
// 但它钉住了「已停用的账号不会被同步任务碰」这一行为。
func TestSync_NeverReEnables(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()}
	a := &fakeAccounts{} // 已被停用的账号不会出现在 BoundActiveUsers 里
	members := map[string]struct{}{"union-1": {}}

	n, err := newSyncer(s, fakeMembers{out: members}, a).RunOnce(context.Background())
	if err != nil || n != 0 || len(a.disabled) != 0 {
		t.Fatalf("同步不应有任何写操作：n=%d err=%v disabled=%v", n, err, a.disabled)
	}
}

// TestSync_MidwayFailureKeepsResultUnwritten 守住「中途失败不写成功标记」。
func TestSync_MidwayFailureKeepsResultUnwritten(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()}
	boom := errors.New("db down")
	a := &fakeAccounts{
		bound: []BoundAccount{
			{UserID: 1, Username: "a", UnionID: "gone-1"},
			{UserID: 2, Username: "b", UnionID: "gone-2"},
		},
		disableAfter: 1,
		disableErr:   boom,
	}
	members := map[string]struct{}{"union-stay": {}}

	_, err := newSyncer(s, fakeMembers{out: members}, a).RunOnce(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}
	if s.saved {
		t.Error("中途失败不能记成成功同步")
	}
}

// TestTick_SkipsOutsideSyncHour 守住「只在配置的小时跑」。
func TestTick_SkipsOutsideSyncHour(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()} // sync_hour = 2
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"x": {}}}, a)
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 5, 0, 0, 0, time.Local) }

	sy.tick(context.Background())
	if len(a.disabled) != 0 {
		t.Fatalf("非同步小时不应执行，实际 %v", a.disabled)
	}
}

// TestTick_SkipsWhenAlreadySyncedToday 守住「同一天不重复跑」。
//
// 变异哨兵：去掉 sameDay 判断，进程重启后同一晚会反复同步。
func TestTick_SkipsWhenAlreadySyncedToday(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()}
	at := time.Date(2026, 12, 11, 2, 30, 0, 0, time.Local)
	s.cfg.LastSyncAt = &at
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"x": {}}}, a)
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 2, 45, 0, 0, time.Local) }

	sy.tick(context.Background())
	if len(a.disabled) != 0 {
		t.Fatalf("今天已同步过不应再跑，实际 %v", a.disabled)
	}
}

// TestTick_RunsInSyncHour 守住正常调度路径真的会触发。
func TestTick_RunsInSyncHour(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"union-stay": {}}}, a)
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 2, 5, 0, 0, time.Local) }

	sy.tick(context.Background())
	if len(a.disabled) != 1 {
		t.Fatalf("同步小时应执行一次，实际停用 %v", a.disabled)
	}
}
