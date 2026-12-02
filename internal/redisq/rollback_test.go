package redisq

import (
	"strings"
	"testing"
)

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
		"a\u000b",      // 垂直制表（unicode.IsSpace，SplitArgs 不切，靠引号防 TrimSpace）
		"a\u000c",      // 换页
		"a\u0085",      // NEL：单字节 UTF-8 码点，最能验证逐字节写入不坏编码
		"a\u2003b",     // em space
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

// 回滚恢复原 TTL 必须用毫秒精度。
//
// 用秒级快照时，「剩 600 毫秒」的 key 其 TTL 返回 0，被当成「没有过期时间」，
// 回滚会发 PERSIST —— 把一个马上过期的 key 变成永不过期。更糟的是若换算成
// EXPIRE 0，Redis 会直接删掉 key。
func TestBuildRollback_SubSecondTTLUsesPExpire(t *testing.T) {
	snaps := []RedisSnapshot{
		{
			Key:     "k",
			Type:    "string",
			Value:   "djE=", // base64("v1")
			TTLKind: TTLMs,
			TTLMs:   600,
		},
	}
	plan := BuildRollback(snaps)
	if plan.Warning != "" {
		t.Fatalf("unexpected warning: %s", plan.Warning)
	}
	joined := strings.Join(plan.Commands, "\n")
	if !strings.Contains(joined, "PEXPIRE k 600") {
		t.Errorf("应使用 PEXPIRE 保留毫秒精度，实际命令:\n%s", joined)
	}
	// 任何形式的 EXPIRE 0 都等价于删除 key，绝不能出现
	if strings.Contains(joined, "EXPIRE k 0") {
		t.Errorf("EXPIRE 0 等价于 DEL，绝不能出现:\n%s", joined)
	}
	if strings.Contains(joined, "PERSIST") {
		t.Errorf("原 key 有 TTL，不该发 PERSIST://n%s", joined)
	}
}

// 原本永不过期的 key：回滚要 PERSIST（把它恢复成不过期）
func TestBuildRollback_NoTTLUsesPersist(t *testing.T) {
	plan := BuildRollback([]RedisSnapshot{{Key: "k", Type: "string", Value: "djE=", TTLKind: TTLNone}})
	joined := strings.Join(plan.Commands, "\n")
	if !strings.Contains(joined, "PERSIST k") {
		t.Errorf("永不过期的 key 回滚应 PERSIST，实际:\n%s", joined)
	}
}

// 历史快照（毫秒精度上线前只写了 TTLSeconds）仍要能回滚
func TestBuildRollback_LegacySecondsSnapshot(t *testing.T) {
	plan := BuildRollback([]RedisSnapshot{{Key: "k", Type: "string", Value: "djE=", TTLKind: TTLNone, TTLSeconds: 300}})
	joined := strings.Join(plan.Commands, "\n")
	if !strings.Contains(joined, "EXPIRE k 300") {
		t.Errorf("历史秒级快照应回退到 EXPIRE，实际:\n%s", joined)
	}
}

// 生成的回滚命令必须能过变更白名单，否则回滚本身执行不了
func TestBuildRollback_CommandsPassWhitelist(t *testing.T) {
	cases := [][]RedisSnapshot{
		{{Key: "k", Type: "string", Value: "djE=", TTLKind: TTLMs, TTLMs: 600}},
		{{Key: "k", Type: "string", Value: "djE=", TTLKind: TTLNone}},
		{{Key: "k", Type: "hash", Fields: map[string]string{"a": "1"}, TTLKind: TTLMs, TTLMs: 900}},
		{{Key: "k", Type: "list", Items: []string{"x", "y"}, TTLKind: TTLMs, TTLMs: 1}},
		{{Key: "k", Type: "set", Items: []string{"m"}, TTLKind: TTLNone}},
		{{Key: "k", Type: "zset", Items: []string{"m:1.5"}, TTLKind: TTLMs, TTLMs: 1500}},
		{{Key: "k", Type: "none"}},
	}
	for _, snaps := range cases {
		plan := BuildRollback(snaps)
		for _, line := range plan.Commands {
			if _, err := ParseRedisScript(line); err != nil {
				t.Errorf("回滚命令过不了白名单: %q\n  %v", line, err)
			}
		}
	}
}
