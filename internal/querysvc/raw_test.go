package querysvc

import (
	"strings"
	"testing"
)

func TestNormalizeMongoInput(t *testing.T) {
	cases := []struct {
		name       string
		collection string
		filter     string
		command    string
		wantCol    string
		wantOp     string
		wantArgs   string
		wantErrSub string
	}{
		{"集合+过滤", "users", `{"a":1}`, "", "users", "find", `({"a":1})`, ""},
		{"过滤缺省为 {}", "users", "", "", "users", "find", "({})", ""},
		{"过滤必须是对象", "users", `[1,2]`, "", "", "", "", "JSON object"},
		{"缺集合", "", "", "", "", "", "", "collection"},
		{"命令行优先", "", "", `db.users.find({"a":1})`, "users", "find", `({"a":1})`, ""},
		// 链式 sort/limit 必须原样保留在 Args 里（此前 MCP 侧 command 硬传空串，
		// 这条路径根本走不到；而 adapter 的 find 曾把链式调用截掉）。
		{"带链式 sort/limit 的命令", "", "", `db.users.find({}).sort({"_id":-1}).limit(10)`,
			"users", "find", `({}).sort({"_id":-1}).limit(10)`, ""},
		// command 优先于结构化 collection/filter
		{"命令行优先于结构化输入", "users", `{"a":1}`, `db.orders.find({"b":2})`,
			"orders", "find", `({"b":2})`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			col, op, args, err := NormalizeMongoInput(c.collection, c.filter, c.command)
			if c.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErrSub) {
					t.Fatalf("err = %v, want containing %q", err, c.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if col != c.wantCol || op != c.wantOp || args != c.wantArgs {
				t.Errorf("(col, op, args) = (%q, %q, %q), want (%q, %q, %q)",
					col, op, args, c.wantCol, c.wantOp, c.wantArgs)
			}
		})
	}
}

func TestRedisSubject(t *testing.T) {
	// key 优先于 pattern：两者都给时按精确 key 处理（与 handler 现状一致）
	if got := RedisSubject("k", "p*"); got != "k" {
		t.Errorf("subject = %q, want k", got)
	}
	if got := RedisSubject("", "p*"); got != "p*" {
		t.Errorf("subject = %q, want p*", got)
	}
	if got := RedisSubject("", ""); got != "" {
		t.Errorf("subject = %q, want empty", got)
	}
}
