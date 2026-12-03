package mcp

import (
	"strings"
	"testing"
)

func TestRedactNativeError(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		bad  []string
	}{
		{
			name: "MySQL 表名不泄露",
			in:   "Error 1146 (42S02): Table 'shop.orders_x' doesn't exist",
			want: "doesn't exist",
			bad:  []string{"shop", "orders_x"},
		},
		{
			name: "PG 关系名不泄露",
			in:   `ERROR: relation "public.orders" does not exist (SQLSTATE 42P01)`,
			want: "does not exist",
			bad:  []string{"orders", "public"},
		},
		{
			name: "去掉 IP:端口",
			in:   "dial tcp 10.1.2.3:3306: connect: connection refused",
			want: "connection refused",
			bad:  []string{"10.1.2.3", "3306"},
		},
		{
			name: "保留 near 提示（模型要靠它改语句）",
			in:   "Error 1064 (42000): You have an error in your SQL syntax; near 'FORM users' at line 1",
			want: "near 'FORM users'",
			bad:  nil,
		},
		{
			name: "遮蔽凭据",
			in:   "connect failed: password=hunter2",
			want: "***",
			bad:  []string{"hunter2"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := redactNativeError(c.in)
			if c.want != "" && !strings.Contains(got, c.want) {
				t.Errorf("redacted = %q, want containing %q", got, c.want)
			}
			for _, b := range c.bad {
				if strings.Contains(got, b) {
					t.Errorf("redacted = %q still contains %q", got, b)
				}
			}
		})
	}
}
