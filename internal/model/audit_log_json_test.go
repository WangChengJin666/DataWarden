package model

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestAuditLog_DetailSerializesAsObject 守住 detail 必须以 JSON 对象下发。
//
// Go 的 encoding/json 会把 []byte 序列化成 **base64 字符串**。审计页的三条
// 依赖 detail 的路径（语句/条件列、摘要回退、展开行面板）拿到的就都是
// "eyJzcWwiOiJzZWxlY3QgMSJ9" 这种字符串——取键全为 undefined，表现为整列
// 显示「—」、展开行说「这条记录没有附加详情」，而且**没有任何报错**。
//
// 变异哨兵：把 Detail 改回 []byte → 红。
func TestAuditLog_DetailSerializesAsObject(t *testing.T) {
	raw, err := json.Marshal(AuditLog{
		ID:     1,
		Action: "query.execute",
		Detail: json.RawMessage(`{"sql":"SELECT 1"}`),
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)

	// 必须是原样 JSON，而不是 base64。
	if !strings.Contains(got, `"detail":{"sql":"SELECT 1"}`) {
		t.Errorf("detail 没有以 JSON 对象下发：%s", got)
	}
	if strings.Contains(got, `"detail":"`) {
		t.Errorf("detail 被序列化成了字符串（base64），前端取不到任何键：%s", got)
	}

	// 空 detail 必须是 null / 对象，不能是空串（空串会让前端 `?? {}` 失效）。
	empty, err := json.Marshal(AuditLog{ID: 2})
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	if !strings.Contains(string(empty), `"detail":null`) {
		t.Errorf("空 detail 应序列化成 null：%s", empty)
	}
}
