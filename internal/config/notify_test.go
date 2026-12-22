package config

import (
	"strings"
	"testing"
)

// 未配置 webhook 时通知整个关闭：BaseURL 仍可配（不影响启动），
// 这样「先把地址填上、机器人等运维去建」这种上线顺序不会被卡住。
func TestLoad_NotifyDefaultsOff(t *testing.T) {
	env := map[string]string{"DATABASE_URL": "postgres://localhost/datawarden"}
	cfg, err := Load(func(key string) string { return envWithKey(env)[key] })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DingTalkWebhook != "" {
		t.Errorf("DingTalkWebhook = %q, want empty", cfg.DingTalkWebhook)
	}
	if cfg.DingTalkSecret != "" {
		t.Errorf("DingTalkSecret = %q, want empty", cfg.DingTalkSecret)
	}
	if cfg.NotifyBaseURL != "" {
		t.Errorf("NotifyBaseURL = %q, want empty", cfg.NotifyBaseURL)
	}
}

// webhook 是凭据，也是最容易填错的一项：非 http(s) 直接拒绝启动。
//
// 这里必须「拒绝启动」而不是「忽略该配置」：填的是 ftp:// 或漏了协议头的
// 时候，静默失效的表现是「上线一周后才发现没收到任何通知」，而启动失败
// 一眼就能看到。
func TestLoad_RejectsInvalidDingTalkWebhook(t *testing.T) {
	for _, wh := range []string{
		"oapi.dingtalk.com/robot/send?access_token=x", // 漏协议头
		"ftp://oapi.dingtalk.com/robot/send",
		"://bad",
	} {
		env := map[string]string{
			"DATABASE_URL":     "postgres://localhost/datawarden",
			"DINGTALK_WEBHOOK": wh,
		}
		if _, err := Load(func(key string) string { return envWithKey(env)[key] }); err == nil {
			t.Errorf("webhook %q 应被拒绝", wh)
		}
	}
}

func TestLoad_AcceptsDingTalkConfig(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL":     "postgres://localhost/datawarden",
		"DINGTALK_WEBHOOK": "https://oapi.dingtalk.com/robot/send?access_token=abc",
		"DINGTALK_SECRET":  "SECxxx",
		"NOTIFY_BASE_URL":  "https://dw.example.com/",
	}
	cfg, err := Load(func(key string) string { return envWithKey(env)[key] })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DingTalkWebhook != env["DINGTALK_WEBHOOK"] {
		t.Errorf("DingTalkWebhook = %q", cfg.DingTalkWebhook)
	}
	if cfg.DingTalkSecret != "SECxxx" {
		t.Errorf("DingTalkSecret = %q", cfg.DingTalkSecret)
	}
	// 末尾斜杠在这里就吃掉：链接拼装处不再各自 Trim。
	if cfg.NotifyBaseURL != "https://dw.example.com" {
		t.Errorf("NotifyBaseURL = %q, want 去掉末尾斜杠", cfg.NotifyBaseURL)
	}
}

// BaseURL 也要校验：能配出 javascript: 这种值的话，它会在前端被当成
// 路由拼接，拼出来的东西点不开还很难查。
func TestLoad_RejectsInvalidNotifyBaseURL(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL":    "postgres://localhost/datawarden",
		"NOTIFY_BASE_URL": "dw.example.com",
	}
	if _, err := Load(func(key string) string { return envWithKey(env)[key] }); err == nil {
		t.Fatal("不带协议头的 NOTIFY_BASE_URL 应被拒绝")
	}
}

// 校验失败的错误信息**不能回显配置值**：webhook 的 query 里就是 access_token，
// 而启动期的错误会被打进日志。
func TestLoad_WebhookErrorDoesNotEchoSecret(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL":     "postgres://localhost/datawarden",
		"DINGTALK_WEBHOOK": "oapi.dingtalk.com/robot/send?access_token=SUPERSECRETVALUE",
	}
	_, err := Load(func(key string) string { return envWithKey(env)[key] })
	if err == nil {
		t.Fatal("漏协议头应被拒绝")
	}
	if strings.Contains(err.Error(), "SUPERSECRETVALUE") {
		t.Fatalf("错误信息泄露了凭据：%v", err)
	}
	if strings.Contains(err.Error(), "access_token") {
		t.Fatalf("错误信息不应包含 query 片段：%v", err)
	}
}
