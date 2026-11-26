package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
)

type ChangeTicketStore struct {
	pool *pgxpool.Pool
	// rollbackMu 保护 rollbackBusy：正在回滚的工单 id 集合（见 BeginRollback）。
	rollbackMu   sync.Mutex
	rollbackBusy map[int64]struct{}
	// execMu 保护 execBusy：正在执行的工单 id 集合（见 BeginExecute）。
	execMu   sync.Mutex
	execBusy map[int64]struct{}
	// batchMu 保护 batchBusy：正在执行 / 回滚语句的批次 ID 集合（见 LockBatch）。
	batchMu   sync.Mutex
	batchBusy map[string]struct{}
}

func NewChangeTicketStore(pool *pgxpool.Pool) *ChangeTicketStore {
	return &ChangeTicketStore{
		pool:         pool,
		rollbackBusy: map[int64]struct{}{},
		execBusy:     map[int64]struct{}{},
		batchBusy:    map[string]struct{}{},
	}
}

// Create 插入单张工单，状态默认 pending。等价于只有一个元素的批次。
func (s *ChangeTicketStore) Create(ctx context.Context, t *model.ChangeTicket) (int64, error) {
	ids, _, err := s.CreateBatch(ctx, []model.ChangeTicket{*t})
	if err != nil {
		return 0, err
	}
	return ids[0], nil
}

// CreateBatch 在一个事务里创建一批工单，按切片顺序赋予 seq（从 1 起）。
//
// 返回每张工单的 id（与入参顺序一致）以及批次 ID：多张时生成 batch_id，
// 单张时为空串。handler 要把 batch_id 回给前端做「同批」展示，
// 所以不能只在 store 内部生成后藏起来。
// 必须是事务：拆成 N 张要么全部建出来，要么一张都不建——只建出一半，
// 用户会以为提交成功，而审批人看到的批次缺了后半段。
func (s *ChangeTicketStore) CreateBatch(ctx context.Context, list []model.ChangeTicket) ([]int64, string, error) {
	if len(list) == 0 {
		return nil, "", fmt.Errorf("empty batch")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	batchID := ""
	if len(list) > 1 {
		batchID, err = newBatchID()
		if err != nil {
			return nil, "", fmt.Errorf("gen batch id: %w", err)
		}
	}

	ids := make([]int64, 0, len(list))
	for i := range list {
		t := list[i]
		var id int64
		// snapshot 为空时写 NULL 而不是空 bytea：JSONB 列不接受零长输入
		var snap any
		if len(t.Snapshot) > 0 {
			snap = []byte(t.Snapshot)
		}
		err = tx.QueryRow(ctx,
			`INSERT INTO change_ticket
				(user_id, datasource_id, database, batch_id, seq, title, reason, sql_text, rollback_sql,
				 rollback_source, snapshot, status)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'pending') RETURNING id`,
			t.UserID, t.DatasourceID, t.Database, batchID, i+1,
			t.Title, t.Reason, t.SQLText, t.RollbackSQL, rollbackSourceOrDefault(t.RollbackSource), snap,
		).Scan(&id)
		if err != nil {
			return nil, "", fmt.Errorf("insert change ticket: %w", err)
		}
		ids = append(ids, id)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, "", fmt.Errorf("commit: %w", err)
	}
	return ids, batchID, nil
}

// newBatchID 生成批次 ID：8 字节随机数的十六进制，前缀 b 便于肉眼识别。
func newBatchID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "b" + hex.EncodeToString(b[:]), nil
}

// changeTicketSelect 是工单的统一查询列。数值列用 COALESCE 兜成 0：
// 执行 / 回滚之前它们是 NULL，而模型里是 int64（前端把 0 行当正常值展示，
// 是否执行过由 status 与 executed_at 表达），扫描 NULL 会直接报错。
const changeTicketSelect = `
	SELECT t.id, t.user_id, u.username, t.datasource_id, d.name, t.database,
	       t.batch_id, t.seq, t.title, t.reason, t.sql_text, t.rollback_sql,
	       t.rollback_source, COALESCE(t.snapshot::text, ''), t.status,
	       t.reviewer_id, t.review_comment, t.reviewed_at,
	       t.executed_at, COALESCE(t.exec_elapsed_ms, 0), COALESCE(t.affected_rows, 0), t.exec_error, COALESCE(t.exec_unknown, false),
	       t.rollback_at, t.rollback_by, COALESCE(t.rollback_affected_rows, 0), t.rollback_error,
	       t.created_at
	FROM change_ticket t
	JOIN app_user u ON u.id = t.user_id
	JOIN datasource d ON d.id = t.datasource_id`

func scanChangeTicket(row interface {
	Scan(dest ...any) error
}) (*model.ChangeTicket, error) {
	var t model.ChangeTicket
	var snapshot string
	err := row.Scan(
		&t.ID, &t.UserID, &t.Username, &t.DatasourceID, &t.DatasourceName, &t.Database,
		&t.BatchID, &t.Seq, &t.Title, &t.Reason, &t.SQLText, &t.RollbackSQL,
		&t.RollbackSource, &snapshot, &t.Status,
		&t.ReviewerID, &t.ReviewComment, &t.ReviewedAt,
		&t.ExecutedAt, &t.ExecElapsedMs, &t.AffectedRows, &t.ExecError, &t.ExecUnknown,
		&t.RollbackAt, &t.RollbackBy, &t.RollbackAffectedRows, &t.RollbackError,
		&t.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if snapshot != "" {
		t.Snapshot = []byte(snapshot)
	}
	return &t, nil
}

// rollbackSourceOrDefault 给空值兜默认值：老调用方（测试替身、早期前端）不带这个字段。
func rollbackSourceOrDefault(src string) string {
	switch src {
	case model.RollbackAuto, model.RollbackManual, model.RollbackNone:
		return src
	}
	return model.RollbackManual
}

// UpdateRollback 执行成功后补齐回滚语句与快照。
//
// 为什么执行后还要写一次：INSERT 的主键由数据库生成，只有执行后才知道
// （MySQL 会话变量 / MongoDB 自带的 _id），提交时生成不了。补写只允许在
// executed 状态下进行——失败 / 未执行的工单写它没有意义。
func (s *ChangeTicketStore) UpdateRollback(ctx context.Context, id int64, rollbackSQL string, source string, snap []byte) error {
	var raw any
	if len(snap) > 0 {
		raw = snap
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket
		 SET rollback_sql = CASE WHEN $1 = '' THEN rollback_sql ELSE $1 END,
		     rollback_source = $2,
		     snapshot = COALESCE($3, snapshot)
		 WHERE id = $4 AND status = 'executed'`,
		rollbackSQL, rollbackSourceOrDefault(source), raw, id)
	if err != nil {
		return fmt.Errorf("update rollback: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.stateErr(ctx, id)
	}
	return nil
}

func (s *ChangeTicketStore) Get(ctx context.Context, id int64) (*model.ChangeTicket, error) {
	t, err := scanChangeTicket(s.pool.QueryRow(ctx, changeTicketSelect+" WHERE t.id = $1", id))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, ErrTicketNotFound
		}
		return nil, fmt.Errorf("query change ticket: %w", err)
	}
	return t, nil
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
	return out, rows.Err()
}

// ListByStatus 按状态列出工单（审批队列）。status 为空表示全部。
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

// ListByBatch 按执行顺序列出一个批次的全部工单。
func (s *ChangeTicketStore) ListByBatch(ctx context.Context, batchID string) ([]model.ChangeTicket, error) {
	if batchID == "" {
		return nil, fmt.Errorf("batch id is required")
	}
	rows, err := s.pool.Query(ctx,
		changeTicketSelect+` WHERE t.batch_id = $1 ORDER BY t.seq, t.id`, batchID)
	if err != nil {
		return nil, fmt.Errorf("list change tickets by batch: %w", err)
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
	return out, rows.Err()
}

// Approve 审批通过：pending → approved。条件更新保证并发审批只有一次生效。
func (s *ChangeTicketStore) Approve(ctx context.Context, id, reviewerID int64, comment string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket
		 SET status = 'approved', reviewer_id = $1, review_comment = $2, reviewed_at = now()
		 WHERE id = $3 AND status = 'pending'`,
		reviewerID, comment, id)
	if err != nil {
		return fmt.Errorf("approve change ticket: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.stateErr(ctx, id)
	}
	return nil
}

// Reject 驳回工单：pending → rejected。
func (s *ChangeTicketStore) Reject(ctx context.Context, id, reviewerID int64, comment string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket
		 SET status = 'rejected', reviewer_id = $1, review_comment = $2, reviewed_at = now()
		 WHERE id = $3 AND status = 'pending'`,
		reviewerID, comment, id)
	if err != nil {
		return fmt.Errorf("reject change ticket: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.stateErr(ctx, id)
	}
	return nil
}

// Cancel 申请人在执行前撤销：pending / approved → canceled。只能撤自己的。
//
// approved 也允许撤：批次里前一张失败后，后面已通过的单子永远轮不到执行
// （BeginExecute 的顺序约束），不让撤的话它们会一直挂在列表里。
// executing 不在此列——语句已经在目标库跑了，撤回没有意义。
func (s *ChangeTicketStore) Cancel(ctx context.Context, id, userID int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket SET status = 'canceled'
		 WHERE id = $1 AND user_id = $2 AND status IN ('pending', 'approved')`,
		id, userID)
	if err != nil {
		return fmt.Errorf("cancel change ticket: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.stateErr(ctx, id)
	}
	return nil
}

// BeginExecute 把工单从 approved 推进到 executing，返回是否抢占成功。
//
// 这是防并发双执行的关键：两个 DBA 同时点「执行」（或自动执行与手动执行撞上），
// 只有一次 UPDATE 能匹配到 status='approved'，另一个拿到 false 后什么都不做。
// 同一条 UPDATE 还顺带校验批次顺序：同批次里若有序号更小、且尚未执行成功的
// 工单（待审批 / 失败 / 已回滚），本张不能执行。顺序检查与占状态在同一条
// UPDATE 里完成，且批次工单会先在事务里取该批次的咨询锁（见 execOrdered）：
// READ COMMITTED 下子查询读到的是语句开始时的快照，不加锁的话两个人同时
// 执行第 1、2 张时第 2 张可能看到「第 1 张还在 executing」之前的快照。
//
// 只认 approved、不认 executing：进程若在执行途中崩溃，工单会停在 executing，
// 由启动时的 RecoverStuck 推回 approved，运行期不自动重试——
// 同一条语句被执行两次的后果远比「需要重启才能重试」严重。
//
// 单张工单（batch_id 为空）不取咨询锁、也在 SQL 里短路掉子查询：它们占绝大多数，
// 没必要每张都扫一遍批次索引。
//
// 进程内还按工单 id 占位（execBusy，FinishExecute 解除），有两个用途：
//   - COMMIT 阶段报错时提交结果可能不确定（连接在 COMMIT 生效之后断开）。这时
//     重新读一次，已经是 executing 就按占到了继续——否则这张工单会卡在 executing
//     直到重启 RecoverStuck。能这么判断是因为 executing 只可能是占位 UPDATE 写出来的，
//     且 execBusy 保证了同一进程里没有别人在占这张；与 rollbackBusy 一样依赖单实例部署。
//   - 单张工单（没有 LockBatch）两个 DBA 同时点「执行」时，后到的在占位前就被挡住。
func (s *ChangeTicketStore) BeginExecute(ctx context.Context, id int64) (bool, error) {
	if !s.lockExec(id) {
		return false, nil
	}
	n, uncertain, err := s.execOrdered(ctx, id,
		`UPDATE change_ticket SET status = 'executing'
		 WHERE id = $1 AND status = 'approved'
		   AND (change_ticket.batch_id = '' OR NOT EXISTS (
		       SELECT 1 FROM change_ticket p
		        WHERE p.batch_id = change_ticket.batch_id
		          AND p.seq < change_ticket.seq
		          AND p.status <> 'executed'))`, id)
	if err != nil {
		// 只有 COMMIT 阶段的错误才可能「已生效」；提交前出错的占位一定没生效，直接放锁。
		if uncertain {
			if cur, gerr := s.recheck(id); gerr == nil && cur.Status == model.TicketExecuting {
				return true, nil
			}
		}
		s.unlockExec(id)
		return false, fmt.Errorf("begin execute: %w", err)
	}
	if n == 0 {
		s.unlockExec(id)
	}
	return n > 0, nil
}

// lockExec 标记一张工单正在执行；已在执行中则返回 false。
func (s *ChangeTicketStore) lockExec(id int64) bool {
	s.execMu.Lock()
	defer s.execMu.Unlock()
	if _, busy := s.execBusy[id]; busy {
		return false
	}
	s.execBusy[id] = struct{}{}
	return true
}

// unlockExec 解除执行占位。FinishExecute 一定会调它；BeginExecute 没占到时也会调。
func (s *ChangeTicketStore) unlockExec(id int64) {
	s.execMu.Lock()
	delete(s.execBusy, id)
	s.execMu.Unlock()
}

// execOrdered 在批次锁下执行「占位」UPDATE，返回影响行数。
//
// 批次工单先在同一事务里取 pg_advisory_xact_lock：并发的两个人对同一批次的
// 不同工单下手时，后到的会等先到的提交；READ COMMITTED 下等完再执行 UPDATE
// 用的是新快照，子查询能看到对方刚写入的状态。锁随事务结束释放，不会有残留。
// 双参形式 + 固定前缀：与库里其他咨询锁（账号超管锁、迁移锁）分开键空间。
// 单张工单（batch_id 为空）跳过加锁。工单不存在时返回 0 行。
//
// 它只保证**占位那一刻**同批次串行；咨询锁随提交即释放，不覆盖随后目标库上
// 的语句执行。整个执行期的互斥由 handler 调 LockBatch 负责。
// 回滚用 context.Background()：请求 ctx 已取消时 pgconn 会直接关掉连接而不是
// 发 ROLLBACK，每次取消都白丢一条池连接。
// 第二个返回值 uncertain 表示「这次失败可能发生在服务端的 UPDATE 已经提交之后」，
// 调用方必须复核状态才能回答「占没占到」。判据是 pgconn.SafeToRetry：
//   - 网络类错误（连接被断、协议错乱、ctx 在等响应时到期）一律不安全——
//     服务端可能已经把 UPDATE 提交了，只是响应没回到客户端；
//   - 拿到过服务端的错误响应（SQLSTATE）且该错误在提交之前（含等咨询锁时的
//     55P03 lock_timeout），服务端一定已经把整个事务回滚了，占位没生效，不算 uncertain。
// 不能只看 tx.Commit：连接池里有 lock_timeout=5s，两个请求撞同一批次时后到的
// 等锁超时，客户端看到的是「Exec 报错」，结论却与「提交前出错」完全不同口径——
// 这种情况其实也是安全的（服务端回滚了），但反过来「ctx 超时导致 Exec 报错」
// 就不安全。统一交给 SafeToRetry 判定比逐处列举可靠。
func (s *ChangeTicketStore) execOrdered(ctx context.Context, id int64, sql string, args ...any) (n int64, uncertain bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var batchID string
	err = tx.QueryRow(ctx, `SELECT batch_id FROM change_ticket WHERE id = $1`, id).Scan(&batchID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		// SafeToRetry 为 false 只说明「连接上的事务状态未知」，对读语句没有影响；但为了
		// 不让调用方在连接已经不可信时继续用这条 tx，一律按不确定处理。
		return 0, !pgconn.SafeToRetry(err), fmt.Errorf("load batch: %w", err)
	}
	if batchID != "" {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('change_ticket_batch'), hashtext($1))`, batchID); err != nil {
			return 0, !pgconn.SafeToRetry(err), fmt.Errorf("lock batch: %w", err)
		}
	}

	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return 0, !pgconn.SafeToRetry(err), err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, true, fmt.Errorf("commit: %w", err)
	}
	return tag.RowsAffected(), false, nil
}

// recheckTimeout 是占位提交结果不确定后、复核状态用的预算。
const recheckTimeout = 5 * time.Second

// recheck 占位报错后重新读一次工单。用全新的 Background ctx：最常见的原因就是
// 原 ctx 在等 COMMIT 响应时到期，拿它去复核必然在触库前就失败，复核等于没做。
func (s *ChangeTicketStore) recheck(id int64) (*model.ChangeTicket, error) {
	ctx, cancel := context.WithTimeout(context.Background(), recheckTimeout)
	defer cancel()
	return s.Get(ctx, id)
}

// FinishExecute 记录执行结果：executing → executed / failed。
//
// unknown 表示没拿到目标库的结果（超时 / 取消）：状态仍是 failed，但打上 exec_unknown，
// 让这张工单可以被回滚（见 BeginRollback）。与状态写在同一条 UPDATE 里，
// 不会出现「标了 failed 却没打标」的中间态。
func (s *ChangeTicketStore) FinishExecute(ctx context.Context, id int64, affected int64, elapsedMs int64, execErr string, unknown bool) error {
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
			`UPDATE change_ticket
			 SET status = $1, executed_at = now(), exec_elapsed_ms = $2, affected_rows = $3, exec_error = $4,
			     exec_unknown = $5
			 WHERE id = $6 AND status = 'executing'`,
			status, elapsedMs, affected, execErr, unknown, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return s.stateErr(ctx, id)
		}
		return nil
	})
}

// persistRetry 把落结果再试一次。
//
// 语句已经在目标库跑过，落结果是这条路径上唯一还能挽回的一步：记不上时工单停在
// executing / 已占位，直到有人 RecoverOne 或重启才动得了。所以存储层故障（连接抖动、
// 池里一时取不到连接）值得用全新的 Background ctx 再试一次——原 ctx 很可能已经
// 在等第一条语句时到期，拿它重试必然在触库前就失败。
// 不重试的情况：已经成功；请求被取消（调用方不想要结果了）；状态不符 / 工单不存在
// （重试也是同样的结果）。重试仍在进程内占位（execBusy / rollbackBusy）的保护之下，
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
	// （RecoverOne、RecoverStuck、人工改库）。回第一次的存储错误会把原因说错。
	if errors.Is(rerr, ErrTicketState) || errors.Is(rerr, ErrTicketNotFound) {
		return rerr
	}
	return fmt.Errorf("finish (retried): %w", err)
}

// changePersistRetryTimeout 是落结果重试一次的预算。
const changePersistRetryTimeout = 15 * time.Second

// BeginRollback 占住回滚权，返回是否抢占成功。
//
// 首次回滚：仅 executed、从未回滚过、且**有回滚语句**的工单，
// （rollback_sql 可能为空：结构变更 / 需要手工补的 INSERT 在提交时就允许空着，
// 后者的语句会在执行成功后由 handler 补上）用 rollback_at IS NULL 作为占位标记
// 而不是新增一个状态——回滚是同步执行的，不存在「回滚中」需要展示的阶段；
// 两个 DBA 同时点回滚，只有一个能占到。
//
// 占位看 rollback_at 而不是 rollback_by：BeginRollback 先写 rollback_by，随后
// 若 FinishRollback 落库失败，rollback_at 仍是 NULL，这张还能再次占位重试；
// 用 rollback_by IS NULL 的话它会永久停在 executed 且再也回滚不了。
// 副作用是回滚语句可能已在目标库生效、只是结果没记上，重试会再跑一次——
// 与执行路径里 RecoverStuck 推回 approved 后由 DBA 决定是否重试是同一个口径。
//
// 回滚失败（rollback_failed）可以重试：失败通常是因为后序的改动还在（引用了本条
// 建的表 / 插的数据），逆序回滚到它时再跑一次就能过。不给重试入口的话，
// 这种工单只能直接改库。
//
// 重试没有数据库层面的占位（rollback_by / rollback_at 在首次回滚时就已经写上了，
// 也没有「回滚中」状态），所以用进程内的 rollbackBusy 兜住并发：同一个进程里
// 两个 DBA 同时重试同一张，只有一个能进。进程崩溃时锁随进程消失，不会有残留——
// 这与 RecoverStuck 依赖的「单实例部署」是同一个前提。
//
// 同样顺带校验批次顺序：同批次里若有序号更大、且**可能仍生效**的工单
// （executing / executed / rollback_failed），本张不能回滚——先撤前一条会留下
// 「后面的改动建立在不存在的数据上」的半截状态。批次必须逆序回滚，
// 整批回滚入口（handler.RollbackBatch）也按此执行。
//
// 执行结果未定的 failed（exec_unknown，见迁移 0013）同样放行：语句可能已经在目标库生效，
// 不给回滚入口的话，DBA 只能重新提交——那是双写。普通的 failed（语法错、约束冲突）
// 一定没生效，仍然不许回滚。
func (s *ChangeTicketStore) BeginRollback(ctx context.Context, id, by int64) (bool, error) {
	if !s.lockRollback(id) {
		return false, nil
	}
	release := func() { s.unlockRollback(id) }
	n, uncertain, err := s.execOrdered(ctx, id,
		`UPDATE change_ticket SET rollback_by = $1
		 WHERE id = $2
		   AND ((status = 'executed' AND rollback_at IS NULL AND rollback_sql <> '') OR status = 'rollback_failed'
		        OR (status = 'failed' AND exec_unknown))
		   AND (change_ticket.batch_id = '' OR NOT EXISTS (
		       SELECT 1 FROM change_ticket n
		        WHERE n.batch_id = change_ticket.batch_id
		          AND n.seq > change_ticket.seq
		          AND (n.status IN ('executing', 'executed', 'rollback_failed')
		               OR (n.status = 'failed' AND n.exec_unknown))))`,
		by, id)
	if err != nil {
		// 占位的提交结果不确定（见 BeginExecute）。回滚占位不改变 status，光看状态分不出
		// 「占位前」和「占位后」——所以必须同时满足：错误来自 COMMIT 阶段、工单可回滚、
		// rollback_by 是本次操作人（占位 UPDATE 写的就是它）。少任何一条都按没占到处理：
		// 误判成占到的后果是回滚语句跑了两遍。
		if uncertain {
			if cur, gerr := s.recheck(id); gerr == nil && rollbackClaimable(cur) &&
				cur.RollbackBy != nil && *cur.RollbackBy == by {
				return true, nil
			}
		}
		release()
		return false, fmt.Errorf("begin rollback: %w", err)
	}
	if n == 0 {
		release()
		return false, nil
	}
	return true, nil
}

// rollbackClaimable 判断工单当前是否处在「回滚占位已生效」的状态。
func rollbackClaimable(t *model.ChangeTicket) bool {
	switch t.Status {
	case model.TicketRollbackFailed:
		return true
	case model.TicketFailed:
		return t.ExecUnknown
	case model.TicketExecuted:
		return t.RollbackAt == nil
	}
	return false
}

// lockRollback 标记一张工单正在回滚；已在回滚中则返回 false。
func (s *ChangeTicketStore) lockRollback(id int64) bool {
	s.rollbackMu.Lock()
	defer s.rollbackMu.Unlock()
	if _, busy := s.rollbackBusy[id]; busy {
		return false
	}
	s.rollbackBusy[id] = struct{}{}
	return true
}

// unlockRollback 解除回滚占位。FinishRollback 一定会调它。
func (s *ChangeTicketStore) unlockRollback(id int64) {
	s.rollbackMu.Lock()
	delete(s.rollbackBusy, id)
	s.rollbackMu.Unlock()
}

// LockBatch 标记「这个批次有工单正在目标库上执行 / 回滚」，返回是否占成功。
// UnlockBatch 解除占位。
//
// 占位 UPDATE 里的顺序约束只看得到已落库的状态，管不到这一段窗口：
// 批次 [1 executed, 2 approved]，A 开始回滚 1（后序是 approved，不拦），
// 回滚语句还在跑时 B 执行 2——NOT EXISTS 看到 1 仍是 executed，放行，
// 于是 2 的改动叠在正在被撤掉的 1 之上。反向（执行中回滚前序）被
// executing 状态挡住了，只有这一个方向漏。所以 handler 在整个语句执行期
// 按批次占位，执行与回滚共用同一把。
//
// 进程内锁，依赖单实例部署（与 RecoverStuck、rollbackBusy 同一个前提）。
// 单张工单（batch_id 为空）没有可撞车的同批工单，handler 不会调它。
func (s *ChangeTicketStore) LockBatch(batchID string) bool {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	if _, busy := s.batchBusy[batchID]; busy {
		return false
	}
	s.batchBusy[batchID] = struct{}{}
	return true
}

// UnlockBatch 解除 LockBatch 的占位。
func (s *ChangeTicketStore) UnlockBatch(batchID string) {
	s.batchMu.Lock()
	delete(s.batchBusy, batchID)
	s.batchMu.Unlock()
}

// FinishRollback 记录回滚结果：executed / rollback_failed / 结果未定的 failed
// → rolled_back / rollback_failed，并解除 BeginRollback 的占位。
//
// 条件里用 status 而不是 rollback_at IS NULL：重试时 rollback_at 已经有值
// （记录的是上次失败的时间），要允许覆盖。
// 同时要求 rollback_by = 本次操作人：占位复核（BeginRollback）在提交结果不确定时
// 就是靠这一列判断「占位是不是我的」，落结果时同样只认自己的占位——
// 否则别人（或 SkipRollback）改过的行会被我这次的结果覆盖，审计里的操作人对不上。
func (s *ChangeTicketStore) FinishRollback(ctx context.Context, id, by int64, affected int64, rollbackErr string) error {
	defer s.unlockRollback(id)
	status := string(model.TicketRolledBack)
	if rollbackErr != "" {
		status = string(model.TicketRollbackFailed)
	}
	return persistRetry(ctx, func(ctx context.Context) error {
		tag, err := s.pool.Exec(ctx,
			`UPDATE change_ticket
			 SET status = $1, rollback_at = now(), rollback_affected_rows = $2, rollback_error = $3
			 WHERE id = $4 AND rollback_by = $5
			   AND (status IN ('executed', 'rollback_failed') OR (status = 'failed' AND exec_unknown))`,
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

// RecoverOne 把**一张**停在 executing 的工单推回 approved，是 RecoverStuck 的运行期出口。
//
// 停在 executing 的运行期成因只有一个：语句跑完了，FinishExecute 连重试都没能落库
// （见 persistRetry）。此前只能等重启，这期间执行、回滚、整批操作全部停在它这里，
// 而提示只会说「正在执行中」。单实例部署 + 本进程没有它的占位（execBusy），
// 就能确定没有人在执行它——FinishExecute 返回时占位一定已经解除。
// 与 RecoverStuck 一样在 exec_error 里留言：语句其实已经生效的工单，推回后和
// 「一条都没跑」的长得一样。**追加**而不是覆盖：这个字段里可能还有上一次执行的报错，
// 抹掉它等于把「这条可能已经生效过」的线索一起抹掉。
// 返回 false 表示工单不在 executing，或本进程正有人在执行它。
//
// 用 lockExec 而不是只读一下 execBusy：检查与写库必须原子，否则刚检查完
// 别人就可能占位并把状态推进到 executing，这一条 UPDATE 会把正在执行的行改回
// approved（那时 FinishExecute 必然落 0 行，语句跑了却没结果）。
func (s *ChangeTicketStore) RecoverOne(ctx context.Context, id int64) (bool, error) {
	if !s.lockExec(id) {
		return false, nil
	}
	defer s.unlockExec(id)
	n, uncertain, err := s.execOrdered(ctx, id,
		`UPDATE change_ticket
		 SET status = 'approved',
		     exec_error = CASE WHEN exec_error = '' THEN $1 ELSE $1 || E'\n' || exec_error END
		 WHERE id = $2 AND status = 'executing'`, recoveredNote, id)
	if err != nil {
		// 提交结果不确定时复核：已经是 approved 说明这次写进去了，照实回 true。
		if uncertain {
			if cur, gerr := s.recheck(id); gerr == nil && cur.Status == model.TicketApproved {
				return true, nil
			}
		}
		return false, fmt.Errorf("recover change ticket: %w", err)
	}
	return n > 0, nil
}

// skipRollbackNote 是 SkipRollback 写进 rollback_error 的说明。
const skipRollbackNote = "[无需回滚] DBA 已到目标库核实：前向语句没有生效，没有需要撤回的改动。"

// SkipRollback 由 DBA 把一张「前向结果未定」的工单直接标成 rolled_back：
// 到目标库核实过，前向语句其实没有生效，回滚语句自然也跑不通。
//
// 只认 failed / rollback_failed 且 exec_unknown 的工单——这两类的共同点是前向语句
// **可能**生效，所以才会进回滚流程；核实没生效之后，它们在批次里卡住的是逆序回滚
// （后序检查把它们当成「可能仍生效」）。标成 rolled_back 之后，前序的工单才能回滚。
// 不碰目标库，所以没有顺序约束。但它改变的是**别人顺序判断的输入**：handler 因此在
// 批次锁（LockBatch）保护下调用它，与其它的整批回滚互斥。
// 普通的 executed 不在此列：那一定是生效了的，要撤只能真的跑回滚语句。
func (s *ChangeTicketStore) SkipRollback(ctx context.Context, id, by int64, note string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket
		 SET status = 'rolled_back', rollback_at = now(), rollback_by = $1, rollback_affected_rows = 0,
		     rollback_error = $2
		 WHERE id = $3 AND exec_unknown AND status IN ('failed', 'rollback_failed')`,
		by, skipRollbackNote+" "+note, id)
	if err != nil {
		return fmt.Errorf("skip rollback: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.stateErr(ctx, id)
	}
	return nil
}

// RecoverStuck 把停留在 executing 的工单推回 approved。
//
// 只在**启动时**调用：单实例部署下，进程起来了就意味着上一个进程已经不在，
// 不可能还有人在执行这些工单。运行期不能调——那会把正在执行的工单
// 重新标成可执行，造成同一条语句跑两遍。
//
// 推回 approved 而不是直接标 failed：语句可能一条都没执行就崩了，
// 也可能（MySQL 的 DDL 隐式提交）执行了一半，后端无法分辨，
// 交给 DBA 看着工单决定要不要重试。
// recoveredNote 是 RecoverStuck 写进 exec_error 的提示（见函数注释）。
const recoveredNote = "[结果未定] 上次执行途中服务重启，这条语句可能已经在目标库生效，只是结果没有记上。" +
	"执行之前请先到目标库核实；重新执行会让语句再跑一遍。"

func (s *ChangeTicketStore) RecoverStuck(ctx context.Context) (int64, error) {
	// 推回的同时在 exec_error 里留一句：这张可能已经执行过。语句其实已经生效、只是结果没记上
	// （FinishExecute 落库失败）时，推回后它与「一条都没跑」的工单长得一样，DBA 点执行就是第二次生效。
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket
		 SET status = 'approved',
		     exec_error = CASE WHEN exec_error = '' THEN $1 ELSE $1 || E'\n' || exec_error END
		 WHERE status = 'executing'`, recoveredNote)
	if err != nil {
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
