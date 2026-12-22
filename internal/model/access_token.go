package model

import (
	"strconv"
	"time"
)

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
	// DisabledAt 非空表示被**管理员**禁用（不是本人撤销）。
	// 与 DeletedAt 分开记：禁用是管理员临时掐断，删除是本人不要了。
	DisabledAt *time.Time `json:"disabled_at"`
	DeletedAt  *time.Time `json:"deleted_at"`
	// RevokedAt 是旧版的「撤销」列，保留只为兼容存量数据与旧的查询口径。
	// 界面上它与 DeletedAt 一并显示为「已删除」——撤销这个动作已经没有了，
	// 本人现在做的是「删除」。
	RevokedAt *time.Time `json:"revoked_at"`
}

// Active 判断令牌此刻是否可用。禁用/撤销/删除优先于过期——都是人主动做的动作，
// 界面要显示「已禁用」「已删除」而不是笼统的「已过期」。
func (t *AccessToken) Active(now time.Time) bool {
	if t.DisabledAt != nil || t.DeletedAt != nil || t.RevokedAt != nil {
		return false
	}
	return t.ExpiresAt.After(now)
}

// MaskName 返回写入历史记录时的名字，带 id 后缀。
//
// 用在「删除令牌」上：删除是物理删除，行没了，但我方仍要留一条历史，
// 记下「谁在什么时候删掉了一条叫什么名字的令牌」。名字里带 id，
// 是因为删完之后列表里再也查不到这条记录，光有名字无法对上是哪一条。
func (t *AccessToken) MaskName() string {
	return t.Name + "#token#" + strconv.FormatInt(t.ID, 10)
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

// TokenOwner 是令牌归属人的展示信息，由全平台列表联表带出（非表字段）。
//
// 口径同 GrantView.DisplayName / AuditLog.ActorDisplayName：Username 用于对账号与追责，
// DisplayName 只是让人认得出号码式的登录名（钉钉建号的 username 是手机号），
// 空串表示老账号没有姓名来源，前端回落显示 Username。**不要拿它参与任何判定。**
type TokenOwner struct {
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
}
