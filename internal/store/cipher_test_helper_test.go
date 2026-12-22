package store

import (
	"testing"

	"github.com/opensourceprj/datawarden/internal/secret"
)

// testCipher 返回测试用的加解密器（固定密钥，内容无意义）。
//
// 固定密钥是刻意的：store 的用例要能反复跑，密钥每次随机会让
// 「同一份夹具两次运行结果不同」，排查问题时无从复现。
func testCipher(t *testing.T) *secret.Cipher {
	t.Helper()
	key := make([]byte, secret.KeyLen)
	for i := range key {
		key[i] = byte(i * 7)
	}
	c, err := secret.NewCipher(key)
	if err != nil {
		t.Fatalf("new test cipher: %v", err)
	}
	return c
}
