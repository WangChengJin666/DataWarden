package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
)

// dingtalkSettingsRow 是 dingtalk_login_settings 的行 id。单行表，写死常量。
const dingtalkSettingsRow int16 = 1

// oauthStateTTL 是扫码 state 的有效期。
//
// 5 分钟足够扫码 + 在手机上点确认；再长就给了别人捡二维码的时间。
const oauthStateTTL = 5 * time.Minute

// oauthStateBytes 是 state 的随机字节数。32 字节足够不可猜。
const oauthStateBytes = 32

// ErrDingTalkSettingsRowMissing 表示单行配置行不存在（被手工删掉 / 迁移没跑成）。
//
// 读路径容忍它（返回全关闭的默认值），写路径必须报出来：
// 否则「保存成功」是假的——页面显示已保存，重启后配置消失。
var ErrDingTalkSettingsRowMissing = errors.New("dingtalk_login_settings 配置行不存在")

// DingTalkLoginStore 负责钉钉登录的配置、OAuth state 与账号绑定。
//
// 账号相关的读写都落在这一个 store 而不是塞进 UserStore：
// 「按 unionId 查 / 按手机号绑定 / 自动建号」是一组需要**同事务**的原子操作，
// 拆到两个 store 就得靠调用方自己开事务，漏一处就是半绑定状态。
type DingTalkLoginStore struct {
	pool *pgxpool.Pool
}

func NewDingTalkLoginStore(pool *pgxpool.Pool) *DingTalkLoginStore {
	return &DingTalkLoginStore{pool: pool}
}

// GetSettings 读取配置（含凭据明文，供换取身份使用）。
//
// 行不存在时返回「全关闭」的默认值而不是错误：走到这条分支说明有人手工删了行，
// 此时「不显示二维码」比「启动失败」更合适。写路径命中 0 行必须报
// ErrDingTalkSettingsRowMissing，不能让「保存成功」变成一句空话。
func (s *DingTalkLoginStore) GetSettings(ctx context.Context) (*model.DingTalkLoginSettings, error) {
	var out model.DingTalkLoginSettings
	err := s.pool.QueryRow(ctx,
		`SELECT enabled, app_key, app_secret, redirect_uri, sync_enabled, sync_hour,
		        last_sync_at, last_sync_count, updated_at, updated_by
		   FROM dingtalk_login_settings WHERE id = $1`, dingtalkSettingsRow,
	).Scan(&out.Enabled, &out.AppKey, &out.AppSecret, &out.RedirectURI,
		&out.SyncEnabled, &out.SyncHour, &out.LastSyncAt, &out.LastSyncCount,
		&out.UpdatedAt, &out.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return &model.DingTalkLoginSettings{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get dingtalk settings: %w", err)
	}
	return &out, nil
}

// UpdateSettings 整体保存配置。
//
// app_key / app_secret 为空表示「不修改」（与 notify_settings 同一约定）：
// 凭据不回显给前端，页面上永远是空的，若把空值当「清空」写库，
// 管理员只改一下回调地址就会把凭据抹掉。真正的清空走 ClearCredentials。
func (s *DingTalkLoginStore) UpdateSettings(ctx context.Context, cfg *model.DingTalkLoginSettings, by int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE dingtalk_login_settings SET
		   enabled       = $1,
		   app_key       = CASE WHEN $2 = '' THEN app_key    ELSE $2 END,
		   app_secret    = CASE WHEN $3 = '' THEN app_secret ELSE $3 END,
		   redirect_uri  = $4,
		   sync_enabled  = $5,
		   sync_hour     = $6,
		   updated_at    = now(),
		   updated_by    = $7
		 WHERE id = $8`,
		cfg.Enabled, cfg.AppKey, cfg.AppSecret, cfg.RedirectURI,
		cfg.SyncEnabled, cfg.SyncHour, by, dingtalkSettingsRow,
	)
	if err != nil {
		return fmt.Errorf("update dingtalk settings: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDingTalkSettingsRowMissing
	}
	return nil
}

// ClearCredentials 清空凭据并关闭登录。
//
// 单独一个方法而不是「Update 传空」：Update 里空值表示不修改，
// 两个语义不能挤在同一个参数上。
func (s *DingTalkLoginStore) ClearCredentials(ctx context.Context, by int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE dingtalk_login_settings SET
		   app_key = '', app_secret = '', enabled = FALSE,
		   updated_at = now(), updated_by = $1
		 WHERE id = $2`,
		by, dingtalkSettingsRow,
	)
	if err != nil {
		return fmt.Errorf("clear dingtalk credentials: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDingTalkSettingsRowMissing
	}
	return nil
}

// SaveSyncResult 记录一次**成功**同步的时间与在职人数。
//
// last_sync_count 是「名单骤降」fail-safe 的判据：下一次同步要拿它比。
// 只有成功才写——失败的那次一个账号都没改，把它记成「上次同步」会污染判据。
func (s *DingTalkLoginStore) SaveSyncResult(ctx context.Context, at time.Time, count int) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE dingtalk_login_settings SET last_sync_at = $1, last_sync_count = $2 WHERE id = $3`,
		at, count, dingtalkSettingsRow,
	)
	if err != nil {
		return fmt.Errorf("save dingtalk sync result: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDingTalkSettingsRowMissing
	}
	return nil
}

// NewState 生成一个一次性 state 并落库。
func (s *DingTalkLoginStore) NewState(ctx context.Context) (string, error) {
	buf := make([]byte, oauthStateBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate oauth state: %w", err)
	}
	state := hex.EncodeToString(buf)
	_, err := s.pool.Exec(ctx,
		`INSERT INTO dingtalk_oauth_state (state, expires_at) VALUES ($1, $2)`,
		state, time.Now().Add(oauthStateTTL),
	)
	if err != nil {
		return "", fmt.Errorf("insert oauth state: %w", err)
	}
	return state, nil
}

// ConsumeState 消费一个 state。无效、过期、已被消费都返回 ErrOAuthStateInvalid。
//
// 一次性由「删除即消费」保证，不靠「先查后删」：后者在并发下两个请求都能查到。
func (s *DingTalkLoginStore) ConsumeState(ctx context.Context, state string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM dingtalk_oauth_state WHERE state = $1 AND expires_at > now()`, state)
	if err != nil {
		return fmt.Errorf("consume oauth state: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return model.ErrOAuthStateInvalid
	}
	return nil
}

// PurgeExpiredStates 清理过期 state，顺带在同步任务里调一次。
func (s *DingTalkLoginStore) PurgeExpiredStates(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM dingtalk_oauth_state WHERE expires_at <= now()`)
	if err != nil {
		return 0, fmt.Errorf("purge oauth states: %w", err)
	}
	return tag.RowsAffected(), nil
}

// DingTalkLoginResult 是一次扫码登录在账号侧的结果。
type DingTalkLoginResult struct {
	UserID   int64
	Username string
	Role     string
	// Created 表示这次登录新建了账号。
	Created bool
	// Bound 表示这次登录把钉钉身份绑到了一个已有账号上。
	Bound bool
	// PasswordSet 为 false 时前端要引导首次设置密码。
	PasswordSet bool
}

// ResolveLogin 按绑定规则把钉钉身份落到平台账号上。
//
// 三条分支（顺序不能变）：
//  1. unionId 已绑定 → 直接登录
//  2. 手机号命中一个**从未绑定过钉钉**的账号 → 绑定它
//  3. 都没命中 → 新建 developer 账号，username = 手机号，密码置哨兵
//
// 全部在同一个事务里完成：半绑定状态（写了 unionId 却没建号、或者建了号却
// 没写 unionId）会让人下次扫码重新走一遍分支 2/3，行为不可预期。
//
// 并发：两个人同时用同一身份扫码，会同时落到分支 3，唯一索引让其中一个失败。
// 这里捕获唯一冲突后**整体重试一次**——重试时分支 1 就能命中。
func (s *DingTalkLoginStore) ResolveLogin(ctx context.Context, id model.DingTalkIdentity) (*DingTalkLoginResult, error) {
	unionID := strings.TrimSpace(id.UnionID)
	mobile := strings.TrimSpace(id.Mobile)
	if unionID == "" {
		return nil, model.ErrDingTalkMobileRequired
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		res, err := s.resolveOnce(ctx, unionID, mobile)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !isUniqueViolation(err) {
			return nil, err
		}
		// 唯一冲突可能是「同一 unionId 被并发插入」，重试即可命中分支 1。
	}
	return nil, lastErr
}

func (s *DingTalkLoginStore) resolveOnce(ctx context.Context, unionID, mobile string) (*DingTalkLoginResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 分支 1：unionId 已绑定。
	var (
		uid      int64
		username string
		role     string
		status   string
		hash     string
	)
	err = tx.QueryRow(ctx,
		`SELECT id, username, role, status, password_hash
		   FROM app_user WHERE dingtalk_unionid = $1`, unionID,
	).Scan(&uid, &username, &role, &status, &hash)
	if err == nil {
		if model.UserStatus(status) != model.StatusActive {
			return nil, model.ErrLoginAccountInactive
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit: %w", err)
		}
		return &DingTalkLoginResult{
			UserID: uid, Username: username, Role: role,
			PasswordSet: auth.IsPasswordSet(hash),
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("query by unionid: %w", err)
	}

	// 没手机号就没法建号、也没法匹配已有账号：直接拒，不造无名账号。
	if mobile == "" {
		return nil, model.ErrDingTalkMobileRequired
	}

	// 分支 2：手机号命中已有账号。
	var bound *string
	err = tx.QueryRow(ctx,
		`SELECT id, username, role, status, password_hash, dingtalk_unionid
		   FROM app_user WHERE username = $1`, mobile,
	).Scan(&uid, &username, &role, &status, &hash, &bound)
	if err == nil {
		if bound != nil && *bound != "" {
			// 这个手机号曾经属于另一个人（号码二次放号）。自动绑定等于送账号。
			return nil, model.ErrDingTalkMobileBoundToOther
		}
		if model.UserStatus(status) != model.StatusActive {
			return nil, model.ErrLoginAccountInactive
		}
		if _, err := tx.Exec(ctx,
			`UPDATE app_user SET dingtalk_unionid = $1, dingtalk_bound_at = now() WHERE id = $2`,
			unionID, uid); err != nil {
			return nil, fmt.Errorf("bind unionid: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit: %w", err)
		}
		return &DingTalkLoginResult{
			UserID: uid, Username: username, Role: role, Bound: true,
			PasswordSet: auth.IsPasswordSet(hash),
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("query by mobile: %w", err)
	}

	// 分支 3：新建账号。role 固定 developer、status 固定 active、
	// 密码置哨兵（本人首次设置前无法用密码登录）。
	if err := tx.QueryRow(ctx,
		`INSERT INTO app_user (username, email, password_hash, role, status,
		                       dingtalk_unionid, dingtalk_bound_at)
		 VALUES ($1, '', $2, $3, $4, $5, now()) RETURNING id`,
		mobile, auth.PasswordNotSetSentinel, string(model.RoleDeveloper),
		string(model.StatusActive), unionID,
	).Scan(&uid); err != nil {
		// 唯一冲突交给外层重试：可能是并发插入同一 unionId。
		if isUniqueViolation(err) {
			return nil, err
		}
		return nil, fmt.Errorf("insert dingtalk user: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return &DingTalkLoginResult{
		UserID: uid, Username: mobile, Role: string(model.RoleDeveloper),
		Created: true, PasswordSet: false,
	}, nil
}

// BoundUser 是一个已绑定钉钉且仍可登录的账号。
type BoundUser struct {
	UserID   int64
	Username string
	UnionID  string
}

// BoundActiveUsers 返回所有「绑定了钉钉且 active」的账号。
//
// WHERE 里的 `dingtalk_unionid IS NOT NULL` 是硬性要求：
// 同步前就存在的密码账号没有钉钉标识，绝不能被当成离职处理。
// 少了这个条件，一次同步会把所有老账号停用。
func (s *DingTalkLoginStore) BoundActiveUsers(ctx context.Context) ([]BoundUser, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, username, dingtalk_unionid
		   FROM app_user
		  WHERE dingtalk_unionid IS NOT NULL AND status = 'active'`)
	if err != nil {
		return nil, fmt.Errorf("query bound users: %w", err)
	}
	defer rows.Close()

	var out []BoundUser
	for rows.Next() {
		var u BoundUser
		if err := rows.Scan(&u.UserID, &u.Username, &u.UnionID); err != nil {
			return nil, fmt.Errorf("scan bound user: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// DisableByUnionID 把一个已绑定的账号置为停用，返回是否真的改了行。
//
// 只改 active：disabled 是可恢复的，deleted 会改写用户名且不可逆——
// 同步任务没有资格做不可逆的事。
func (s *DingTalkLoginStore) DisableByUnionID(ctx context.Context, unionID string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE app_user SET status = $1
		  WHERE dingtalk_unionid = $2 AND status = $3`,
		string(model.StatusDisabled), unionID, string(model.StatusActive),
	)
	if err != nil {
		return false, fmt.Errorf("disable by unionid: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SetInitialPassword 给「尚未设置密码」的账号写入密码哈希。
//
// WHERE 里带着哨兵条件：这是一次性入口，已经有密码的账号不能通过它覆盖密码
// （那等于绕过「校验旧密码」直接改密）。命中 0 行由调用方判定。
func (s *DingTalkLoginStore) SetInitialPassword(ctx context.Context, userID int64, hash string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE app_user SET password_hash = $1
		  WHERE id = $2 AND password_hash = $3 AND status = $4`,
		hash, userID, auth.PasswordNotSetSentinel, string(model.StatusActive),
	)
	if err != nil {
		return false, fmt.Errorf("set initial password: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
