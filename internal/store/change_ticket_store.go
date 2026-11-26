package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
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
}

func NewChangeTicketStore(pool *pgxpool.Pool) *ChangeTicketStore {
	return &ChangeTicketStore{pool: pool}
}

// Create 插入工单，状态默认 pending。
func (s *ChangeTicketStore) Create(ctx context.Context, t *model.ChangeTicket) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO change_ticket
			(user_id, datasource_id, database, title, reason, sql_text, rollback_sql, status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending') RETURNING id`,
		t.UserID, t.DatasourceID, t.Database, t.Title, t.Reason, t.SQLText, t.RollbackSQL,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("insert change ticket: %w", err)
	}
	return id, nil
}

// changeTicketSelect 是工单的统一查询列。数值列用 COALESCE 兜成 0：
// 执行 / 回滚之前它们是 NULL，而模型里是 int64（前端把 0 行当正常值展示，
// 是否执行过由 status 与 executed_at 表达），扫描 NULL 会直接报错。
const changeTicketSelect = `
	SELECT t.id, t.user_id, u.username, t.datasource_id, d.name, t.database,
	       t.title, t.reason, t.sql_text, t.rollback_sql, t.status,
	       t.reviewer_id, t.review_comment, t.reviewed_at,
	       t.executed_at, COALESCE(t.exec_elapsed_ms, 0), COALESCE(t.affected_rows, 0), t.exec_error,
	       t.rollback_at, t.rollback_by, COALESCE(t.rollback_affected_rows, 0), t.rollback_error,
	       t.created_at
	FROM change_ticket t
	JOIN app_user u ON u.id = t.user_id
	JOIN datasource d ON d.id = t.datasource_id`

func scanChangeTicket(row interface {
	Scan(dest ...any) error
}) (*model.ChangeTicket, error) {
	var t model.ChangeTicket
	err := row.Scan(
		&t.ID, &t.UserID, &t.Username, &t.DatasourceID, &t.DatasourceName, &t.Database,
		&t.Title, &t.Reason, &t.SQLText, &t.RollbackSQL, &t.Status,
		&t.ReviewerID, &t.ReviewComment, &t.ReviewedAt,
		&t.ExecutedAt, &t.ExecElapsedMs, &t.AffectedRows, &t.ExecError,
		&t.RollbackAt, &t.RollbackBy, &t.RollbackAffectedRows, &t.RollbackError,
		&t.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &t, nil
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

// Cancel 申请人在审批前撤销：pending → canceled。只能撤自己的。
func (s *ChangeTicketStore) Cancel(ctx context.Context, id, userID int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket SET status = 'canceled'
		 WHERE id = $1 AND user_id = $2 AND status = 'pending'`,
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
// 只认 approved、不认 executing：进程若在执行途中崩溃，工单会停在 executing，
// 由启动时的 RecoverStuck 推回 approved，运行期不自动重试——
// 同一条语句被执行两次的后果远比「需要重启才能重试」严重。
func (s *ChangeTicketStore) BeginExecute(ctx context.Context, id int64) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket SET status = 'executing' WHERE id = $1 AND status = 'approved'`, id)
	if err != nil {
		return false, fmt.Errorf("begin execute: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// FinishExecute 记录执行结果：executing → executed / failed。
func (s *ChangeTicketStore) FinishExecute(ctx context.Context, id int64, affected int64, elapsedMs int64, execErr string) error {
	status := string(model.TicketExecuted)
	if execErr != "" {
		status = string(model.TicketFailed)
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket
		 SET status = $1, executed_at = now(), exec_elapsed_ms = $2, affected_rows = $3, exec_error = $4
		 WHERE id = $5 AND status = 'executing'`,
		status, elapsedMs, affected, execErr, id)
	if err != nil {
		return fmt.Errorf("finish execute: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.stateErr(ctx, id)
	}
	return nil
}

// BeginRollback 占住回滚权：仅 executed 且从未回滚过的工单能回滚一次。
//
// 用 rollback_by IS NULL 作为占位标记而不是新增一个状态：回滚是同步执行的，
// 不存在「回滚中」需要展示的阶段；两个 DBA 同时点回滚，只有一个能占到。
func (s *ChangeTicketStore) BeginRollback(ctx context.Context, id, by int64) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket SET rollback_by = $1
		 WHERE id = $2 AND status = 'executed' AND rollback_by IS NULL`,
		by, id)
	if err != nil {
		return false, fmt.Errorf("begin rollback: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// FinishRollback 记录回滚结果：executed → rolled_back / rollback_failed。
func (s *ChangeTicketStore) FinishRollback(ctx context.Context, id int64, affected int64, rollbackErr string) error {
	status := string(model.TicketRolledBack)
	if rollbackErr != "" {
		status = string(model.TicketRollbackFailed)
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket
		 SET status = $1, rollback_at = now(), rollback_affected_rows = $2, rollback_error = $3
		 WHERE id = $4 AND rollback_by IS NOT NULL AND rollback_at IS NULL`,
		status, affected, rollbackErr, id)
	if err != nil {
		return fmt.Errorf("finish rollback: %w", err)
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
func (s *ChangeTicketStore) RecoverStuck(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE change_ticket SET status = 'approved' WHERE status = 'executing'`)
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
