package secret

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func testKey() []byte {
	key := make([]byte, KeyLen)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return key
}

func mustCipher(t *testing.T) *Cipher {
	t.Helper()
	c, err := NewCipher(testKey())
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	return c
}

// 往返：加密后能解回原文。
func TestSealOpen_RoundTrip(t *testing.T) {
	c := mustCipher(t)
	for _, plain := range []string{"p@ssw0rd", "含中文的密码", "a", strings.Repeat("x", 4096)} {
		sealed, err := c.Seal(plain)
		if err != nil {
			t.Fatalf("Seal(%q): %v", plain, err)
		}
		if !IsSealed(sealed) {
			t.Fatalf("Seal(%q) = %q，缺少 dwenc: 前缀", plain, sealed)
		}
		// 只对足够长的明文查「密文里没有明文」：短明文（如 "a"）会偶然
		// 出现在 base64 字符里，那是随机碰撞不是泄漏。
		if len(plain) >= 8 && strings.Contains(sealed, plain) {
			t.Fatalf("密文里出现了明文：%q", sealed)
		}
		got, err := c.Open(sealed)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if got != plain {
			t.Fatalf("Open = %q, want %q", got, plain)
		}
	}
}

// 空密码必须保持空：给它造一段密文会让 HasPassword 被误判成「已配置」。
//
// 变异哨兵：把 Seal 的空串早退删掉 → 空串会被加密，本条红。
func TestSeal_EmptyStaysEmpty(t *testing.T) {
	c := mustCipher(t)
	sealed, err := c.Seal("")
	if err != nil {
		t.Fatalf("Seal(\"\"): %v", err)
	}
	if sealed != "" {
		t.Fatalf("Seal(\"\") = %q, want empty", sealed)
	}
	if IsSealed(sealed) {
		t.Fatal("空串不该被当成密文")
	}
	got, err := c.Open("")
	if err != nil {
		t.Fatalf("Open(\"\"): %v", err)
	}
	if got != "" {
		t.Fatalf("Open(\"\") = %q, want empty", got)
	}
}

// 同一明文两次加密必须得到不同密文（nonce 随机）。
// 这条同时是给「别拿密文相等做断言」的读者一个反例。
func TestSeal_NonceIsRandom(t *testing.T) {
	c := mustCipher(t)
	a, err := c.Seal("same")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	b, err := c.Seal("same")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if a == b {
		t.Fatal("两次加密得到相同密文：nonce 没有随机化")
	}
}

// 混合期兼容：不带前缀的值是遗留明文，原样返回。
//
// 变异哨兵：把 Open 的 `!IsSealed` 早退删掉 → 明文会走解密并报
// ErrMalformed，本条红。回填完成后这个分支不再命中，但升级窗口内
// 缺了它就是「所有数据源连不上」。
func TestOpen_LegacyPlaintextPassthrough(t *testing.T) {
	c := mustCipher(t)
	const legacy = "plain-pass"
	if IsSealed(legacy) {
		t.Fatal("遗留明文不该被判成密文")
	}
	got, err := c.Open(legacy)
	if err != nil {
		t.Fatalf("Open(legacy): %v", err)
	}
	if got != legacy {
		t.Fatalf("Open(legacy) = %q, want %q", got, legacy)
	}
}

// 换密钥后老密文必须明确报 ErrKeyMismatch，而不是含糊的解密失败。
//
// 变异哨兵：把 kid 比对去掉 → 落到 GCM 认证失败（ErrDecrypt），
// 本条红。区分两者是为了让运维一眼看出「主密钥配错了」而不是
// 「数据库被篡改了」。
func TestOpen_DifferentKeyReportsMismatch(t *testing.T) {
	old := mustCipher(t)
	sealed, err := old.Seal("pw")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	otherKey := testKey()
	otherKey[0] ^= 0xff
	other, err := NewCipher(otherKey)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	if other.KeyID() == old.KeyID() {
		t.Fatal("两把不同密钥的指纹相同，kid 无法区分密钥")
	}

	if _, err := other.Open(sealed); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("err = %v, want ErrKeyMismatch", err)
	}
}

// 密文被篡改必须报错，且绝不能退化成空密码或半截明文。
//
// 变异哨兵：把 Open 的错误分支改成 `return "", nil` → 本条红。
// 这是本包最重要的一条：静默返回空密码会让管理员去改目标库密码。
func TestOpen_TamperedCiphertextFails(t *testing.T) {
	c := mustCipher(t)
	sealed, err := c.Seal("s3cr3t")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	// 翻转 payload **中间**的字节（解码后再编码），而不是改最后一个 base64 字符。
	//
	// 为什么不能改末字符：payload 长度不是 3 的倍数时，末字符只承载 1~2 个有效
	// bit，其余是 padding bit，而 RawURLEncoding 不校验 trailing bit——改末字符有
	// 约 1/4 概率解码出**完全相同的字节**，篡改等于没改。实测这条曾随机红
	// （-count=1000 失败 237 次），会把 CI 变成不可信噪声。
	parts := strings.SplitN(sealed, ":", 4)
	raw, derr := base64.RawURLEncoding.DecodeString(parts[3])
	if derr != nil {
		t.Fatalf("decode payload: %v", derr)
	}
	raw[len(raw)/2] ^= 0xFF
	tampered := strings.Join([]string{parts[0], parts[1], parts[2],
		base64.RawURLEncoding.EncodeToString(raw)}, ":")

	got, err := c.Open(tampered)
	if err == nil {
		t.Fatalf("篡改后的密文不该解得开（got %q）", got)
	}
	if !errors.Is(err, ErrDecrypt) {
		t.Fatalf("err = %v, want ErrDecrypt", err)
	}
	if got != "" {
		t.Fatalf("解密失败时必须返回空串，不能带出半截数据：%q", got)
	}
}

// 未知版本必须报 ErrUnsupportedVersion，而不是当明文放行。
func TestOpen_UnknownVersion(t *testing.T) {
	c := mustCipher(t)
	sealed, _ := c.Seal("pw")
	parts := strings.SplitN(sealed, ":", 4)
	parts[1] = "v9"
	_, err := c.Open(strings.Join(parts, ":"))
	if !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("err = %v, want ErrUnsupportedVersion", err)
	}
}

// payload 恰好只有 nonce（缺密文与 tag）必须报 ErrMalformed，而不是落到
// GCM 的「认证失败」（ErrDecrypt）——后者会把「结构残缺」误报成
// 「密文被篡改 / 密钥不对」，引导排查方向跑偏。
//
// 变异哨兵：把 Open 的长度下界改回 `len(raw) < nonceSize` → 本条红。
func TestOpen_PayloadWithoutTagIsMalformed(t *testing.T) {
	c := mustCipher(t)
	nonce := make([]byte, c.aead.NonceSize())
	in := "dwenc:v1:" + c.KeyID() + ":" + base64.RawURLEncoding.EncodeToString(nonce)
	if _, err := c.Open(in); !errors.Is(err, ErrMalformed) {
		t.Fatalf("Open(%q) err = %v, want ErrMalformed", in, err)
	}
}

// 换错主密钥的错误信息里**不能带当前密钥的指纹**：kid 是密钥的确定性指纹，
// 回显给客户端等于送出离线验证候选密钥的判据。
//
// 变异哨兵：把 ErrKeyMismatch 的错误信息改回带 `current kid=%s` → 本条红。
func TestOpen_KeyMismatchErrorDoesNotLeakCurrentKID(t *testing.T) {
	c := mustCipher(t)
	otherKey := make([]byte, KeyLen)
	for i := range otherKey {
		otherKey[i] = byte(200 - i)
	}
	other, err := NewCipher(otherKey)
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	sealed, err := other.Seal("pw")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	_, err = c.Open(sealed)
	if !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("err = %v, want ErrKeyMismatch", err)
	}
	if strings.Contains(err.Error(), c.KeyID()) {
		t.Fatalf("错误信息回显了当前主密钥的指纹：%v", err)
	}
}

// 结构非法的密文必须报 ErrMalformed。
func TestOpen_Malformed(t *testing.T) {
	c := mustCipher(t)
	cases := []string{
		"dwenc:v1",                             // 段数不够
		"dwenc:v1:" + c.KeyID(),                // 缺 payload
		"dwenc:v1:" + c.KeyID() + ":!!!notb64", // payload 不是 base64url
		"dwenc:v1:" + c.KeyID() + ":AAAA",      // payload 比 nonce 还短
	}
	for _, in := range cases {
		if _, err := c.Open(in); !errors.Is(err, ErrMalformed) {
			t.Errorf("Open(%q) err = %v, want ErrMalformed", in, err)
		}
	}
}

// 主密钥必须是正好 32 字节的 base64：短密钥 / 弱口令一律拒绝。
//
// 变异哨兵：把长度校验放宽成 `len(key) == 0` → 短密钥用例红。
func TestParseKey(t *testing.T) {
	good := base64.StdEncoding.EncodeToString(testKey())
	if _, err := ParseKey(good); err != nil {
		t.Fatalf("ParseKey(good): %v", err)
	}
	// 首尾空白要容忍：.env 里手滑多打个空格不该让服务起不来。
	if _, err := ParseKey("  " + good + "\n"); err != nil {
		t.Fatalf("ParseKey(带空白): %v", err)
	}

	bad := map[string]string{
		"空":       "",
		"   ":     "   ",
		"非base64": "not base64!!",
		"短":       base64.StdEncoding.EncodeToString(make([]byte, 16)),
		"长":       base64.StdEncoding.EncodeToString(make([]byte, 48)),
	}
	for name, in := range bad {
		if _, err := ParseKey(in); err == nil {
			t.Errorf("ParseKey(%s=%q) 应当报错", name, in)
		}
	}
}

func TestNewCipher_RejectsWrongKeyLength(t *testing.T) {
	for _, n := range []int{0, 16, 31, 33} {
		if _, err := NewCipher(make([]byte, n)); err == nil {
			t.Errorf("NewCipher(%d 字节) 应当报错", n)
		}
	}
}
