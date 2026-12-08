package httpapi

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
)

// parseScheduledAt 的三档校验与边界。
//
// 这一组**不进 HTTP**：函数已经接受 now 参数，正是为了让测试能拿一个
// 固定时钟。走 HTTP 的话，「上限」这个点永远测不准——测试侧的 now 与
// 服务端处理请求时的 now 是两个不同的时刻，两者相差的毫秒会把边界值
// 推到任意一侧，于是「恰好等于上限」到底该放行还是该拒绝就变成了掷骰子。
//
// 用固定 now 之后，边界可以精确到纳秒，且永不偶发红。
func TestParseScheduledAt(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fmtAt := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }

	cases := []struct {
		name    string
		raw     string
		wantErr string // 空表示应当通过
	}{
		{"空串", "", ""},
		{"全空白", "   ", ""},
		{"格式不是 RFC3339", "2026-01-09 02:00", "定时执行时间格式不正确"},
		{"缺时区偏移", "2026-01-09T20:00", "定时执行时间格式不正确"},
		{"恰好当前时刻", fmtAt(0), "必须晚于当前时刻"},
		{"过去 1 秒", fmtAt(-time.Second), "必须晚于当前时刻"},
		{"1 秒后", fmtAt(time.Second), ""},
		{"恰好 30 天（边界，应放行）", fmtAt(maxScheduleAhead), ""},
		{"30 天多 1 秒", fmtAt(maxScheduleAhead + time.Second), "不能超过 30 天"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseScheduledAt(c.raw, now)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				// 空串按立即执行：返回 nil 指针，与「不能定时之前」的行为一致。
				if strings.TrimSpace(c.raw) == "" && got != nil {
					t.Fatalf("空值应返回 nil, got %v", got)
				}
				if strings.TrimSpace(c.raw) != "" && got == nil {
					t.Fatal("非空值必须返回时间")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want contains %q", err, c.wantErr)
			}
		})
	}

	// 错误文案要说真实的数字：上限若不是整天数，Hours()/24 会说谎。
	if !strings.Contains(cases[8].wantErr, "30 天") {
		t.Fatalf("文案应与 maxScheduleAheadDays 一致")
	}
}

// 同一绝对时刻的两种时区写法必须等价：RFC3339 允许 `+08:00` 与 `Z`，
// 判定要按绝对时刻而不是墙上时间，否则「东八区用户比 UTC 用户多出
// 8 小时额度」这种错误很难被发现。
func TestParseScheduledAt_TimezoneEquivalence(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	local, err := parseScheduledAt("2026-01-21T08:00:00+08:00", now)
	if err != nil {
		t.Fatalf("+08:00 err = %v", err)
	}
	utc, err := parseScheduledAt("2026-01-21T00:00:00Z", now)
	if err != nil {
		t.Fatalf("Z err = %v", err)
	}
	if !local.Equal(*utc) {
		t.Fatalf("同一绝对时刻被判成不同：%v vs %v", local, utc)
	}
	if local.Sub(now) != utc.Sub(now) {
		t.Fatalf("Sub 不一致：%v vs %v", local.Sub(now), utc.Sub(now))
	}
}

// validateScheduledAt 是「非 HTTP 入口」的兜底校验，必须与 parseScheduledAt 同判据。
//
// 为什么单独测它：CreateTicketInput.ScheduledAt 是导出字段，网页入口之外
// （MCP、内部调用、测试）都能直接塞时间进来。此前这里没有任何校验，
// 注释写的是「MCP 本期不开放定时参数」——靠调用方自觉不是防线：
// 谁把参数接上，30 天上限与「不能是过去」就同时失效，而失效的表现是
// 一张排到明年的工单安静地躺在库里，没有任何测试会红。
//
// 变异哨兵：把 createTicket 里那句 validateScheduledAt 调用删掉 →
// TestCreateTicket_RejectsBadScheduledAt 必须变红（本函数自身的用例不受影响，
// 它测的是纯函数）。
func TestValidateScheduledAt(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }

	cases := []struct {
		name    string
		at      *time.Time
		wantErr string // 空表示应当通过
	}{
		{"nil 表示立即执行", nil, ""},
		{"恰好当前时刻", at(0), "必须晚于当前时刻"},
		{"过去一秒", at(-time.Second), "必须晚于当前时刻"},
		{"未来一秒", at(time.Second), ""},
		{"恰好 30 天", at(maxScheduleAhead), ""},
		{"30 天多一秒", at(maxScheduleAhead + time.Second), "30 天"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateScheduledAt(c.at, now)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("want pass, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want error contains %q, got nil", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %q, want contains %q", err.Error(), c.wantErr)
			}
		})
	}
}

// createTicket 必须自己挡住非法的计划时间——不能只靠 HTTP 层的 parseScheduledAt。
//
// 这条用例直接调 createTicket（不经过 HTTP），模拟「将来谁把 MCP 的定时参数
// 接上」的场景。CreateTicketInput.ScheduledAt 是导出字段，绕开 handler 的
// 请求解析就没有任何校验了。
//
// 变异哨兵：把 createTicket 里那句 validateScheduledAt 调用删掉 → 本用例红
// （只用 validateScheduledAt 的纯函数用例挡不住这种删除，实测会全绿）。
func TestCreateTicket_RejectsBadScheduledAt(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	tooFar := now.Add(maxScheduleAhead + 24*time.Hour)

	cases := []struct {
		name    string
		at      *time.Time
		wantErr string
	}{
		{"过去的计划时间", &past, "必须晚于当前时刻"},
		{"超过 30 天", &tooFar, "30 天"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newChangeFixture(t, "dba", false)
			_, err := f.handler.createTicket(context.Background(),
				Actor{UserID: 1, Username: "alice", Role: model.RoleDBA},
				CreateTicketInput{
					DatasourceID: 1, Database: "shop", Description: "t",
					Statements:  []string{"UPDATE a SET x = 1"},
					ScheduledAt: c.at,
				})
			if err == nil {
				t.Fatalf("非法计划时间必须被拒绝，实际建单成功")
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %q, want contains %q", err.Error(), c.wantErr)
			}
			// 必须回「用户能改的输入问题」，不能是内部故障：
			// 前者网页回 400，后者回 5xx，排障方向完全不同。
			var ie *inputError
			if !errors.As(err, &ie) {
				t.Fatalf("err 应为 inputError，实际 %T", err)
			}
		})
	}

	// 合法时间不能被误杀——否则上面的「拒绝」可能只是因为它永远拒绝。
	t.Run("合法的计划时间放行", func(t *testing.T) {
		f := newChangeFixture(t, "dba", false)
		ok := now.Add(3 * time.Hour)
		res, err := f.handler.createTicket(context.Background(),
			Actor{UserID: 1, Username: "alice", Role: model.RoleDBA},
			CreateTicketInput{
				DatasourceID: 1, Database: "shop", Description: "t",
				Statements:  []string{"UPDATE a SET x = 1"},
				ScheduledAt: &ok,
			})
		if err != nil {
			t.Fatalf("合法计划时间不该被拒: %v", err)
		}
		if res.ScheduledAt == nil || !res.ScheduledAt.Equal(ok) {
			t.Fatalf("ScheduledAt = %v, want %v", res.ScheduledAt, ok)
		}
	})
}

// 定时执行的「成功终态」必须包含 rolled_back。
//
// 某条语句失败后平台自动回滚成功，父单落在 rolled_back——这是平台**做对了**，
// 不是「这一轮跑失败」。把它判成失败，调度器日志里每张自动回滚过的单都会
// 留一条假错误，真失败反而被噪音淹没。
//
// approveScheduledBranch 是「审批通过一张定时单」的四档判据，handler 与群消息
// 共用它。这里逐档钉住，重点是**已认领优先于时间**与 24h 边界的同一侧。
//
// 变异哨兵（逐条改坏都会红）：
//   - 把「已认领」的两档挪到时间判断之后 → claimed / claimedExpired 两条红；
//   - 把窗口比较的 `!After` 改成 `Before` → 恰好 now-24h 那条红（边界落错侧）；
//   - 去掉 ScheduledFiredAt 判空直接按时间分 → claimedExpired 红。
func TestApproveScheduledBranch(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	future := now.Add(3 * time.Hour)
	recentPast := now.Add(-time.Hour)
	// 恰好等于 now-24h：DueScheduled 的条件是 `scheduled_at > now-24h`（左开），
	// 所以这个值属于「出窗」，必须落 claimedExpired / past，不能落 claimed。
	exactlyWindowEdge := now.Add(-scheduleCatchUpWindow)
	longPast := now.Add(-25 * time.Hour)
	fired := now.Add(-time.Minute)

	cases := []struct {
		name string
		at   *time.Time
		// fired 为 nil 表示从未认领。
		fired *time.Time
		want  approveScheduledBranchKind
	}{
		{"未到点", &future, nil, approveBranchFuture},
		{"已过点没人认领", &recentPast, nil, approveBranchPast},
		{"过点超 24h 没人认领", &longPast, nil, approveBranchPast},
		// 已认领优先于时间：即使计划时间已过，也说「平台已接管」。
		{"已认领且在窗口内", &recentPast, &fired, approveBranchClaimed},
		{"已认领且恰好卡在窗口边界", &exactlyWindowEdge, &fired, approveBranchClaimedExpired},
		{"已认领且早已出窗", &longPast, &fired, approveBranchClaimedExpired},
		// 未到点但已认领（人工提前认领的极端情形）：仍按「已认领」说，
		// 否则会告诉审批人「到点自动执行」，而实际已经在跑了。
		{"未到点但已认领", &future, &fired, approveBranchClaimed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tk := &model.ChangeTicket{ID: 1, ScheduledAt: c.at, ScheduledFiredAt: c.fired}
			if got := approveScheduledBranch(tk, now); got != c.want {
				t.Fatalf("branch = %v, want %v", got, c.want)
			}
		})
	}

	// 没有计划时间的单不该走这条路径；给了也必须落「必须人动手」的保守档，
	// 绝不能落 future（那会让人以为平台会跑）。
	t.Run("没有计划时间", func(t *testing.T) {
		if got := approveScheduledBranch(&model.ChangeTicket{ID: 1}, now); got != approveBranchPast {
			t.Fatalf("branch = %v, want past", got)
		}
	})
	t.Run("nil 工单", func(t *testing.T) {
		if got := approveScheduledBranch(nil, now); got != approveBranchPast {
			t.Fatalf("branch = %v, want past", got)
		}
	})
}

// 变异哨兵：把 scheduledRunSucceeded 里的 rolled_back 去掉 → 本用例红。
func TestScheduledRunSucceeded(t *testing.T) {
	cases := []struct {
		st   model.ChangeTicketStatus
		want bool
	}{
		{model.TicketExecuted, true},
		{model.TicketRolledBack, true},
		// 下面这些都不能算成功：它们是「语句级失败」或「还在途」，
		// RunScheduled 必须返回 error 让调度器记下来。
		{model.TicketFailed, false},
		{model.TicketPartialFailed, false},
		{model.TicketRollbackFailed, false},
		{model.TicketExecuting, false},
		{model.TicketApproved, false},
	}
	for _, c := range cases {
		t.Run(string(c.st), func(t *testing.T) {
			if got := scheduledRunSucceeded(string(c.st)); got != c.want {
				t.Fatalf("scheduledRunSucceeded(%q) = %v, want %v", c.st, got, c.want)
			}
		})
	}
	// 空串（取不到结论）绝不能算成功——那是 P1 的老洞。
	if scheduledRunSucceeded("") {
		t.Fatal("空状态必须判为失败：语句可能已经执行，结论未知")
	}
}

// 提交通知里的「执行时间」行必须按计划时间与 24h 补跑窗口分档。
//
// 一律写「审批通过后自动执行」的代价：一张前天提交、今天才被审批人看到的
// 定时单，群里会告诉他「批了就会跑」，而实际审批通过后平台也不会自动执行
// （已出补跑窗口），还得有人点一次「执行」。审批人不会去核对时间戳。
//
// 变异哨兵：把 scheduledSubmitLine 的窗口分支删掉、只留「自动执行」→ 本用例红。
func TestScheduledSubmitLine(t *testing.T) {
	now := time.Now()
	future := now.Add(3 * time.Hour)
	recentPast := now.Add(-2 * time.Hour)
	longPast := now.Add(-30 * time.Hour)

	// 未到点：批了就会自动跑。
	got := scheduledSubmitLine(&future, now)
	if !strings.Contains(got, "自动执行") {
		t.Fatalf("未到点应为「自动执行」, got %q", got)
	}

	// 已过点但在补跑窗口内：批了平台会补跑，不能说「需手动」。
	//
	// 变异哨兵：把条件「若仍在补跑窗口内」删掉、写成绝对的「审批通过后由
	// 平台补跑」→ 下面那条断言红。
	//
	// 为什么不能给绝对承诺：提交与审批之间隔着几小时是常态，计划时间可能在
	// **审批那一刻**已经滑出 24h 窗口，那时审批通过也不会补跑。对刚看到
	// 新单的人说「批了就会跑」，他批完就会去等一个不会来的结果。
	got = scheduledSubmitLine(&recentPast, now)
	if !strings.Contains(got, "补跑") {
		t.Fatalf("窗口内已过点应为「补跑」, got %q", got)
	}
	if !strings.Contains(got, "若仍在补跑窗口内") {
		t.Fatalf("这一档不能是绝对承诺（计划时间可能在审批时已出窗）, got %q", got)
	}
	guideToExec := regexp.MustCompile(`请点|去点|需手动|请手动|点「执行」|点执行|由 ?DBA`)
	if guideToExec.MatchString(got) {
		t.Fatalf("窗口内的单不该让人手动执行, got %q", got)
	}

	// 已出窗口：必须说明不会自动执行，并说清原因。
	got = scheduledSubmitLine(&longPast, now)
	if !strings.Contains(got, "需手动") {
		t.Fatalf("出窗的单必须请人手动执行, got %q", got)
	}
	if !strings.Contains(got, "补跑窗口") {
		t.Fatalf("出窗的单必须说明原因（补跑窗口）, got %q", got)
	}
	if strings.Contains(got, "审批通过后自动执行") {
		t.Fatalf("出窗的单不能写成「审批通过后自动执行」, got %q", got)
	}

	// 边界：恰好 now-24h 必须归「出窗」（与 MissedScheduled 的 `<=` 同口径）。
	// 不测这个点的话，把窗口判断的运算符改坏也不会有任何用例变红
	// ——实测 `After` 改成 `!Before` 时全部用例仍绿。
	exactly := now.Add(-scheduleCatchUpWindow)
	got = scheduledSubmitLine(&exactly, now)
	if !strings.Contains(got, "需手动") {
		t.Fatalf("恰好 24 小时前应归出窗（需手动）, got %q", got)
	}
	// 边界内 1 秒必须还是「补跑」，不能提前判死。
	inside := now.Add(-scheduleCatchUpWindow + time.Second)
	got = scheduledSubmitLine(&inside, now)
	if strings.Contains(got, "需手动") {
		t.Fatalf("窗口内 1 秒不该让人手动执行, got %q", got)
	}
}
