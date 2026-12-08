package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// maxScheduleAheadDays 是定时执行时间的最远提前量（天）。
//
// 30 天是业务约束而不是部署参数，所以写死在这里、不做成环境变量：
// 做成配置只会让某个环境悄悄放宽成三个月。
//
// 拆成「天数」与「时长」两个常量：错误文案要说真实数字，
// 若只留时长再写 `Hours()/24`，一旦上限改成非整天数（36 小时）
// 文案就会显示「1 天」，是在对用户说谎。
const maxScheduleAheadDays = 30

// maxScheduleAhead 是同一约束的 Duration 形式，供比较使用。
const maxScheduleAhead = maxScheduleAheadDays * 24 * time.Hour

// scheduleCatchUpWindow 是「漏跑补跑窗口」，与调度器判定 due / missed 用的是
// 同一个值。这里只做个别名而**不再抄一份数字**：抄一份就会有两处真相，
// 边界一漂移，审批人的回执（在跑 / 已漏跑）就与调度器的实际行为对不上。
const scheduleCatchUpWindow = store.ScheduledCatchUpWindow

// parseScheduledAt 解析并校验提交时给出的定时执行时间。
//
// 空串返回 (nil, nil)：立即执行，与不能定时之前的行为完全一致。
// 注意 JSON `null` 也会解码成空串（Go 的隐式转换），同样按立即执行处理。
//
// 三条校验，顺序是「格式 → 过去 → 太远」：格式不对时先说格式，
// 否则用户会看到一个基于零值时间的「必须晚于当前时刻」，更加迷惑。
//
// 只接受**带时区偏移**的 RFC3339（`2026-12-09T02:00:00+08:00` 或 `...Z`）。
// 不带偏移的 `2026-12-09T20:00` 一律 400：解析它只能按某个默认时区猜，
// 猜错就是把本地时间当成 UTC 排了 8 小时后的单。
//
// now 由调用方传入（HTTP 层传 time.Now()，测试传固定时钟），
// 边界判定因此可以精确到纳秒，不受「测试侧 now 与服务端 now 不同」影响。
func parseScheduledAt(raw string, now time.Time) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, errors.New("定时执行时间格式不正确")
	}
	if !at.After(now) {
		return nil, errors.New("定时执行时间必须晚于当前时刻")
	}
	if at.Sub(now) > maxScheduleAhead {
		return nil, fmt.Errorf("定时执行时间不能超过 %d 天", maxScheduleAheadDays)
	}
	return &at, nil
}

// RunScheduled 执行一张已被调度器认领的定时工单。
//
// 认领（scheduled_fired_at）由调度器在调用前完成，这里不再判一次：
// 重复认领的防线在 store 的条件更新上，多一层判断只会多一个分叉。
//
// 返回 error 的含义是「本次没能确认成功」，调度器只记日志、不重试：
//
//   - 返回 nil：工单落定为**成功**终态（executed / rolled_back）。
//   - 返回非 nil：工单读不到、没抢到执行权 / 状态不符（code 非 0，语句一条都没跑）、
//     语句执行失败（failed / partial_failed / rollback_failed），或者**结果取不到**
//     （见下面 P1 的说明）。
//
// 为什么不重试：单子已不是 approved 时下一轮自然不会选中它；而真正执行失败
// （语句报错）已经在 runTicket 里落库并通知了群里，重试只会让语句再跑一遍。
//
// 三条失败判据的分层，改这里之前请先看懂：
//
//  1. ticketOutcome.code 非 0 = 请求级失败（读工单失败、没抢到锁、占位没生效）。
//     定时路径不会走 deferred（runTicket 里 runScheduled 分支在没抢到锁时直接回
//     code 非 0），所以 code 非 0 一定是「没跑成」。
//  2. body.status 是终态但不在成功态 = 语句级的失败。runTicket 把失败体现在
//     body.status 上并通过 finish 落库，code 仍是 0。
//  3. **body 里没有 status** = 结论不明。runTicket 结尾的 freshGet 失败时不会填
//     status（change_ticket_run.go 的 `if fin, gerr := h.freshGet(t.ID); gerr == nil`），
//     而此时语句**可能已经执行**、状态可能已落库为 failed，群里也已经发了
//     「执行失败」。把「取不到结论」当成成功，调度器日志里就只剩一条「跑完了」。
//     这一档必须报错——宁可多一条错误日志，也不能让一次真实失败无声无息。
//
// 第 2、3 档必须先过 statusOfBody：body 里的 status 实际是 model.ChangeTicketStatus
// 而不是 string，早先直接断言 `. (string)` 让第 2 档整段成了死代码（见 statusOfBody）。
//
// 不用 notifyChangeTypeFor 来判成功/失败：它是「该发哪个通知」的映射表，
// 哪天为了不发某条通知把它改了，这里会跟着漂。成功只有两个状态，直接比。
func (h *ChangeTicketHandler) RunScheduled(ctx context.Context, ticketID int64) (o ticketOutcome, err error) {
	// 调度器的 tick 不能被单张单拖死：adapter 层一旦 panic（连接池空指针、
	// 驱动内部越界），逃出去会带走整个调度 goroutine，之后所有定时单都不会执行。
	// 这里兜住并转成 error，行为与「执行失败」一致：记日志、不重试、下一轮该跑
	// 的照样跑。
	//
	// 必须用**命名返回值**：裸 `recover()` 之后函数会带着零值 `(ticketOutcome{}, nil)`
	// 返回，那是「成功」——调度器日志里什么都看不出来，而这次执行根本没跑完。
	// 这一层与 P1 是同一类错误：兜底路径无声地报成功。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("change ticket %d scheduled run panicked: %v\n%s", ticketID, r, debug.Stack())
			err = fmt.Errorf("run scheduled ticket %d: 执行过程 panic：%v", ticketID, r)
		}
	}()

	t, gerr := h.Tickets.Get(ctx, ticketID)
	if gerr != nil {
		return ticketOutcome{}, gerr
	}
	// 「定时触发」这件事本身要留痕，且必须在 runTicket **之前**：
	// 否则事后看审计，这张单只有 execute 记录、操作人是 uid=0 —— 看起来像
	// 数据损坏，而不是「平台按计划跑的」；而执行失败时连 execute 都不会有，
	// 「它到点被触发过」这件事就一点痕迹都不剩。
	auditEventCtx(ctx, nil, scheduledActorID, scheduledActorName, "change.schedule_fired",
		t.DatasourceID, map[string]any{
			"ticket_id": t.ID,
			"database":  t.Database,
			"user_id":   t.UserID,
		})
	o = h.runTicket(nil, scheduledActorID, scheduledActorName, t, runScheduled)
	if o.code != 0 {
		return o, fmt.Errorf("run scheduled ticket %d: %s", ticketID, o.msg)
	}
	// 结果没记上时语句是否生效是未知的，与「执行失败」同等对待。
	if o.body["persist_failed"] == true {
		return o, fmt.Errorf("run scheduled ticket %d: 执行结果没有写回工单", ticketID)
	}
	st := statusOfBody(o.body)
	if st == "" {
		// 走到这里说明结尾的 freshGet 失败：语句可能已执行、可能已失败，
		// 结论未知。不能返回 nil。
		return o, fmt.Errorf("run scheduled ticket %d: 取不到工单的最终状态，结果未知", ticketID)
	}
	if st != string(model.TicketExecuted) && st != string(model.TicketRolledBack) {
		return o, fmt.Errorf("run scheduled ticket %d: finished with status %s", ticketID, st)
	}
	return o, nil
}

// AuditScheduleMissed 记一条「定时漏跑」审计。由调度器在标记成功后调用。
//
// 单独导出而不是让调用方直接写审计：审计的 action / detail 形状属于
// httpapi 的领域知识，散到 main 里去写会让两条定时 action 各长一套字段。
//
// h.Tickets 为 nil 时直接返回：调度器的回调可能在 handler 还没装配完时被
// 调用（测试、半初始化的装配），而这里 panic 会顺着回调逃进调度 goroutine，
// 把之后所有定时单一起带走。auditEventCtx 自带 recover，不再包一层。
func (h *ChangeTicketHandler) AuditScheduleMissed(ctx context.Context, ticketID int64) {
	if h == nil || h.Tickets == nil {
		return
	}
	t, err := h.Tickets.Get(ctx, ticketID)
	if err != nil {
		return
	}
	auditEventCtx(ctx, nil, scheduledActorID, scheduledActorName, "change.schedule_missed",
		t.DatasourceID, map[string]any{
			"ticket_id": t.ID,
			"database":  t.Database,
			"user_id":   t.UserID,
		})
}

// statusOfBody 从 ticketOutcome.body 里取出工单最终状态（没有则返回空串）。
//
// 不能写成 `o.body["status"].(string)`：赋值处 `body["status"] = fin.Status`
// 放进去的是 model.ChangeTicketStatus（断言到 string 恒为 false）。
// 这个类型断言曾经把整段判据变成死代码——`ok` 永远是 false，于是
// 「语句执行失败要报错」这一支从来没有生效过，`RunScheduled` 对一切
// 执行结果都返回 nil。两个分支因此都必须在同一个提取函数下判定，
// 免得下次再有人照着 body["status"] 写断言。
//
// 用 switch 而不是反射：gin.H 里只可能是这两种类型（赋值处只写过这两处：
// runTicket 结尾写 model.ChangeTicketStatus，子单结果行写 string）。
func statusOfBody(body map[string]any) string {
	switch v := body["status"].(type) {
	case string:
		return v
	case model.ChangeTicketStatus:
		return string(v)
	}
	return ""
}
