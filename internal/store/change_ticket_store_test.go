package store

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// seedTicket 建一个用户、一个数据源和一张 pending 工单，返回工单 id。
//
// 每张工单各建一对用户 / 数据源：用户名与数据源名都唯一，
// 一个用例里建两张工单时复用同一对会撞唯一键。
func seedTicket(t *testing.T, pool *pgxpool.Pool, s *ChangeTicketStore, n int) int64 {
	t.Helper()
	ctx := context.Background()
	var uid, dsID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO app_user (username, password_hash, role) VALUES ($1, 'x', 'developer') RETURNING id`,
		"tkt_u"+string(rune('a'+n)),
	).Scan(&uid); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port, db_name, password) VALUES ($1, 'mysql', 'h', 1, '', '') RETURNING id`,
		"tkt_ds"+string(rune('a'+n)),
	).Scan(&dsID); err != nil {
		t.Fatalf("seed datasource: %v", err)
	}
	id, err := s.Create(ctx, &model.ChangeTicket{
		UserID: uid, DatasourceID: dsID, Database: "shop",
		Title: "t", SQLText: "UPDATE a SET x = 1", RollbackSQL: "UPDATE a SET x = 0",
	})
	if err != nil {
		t.Fatalf("create ticket: %v", err)
	}
	return id
}

// 审批通过后能执行；执行中再点一次被拒；结果落列。
func TestChangeTicketStore_ExecuteOnce(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)

	if err := s.Approve(ctx, id, 7, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	ok, err := s.BeginExecute(ctx, id)
	if err != nil || !ok {
		t.Fatalf("first BeginExecute = %v, %v", ok, err)
	}
	// 执行中再点一次：抢占失败，不会执行第二遍
	ok, err = s.BeginExecute(ctx, id)
	if err != nil || ok {
		t.Fatalf("second BeginExecute must fail, got %v, %v", ok, err)
	}
	if err := s.FinishExecute(ctx, id, 12, 34, ""); err != nil {
		t.Fatalf("finish: %v", err)
	}
	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != model.TicketExecuted || got.AffectedRows != 12 || got.ExecutedAt == nil {
		t.Fatalf("unexpected ticket: %+v", got)
	}
}

// 回滚只能一次，且只有 executed 能回滚。
func TestChangeTicketStore_RollbackOnce(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)

	// 未执行不能回滚
	ok, err := s.BeginRollback(ctx, id, 7)
	if err != nil || ok {
		t.Fatalf("rollback before execute must fail, got %v, %v", ok, err)
	}

	_ = s.Approve(ctx, id, 7, "")
	_, _ = s.BeginExecute(ctx, id)
	_ = s.FinishExecute(ctx, id, 1, 1, "")

	ok, err = s.BeginRollback(ctx, id, 7)
	if err != nil || !ok {
		t.Fatalf("first BeginRollback = %v, %v", ok, err)
	}
	ok, err = s.BeginRollback(ctx, id, 8)
	if err != nil || ok {
		t.Fatalf("second BeginRollback must fail, got %v, %v", ok, err)
	}
	if err := s.FinishRollback(ctx, id, 3, ""); err != nil {
		t.Fatalf("finish rollback: %v", err)
	}
	got, _ := s.Get(ctx, id)
	if got.Status != model.TicketRolledBack || got.RollbackAffectedRows != 3 {
		t.Fatalf("unexpected ticket: %+v", got)
	}
}

// 执行失败落 failed 并保留错误原文；条件更新 0 行时区分「不存在」与「状态不对」。
func TestChangeTicketStore_FailureAndStateErrors(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)

	// pending 状态不能执行
	ok, err := s.BeginExecute(ctx, id)
	if err != nil || ok {
		t.Fatalf("BeginExecute on pending must fail, got %v, %v", ok, err)
	}
	if err := s.FinishExecute(ctx, id, 0, 5, "boom"); !errors.Is(err, ErrTicketState) {
		t.Fatalf("want ErrTicketState, got %v", err)
	}
	if err := s.Cancel(ctx, id, 999); !errors.Is(err, ErrTicketState) {
		t.Fatalf("cancel by others must be ErrTicketState, got %v", err)
	}
	if _, err := s.Get(ctx, 999999); !errors.Is(err, ErrTicketNotFound) {
		t.Fatalf("want ErrTicketNotFound, got %v", err)
	}

	// 执行失败保留错误原文
	id2 := seedTicket(t, pool, s, 1)
	_ = s.Approve(ctx, id2, 7, "")
	_, _ = s.BeginExecute(ctx, id2)
	if err := s.FinishExecute(ctx, id2, 0, 5, "Error 1064: syntax"); err != nil {
		t.Fatalf("finish failed: %v", err)
	}
	got, err := s.Get(ctx, id2)
	if err != nil {
		t.Fatalf("get after failure: %v", err)
	}
	if got.Status != model.TicketFailed || got.ExecError != "Error 1064: syntax" {
		t.Fatalf("unexpected ticket: %+v", got)
	}

	// 启动恢复：executing → approved
	_, _ = pool.Exec(ctx, `UPDATE change_ticket SET status = 'executing' WHERE id = $1`, id2)
	n, err := s.RecoverStuck(ctx)
	if err != nil || n != 1 {
		t.Fatalf("RecoverStuck = %d, %v", n, err)
	}
	got, err = s.Get(ctx, id2)
	if err != nil {
		t.Fatalf("get after recover: %v", err)
	}
	if got.Status != model.TicketApproved {
		t.Fatalf("after recover status = %s", got.Status)
	}
}
