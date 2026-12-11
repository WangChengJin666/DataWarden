package dingtalk

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// SaveSyncResult 必须**回写 cfg**，否则「同一天不重复跑」只能靠手工构造
// LastSyncAt 来测，成功路径永远验证不到——替身不守 store 语义，上层断言就是空转。
func (f *fakeSettings) SaveSyncResult(_ context.Context, at time.Time, count int) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.saved, f.savedAt, f.savedCnt = true, at, count
	f.cfg.LastSyncAt = &at
	f.cfg.LastSyncCount = count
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
	bound    []BoundAccount
	disabled []string
	// attempted 记录**每一次**写调用（含没真改动的），用来断言「名单里的人
	// 完全没被碰过」——只看 disabled 的话，一个被调用过但返回 false 的账号
	// 与「从没调用过」无法区分。
	attempted []string
	// alreadyDisabled 里的 unionId 模拟 store 的 `status = 'active'` 条件没命中：
	// DisableByUnionID 必须返回 false，调用方据此跳过（不写审计、不计数）。
	alreadyDisabled map[string]bool
	disableErr      error
	disableAfter    int // 第 N 次调用后开始失败；0 表示从不失败
	calls           int
}

func (f *fakeAccounts) BoundActiveUsers(context.Context) ([]BoundAccount, error) {
	return f.bound, nil
}

func (f *fakeAccounts) DisableByUnionID(_ context.Context, unionID string) (bool, error) {
	f.calls++
	f.attempted = append(f.attempted, unionID)
	if f.disableAfter > 0 && f.calls > f.disableAfter {
		return false, f.disableErr
	}
	if f.alreadyDisabled[unionID] {
		return false, nil
	}
	f.disabled = append(f.disabled, unionID)
	return true, nil
}

func enabledSettings() model.DingTalkLoginSettings {
	return model.DingTalkLoginSettings{SyncEnabled: true, SyncHour: 2}
}

// syncedSettings 是「已经成功同步过一次」的配置。
//
// 正常停用路径必须用它：**第一次**同步只记录名单、不停用任何人（见 run 的
// fail-safe 3），拿 enabledSettings() 去测停用会恒真地什么都不发生。
func syncedSettings() model.DingTalkLoginSettings {
	c := enabledSettings()
	at := time.Date(2026, 12, 10, 2, 0, 0, 0, time.Local)
	c.LastSyncAt = &at
	c.LastSyncCount = 2
	return c
}

func newSyncer(s *fakeSettings, m MemberLister, a SyncAccountStore) *Syncer {
	return &Syncer{Settings: s, Members: m, Accounts: a}
}

// TestSync_DisabledWhenOff 守住「没开同步就什么都不做」。
func TestSync_DisabledWhenOff(t *testing.T) {
	s := &fakeSettings{cfg: model.DingTalkLoginSettings{SyncEnabled: false}}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	res, err := newSyncer(s, fakeMembers{out: map[string]struct{}{"x": {}}}, a).RunOnce(context.Background())
	if err != nil || res.Disabled != 0 || len(a.disabled) != 0 {
		t.Fatalf("未启用时不应有任何动作：n=%d err=%v disabled=%v", res.Disabled, err, a.disabled)
	}
}

// TestSync_RunNowIgnoresSwitch 守住手动入口**绕开**同步开关。
//
// 变异哨兵：让 RunNow 也走 `if !cfg.SyncEnabled { return }`，管理员关着开关点
// 「立即同步」会拿到 200 {"disabled":0}——「成功且什么都没做」，
// 会被读成「配置已验证通过」，而其实一个请求都没发出去。
//
// 注意夹具必须是「已经同步过一次」：新加的 fail-safe 3（首次同步只记录名单、
// 不停用任何人）同样作用于手动路径——手动入口绕开的是**开关**，不是首次保护。
// 拿 enabledSettings()（LastSyncAt 为 nil）来测，会恒真地什么都不停用。
func TestSync_RunNowIgnoresSwitch(t *testing.T) {
	cfg := syncedSettings()
	cfg.SyncEnabled = false // 开关关着：手动入口必须照跑
	s := &fakeSettings{cfg: cfg}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	members := map[string]struct{}{"union-stay": {}}

	res, err := newSyncer(s, fakeMembers{out: members}, a).RunNow(context.Background())
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	if len(a.disabled) != 1 || res.Disabled != 1 {
		t.Fatalf("手动同步必须真的拉名单并停用：res=%+v disabled=%v", res, a.disabled)
	}
}

// TestSync_ZeroChangeWhenListFails 是 fail-safe 1 的**独立**用例。
//
// 变异哨兵：把 run 里「拉取失败直接返回」改成继续走差集，
// 这条会红——拉不到名单时把所有人停用，是本功能最严重的事故形态。
func TestSync_ZeroChangeWhenListFails(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "union-1"}}}
	boom := errors.New("boom")

	res, err := newSyncer(s, fakeMembers{err: boom}, a).RunOnce(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}
	if res.Disabled != 0 || len(a.disabled) != 0 {
		t.Fatalf("拉取失败必须零改动：n=%d disabled=%v", res.Disabled, a.disabled)
	}
	if s.saved {
		t.Error("失败时不能写 last_sync_*，否则会污染下一次的骤降判据")
	}
}

// TestSync_ZeroChangeWhenListEmpty 是 fail-safe 2a 的**独立**用例。
//
// 变异哨兵：去掉「名单为空就拒」，接口回空列表时全员被停用。
func TestSync_ZeroChangeWhenListEmpty(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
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
	s := &fakeSettings{cfg: syncedSettings()}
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

// TestSync_FirstRunOnlyRecords 守住 fail-safe 3：第一次同步只记录名单，不停用任何人。
//
// 变异哨兵：去掉 `cfg.LastSyncAt == nil` 的分支。第一次没有「上次人数」可比，
// 骤降兜底形同虚设：应用只覆盖了部分部门时拿到的就是残缺名单，
// 按它停用会把一批在职的人关在门外，而这份残缺人数还会被写进 last_sync_count，
// 永久污染后续判据。
func TestSync_FirstRunOnlyRecords(t *testing.T) {
	s := &fakeSettings{cfg: enabledSettings()} // LastSyncAt 为 nil = 从未同步过
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	members := map[string]struct{}{"union-stay": {}}

	res, err := newSyncer(s, fakeMembers{out: members}, a).RunNow(context.Background())
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	if !res.FirstRun || res.Disabled != 0 || len(a.disabled) != 0 {
		t.Fatalf("首次同步必须零停用：res=%+v disabled=%v", res, a.disabled)
	}
	if !s.saved || s.savedCnt != 1 {
		t.Fatalf("首次同步必须记录在职人数，作为下一次骤降判据：saved=%v count=%d", s.saved, s.savedCnt)
	}
}

// TestSync_DisablesDeparted 守住正常路径：不在名单里的已绑定账号被停用。
func TestSync_DisablesDeparted(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{bound: []BoundAccount{
		{UserID: 1, Username: "在职", UnionID: "union-stay"},
		{UserID: 2, Username: "离职", UnionID: "union-gone"},
	}}
	members := map[string]struct{}{"union-stay": {}, "union-other": {}}

	var audited []string
	sy := newSyncer(s, fakeMembers{out: members}, a)
	sy.OnDisabled = func(_ context.Context, acc BoundAccount) { audited = append(audited, acc.Username) }
	sy.Now = func() time.Time { return time.Unix(1700000000, 0).UTC() }

	res, err := sy.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if res.Disabled != 1 || len(a.disabled) != 1 || a.disabled[0] != "union-gone" {
		t.Fatalf("应只停用离职账号，实际 n=%d disabled=%v", res.Disabled, a.disabled)
	}
	if len(audited) != 1 || audited[0] != "离职" {
		t.Fatalf("停用必须留痕，实际 %v", audited)
	}
	if !s.saved || s.savedCnt != 2 {
		t.Fatalf("成功同步必须记录人数，实际 saved=%v count=%d", s.saved, s.savedCnt)
	}
}

// TestSync_SkipsAlreadyDisabled 守住「没真改动就不计数、不留痕」。
//
// 变异哨兵：把 `if !changed { continue }` 去掉。store 的 DisableByUnionID 带
// `status = 'active'` 条件，命中 0 行返回 false——若调用方不看这个返回值，
// 一个已经被手工停用的账号会被再写一条「钉钉已离职」的审计，并被算进停用数。
func TestSync_SkipsAlreadyDisabled(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{
		bound:           []BoundAccount{{UserID: 1, Username: "已停用", UnionID: "gone"}},
		alreadyDisabled: map[string]bool{"gone": true},
	}
	members := map[string]struct{}{"union-stay": {}}

	var audited []string
	sy := newSyncer(s, fakeMembers{out: members}, a)
	sy.OnDisabled = func(_ context.Context, acc BoundAccount) { audited = append(audited, acc.Username) }

	res, err := sy.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if res.Disabled != 0 || len(a.disabled) != 0 || len(audited) != 0 {
		t.Fatalf("没真改动就不该计数与留痕：n=%d disabled=%v audited=%v", res.Disabled, a.disabled, audited)
	}
}

// TestSync_NeverReEnables 守住「不自动恢复」。
//
// 名单里有、但账号已经是 disabled 的人**不会**出现在 BoundActiveUsers 里
// （SQL 强制 `status = 'active'`），同步任务因此既看不到也碰不到他们。
// 这条用例钉住的是：同步对名单内的人不产生任何写调用——
// 将来有人加「名单里有就启用」的逻辑时，这里会先红。
func TestSync_NeverReEnables(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	// 替身按 SQL 语义只返回 active 的绑定账号：一个在名单里（在职），
	// 一个不在名单里（离职）。
	a := &fakeAccounts{bound: []BoundAccount{
		{UserID: 1, Username: "在职", UnionID: "union-stay"},
		{UserID: 2, Username: "离职", UnionID: "union-gone"},
	}}
	members := map[string]struct{}{"union-stay": {}}

	res, err := newSyncer(s, fakeMembers{out: members}, a).RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// 在职的那个人必须完全没被碰过：没有写调用、没有停用记录。
	if res.Disabled != 1 || len(a.disabled) != 1 || a.disabled[0] != "union-gone" {
		t.Fatalf("只应停用离职账号：n=%d disabled=%v", res.Disabled, a.disabled)
	}
	// 只看 disabled 不够：一个被写调用碰过但因 `status='active'` 没命中而返回
	// false 的账号，与「从没调用过」在 disabled 里长得一模一样。将来有人加
	// 「名单里有就启用 / 改回 active」的逻辑时，这里会先红。
	for _, id := range a.attempted {
		if id == "union-stay" {
			t.Fatalf("名单里的人不该被任何写调用碰过：attempted=%v", a.attempted)
		}
	}
}

// TestSync_ZeroChangeWhenBaselineBroken 守住「判据本身失效也要拒」。
//
// `LastSyncAt` 有值而 `LastSyncCount` 为 0，说明上次记录被手工改过或写坏了：
// 此时 `LastSyncCount > 0 && len(members)*2 < LastSyncCount` 整条形同虚设，
// 等于在没有任何基线的情况下按一份可能残缺的名单停用人。
//
// 变异哨兵：去掉 run 里 `LastSyncAt != nil && LastSyncCount <= 0` 那段，
// 这条会红——名单里的 union-1 会被当成离职停用。
func TestSync_ZeroChangeWhenBaselineBroken(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	s.cfg.LastSyncCount = 0 // 上次记录写坏了
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "union-1"}}}
	members := map[string]struct{}{"union-stay": {}}

	_, err := newSyncer(s, fakeMembers{out: members}, a).RunOnce(context.Background())
	if !errors.Is(err, ErrSyncSuspicious) {
		t.Fatalf("want ErrSyncSuspicious, got %v", err)
	}
	if len(a.disabled) != 0 {
		t.Fatalf("判据失效必须零改动，实际停用了 %v", a.disabled)
	}
	if s.saved {
		t.Error("判据失效时不能写 last_sync_*，否则会把 0 继续当成下一轮的基线")
	}
}

// TestSync_MidwayFailureKeepsResultUnwritten 守住「中途失败不写成功标记」。
func TestSync_MidwayFailureKeepsResultUnwritten(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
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
	s := &fakeSettings{cfg: syncedSettings()} // sync_hour = 2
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
	s := &fakeSettings{cfg: syncedSettings()}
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
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"union-stay": {}}}, a)
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 2, 5, 0, 0, time.Local) }

	sy.tick(context.Background())
	if len(a.disabled) != 1 {
		t.Fatalf("同步小时应执行一次，实际停用 %v", a.disabled)
	}
}

// TestTick_SkipsSecondRunSameDay 守住成功路径之后的同日去重。
//
// 与 TestTick_SkipsWhenAlreadySyncedToday 的区别：那条是手工摆 LastSyncAt，
// 这条是**真的跑成功一轮之后**再 tick 一次——靠 SaveSyncResult 回写 cfg 才测得到。
// 替身不回写的话，这条恒真。
func TestTick_SkipsSecondRunSameDay(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	s.cfg.LastSyncAt = nil // 从未同步过：让第一轮走「只记录」的首次路径
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"union-stay": {}}}, a)
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 2, 5, 0, 0, time.Local) }

	sy.tick(context.Background())
	if !s.saved {
		t.Fatal("第一轮应成功并写回 last_sync_at")
	}
	if len(a.disabled) != 0 {
		t.Fatalf("首次同步不停用任何人，实际 %v", a.disabled)
	}

	// 同一小时再 tick：今天已经同步过，不应再跑。
	sy.tick(context.Background())
	if s.savedCnt != 1 {
		t.Fatalf("同一天不应跑第二遍，savedCnt=%d", s.savedCnt)
	}
}

// TestSync_BusyRejectsSecondRun 守住互斥下沉到 run()。
//
// 互斥必须管住**所有**入口：手动 vs 定时是唯一会自动发生的并发组合，
// 只锁手动入口，两轮仍会交错写 last_sync_* 与逐条停用审计。
//
// 变异哨兵：把 run() 开头的 `if !s.mu.TryLock()` 去掉，这条会红。
func TestSync_BusyRejectsSecondRun(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"union-stay": {}}}, a)
	sy.mu.Lock()
	defer sy.mu.Unlock()

	if _, err := sy.RunOnce(context.Background()); !errors.Is(err, ErrSyncBusy) {
		t.Fatalf("定时入口应报忙，实际 %v", err)
	}
	if _, err := sy.RunNow(context.Background()); !errors.Is(err, ErrSyncBusy) {
		t.Fatalf("手动入口应报忙，实际 %v", err)
	}
	if len(a.attempted) != 0 || len(a.disabled) != 0 {
		t.Fatalf("忙的时候一个账号都不该碰：attempted=%v disabled=%v", a.attempted, a.disabled)
	}
}

// TestSync_SyncRunningReflectsState 守住 SyncRunning 如实回答「后台有没有在跑」。
//
// 前端超时断开后必须靠它判断同步到底跑没跑；接口若一律说「没有执行」，
// 而后台其实在停用人，管理员会照着去钉钉后台重查凭据。
//
// 变异哨兵：把 run() 里的 s.running.Store(true) / defer Store(false) 去掉，
// 这条会红。
func TestSync_SyncRunningReflectsState(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"union-stay": {}}}, a)

	var midRun bool
	var midAt time.Time
	sy.OnDisabled = func(_ context.Context, _ BoundAccount) {
		running, at := sy.SyncRunning()
		if running {
			midRun, midAt = true, at
		}
	}

	if _, err := sy.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !midRun || midAt.IsZero() {
		t.Fatalf("跑的过程中必须报告正在运行：running=%v at=%v", midRun, midAt)
	}
	if running, _ := sy.SyncRunning(); running {
		t.Fatal("跑完必须报告不在跑")
	}
}

// ctxProbeMembers 记录 run() 拿到的 ctx 有没有 deadline。
type ctxProbeMembers struct {
	out     map[string]struct{}
	hasDead bool
}

func (f *ctxProbeMembers) ListActiveUnionIDs(ctx context.Context) (map[string]struct{}, error) {
	_, f.hasDead = ctx.Deadline()
	return f.out, nil
}

// TestTick_RunOnceGetsDeadline 守住定时那一轮自带超时。
//
// 定时路径用的是**根 ctx**（进程活多久它就活多久）：拉取一旦卡死（钉钉不响应、
// 连接挂死），这一轮会永远占着互斥锁，手动同步与之后每一分钟的 tick 都只会拿到
// ErrSyncBusy，而没有任何地方会报出「定时同步卡住了」。
//
// 变异哨兵：把 tick 里传给 RunOnce 的 runCtx 改回 ctx，这条会红。
func TestTick_RunOnceGetsDeadline(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	m := &ctxProbeMembers{out: map[string]struct{}{"union-stay": {}}}
	sy := newSyncer(s, m, a)
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 2, 5, 0, 0, time.Local) }

	sy.tick(context.Background())
	if !m.hasDead {
		t.Fatal("定时那一轮必须自带 deadline，否则卡死时会永久占着互斥锁")
	}
}

// TestSync_ResetBaselineRejectsWhileRunning 守住重置与同步共用同一把锁。
//
// 变异哨兵：把 ResetBaseline 里的 `if !s.mu.TryLock()` 去掉，这条会红。
func TestSync_ResetBaselineRejectsWhileRunning(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"x": {}}}, a)

	sy.mu.Lock()
	called := false
	err := sy.ResetBaseline(context.Background(), func(context.Context) error {
		called = true
		return nil
	})
	sy.mu.Unlock()

	if !errors.Is(err, ErrSyncBusy) {
		t.Fatalf("有同步在跑时必须报忙，实际 %v", err)
	}
	if called {
		t.Fatal("忙的时候不能执行重置")
	}
}

// TestSync_ResetBaselineHoldsLock 守住重置**是在锁内**执行的。
//
// 「先查 SyncRunning 再写库」是 check-then-act：定时 tick 可以插在查询与 UPDATE
// 之间启动，把刚清掉的基线用旧名单写回去——管理员看到「重置成功」，下一轮却仍然
// 按旧基线被拦下。这条从锁的外部观察：重置回调执行期间，同一把锁必须已被占用。
//
// 变异哨兵：把 ResetBaseline 里的 TryLock / defer Unlock 去掉，这条会红。
func TestSync_ResetBaselineHoldsLock(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"x": {}}}, a)

	ran, lockedInside := false, false
	if err := sy.ResetBaseline(context.Background(), func(context.Context) error {
		ran = true
		// 回调执行期间同一把锁必须已被占用：能再拿到就说明没持锁。
		if sy.mu.TryLock() {
			sy.mu.Unlock()
			lockedInside = false
		} else {
			lockedInside = true
		}
		return nil
	}); err != nil {
		t.Fatalf("ResetBaseline: %v", err)
	}
	if !ran {
		t.Fatal("必须真的执行重置回调")
	}
	if !lockedInside {
		t.Fatal("重置必须在持锁状态下执行，否则定时 tick 可以插进来把基线写回去")
	}
	// 返回后锁必须已释放，否则之后的同步会永久报忙。
	if !sy.mu.TryLock() {
		t.Fatal("ResetBaseline 返回后必须释放锁")
	}
	sy.mu.Unlock()
}

// TestTick_LogsWhenManualSyncHeldLong 守住「忙时静默」有上限。
//
// 忙时静默跳过是对的（不算失败，下一分钟再试），但不能永远静默：手动那一轮最长
// 10 分钟，这段时间里每一条日志都被吞掉，运维会以为定时同步根本没配。
//
// 变异哨兵：把 tick 里 `s.now().Sub(at) > dingtalkBusyWarnAfter` 那个条件去掉，
// 这条会因为找不到日志而红。
func TestTick_LogsWhenManualSyncHeldLong(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"x": {}}}, a)
	now := time.Date(2026, 12, 11, 2, 30, 0, 0, time.Local)
	sy.Now = func() time.Time { return now }
	var logs []string
	sy.Logf = func(f string, args ...any) { logs = append(logs, fmt.Sprintf(f, args...)) }

	// 手动那一轮已经占了 20 分钟的锁（超过 dingtalkBusyWarnAfter = 10 分钟）。
	sy.mu.Lock()
	sy.startedAt.Store(now.Add(-20 * time.Minute).UnixNano())
	sy.running.Store(true)
	sy.tick(context.Background())
	sy.running.Store(false)
	sy.mu.Unlock()

	found := false
	for _, l := range logs {
		if strings.Contains(l, "继续跳过") {
			found = true
		}
	}
	if !found {
		t.Fatalf("占锁超过阈值必须打日志说明定时同步为什么没跑：%v", logs)
	}
}

// TestSync_ResetBaselineReportsRunning 守住重置期间 SyncRunning 如实回答。
//
// 不置 running 的话：GET 的 sync_running 会在「正在重置」时回答「没在跑」，
// 第二个管理员拿到的 409 也会说成「已有一次离职同步正在进行」——而此刻根本没有
// 同步在跑，只有一次重置。
//
// 变异哨兵：把 ResetBaseline 里的 s.running.Store(true) / defer Store(false) 去掉，
// 这条会红。
func TestSync_ResetBaselineReportsRunning(t *testing.T) {
	sy := newSyncer(&fakeSettings{cfg: syncedSettings()},
		fakeMembers{out: map[string]struct{}{"x": {}}}, &fakeAccounts{})

	var running bool
	var at time.Time
	if err := sy.ResetBaseline(context.Background(), func(context.Context) error {
		running, at = sy.SyncRunning()
		return nil
	}); err != nil {
		t.Fatalf("ResetBaseline: %v", err)
	}
	if !running || at.IsZero() {
		t.Fatalf("重置期间必须报告正在运行：running=%v at=%v", running, at)
	}
	if r, _ := sy.SyncRunning(); r {
		t.Fatal("重置结束必须报告不在跑")
	}
}

// ctxProbeSettings 逐次记录**读配置**拿到的 ctx 有没有 deadline。
//
// **必须记全部而不是只记最后一次**：tick 自己读一次（要守的就是这一次），
// 随后 RunOnce 内部还会用带 deadline 的 runCtx 再读一次——只记最后一次的话，
// tick 那一次无论有没有超时都测不出来（实测踩过：把 tick 的超时去掉，用例照样绿）。
type ctxProbeSettings struct {
	fakeSettings
	deadlines []bool
}

func (p *ctxProbeSettings) GetSettings(ctx context.Context) (*model.DingTalkLoginSettings, error) {
	_, has := ctx.Deadline()
	p.deadlines = append(p.deadlines, has)
	c := p.cfg
	return &c, nil
}

// TestTick_GetSettingsGetsDeadline 守住 tick 里读配置也自带超时。
//
// 这是每一分钟都会执行的第一步，用的是**根 ctx**：读配置一旦卡死（库连接挂死），
// RunDaily 就永久停在这一次调用上，之后每一条 tick 都不会被执行，
// 而没有任何日志能说明「定时任务为什么不跑了」。与 purge / RunOnce 同一理由。
//
// 变异哨兵：把 tick 里传给 GetSettings 的 settingsCtx 改回 ctx，这条会红。
func TestTick_GetSettingsGetsDeadline(t *testing.T) {
	s := &ctxProbeSettings{fakeSettings: fakeSettings{cfg: syncedSettings()}}
	sy := &Syncer{Settings: s, Members: fakeMembers{out: map[string]struct{}{"x": {}}}, Accounts: &fakeAccounts{}}
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 2, 5, 0, 0, time.Local) }

	sy.tick(context.Background())
	if len(s.deadlines) == 0 {
		t.Fatal("tick 必须真的读过配置")
	}
	// 第一次就是 tick 自己那一次；后面的是 RunOnce 内部用 runCtx 读的。
	if !s.deadlines[0] {
		t.Fatalf("tick 读配置必须自带 deadline，否则卡住会让 RunDaily 永久阻塞且零日志：%v", s.deadlines)
	}
}

// TestSync_ResetBaselineGetsDeadline 守住持锁执行的那条 UPDATE 自带超时。
//
// 重置是在**持互斥锁**的状态下执行的：这条 UPDATE 一旦卡住，手动同步与之后
// 每一分钟的定时同步都只会拿到 ErrSyncBusy，而没有任何地方会报出「重置卡住了」。
// 请求 ctx 只在客户端断开时取消，给不了上限。
//
// 变异哨兵：把 ResetBaseline 里传给 reset 的 resetCtx 改回 ctx，这条会红。
func TestSync_ResetBaselineGetsDeadline(t *testing.T) {
	sy := newSyncer(&fakeSettings{cfg: syncedSettings()},
		fakeMembers{out: map[string]struct{}{"x": {}}}, &fakeAccounts{})

	hasDead := false
	if err := sy.ResetBaseline(context.Background(), func(ctx context.Context) error {
		_, hasDead = ctx.Deadline()
		return nil
	}); err != nil {
		t.Fatalf("ResetBaseline: %v", err)
	}
	if !hasDead {
		t.Fatal("持锁执行的重置必须自带 deadline，否则卡住会永久占着互斥锁")
	}
}

// TestSync_ResetBaselineReportsResetBusy 守住「锁被另一个重置占着」与
// 「锁被一轮同步占着」能被区分开。
//
// 两者给管理员的指引完全不同：同步在跑要「等它结束」，重置在跑只要「稍后重试」。
// 共用一个哨兵会让第二个管理员对着「已有一次离职同步正在进行」去审计里
// 找一条根本不存在的同步记录。
//
// 变异哨兵：把 ResetBaseline 里 `if s.resetting.Load() { return ErrResetBusy }`
// 去掉（或把 defer 里的 resetting.Store(false) 去掉），这条会红。
func TestSync_ResetBaselineReportsResetBusy(t *testing.T) {
	sy := newSyncer(&fakeSettings{cfg: syncedSettings()},
		fakeMembers{out: map[string]struct{}{"x": {}}}, &fakeAccounts{})

	// 模拟「另一个重置正在持锁」。
	sy.mu.Lock()
	sy.resetting.Store(true)
	err := sy.ResetBaseline(context.Background(), func(context.Context) error { return nil })
	sy.resetting.Store(false)
	sy.mu.Unlock()

	if !errors.Is(err, ErrResetBusy) {
		t.Fatalf("锁被另一个重置占着时必须回 ErrResetBusy，实际 %v", err)
	}
	if errors.Is(err, ErrSyncBusy) {
		t.Fatal("ErrResetBusy 不该同时满足 ErrSyncBusy，否则 handler 无法区分")
	}
}

// TestSync_ResetBaselineClearsResetting 守住重置结束后 resetting 归零。
//
// 不归零的话，之后每一次「锁被同步占着」都会被误报成「锁被重置占着」。
//
// 变异哨兵：把 ResetBaseline 的 defer 里的 `s.resetting.Store(false)` 去掉，这条会红。
func TestSync_ResetBaselineClearsResetting(t *testing.T) {
	sy := newSyncer(&fakeSettings{cfg: syncedSettings()},
		fakeMembers{out: map[string]struct{}{"x": {}}}, &fakeAccounts{})

	if err := sy.ResetBaseline(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("ResetBaseline: %v", err)
	}
	if sy.resetting.Load() {
		t.Fatal("重置结束后 resetting 必须归零")
	}
	// 归零之后，锁被同步占着时要回 ErrSyncBusy 而不是 ErrResetBusy。
	sy.mu.Lock()
	err := sy.ResetBaseline(context.Background(), func(context.Context) error { return nil })
	sy.mu.Unlock()
	if !errors.Is(err, ErrSyncBusy) {
		t.Fatalf("锁被同步占着时必须回 ErrSyncBusy，实际 %v", err)
	}
}

// ctxProbePurger 记录清理拿到的 ctx 有没有 deadline。
type ctxProbePurger struct{ hasDead bool }

func (p *ctxProbePurger) PurgeExpiredStates(ctx context.Context) (int64, error) {
	_, p.hasDead = ctx.Deadline()
	return 0, nil
}

// TestTick_PurgeGetsDeadline 守住清理过期 state 也自带超时。
//
// 它跑在 tick 里、用的是根 ctx：一旦卡住（库连接挂死），RunDaily 会永久停在这一次
// 调用上，之后每一条 tick 都不会被执行，而没有任何日志能说明「定时任务为什么不跑了」。
//
// 变异哨兵：把 tick 里传给 PurgeExpiredStates 的 purgeCtx 改回 ctx，这条会红。
func TestTick_PurgeGetsDeadline(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	p := &ctxProbePurger{}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"union-stay": {}}}, a)
	sy.Purges = p
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 2, 5, 0, 0, time.Local) }

	sy.tick(context.Background())
	if !p.hasDead {
		t.Fatal("清理过期 state 必须自带 deadline，否则卡住会让 RunDaily 永久阻塞且零日志")
	}
}

// TestSync_ResettingReflectsState 守住 Resetting() 如实回答「锁是被重置占着的」。
//
// SyncRunning 对同步与重置都回答 true：没有这个查询，页面与 409 文案会把
// 「正在重置」说成「已有一次离职同步正在进行」，管理员会跑去审计里找一条
// 根本不存在的同步记录。
//
// 变异哨兵：把 ResetBaseline 里的 `s.resetting.Store(true)` 去掉，这条会红。
func TestSync_ResettingReflectsState(t *testing.T) {
	sy := newSyncer(&fakeSettings{cfg: syncedSettings()},
		fakeMembers{out: map[string]struct{}{"x": {}}}, &fakeAccounts{})

	var midReset bool
	if err := sy.ResetBaseline(context.Background(), func(context.Context) error {
		midReset = sy.Resetting()
		return nil
	}); err != nil {
		t.Fatalf("ResetBaseline: %v", err)
	}
	if !midReset {
		t.Fatal("重置持锁期间 Resetting() 必须为真")
	}
	if sy.Resetting() {
		t.Fatal("重置结束后 Resetting() 必须为假")
	}
}

// TestRunOnce_ReportsSkippedWhenSwitchOff 守住「因开关关闭而跳过」与
// 「跑完了、恰好没人离职」能被区分开。
//
// 变异哨兵：把 run() 里跳过分支的 `Skipped: true` 去掉，这条会红。
func TestRunOnce_ReportsSkippedWhenSwitchOff(t *testing.T) {
	s := &fakeSettings{cfg: model.DingTalkLoginSettings{SyncEnabled: false}}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"x": {}}}, a)

	res, err := sy.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !res.Skipped {
		t.Fatalf("开关关闭时必须如实报告跳过，实际 %+v", res)
	}
	if len(a.attempted) != 0 {
		t.Fatalf("跳过时一个账号都不该碰：%v", a.attempted)
	}
}

// flippingSettings 在第 offAfter 次读取之后把「每天同步」开关翻成关闭，
// 模拟「tick 读完配置之后、run() 再读之前，管理员把开关关了」。
type flippingSettings struct {
	fakeSettings
	calls    int
	offAfter int
}

func (f *flippingSettings) GetSettings(context.Context) (*model.DingTalkLoginSettings, error) {
	f.calls++
	c := f.cfg
	if f.calls > f.offAfter {
		c.SyncEnabled = false
	}
	return &c, nil
}

// TestTick_LogsSkipWhenSwitchTurnedOffMidTick 守住 tick 不会把「跳过」说成
// 「停用 0 个账号」。
//
// tick 开头已经读过一遍配置（开关是开的），run() 内部还会再读一次；两次之间
// 管理员把开关关掉的话，run() 直接返回。不分流的话 tick 会打出一条
// 「disabled 0 account(s)」，读起来像「同步正常、恰好没人离职」。
//
// 变异哨兵：把 tick 里的 `if res.Skipped` 分支去掉（或把 run() 的 Skipped 去掉），
// 这条会红。
func TestTick_LogsSkipWhenSwitchTurnedOffMidTick(t *testing.T) {
	s := &flippingSettings{fakeSettings: fakeSettings{cfg: syncedSettings()}, offAfter: 1}
	a := &fakeAccounts{bound: []BoundAccount{{UserID: 1, Username: "u", UnionID: "gone"}}}
	// 直接构造：newSyncer 的形参是 *fakeSettings，而这里要的是会翻转开关的替身。
	sy := &Syncer{Settings: s, Members: fakeMembers{out: map[string]struct{}{"union-stay": {}}}, Accounts: a}
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 2, 5, 0, 0, time.Local) }
	var logs []string
	sy.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	sy.tick(context.Background())

	if len(a.attempted) != 0 {
		t.Fatalf("开关已关，这一轮不该碰任何账号：%v", a.attempted)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "开关") {
		t.Fatalf("必须有一条说明「因开关关闭而跳过」的日志，实际：%s", joined)
	}
	if strings.Contains(joined, "disabled 0 account(s)") {
		t.Fatalf("跳过不能被记成「停用 0 个账号」，实际：%s", joined)
	}
}

// TestTick_BusyDueToResetSaysReset 守住「锁被重置占着」时 tick 不说成手动同步。
//
// 变异哨兵：把 tick 里 `if s.Resetting()` 那个分支去掉，这条会红
// （SyncRunning 此时为假，日志会一条都不打）。
func TestTick_BusyDueToResetSaysReset(t *testing.T) {
	s := &fakeSettings{cfg: syncedSettings()}
	sy := newSyncer(s, fakeMembers{out: map[string]struct{}{"x": {}}}, &fakeAccounts{})
	sy.Now = func() time.Time { return time.Date(2026, 12, 11, 2, 5, 0, 0, time.Local) }
	var logs []string
	sy.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	sy.mu.Lock()
	sy.resetting.Store(true)
	sy.tick(context.Background())
	sy.resetting.Store(false)
	sy.mu.Unlock()

	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "基线重置") {
		t.Fatalf("锁被重置占着时必须如实说明，实际：%s", joined)
	}
}
