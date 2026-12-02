package redisq

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestParseRedisScript_AcceptsFrontendCommands 守住「前端拼出来的命令永远过得了白名单」。
//
// 前端 web/src/pages/changes/redisCommands.ts 生成的每一行都要能在这里被
// ParseRedisScript 接受。用例集 testdata/frontend_commands.json 是**人维护**的：
// 白名单或前端生成规则一改，这个测试就该失败，提醒两边一起改。
//
// 为什么不构建期从 TS 自动生成用例集：那样前端拼错了用例跟着错，
// 测试会一起绿——它就成了「验证前端等于前端」的同义反复。
//
// 这条测试是「前端悄悄拼出不合法命令」的唯一防线。反方向（后端能解析但前端
// 拼不出来）不影响正确性，只影响体验，所以不在这里管。
func TestParseRedisScript_AcceptsFrontendCommands(t *testing.T) {
	path := filepath.Join("testdata", "frontend_commands.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var lines []string
	if err := json.Unmarshal(b, &lines); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	if len(lines) == 0 {
		// 空用例集会让这个测试永远绿，等于没有
		t.Fatal("用例集为空：至少放一条，否则这个测试什么也没守")
	}

	for _, line := range lines {
		if _, err := ParseRedisScript(line); err != nil {
			t.Errorf("前端会生成这一行，但后端拒绝：\n  %q\n  %v", line, err)
		}
	}
}

// TestFrontendCommands_PreserveArgumentBoundaries 检查用例集里的引用写法确实被
// 拆成了预期的参数个数。
//
// 只验「能解析」还不够：`SET k "a b"` 若被拆成 3 个参数，ParseRedisScript 也会
// 接受（SET 的 arity 是 >= 2），但落库的值就成了 `a` 而不是 `a b`。
// 这条盯的是**引号语义**——前端 quoteRedisArg 与后端 SplitArgs 必须对得上。
func TestFrontendCommands_PreserveArgumentBoundaries(t *testing.T) {
	cases := []struct {
		line    string
		wantArg []string // 期望的 Args（不含命令名）
	}{
		{`SET k "a b"`, []string{"k", "a b"}},
		{`SET k "say \"hi\""`, []string{"k", `say "hi"`}},
		{`SET k "l1\nl2"`, []string{"k", "l1\nl2"}},
		{`SET k ""`, []string{"k", ""}},
		{`HSET "my key" f "v with space"`, []string{"my key", "f", "v with space"}},
		{`ZADD k 1.5 m1 -2.5 m2`, []string{"k", "1.5", "m1", "-2.5", "m2"}},
		// 界面改值时用 KEEPTTL 保住毫秒级原 TTL，不能被拆进值里
		{`SET k v KEEPTTL`, []string{"k", "v", "KEEPTTL"}},
		// 值以 # 开头：前端会加引号，后端不能把它当行注释截掉
		{`SET k "#x"`, []string{"k", "#x"}},
	}

	for _, c := range cases {
		cmds, err := ParseRedisScript(c.line)
		if err != nil {
			t.Errorf("%q: %v", c.line, err)
			continue
		}
		if len(cmds) != 1 {
			t.Errorf("%q: 解析成 %d 条命令，期望 1 条", c.line, len(cmds))
			continue
		}
		got := cmds[0].Args
		if len(got) != len(c.wantArg) {
			t.Errorf("%q: 参数个数 %d，期望 %d（%q）", c.line, len(got), len(c.wantArg), got)
			continue
		}
		for i := range got {
			if got[i] != c.wantArg[i] {
				t.Errorf("%q: 第 %d 个参数 %q，期望 %q", c.line, i+1, got[i], c.wantArg[i])
			}
		}
	}
}
