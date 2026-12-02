package redisq

import (
	"encoding/json"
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

// 历史快照必须从**真实 JSON** 反序列化后再验证，不能手工构造结构体。
//
// 这条测试的意义在于踩过的坑：手工构造写成 `TTLKind: TTLNone, TTLSeconds: 300`，
// 那个组合在真实数据里根本不存在——库里存的是 `"ttl_kind":1,"ttl_seconds":300`。
// 旧枚举 TTLSeconds 与新的 TTLMs 数值都是 1，反序列化后 TTLKind 会等于 TTLMs
// 而 TTLMs 字段是 0，按枚举判分支会三个都不命中、落到 PERSIST，
// 把历史工单的回滚从「恢复 300 秒过期」改成「永不过期」。
// 手工构造的结构体绕过了这个歧义，所以测试是绿的而 bug 还在。
func TestBuildRollback_LegacyJSONSnapshotKeepsTTL(t *testing.T) {
	raw := `{"key":"k","type":"string","value":"djE=","ttl_kind":1,"ttl_seconds":300}`
	var snap RedisSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// 前提：确认这个 JSON 确实落进了「枚举撞车」的形状
	if snap.TTLMs != 0 || snap.TTLSeconds != 300 {
		t.Fatalf("测试前提不成立: TTLMs=%d TTLSeconds=%d", snap.TTLMs, snap.TTLSeconds)
	}

	plan := BuildRollback([]RedisSnapshot{snap})
	joined := strings.Join(plan.Commands, "\n")
	if !strings.Contains(joined, "EXPIRE k 300") {
		t.Errorf("历史快照应恢复 300 秒过期，实际:\n%s", joined)
	}
	if strings.Contains(joined, "PERSIST") {
		t.Errorf("历史快照有 TTL，绝不能发 PERSIST（那会变成永不过期）:\n%s", joined)
	}
}

// 新快照（带毫秒字段）用 PEXPIRE，不能退化成 PERSIST
func TestBuildRollback_MillisSnapshotFromJSON(t *testing.T) {
	raw := `{"key":"k","type":"string","value":"djE=","ttl_kind":1,"ttl_ms":600}`
	var snap RedisSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	plan := BuildRollback([]RedisSnapshot{snap})
	joined := strings.Join(plan.Commands, "\n")
	if !strings.Contains(joined, "PEXPIRE k 600") {
		t.Errorf("新快照应 PEXPIRE 600，实际:\n%s", joined)
	}
}

// 生成的回滚命令必须能过变更白名单，否则回滚本身执行不了
func TestBuildRollback_CommandsPassWhitelist(t *testing.T) {	cases := [][]RedisSnapshot{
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

// 集合类快照读到空元素时，**绝不能**只生成一条 DEL。
//
// 这是线上真踩过的缺陷：SET 一个 set 类型的 key，快照里 Items 是空的，
// BuildRollback 于是只给出 `DEL <key>`，DBA 一点回滚整个集合就没了。
// 空集合在 Redis 里本就不存在（元素删光时 key 自己会消失），
// 「读到 0 个」只能是快照不完整——必须判为不可回滚。
func TestBuildRollback_EmptyCollectionItemsNeverYieldsBareDel(t *testing.T) {
	cases := []RedisSnapshot{
		{Key: "s", Type: "set"},
		{Key: "l", Type: "list"},
		{Key: "h", Type: "hash"},
		{Key: "z", Type: "zset"},
	}
	for _, s := range cases {
		plan := BuildRollback([]RedisSnapshot{s})
		for _, line := range plan.Commands {
			if line == "DEL "+s.Key {
				t.Errorf("%s 快照没有元素时不能生成裸 DEL（会把整个 key 删掉）:\n%v", s.Type, plan.Commands)
			}
		}
		if plan.Warning == "" {
			t.Errorf("%s 快照没有元素时必须给出「无法自动回滚」告警", s.Type)
		}
	}
}

// 正常 set：DEL + SADD 全量（顺序不能反，否则 WRONGTYPE 或残留旧成员）
func TestBuildRollback_SetRestoresMembers(t *testing.T) {
	plan := BuildRollback([]RedisSnapshot{
		{Key: "s", Type: "set", Items: []string{"a", "b c"}, TTLMs: 5000},
	})
	want := []string{"DEL s", `SADD s a "b c"`, "PEXPIRE s 5000"}
	if strings.Join(plan.Commands, "|") != strings.Join(want, "|") {
		t.Fatalf("set 回滚不对:\n got: %q\nwant: %q", plan.Commands, want)
	}
	if plan.Warning != "" {
		t.Fatalf("unexpected warning: %s", plan.Warning)
	}
}

// 同一个 key 同时出现在「新建」与「原本存在」两条快照里时，DEL 只出现一次。
func TestBuildRollback_DedupesRepeatedCommands(t *testing.T) {
	plan := BuildRollback([]RedisSnapshot{
		{Key: "k", Type: "none"},
		{Key: "k", Type: "string", Value: "djE="},
	})
	joined := strings.Join(plan.Commands, "\n")
	if strings.Count(joined, "DEL k") != 1 {
		t.Errorf("DEL 应去重，实际:\n%s", joined)
	}
	if !strings.Contains(joined, "SET k v1") {
		t.Errorf("应恢复原值，实际:\n%s", joined)
	}
}

// HGETALL 的返回值必须两种形态都认。
//
// go-redis 的 Do("HGETALL") 给的是 `map[interface{}]interface{}`，而界面取值
// 走 HGetAll().Result() 得到 map[string]string —— 所以「查询页显示 4 个字段、
// 提交时说读不到原值」正是这个差异造成的：只认 []any 的解析把整张 hash 吞成空表。
// 这里钉住真实返回形态，避免又改回单形态解析。
func TestToStringMap_HandlesGoRedisHGetAllShape(t *testing.T) {
	// 线上真实的返回形态
	raw := map[interface{}]interface{}{"debug": "true", "retry": "3"}
	got := toStringMap(raw)
	if len(got) != 2 || got["debug"] != "true" || got["retry"] != "3" {
		t.Fatalf("map[interface{}]interface{} 形态解析失败: %#v", got)
	}
	// 扁平数组形态（RESP2 的等价表示）仍要认
	flat := []any{"debug", "true", "retry", "3"}
	if got := toStringMap(flat); len(got) != 2 || got["retry"] != "3" {
		t.Fatalf("扁平数组形态解析失败: %#v", got)
	}
	if got := toStringMap(nil); got != nil {
		t.Fatalf("nil 应返回 nil，实际 %#v", got)
	}
}

// hash 快照能真正还原字段（回滚清单里必须有 HSET，不能只有 DEL）
func TestBuildRollback_HashKeepsAllFields(t *testing.T) {
	plan := BuildRollback([]RedisSnapshot{{
		Key:    "h",
		Type:   "hash",
		Fields: map[string]string{"b": "2", "a": "1"},
	}})
	want := []string{"DEL h", "HSET h a 1 b 2", "PERSIST h"}
	if strings.Join(plan.Commands, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", plan.Commands, want)
	}
}

// ZRANGE ... WITHSCORES 的真实返回形态是「每个元素一对」，不是扁平数组。
// 按扁平数组切会得到 "[m 1.5]" 这种 garbage，回滚生成时切不出 score。
func TestZsetItems_HandlesBothShapes(t *testing.T) {
	nested := []any{[]any{"m", 1.5}, []any{"a:b", 2.0}}
	got, err := zsetItems(nested)
	if err != nil {
		t.Fatalf("nested: %v", err)
	}
	if len(got) != 2 || got[0] != "m:1.5" || got[1] != "a:b:2" {
		t.Fatalf("nested 解析错误: %#v", got)
	}
	flat := []any{"m", 1.5, "n", "2"}
	got, err = zsetItems(flat)
	if err != nil {
		t.Fatalf("flat: %v", err)
	}
	if len(got) != 2 || got[0] != "m:1.5" || got[1] != "n:2" {
		t.Fatalf("flat 解析错误: %#v", got)
	}
	if _, err := zsetItems("oops"); err == nil {
		t.Fatalf("未知形态应报错，不能静默生成空快照")
	}
}
