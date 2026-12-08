// Package changesched 是数据更新工单的定时执行调度器。
//
// 它只做一件事：每 tick 一次，把「到点且没人认领」的定时单挑出来，
// 认领成功后交给 Runner 执行。所有业务（执行、回滚、通知、审计）
// 都在 httpapi 侧，这里不碰 gin，也不认 model。
package changesched

import (
	"context"
	"log"
	"time"
)

// Store 是调度器对工单表的取数与认领需求。
//
// 四个方法都是条件更新 / 条件查询，**不要**在这里加「先查再改」的编排：
// 谁能拿到一张单，唯一的事实是 ClaimScheduled 的 RowsAffected。
type Store interface {
	// DueScheduled 返回窗口内该跑的定时单 id。
	DueScheduled(ctx context.Context, now time.Time, limit int) ([]int64, error)
	// MissedScheduled 返回已过窗口、不再自动执行的定时单 id。
	MissedScheduled(ctx context.Context, now time.Time, limit int) ([]int64, error)
	// ClaimScheduled 认领，返回是否抢到。
	//
	// now 必须与本轮 DueScheduled 用同一个值：认领要带「仍在补跑窗口内」
	// 的条件，否则它可能抢下 MissedScheduled 同一轮已判定出窗的单，
	// 而随后的 MarkScheduleMissed 会把这次认领覆盖成漏跑标记。
	ClaimScheduled(ctx context.Context, id int64, now time.Time) (bool, error)
	// MarkScheduleMissed 标记漏跑（同样只写一次）。
	//
	// now 必须与选中它的 MissedScheduled 用同一个值：两处各取一次时钟时，
	// 跨机偏移会让「选中了但写不进」，于是每 tick 重试一次。
	MarkScheduleMissed(ctx context.Context, id int64, now time.Time) (bool, error)
	// ReleaseStaleClaims 把「已认领、但迟迟没开跑」的定时单退回未认领，返回条数。
	//
	// 认领与真正开跑之间有个窗口，进程在那一步崩溃时单子会卡在
	// approved + fired_at 非空：两个取数查询都不再选中它，漏跑告警也写不进去。
	// 每轮 tick 先解开这些陈旧认领，让它们重新进入执行路径。
	ReleaseStaleClaims(ctx context.Context, now time.Time, grace time.Duration) (int64, error)
}

// Runner 是调度器对执行侧的依赖。
type Runner interface {
	// RunScheduled 执行一张已被认领的定时工单。
	//
	// 返回 nil 表示工单已落定为**成功**终态（executed / rolled_back）；
	// 返回非 nil 表示没能确认成功（语句执行失败、结果取不到、执行中 panic 等）。
	//
	// 调度器拿到非 nil **只记日志、不重试**：工单已不是 approved 时下一轮
	// 自然不会选中它；而真正执行失败的那条语句已经由执行侧落库并通知了群里，
	// 再调一次就是让语句在目标库上再跑一遍。
	RunScheduled(ctx context.Context, ticketID int64) error
}

// RunnerFunc 把函数适配成 Runner，便于装配时用闭包接一个签名不完全一致的实现。
type RunnerFunc func(ctx context.Context, ticketID int64) error

// RunScheduled 让 RunnerFunc 满足 Runner。
func (f RunnerFunc) RunScheduled(ctx context.Context, ticketID int64) error {
	return f(ctx, ticketID)
}

// Scheduler 是调度循环。
type Scheduler struct {
	Store  Store
	Runner Runner
	// Batch 是一轮最多处理的单数。0 取 defaultBatch。
	//
	// 为什么要有上限：一张单可能跑几分钟（DDL），一轮里取十张就会让
	// 这一轮串行跑半小时，期间其它到点的单都排在后面。下一轮 tick
	// 是独立触发的（time.Ticker），不会被阻塞。
	Batch int
	// Now 可注入，测试用。nil 取 time.Now。
	Now func() time.Time
	// ClaimGrace 是「认领后多久没开跑就算陈旧」的阈值。0 取 defaultClaimGrace。
	ClaimGrace time.Duration
	// OnMissed 在标记一张漏跑单之后调用，可为 nil。
	//
	// 用回调而不是让调度器直接写审计：它不认 model 与 audit，
	// 保持「只做取数 + 认领 + 调执行」的边界。回调里的 panic 不算
	// 调度器的职责——写审计的那一侧自己兜（auditEventCtx 有 recover）。
	OnMissed func(ctx context.Context, ticketID int64)
}

const defaultBatch = 5

// defaultClaimGrace 是「认领后多久没开跑就算陈旧」的默认值。
//
// 要大于一张单从认领走到 BeginTicketExecute 的正常耗时（那一段只做几次
// 平台库读写，毫秒级），又要远小于 24 小时窗口。取宽松值无妨：抢回一张
// 本该在跑的单不会有副作用——那时的 status 已经是 executing，而
// ReleaseStaleClaims 只认 approved。
const defaultClaimGrace = 30 * time.Minute

func (s *Scheduler) claimGrace() time.Duration {
	if s.ClaimGrace > 0 {
		return s.ClaimGrace
	}
	return defaultClaimGrace
}

// Run 阻塞执行调度循环，直到 ctx 结束。
func (s *Scheduler) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// 先跑一轮：服务重启后不必等一个完整间隔才处理积压的单。
	s.tick(ctx, s.now())
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx, s.now())
		}
	}
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// tick 是一轮：先处理窗口内的（执行），再处理窗口外的（只标记）。
//
// 两类分开取而不是一次查询再分流：窗口内与窗口外是互斥的两个集合，
// 混在一起会让「要不要执行」这个判断散落在循环体里，
// 而那正是最容易写错的一处（把漏跑的单执行掉就是生产事故）。
func (s *Scheduler) tick(ctx context.Context, now time.Time) {
	batch := s.Batch
	if batch <= 0 {
		batch = defaultBatch
	}

	// 先解开陈旧认领，再做取数。放在最前面：这些单子对下面两个查询都是不可见的，
	// 不先解开，它们会一直卡着（详见 Store.ReleaseStaleClaims 的说明）。
	if n, rerr := s.Store.ReleaseStaleClaims(ctx, now, s.claimGrace()); rerr != nil {
		log.Printf("changesched: release stale claims: %v", rerr)
	} else if n > 0 {
		log.Printf("changesched: released %d stale scheduled claim(s)", n)
	}

	due, err := s.Store.DueScheduled(ctx, now, batch)
	if err != nil {
		log.Printf("changesched: list due: %v", err)
	} else {
		for _, id := range due {
			if ctx.Err() != nil {
				return
			}
			ok, cerr := s.Store.ClaimScheduled(ctx, id, now)
			if cerr != nil {
				log.Printf("changesched: claim %d: %v", id, cerr)
				continue
			}
			if !ok {
				// 别人（另一实例 / 另一轮）已经认领。静默跳过是对的：
				// 这一轮不是这张单的责任人。
				continue
			}
			log.Printf("changesched: running scheduled ticket %d", id)
			if rerr := s.Runner.RunScheduled(ctx, id); rerr != nil {
				// 只记日志、不重试：见 Runner.RunScheduled 的说明。
				log.Printf("changesched: run %d: %v", id, rerr)
			}
		}
	}

	missed, err := s.Store.MissedScheduled(ctx, now, batch)
	if err != nil {
		log.Printf("changesched: list missed: %v", err)
		return
	}
	for _, id := range missed {
		if ctx.Err() != nil {
			return
		}
		// 漏跑只标记、**绝不执行**：计划时间已过 24 小时，这时才把语句发到
		// 生产库，可能在一个完全不该改表的窗口里改了它。留给 DBA 人工判断。
		ok, merr := s.Store.MarkScheduleMissed(ctx, id, now)
		if merr != nil {
			log.Printf("changesched: mark missed %d: %v", id, merr)
			continue
		}
		if ok {
			log.Printf("changesched: ticket %d missed its scheduled window (>24h), left for manual run", id)
			// 只在**标记成功**后回调：标记没生效（RowsAffected 0，说明别人
			// 已经标过）时再调一次，会在审计里留下两条「漏跑」。
			if s.OnMissed != nil {
				s.OnMissed(ctx, id)
			}
		}
	}
}
