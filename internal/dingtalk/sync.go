package dingtalk

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
)

// ErrSyncSuspicious 表示这次拉到的名单不可信（为空或比上次骤降一半以上）。
//
// 它是**拒绝执行**而不是警告：一旦按残缺名单禁用账号，一批在职的人
// 会在第二天早上发现自己登不进平台，而平台没有任何办法自证名单是对的。
var ErrSyncSuspicious = errors.New("钉钉在职名单异常，本次不同步")

// SyncSettingsReader 是同步任务需要的配置读写。
type SyncSettingsReader interface {
	GetSettings(ctx context.Context) (*model.DingTalkLoginSettings, error)
	// SaveSyncResult 只在**成功**同步后调用：失败的那次一个账号都没改，
	// 把它记成「上次同步」会污染下一次「骤降一半」的判据。
	SaveSyncResult(ctx context.Context, at time.Time, count int) error
}

// MemberLister 拉取钉钉组织架构内全部成员的 unionId。
type MemberLister interface {
	ListActiveUnionIDs(ctx context.Context) (map[string]struct{}, error)
}

// BoundAccount 是一个已绑定钉钉且仍可登录的平台账号。
type BoundAccount struct {
	UserID   int64
	Username string
	UnionID  string
}

// SyncAccountStore 是同步任务在账号侧的落点。
type SyncAccountStore interface {
	// BoundActiveUsers 只返回 `dingtalk_unionid IS NOT NULL AND status='active'`
	// 的账号。没有钉钉标识的老密码账号绝不能出现在这里。
	BoundActiveUsers(ctx context.Context) ([]BoundAccount, error)
	DisableByUnionID(ctx context.Context, unionID string) (bool, error)
}

// StatePurger 清理过期的 OAuth state（可选能力）。
type StatePurger interface {
	PurgeExpiredStates(ctx context.Context) (int64, error)
}

// Syncer 每晚把「钉钉已离职」的平台账号置为停用。
//
// **不自动恢复**：钉钉侧重新入职不会把账号改回 active，由管理员手动启用。
// 自动复活会让「误禁用」在下一晚被悄悄撤销，没人知道发生过。
type Syncer struct {
	Settings SyncSettingsReader
	Members  MemberLister
	Accounts SyncAccountStore

	// Purges 可为 nil。
	Purges StatePurger
	// OnDisabled 在每停用一个账号后调用，用于写审计。可为 nil。
	OnDisabled func(ctx context.Context, acc BoundAccount)
	// Now 可注入，便于测试固定时间。
	Now func() time.Time
	// Logger 可注入。
	Logf func(format string, args ...any)
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Syncer) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// RunOnce 跑一轮同步，返回被停用的账号数。
//
// 三条 fail-safe，缺一不可：
//  1. 钉钉调用失败 → 零改动
//  2. 名单为空、或比上次成功时骤降一半以上 → 零改动
//  3. 只处理「已绑定钉钉」的账号（由 BoundActiveUsers 的 SQL 保证）
//
// **顺序也不能换**：必须先拿到完整名单再动账号，绝不能边拉边禁用。
func (s *Syncer) RunOnce(ctx context.Context) (int, error) {
	cfg, err := s.Settings.GetSettings(ctx)
	if err != nil {
		return 0, fmt.Errorf("read dingtalk settings: %w", err)
	}
	if !cfg.SyncEnabled {
		// 没开同步就什么都不做——不是错误。
		return 0, nil
	}

	members, err := s.Members.ListActiveUnionIDs(ctx)
	if err != nil {
		// fail-safe 1：拉不到名单就一个都不改。
		return 0, fmt.Errorf("list dingtalk members: %w", err)
	}

	// fail-safe 2：名单为空或骤降。
	if len(members) == 0 {
		return 0, fmt.Errorf("%w：名单为空", ErrSyncSuspicious)
	}
	if cfg.LastSyncCount > 0 && len(members)*2 < cfg.LastSyncCount {
		return 0, fmt.Errorf("%w：在职 %d 人，上次 %d 人", ErrSyncSuspicious, len(members), cfg.LastSyncCount)
	}

	bound, err := s.Accounts.BoundActiveUsers(ctx)
	if err != nil {
		return 0, fmt.Errorf("list bound users: %w", err)
	}

	disabled := 0
	for _, acc := range bound {
		if _, ok := members[acc.UnionID]; ok {
			continue
		}
		changed, err := s.Accounts.DisableByUnionID(ctx, acc.UnionID)
		if err != nil {
			// 中途失败必须整体失败：此时名单已经可信（fail-safe 都过了），
			// 但半途而废会留下「一部分停了、一部分没停」且没有结论的状态。
			// 不写 SaveSyncResult，下一轮会重新处理剩下的。
			return disabled, fmt.Errorf("disable %s: %w", acc.Username, err)
		}
		if !changed {
			continue
		}
		disabled++
		if s.OnDisabled != nil {
			s.OnDisabled(ctx, acc)
		}
	}

	if err := s.Settings.SaveSyncResult(ctx, s.now(), len(members)); err != nil {
		return disabled, fmt.Errorf("save sync result: %w", err)
	}
	return disabled, nil
}

// RunDaily 每分钟检查一次：到了 sync_hour 且今天还没成功同步过就跑一轮。
//
// 用「上次成功时间是否落在今天」判重，而不是靠内存里的标志位：
// 进程重启后仍然不会同一天跑两遍。
func (s *Syncer) RunDaily(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

func (s *Syncer) tick(ctx context.Context) {
	cfg, err := s.Settings.GetSettings(ctx)
	if err != nil {
		s.logf("dingtalk sync: read settings: %v", err)
		return
	}
	if !cfg.SyncEnabled {
		return
	}
	now := s.now()
	if now.Hour() != cfg.SyncHour {
		return
	}
	if cfg.LastSyncAt != nil && sameDay(*cfg.LastSyncAt, now) {
		return
	}
	if s.Purges != nil {
		if n, err := s.Purges.PurgeExpiredStates(ctx); err != nil {
			s.logf("dingtalk sync: purge states: %v", err)
		} else if n > 0 {
			s.logf("dingtalk sync: purged %d expired oauth state(s)", n)
		}
	}
	n, err := s.RunOnce(ctx)
	if err != nil {
		// 失败**不写** last_sync_at：下一分钟会重试，直到这一小时过去。
		// 「名单异常」时重试是安全的，因为 RunOnce 的 fail-safe 保证零改动。
		s.logf("dingtalk sync: %v", err)
		return
	}
	s.logf("dingtalk sync: disabled %d account(s)", n)
}

// sameDay 判断两个时间是否落在同一个自然日（按各自本地时区）。
func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}
