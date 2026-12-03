package model

import (
	"testing"
	"time"
)

func TestAccessToken_Active(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	revoked := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)

	cases := []struct {
		name string
		tok  AccessToken
		want bool
	}{
		{"未撤销未过期", AccessToken{ExpiresAt: future}, true},
		{"已过期", AccessToken{ExpiresAt: past}, false},
		{"已撤销", AccessToken{ExpiresAt: future, RevokedAt: &revoked}, false},
		// 撤销优先：两者同时成立时也算不可用
		{"已撤销且已过期", AccessToken{ExpiresAt: past, RevokedAt: &revoked}, false},
		// 恰好到期的边界：After 为 false → 不可用
		{"恰好到期", AccessToken{ExpiresAt: now}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.tok.Active(now); got != c.want {
				t.Errorf("Active() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestValidTokenName(t *testing.T) {
	long := make([]rune, 65)
	for i := range long {
		long[i] = '哈'
	}
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"正常", "Claude Desktop", true},
		{"空串", "", false},
		{"64 个汉字", string(long[:64]), true},
		{"65 个汉字", string(long), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ValidTokenName(c.in); got != c.want {
				t.Errorf("ValidTokenName(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestValidTokenTTLDays(t *testing.T) {
	for _, c := range []struct {
		days int
		want bool
	}{{0, false}, {1, true}, {90, true}, {365, true}, {366, false}} {
		if got := ValidTokenTTLDays(c.days); got != c.want {
			t.Errorf("ValidTokenTTLDays(%d) = %v, want %v", c.days, got, c.want)
		}
	}
}
