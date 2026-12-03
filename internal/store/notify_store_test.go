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
	// seeded_at 也要复位：它是「是否初始化过」的唯一判据，用例之间不复位会互相影响。
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE notify_settings SET enabled=FALSE, webhook='', secret='', base_url='',
		   seeded_at=NULL, updated_by=NULL WHERE id=1`); err != nil {
		t.Fatalf("reset notify settings: %v", err)
	}
}

// 迁移必须插好种子行：配置页第一次打开就要能读到一条完整的默认值。
//
// 这里**先直接数行再断言字段**：早先只断言 Get 返回全空，
// 而 Get 对「行不存在」也返回全空默认值——把迁移里的 INSERT 删掉，
// 这条测试照样全绿，等于什么也没守住。
func TestNotifySettings_SeedRowExists(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	resetNotifySettings(t, s)

	var n int
	if err := s.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM notify_settings WHERE id = 1`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("notify_settings 应有且只有 id=1 的种子行，实际 %d 行", n)
	}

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

// env 导入只在「从未初始化过」时发生一次。
func TestNotifySettings_SeedIfEmpty(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s)

	seeded, err := s.SeedIfEmpty(ctx, "https://hook.example.com/?access_token=old", "SECold", "https://dw.example.com")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if !seeded {
		t.Fatal("从未初始化时应导入 env 配置")
	}
	got, _ := s.Get(ctx)
	if got.Webhook == "" || !got.Enabled {
		t.Fatalf("导入后应有凭据且开启，得到 %+v", got)
	}

	// 已导入过：不再导入，避免每次重启覆盖管理员在页面上的修改
	seeded, err = s.SeedIfEmpty(ctx, "https://another/x", "SECother", "https://other")
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if seeded {
		t.Fatal("已初始化过时不应再次导入")
	}
	got, _ = s.Get(ctx)
	if got.Webhook != "https://hook.example.com/?access_token=old" {
		t.Errorf("首次导入的值不能被 env 覆盖，得到 %q", got.Webhook)
	}
}

// **管理员清空凭据 + 关闭通知之后，重启不能被 env 复活。**
//
// 这条是本次复核发现的真实缺陷的回归测试：早先用「webhook 与 base_url 都为空」
// 判断「没初始化过」，而 ClearCredentials 恰好把这两列清空，
// 于是「清空 → 重启」会把旧凭据写回并强制开启通知。
// 「关掉通知」是应急动作（刷屏、webhook 泄露），重启后自己恢复发送不可接受。
func TestNotifySettings_ClearThenSeedDoesNotResurrect(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s)

	envWebhook := "https://hook.example.com/?access_token=OLD"
	if _, err := s.SeedIfEmpty(ctx, envWebhook, "SECold", "https://dw.example.com"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// 管理员在页面上清空并关闭
	if err := s.ClearCredentials(ctx, 7); err != nil {
		t.Fatalf("clear: %v", err)
	}

	// 模拟重启：env 里那三个值还在（升级后没人会去删）
	seeded, err := s.SeedIfEmpty(ctx, envWebhook, "SECold", "https://dw.example.com")
	if err != nil {
		t.Fatalf("seed after clear: %v", err)
	}
	if seeded {
		t.Fatal("管理员已经清空过，重启不应再导入 env 配置")
	}
	got, err := s.Get(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Webhook != "" || got.Secret != "" || got.Enabled {
		t.Fatalf("清空后重启仍被复活：%+v（关掉通知是应急动作，不能被重启逆转）", got)
	}
}

// 只配了平台地址（NOTIFY_BASE_URL）、没有 webhook 的部署：
// 不能因为 env 有值就顺手把通知打开——页面会显示「已启用」而实际发不出去。
func TestNotifySettings_SeedBaseURLOnlyDoesNotEnable(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s)

	seeded, err := s.SeedIfEmpty(ctx, "", "", "https://dw.example.com")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if seeded {
		t.Fatal("没有 webhook 时不应执行导入")
	}
	got, _ := s.Get(ctx)
	if got.Enabled {
		t.Error("只有 base_url 时不应把通知打开")
	}
	if got.BaseURL != "" {
		t.Errorf("启动期不应写入 base_url（由页面维护），得到 %q", got.BaseURL)
	}
}

// 配置行被手工删掉后，「保存成功」必须是假的：写路径要报出来。
func TestNotifySettings_WriteFailsWhenRowMissing(t *testing.T) {
	pool := setupPool(t)
	s := NewNotifySettingsStore(pool)
	ctx := context.Background()
	resetNotifySettings(t, s)

	if _, err := pool.Exec(ctx, `DELETE FROM notify_settings WHERE id = 1`); err != nil {
		t.Fatalf("delete row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`INSERT INTO notify_settings (id) VALUES (1) ON CONFLICT DO NOTHING`)
	})

	if err := s.Update(ctx, notifyCfg(true, "https://hook/x", "", ""), 1); err == nil {
		t.Fatal("行不存在时 Update 应报错，否则页面显示「已保存」而库里什么都没有")
	}
	if err := s.ClearCredentials(ctx, 1); err == nil {
		t.Fatal("行不存在时 ClearCredentials 应报错")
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

// **迁移 0020 不能堵死「老部署首次升级」的 env 导入路径。**
//
// 0020 每次启动重跑，且排在 SeedIfEmpty 之前。如果它把种子行的 seeded_at
// 直接回填（不论什么条件），那么 0019 刚插的空行立刻变成「已初始化」，
// SeedIfEmpty 永远跳过——所有老部署升级后通知静默消失。
// 这条用例模拟「干净的 0019 种子行 + env 里有配置」这个升级瞬间。
func TestNotifySettings_FreshRowStillImportsEnv(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s) // 置空 + seeded_at = NULL，等价于刚 migrate 完的状态

	seeded, err := s.SeedIfEmpty(ctx, "https://hook.example.com/?access_token=legacy", "SEClegacy", "")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if !seeded {
		t.Fatal("干净种子行必须能导入 env 配置，否则老部署升级后通知会静默消失")
	}
}

// 在页面上保存过之后，env 不能再覆盖。
func TestNotifySettings_PageSaveBlocksEnvSeed(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s)

	if err := s.Update(ctx, notifyCfg(true, "https://from-page/x", "", ""), 1); err != nil {
		t.Fatalf("update: %v", err)
	}
	seeded, err := s.SeedIfEmpty(ctx, "https://from-env/y", "", "")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if seeded {
		t.Fatal("管理员在页面上保存过，env 不应再覆盖")
	}
	if got, _ := s.Get(ctx); got.Webhook != "https://from-page/x" {
		t.Fatalf("页面上的值被 env 覆盖了：%q", got.Webhook)
	}
}

// 在页面上把凭据与地址都清空后保存：env 也不能复活它。
func TestNotifySettings_ClearAllThenSaveBlocksEnv(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s)

	if err := s.Update(ctx, notifyCfg(false, "", "", ""), 1); err != nil {
		t.Fatalf("update: %v", err)
	}
	seeded, err := s.SeedIfEmpty(ctx, "https://from-env/y", "", "")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if seeded {
		t.Fatal("管理员清空后保存过，env 不应复活")
	}
}

// 导入不能覆盖库里已有的值（与 0019 注释的承诺一致：每次刷新都覆盖会等死）。
//
// 场景：某个环境在 0019 时代已经导入过 webhook，之后 env 里又换了一个新的；
// 重启时若无条件用 env 覆盖，管理员在页面上没动过的那份会被悄悄换掉。
// 「空 = 不修改」是这套存储的通用约定，导入路径也要遵守。
func TestNotifySettings_SeedDoesNotOverwriteExistingValues(t *testing.T) {
	s := NewNotifySettingsStore(setupPool(t))
	ctx := context.Background()
	resetNotifySettings(t, s)

	// 模拟 0019 时代导入过的行：有 webhook，但 seeded_at 仍是 NULL
	if _, err := s.pool.Exec(ctx, `UPDATE notify_settings SET webhook='https://kept/x', enabled=TRUE WHERE id=1`); err != nil {
		t.Fatalf("seed row: %v", err)
	}

	seeded, err := s.SeedIfEmpty(ctx, "https://from-env/y", "", "")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	// 这次会命中 seeded_at IS NULL（第一次带标记的启动），但**不得覆盖已有值**
	if seeded {
		t.Log("命中了导入（首次带 seeded_at 的启动），但值必须保持不变")
	}
	got, _ := s.Get(ctx)
	if got.Webhook != "https://kept/x" {
		t.Fatalf("已有的 webhook 被 env 覆盖了：%q", got.Webhook)
	}
}
