package dingtalk

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
)

// ErrSyncSuspicious 表示这次拉到的名单不可信（为空或比上次骤降一半以上）。
//
// 它是**拒绝执行**而不是警告：一旦按残缺名单禁用账号，一批在职的人
// 会在第二天早上发现自己登不进平台，而平台没有任何办法自证名单是对的。
var ErrSyncSuspicious = errors.New("钉钉在职名单异常，本次不同步")

// ErrSyncBusy 表示已有一次同步在进行中（定时或手动）。
//
// 互斥必须放在 **run()** 而不是某个入口上：手动与定时是唯一会自动发生的并发
// 组合，只锁手动入口，两轮仍会交错写 last_sync_* 与逐条停用审计，事后没人说得清
// 某一刀是哪一轮停的。
var ErrSyncBusy = errors.New("钉钉离职同步正在进行，请等它结束后再试")

// ErrResetBusy 表示已有一次**基线重置**在持锁，而不是同步。
//
// 两者共用一把锁，但给管理员的指引完全不同：同步在跑要「等它结束」，
// 重置在跑只要「稍后重试」。共用一个哨兵会让第二个管理员对着「已有一次离职
// 同步正在进行」去审计里找一条根本不存在的同步记录。
var ErrResetBusy = errors.New("钉钉同步基线正在被重置，请稍后重试")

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

	// mu 串行化**所有**入口（定时 tick 与手动 RunNow）。
	// 放在这里而不是 httpapi：手动 vs 定时才是唯一会自动发生的并发组合，
	// 只锁手动入口管不到定时那一轮。
	mu sync.Mutex
	// running / startedAt 让接口能如实回答「后台是否还有一轮在跑、跑了多久」。
	// 手动同步用的是独立 ctx，前端超时断开并不会取消它；没有这两个字段，
	// 接口只能说「这次请求失败了」，而后台其实还在跑、甚至已经停了人。
	running   atomic.Bool
	startedAt atomic.Int64
	// resetting 区分「锁被谁占着」：只有 ResetBaseline 会置它。
	// 只在持锁期间为真，读取方不需要再加锁。
	resetting atomic.Bool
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

// SyncResult 是一轮同步的结论。
type SyncResult struct {
	// Disabled 是本次真的被停用的账号数。
	Disabled int
	// FirstRun 为真表示这是**第一次**成功同步：本次只记录在职名单，
	// 一个账号都没停用。调用方必须把这件事说给管理员听，
	// 否则「停用 0 个」会被读成「没人离职」。
	FirstRun bool
	// ActiveCount 是本次拉到的在职人数。
	ActiveCount int
	// Skipped 为真表示这一轮**因为「每天同步」开关是关的而什么都没做**。
	//
	// 它不是错误，但也不能与「跑完了、恰好没人离职」混为一谈：tick 在跑之前
	// 已经读过一遍配置（开关是开的），run() 内部会再读一次——两次之间管理员
	// 关掉开关的话，run() 直接返回零值，而调用方会打出一条
	// 「停用 0 个账号」，读起来像「同步正常、没人离职」。这条标志让调用方
	// 能如实说「本轮因开关关闭而跳过」。
	Skipped bool
}

// RunOnce 跑一轮**定时**同步（受「每天同步」开关管），把结论整个带出来。
//
// 返回 SyncResult 而不是「被停用的账号数」：Skipped 与 FirstRun 都是有义的结论。
// 只回一个数字的话，调用方分不清「跑完了、恰好没人离职」「开关关着、什么都没做」
// 「第一次跑、只记录了名单」——这三件事对运维的含义完全不同，而定时 tick 正是靠
// Skipped / FirstRun 决定打什么日志。早期版本同时存在 RunOnce(int) 与
// runScheduled(SyncResult) 两个入口，同一轮逻辑有两个签名，迟早有人接错。
//
// 三条 fail-safe，缺一不可：
//  1. 钉钉调用失败 → 零改动
//  2. 名单为空、或比上次成功时骤降一半以上 → 零改动
//  3. 只处理「已绑定钉钉」的账号（由 BoundActiveUsers 的 SQL 保证）
//
// **顺序也不能换**：必须先拿到完整名单再动账号，绝不能边拉边禁用。
func (s *Syncer) RunOnce(ctx context.Context) (SyncResult, error) {
	return s.run(ctx, false)
}

// RunNow 手动跑一轮，**忽略「每天同步」开关**。
//
// 手动入口存在的唯一理由是让管理员不必等到晚上就能验证凭据与通讯录权限。
// 如果它也受 sync_enabled 管，管理员关着开关点「立即同步」会拿到
// 200 {"disabled":0} ——「成功且什么都没做」，会被读成「配置已验证通过」，
// 而实际上一个请求都没发出去。所以手动路径必须绕开这个开关。
func (s *Syncer) RunNow(ctx context.Context) (SyncResult, error) {
	return s.run(ctx, true)
}

func (s *Syncer) run(ctx context.Context, force bool) (SyncResult, error) {
	if !s.mu.TryLock() {
		return SyncResult{}, ErrSyncBusy
	}
	s.startedAt.Store(s.now().UnixNano())
	s.running.Store(true)
	// 合成一个 defer，顺序**不能反**：必须先把 running 清成 false 再 Unlock。
	// 反过来的话，新一轮可能已经拿到锁并把 running 置成 true，这条迟到的
	// defer 再把它抹掉，SyncRunning 就会在有同步在跑时回答「没在跑」——
	// ResetBaseline 的前置判断因此形同虚设。
	defer func() {
		s.running.Store(false)
		s.mu.Unlock()
	}()

	cfg, err := s.Settings.GetSettings(ctx)
	if err != nil {
		return SyncResult{}, fmt.Errorf("read dingtalk settings: %w", err)
	}
	if !force && !cfg.SyncEnabled {
		// 没开同步就什么都不做——不是错误，但要让调用方知道是「跳过」而不是
		// 「跑完了、恰好没人离职」（见 SyncResult.Skipped）。
		return SyncResult{Skipped: true}, nil
	}

	members, err := s.Members.ListActiveUnionIDs(ctx)
	if err != nil {
		// fail-safe 1：拉不到名单就一个都不改。
		return SyncResult{}, fmt.Errorf("list dingtalk members: %w", err)
	}

	// fail-safe 2：名单为空或骤降。
	if len(members) == 0 {
		return SyncResult{}, fmt.Errorf("%w：名单为空", ErrSyncSuspicious)
	}
	if cfg.LastSyncCount > 0 && len(members)*2 < cfg.LastSyncCount {
		return SyncResult{}, fmt.Errorf("%w：在职 %d 人，上次 %d 人", ErrSyncSuspicious, len(members), cfg.LastSyncCount)
	}
	// 判据本身失效也要拒：`LastSyncAt` 有值而 `LastSyncCount` 为 0，说明上次记录
	// 被手工改过或写坏了，此时「骤降一半」整条形同虚设。宁可今晚不同步，
	// 也不能在没有任何基线的情况下按一份可能残缺的名单停用人。
	if cfg.LastSyncAt != nil && cfg.LastSyncCount <= 0 {
		return SyncResult{}, fmt.Errorf("%w：上次同步人数为 0，无法判断名单是否骤降", ErrSyncSuspicious)
	}

	// fail-safe 3：**第一次**同步只记录名单，不停用任何人。
	//
	// 「骤降一半」这道兜底需要上一次的数字才成立，而第一次没有。
	// 此时若应用只覆盖了部分部门（权限没配全是最常见的原因），拿到的就是一份
	// 残缺名单：按它停用会把一批在职的人关在门外，而这份残缺人数还会被写进
	// last_sync_count，永久污染后续判据。代价只是离职生效晚一个晚上。
	if cfg.LastSyncAt == nil {
		if err := s.Settings.SaveSyncResult(ctx, s.now(), len(members)); err != nil {
			return SyncResult{}, fmt.Errorf("save sync result: %w", err)
		}
		s.logf("dingtalk sync: 首次同步，只记录在职 %d 人，本次不停用任何账号", len(members))
		return SyncResult{FirstRun: true, ActiveCount: len(members)}, nil
	}

	bound, err := s.Accounts.BoundActiveUsers(ctx)
	if err != nil {
		return SyncResult{}, fmt.Errorf("list bound users: %w", err)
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
			return SyncResult{Disabled: disabled, ActiveCount: len(members)},
				fmt.Errorf("disable %s: %w", acc.Username, err)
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
		return SyncResult{Disabled: disabled, ActiveCount: len(members)}, fmt.Errorf("save sync result: %w", err)
	}
	return SyncResult{Disabled: disabled, ActiveCount: len(members)}, nil
}

// SyncRunning 报告当前是否有一轮同步在跑，以及它的起始时间。
//
// 存在的理由：手动同步跑的是**独立 ctx**，前端超时或管理员关页面都不会取消它。
// 没有这个查询，接口只能如实说「这次请求没拿到结论」，而后台可能仍在停用人。
func (s *Syncer) SyncRunning() (bool, time.Time) {
	if !s.running.Load() {
		return false, time.Time{}
	}
	return true, time.Unix(0, s.startedAt.Load())
}

// Resetting 报告当前是否是一次**基线重置**在持锁。
//
// 重置与同步共用一把锁，而 SyncRunning 对两者都回答 true：没有这个查询，
// 界面与 409 文案都会把「正在重置」说成「已有一次离职同步正在进行」，
// 管理员会跑去审计里找一条根本不存在的同步记录。
func (s *Syncer) Resetting() bool {
	return s.resetting.Load()
}

// dingtalkScheduledSyncTimeout 是**定时**同步一轮的硬上限。
//
// 定时那一轮用的是根 ctx（进程活多久它就活多久）：拉取一旦卡住（钉钉不响应、
// 连接挂死），这一轮会永远占着互斥锁，手动同步与之后每一分钟的 tick 都只会
// 拿到 ErrSyncBusy，而没有任何地方会报出「定时同步卡住了」。
const dingtalkScheduledSyncTimeout = 30 * time.Minute

// dingtalkBusyWarnAfter 是「手动那一轮占着锁」多久之后，tick 才开始打日志。
//
// 忙时静默跳过是对的（不算失败，下一分钟再试），但不能永远静默：手动那一轮
// 最长 10 分钟，这段时间里每一条日志都被吞掉，运维会以为定时同步根本没配。
const dingtalkBusyWarnAfter = 10 * time.Minute

// dingtalkPurgeTimeout 是清理过期 state 的硬上限。
//
// 它跑在 tick 里、用的是根 ctx：一旦卡住（库连接挂死），RunDaily 会永久停在
// 这一次调用上，之后每一条 tick 都不会被执行，而没有任何日志能说明
// 「定时任务为什么不跑了」。
const dingtalkPurgeTimeout = time.Minute

// dingtalkTickSettingsTimeout 是 tick 里**读配置**的硬上限。
//
// tick 用的是根 ctx，而这是每一分钟都会执行的第一步：读配置一旦卡死（库连接
// 挂死），RunDaily 就永久停在这一次调用上，之后每一条 tick 都不会被执行，
// 而没有任何日志能说明「定时任务为什么不跑了」。与 purge 同一理由。
const dingtalkTickSettingsTimeout = 30 * time.Second

// dingtalkBaselineResetTimeout 是持锁执行「重置基线」那条 UPDATE 的硬上限。
//
// 重置是在**持互斥锁**的状态下执行的：这条 UPDATE 一旦卡住（库连接挂死），
// 手动同步与之后每一分钟的定时同步都只会拿到 ErrSyncBusy，而没有任何地方会
// 报出「重置卡住了」。请求 ctx 只在客户端断开时取消，给不了上限。
const dingtalkBaselineResetTimeout = 30 * time.Second

// ResetBaseline 在**持同一把互斥锁**的前提下执行基线重置。
//
// 为什么不能只做「先查 SyncRunning、再调 store」：那是 check-then-act。
// 定时 tick 完全可能插在「查到没在跑」与「UPDATE 清空基线」之间启动，
// 那一轮会把刚被清掉的 last_sync_* 用旧名单写回去——管理员看到「重置成功」，
// 下一轮却仍然按旧基线判「骤降」被拦下，永久停摆依旧。
//
// reset 由调用方提供（它要拿自己的 store 与操作人 id），这里只负责互斥。
func (s *Syncer) ResetBaseline(ctx context.Context, reset func(context.Context) error) error {
	if !s.mu.TryLock() {
		// 锁被占着时如实说明是谁占着：另一个重置，还是一轮同步。
		if s.resetting.Load() {
			return ErrResetBusy
		}
		return ErrSyncBusy
	}
	// 持锁期间必须同样把 running / startedAt 置上：否则 GET 的 sync_running 会在
	// 「正在重置」时回答「没在跑」，第二个管理员拿到的 409 也会说成「已有一次离职
	// 同步正在进行」——而此刻根本没有同步在跑，只有一次重置。
	// 顺序与 run() 一致：先清 running 再 Unlock。反过来的话，新一轮可能已经拿到锁
	// 并把 running 置成 true，这条迟到的 defer 会把它抹掉。
	s.startedAt.Store(s.now().UnixNano())
	s.running.Store(true)
	s.resetting.Store(true)
	defer func() {
		s.resetting.Store(false)
		s.running.Store(false)
		s.mu.Unlock()
	}()
	// 持锁执行必须自带上限（见 dingtalkBaselineResetTimeout）：请求 ctx 只在
	// 客户端断开时取消，卡在库连接上时它永远不结束，而这把锁是全局的。
	resetCtx, cancel := context.WithTimeout(ctx, dingtalkBaselineResetTimeout)
	defer cancel()
	return reset(resetCtx)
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
	// 读配置也必须自带上限（见 dingtalkTickSettingsTimeout）：这是每一分钟都会
	// 执行的第一步，卡在这里与卡在后面任何一步的后果完全一样——RunDaily 永久
	// 停摆且零日志。
	settingsCtx, settingsCancel := context.WithTimeout(ctx, dingtalkTickSettingsTimeout)
	cfg, err := s.Settings.GetSettings(settingsCtx)
	settingsCancel()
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
		// 清理也必须自带上限（见 dingtalkPurgeTimeout）。
		purgeCtx, purgeCancel := context.WithTimeout(ctx, dingtalkPurgeTimeout)
		n, err := s.Purges.PurgeExpiredStates(purgeCtx)
		purgeCancel()
		if err != nil {
			s.logf("dingtalk sync: purge states: %v", err)
		} else if n > 0 {
			s.logf("dingtalk sync: purged %d expired oauth state(s)", n)
		}
	}
	// 定时这一轮必须自带上限：它用的是根 ctx，卡住就会永远占着互斥锁
	// （见 dingtalkScheduledSyncTimeout）。
	runCtx, cancel := context.WithTimeout(ctx, dingtalkScheduledSyncTimeout)
	defer cancel()
	res, err := s.RunOnce(runCtx)
	if err != nil {
		if errors.Is(err, ErrSyncBusy) {
			if s.Resetting() {
				// 锁是被一次**基线重置**占着的：说成「手动同步占用」会让运维
				// 去查一条根本不存在的同步。
				s.logf("dingtalk sync: 基线重置正在占用同步锁，本轮定时同步跳过")
				return
			}
			// 手动那一轮还在跑：这一分钟直接跳过，不算失败，下一分钟再试。
			// 但超过阈值要如实打一条，否则这段时间里没有任何日志能说明
			// 「定时同步为什么一直没跑」。
			if running, at := s.SyncRunning(); running && s.now().Sub(at) > dingtalkBusyWarnAfter {
				s.logf("dingtalk sync: 手动同步已占用 %s，本轮定时同步继续跳过",
					s.now().Sub(at).Round(time.Second))
			}
			return
		}
		// 失败**不写** last_sync_at：下一分钟会重试，直到这一小时过去。
		// 「名单异常」时重试是安全的，因为 RunOnce 的 fail-safe 保证零改动。
		s.logf("dingtalk sync: %v", err)
		return
	}
	if res.Skipped {
		// tick 开头已经读过一遍配置（当时开关是开的），这里 run() 又读了一次：
		// 两次之间管理员把开关关掉了。不打这条的话，下面那句「停用 0 个账号」
		// 会被读成「同步正常、恰好没人离职」。
		s.logf("dingtalk sync: 同步开关在本次 tick 期间被关闭，本轮跳过")
		return
	}
	s.logf("dingtalk sync: disabled %d account(s)", res.Disabled)
}

// sameDay 判断两个时间是否落在同一个自然日（按各自本地时区）。
func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}
