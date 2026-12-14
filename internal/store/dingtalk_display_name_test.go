package store

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
)

// 扫码建号必须把钉钉昵称写进 display_name。
//
// 变异哨兵：把分支 3 的 INSERT 里去掉 display_name（或传成 ''）→ 本用例红。
func TestDingTalkResolveLogin_CreatesAccountWithName(t *testing.T) {
	s, us := newDingTalkFixture(t)
	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	mobile := "139" + uniq[len(uniq)-8:]

	res, err := s.ResolveLogin(context.Background(), model.DingTalkIdentity{
		UnionID: "union-dn-" + uniq, Mobile: mobile, Name: "  赵六  ",
	})
	if err != nil {
		t.Fatalf("ResolveLogin: %v", err)
	}
	if !res.Created {
		t.Fatalf("应为新建账号，实际 %+v", res)
	}

	got, err := us.Get(context.Background(), res.UserID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	// 首尾空白必须去掉：否则列表里会出现「  赵六  」这种带空格的姓名。
	if got.DisplayName != "赵六" {
		t.Errorf("display_name = %q, want 赵六（已 trim）", got.DisplayName)
	}
}

// 已绑定账号再次扫码时，姓名为空才补写。
//
// 变异哨兵：把 backfillDisplayName 的整个 WHERE 条件
// （`btrim(display_name, dingtalkBlankChars) = ''`）去掉，变成无条件覆盖
// → 「超管手填的姓名被钉钉昵称盖掉」那条断言红。
// （只把空白集换回默认的 `btrim(display_name)` 不会让本用例红——
//   那是 TestDingTalkResolveLogin_BackfillsOverNonASCIIBlankName 守的。）
func TestDingTalkResolveLogin_BackfillsNameOnlyWhenEmpty(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	mobile := "137" + uniq[len(uniq)-8:]
	id := model.DingTalkIdentity{UnionID: "union-bf-" + uniq, Mobile: mobile}

	// 第一次：钉钉没给昵称（通讯录权限没开全），建出来的账号姓名为空。
	first, err := s.ResolveLogin(ctx, id)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	got, _ := us.Get(ctx, first.UserID)
	if got.DisplayName != "" {
		t.Fatalf("首次建号 display_name = %q, want 空", got.DisplayName)
	}

	// 第二次：钉钉给了昵称 → 补写。
	id.Name = "孙七"
	if _, err := s.ResolveLogin(ctx, id); err != nil {
		t.Fatalf("second: %v", err)
	}
	got, _ = us.Get(ctx, first.UserID)
	if got.DisplayName != "孙七" {
		t.Fatalf("补写后 display_name = %q, want 孙七", got.DisplayName)
	}

	// 第三次：超管手填的姓名优先，钉钉昵称不得覆盖。
	if err := us.UpdateProfile(ctx, first.UserID, "", model.RoleDeveloper, nil, "孙七（手填）"); err != nil {
		t.Fatalf("update profile: %v", err)
	}
	id.Name = "钉钉昵称"
	if _, err := s.ResolveLogin(ctx, id); err != nil {
		t.Fatalf("third: %v", err)
	}
	got, _ = us.Get(ctx, first.UserID)
	if got.DisplayName != "孙七（手填）" {
		t.Fatalf("display_name = %q：超管手填的姓名被钉钉昵称覆盖了", got.DisplayName)
	}
}

// 钉钉昵称超长时截断到上限，而不是拒绝登录。
//
// 变异哨兵：把 trimDisplayName 里的截断去掉 → 本用例红。
func TestDingTalkResolveLogin_TruncatesLongName(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	mobile := "136" + uniq[len(uniq)-8:]

	long := strings.Repeat("名", model.MaxDisplayNameLen+10)
	res, err := s.ResolveLogin(ctx, model.DingTalkIdentity{
		UnionID: "union-long-" + uniq, Mobile: mobile, Name: long,
	})
	if err != nil {
		t.Fatalf("ResolveLogin: %v", err)
	}
	got, _ := us.Get(ctx, res.UserID)
	if n := len([]rune(got.DisplayName)); n != model.MaxDisplayNameLen {
		t.Fatalf("display_name 长度 = %d, want %d", n, model.MaxDisplayNameLen)
	}
}

// 绑定到已有密码账号时，姓名为空同样补写（分支 2）。
//
// 变异哨兵：删掉分支 2 里的 backfillDisplayName 调用 → 本用例红。
func TestDingTalkResolveLogin_BindsAndBackfillsName(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	// 分支 2 是按 username == 手机号 命中，所以账号名必须就是手机号。
	mobile := "135" + uniq[len(uniq)-8:]
	uid := mustCreateUser(t, us, mobile, string(model.RoleDeveloper))

	res, err := s.ResolveLogin(ctx, model.DingTalkIdentity{
		UnionID: "union-bind-" + uniq, Mobile: mobile, Name: "周八",
	})
	if err != nil {
		t.Fatalf("ResolveLogin: %v", err)
	}
	if !res.Bound || res.Created {
		t.Fatalf("应走绑定分支，实际 %+v", res)
	}
	got, _ := us.Get(ctx, uid)
	if got.DisplayName != "周八" {
		t.Fatalf("display_name = %q, want 周八", got.DisplayName)
	}
}

// 截断点落在空白上时，库里不能留下看不见的尾随空格。
//
// 为什么这条不是「显示难看」的小事：审计页按姓名精确匹配（`u.display_name = $n`），
// 照着屏幕上的名字搜会搜不到——屏幕上看着一样，库里多了个空格。
//
// 构造：63 个「名」+ 一个空格 + 10 个「字」。先 trim（首尾无空白，不变），
// 再截到 64 个 rune 正好落在那个空格上 → 截断结果以空格结尾，
// 必须在返回前再 trim 一次。
//
// 变异哨兵：把 trimDisplayName 里截断后的那次 strings.TrimSpace 去掉 → 本用例红。
func TestDingTalkResolveLogin_TruncatedNameHasNoTrailingSpace(t *testing.T) {
	s, us := newDingTalkFixture(t)
	ctx := context.Background()
	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	mobile := "134" + uniq[len(uniq)-8:]

	name := strings.Repeat("名", model.MaxDisplayNameLen-1) + " " + strings.Repeat("字", 10)
	res, err := s.ResolveLogin(ctx, model.DingTalkIdentity{
		UnionID: "union-trail-" + uniq, Mobile: mobile, Name: name,
	})
	if err != nil {
		t.Fatalf("ResolveLogin: %v", err)
	}
	got, err := us.Get(ctx, res.UserID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.DisplayName != strings.TrimSpace(got.DisplayName) {
		t.Fatalf("display_name = %q：截断后留下了首尾空白（审计页按姓名精确匹配会搜不到）", got.DisplayName)
	}
	// 顺带钉住长度确实截到了上限，而不是被 trim 成短一截后没人发现。
	if n := len([]rune(got.DisplayName)); n != model.MaxDisplayNameLen-1 {
		t.Fatalf("display_name 长度 = %d, want %d（去掉尾空格后）", n, model.MaxDisplayNameLen-1)
	}
}

// 库里存着「只含非 ASCII 空白」的姓名时，钉钉昵称仍然要能补写进去。
//
// 判「姓名是否为空」Go 侧是 strings.TrimSpace（认 25 个空白字符，含 U+3000），
// SQL 侧若用默认的 `btrim(x)`（只裁 ASCII 空格）就会分叉：Go 认为空、SQL 认为不空，
// 于是永远补不上——账号一直显示一个看不见的姓名，扫码多少次都一样。
//
// 这条直接把 U+3000 写进库（绕开所有 trim），再扫码，验证补写生效。
//
// 变异哨兵：把 backfillDisplayName 的 WHERE 改回默认 `btrim(display_name) = ''`
// → 本用例红。
func TestDingTalkResolveLogin_BackfillsOverNonASCIIBlankName(t *testing.T) {
	pool := setupPool(t)
	s := NewDingTalkLoginStore(pool)
	us := NewUserStore(pool)
	ctx := context.Background()
	uniq := strconv.FormatInt(time.Now().UnixNano(), 36)
	mobile := "133" + uniq[len(uniq)-8:]
	id := model.DingTalkIdentity{UnionID: "union-nbsp-" + uniq, Mobile: mobile}

	// 第一次：钉钉没给昵称，建出来的账号姓名为空。
	first, err := s.ResolveLogin(ctx, id)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	// 直接写一个「只含全角空格」的姓名：没有任何 Go 侧路径能造出这个值，
	// 只能绕过 store 用 SQL 写（模拟历史数据 / 手工改库）。
	if _, err := pool.Exec(ctx,
		`UPDATE app_user SET display_name = $1 WHERE id = $2`, "\u3000", first.UserID,
	); err != nil {
		t.Fatalf("seed blank name: %v", err)
	}

	// 第二次：钉钉给了昵称 → 必须补写（Go 认为 U+3000 是空白，即「姓名为空」）。
	id.Name = "郑九"
	if _, err := s.ResolveLogin(ctx, id); err != nil {
		t.Fatalf("second: %v", err)
	}
	got, err := us.Get(ctx, first.UserID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.DisplayName != "郑九" {
		t.Fatalf("display_name = %q, want 郑九：库里存着 U+3000 时补写没生效（SQL 与 Go 的空白集不同口径）", got.DisplayName)
	}
}
