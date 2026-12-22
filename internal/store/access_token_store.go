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

// ErrTokenNotFound 表示令牌不存在、或不属于该用户。
// 两种情况**不区分**：区分它们等于告诉调用方「这个 id 存在但不是你的」。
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
	// 只数「能用」的：被管理员禁用的那条仍然占着行，但它已经不能用了，
	// 也应当可以由本人直接删掉（禁用不等于要保留名额）。
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM access_token
		  WHERE user_id = $1
		    AND revoked_at IS NULL AND disabled_at IS NULL AND deleted_at IS NULL`,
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

const accessTokenCols = `id, user_id, name, prefix, created_at, last_used_at, expires_at,
	disabled_at, deleted_at, revoked_at`

// scanToken 按 accessTokenCols 的列序读一行。
//
// 抽出来是因为有三处查询要读同一组列，逐处手写 Scan 参数最容易
// 在加列时漏改一处——那会表现为「某个接口返回的 disabled_at 永远是 null」。
func scanToken(row pgx.Row, extra ...any) (*model.AccessToken, error) {
	var t model.AccessToken
	dest := []any{&t.ID, &t.UserID, &t.Name, &t.Prefix, &t.CreatedAt,
		&t.LastUsedAt, &t.ExpiresAt, &t.DisabledAt, &t.DeletedAt, &t.RevokedAt}
	dest = append(dest, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	return &t, nil
}

// ListByUser 返回某用户的全部令牌（含已禁用的，界面要靠它显示历史）。
//
// 已删除的不返回：删除是物理删除，行本身就不在了。这里仍带上 deleted_at 条件，
// 是为了将来若改成逻辑删除时不至于把「删掉的」又显示出来。
func (s *AccessTokenStore) ListByUser(ctx context.Context, userID int64) ([]model.AccessToken, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+accessTokenCols+` FROM access_token
		 WHERE user_id = $1 AND deleted_at IS NULL
		 ORDER BY disabled_at NULLS FIRST, revoked_at NULLS FIRST, id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	defer rows.Close()
	out := []model.AccessToken{}
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, fmt.Errorf("scan token: %w", err)
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// ListAll 返回全平台令牌（仅超管查看），带归属人的登录名与姓名。
func (s *AccessTokenStore) ListAll(ctx context.Context, limit int) ([]model.AccessToken, map[int64]model.TokenOwner, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx,
		`SELECT t.id, t.user_id, t.name, t.prefix, t.created_at, t.last_used_at,
		        t.expires_at, t.disabled_at, t.deleted_at, t.revoked_at, u.username, u.display_name
		 FROM access_token t
		 JOIN app_user u ON u.id = t.user_id
		 WHERE t.deleted_at IS NULL
		 ORDER BY t.id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("list all tokens: %w", err)
	}
	defer rows.Close()
	out := []model.AccessToken{}
	owners := map[int64]model.TokenOwner{}
	for rows.Next() {
		var owner model.TokenOwner
		t, err := scanToken(rows, &owner.Username, &owner.DisplayName)
		if err != nil {
			return nil, nil, fmt.Errorf("scan token: %w", err)
		}
		out = append(out, *t)
		owners[t.UserID] = owner
	}
	return out, owners, rows.Err()
}

// Get 取一条**未删除**的令牌。userID 传 0 表示不校验归属（超管操作）。
//
// 删除接口要有这条查询：删除后要审计「删掉的是哪一条（名字、前缀）」，
// 而 DELETE 不会返回被删的行。查不到统一返回 ErrTokenNotFound。
func (s *AccessTokenStore) Get(ctx context.Context, id, userID int64) (*model.AccessToken, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+accessTokenCols+` FROM access_token
		 WHERE id = $1 AND deleted_at IS NULL AND ($2 = 0 OR user_id = $2)`, id, userID)
	t, err := scanToken(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get token: %w", err)
	}
	return t, nil
}

// Delete 物理删除一条令牌。userID 传 0 表示不校验归属（超管代删）。
//
// 为什么令牌可以物理删、而授权记录只能逻辑删：授权记录是「谁在什么时候
// 拿到过什么权限」的事实，删掉等于篡改审计口径；而一条令牌删掉之后
// **本来就不该再能用来鉴权**，留一行只为了看历史反而多一个「这里还存着
// 一个已失效凭证哈希」的负担。删掉之前的名字与前缀已写进审计日志，
// 需要追溯时从审计里找。
//
// 返回 ErrTokenNotFound 的情况：不存在、或不是这个用户的。
func (s *AccessTokenStore) Delete(ctx context.Context, id, userID int64) error {
	sql := `DELETE FROM access_token WHERE id = $1`
	args := []any{id}
	if userID > 0 {
		sql += ` AND user_id = $2`
		args = append(args, userID)
	}
	tag, err := s.pool.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("delete token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrTokenNotFound
	}
	return nil
}

// SetDisabled 禁用 / 启用一条令牌，仅超管调用（handler 双重校验）。
//
// 与 Delete 分开：禁用是**保留行**的临时掐断，可以再启用；删除是本人不要了。
// 已被管理员删除的令牌当然也不存在，所以这里不额外判 deleted_at——
// 行已经不在了，UPDATE 自然命中 0 行。
func (s *AccessTokenStore) SetDisabled(ctx context.Context, id int64, disabled bool) error {
	sql := `UPDATE access_token SET disabled_at = now(), deleted_at = NULL
	        WHERE id = $1 AND deleted_at IS NULL`
	if !disabled {
		sql = `UPDATE access_token SET disabled_at = NULL
		       WHERE id = $1 AND deleted_at IS NULL`
	}
	tag, err := s.pool.Exec(ctx, sql, id)
	if err != nil {
		return fmt.Errorf("set token disabled: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// 0 行有两种：不存在，或本来就是目标状态（disabled_at 已经是要写的值）。
		// 后者应当幂等成功——重复点击「禁用」不该报错。
		var exists bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM access_token WHERE id = $1 AND deleted_at IS NULL)`,
			id).Scan(&exists); err != nil {
			return fmt.Errorf("check token: %w", err)
		}
		if !exists {
			return ErrTokenNotFound
		}
	}
	return nil
}

// FindActiveByHash 按哈希取一条**可用**令牌并返回其归属人信息。
//
// 这里把「未撤销 / 未删除 / 未被管理员禁用 / 未过期 / 用户 active」全部
// **写在同一条 SQL 里**，而不是查出来再在 Go 里判断：写在 SQL 里意味着
// 任何调用方都不可能漏判某一项。少判 disabled_at 的后果很直接——
// 管理员点了「禁用」，客户端却照常能查生产库。
// 失败返回 (nil, "", "", nil) 表示「不匹配」，由调用方统一转成 401——
// 区分「过期」与「不存在」等于给攻击者一个枚举 Oracle。
func (s *AccessTokenStore) FindActiveByHash(ctx context.Context, hash string) (tok *model.AccessToken, username, role string, err error) {
	row := s.pool.QueryRow(ctx,
		`SELECT t.id, t.user_id, t.name, t.prefix, t.created_at, t.last_used_at,
		        t.expires_at, t.disabled_at, t.deleted_at, t.revoked_at, u.username, u.role
		 FROM access_token t
		 JOIN app_user u ON u.id = t.user_id
		 WHERE t.token_hash = $1
		   AND t.revoked_at IS NULL
		   AND t.disabled_at IS NULL
		   AND t.deleted_at IS NULL
		   AND t.expires_at > now()
		   AND u.status = 'active'`, hash)
	var t model.AccessToken
	err = row.Scan(&t.ID, &t.UserID, &t.Name, &t.Prefix, &t.CreatedAt, &t.LastUsedAt,
		&t.ExpiresAt, &t.DisabledAt, &t.DeletedAt, &t.RevokedAt, &username, &role)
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
