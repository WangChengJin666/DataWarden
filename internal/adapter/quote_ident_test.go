package adapter

import "testing"

// TestQuotePGIdent 守住 search_path 的注入防线。
//
// schema 名来自用户输入，会被拼进 `SET search_path TO <ident>`。
// 不引用 / 不转义的话，`public"; DROP TABLE x; --` 这类输入就是一条注入通道。
func TestQuotePGIdent(t *testing.T) {
	cases := map[string]string{
		"public":              `"public"`,
		"my schema":           `"my schema"`,
		`a"b`:                 `"a""b"`,
		`"; DROP TABLE x; --`: `"""; DROP TABLE x; --"`,
		"":                    `""`,
	}
	for in, want := range cases {
		if got := quotePGIdent(in); got != want {
			t.Errorf("quotePGIdent(%q) = %s, want %s", in, got, want)
		}
	}
}
