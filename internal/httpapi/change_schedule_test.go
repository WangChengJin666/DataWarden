package httpapi

import (
	"strings"
	"testing"
	"time"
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
