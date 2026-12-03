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

// Get 读取配置（含凭据明文，供发送 / 签名使用）。
//
// 行不存在时返回「全关闭」的默认值而不是错误：迁移 0019 已经插入种子行，
// 走到这条分支说明有人手工删了行，此时「不发送」比「启动失败」更合适。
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
	_, err := s.pool.Exec(ctx,
		`UPDATE notify_settings SET
		   enabled = $1,
		   webhook = CASE WHEN $2 = '' THEN webhook ELSE $2 END,
		   secret  = CASE WHEN $3 = '' THEN secret  ELSE $3 END,
		   base_url = $4,
		   updated_at = now(),
		   updated_by = $5
		 WHERE id = $6`,
		cfg.Enabled, cfg.Webhook, cfg.Secret, cfg.BaseURL, by, notifySettingsRow,
	)
	if err != nil {
		return fmt.Errorf("update notify settings: %w", err)
	}
	return nil
}

// ClearCredentials 清空凭据。
//
// 单独一个方法而不是「Update 传空」：Update 里空值表示不修改，
// 两个语义不能挤在同一个参数上。只有这里会真的把凭据抹掉。
func (s *NotifySettingsStore) ClearCredentials(ctx context.Context, by int64) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE notify_settings SET
		   webhook = '', secret = '', enabled = FALSE,
		   updated_at = now(), updated_by = $1
		 WHERE id = $2`,
		by, notifySettingsRow,
	)
	if err != nil {
		return fmt.Errorf("clear notify credentials: %w", err)
	}
	return nil
}

// SeedIfEmpty 在配置尚未初始化时，用 env 里的旧值做一次导入。
//
// 为什么需要它：阶段三把凭据放在 DINGTALK_WEBHOOK / DINGTALK_SECRET / NOTIFY_BASE_URL，
// 改成页面管理后如果不导入，已经配好机器人的部署升级一次就「通知静默消失」，
// 而现场很难立刻想到「配置搬家了」。
//
// 只在「webhook 与 base_url 都为空」时导入，且只看一次库——管理员后来在页面上
// 清空配置，重启也不会被 env 里的残留值复活（这是幂等的关键：
// 判断依据是库里的值，不是「文件里有没有配」）。
func (s *NotifySettingsStore) SeedIfEmpty(ctx context.Context, webhook, secret, baseURL string) (bool, error) {
	if webhook == "" && baseURL == "" {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE notify_settings SET
		   webhook = CASE WHEN webhook = '' THEN $1 ELSE webhook END,
		   secret  = CASE WHEN secret  = '' THEN $2 ELSE secret  END,
		   base_url = CASE WHEN base_url = '' THEN $3 ELSE base_url END,
		   enabled = TRUE,
		   updated_at = now()
		 WHERE id = $4
		   AND webhook = '' AND base_url = ''`,
		webhook, secret, baseURL, notifySettingsRow,
	)
	if err != nil {
		return false, fmt.Errorf("seed notify settings: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
