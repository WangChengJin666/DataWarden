package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// 工单相关的哨兵错误。handler 靠它们映射 HTTP 状态码，不解析错误文本。
var (
	// ErrTicketNotFound 表示工单不存在。
	ErrTicketNotFound = errors.New("change ticket not found")
	// ErrTicketState 表示工单当前状态不允许该操作（含并发下被别人抢先）。
	ErrTicketState = errors.New("change ticket is not in a state that allows this operation")
	// ErrTicketPromoted 表示这张工单已经流转出去过了（或被别的请求抢先）。
	ErrTicketPromoted = errors.New("change ticket already promoted")
)

// ChangeTicketStore 读写工单父单（change_ticket）与子单（change_ticket_item）。
//
// Begin* 返回 bool 表示「是否抢占成功」：并发两次执行 / 回滚只有一次能成立，
// handler 据此决定要不要真的去连库，这是防双执行的第一道闸。
// 父单方法以父单 id 为参数；*Item 方法以子单 id 为参数。
type ChangeTicketStore struct {
	pool *pgxpool.Pool
	// execMu 保护 execBusy：正在执行的**子单** id 集合（见 BeginItemExecute）。
	execMu   sync.Mutex
	execBusy map[int64]struct{}
	// rollbackMu 保护 rollbackBusy：正在回滚的**子单** id 集合（见 BeginItemRollback）。
	rollbackMu   sync.Mutex
	rollbackBusy map[int64]struct{}
	// claimMu 保护 claimBusy：正在做父单占位（BeginTicketExecute / BeginTicketRollback）
	// 的**父单** id 集合。与子单的集合分开：父单 id 与子单 id 都是 int64，混在一起会撞。
	claimMu   sync.Mutex
	claimBusy map[int64]struct{}
	// runMu 保护 runBusy：handler 在整个执行 / 回滚期持有的父单 id（见 LockTicket）。
	runMu   sync.Mutex
	runBusy map[int64]struct{}
}

// NewChangeTicketStore 构造工单存储。
func NewChangeTicketStore(pool *pgxpool.Pool) *ChangeTicketStore {
	return &ChangeTicketStore{
		pool:         pool,
		execBusy:     map[int64]struct{}{},
		rollbackBusy: map[int64]struct{}{},
		claimBusy:    map[int64]struct{}{},
		runBusy:      map[int64]struct{}{},
	}
}

// ---------- 查询列 ----------

const changeTicketSelect = `
	SELECT t.id, t.user_id, u.username, t.datasource_id, d.name, d.type, t.database,
	       t.db_name, t.description, t.sql_text, t.status,
	       t.reviewer_id, t.review_comment, t.reviewed_at,
	       t.rollback_at, t.rollback_by, COALESCE(t.rollback_affected_rows, 0), t.rollback_error,
	       t.created_at, t.promoted_from_ticket_id, COALESCE(e.name, ''),
	       t.scheduled_at, t.scheduled_fired_at
	FROM change_ticket t
	JOIN app_user u ON u.id = t.user_id
	JOIN datasource d ON d.id = t.datasource_id
	LEFT JOIN datasource_env e ON e.id = d.env_id`

// 数值列用 COALESCE 兜成 0：执行 / 回滚之前它们是 NULL，而模型里是 int64，
// 扫描 NULL 会直接报错。snapshot 同理转成空串。
const changeTicketItemSelect = `
	SELECT i.id, i.ticket_id, i.seq, i.sql_text, i.rollback_sql,
	       i.rollback_source, i.rollback_warning, COALESCE(i.snapshot::text, ''), i.status,
	       i.executed_at, COALESCE(i.exec_elapsed_ms, 0), COALESCE(i.affected_rows, 0), i.exec_error, COALESCE(i.exec_unknown, false),
	       i.rollback_at, i.rollback_by, COALESCE(i.rollback_affected_rows, 0), i.rollback_error
	FROM change_ticket_item i`

func scanChangeTicket(row interface{ Scan(dest ...any) error }) (*model.ChangeTicket, error) {
	var t model.ChangeTicket
	err := row.Scan(
		&t.ID, &t.UserID, &t.Username, &t.DatasourceID, &t.DatasourceName, &t.DatasourceType, &t.Database,
		&t.DBName, &t.Description, &t.SQLText, &t.Status,
		&t.ReviewerID, &t.ReviewComment, &t.ReviewedAt,
		&t.RollbackAt, &t.RollbackBy, &t.RollbackAffectedRows, &t.RollbackError,
		&t.CreatedAt, &t.PromotedFromTicketID, &t.EnvName,
		&t.ScheduledAt, &t.ScheduledFiredAt,
	)
	if err != nil {
		return nil, err
	}
	t.Items = []model.ChangeTicketItem{}
	return &t, nil
}

func scanChangeTicketItem(row interface{ Scan(dest ...any) error }) (*model.ChangeTicketItem, error) {
	var it model.ChangeTicketItem
	var snapshot string
	err := row.Scan(
		&it.ID, &it.TicketID, &it.Seq, &it.SQLText, &it.RollbackSQL,
		&it.RollbackSource, &it.RollbackWarning, &snapshot, &it.Status,
		&it.ExecutedAt, &it.ExecElapsedMs, &it.AffectedRows, &it.ExecError, &it.ExecUnknown,
		&it.RollbackAt, &it.RollbackBy, &it.RollbackAffectedRows, &it.RollbackError,
	)
	if err != nil {
		return nil, err
	}
	if snapshot != "" {
		it.Snapshot = []byte(snapshot)
	}
	return &it, nil
}

// CreateTicket 在一个事务里建出一张父单与它的全部子单，返回父单 id。
//
// 必须是事务：父单建出来而子单缺了一半，用户会以为提交成功，
// 审批人看到的却是少了后半段的工单。调用方传入的 t 与 t.Items 会被回填 id / seq。
func (s *ChangeTicketStore) CreateTicket(ctx context.Context, t *model.ChangeTicket) (int64, error) {
	if len(t.Items) == 0 {
		return 0, fmt.Errorf("change ticket without items")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if err := tx.QueryRow(ctx,
		`INSERT INTO change_ticket (user_id, datasource_id, database, db_name, description, sql_text, status, scheduled_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'pending', $7) RETURNING id`,
		t.UserID, t.DatasourceID, t.Database, t.DBName, t.Description, t.SQLText, t.ScheduledAt,
	).Scan(&t.ID); err != nil {
		return 0, fmt.Errorf("insert change ticket: %w", err)
	}
	for i := range t.Items {
		it := &t.Items[i]
		// snapshot 为空时写 NULL 而不是空 bytea：JSONB 列不接受零长输入
		var snap any
		if len(it.Snapshot) > 0 {
			snap = []byte(it.Snapshot)
		}
		it.TicketID, it.Seq = t.ID, i+1
		if err := tx.QueryRow(ctx,
			`INSERT INTO change_ticket_item
				(ticket_id, seq, sql_text, rollback_sql, rollback_source, rollback_warning, snapshot, status)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending') RETURNING id`,
			t.ID, it.Seq, it.SQLText, it.RollbackSQL, rollbackSourceOrDefault(it.RollbackSource), it.RollbackWarning, snap,
		).Scan(&it.ID); err != nil {
			return 0, fmt.Errorf("insert change ticket item: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return t.ID, nil
}

// ScheduledCatchUpWindow 是「漏跑补跑窗口」：计划时间过去超过这么久的定时单
// 不再自动执行，只记一条漏跑。
//
// 它是**唯一**的窗口值：DueScheduled / MissedScheduled / MarkScheduleMissed /
// ReleaseStaleClaims 四个查询都把这个常量以 `$n::interval` 传进 SQL，
// handler 侧再以别名引用它。早先四处各写一份 `interval '24 hours'` 字面量，
// 结果是改 Go 常量对 SQL 毫无影响，而没有任何测试会发现两边不一致。
// 不要把它们改回字面量。
const ScheduledCatchUpWindow = 24 * time.Hour

// DueScheduled 返回「该跑的定时单」id，按计划时间升序。
//
// 判据四条，缺一条就会出事：
//   - status = 'approved'：没审批的不跑（审批仍是人工动作）；
//   - scheduled_fired_at IS NULL：没人认领过的才跑，防重复；
//   - scheduled_at <= now：还没到点的不跑；
//   - scheduled_at > now - 24h：**超过 24 小时的漏跑不自动补**。
//     服务停了三天后一开机就把三天前的意图全跑一遍，风险高于不跑——
//     那些改动的前提（业务数据状态、关联变更）可能早就变了。
//
// 与 MissedScheduled 的关系是**左开右闭的分界**，两边严格互补、交集为空：
// 本方法取 (now-24h, now]，MissedScheduled 取 (-∞, now-24h]。
// 分界点（恰好 now-24h）归 MissedScheduled：`scheduled_at > now-24h` 用的是
// 严格大于，所以「整整 24 小时前」那张单不会进执行路径，只会收到漏跑告警。
// 改这两个运算符时**必须同时改另一边**，否则会出现「两边都收」（同一张单
// 既被执行又被告警）或「两边都不收」（一张单永远没人管）。
//
// limit 是每批上限：一张单可能跑几分钟，取太多会让这一轮无限拉长。
func (s *ChangeTicketStore) DueScheduled(ctx context.Context, now time.Time, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM change_ticket
		  WHERE status = 'approved'
		    AND scheduled_at IS NOT NULL
		    AND scheduled_fired_at IS NULL
		    AND scheduled_at <= $1::timestamptz
		    AND scheduled_at > $1::timestamptz - $3::interval
		  ORDER BY scheduled_at
		  LIMIT $2`, now, limit, ScheduledCatchUpWindow.String())
	if err != nil {
		return nil, fmt.Errorf("query due scheduled tickets: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan due scheduled id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ClaimScheduled 认领一张定时单的执行权。返回是否认领成功。
//
// 这是**多实例 / 多轮**之间「谁负责这张单」的唯一事实：条件更新，
// RowsAffected == 1 才算抢到。不要在调用方用「先查再改」代替它。
// 认领必须带**窗口内**这个条件，与 DueScheduled 同口径。
//
// 不加会有一个真实的覆盖缺陷：DueScheduled 与 ClaimScheduled 是两条语句，
// 两者之间计划时间可能刚好跨过 24h 边界；而同一轮 tick 里
// MissedScheduled 拿到的是**同一份**「已出窗」快照，于是
// MarkScheduleMissed 会对这张**刚被认领**的单也执行成功——
// fired_at 被覆盖成漏跑哨兵，平台永远不会再跑它，还发出一条假的
// 「漏跑」告警。审批人随后重读到的也是哨兵，会被告知「平台已放弃」，
// 与真实的「已认领」相反。
//
// 加上窗口条件之后两条 UPDATE 的谓词互斥（`scheduled_at > now-窗口` vs
// `<= now-窗口`），谁先谁后都不会双写。
func (s *ChangeTicketStore) ClaimScheduled(ctx context.Context, id int64, now time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket SET scheduled_fired_at = now()
		  WHERE id = $1
		    AND scheduled_fired_at IS NULL
		    AND status = 'approved'
		    AND scheduled_at IS NOT NULL
		    AND scheduled_at > $2::timestamptz - $3::interval`,
		id, now, ScheduledCatchUpWindow.String())
	if err != nil {
		return false, wrapTicketErr("claim scheduled", err)
	}
	return tag.RowsAffected() == 1, nil
}

// MarkScheduleMissed 标记一张「漏跑了、不再自动执行」的定时单。
//
// 只写 scheduled_fired_at（不执行任何语句），返回是否是本次标记成功。
// 复用同一个列是因为语义一致：它表达的是「这张单的定时执行已经有结论了」，
// 只是结论是「不做」。**不改状态**——工单仍停在 approved，
// DBA 仍可以手动点「执行」。
// now 由调用方传入，与 MissedScheduled 用**同一个**时钟值：早先这里用库时钟
// now()，而选中它的 MissedScheduled 用调用方的 now，跨机时钟有偏移时会出现
// 「选中了但写不进」（每 tick 重试）或「写进了但没被选中」。调度器一个 tick
// 只取一次时间，就是这条约束的落点。
func (s *ChangeTicketStore) MarkScheduleMissed(ctx context.Context, id int64, now time.Time) (bool, error) {
	// fired_at 这里写的是**哨兵值**，不是 now()：它必须与「认领」可区分，
	// 否则 ReleaseStaleClaims 只能靠「fired_at 离 scheduled_at 多远」去猜，
	// 而那条时间差判据有一个永久卡死的盲区——认领发生得比计划时间晚
	// 一小时以上（停机恢复后积压、某轮执行耗时数分钟）时，一个真实认领
	// 会被当成漏跑标记不再释放，工单永远停在 approved、连告警都没有。
	//
	// 哨兵取 scheduled_at + 窗口 + 1 秒：它必然严格晚于窗口边界，
	// 因此「fired_at > scheduled_at + 窗口」⇔「这是漏跑标记」，
	// 是**结构性**判据而不是经验阈值。窗口换成参数传，改常量即同步生效。
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket SET scheduled_fired_at = scheduled_at + $2::interval + interval '1 second'
		  WHERE id = $1
		    AND scheduled_fired_at IS NULL
		    AND status = 'approved'
		    AND scheduled_at IS NOT NULL
		    AND scheduled_at <= $3::timestamptz - $2::interval`, id, ScheduledCatchUpWindow.String(), now)
	if err != nil {
		return false, wrapTicketErr("mark schedule missed", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseStaleClaims 把「已认领、但迟迟没有开跑」的定时单退回未认领状态。
//
// 为什么必须有它：认领（ClaimScheduled）与真正开跑（BeginTicketExecute）之间
// 有一个窗口——进程在这一步崩溃 / 被 kill 时，scheduled_fired_at 已经写上，
// 而 status 仍是 approved。于是这张单：
//
//   - DueScheduled 不再选中它（要求 scheduled_fired_at IS NULL）；
//   - MissedScheduled 也不选它（同样要求 fired_at IS NULL）；
//   - MarkScheduleMissed 同样写不进去（还是同一个条件）；
//   - RecoverStuck 管不到（它只处理 status = executing）。
//
// 结果就是**永久卡死**：工单停在 approved、平台永不执行、连「漏跑」告警都没有，
// 前端还会因为 fired_at 非空而显示成「定时执行中」，让人一直等下去。
// 只有 DBA 恰好发现并手动点「执行」才能解开——而没有人会去看一张显示「执行中」的单。
//
// 判据用 scheduled_fired_at 的**年龄**而不是「有没有 executing 子单」：
// 认领之后到 BeginTicketExecute 之间根本没有子单状态可看。
// grace 取一条语句的超时上限，确保不会把一张「正在正常执行」的单抢回来
// （正常执行时 status 已经是 executing；本方法的 `status = 'approved'` 与
// ClaimScheduled / MarkScheduleMissed 两步同口径，是同一道判据的重复，不是额外的防线）。
//
// scheduled_at 的 24 小时判据**不是可选的**：同一个列既记录「认领成功」，
// 也记录「确认漏跑」（MarkScheduleMissed 写同一列）。漏跑单的计划时间永远
// 在 24 小时之外，若不排除它，它会被清回未认领、下一轮又被 MissedScheduled
// 选中、又被标一次——本该只发一次的漏跑告警变成每隔 grace 刷一遍，
// 直到有人手动处理。这条与 DueScheduled 的窗口用同一个边界：
// 出窗的单本来就不该再进执行路径，也就不存在「需要救回来」的认领。
//
// 但「出窗」的陈旧认领本身也不能不管：认领后崩溃、服务停机超过一天才恢复，
// 那张单既不在 due（已出窗）、也不在 missed（fired_at 非空）、又不会被
// 上面那条清回——它会永久卡在 approved，前端显示「定时执行中」，
// 连漏跑告警都发不出来。停机越久越容易撞上，而这恰恰是最该告警的场景。
//
// 所以这里分两步覆盖「陈旧认领」的全部情形：
//  1. 窗口内的陈旧认领 → 清回未认领，重新进入执行路径（救回来）；
//  2. 出窗的陈旧认领 → 也清回未认领，下一轮由 MissedScheduled +
//     MarkScheduleMissed 正式落成漏跑并发出告警。
//
// 第 2 步必须与「真正的漏跑标记」区分开，否则漏跑单每过 grace 就被释放、
// 又被重新标记，告警变成每半小时刷一遍。区分依据是 fired_at 相对
// scheduled_at 的**位置**（本函数第 2 步的谓词
// `scheduled_fired_at <= scheduled_at + 窗口`）：
//   - 认领写的是 now()，而 DueScheduled 要求 scheduled_at <= now，
//     所以认领的 fired_at 不可能晚于 scheduled_at + 窗口；
//   - MarkScheduleMissed 写的是哨兵 scheduled_at + 窗口 + 1 秒，
//     必然落在这个判据之外。
// 不用「1 分钟余量」这类时间差阈值：认领时刻可能比计划时间晚一小时以上
// （停机恢复后积压、单轮执行耗时数分钟），那种真实认领会漏出判据、永久卡死。
// 详见下方第 2 步的判据注释。
func (s *ChangeTicketStore) ReleaseStaleClaims(ctx context.Context, now time.Time, grace time.Duration) (int64, error) {
	if grace <= 0 {
		grace = 30 * time.Minute
	}
	// 第 1 步：窗口内的陈旧认领 → 清回未认领，重新进执行路径。
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket
		    SET scheduled_fired_at = NULL
		  WHERE status = 'approved'
		    AND scheduled_at IS NOT NULL
		    AND scheduled_fired_at IS NOT NULL
		    AND scheduled_at > $1::timestamptz - $3::interval
		    AND scheduled_fired_at <= $1::timestamptz - $2::interval`, now, grace.String(), ScheduledCatchUpWindow.String())
	if err != nil {
		return 0, fmt.Errorf("release stale scheduled claims: %w", err)
	}
	released := tag.RowsAffected()

	// 第 2 步：出窗的陈旧认领 → 也清回未认领，交给漏跑路径落结论。
	//
	// 为什么要单独一步：这些单计划时间已出窗，DueScheduled 不再要它们；
	// 而 fired_at 非空又让 MissedScheduled 也不收——不释放就是永久卡死。
	//
	// 「这是认领，不是漏跑标记」用**结构性**判据区分，不用时间差：
	// MarkScheduleMissed 写的是哨兵 scheduled_at + 窗口 + 1 秒，
	// 所以 `fired_at <= scheduled_at + 窗口` ⇔ 认领。
	//
	// 早先这里用的是 `fired_at <= scheduled_at + interval '1 minute'`，
	// 有一个永久卡死的盲区：认领时刻本就可能比计划时间晚一小时以上
	// （停机恢复后积压、某轮执行耗时数分钟），那种真实认领既不满足
	// 1 分钟判据、又已出窗，于是三步查询都不认它，工单永远停在
	// approved 且没有任何告警。
	tag, err = s.pool.Exec(ctx,
		`UPDATE change_ticket
		    SET scheduled_fired_at = NULL
		  WHERE status = 'approved'
		    AND scheduled_at IS NOT NULL
		    AND scheduled_fired_at IS NOT NULL
		    AND scheduled_at <= $1::timestamptz - $3::interval
		    AND scheduled_fired_at <= $1::timestamptz - $2::interval
		    AND scheduled_fired_at <= scheduled_at + $3::interval`, now, grace.String(), ScheduledCatchUpWindow.String())
	if err != nil {
		return released, fmt.Errorf("release expired scheduled claims: %w", err)
	}
	return released + tag.RowsAffected(), nil
}

// MissedScheduled 返回「已过 24 小时、还没被处理」的定时单 id。
//
// 取数与 DueScheduled 正好互斥（一个是窗口内、一个是窗口外）：
// 两者合起来覆盖全部「该看但没人看」的单子。
func (s *ChangeTicketStore) MissedScheduled(ctx context.Context, now time.Time, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM change_ticket
		  WHERE status = 'approved'
		    AND scheduled_at IS NOT NULL
		    AND scheduled_fired_at IS NULL
		    AND scheduled_at <= $1::timestamptz - $3::interval
		  ORDER BY scheduled_at
		  LIMIT $2`, now, limit, ScheduledCatchUpWindow.String())
	if err != nil {
		return nil, fmt.Errorf("query missed scheduled tickets: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan missed scheduled id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// rollbackSourceOrDefault 给空值兜默认值：老调用方（测试替身）不带这个字段。
func rollbackSourceOrDefault(src string) string {
	switch src {
	case model.RollbackAuto, model.RollbackManual, model.RollbackNone:
		return src
	}
	return model.RollbackManual
}

// Get 返回父单及其全部子单。
func (s *ChangeTicketStore) Get(ctx context.Context, id int64) (*model.ChangeTicket, error) {
	t, err := scanChangeTicket(s.pool.QueryRow(ctx, changeTicketSelect+" WHERE t.id = $1", id))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, ErrTicketNotFound
		}
		return nil, fmt.Errorf("query change ticket: %w", err)
	}
	items, err := s.listItems(ctx, "i.ticket_id = $1", id)
	if err != nil {
		return nil, err
	}
	t.Items = items
	// 详情也要填 promoted_to：只填 List 的话，详情弹窗里已流转的工单
	// 还显示「流转」按钮，点下去才吃 409——而那时人已经在弹窗里填完表单了。
	one := []model.ChangeTicket{*t}
	if err := s.fillPromotedTo(ctx, one); err != nil {
		return nil, err
	}
	t.PromotedToTicketID = one[0].PromotedToTicketID
	return t, nil
}

// ListItems 按执行顺序列出一张父单的全部子单。
func (s *ChangeTicketStore) ListItems(ctx context.Context, ticketID int64) ([]model.ChangeTicketItem, error) {
	return s.listItems(ctx, "i.ticket_id = $1", ticketID)
}

func (s *ChangeTicketStore) listItems(ctx context.Context, where string, args ...any) ([]model.ChangeTicketItem, error) {
	rows, err := s.pool.Query(ctx, changeTicketItemSelect+" WHERE "+where+" ORDER BY i.ticket_id, i.seq, i.id", args...)
	if err != nil {
		return nil, fmt.Errorf("list change ticket items: %w", err)
	}
	defer rows.Close()
	out := []model.ChangeTicketItem{}
	for rows.Next() {
		it, err := scanChangeTicketItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan change ticket item: %w", err)
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

func (s *ChangeTicketStore) list(ctx context.Context, where string, args ...any) ([]model.ChangeTicket, error) {
	limit := 200
	rows, err := s.pool.Query(ctx,
		changeTicketSelect+" WHERE "+where+" ORDER BY t.created_at DESC LIMIT $"+fmt.Sprint(len(args)+1),
		append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("list change tickets: %w", err)
	}
	defer rows.Close()
	out := []model.ChangeTicket{}
	for rows.Next() {
		t, err := scanChangeTicket(rows)
		if err != nil {
			return nil, fmt.Errorf("scan change ticket: %w", err)
		}
		out = append(out, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 子单一次取齐再按父单归位：每张父单各查一次会是 N+1。
	ids := make([]int64, 0, len(out))
	for _, t := range out {
		ids = append(ids, t.ID)
	}
	byTicket := map[int64][]model.ChangeTicketItem{}
	if len(ids) > 0 {
		items, err := s.listItems(ctx, "i.ticket_id = ANY($1)", ids)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			byTicket[it.TicketID] = append(byTicket[it.TicketID], it)
		}
	}
	for i := range out {
		out[i].Items = byTicket[out[i].ID]
		if out[i].Items == nil {
			out[i].Items = []model.ChangeTicketItem{}
		}
	}
	// 流转反查放在子单归位之后：两者互不依赖，但都在返回前必须完成，
	// 顺序上贴近「最后补齐所有派生字段」的习惯，加新字段时不容易漏。
	if err := s.fillPromotedTo(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListByStatus 按父单状态列出工单（审批队列）。status 为空表示全部。
func (s *ChangeTicketStore) ListByStatus(ctx context.Context, status string) ([]model.ChangeTicket, error) {
	if status == "" {
		return s.list(ctx, "true")
	}
	return s.list(ctx, "t.status = $1", status)
}

// ListByUser 列出某用户自己的工单。
func (s *ChangeTicketStore) ListByUser(ctx context.Context, userID int64) ([]model.ChangeTicket, error) {
	return s.list(ctx, "t.user_id = $1", userID)
}

// ---------- 事务 + 父单咨询锁 ----------

// ordered 在「父单咨询锁」下跑 fn（同一事务），返回 fn 是否执行过（ran）、
// 失败是否可能发生在服务端提交之后（uncertain）。
//
// lockKey 负责从事务里解析出要锁的父单 id；解析不到（工单 / 子单不存在）时
// ran=false 直接返回。锁是事务级的，提交即释放，不会有残留。
// 与库里其他咨询锁（账号超管锁、迁移锁）用固定前缀分开键空间。
// 单语句时代单张工单跳过加锁；现在每张工单都锁：多语句工单必须串行占位，
// 而多一个单语句的特判分支换不来什么。
// 回滚用 context.Background()：请求 ctx 已取消时 pgconn 会直接关掉连接而不是
// 发 ROLLBACK，每次取消都白丢一条池连接。
// uncertain 的判据是 pgconn.SafeToRetry：网络类错误一律不安全——服务端可能已经
// 把语句提交了，只是响应没回到客户端；拿到了服务端的错误响应（SQLSTATE，含等锁
// 超时的 55P03）则服务端一定已经回滚，占位没生效。
// 条件更新 0 行用 ErrTicketState 表达，它一定发生在提交之前，不算 uncertain。
func (s *ChangeTicketStore) ordered(ctx context.Context, lockKey func(tx pgx.Tx) (int64, error), fn func(tx pgx.Tx) error) (ran, uncertain bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, false, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	key, err := lockKey(tx)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, nil
		}
		return false, !pgconn.SafeToRetry(err), fmt.Errorf("resolve lock key: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('change_ticket')::bigint << 32 | $1::bigint)`, key); err != nil {
		return false, !pgconn.SafeToRetry(err), fmt.Errorf("lock ticket: %w", err)
	}
	if err := fn(tx); err != nil {
		if errors.Is(err, ErrTicketState) || errors.Is(err, ErrTicketNotFound) {
			return true, false, err
		}
		return true, !pgconn.SafeToRetry(err), err
	}
	if err := tx.Commit(ctx); err != nil {
		return true, true, fmt.Errorf("commit: %w", err)
	}
	return true, false, nil
}

// ticketOrdered 对父单 id 加锁后跑 fn。
func (s *ChangeTicketStore) ticketOrdered(ctx context.Context, id int64, fn func(tx pgx.Tx) error) (bool, bool, error) {
	return s.ordered(ctx, func(tx pgx.Tx) (int64, error) { return id, nil }, fn)
}

// itemOrdered 找到子单所属的父单，加锁后跑 fn(tx, ticketID)。子单不存在时 ran=false。
func (s *ChangeTicketStore) itemOrdered(ctx context.Context, itemID int64, fn func(tx pgx.Tx, ticketID int64) error) (bool, bool, error) {
	resolve := func(tx pgx.Tx) (int64, error) {
		var tid int64
		err := tx.QueryRow(ctx, `SELECT ticket_id FROM change_ticket_item WHERE id = $1`, itemID).Scan(&tid)
		return tid, err
	}
	return s.ordered(ctx, resolve, func(tx pgx.Tx) error {
		tid, err := resolve(tx)
		if err != nil {
			return err
		}
		return fn(tx, tid)
	})
}

// recheckTimeout 是占位提交结果不确定后、复核状态用的预算。
const recheckTimeout = 5 * time.Second

// recheck 占位报错后重新读一次父单（含子单）。用全新的 Background ctx：最常见的原因
// 就是原 ctx 在等 COMMIT 响应时到期，拿它去复核必然在触库前就失败，复核等于没做。
func (s *ChangeTicketStore) recheck(id int64) (*model.ChangeTicket, error) {
	rctx, cancel := context.WithTimeout(context.Background(), recheckTimeout)
	defer cancel()
	return s.Get(rctx, id)
}

// ---------- 审批 / 驳回 / 撤销 ----------

// Approve 审批通过父单：pending → approved，同事务把子单 pending → approved。
// 条件更新保证并发审批只有一次生效。
func (s *ChangeTicketStore) Approve(ctx context.Context, id, reviewerID int64, comment string) error {
	_, _, err := s.ticketOrdered(ctx, id, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE change_ticket
			 SET status = 'approved', reviewer_id = $1, review_comment = $2, reviewed_at = now()
			 WHERE id = $3 AND status = 'pending'`, reviewerID, comment, id)
		if err != nil {
			return fmt.Errorf("approve change ticket: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return s.stateErr(ctx, id)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE change_ticket_item SET status = 'approved' WHERE ticket_id = $1 AND status = 'pending'`, id); err != nil {
			return fmt.Errorf("approve change ticket items: %w", err)
		}
		return nil
	})
	return wrapTicketErr("approve change ticket", err)
}

// wrapTicketErr 只给非哨兵错误包一层说明，哨兵原样透出给 handler 映射状态码。
func wrapTicketErr(what string, err error) error {
	if err == nil || errors.Is(err, ErrTicketState) || errors.Is(err, ErrTicketNotFound) {
		return err
	}
	return fmt.Errorf("%s: %w", what, err)
}

// Reject 驳回父单：pending → rejected。子单保持 pending，不再参与任何流转。
func (s *ChangeTicketStore) Reject(ctx context.Context, id, reviewerID int64, comment string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket
		 SET status = 'rejected', reviewer_id = $1, review_comment = $2, reviewed_at = now()
		 WHERE id = $3 AND status = 'pending'`, reviewerID, comment, id)
	if err != nil {
		return fmt.Errorf("reject change ticket: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.stateErr(ctx, id)
	}
	return nil
}

// Cancel 申请人在执行前撤销自己的工单：pending / approved → canceled，
// 同事务把子单 pending / approved → canceled。
//
// approved 也允许撤：审批已落库但没执行、或中途停下后面的轮不到时，
// 不让撤的话它会一直挂在列表里。executing 不在此列——语句已经在目标库跑了。
func (s *ChangeTicketStore) Cancel(ctx context.Context, id, userID int64) error {
	_, _, err := s.ticketOrdered(ctx, id, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE change_ticket SET status = 'canceled'
			 WHERE id = $1 AND user_id = $2 AND status IN ('pending', 'approved')`, id, userID)
		if err != nil {
			return fmt.Errorf("cancel change ticket: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return s.stateErr(ctx, id)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE change_ticket_item SET status = 'canceled'
			 WHERE ticket_id = $1 AND status IN ('pending', 'approved')`, id); err != nil {
			return fmt.Errorf("cancel change ticket items: %w", err)
		}
		return nil
	})
	return wrapTicketErr("cancel change ticket", err)
}

// Discard 作废一张「刚建成、还没有任何执行证据」的工单。
//
// 与 Cancel 的分工：Cancel 是**申请人**在界面上撤销自己的单，只认
// pending / approved —— 那是从用户体验出发的口径（执行中的单不该被撤走）。
// Discard 是**平台自己的补偿手段**：建单成功之后才发现必须回滚这次操作
// （目前唯一调用点是跨数据源流转撞上并发，见 httpapi/promote.go），
// 此时新单可能已经被自动执行链路推过了 approved，甚至已经完成 ——
// 用 Cancel 撤必然拿到 ErrTicketState，于是「撤销失败」的残留单留在库里没人知道。
//
// 因此这里不按状态判，只按**证据**判（这是刻意放宽，理由必须成立）：
//
//   - ownerID 必须是建单人：平台只该撤销自己刚替操作人建的那张，不能替别人作废；
//   - 没有任何子单「跑过或正在跑」：一旦有语句真的在目标库执行，这条单就不能作废了——
//     它可能已经改了数据，作废等于把「改过什么」这件事抹掉。
//     **判据必须是 status 而不是 executed_at**：子单停在 executing（占位已写、
//     结果还没落）时 executed_at 仍是空的，只看它会把「正在执行」当成「没执行」，
//     于是作废掉一条正在往生产库写数据的单，紧接着执行线程还会照常写结果。
//     rollback_at 非空也一并拒：回滚失败的子单状态是 rollback_failed，
//     它不在上面的 status 列表里，只靠 executed_at 间接拦截太脆
//     （清一次 executed_at 就失去防线）。这里与 memTickets.Discard 同口径。
//   - 父单不在 rolled_back / rollback_failed：那两种状态说明有人已经在处理它了。
//
// 子单状态统一改成 canceled（条件同样钉住「没跑过也没在跑」），canceled 比留在 pending 更准确，
// 列表与详情也不会再提示「可以执行」。
//
// 命中 0 行返回 ErrTicketState（与其它条件更新同口径），调用方据此知道
// 「这张单已经不能撤了」，必须如实告诉操作人而不是假装成功。
func (s *ChangeTicketStore) Discard(ctx context.Context, id, ownerID int64) error {
	_, _, err := s.ticketOrdered(ctx, id, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE change_ticket SET status = 'canceled'
			 WHERE id = $1
			   AND user_id = $2
			   AND status NOT IN ('rolled_back', 'rollback_failed')
			   AND NOT EXISTS (SELECT 1 FROM change_ticket_item
			                    WHERE ticket_id = $1
			                      AND (executed_at IS NOT NULL
			                           OR rollback_at IS NOT NULL
			                           OR status IN ('executing', 'executed', 'rolled_back')))`, id, ownerID)
		if err != nil {
			return fmt.Errorf("discard change ticket: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return s.stateErr(ctx, id)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE change_ticket_item SET status = 'canceled'
			 WHERE ticket_id = $1
			   AND executed_at IS NULL
			   AND rollback_at IS NULL
			   AND status NOT IN ('executing', 'executed', 'rolled_back')`, id); err != nil {
			return fmt.Errorf("discard change ticket items: %w", err)
		}
		return nil
	})
	return wrapTicketErr("discard change ticket", err)
}

// ---------- 父单：执行 ----------

// resumeNote 是「继续执行」时写进失败子单 exec_error 的提示。
const resumeNote = "[续跑] 这条语句上次没有成功，DBA 已选择继续执行：它会再跑一遍。" +
	"执行之前请先到目标库核实上次的执行结果。"

// BeginTicketExecute 把父单推进到 executing，返回是否抢占成功。
//
// 两种入口共用一个条件：
//   - 首跑：status = 'approved'（审批刚落库，或崩溃后被推回）；
//   - 续跑：status 为 failed / partial_failed，且没有任何子单已回滚（回滚过的
//     工单不能续跑，只能重新提交）、没有子单正在 executing。
//
// 续跑时把 failed 的子单推回 approved：普通的 failed 一定没生效，重跑安全；
// 结果未定（exec_unknown）的重跑是双写，所以 DBA 点「继续执行」前前端会提示先核实。
// 两个 UPDATE 在同一事务、同一把父单锁下完成。
//
// 占位的提交结果可能不确定：此时重新读一次，已经是 executing 就按占到了继续——
// 调用方先持 LockTicket，同一个进程里没有别人能对这张父单占位，executing 只可能是
// 本次写出来的。进程内另有 claimBusy 兜住同进程的并发。
func (s *ChangeTicketStore) BeginTicketExecute(ctx context.Context, id int64) (bool, error) {
	if !s.lockClaim(id) {
		return false, nil
	}
	applied := false
	_, uncertain, err := s.ticketOrdered(ctx, id, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE change_ticket SET status = 'executing'
			 WHERE id = $1 AND (
			       status = 'approved'
			       OR (status IN ('failed', 'partial_failed') AND rollback_by IS NULL
			           AND NOT EXISTS (SELECT 1 FROM change_ticket_item r
			                            WHERE r.ticket_id = change_ticket.id AND r.rollback_at IS NOT NULL)
			           AND NOT EXISTS (SELECT 1 FROM change_ticket_item e
			                            WHERE e.ticket_id = change_ticket.id AND e.status = 'executing')))`, id)
		if err != nil {
			return err
		}
		applied = tag.RowsAffected() > 0
		if !applied {
			return nil
		}
		_, err = tx.Exec(ctx,
			`UPDATE change_ticket_item
			 SET status = 'approved',
			     exec_error = CASE WHEN exec_error = '' THEN $2 ELSE $2 || E'\n' || exec_error END
			 WHERE ticket_id = $1 AND status = 'failed'
			   AND seq >= (SELECT COALESCE(min(f.seq), 0) FROM change_ticket_item f
			                WHERE f.ticket_id = $1 AND f.status <> 'executed')`, id, resumeNote)
		return err
	})
	if err != nil {
		if uncertain {
			if cur, gerr := s.recheck(id); gerr == nil && cur.Status == model.TicketExecuting {
				return true, nil
			}
		}
		s.unlockClaim(id)
		return false, wrapTicketErr("begin ticket execute", err)
	}
	if !applied {
		s.unlockClaim(id)
	}
	return applied, nil
}

// ticketDerivedStatus 按子单重算父单状态（SQL 表达式，引用外层 change_ticket.id）：
//
//	有子单 executing            → executing
//	全部 executed               → executed
//	有已回滚的子单、且没有仍生效的 → rolled_back（执行失败后自动回滚全部撤干净）
//	有未成功的子单、且已有生效的 → partial_failed
//	有未成功的子单、一条没生效   → failed
//
// pending / approved 的子单也算「未成功」：父单进入 executing 之后它们本该被跑到，
// 没跑到一定是前面停了。
//
// rolled_back 这一条只可能由「执行失败后自动回滚」产生（手动整单回滚走
// FinishTicketRollback，不经过这里）：已生效的子单全部撤回后，父单报 failed 会让人
// 以为改动还在库里，报 rolled_back 才是实情。还有 executed 的子单没撤掉时不进这一条，
// 落 partial_failed，手动整单回滚的入口仍然在。
const ticketDerivedStatus = `CASE
	    WHEN EXISTS (SELECT 1 FROM change_ticket_item i WHERE i.ticket_id = change_ticket.id AND i.status = 'executing') THEN 'executing'
	    WHEN NOT EXISTS (SELECT 1 FROM change_ticket_item i WHERE i.ticket_id = change_ticket.id AND i.status <> 'executed') THEN 'executed'
	    WHEN EXISTS (SELECT 1 FROM change_ticket_item i WHERE i.ticket_id = change_ticket.id AND i.status = 'rolled_back')
	         AND NOT EXISTS (SELECT 1 FROM change_ticket_item i WHERE i.ticket_id = change_ticket.id AND i.status = 'executed') THEN 'rolled_back'
	    WHEN EXISTS (SELECT 1 FROM change_ticket_item i WHERE i.ticket_id = change_ticket.id AND i.status = 'executed') THEN 'partial_failed'
	    ELSE 'failed'
	END`

// FinishTicketExecute 执行遍历结束后按子单重算父单状态，并解除 BeginTicketExecute 的占位。
// 只在父单仍是 executing 时写：期间被 RecoverStuck 改过的话以那次为准。
func (s *ChangeTicketStore) FinishTicketExecute(ctx context.Context, id int64) error {
	defer s.unlockClaim(id)
	return persistRetry(ctx, func(ctx context.Context) error {
		tag, err := s.pool.Exec(ctx,
			`UPDATE change_ticket SET status = `+ticketDerivedStatus+` WHERE id = $1 AND status = 'executing'`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return s.stateErr(ctx, id)
		}
		return nil
	})
}

// RefreshStatus 对一张停在 executing 的父单重算状态（子单 recover 后调用）。
// 不改非 executing 的父单，返回是否更新。
func (s *ChangeTicketStore) RefreshStatus(ctx context.Context, id int64) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket SET status = `+ticketDerivedStatus+` WHERE id = $1 AND status = 'executing'`, id)
	if err != nil {
		return false, fmt.Errorf("refresh change ticket status: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ---------- 父单：回滚 ----------

// ticketRollbackClaimable 判断父单当前是否处在「回滚占位已生效」的状态。
// 可回滚：全部 / 部分生效、上次回滚失败（重试）、或 failed 且有结果未定的子单。
func ticketRollbackClaimable(t *model.ChangeTicket) bool {
	switch t.Status {
	case model.TicketExecuted, model.TicketPartialFailed, model.TicketRollbackFailed:
		return true
	case model.TicketFailed:
		for i := range t.Items {
			if t.Items[i].ExecUnknown {
				return true
			}
		}
	}
	return false
}

// BeginTicketRollback 占住整单回滚权，返回是否抢占成功。
//
// 占位标记是 rollback_by，放行条件是 rollback_at IS NULL（首次）或 status = 'rollback_failed'
// （重试：落结果失败时 rollback_at 仍是 NULL，所以它也能再次占位，不会卡死）。
// 子单一级的顺序约束由 BeginItemRollback 负责，这里只管父单。
// 提交结果不确定时复核：错误来自 COMMIT、父单可回滚、rollback_by 是本次操作人，
// 三者缺一都按没占到处理——误判成占到的后果是回滚语句跑了两遍。
func (s *ChangeTicketStore) BeginTicketRollback(ctx context.Context, id, by int64) (bool, error) {
	if !s.lockClaim(id) {
		return false, nil
	}
	applied := false
	_, uncertain, err := s.ticketOrdered(ctx, id, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE change_ticket SET rollback_by = $1
			 WHERE id = $2
			   AND (rollback_at IS NULL OR status = 'rollback_failed')
			   AND (status IN ('executed', 'partial_failed', 'rollback_failed')
			        OR (status = 'failed' AND EXISTS (
			            SELECT 1 FROM change_ticket_item u
			             WHERE u.ticket_id = change_ticket.id AND u.exec_unknown)))`, by, id)
		if err != nil {
			return err
		}
		applied = tag.RowsAffected() > 0
		return nil
	})
	if err != nil {
		if uncertain {
			if cur, gerr := s.recheck(id); gerr == nil && ticketRollbackClaimable(cur) &&
				cur.RollbackBy != nil && *cur.RollbackBy == by {
				return true, nil
			}
		}
		s.unlockClaim(id)
		return false, wrapTicketErr("begin ticket rollback", err)
	}
	if !applied {
		s.unlockClaim(id)
	}
	return applied, nil
}

// FinishTicketRollback 记录整单回滚结果：rollbackErr 为空 → 父单 rolled_back，
// 否则 rollback_failed（rollback_error 写明停在哪），并解除 BeginTicketRollback 的占位。
// 只认本次占位人（rollback_by = by）。
func (s *ChangeTicketStore) FinishTicketRollback(ctx context.Context, id, by int64, affected int64, rollbackErr string) error {
	defer s.unlockClaim(id)
	status := string(model.TicketRolledBack)
	if rollbackErr != "" {
		status = string(model.TicketRollbackFailed)
	}
	return persistRetry(ctx, func(ctx context.Context) error {
		tag, err := s.pool.Exec(ctx,
			`UPDATE change_ticket
			 SET status = $1, rollback_at = now(), rollback_affected_rows = $2, rollback_error = $3
			 WHERE id = $4 AND rollback_by = $5
			   AND (rollback_at IS NULL OR status = 'rollback_failed')
			   AND status IN ('executed', 'partial_failed', 'failed', 'rollback_failed')`,
			status, affected, rollbackErr, id, by)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return s.stateErr(ctx, id)
		}
		return nil
	})
}

// ---------- 父单占位（claimBusy）与运行期互斥（runBusy） ----------

func (s *ChangeTicketStore) lockClaim(id int64) bool {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	if _, busy := s.claimBusy[id]; busy {
		return false
	}
	s.claimBusy[id] = struct{}{}
	return true
}

func (s *ChangeTicketStore) unlockClaim(id int64) {
	s.claimMu.Lock()
	delete(s.claimBusy, id)
	s.claimMu.Unlock()
}

// LockTicket 标记「这张工单有语句正在目标库上执行 / 回滚」，返回是否占成功。
// UnlockTicket 解除占位。
//
// 占位 UPDATE 里的顺序约束只看得到已落库的状态，管不到语句执行期：
// A 正在回滚第 1 条（第 2 条已撤回）时，B 对第 2 条点「继续执行」会看到第 2 条
// 不是 executed 而放行——改动又叠了回去。所以 handler 在整个执行 / 回滚期
// 按工单占位，执行与回滚共用同一把。
// 进程内锁，依赖单实例部署（与 RecoverStuck 同一个前提）。
func (s *ChangeTicketStore) LockTicket(id int64) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if _, busy := s.runBusy[id]; busy {
		return false
	}
	s.runBusy[id] = struct{}{}
	return true
}

// UnlockTicket 解除 LockTicket 的占位。
func (s *ChangeTicketStore) UnlockTicket(id int64) {
	s.runMu.Lock()
	delete(s.runBusy, id)
	s.runMu.Unlock()
}

// ---------- 子单：执行 ----------

// BeginItemExecute 把子单从 approved 推进到 executing，返回是否抢占成功。
//
// 这是防并发双执行的关键：两个请求同时执行同一条语句，只有一次 UPDATE 能匹配到
// status='approved'。同一条 UPDATE 还顺带校验顺序：同一工单里若有序号更小、且尚未
// 执行成功的子单（待审批 / 失败 / 已回滚），本条不能执行。顺序检查与占状态在同一条
// UPDATE 里完成，且先在事务里取父单咨询锁（见 itemOrdered）：READ COMMITTED 下
// 子查询读到的是语句开始时的快照，不加锁的话并发占位可能看到过期的前序状态。
//
// 只认 approved、不认 executing：进程若在执行途中崩溃，子单会停在 executing，
// 由 RecoverItem / 启动时的 RecoverStuck 推回 approved，运行期不自动重试——
// 同一条语句被执行两次的后果远比「需要重启才能重试」严重。
//
// 进程内还按子单 id 占位（execBusy，FinishItemExecute 解除），有两个用途：
//   - COMMIT 阶段报错时提交结果可能不确定。这时重新读一次，已经是 executing
//     就按占到了继续——否则这条子单会卡在 executing 直到有人 recover。
//     能这么判断是因为 executing 只可能是占位 UPDATE 写出来的，且 execBusy 保证了
//     同一进程里没有别人在占这条；
//   - 两个请求同时执行同一条子单时，后到的在占位前就被挡住。
func (s *ChangeTicketStore) BeginItemExecute(ctx context.Context, id int64) (bool, error) {
	if !s.lockExec(id) {
		return false, nil
	}
	applied := false
	ran, uncertain, err := s.itemOrdered(ctx, id, func(tx pgx.Tx, _ int64) error {
		tag, err := tx.Exec(ctx,
			`UPDATE change_ticket_item SET status = 'executing'
			 WHERE id = $1 AND status = 'approved'
			   AND NOT EXISTS (
			       SELECT 1 FROM change_ticket_item p
			        WHERE p.ticket_id = change_ticket_item.ticket_id
			          AND p.seq < change_ticket_item.seq
			          AND p.status <> 'executed')`, id)
		if err != nil {
			return err
		}
		applied = tag.RowsAffected() > 0
		return nil
	})
	if err != nil {
		// 只有 COMMIT 阶段的错误才可能「已生效」；提交前出错的占位一定没生效，直接放锁。
		if uncertain {
			rctx, rcancel := context.WithTimeout(context.Background(), recheckTimeout)
			var st model.ChangeTicketStatus
			if qerr := s.pool.QueryRow(rctx, `SELECT status FROM change_ticket_item WHERE id = $1`, id).Scan(&st); qerr == nil && st == model.TicketExecuting {
				rcancel()
				return true, nil
			}
			rcancel()
		}
		s.unlockExec(id)
		return false, wrapTicketErr("begin item execute", err)
	}
	if !ran || !applied {
		s.unlockExec(id)
		return false, nil
	}
	return true, nil
}

// lockExec 标记一条子单正在执行；已在执行中则返回 false。
func (s *ChangeTicketStore) lockExec(id int64) bool {
	s.execMu.Lock()
	defer s.execMu.Unlock()
	if _, busy := s.execBusy[id]; busy {
		return false
	}
	s.execBusy[id] = struct{}{}
	return true
}

// unlockExec 解除执行占位。FinishItemExecute 一定会调它；BeginItemExecute 没占到时也会调。
func (s *ChangeTicketStore) unlockExec(id int64) {
	s.execMu.Lock()
	delete(s.execBusy, id)
	s.execMu.Unlock()
}

// FinishItemExecute 记录子单执行结果：executing → executed / failed。
//
// unknown 表示没拿到目标库的结果（超时 / 取消）：状态仍是 failed，但打上 exec_unknown，
// 让这条子单可以被回滚（见 BeginItemRollback）。与状态写在同一条 UPDATE 里，
// 不会出现「标了 failed 却没打标」的中间态。
func (s *ChangeTicketStore) FinishItemExecute(ctx context.Context, id int64, affected int64, elapsedMs int64, execErr string, unknown bool) error {
	defer s.unlockExec(id)
	status := string(model.TicketExecuted)
	if execErr != "" {
		status = string(model.TicketFailed)
	} else if unknown {
		// 没有报错却说结果未定，不成立；以报错文本为准。
		unknown = false
	}
	return persistRetry(ctx, func(ctx context.Context) error {
		tag, err := s.pool.Exec(ctx,
			`UPDATE change_ticket_item
			 SET status = $1, executed_at = now(), exec_elapsed_ms = $2, affected_rows = $3, exec_error = $4,
			     exec_unknown = $5
			 WHERE id = $6 AND status = 'executing'`,
			status, elapsedMs, affected, execErr, unknown, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return s.stateErrItem(ctx, id)
		}
		return nil
	})
}

// persistRetry 把落结果再试一次。
//
// 语句已经在目标库跑过，落结果是这条路径上唯一还能挽回的一步：记不上时子单停在
// executing / 已占位，直到有人 RecoverItem 或重启才动得了。所以存储层故障（连接抖动、
// 池里一时取不到连接）值得用全新的 Background ctx 再试一次——原 ctx 很可能已经
// 在等第一条语句时到期，拿它重试必然在触库前就失败。
// 不重试的情况：已经成功；请求被取消（调用方不想要结果了）；状态不符 / 工单不存在
// （重试也是同样的结果）。重试仍在进程内占位（execBusy / rollbackBusy / claimBusy）的保护之下，
// 两次尝试之间不会被别人插进来占位。
func persistRetry(ctx context.Context, fn func(ctx context.Context) error) error {
	err := fn(ctx)
	if err == nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, ErrTicketState) || errors.Is(err, ErrTicketNotFound) {
		return err
	}
	rctx, rcancel := context.WithTimeout(context.Background(), changePersistRetryTimeout)
	defer rcancel()
	rerr := fn(rctx)
	if rerr == nil {
		return nil
	}
	// 重试走到「状态不符 / 工单不存在」时，那才是真实结论：状态在这 15 秒里被别人改了
	// （RecoverItem、RecoverStuck、人工改库）。回第一次的存储错误会把原因说错。
	if errors.Is(rerr, ErrTicketState) || errors.Is(rerr, ErrTicketNotFound) {
		return rerr
	}
	return fmt.Errorf("finish (retried): %w", err)
}

// changePersistRetryTimeout 是落结果重试一次的预算。
const changePersistRetryTimeout = 15 * time.Second

// ---------- 子单：回滚 ----------

// BeginItemRollback 占住子单回滚权，返回是否抢占成功。
//
// 首次回滚：仅 executed、从未回滚过的子单；此外 rollback_failed 可重试，
// failed 且 exec_unknown（结果未定，可能已生效）同样放行。用 rollback_at IS NULL
// 作为占位标记而不是新增一个状态——回滚是同步执行的，不存在「回滚中」需要展示的阶段；
// 两个 DBA 同时点回滚，只有一个能占到。
//
// 占位看 rollback_at 而不是 rollback_by：BeginItemRollback 先写 rollback_by，随后
// 若 FinishItemRollback 落库失败，rollback_at 仍是 NULL，这条还能再次占位重试；
// 用 rollback_by IS NULL 的话它会永久停在 executed 且再也回滚不了。
// 副作用是回滚语句可能已在目标库生效、只是结果没记上，重试会再跑一次——
// 与执行路径里 RecoverStuck 推回 approved 后由 DBA 决定是否重试是同一个口径。
//
// 回滚失败（rollback_failed）可以重试：失败通常是因为后序的改动还在（引用了本条
// 建的表 / 插的数据），逆序回滚到它时再跑一次就能过。不给重试入口的话，
// 这种子单只能直接改库。
//
// 重试没有数据库层面的占位（rollback_by / rollback_at 在首次回滚时就已经写上了，
// 也没有「回滚中」状态），所以用进程内的 rollbackBusy 兜住并发：同一个进程里
// 两个 DBA 同时重试同一张，只有一个能进。进程崩溃时锁随进程消失，不会有残留——
// 这与 RecoverStuck 依赖的「单实例部署」是同一个前提。
//
// 同样顺带校验顺序：同一工单里若有序号更大、且**可能仍生效**的子单
// （executing / executed / rollback_failed / 结果未定的 failed），本条不能回滚——
// 先撤前一条会留下「后面的改动建立在不存在的数据上」的半截状态。整单回滚必须逆序
// （handler.runTicket），不要改成先查再改。
//
// 执行结果未定的 failed（exec_unknown，见迁移 0013）同样放行：语句可能已经在目标库生效，
// 不给回滚入口的话，DBA 只能重新提交——那是双写。普通的 failed（语法错、约束冲突）
// 一定没生效，仍然不许回滚。
func (s *ChangeTicketStore) BeginItemRollback(ctx context.Context, id, by int64) (bool, error) {
	if !s.lockRollback(id) {
		return false, nil
	}
	applied := false
	ran, uncertain, err := s.itemOrdered(ctx, id, func(tx pgx.Tx, _ int64) error {
		tag, err := tx.Exec(ctx,
			`UPDATE change_ticket_item SET rollback_by = $1
			 WHERE id = $2
			   AND ((status = 'executed' AND rollback_at IS NULL) OR status = 'rollback_failed'
			        OR (status = 'failed' AND exec_unknown))
			   AND NOT EXISTS (
			       SELECT 1 FROM change_ticket_item n
			        WHERE n.ticket_id = change_ticket_item.ticket_id
			          AND n.seq > change_ticket_item.seq
			          AND (n.status IN ('executing', 'executed', 'rollback_failed')
			               OR (n.status = 'failed' AND n.exec_unknown)))`, by, id)
		if err != nil {
			return err
		}
		applied = tag.RowsAffected() > 0
		return nil
	})
	if err != nil {
		// 占位的提交结果不确定（见 BeginItemExecute）。回滚占位不改变 status，光看状态分不出
		// 「占位前」和「占位后」——所以必须同时满足：错误来自 COMMIT 阶段、子单可回滚、
		// rollback_by 是本次操作人（占位 UPDATE 写的就是它）。少任何一条都按没占到处理：
		// 误判成占到的后果是回滚语句跑了两遍。
		if uncertain {
			if cur, gerr := s.recheckItem(id); gerr == nil && itemRollbackClaimable(cur) &&
				cur.RollbackBy != nil && *cur.RollbackBy == by {
				return true, nil
			}
		}
		s.unlockRollback(id)
		return false, wrapTicketErr("begin item rollback", err)
	}
	if !ran || !applied {
		s.unlockRollback(id)
		return false, nil
	}
	return true, nil
}

// itemRollbackClaimable 判断子单当前是否处在「回滚占位已生效」的状态。
func itemRollbackClaimable(it *model.ChangeTicketItem) bool {
	switch it.Status {
	case model.TicketRollbackFailed:
		return true
	case model.TicketFailed:
		return it.ExecUnknown
	case model.TicketExecuted:
		return it.RollbackAt == nil
	}
	return false
}

// recheckItem 用独立预算读一条子单（复核占位用）。
func (s *ChangeTicketStore) recheckItem(id int64) (*model.ChangeTicketItem, error) {
	rctx, cancel := context.WithTimeout(context.Background(), recheckTimeout)
	defer cancel()
	return scanChangeTicketItem(s.pool.QueryRow(rctx, changeTicketItemSelect+" WHERE i.id = $1", id))
}

// lockRollback 标记一条子单正在回滚；已在回滚中则返回 false。
func (s *ChangeTicketStore) lockRollback(id int64) bool {
	s.rollbackMu.Lock()
	defer s.rollbackMu.Unlock()
	if _, busy := s.rollbackBusy[id]; busy {
		return false
	}
	s.rollbackBusy[id] = struct{}{}
	return true
}

// unlockRollback 解除回滚占位。FinishItemRollback 一定会调它。
func (s *ChangeTicketStore) unlockRollback(id int64) {
	s.rollbackMu.Lock()
	delete(s.rollbackBusy, id)
	s.rollbackMu.Unlock()
}

// FinishItemRollback 记录子单回滚结果：executed / rollback_failed / 结果未定的 failed
// → rolled_back / rollback_failed，并解除 BeginItemRollback 的占位。
//
// 条件里用 status 而不是 rollback_at IS NULL：重试时 rollback_at 已经有值
// （记录的是上次失败的时间），要允许覆盖。
// 同时要求 rollback_by = 本次操作人：占位复核（BeginItemRollback）在提交结果不确定时
// 就是靠这一列判断「占位是不是我的」，落结果时同样只认自己的占位——
// 否则别人（或 SkipItemRollback）改过的行会被我这次的结果覆盖，审计里的操作人对不上。
func (s *ChangeTicketStore) FinishItemRollback(ctx context.Context, id, by int64, affected int64, rollbackErr string) error {
	defer s.unlockRollback(id)
	status := string(model.TicketRolledBack)
	if rollbackErr != "" {
		status = string(model.TicketRollbackFailed)
	}
	return persistRetry(ctx, func(ctx context.Context) error {
		tag, err := s.pool.Exec(ctx,
			`UPDATE change_ticket_item
			 SET status = $1, rollback_at = now(), rollback_affected_rows = $2, rollback_error = $3
			 WHERE id = $4 AND rollback_by = $5
			   AND (status IN ('executed', 'rollback_failed') OR (status = 'failed' AND exec_unknown))`,
			status, affected, rollbackErr, id, by)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return s.stateErrItem(ctx, id)
		}
		return nil
	})
}

// ---------- 子单：运行期出口 ----------

// recoveredNote 是 RecoverItem / RecoverStuck 写进 exec_error 的提示（见函数注释）。
const recoveredNote = "[结果未定] 上次执行途中服务重启或结果没记上，这条语句可能已经在目标库生效，只是结果没有记上。" +
	"执行之前请先到目标库核实；重新执行会让语句再跑一遍。"

// RecoverItem 把**一条**停在 executing 的子单推回 approved，是 RecoverStuck 的运行期出口。
//
// 停在 executing 的运行期成因只有一个：语句跑完了，FinishItemExecute 连重试都没能落库
// （见 persistRetry）。此前只能等重启，这期间执行、回滚、整单操作全部停在它这里，
// 而提示只会说「正在执行中」。单实例部署 + 本进程没有它的占位（execBusy），
// 就能确定没有人在执行它——FinishItemExecute 返回时占位一定已经解除。
// 与 RecoverStuck 一样在 exec_error 里留言：语句其实已经生效的子单，推回后和
// 「一条都没跑」的长得一样。**追加**而不是覆盖：这个字段里可能还有上一次执行的报错，
// 抹掉它等于把「这条可能已经生效过」的线索一起抹掉。
// 父单停在 executing 且已无 executing 子单时顺手重算：DBA 不用再点一次什么。
// 返回 false 表示子单不在 executing，或本进程正有人在执行它。
//
// 用 lockExec 而不是只读一下 execBusy：检查与写库必须原子，否则刚检查完
// 别人就可能占位并把状态推进到 executing，这一条 UPDATE 会把正在执行的行改回
// approved（那时 FinishItemExecute 必然落 0 行，语句跑了却没结果）。
func (s *ChangeTicketStore) RecoverItem(ctx context.Context, id int64) (bool, error) {
	if !s.lockExec(id) {
		return false, nil
	}
	defer s.unlockExec(id)
	applied := false
	ran, uncertain, err := s.itemOrdered(ctx, id, func(tx pgx.Tx, ticketID int64) error {
		tag, err := tx.Exec(ctx,
			`UPDATE change_ticket_item
			 SET status = 'approved',
			     exec_error = CASE WHEN exec_error = '' THEN $1 ELSE $1 || E'\n' || exec_error END
			 WHERE id = $2 AND status = 'executing'`, recoveredNote, id)
		if err != nil {
			return err
		}
		applied = tag.RowsAffected() > 0
		if !applied {
			return nil
		}
		_, err = tx.Exec(ctx,
			`UPDATE change_ticket SET status = `+ticketDerivedStatus+` WHERE id = $1 AND status = 'executing'`, ticketID)
		return err
	})
	if err != nil {
		// 提交结果不确定时复核：已经是 approved 说明这次写进去了，照实回 true。
		if uncertain {
			if cur, gerr := s.recheckItem(id); gerr == nil && cur.Status == model.TicketApproved {
				return true, nil
			}
		}
		return false, wrapTicketErr("recover change ticket item", err)
	}
	return ran && applied, nil
}

// skipRollbackNote 是 SkipItemRollback 写进 rollback_error 的说明。
const skipRollbackNote = "[无需回滚] DBA 已到目标库核实：前向语句没有生效，没有需要撤回的改动。"

// SkipItemRollback 由 DBA 把一条「前向结果未定」的子单直接标成 rolled_back：
// 到目标库核实过，前向语句其实没有生效，回滚语句自然也跑不通。
//
// 只认 failed / rollback_failed 且 exec_unknown 的子单——这两类的共同点是前向语句
// **可能**生效，所以才会进回滚流程；核实没生效之后，它们在工单里卡住的是逆序回滚
// （后序检查把它们当成「可能仍生效」）。标成 rolled_back 之后，前序的子单才能回滚。
// 不碰目标库，所以没有顺序约束。但它改变的是**别人顺序判断的输入**：handler 因此在
// 工单锁（LockTicket）保护下调用它，与其它的整单回滚互斥。
// 普通的 executed 不在此列：那一定是生效了的，要撤只能真的跑回滚语句。
func (s *ChangeTicketStore) SkipItemRollback(ctx context.Context, id, by int64, note string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket_item
		 SET status = 'rolled_back', rollback_at = now(), rollback_by = $1, rollback_affected_rows = 0,
		     rollback_error = $2
		 WHERE id = $3 AND exec_unknown AND status IN ('failed', 'rollback_failed')`,
		by, skipRollbackNote+" "+note, id)
	if err != nil {
		return fmt.Errorf("skip item rollback: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.stateErrItem(ctx, id)
	}
	return nil
}

// UpdateItemRollback 执行成功后补齐子单的回滚语句、快照与「没有回滚」的原因。
//
// 为什么执行后还要写一次：INSERT 的主键由数据库生成，只有执行后才知道
// （MySQL 会话变量 / MongoDB 自带的 _id），提交时生成不了。补写只允许在
// executed 状态下进行——失败 / 未执行的子单写它没有意义。
//
// rollbackSQL / warning 为空表示「这次没有新内容」，保留子单上原有的；
// 两者都为空时调用方不该调到这里（runItem 已经判过）。
func (s *ChangeTicketStore) UpdateItemRollback(ctx context.Context, id int64, rollbackSQL string, source string, warning string, snap []byte) error {
	var raw any
	if len(snap) > 0 {
		raw = snap
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket_item
		 SET rollback_sql = CASE WHEN $1 = '' THEN rollback_sql ELSE $1 END,
		     rollback_source = $2,
		     rollback_warning = CASE WHEN $5 = '' THEN rollback_warning ELSE $5 END,
		     snapshot = COALESCE($3, snapshot)
		 WHERE id = $4 AND status = 'executed'`,
		rollbackSQL, rollbackSourceOrDefault(source), raw, id, warning)
	if err != nil {
		return fmt.Errorf("update item rollback: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.stateErrItem(ctx, id)
	}
	return nil
}

// RecoverStuck 把停留在 executing 的子单与父单复位。
//
// 只在**启动时**调用：单实例部署下，进程起来了就意味着上一个进程已经不在，
// 不可能还有人在执行这些语句。运行期不能调——那会把正在执行的子单
// 重新标成可执行，造成同一条语句跑两遍。
//
// 子单推回 approved 而不是直接标 failed：语句可能一条都没有执行就崩了，
// 也可能（MySQL 的 DDL 隐式提交）执行了一半，后端无法分辨，
// 交给 DBA 看着工单决定要不要重试。
// 父单按子单重算：可能落 executed / partial_failed / failed，之后由 DBA 决定「继续执行」。
// 返回复位的子单数。
func (s *ChangeTicketStore) RecoverStuck(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket_item
		 SET status = 'approved',
		     exec_error = CASE WHEN exec_error = '' THEN $1 ELSE $1 || E'\n' || exec_error END
		 WHERE status = 'executing'`, recoveredNote)
	if err != nil {
		return 0, fmt.Errorf("recover stuck change ticket items: %w", err)
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE change_ticket SET status = `+ticketDerivedStatus+` WHERE status = 'executing'`); err != nil {
		return 0, fmt.Errorf("recover stuck change tickets: %w", err)
	}
	return tag.RowsAffected(), nil
}

// stateErr 区分「不存在」与「状态不对」：条件更新 0 行时两者都表现为 0，
// 但 handler 要回 404 还是 409 取决于到底是哪一种。
func (s *ChangeTicketStore) stateErr(ctx context.Context, id int64) error {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT true FROM change_ticket WHERE id = $1`, id).Scan(&exists); err != nil {
		if err == pgx.ErrNoRows {
			return ErrTicketNotFound
		}
		return fmt.Errorf("query change ticket: %w", err)
	}
	return ErrTicketState
}

// stateErrItem 是子单版的 stateErr。
func (s *ChangeTicketStore) stateErrItem(ctx context.Context, id int64) error {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT true FROM change_ticket_item WHERE id = $1`, id).Scan(&exists); err != nil {
		if err == pgx.ErrNoRows {
			return ErrTicketNotFound
		}
		return fmt.Errorf("query change ticket item: %w", err)
	}
	return ErrTicketState
}

// CreatePromotion 写入一条跨数据源流转（旧名「跨环境流转」）记录，并回填 p.ID。
//
// source_ticket_id / target_ticket_id 上各有 UNIQUE：前者是「一张单只能流转一次」
// 的最终防线（先查再插有竞态窗口），后者防止同一张新单被两条记录指向。
// 冲突统一翻译成 ErrTicketPromoted，**不把数据库原文透出去**——
// 那是唯一约束的名字，用户在界面上看不懂。
func (s *ChangeTicketStore) CreatePromotion(ctx context.Context, p *model.ChangeTicketPromotion) error {
	err := s.pool.QueryRow(ctx,
		`INSERT INTO change_ticket_promotion
			(source_ticket_id, target_ticket_id, from_env_id, to_env_id,
			 from_env_name, to_env_name, promoted_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		p.SourceTicketID, p.TargetTicketID, p.FromEnvID, p.ToEnvID,
		p.FromEnvName, p.ToEnvName, p.PromotedBy,
	).Scan(&p.ID)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrTicketPromoted
		}
		return fmt.Errorf("insert change ticket promotion: %w", err)
	}
	return nil
}

// GetPromotionBySource 查一张工单的流转记录。没有记录时返回 (nil, nil)。
//
// 用「nil, nil 表示不存在」而不是一个 ErrNotFound 哨兵：调用方只有一处
// （promoteTicket 的前置检查），它要把「没有记录」当正常分支处理。
// 若返回哨兵，每个调用点都得写一次 errors.Is，反而容易漏。
func (s *ChangeTicketStore) GetPromotionBySource(ctx context.Context, sourceTicketID int64) (*model.ChangeTicketPromotion, error) {
	var p model.ChangeTicketPromotion
	err := s.pool.QueryRow(ctx,
		`SELECT p.id, p.source_ticket_id, p.target_ticket_id, p.from_env_id, p.to_env_id,
		        p.from_env_name, p.to_env_name, p.promoted_by, COALESCE(u.username, ''), p.created_at
		   FROM change_ticket_promotion p
		   LEFT JOIN app_user u ON u.id = p.promoted_by
		  WHERE p.source_ticket_id = $1`, sourceTicketID,
	).Scan(&p.ID, &p.SourceTicketID, &p.TargetTicketID, &p.FromEnvID, &p.ToEnvID,
		&p.FromEnvName, &p.ToEnvName, &p.PromotedBy, &p.PromotedByName, &p.CreatedAt)
	if err != nil {
		if isNoRows(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("query change ticket promotion: %w", err)
	}
	return &p, nil
}

// fillPromotedTo 给一批工单填上 promoted_to_ticket_id（一次查询，不做 N+1）。
//
// List 与 Get 都要调它：只填 List 的话，详情弹窗里已流转的工单还显示
// 「流转」按钮，点下去才吃 409——而那时人已经在弹窗里填完表单了。
func (s *ChangeTicketStore) fillPromotedTo(ctx context.Context, tickets []model.ChangeTicket) error {
	if len(tickets) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(tickets))
	for _, t := range tickets {
		ids = append(ids, t.ID)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT source_ticket_id, target_ticket_id
		   FROM change_ticket_promotion WHERE source_ticket_id = ANY($1)`, ids)
	if err != nil {
		return fmt.Errorf("query promotions: %w", err)
	}
	defer rows.Close()
	m := map[int64]int64{}
	for rows.Next() {
		var src, dst int64
		if err := rows.Scan(&src, &dst); err != nil {
			return fmt.Errorf("scan promotion: %w", err)
		}
		m[src] = dst
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range tickets {
		if dst, ok := m[tickets[i].ID]; ok {
			d := dst
			tickets[i].PromotedToTicketID = &d
		}
	}
	return nil
}
