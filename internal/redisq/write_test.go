package redisq

import (
	"reflect"
	"strings"
	"testing"
)

// 命令清单：注释与空行被忽略，引号内的空格不让一个值被拆成多个。
func TestParseRedisScript(t *testing.T) {
	script := "# 变更说明\nSET session:1 '{\"a\": 1}'\n\nHSET obj f1 v1 f2 \"v 2\"\n DEL k1\n"
	cmds, err := ParseRedisScript(script)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cmds) != 3 {
		t.Fatalf("got %d commands: %+v", len(cmds), cmds)
	}
	if cmds[0].Name != "SET" || len(cmds[0].Args) != 2 || cmds[0].Args[1] != `{"a": 1}` {
		t.Fatalf("SET args = %#v", cmds[0].Args)
	}
	if cmds[1].Name != "HSET" || cmds[1].Args[4] != "v 2" {
		t.Fatalf("HSET args = %#v", cmds[1].Args)
	}
	if cmds[2].Name != "DEL" || cmds[2].Args[0] != "k1" {
		t.Fatalf("DEL args = %#v", cmds[2].Args)
	}
}

// 只读命令、清库命令、未知命令都要拒，且错误能让人明白为什么。
func TestParseRedisScript_Rejects(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"GET k", "只读"},
		{"FLUSHALL", "不允许"},
		{"CONFIG SET maxmemory 1gb", "不允许"},
		{"EVAL \"return 1\" 0", "不允许"},
		{"LPUSH", "至少"},
		{"SET k", "至少"},
		{"SET 'unclosed 1", "未闭合"},
		{"", "不能为空"},
	}
	for _, c := range cases {
		_, err := ParseRedisScript(c.in)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want contains %q", c.in, err, c.want)
		}
	}
}

// 变更涉及哪些 key：DEL 取全部，RENAME 取两个，其余取第一个参数。
func TestKeysTouched(t *testing.T) {
	cmds, err := ParseRedisScript("SET a 1\nDEL b c\nRENAME a d\nHSET e f v")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := KeysTouched(cmds)
	want := []string{"a", "b", "c", "a", "d", "e"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// 回滚 = 把每个 key 恢复成快照里的样子；原本不存在的 key 删掉。
func TestBuildRollback(t *testing.T) {
	snaps := []RedisSnapshot{
		{Key: "s", Type: "string", Value: "aGVsbG8=", TTLKind: TTLMs, TTLMs: 60000},
		{Key: "h", Type: "hash", Fields: map[string]string{"b": "2", "a": "1"}},
		{Key: "l", Type: "list", Items: []string{"x", "y"}},
		{Key: "z", Type: "zset", Items: []string{"m1:1.5", "a:b:2"}},
		{Key: "new", Type: "none"},
	}
	plan := BuildRollback(snaps)
	if plan.Warning != "" {
		t.Fatalf("unexpected warning: %s", plan.Warning)
	}
	// 顺序是「先全部 DEL，再逐个重建（重建后紧跟它的 TTL）」：
	// 一个 key 的重建与它的过期时间必须挨着，中间插别的 key 会让清单难读，
	// 更重要的是 SET s 之后紧跟 EXPIRE s，人一眼能看出这是一组。
	want := []string{
		"DEL s",
		"DEL h",
		"DEL l",
		"DEL z",
		"SET s hello",
		// 毫秒精度：快照记 60000ms，回滚用 PEXPIRE 而不是 EXPIRE
		"PEXPIRE s 60000",
		"HSET h a 1 b 2",
		"PERSIST h",
		"RPUSH l x y",
		"PERSIST l",
		"ZADD z 1.5 m1 2 a:b",
		"PERSIST z",
		"DEL new",
	}
	if !reflect.DeepEqual(plan.Commands, want) {
		t.Fatalf("got:\n%v\nwant:\n%v", plan.Commands, want)
	}
}

// 快照不完整（元素超限 / 不支持的类型）时如实告警，不生成半截恢复命令。
func TestBuildRollback_WarnsWhenIncomplete(t *testing.T) {
	plan := BuildRollback([]RedisSnapshot{
		{Key: "big", Type: "list", Truncated: true},
		{Key: "s", Type: "string", Value: "eA=="},
	})
	if plan.Warning == "" || !strings.Contains(plan.Warning, "big") {
		t.Fatalf("warning = %q", plan.Warning)
	}
	// 可恢复的那一个照常生成
	if !reflect.DeepEqual(plan.Commands, []string{"DEL s", "SET s x", "PERSIST s"}) {
		t.Fatalf("commands = %v", plan.Commands)
	}
}

// ACL 规则从左到右覆盖：+@all -@write 最终没有任何写权限。
func TestACLListAllowsWrite(t *testing.T) {
	cases := []struct {
		list string
		user string
		want bool
	}{
		{"user alice on #x ~* &* +@all -@dangerous", "alice", true},
		{"user alice on #x ~* &* -@all +@read", "alice", false},
		{"user alice on #x ~* &* +@all -@write", "alice", false},
		{"user bob on ... -@all +@read\nuser alice on ... -@all +@read +@write", "alice", true},
		{"user other on ... -@all", "alice", true}, // 看不到该用户 → 放行由执行兜底
	}
	for _, c := range cases {
		if got := aclListAllowsWrite(c.list, c.user); got != c.want {
			t.Errorf("%q / %s = %v, want %v", c.list, c.user, got, c.want)
		}
	}
}

// 行尾注释：只有「空白 + #」才算，key 里的 # 与引号内的 # 都不算。
func TestStripInlineComment(t *testing.T) {
	cases := []struct{ in, want string }{
		{"SET a 1 # comment", "SET a 1"},
		{"SET a#b 1", "SET a#b 1"},
		{`SET k "a # b"`, `SET k "a # b"`},
		{"HSET h f v", "HSET h f v"},
	}
	for _, c := range cases {
		if got := stripInlineComment(c.in); got != c.want {
			t.Errorf("%q => %q, want %q", c.in, got, c.want)
		}
	}
}

// 引号参数回写：空格与引号要转义，简单值保持裸写（回滚清单给人看）。
func TestQuoteArg(t *testing.T) {
	cases := []struct{ in, want string }{
		{"abc", "abc"},
		{"a b", `"a b"`},
		{"", `""`},
		{`a"b`, `"a\"b"`},
		{"a\nb", `"a\nb"`},
	}
	for _, c := range cases {
		if got := quoteArg(c.in); got != c.want {
			t.Errorf("%q => %q, want %q", c.in, got, c.want)
		}
	}
}

// 一次改多个 key 的命令：白名单不收，提示要说清怎么改。
func TestParseRedisScript_RejectsMultiKey(t *testing.T) {
	for _, in := range []string{
		"MSET a 1 b 2",
		"SETBIT k 3 1",
		"PFADD hll a",
		"SETRANGE k 0 xxx",
		"BITOP AND dst a b",
	} {
		if _, err := ParseRedisScript(in); err == nil {
			t.Errorf("%q must be rejected", in)
		}
	}
	// 单个 key 的等价写法要放行
	if _, err := ParseRedisScript("SET a 1\nSET b 2"); err != nil {
		t.Fatalf("SET per key must be accepted: %v", err)
	}
}

// LLEN / SCARD / ZCARD 供工单取值接口算元素总数。它们是 O(1) 只读命令，
// 必须留在「只读白名单」里——出了这个 map，Client.Read 一律拒绝。
func TestQueryCommandsAllowCounters(t *testing.T) {
	for _, name := range []string{"LLEN", "SCARD", "ZCARD"} {
		if !queryCommands[name] {
			t.Errorf("%s must be in queryCommands (needed by change preview)", name)
		}
	}
	// 顺带钉住：写命令绝不能被误加进只读白名单
	for _, name := range []string{"SET", "HSET", "DEL", "FLUSHALL"} {
		if queryCommands[name] {
			t.Errorf("%s must NOT be in queryCommands", name)
		}
	}
}

// LSET 需要 3 个参数（key index value）。和 SETNX 并在一组只校验 2 个时，
// `LSET k 0` 能过提交校验，要等执行到 Redis 才报「参数个数错误」——
// 那时同一张工单里前面的命令可能已经生效，回滚要多撤一条。
func TestParseRedisScript_LSetArity(t *testing.T) {
	if _, err := ParseRedisScript("LSET k 0"); err == nil {
		t.Error("LSET 缺 value 时必须拒绝")
	}
	if _, err := ParseRedisScript("LSET k 0 v"); err != nil {
		t.Errorf("合法的 LSET 不应被拒: %v", err)
	}
}
