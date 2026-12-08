package httpapi

import (
	"errors"
	"fmt"
	"strings"
	"time"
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
