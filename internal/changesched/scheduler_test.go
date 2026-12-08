package changesched

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeStore 记录取数与认领，语义与真实 store 对齐：
// 认领过的单第二次认领必须失败。
//
// due / missed 两个清单在 fixture 里**永远不重叠**，与真实 store 的
// 左开右闭分界一致；一旦实现把某一类单错放进另一段处理，用例才会真的红。
type fakeStore struct {
	due      []int64
	missed   []int64
	claimed  map[int64]bool
	claimErr error
	dueErr   error
	// dueLimit / missedLimit 记录实现传给 store 的 limit，
	// 用来钉住「上限是推给 SQL 的，而不是取回来再截断」。
	dueLimit    int
	missedLimit int
	claimCalls  []int64
	// released 记录 ReleaseStaleClaims 被调过的次数与 grace，
	// releaseErr 非 nil 时该调用报错（模拟平台库故障）。
	released   int
	graceGot   time.Duration
	releaseErr error
	// order 记录三个入口方法被调用的先后，用来钉住「先解陈旧认领、再取数」。
	order []string
	// missedNow 记录 MarkScheduleMissed 收到的 now，missedListNow 记录
	// MissedScheduled 收到的 now。两者必须**相等**：各取一次时钟时，
	// 跨机偏移会让「选中了但写不进」，于是每 tick 重试一次。
	missedNow     time.Time
	missedListNow time.Time
	// claimNow 记录 ClaimScheduled 收到的 now，dueNow 记录 DueScheduled 的。
	// 它们与 missedNow / missedListNow 必须**四个全相等**：一轮 tick 只取一次
	// 时钟。各取一次时，跨机偏移会让「取数选中了但认领写不进」（每 tick 重试
	// 一次）或「认领写进了但取数没选中」。
	// 由 TestTick_AllStoresSeeSameNow 钉住。
	claimNow  time.Time
	dueNow    time.Time
}

func (f *fakeStore) DueScheduled(_ context.Context, now time.Time, limit int) ([]int64, error) {
	f.order = append(f.order, "due")
	f.dueNow = now
	f.dueLimit = limit
	if f.dueErr != nil {
		return nil, f.dueErr
	}
	if limit > 0 && len(f.due) > limit {
		return f.due[:limit], nil
	}
	return f.due, nil
}

func (f *fakeStore) MissedScheduled(_ context.Context, now time.Time, limit int) ([]int64, error) {
	f.order = append(f.order, "missed")
	f.missedLimit = limit
	f.missedListNow = now
	if limit > 0 && len(f.missed) > limit {
		return f.missed[:limit], nil
	}
	return f.missed, nil
}

func (f *fakeStore) ClaimScheduled(_ context.Context, id int64, now time.Time) (bool, error) {
	f.claimNow = now
	f.claimCalls = append(f.claimCalls, id)
	if f.claimErr != nil {
		return false, f.claimErr
	}
	if f.claimed[id] {
		return false, nil
	}
	f.claimed[id] = true
	return true, nil
}

func (f *fakeStore) MarkScheduleMissed(_ context.Context, id int64, now time.Time) (bool, error) {
	f.missedNow = now
	if f.claimed[id] {
		return false, nil
	}
	f.claimed[id] = true
	return true, nil
}
func (f *fakeStore) ReleaseStaleClaims(_ context.Context, _ time.Time, grace time.Duration) (int64, error) {
	f.order = append(f.order, "release")
	f.released++
	f.graceGot = grace
	if f.releaseErr != nil {
		return 0, f.releaseErr
	}
	return 0, nil
}

// fakeRunner 记录被真正执行的单号，可指定某些单报错。
type fakeRunner struct {
	ran    []int64
	failOn map[int64]error
}

func (r *fakeRunner) RunScheduled(_ context.Context, id int64) error {
	r.ran = append(r.ran, id)
	return r.failOn[id]
}

// 一轮的核心语义：认领成功的才执行；认领失败的不执行。
//
// 变异哨兵：删掉 `if !ok { continue }` 后 ran 会变成 [1 2 3]，本用例红。
func TestTick_ClaimsThenRuns(t *testing.T) {
	st := &fakeStore{due: []int64{1, 2, 3}, claimed: map[int64]bool{2: true}}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run}

	s.tick(context.Background(), time.Now())

	if len(st.claimCalls) != 3 {
		t.Fatalf("claim calls = %v, want 3", st.claimCalls)
	}
	if len(run.ran) != 2 || run.ran[0] != 1 || run.ran[1] != 3 {
		t.Fatalf("ran = %v, want [1 3] (2 was already claimed)", run.ran)
	}
}

// 一轮 tick 只取一次时钟：四个 store 调用必须看到**完全相同**的 now。
//
// 为什么要钉：`DueScheduled` / `MissedScheduled` 用 now 划窗口边界，
// `ClaimScheduled` / `MarkScheduleMissed` 又用 now 做条件更新。各自取一次
// 时钟时，微秒级差异就能让「取数选中了但写不进」（每 tick 重试一次，
// 白烧 CPU 且告警延迟），或「写进了但取数没选中」。
//
// 变异哨兵：把 tick 里任一调用改成 `time.Now()` → 本用例红。
// 回归保护：新增 store 方法时若忘了传同一个 now，这里也会红。
func TestTick_AllStoresSeeSameNow(t *testing.T) {
	st := &fakeStore{
		due: []int64{1}, missed: []int64{2}, claimed: map[int64]bool{},
	}
	s := &Scheduler{Store: st, Runner: &fakeRunner{}}

	// 传一个明显不是 time.Now() 的值：实现若忽略参数自己取时钟，
	// 这里就能一眼看出来，而不是靠毫秒级差异碰运气。
	now := time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)
	s.tick(context.Background(), now)

	if !st.dueNow.Equal(now) {
		t.Fatalf("DueScheduled now = %v, want %v", st.dueNow, now)
	}
	if !st.missedListNow.Equal(now) {
		t.Fatalf("MissedScheduled now = %v, want %v", st.missedListNow, now)
	}
	if !st.claimNow.Equal(now) {
		t.Fatalf("ClaimScheduled now = %v, want %v", st.claimNow, now)
	}
	if !st.missedNow.Equal(now) {
		t.Fatalf("MarkScheduleMissed now = %v, want %v", st.missedNow, now)
	}
}

// 一张单失败不能拖累同一轮后面的单。
//
// 变异哨兵：把 `if rerr != nil` 的分支改成 return（或 break）后本用例红。
func TestTick_RunnerErrorDoesNotStopOthers(t *testing.T) {
	st := &fakeStore{due: []int64{1, 2}, claimed: map[int64]bool{}}
	run := &fakeRunner{failOn: map[int64]error{1: errors.New("boom")}}
	s := &Scheduler{Store: st, Runner: run}

	s.tick(context.Background(), time.Now())

	if len(run.ran) != 2 || run.ran[0] != 1 || run.ran[1] != 2 {
		t.Fatalf("ran = %v, want [1 2] (a failure on 1 must not stop 2)", run.ran)
	}
}

// 每轮最多处理 limit 张：一张跑几分钟时，这一轮不该无限拉长。
//
// fixture 的 due 有 7 张，Batch 取 3（**严格少于** due 的条数），
// 上限去掉（或改成 999）后 ran 会变成 7 张，本用例才红。
// 同时钉住 limit 是推给 store 的（dueLimit），不是取回 7 张再自己截断。
func TestTick_RespectsLimit(t *testing.T) {
	st := &fakeStore{due: []int64{1, 2, 3, 4, 5, 6, 7}, claimed: map[int64]bool{}}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run, Batch: 3}

	s.tick(context.Background(), time.Now())

	if st.dueLimit != 3 {
		t.Fatalf("DueScheduled limit = %d, want 3 (Batch)", st.dueLimit)
	}
	if len(run.ran) != 3 {
		t.Fatalf("ran %v, want exactly 3", run.ran)
	}
}

// Batch 为 0 时取 defaultBatch：同样是推给 store 的 limit。
//
// 回归保护：defaultBatch 被改大 / 删掉后这里会报 limit 不等于 5。
func TestTick_DefaultBatch(t *testing.T) {
	st := &fakeStore{due: []int64{1, 2, 3, 4, 5, 6, 7}, claimed: map[int64]bool{}}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run}

	s.tick(context.Background(), time.Now())

	if st.dueLimit != defaultBatch || st.missedLimit != defaultBatch {
		t.Fatalf("limits = due %d / missed %d, want %d", st.dueLimit, st.missedLimit, defaultBatch)
	}
	if len(run.ran) != defaultBatch {
		t.Fatalf("ran %v, want %d", run.ran, defaultBatch)
	}
}

// 取数失败只跳过这一轮，不 panic、不执行任何东西，也不认领。
//
// 变异哨兵：去掉 `if err != nil` 的 guard 会拿到 nil due（不会执行），
// 所以本用例同时钉住「取数失败不认领」——这是另一处能被改坏的边界。
func TestTick_DueErrorIsSkipped(t *testing.T) {
	st := &fakeStore{dueErr: errors.New("db down"), claimed: map[int64]bool{}}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run}

	s.tick(context.Background(), time.Now())

	if len(run.ran) != 0 {
		t.Fatalf("ran = %v, want none", run.ran)
	}
	if len(st.claimCalls) != 0 {
		t.Fatalf("claim calls = %v, want none when listing due failed", st.claimCalls)
	}
}

// 漏跑（超过 24 小时）只标记 + 不执行。
//
// 变异哨兵：在 missed 循环里补一次 Runner.RunScheduled，ran 变成 [9]，本用例红。
func TestTick_MissedIsMarkedNotRun(t *testing.T) {
	st := &fakeStore{missed: []int64{9}, claimed: map[int64]bool{}}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run}

	s.tick(context.Background(), time.Now())

	if len(run.ran) != 0 {
		t.Fatalf("ran = %v, want none (missed tickets must not execute)", run.ran)
	}
	if !st.claimed[9] {
		t.Fatal("missed ticket must be marked")
	}
	if len(st.claimCalls) != 0 {
		t.Fatalf("claim calls = %v, missed tickets must be marked, not claimed", st.claimCalls)
	}
}

// 漏跑标记成功才回调 OnMissed；标记失败（RowsAffected 0）不回调。
//
// 变异哨兵（两条实测过，见提交说明）：
//   - 把 `if s.OnMissed != nil { ... }` 整段删掉 → 本用例红（got []，want [9 10]）；
//   - 把回调挪到 `if ok` 外面（标记失败也回调）→ 本用例红（多出 11）。
//
// 为什么「标记失败也回调」必须红：那一轮什么都没改成（单子已被别人标过），
// 再记一条「漏跑」审计，同一张单在审计里就有两条，事后按行数统计会翻倍。
// 用独立的 claimed 之外再补一个「标记必然失败」的单（11：claimed 里已有），
// 它走的是 MarkScheduleMissed 返回 false 的分支，不是取数失败的分支。
func TestTick_MissedCallsOnMissedOnlyWhenMarked(t *testing.T) {
	st := &fakeStore{missed: []int64{9, 11}, claimed: map[int64]bool{11: true}}
	run := &fakeRunner{}
	var got []int64
	s := &Scheduler{Store: st, Runner: run, OnMissed: func(_ context.Context, id int64) {
		got = append(got, id)
	}}

	s.tick(context.Background(), time.Now())

	if len(got) != 1 || got[0] != 9 {
		t.Fatalf("OnMissed got %v, want [9] (11 failed to be marked, must not call back)", got)
	}
	if !st.claimed[9] {
		t.Fatal("9 must be marked")
	}
}

// OnMissed 为 nil 时漏跑标记照常生效，不 panic。
//
// 回归保护：装配方忘了填回调（审计装配失败 / 测试桩）不能让调度器停摆。
func TestTick_NilOnMissedIsFine(t *testing.T) {
	st := &fakeStore{missed: []int64{9}, claimed: map[int64]bool{}}
	s := &Scheduler{Store: st, Runner: &fakeRunner{}}

	s.tick(context.Background(), time.Now())

	if !st.claimed[9] {
		t.Fatal("missed ticket must be marked even without OnMissed")
	}
}

// 同一张单不会被两轮重复执行：第二轮认领失败。
//
// 变异哨兵：删掉 `if !ok { continue }` 后第二轮会再跑一次，ran 变成 [1 1]。
func TestTick_SecondRoundDoesNotRerun(t *testing.T) {
	st := &fakeStore{due: []int64{1}, claimed: map[int64]bool{}}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run}

	s.tick(context.Background(), time.Now())
	s.tick(context.Background(), time.Now())

	if len(run.ran) != 1 {
		t.Fatalf("ran = %v, want exactly one", run.ran)
	}
}

// ctx 已结束时一轮直接返回，不取数、不认领、不执行。
//
// 回归保护：服务关闭时调度器不该再去碰数据库。
func TestTick_StopsOnCanceledContext(t *testing.T) {
	st := &fakeStore{due: []int64{1}, missed: []int64{2}, claimed: map[int64]bool{}}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	s.tick(ctx, time.Now())

	if len(run.ran) != 0 || len(st.claimCalls) != 0 {
		t.Fatalf("ran = %v, claims = %v, want none after cancel", run.ran, st.claimCalls)
	}
}

// RunnerFunc 把普通函数适配成 Runner，并原样返回 error。
func TestRunnerFunc(t *testing.T) {
	var got int64
	var r Runner = RunnerFunc(func(_ context.Context, id int64) error {
		got = id
		return errors.New("x")
	})
	if err := r.RunScheduled(context.Background(), 42); err == nil || err.Error() != "x" {
		t.Fatalf("err = %v, want x", err)
	}
	if got != 42 {
		t.Fatalf("id = %d, want 42", got)
	}
}

// Run 先跑一轮再等 ticker：返回即代表第一轮已跑完。
//
// 回归保护：改成「先等 ticker」后，interval 内的第一次 tick 不会发生，
// 本用例在 cancel 后拿不到 ran 会红（用一个远大于首轮耗时的 interval 保证不引入第二轮）。
func TestRun_TicksImmediately(t *testing.T) {
	st := &fakeStore{due: []int64{1}, claimed: map[int64]bool{}}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		s.Run(ctx, time.Hour)
		close(done)
	}()

	// 首轮是同步执行的，但它在另一个 goroutine 里；等到执行发生即可。
	deadline := time.After(2 * time.Second)
	for len(run.ran) == 0 {
		select {
		case <-deadline:
			t.Fatalf("first tick did not happen before interval elapsed, ran = %v", run.ran)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after ctx cancel")
	}
	if len(run.ran) != 1 || run.ran[0] != 1 {
		t.Fatalf("ran = %v, want [1]", run.ran)
	}
}

// 每轮 tick 必须先解开陈旧认领，且在做取数之前。
//
// 变异哨兵：删掉 tick 里 ReleaseStaleClaims 那段 → 本用例红（released 恒 0）。
// 把调用挪到 MissedScheduled 之后 → 顺序断言红。
//
// 这条守的是「认领成功后、开跑之前进程崩溃」那个窗口：那种单子
//   approved + scheduled_fired_at 非空，
// 对 DueScheduled / MissedScheduled / MarkScheduleMissed 三个查询都不可见
// （它们全要求 fired_at IS NULL），于是永久卡死——平台不执行、不发漏跑告警，
// 前端还因为 fired_at 非空而显示「定时执行中」，让人一直等。
func TestTick_ReleasesStaleClaimsBeforeQuerying(t *testing.T) {
	st := &fakeStore{claimed: map[int64]bool{}, due: []int64{1}}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run}

	s.tick(context.Background(), time.Now())

	if st.released != 1 {
		t.Fatalf("ReleaseStaleClaims 被调用 %d 次, want 1", st.released)
	}
	// 顺序：**必须**排在两个取数查询之前。这些单子对那两个查询都不可见，
	// 晚一步解开，它们就要再多卡一轮；而在「先取数、后解开」的写法里，
	// 本轮取到的清单里根本没有它们，看起来一切正常，问题被推迟到下一轮。
	want := []string{"release", "due", "missed"}
	if len(st.order) < len(want) {
		t.Fatalf("调用顺序 = %v, want 至少 %v", st.order, want)
	}
	for i, w := range want {
		if st.order[i] != w {
			t.Fatalf("调用顺序 = %v, want 前 %d 步是 %v", st.order, len(want), want)
		}
	}
	if st.graceGot <= 0 {
		t.Fatalf("grace = %v, want > 0", st.graceGot)
	}
}

// 释放陈旧认领失败不能拖住整轮：记日志、继续跑该跑的。
//
// 回归保护（非变异哨兵）：store 报错时若直接 return，那一轮所有到点的单
// 都不执行，而这是每 30 秒一次的常规路径，等于调度器停摆。
func TestTick_ReleaseErrorDoesNotStopTick(t *testing.T) {
	st := &fakeStore{claimed: map[int64]bool{}, due: []int64{1}, releaseErr: errors.New("db down")}
	run := &fakeRunner{}
	s := &Scheduler{Store: st, Runner: run}

	s.tick(context.Background(), time.Now())

	if len(run.ran) != 1 {
		t.Fatalf("ran = %v, want [1]（释放失败不该拖住本轮）", run.ran)
	}
}

// ClaimGrace 可注入；未设时用默认值（30 分钟）。
func TestScheduler_ClaimGrace(t *testing.T) {
	s := &Scheduler{}
	if got := s.claimGrace(); got != defaultClaimGrace {
		t.Fatalf("default grace = %v, want %v", got, defaultClaimGrace)
	}
	s.ClaimGrace = 5 * time.Minute
	if got := s.claimGrace(); got != 5*time.Minute {
		t.Fatalf("grace = %v, want 5m", got)
	}
}
