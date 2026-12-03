package auth

import (
	"strings"
	"testing"
)

func TestGenerateAccessToken_Format(t *testing.T) {
	tok, prefix, hash, err := GenerateAccessToken()
	if err != nil {
		t.Fatalf("GenerateAccessToken: %v", err)
	}
	if !strings.HasPrefix(tok, "dw_") {
		t.Errorf("token = %q, want dw_ prefix", tok)
	}
	if !strings.HasPrefix(tok, "dw_"+prefix+"_") {
		t.Errorf("token %q does not embed prefix %q", tok, prefix)
	}
	if len(prefix) != accessTokenPrefixLen {
		t.Errorf("prefix len = %d, want %d", len(prefix), accessTokenPrefixLen)
	}
	// 哈希必须等于「独立算一遍」的结果，而不是别的什么东西
	if hash != HashAccessToken(tok) {
		t.Errorf("returned hash does not match HashAccessToken")
	}
}

func TestGenerateAccessToken_Unique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		tok, _, hash, err := GenerateAccessToken()
		if err != nil {
			t.Fatalf("GenerateAccessToken: %v", err)
		}
		if seen[hash] || seen[tok] {
			t.Fatalf("duplicate token generated at iteration %d", i)
		}
		seen[hash], seen[tok] = true, true
	}
}

func TestParseAccessToken(t *testing.T) {
	tok, prefix, _, _ := GenerateAccessToken()

	cases := []struct {
		name       string
		raw        string
		wantPrefix string
		wantOK     bool
	}{
		{"合法", tok, prefix, true},
		{"空串", "", "", false},
		{"没有 dw_ 前缀", strings.TrimPrefix(tok, "dw_"), "", false},
		{"内部没有下划线", "dw_" + prefix + "abc", "", false},
		{"前缀长度不对", "dw_" + prefix + "0_" + strings.Repeat("a", 43), "", false},
		{"主体长度不对", "dw_" + prefix + "_short", "", false},
		{"主体含非法字符", "dw_" + prefix + "_" + strings.Repeat("!", 43), "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotPrefix, ok := ParseAccessToken(c.raw)
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v", ok, c.wantOK)
			}
			if ok && gotPrefix != c.wantPrefix {
				t.Errorf("prefix = %q, want %q", gotPrefix, c.wantPrefix)
			}
		})
	}
}

func TestHashAccessToken_Stable(t *testing.T) {
	a := HashAccessToken("dw_abcdefgh_xyz")
	b := HashAccessToken("dw_abcdefgh_xyz")
	if a != b {
		t.Fatalf("hash is not stable")
	}
	if len(a) != 64 {
		t.Fatalf("hash len = %d, want 64 hex chars", len(a))
	}
	if HashAccessToken("dw_abcdefgh_xyx") == a {
		t.Fatalf("different tokens hashed to the same value")
	}
}
