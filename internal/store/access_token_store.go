package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// ErrTokenNotFound 表示令牌不存在、不属于该用户、或已被撤销。
// 三种情况**不区分**：区分它们等于告诉调用方「这个 id 存在但不是你的」。
var ErrTokenNotFound = errors.New("access token not found")

// ErrTokenLimitReached 表示未撤销令牌数量已达上限。
var ErrTokenLimitReached = errors.New("access token limit reached")

// maxActiveTokensPerUser 是每人未撤销令牌的上限。
//
// 不是安全问题（每条都能单独撤销），而是防止「脚本每次运行都建一条」
// 把列表刷满、让真正需要被辨认的令牌淹没在噪声里。
const maxActiveTokensPerUser = 10

type AccessTokenStore struct {
	pool *pgxpool.Pool
}

func NewAccessTokenStore(pool *pgxpool.Pool) *AccessTokenStore {
	return &AccessTokenStore{pool: pool}
}

// Create 插入一条令牌并返回其 ID。
//
// 数量校验与插入放在同一个事务里并加行锁：先 count 再 insert 的写法在
// 并发下会同时越过上限，而令牌页是双击就会重复提交的地方。
func (s *AccessTokenStore) Create(ctx context.Context, t *model.AccessToken, hash string) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 锁住用户行（不是锁 access_token 表）：同一用户的两条创建请求互斥，
	// 不同用户之间不互相阻塞。
	if _, err := tx.Exec(ctx,
		`SELECT 1 FROM app_user WHERE id = $1 FOR UPDATE`, t.UserID); err != nil {
		return 0, fmt.Errorf("lock user: %w", err)
	}
	var n int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM access_token WHERE user_id = $1 AND revoked_at IS NULL`,
		t.UserID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count tokens: %w", err)
	}
	if n >= maxActiveTokensPerUser {
		return 0, ErrTokenLimitReached
	}

	var id int64
	if err := tx.QueryRow(ctx,
		`INSERT INTO access_token (user_id, name, prefix, token_hash, expires_at)
		 VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		t.UserID, t.Name, t.Prefix, hash, t.ExpiresAt).Scan(&id); err != nil {
		return 0, fmt.Errorf("insert token: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return id, nil
}

const accessTokenCols = `id, user_id, name, prefix, created_at, last_used_at, expires_at, revoked_at`

// ListByUser 返回某用户的全部令牌（含已撤销的，界面要靠它显示历史）。
func (s *AccessTokenStore) ListByUser(ctx context.Context, userID int64) ([]model.AccessToken, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+accessTokenCols+` FROM access_token
		 WHERE user_id = $1 ORDER BY revoked_at NULLS FIRST, id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	defer rows.Close()
	out := []model.AccessToken{}
	for rows.Next() {
		var t model.AccessToken
		if err := rows.Scan(&t.ID, &t.UserID, &t.Name, &t.Prefix,
			&t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt, &t.RevokedAt); err != nil {
			return nil, fmt.Errorf("scan token: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListAll 返回全平台令牌（仅超管查看），带归属人用户名。
func (s *AccessTokenStore) ListAll(ctx context.Context, limit int) ([]model.AccessToken, map[int64]string, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx,
		`SELECT t.id, t.user_id, t.name, t.prefix, t.created_at, t.last_used_at,
		        t.expires_at, t.revoked_at, u.username
		 FROM access_token t
		 JOIN app_user u ON u.id = t.user_id
		 ORDER BY t.id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("list all tokens: %w", err)
	}
	defer rows.Close()
	out := []model.AccessToken{}
	names := map[int64]string{}
	for rows.Next() {
		var t model.AccessToken
		var username string
		if err := rows.Scan(&t.ID, &t.UserID, &t.Name, &t.Prefix, &t.CreatedAt,
			&t.LastUsedAt, &t.ExpiresAt, &t.RevokedAt, &username); err != nil {
			return nil, nil, fmt.Errorf("scan token: %w", err)
		}
		out = append(out, t)
		names[t.UserID] = username
	}
	return out, names, rows.Err()
}

// Revoke 撤销一条令牌。userID 传 0 表示不校验归属（超管代撤）。
//
// 返回 ErrTokenNotFound 的三种情况见其注释。**已撤销的重复调用返回 nil**：
// 重复点击撤销应当成功（幂等），而不是第二次突然报错。
func (s *AccessTokenStore) Revoke(ctx context.Context, id, userID int64) error {
	sql := `UPDATE access_token SET revoked_at = now()
	        WHERE id = $1 AND revoked_at IS NULL`
	args := []any{id}
	if userID > 0 {
		sql += ` AND user_id = $2`
		args = append(args, userID)
	}
	tag, err := s.pool.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	// 0 行：要么不存在 / 不是他的，要么已经撤销过。后者应当幂等成功。
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM access_token WHERE id = $1
		   AND ($2 = 0 OR user_id = $2) AND revoked_at IS NOT NULL)`,
		id, userID).Scan(&exists); err != nil {
		return fmt.Errorf("check token: %w", err)
	}
	if exists {
		return nil
	}
	return ErrTokenNotFound
}

// FindActiveByHash 按哈希取一条**可用**令牌并返回其归属人信息。
//
// 这里把「未撤销 / 未过期 / 用户 active」三个条件**写在同一条 SQL 里**，
// 而不是查出来再在 Go 里判断：写在 SQL 里意味着任何调用方都不可能漏判某一项。
// 失败返回 (nil, "", "", nil) 表示「不匹配」，由调用方统一转成 401——
// 区分「过期」与「不存在」等于给攻击者一个枚举 Oracle。
func (s *AccessTokenStore) FindActiveByHash(ctx context.Context, hash string) (tok *model.AccessToken, username, role string, err error) {
	var t model.AccessToken
	err = s.pool.QueryRow(ctx,
		`SELECT t.id, t.user_id, t.name, t.prefix, t.created_at, t.last_used_at,
		        t.expires_at, t.revoked_at, u.username, u.role
		 FROM access_token t
		 JOIN app_user u ON u.id = t.user_id
		 WHERE t.token_hash = $1
		   AND t.revoked_at IS NULL
		   AND t.expires_at > now()
		   AND u.status = 'active'`, hash).
		Scan(&t.ID, &t.UserID, &t.Name, &t.Prefix, &t.CreatedAt, &t.LastUsedAt,
			&t.ExpiresAt, &t.RevokedAt, &username, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", "", nil
	}
	if err != nil {
		return nil, "", "", fmt.Errorf("find token: %w", err)
	}
	return &t, username, role, nil
}

// TouchLastUsed 更新最近使用时间，但**节流**：距上次记录不足 minAge 时跳过。
//
// 为什么节流：一次对话里模型可能连发十几个工具调用，每次都写一行会让
// 这张表变成热点。而 last_used_at 的用途只是「这令牌还在用吗」，
// 精确到分钟就够了。
func (s *AccessTokenStore) TouchLastUsed(ctx context.Context, id int64, minAge time.Duration) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE access_token SET last_used_at = now()
		 WHERE id = $1
		   AND (last_used_at IS NULL OR last_used_at < now() - make_interval(secs => $2))`,
		id, minAge.Seconds())
	if err != nil {
		return fmt.Errorf("touch token: %w", err)
	}
	return nil
}
