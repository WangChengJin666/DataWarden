package httpapi

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// parseScheduledAt 解析并校验提交时给出的定时执行时间。
//
// 空串返回 (nil, nil)：立即执行，与不能定时之前的行为完全一致。
//
// 三条校验，顺序是「格式 → 过去 → 太远」：格式不对时先说格式，
// 否则用户会看到一个基于零值时间的「必须晚于当前时刻」，更加迷惑。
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
		return nil, fmt.Errorf("定时执行时间不能超过 %d 天", int(maxScheduleAhead.Hours()/24))
	}
	return &at, nil
}
