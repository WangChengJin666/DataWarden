package redisq

import "testing"

// quoteArg 的字符集必须覆盖所有「不加引号就会被改坏」的字符。
//
// 回滚依赖它把快照里的原值拼成 SET 命令：漏一个字符的后果是回滚
// 「成功」但值变了（如全角空格被 TrimSpace 裁掉），或者回滚直接失败
// （如 #x 被当行注释截断成 SET k）。这类错误没有报错，只能靠测试钉住。
func TestQuoteArg_QuotesEverythingThatWouldBeCorrupted(t *testing.T) {
	cases := []string{
		"#x",            // stripInlineComment 会截断
		"x\u3000",       // 全角空格，TrimSpace 会裁
		"\u3000x",
		"a\u00a0",       // 不换行空格
		"a\u2028b",      // 行分隔符
		"a b",           // 空格
		"a\tb",          // 制表
		"say \"hi\"",    // 双引号
		"a\\b",          // 反斜杠
	}
	for _, v := range cases {
		q := quoteArg(v)
		if q == v {
			t.Errorf("quoteArg(%q) = %q，未加引号；不加引号会被下游改坏", v, q)
			continue
		}
		// 加了引号之后，必须能被 ParseRedisScript 原样解析回同一个值
		line := "SET k " + q
		cmds, err := ParseRedisScript(line)
		if err != nil {
			t.Errorf("quoteArg(%q) 生成的 %q 无法被解析: %v", v, line, err)
			continue
		}
		if len(cmds) != 1 || len(cmds[0].Args) != 2 {
			t.Errorf("%q 解析成了 %q，期望 [k, 原值]", line, cmds[0].Args)
			continue
		}
		if cmds[0].Args[1] != v {
			t.Errorf("原值 %q 经引号往返后变成 %q", v, cmds[0].Args[1])
		}
	}
}

// 简单值仍不加引号：回滚清单是给人看的，每个 key 都包引号会难读。
func TestQuoteArg_KeepsSimpleValuesBare(t *testing.T) {
	for _, v := range []string{"abc", "user:1:name", "张三", "123"} {
		if got := quoteArg(v); got != v {
			t.Errorf("quoteArg(%q) = %q，简单值不该加引号", v, got)
		}
	}
}
