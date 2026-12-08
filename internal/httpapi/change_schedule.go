package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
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
// 返回 error 的含义是「本次没能执行」，**不只是**请求级错误：
//
//   - 返回非 nil：工单读不到、没抢到执行权 / 状态不符（ticketOutcome.code 非 0，
//     语句一条都没跑）、或者语句执行失败（状态落在 failed / partial_failed /
//     rollback_failed）。调度器只记日志、不重试——单子已不是 approved 时下一轮
//     自然不会再选中它，而真正执行失败（语句报错）已经在 runTicket 里落库并
//     通知了群里。
//   - 返回 nil：工单是终态且不是失败态（executed / rolled_back）。
//
// 注意 ticketOutcome.code 的零值是 0，表示「没有请求级错误」——这在
// runAfterApprove 下等于「成功或走了 deferred」，但定时路径不会走 deferred
// （runTicket 里 runScheduled 分支在没抢到锁时直接回 code 非 0），所以这里
// code == 0 一定是真的跑完了。
func (h *ChangeTicketHandler) RunScheduled(ctx context.Context, ticketID int64) (ticketOutcome, error) {
	t, err := h.Tickets.Get(ctx, ticketID)
	if err != nil {
		return ticketOutcome{}, err
	}
	o := h.runTicket(nil, scheduledActorID, scheduledActorName, t, runScheduled)
	if o.code != 0 {
		return o, fmt.Errorf("run scheduled ticket %d: %s", ticketID, o.msg)
	}
	// 语句级的失败不是 code 非 0：runTicket 把失败体现在 body.status 上并通过
	// finish 落库。调度器需要知道「这次跑完了但结果不好」，否则日志里只会有
	// 一条「成功」，而群里已经发了「执行失败」。
	if st, ok := o.body["status"].(string); ok && st != "" {
		if _, terminalOK := notifyChangeTypeFor(model.ChangeTicketStatus(st)); terminalOK &&
			st != string(model.TicketExecuted) && st != string(model.TicketRolledBack) {
			return o, fmt.Errorf("run scheduled ticket %d: finished with status %s", ticketID, st)
		}
	}
	return o, nil
}
