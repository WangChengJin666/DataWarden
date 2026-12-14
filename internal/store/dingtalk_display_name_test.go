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
// 变异哨兵：把 backfillDisplayName 的 WHERE 里的 `btrim(display_name) = ''`
// 去掉（变成无条件覆盖）→ 「超管手填的姓名被钉钉昵称盖掉」那条断言红。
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
