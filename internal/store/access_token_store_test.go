package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
)

// tokenTestUser 建一个测试用户并返回 id。
// 用户名按纳秒唯一化：多个用例共用一个库，重名会让 Create 报 ErrUsernameTaken。
func tokenTestUser(t *testing.T, s *UserStore, suffix string) int64 {
	t.Helper()
	username := fmt.Sprintf("tok_%s_%d", suffix, time.Now().UnixNano())
	id, err := s.Create(context.Background(), &model.User{
		Username:     username,
		PasswordHash: "x",
		Role:         model.RoleDeveloper,
		Status:       model.StatusActive,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return id
}

func TestAccessTokenStore_CreateAndFind(t *testing.T) {
	pool := setupPool(t)
	users := NewUserStore(pool)
	s := NewAccessTokenStore(pool)
	uid := tokenTestUser(t, users, "create")

	raw, prefix, hash, err := auth.GenerateAccessToken()
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	id, err := s.Create(context.Background(), &model.AccessToken{
		UserID:    uid,
		Name:      "测试令牌",
		Prefix:    prefix,
		ExpiresAt: time.Now().Add(time.Hour),
	}, hash)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if id == 0 {
		t.Fatal("id = 0")
	}

	tok, username, role, err := s.FindActiveByHash(context.Background(), auth.HashAccessToken(raw))
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if tok == nil || tok.ID != id {
		t.Fatalf("find returned %+v, want id %d", tok, id)
	}
	if username == "" || role != string(model.RoleDeveloper) {
		t.Errorf("identity = %q/%q", username, role)
	}
	if tok.Name != "测试令牌" || tok.Prefix != prefix {
		t.Errorf("metadata mismatch: %+v", tok)
	}

	// 明文不落库：拿明文本身当哈希查不到
	if tok2, _, _, _ := s.FindActiveByHash(context.Background(), raw); tok2 != nil {
		t.Error("raw token matched a hash — plaintext is being stored")
	}
}

func TestAccessTokenStore_RevokedAndExpiredNotFound(t *testing.T) {
	pool := setupPool(t)
	users := NewUserStore(pool)
	s := NewAccessTokenStore(pool)
	uid := tokenTestUser(t, users, "revoke")

	// 已撤销
	raw1, prefix1, hash1, _ := auth.GenerateAccessToken()
	id1, err := s.Create(context.Background(), &model.AccessToken{
		UserID: uid, Name: "撤销我", Prefix: prefix1, ExpiresAt: time.Now().Add(time.Hour),
	}, hash1)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.Revoke(context.Background(), id1, uid); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if tok, _, _, _ := s.FindActiveByHash(context.Background(), auth.HashAccessToken(raw1)); tok != nil {
		t.Error("revoked token still authenticates")
	}
	// 重复撤销必须幂等成功
	if err := s.Revoke(context.Background(), id1, uid); err != nil {
		t.Errorf("second revoke: %v, want nil", err)
	}

	// 已过期
	raw2, prefix2, hash2, _ := auth.GenerateAccessToken()
	if _, err := s.Create(context.Background(), &model.AccessToken{
		UserID: uid, Name: "过期我", Prefix: prefix2, ExpiresAt: time.Now().Add(-time.Minute),
	}, hash2); err != nil {
		t.Fatalf("create expired: %v", err)
	}
	if tok, _, _, _ := s.FindActiveByHash(context.Background(), auth.HashAccessToken(raw2)); tok != nil {
		t.Error("expired token still authenticates")
	}

	// 别人的 id 撤销不到
	other := tokenTestUser(t, users, "other")
	if err := s.Revoke(context.Background(), id1, other); !errors.Is(err, ErrTokenNotFound) {
		t.Errorf("cross-user revoke err = %v, want ErrTokenNotFound", err)
	}
}

func TestAccessTokenStore_SoftDeletedUserRejected(t *testing.T) {
	pool := setupPool(t)
	users := NewUserStore(pool)
	s := NewAccessTokenStore(pool)
	uid := tokenTestUser(t, users, "deleted")

	raw, prefix, hash, _ := auth.GenerateAccessToken()
	if _, err := s.Create(context.Background(), &model.AccessToken{
		UserID: uid, Name: "将被删号的令牌", Prefix: prefix, ExpiresAt: time.Now().Add(time.Hour),
	}, hash); err != nil {
		t.Fatalf("create: %v", err)
	}

	// 逻辑删除账号后，令牌必须立刻失效——这是「人走了，权限也真的没了」的一部分
	if err := users.SoftDelete(context.Background(), uid); err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	if tok, _, _, _ := s.FindActiveByHash(context.Background(), auth.HashAccessToken(raw)); tok != nil {
		t.Error("token of a deleted user still authenticates")
	}
}

func TestAccessTokenStore_Limit(t *testing.T) {
	pool := setupPool(t)
	users := NewUserStore(pool)
	s := NewAccessTokenStore(pool)
	uid := tokenTestUser(t, users, "limit")

	for i := 0; i < maxActiveTokensPerUser; i++ {
		_, prefix, hash, _ := auth.GenerateAccessToken()
		if _, err := s.Create(context.Background(), &model.AccessToken{
			UserID: uid, Name: "批量", Prefix: prefix, ExpiresAt: time.Now().Add(time.Hour),
		}, hash); err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
	}
	_, prefix, hash, _ := auth.GenerateAccessToken()
	if _, err := s.Create(context.Background(), &model.AccessToken{
		UserID: uid, Name: "第 11 个", Prefix: prefix, ExpiresAt: time.Now().Add(time.Hour),
	}, hash); !errors.Is(err, ErrTokenLimitReached) {
		t.Errorf("err = %v, want ErrTokenLimitReached", err)
	}
}

func TestAccessTokenStore_TouchLastUsedThrottled(t *testing.T) {
	pool := setupPool(t)
	users := NewUserStore(pool)
	s := NewAccessTokenStore(pool)
	uid := tokenTestUser(t, users, "touch")

	_, prefix, hash, _ := auth.GenerateAccessToken()
	id, err := s.Create(context.Background(), &model.AccessToken{
		UserID: uid, Name: "节流", Prefix: prefix, ExpiresAt: time.Now().Add(time.Hour),
	}, hash)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	ctx := context.Background()
	if err := s.TouchLastUsed(ctx, id, time.Hour); err != nil {
		t.Fatalf("touch 1: %v", err)
	}
	first := readLastUsed(t, s, ctx, id)
	if first == nil {
		t.Fatal("last_used_at is nil after first touch")
	}
	// 第二次在 1 小时的节流窗内，必须不写
	if err := s.TouchLastUsed(ctx, id, time.Hour); err != nil {
		t.Fatalf("touch 2: %v", err)
	}
	if second := readLastUsed(t, s, ctx, id); !second.Equal(*first) {
		t.Errorf("last_used_at changed within throttle window: %v → %v", *first, *second)
	}
}

func readLastUsed(t *testing.T, s *AccessTokenStore, ctx context.Context, id int64) *time.Time {
	t.Helper()
	var v *time.Time
	err := s.pool.QueryRow(ctx, `SELECT last_used_at FROM access_token WHERE id = $1`, id).Scan(&v)
	if err != nil {
		t.Fatalf("read last_used_at: %v", err)
	}
	return v
}
