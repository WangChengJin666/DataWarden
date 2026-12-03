package store

import (
	"context"
	"testing"

	"github.com/opensourceprj/datawarden/internal/model"
)

// notifyCfg 拼一个保存请求。凭据要能单独传空（表示不修改），
// 所以持续用这个 helper 而不是散落的字面量——四个字段都是字符串/布尔，极易看错位。
func notifyCfg(enabled bool, webhook, secret, baseURL string) *model.NotifySettings {
	return &model.NotifySettings{Enabled: enabled, Webhook: webhook, Secret: secret, BaseURL: baseURL}
}

// resetNotifySettings 把单行配置复位成空，让用例互不影响。
func resetNotifySettings(t *testing.T, s *NotifySettingsStore) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE notify_settings SET enabled=FALSE, webhook='', secret='', base_url='' WHERE id=1`); err != nil {
		t.Fatalf("reset notify settings: %v", err)
	}
}

// 迁移 0019 必须插好种子行：配置页第一次打开就要能读到一条完整的默认值。
func TestNotifySettings_SeedRowExists(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	resetNotifySettings(t, s)

	got, err := s.Get(context.Background())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Enabled {
		t.Error("默认应关闭通知")
	}
	if got.Webhook != "" || got.Secret != "" || got.BaseURL != "" {
		t.Errorf("默认应为空配置，得到 %+v", got)
	}
}

// 空白凭据表示「不修改」——这是本次最关键的一条：
// 密钥不回显给前端，页面上永远是空的；若把空值当清空写库，
// 管理员顺手改个对外地址就会把机器人凭据抹掉。
func TestNotifySettings_UpdateKeepsCredentialsWhenBlank(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s)

	if err := s.Update(ctx, notifyCfg(true, "https://hook.example.com/?access_token=t", "SECabc", "https://dw.example.com"), 7); err != nil {
		t.Fatalf("first update: %v", err)
	}
	// 第二次只改地址与开关，凭据留空
	if err := s.Update(ctx, notifyCfg(false, "", "", "https://new.example.com"), 8); err != nil {
		t.Fatalf("second update: %v", err)
	}

	got, err := s.Get(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Webhook == "" || got.Secret == "" {
		t.Fatalf("留空不应清空凭据，得到 webhook=%q secret=%q", got.Webhook, got.Secret)
	}
	if got.BaseURL != "https://new.example.com" {
		t.Errorf("base_url = %q，应被更新", got.BaseURL)
	}
	if got.Enabled {
		t.Error("enabled 应被更新为 false")
	}
	if got.UpdatedBy == nil || *got.UpdatedBy != 8 {
		t.Errorf("updated_by 应记录最后一次修改人，得到 %v", got.UpdatedBy)
	}
}

// 真的要清空凭据必须走 ClearCredentials，且顺手关掉开关——
// 没凭据还能「开启」只会在发送时一路失败。
func TestNotifySettings_ClearCredentials(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s)

	if err := s.Update(ctx, notifyCfg(true, "https://hook/x", "SECabc", "https://dw"), 7); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := s.ClearCredentials(ctx, 9); err != nil {
		t.Fatalf("clear: %v", err)
	}

	got, err := s.Get(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Webhook != "" || got.Secret != "" {
		t.Errorf("凭据应被清空，得到 %+v", got)
	}
	if got.Enabled {
		t.Error("清空凭据后必须同时关闭通知")
	}
}

// env 导入只在库为空时发生。
func TestNotifySettings_SeedIfEmpty(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s)

	seeded, err := s.SeedIfEmpty(ctx, "https://hook.example.com/?access_token=old", "SECold", "https://dw.example.com")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if !seeded {
		t.Fatal("库为空时应导入 env 配置")
	}
	got, _ := s.Get(ctx)
	if got.Webhook == "" || !got.Enabled {
		t.Fatalf("导入后应有凭据且开启，得到 %+v", got)
	}

	// 库里已有值：不再导入，避免每次重启覆盖管理员在页面上的修改
	seeded, err = s.SeedIfEmpty(ctx, "https://another/x", "SECother", "https://other")
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if seeded {
		t.Fatal("库已有配置时不应再次导入")
	}
	got, _ = s.Get(ctx)
	if got.Webhook != "https://hook.example.com/?access_token=old" {
		t.Errorf("管理员/首次导入的值不能被 env 覆盖，得到 %q", got.Webhook)
	}
}

// Mask 绝不吐凭据值，只给「是否已配置」。
func TestNotifySettings_MaskHidesCredentials(t *testing.T) {
	in := &model.NotifySettings{Enabled: true, Webhook: "https://hook/x?access_token=SECRET", Secret: "SECkey"}
	out := in.Mask()
	if out.Webhook != "" || out.Secret != "" {
		t.Fatalf("Mask 不能带凭据值，得到 %+v", out)
	}
	if !out.HasWebhook || !out.HasSecret {
		t.Errorf("Mask 应标记已配置，得到 %+v", out)
	}
	if !out.Enabled {
		t.Error("Mask 不应改动开关")
	}
}
