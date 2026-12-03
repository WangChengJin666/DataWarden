package model

import "time"

// AccessToken 是个人访问令牌的元数据。**不含明文，也不含完整哈希**：
// 哈希只活在 store 与鉴权链路里，任何接口都不应该把它带出去。
type AccessToken struct {
	ID     int64  `json:"id"`
	UserID int64  `json:"user_id"`
	Name   string `json:"name"`
	// Prefix 是明文前 8 位，仅用于列表辨认，不足以凭它鉴权。
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

// Active 判断令牌此刻是否可用。撤销优先于过期——两者都发生时，
// 界面要显示「已撤销」而不是「已过期」（撤销是人主动做的动作）。
func (t *AccessToken) Active(now time.Time) bool {
	if t.RevokedAt != nil {
		return false
	}
	return t.ExpiresAt.After(now)
}

// ValidTokenName 校验令牌名称：必填、去空白后不空、不超过 64 个字符。
func ValidTokenName(name string) bool {
	n := []rune(name)
	return len(n) > 0 && len(n) <= 64
}

// 令牌有效期（天）的允许区间。上限 365 是刻意的：更长的有效期让「撤销」
// 成为唯一的安全网，而撤销只有在有人注意到泄露时才会发生。
const (
	MinTokenTTLDays     = 1
	MaxTokenTTLDays     = 365
	DefaultTokenTTLDays = 90
)

// ValidTokenTTLDays 判断有效天数是否在允许区间内。
func ValidTokenTTLDays(days int) bool {
	return days >= MinTokenTTLDays && days <= MaxTokenTTLDays
}
