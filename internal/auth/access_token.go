package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
)

// 令牌明文的结构：dw_<8 位 prefix>_<43 位 base64url(32 字节随机)>
//
// 为什么把 prefix 放在明文里：列表页要能让用户认出「哪个令牌对应哪台机器」，
// 而库里只有哈希。8 位随机（62^8 ≈ 2.2e14）不足以暴力猜出整条令牌，
// 因为真正的熵在那 32 字节里。
//
// 为什么不是 JWT：JWT 的自包含特性意味着「撤销」必须靠黑名单，而黑名单
// 又需要查库——那还不如直接查一张 token 表，语义更直接（撤销 = 改一行）。
const (
	accessTokenScheme    = "dw"
	accessTokenPrefixLen = 8
	// 32 字节 base64url 无填充正好 43 个字符
	accessTokenBodyLen = 43
	// prefix 由 6 字节随机编码而成：8 个 base64url 字符正好对应 6 字节
	accessTokenPrefixBytes = 6
)

// GenerateAccessToken 生成一条新令牌，返回「明文、prefix、哈希」。
// 明文只在这一刻存在于内存里，之后任何地方都不应该再拿到它。
func GenerateAccessToken() (raw, prefix, hash string, err error) {
	body := make([]byte, 32)
	if _, err := rand.Read(body); err != nil {
		return "", "", "", fmt.Errorf("generate token body: %w", err)
	}
	pre := make([]byte, accessTokenPrefixBytes)
	if _, err := rand.Read(pre); err != nil {
		return "", "", "", fmt.Errorf("generate token prefix: %w", err)
	}
	prefix = base64.RawURLEncoding.EncodeToString(pre)[:accessTokenPrefixLen]
	raw = accessTokenScheme + "_" + prefix + "_" + base64.RawURLEncoding.EncodeToString(body)
	return raw, prefix, HashAccessToken(raw), nil
}

// ParseAccessToken 做**纯格式**校验，返回其中的 prefix。
//
// 它不做任何数据库或时间判断——那是 TokenAuthenticator 的事。
// 分开的理由：格式不对的请求根本不必查库，而格式校验是可以穷举测试的纯函数。
//
// ⚠ 不能用 strings.Split(raw, "_") 切三段：base64url 的字母表**包含 `_`**，
// 32 字节随机体里约 1/4 的令牌会出现下划线，按分隔符切会得到 4 段以上，
// 于是「刚创建的令牌自己就验不过」——这个 bug 只在约四分之一的令牌上出现，
// 抽查几条永远发现不了。必须按**固定位置**解析。
func ParseAccessToken(raw string) (prefix string, ok bool) {
	// dw_ + 8 位 prefix + _ + 43 位 体
	const head = accessTokenScheme + "_"
	if !strings.HasPrefix(raw, head) {
		return "", false
	}
	rest := raw[len(head):]
	// 需要 8 + 1 + 43 个字符
	if len(rest) != accessTokenPrefixLen+1+accessTokenBodyLen {
		return "", false
	}
	prefix = rest[:accessTokenPrefixLen]
	if rest[accessTokenPrefixLen] != '_' {
		return "", false
	}
	body := rest[accessTokenPrefixLen+1:]
	// 体必须是合法的 base64url：解出来正好 32 字节才算数。
	// 只判长度不判字符集的话，库里会存进一批「格式对但解不开」的令牌，
	// 而它们的哈希永远匹配不上任何真实令牌——看起来像「令牌失效」。
	decoded, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || len(decoded) != 32 {
		return "", false
	}
	// prefix 本身就是 base64url 字符集，但必须能解出 6 字节才和生成侧同源
	if p, err := base64.RawURLEncoding.DecodeString(prefix); err != nil || len(p) != accessTokenPrefixBytes {
		return "", false
	}
	return prefix, true
}

// HashAccessToken 返回令牌的哈希（SHA-256 的十六进制）。
//
// 为什么是 SHA-256 而不是 bcrypt：令牌是 32 字节高熵随机串，没有字典攻击面；
// bcrypt 每次约 100ms，而每条 MCP 调用都要验一次令牌，这个代价不可接受。
// 密码才需要 bcrypt 的慢哈希。
func HashAccessToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
