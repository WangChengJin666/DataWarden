package auth

import (
	"context"
	"time"
)

// TokenLookup 是 TokenAuthenticator 需要的最小存储能力。
// 用接口而不是具体的 *store.AccessTokenStore：auth 包不该依赖 store 包
// （那会让 store 的单元测试也不得不带上 auth 的依赖循环）。
type TokenLookup interface {
	// FindActiveByHash 返回可用的令牌与其归属人；不匹配时全部返回零值 + nil error。
	FindActiveByHash(ctx context.Context, hash string) (id int64, userID int64, username, role string, err error)
	// TouchLastUsed 更新最近使用时间（内部节流）。
	TouchLastUsed(ctx context.Context, id int64, minAge time.Duration) error
}

// TokenAuthenticator 把「原始令牌」换成身份。
//
// 校验顺序固定为：格式 → 哈希查库（库里已含未撤销 / 未过期 / 用户 active）。
// 任何一步失败都返回同一个 ErrInvalidAccessToken：
// 让调用方无从区分「格式错」「过期」「已撤销」，也就不可能被拿来做枚举。
type TokenAuthenticator struct {
	Lookup TokenLookup
	// TouchMinAge 是 last_used_at 的最小写入间隔，0 表示每个请求都写。
	TouchMinAge time.Duration
}

// ErrInvalidAccessToken 是唯一的失败原因。
var ErrInvalidAccessToken = errInvalidAccessToken{}

type errInvalidAccessToken struct{}

func (errInvalidAccessToken) Error() string { return "invalid access token" }

// Authenticate 校验令牌并返回身份。失败时返回 ErrInvalidAccessToken。
func (a *TokenAuthenticator) Authenticate(ctx context.Context, raw string) (userID int64, username, role string, err error) {
	if _, ok := ParseAccessToken(raw); !ok {
		return 0, "", "", ErrInvalidAccessToken
	}
	id, userID, username, role, err := a.Lookup.FindActiveByHash(ctx, HashAccessToken(raw))
	if err != nil {
		// 存储故障不能伪装成「令牌无效」：那样用户会以为自己的配置错了，
		// 而实际上是元数据库不可用。回 500 才能让运维看到真实原因。
		return 0, "", "", err
	}
	// id 也必须非零：它只用于 TouchLastUsed，若某个实现只给了 userID 而漏了 id，
	// 鉴权会「通过」但 last_used_at 永远写不进去（UPDATE ... WHERE id = 0 命中 0 行），
	// 界面上表现为「这个令牌从没被用过」，而实际上它一直在跑。
	if userID == 0 || id == 0 {
		return 0, "", "", ErrInvalidAccessToken
	}
	// 最近使用时间是**旁路信息**：写失败只丢一次记录，绝不能让鉴权失败。
	// 否则元数据库抖动会把所有 MCP 调用一起打成 401，看起来像令牌被批量撤销。
	_ = a.Lookup.TouchLastUsed(ctx, id, a.TouchMinAge)
	return userID, username, role, nil
}
