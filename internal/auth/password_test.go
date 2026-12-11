package auth

import "testing"

// TestPasswordNotSetSentinel 守住「未设密码的账号用任何密码都登不进」。
//
// 变异哨兵：把 PasswordNotSetSentinel 改成一个合法的 bcrypt 哈希、
// 或把 IsPasswordSet 改成恒 true，下面几条会立刻变红。
// 这条不是回归保护——它防的是「钉钉自动建出来的账号被人用空密码或任意密码登录」。
func TestPasswordNotSetSentinel(t *testing.T) {
	if IsPasswordSet(PasswordNotSetSentinel) {
		t.Error("哨兵哈希不能被当成已设置密码")
	}
	// 空哈希同样不代表有密码：手工改库把 password_hash 清空时不能放行。
	if IsPasswordSet("") {
		t.Error("空哈希不能被当成已设置密码")
	}

	// 结构上必须失败：bcrypt 对非 bcrypt 串一律报 hash 格式错误。
	// 这三条覆盖「空密码」「哨兵本身」「任意密码」三种尝试。
	for _, plain := range []string{"", PasswordNotSetSentinel, "anything"} {
		if VerifyPassword(PasswordNotSetSentinel, plain) {
			t.Fatalf("哨兵哈希绝不能通过任何密码校验（plain=%q）", plain)
		}
	}
}

// TestIsPasswordSet_RealHash 确认判据不会误伤正常账号。
//
// 变异哨兵：把 IsPasswordSet 改成恒 false，这条会红——那样所有密码登录都会被拒。
func TestIsPasswordSet_RealHash(t *testing.T) {
	hash, err := HashPassword("P@ssw0rd!")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if !IsPasswordSet(hash) {
		t.Error("真实 bcrypt 哈希必须被识别为已设置密码")
	}
	if !VerifyPassword(hash, "P@ssw0rd!") {
		t.Error("真实密码应校验通过")
	}
}
