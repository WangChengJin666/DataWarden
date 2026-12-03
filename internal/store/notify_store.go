package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// NotifySettingsStore 读写消息通知的全局配置（单行表 notify_settings）。
//
// 表里只有一行（id 恒为 1，建表脚本用 CHECK 钉住）：通知配置是一个整体，
// 拆成多行后「部分字段更新」会出现「开关已开、凭据还是旧的」这种中间态。
type NotifySettingsStore struct {
	pool *pgxpool.Pool
}

// NewNotifySettingsStore 构造配置存储。
func NewNotifySettingsStore(pool *pgxpool.Pool) *NotifySettingsStore {
	return &NotifySettingsStore{pool: pool}
}

// notifySettingsRow 是表的行 id。单行表，写死常量比查询 max(id) 更直白。
const notifySettingsRow int16 = 1

// ErrSettingsRowMissing 表示单行配置行不存在（被人手工删掉 / 迁移没跑成）。
//
// 读路径容忍它（Get 返回全空默认值），写路径必须报出来：
// 否则「保存成功」是假的——内存里生效、库里没有，下次重启又回到默认。
var ErrSettingsRowMissing = errors.New("notify_settings 配置行不存在")

// Get 读取配置（含凭据明文，供发送 / 签名使用）。
//
// 行不存在时返回「全关闭」的默认值而不是错误：走到这条分支说明有人手工删了行，
// 此时「不发送」比「启动失败」更合适。但写路径（Update / ClearCredentials）
// 在命中 0 行时会返回 ErrSettingsRowMissing，不能让「保存成功」变成一句空话。
func (s *NotifySettingsStore) Get(ctx context.Context) (*model.NotifySettings, error) {
	var out model.NotifySettings
	err := s.pool.QueryRow(ctx,
		`SELECT enabled, webhook, secret, base_url, updated_at, updated_by
		   FROM notify_settings WHERE id = $1`, notifySettingsRow,
	).Scan(&out.Enabled, &out.Webhook, &out.Secret, &out.BaseURL, &out.UpdatedAt, &out.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return &model.NotifySettings{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get notify settings: %w", err)
	}
	return &out, nil
}

// Update 整体保存配置。
//
// webhook / secret 为空表示「不修改」（与 datasource.password 同一约定）：
// 密钥不回显给前端，所以页面上永远是空的，若把空值当「清空」写库，
// 管理员改一下对外地址就会把机器人凭据抹掉。真正的清空走 ClearCredentials。
//
// 前端要「换一个 webhook」时直接填新值即可，不需要先清空。
func (s *NotifySettingsStore) Update(ctx context.Context, cfg *model.NotifySettings, by int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE notify_settings SET
		   enabled = $1,
		   webhook = CASE WHEN $2 = '' THEN webhook ELSE $2 END,
		   secret  = CASE WHEN $3 = '' THEN secret  ELSE $3 END,
		   base_url = $4,
		   updated_at = now(),
		   updated_by = $5,
		   seeded_at = COALESCE(seeded_at, now())
		 WHERE id = $6`,
		cfg.Enabled, cfg.Webhook, cfg.Secret, cfg.BaseURL, by, notifySettingsRow,
	)
	if err != nil {
		return fmt.Errorf("update notify settings: %w", err)
	}
	// 0 行 = 配置行被手工删过。必须报出来：这条 UPDATE 是单行表的唯一写入口，
	// 「没写到任何行却返回成功」会让页面显示已保存、重启后配置消失。
	if tag.RowsAffected() == 0 {
		return ErrSettingsRowMissing
	}
	return nil
}

// ClearCredentials 清空凭据。
//
// 单独一个方法而不是「Update 传空」：Update 里空值表示不修改，
// 两个语义不能挤在同一个参数上。只有这里会真的把凭据抹掉。
func (s *NotifySettingsStore) ClearCredentials(ctx context.Context, by int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE notify_settings SET
		   webhook = '', secret = '', enabled = FALSE,
		   updated_at = now(), updated_by = $1,
		   seeded_at = COALESCE(seeded_at, now())
		 WHERE id = $2`,
		by, notifySettingsRow,
	)
	if err != nil {
		return fmt.Errorf("clear notify credentials: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSettingsRowMissing
	}
	return nil
}

// SeedIfEmpty 在配置**从未初始化过**时，用 env 里的旧值做一次导入。
//
// 为什么需要它：阶段三把凭据放在 DINGTALK_WEBHOOK / DINGTALK_SECRET / NOTIFY_BASE_URL，
// 改成页面管理后如果不导入，已经配好机器人的部署升级一次就「通知静默消失」，
// 而现场很难立刻想到「配置搬家了」。
//
// **判断依据是 seeded_at（迁移 0020），不是「业务字段是否为空」。**
// 这一点是踩过坑的：早先用「webhook 与 base_url 都为空」当判据，而
// ClearCredentials 恰好把这两列清成空——于是管理员点「清空凭据并关闭」
// 之后，重启会把 env 里的旧凭据原样写回、并强制 enabled = TRUE。
// 「关掉通知」是应急动作（刷屏、webhook 泄露），重启后自己恢复发送是
// 这类系统里最不能接受的行为。现在 seeded_at 一旦置位就永不再导入，
// 清空、关闭、重启都保持清空。
//
// 有 webhook 才顺带打开 enabled：只配了平台地址（NOTIFY_BASE_URL）的部署
// 不该被这个函数「顺手开启通知」——那会让页面显示为已启用而实际上发不出去。
func (s *NotifySettingsStore) SeedIfEmpty(ctx context.Context, webhook, secret, baseURL string) (bool, error) {
	// webhook 为空就没有可导入的凭据：base_url 单独配置在页面上做即可，
	// 启动期不碰它（避免「进函数了什么也没做」的语义分叉）。
	if webhook == "" {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE notify_settings SET
		   webhook = CASE WHEN webhook = '' THEN $1 ELSE webhook END,
		   secret  = CASE WHEN $2 = '' THEN secret ELSE $2 END,
		   base_url = CASE WHEN base_url = '' THEN $3 ELSE base_url END,
		   enabled = TRUE,
		   seeded_at = now(),
		   updated_at = now()
		 WHERE id = $4
		   AND seeded_at IS NULL`,
		webhook, secret, baseURL, notifySettingsRow,
	)
	if err != nil {
		return false, fmt.Errorf("seed notify settings: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
