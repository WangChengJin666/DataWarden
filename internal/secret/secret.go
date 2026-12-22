// Package secret 负责数据源连接密码的应用层加密。
//
// 背景：数据源密码原先以明文存进元数据库的 datasource.password（迁移 0004），
// 元数据库被只读访问、备份泄露或拖库时，凭据会一次性全部泄露。这里用
// AES-256-GCM 做信封加密，把「拿到数据库就拿到全部凭据」这条路径堵上。
//
// 安全边界（必须如实理解，不要夸大）：
//   - 防得住：元数据库的只读访问、pg_dump / 备份快照泄露、SQL 注入拖库、
//     运维顺手 SELECT * FROM datasource。
//   - **防不住**拿到服务器进程权限的人：主密钥与数据库通常在同一台机器上，
//     进程内存里也必然有明文（要交给驱动连库）。要挡住这一层只能上 KMS / HSM。
//
// 密文格式（单行文本，便于存进 TEXT 列）：
//
//		dwenc:v1:<kid>:<base64url(nonce ‖ ciphertext ‖ tag)>
//
//	  - v1 是格式版本，将来换算法时靠它分流，而不是靠「解不开就当明文」。
//	  - kid 是主密钥指纹（sha256(key) 前 4 字节的十六进制）。它让「用错密钥」
//	    与「密文被篡改」变成两种可区分的错误：换密钥后老密文会明确报
//	    「密钥不匹配」，而不是含糊的「解密失败」。
//	  - nonce 每次随机生成（GCM 的 nonce 绝不能复用），因此同一明文两次
//	    加密得到的密文不同——**不要拿密文相等当断言**。
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

// KeyLen 是主密钥长度（AES-256）。
const KeyLen = 32

// prefix 是密文前缀。**是否加密只看这个前缀**，不靠「试着解一下」：
// 试解密会把「遗留明文」与「密文损坏」混成同一种失败。
const prefix = "dwenc:"

// version 是当前密文格式版本。
const version = "v1"

// 错误哨兵。调用方（store）必须把「解不开」当故障上报，
// **绝不能**退化成空密码——那会表现为「账号或密码错误」，
// 管理员会去改目标库的密码，越修越乱。
var (
	// ErrKeyMismatch 表示密文是用另一把主密钥加密的（kid 对不上）。
	ErrKeyMismatch = errors.New("secret: ciphertext was sealed with a different master key")
	// ErrMalformed 表示密文结构不合法（缺段、base64 非法、nonce 长度不对）。
	ErrMalformed = errors.New("secret: malformed ciphertext")
	// ErrUnsupportedVersion 表示密文版本比本二进制新。
	ErrUnsupportedVersion = errors.New("secret: unsupported ciphertext version")
	// ErrDecrypt 表示 GCM 认证失败：密文被篡改，或密钥不对但 kid 恰好相同。
	ErrDecrypt = errors.New("secret: decryption failed")
)

// Cipher 是绑定了主密钥的加解密器。零值不可用，必须用 NewCipher 构造。
//
// 并发安全：底层 cipher.AEAD 的 Seal/Open 是并发安全的，Cipher 不带可变状态，
// 可以被多个 goroutine 共享（store 是单例）。
type Cipher struct {
	aead cipher.AEAD
	kid  string
}

// ParseKey 把环境变量里的主密钥解析成 32 字节。
//
// 只接受标准 base64（带 padding），且解出来必须正好 KeyLen 字节。
// **不做**「短密钥就补零 / 用口令派生」：弱密钥会让整套加密退化成安慰剂，
// 而长度不对在启动时就能发现，必须直接失败。
func ParseKey(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("master key is empty")
	}
	key, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("master key is not valid base64: %w", err)
	}
	if len(key) != KeyLen {
		return nil, fmt.Errorf("master key must decode to %d bytes, got %d", KeyLen, len(key))
	}
	return key, nil
}

// NewCipher 用 32 字节主密钥构造加解密器。
func NewCipher(key []byte) (*Cipher, error) {
	if len(key) != KeyLen {
		return nil, fmt.Errorf("secret: key must be %d bytes, got %d", KeyLen, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secret: new aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secret: new gcm: %w", err)
	}
	sum := sha256.Sum256(key)
	return &Cipher{aead: aead, kid: hex.EncodeToString(sum[:4])}, nil
}

// KeyID 返回当前主密钥的指纹，会写进密文第二段。
func (c *Cipher) KeyID() string { return c.kid }

// IsSealed 判断一个存储值是否是本包产出的密文。
//
// 混合期（迁移 0041 之后、回填完成之前）库里同时存在明文与密文，
// 读取侧靠它分流：只有带前缀的才走解密。
func IsSealed(stored string) bool {
	return strings.HasPrefix(stored, prefix)
}

// Seal 加密明文。空串原样返回空串——「没有密码」是合法状态，
// 不能给它造一段密文，否则 HasPassword 会被判成「已配置」。
func (c *Cipher) Seal(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("secret: read nonce: %w", err)
	}
	// Seal 会把 tag 追加在密文末尾，输出 nonce ‖ ct ‖ tag。
	sealed := c.aead.Seal(nonce, nonce, []byte(plain), nil)
	return strings.Join([]string{
		"dwenc", version, c.kid,
		base64.RawURLEncoding.EncodeToString(sealed),
	}, ":"), nil
}

// Open 解密存储值。
//
// 三种输入：
//   - 空串 → 空串（没有密码）。
//   - 不带 dwenc: 前缀 → **原样返回**（遗留明文）。这是混合期的兼容分支，
//     回填完成后不会再命中，但删掉它会让升级中的部署直接连不上库。
//   - 带前缀 → 解密；任何失败都返回 error，调用方不得当成空密码。
func (c *Cipher) Open(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if !IsSealed(stored) {
		return stored, nil
	}

	// dwenc:v1:<kid>:<payload> —— 前缀自带一个冒号，所以按 4 段切；
	// payload 是 base64url，字母表里没有冒号，切不出第 5 段。
	parts := strings.SplitN(stored, ":", 4)
	if len(parts) != 4 || parts[0] != strings.TrimSuffix(prefix, ":") {
		return "", fmt.Errorf("%w: expected 4 segments", ErrMalformed)
	}
	if parts[1] != version {
		return "", fmt.Errorf("%w: %q", ErrUnsupportedVersion, parts[1])
	}
	if parts[2] != c.kid {
		// **绝不回显当前主密钥的 kid**：它是密钥的确定性指纹，
		// 送到客户端就等于送出「离线验证候选密钥」的判据。
		// 库里的 kid 只是历史事实，留着便于运维比对是哪把密钥封的。
		return "", fmt.Errorf("%w: ciphertext kid=%s", ErrKeyMismatch, parts[2])
	}

	raw, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	nonceSize := c.aead.NonceSize()
	// 长度下界必须**含 GCM 的 tag**：恰好只有 nonce 的 payload 会让 Open 落到
	// 「认证失败」（ErrDecrypt），把「结构残缺」误报成「密文被篡改 / 密钥不对」，
	// 排查方向直接跑偏。
	if min := nonceSize + c.aead.Overhead(); len(raw) < min {
		return "", fmt.Errorf("%w: payload must be at least %d bytes, got %d",
			ErrMalformed, min, len(raw))
	}
	plain, err := c.aead.Open(nil, raw[:nonceSize], raw[nonceSize:], nil)
	if err != nil {
		// 不回显原始错误：GCM 的错误信息本身不含明文，但也没有排查价值。
		return "", ErrDecrypt
	}
	return string(plain), nil
}
