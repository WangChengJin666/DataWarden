package store

import (
	"context"
	"errors"
	"strings"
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
	if err := s.FinishExecute(ctx, id, 12, 34, "", false); err != nil {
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
	_ = s.FinishExecute(ctx, id, 1, 1, "", false)

	ok, err = s.BeginRollback(ctx, id, 7)
	if err != nil || !ok {
		t.Fatalf("first BeginRollback = %v, %v", ok, err)
	}
	ok, err = s.BeginRollback(ctx, id, 8)
	if err != nil || ok {
		t.Fatalf("second BeginRollback must fail, got %v, %v", ok, err)
	}
	if err := s.FinishRollback(ctx, id, 7, 3, ""); err != nil {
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
	if err := s.FinishExecute(ctx, id, 0, 5, "boom", false); !errors.Is(err, ErrTicketState) {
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
	if err := s.FinishExecute(ctx, id2, 0, 5, "Error 1064: syntax", false); err != nil {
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

// 批次：一个事务建出 N 张，共用 batch_id、seq 递增；前一张没执行成功，后一张不能执行。
func TestChangeTicketStore_BatchOrder(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()

	// 先建一张单张工单，顺便拿到可用的用户与数据源，再造一个批次
	seedID := seedTicket(t, pool, s, 0)
	var uid, dsID int64
	if err := pool.QueryRow(ctx, `SELECT user_id, datasource_id FROM change_ticket WHERE id = $1`, seedID).Scan(&uid, &dsID); err != nil {
		t.Fatalf("seed lookup: %v", err)
	}
	mk := func(sql string) model.ChangeTicket {
		return model.ChangeTicket{UserID: uid, DatasourceID: dsID, Database: "shop", Title: "t", SQLText: sql, RollbackSQL: "SELECT 1"}
	}
	ids, batchID, err := s.CreateBatch(ctx, []model.ChangeTicket{mk("CREATE TABLE a (id INT)"), mk("INSERT INTO a VALUES (1)"), mk("UPDATE a SET id = 2")})
	if err != nil {
		t.Fatalf("create batch: %v", err)
	}
	if batchID == "" {
		t.Fatal("multi-ticket batch must return a batch id")
	}
	first, _ := s.Get(ctx, ids[0])
	if first.BatchID != batchID || first.Seq != 1 {
		t.Fatalf("first = batch %q seq %d, want batch %q / seq 1", first.BatchID, first.Seq, batchID)
	}
	// 单张工单的 batch_id 为空
	single, _ := s.Get(ctx, seedID)
	if single.BatchID != "" || single.Seq != 1 {
		t.Fatalf("single ticket batch=%q seq=%d, want empty batch", single.BatchID, single.Seq)
	}

	batch, err := s.ListByBatch(ctx, first.BatchID)
	if err != nil || len(batch) != 3 || batch[2].Seq != 3 || batch[2].ID != ids[2] {
		t.Fatalf("ListByBatch = %d items, err %v", len(batch), err)
	}

	for _, id := range ids {
		_ = s.Approve(ctx, id, 7, "")
	}
	// 第 2 张先点执行：前一张未执行，抢占失败
	ok, err := s.BeginExecute(ctx, ids[1])
	if err != nil || ok {
		t.Fatalf("seq 2 before seq 1 must fail, got %v, %v", ok, err)
	}
	// 第 1 张执行成功后，第 2 张可以执行
	ok, _ = s.BeginExecute(ctx, ids[0])
	if !ok {
		t.Fatal("seq 1 must begin")
	}
	if err := s.FinishExecute(ctx, ids[0], 0, 1, "", false); err != nil {
		t.Fatalf("finish seq 1: %v", err)
	}
	ok, _ = s.BeginExecute(ctx, ids[1])
	if !ok {
		t.Fatal("seq 2 must begin after seq 1 executed")
	}
	// 第 2 张仍生效时，第 1 张不能回滚（必须逆序）
	_ = s.FinishExecute(ctx, ids[1], 1, 1, "", false)
	ok, _ = s.BeginRollback(ctx, ids[0], 7)
	if ok {
		t.Fatal("seq 1 must not roll back while seq 2 is still in effect")
	}
	if ok, _ = s.BeginRollback(ctx, ids[1], 7); !ok {
		t.Fatal("seq 2 (the last in effect) must be able to roll back")
	}
	_ = s.FinishRollback(ctx, ids[1], 7, 0, "")
	if ok, _ = s.BeginRollback(ctx, ids[0], 7); !ok {
		t.Fatal("seq 1 must roll back once seq 2 is rolled back")
	}
	_ = s.FinishRollback(ctx, ids[0], 7, 0, "")
	ok, _ = s.BeginExecute(ctx, ids[2])
	if ok {
		t.Fatal("seq 3 must not run after seq 1 rolled back")
	}
	// 轮不到执行的 approved 工单要能由申请人撤掉，否则会一直挂在列表里
	if err := s.Cancel(ctx, ids[2], uid+999); !errors.Is(err, ErrTicketState) {
		t.Fatalf("cancel by others = %v, want ErrTicketState", err)
	}
	if err := s.Cancel(ctx, ids[2], uid); err != nil {
		t.Fatalf("approved ticket must be cancelable by its owner: %v", err)
	}
	got, _ := s.Get(ctx, ids[2])
	if got.Status != model.TicketCanceled {
		t.Fatalf("status = %s, want canceled", got.Status)
	}

	// 后序正在 executing 时，前序不能回滚
	ids2, _, _ := s.CreateBatch(ctx, []model.ChangeTicket{mk("UPDATE a SET x = 1"), mk("UPDATE b SET y = 2")})
	_ = s.Approve(ctx, ids2[0], 7, "")
	_ = s.Approve(ctx, ids2[1], 7, "")
	_, _ = s.BeginExecute(ctx, ids2[0])
	_ = s.FinishExecute(ctx, ids2[0], 1, 1, "", false)
	_, _ = s.BeginExecute(ctx, ids2[1]) // 停在 executing
	ok, _ = s.BeginRollback(ctx, ids2[0], 7)
	if ok {
		t.Fatal("seq 1 must not roll back while seq 2 is executing")
	}
}

// 回滚失败可以重试：同一进程内并发重试只有一个能进，成功后不能再回滚。
func TestChangeTicketStore_RollbackRetry(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)
	_ = s.Approve(ctx, id, 7, "")
	_, _ = s.BeginExecute(ctx, id)
	_ = s.FinishExecute(ctx, id, 1, 1, "", false)

	// 第一次回滚失败
	ok, _ := s.BeginRollback(ctx, id, 7)
	if !ok {
		t.Fatal("first rollback must begin")
	}
	if ok, _ := s.BeginRollback(ctx, id, 8); ok {
		t.Fatal("concurrent rollback must be rejected")
	}
	if err := s.FinishRollback(ctx, id, 7, 0, "Error 1451: foreign key"); err != nil {
		t.Fatalf("finish rollback: %v", err)
	}
	got, _ := s.Get(ctx, id)
	if got.Status != model.TicketRollbackFailed || got.RollbackError == "" {
		t.Fatalf("unexpected ticket: %+v", got)
	}

	// 重试成功
	ok, _ = s.BeginRollback(ctx, id, 8)
	if !ok {
		t.Fatal("rollback_failed must be retryable")
	}
	// 占位未释放时，另一个人的重试会被进程内占位挡住（rollback_at 已写、
	// 数据库条件拦不住，只能靠 rollbackBusy）
	if ok, _ := s.BeginRollback(ctx, id, 9); ok {
		s.unlockRollback(id)
		t.Fatal("rollback in flight must not be taken by another caller")
	}
	// 落结果只认本次占位人（8），拿 7 去落会被状态校验挡下
	if err := s.FinishRollback(ctx, id, 7, 3, ""); !errors.Is(err, ErrTicketState) {
		t.Fatalf("finish by non-claimant: want ErrTicketState, got %v", err)
	}
	if err := s.FinishRollback(ctx, id, 8, 3, ""); err != nil {
		t.Fatalf("finish retry: %v", err)
	}
	got, _ = s.Get(ctx, id)
	if got.Status != model.TicketRolledBack || got.RollbackAffectedRows != 3 || got.RollbackError != "" {
		t.Fatalf("unexpected ticket after retry: %+v", got)
	}
	if got.RollbackBy == nil || *got.RollbackBy != 8 {
		t.Fatalf("rollback_by must be the retrying operator, got %+v", got.RollbackBy)
	}
	// 已回滚的不能再回滚；占位已释放（不会因为残留锁而误报 busy）
	ok, _ = s.BeginRollback(ctx, id, 8)
	if ok {
		t_, _ := s.Get(ctx, id)
		t.Fatalf("rolled_back must not roll back again: %+v", t_)
	}
}

// 首次回滚已占位、但结果落库失败：工单停在 executed 且 rollback_at 为空，
// 仍可再次占位（0285b3f 之前会永久卡死），占位也确实被释放。
func TestChangeTicketStore_RollbackReclaimAfterPersistFailure(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)
	_ = s.Approve(ctx, id, 7, "")
	_, _ = s.BeginExecute(ctx, id)
	_ = s.FinishExecute(ctx, id, 1, 1, "", false)

	if ok, _ := s.BeginRollback(ctx, id, 7); !ok {
		t.Fatal("first rollback must begin")
	}
	// 已取消的 ctx：落库在触库前就失败，等价于「语句跑完、结果没记上」
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.FinishRollback(cctx, id, 7, 0, ""); err == nil {
		t.Fatal("finish with canceled ctx must fail")
	}
	got, _ := s.Get(ctx, id)
	if got.Status != model.TicketExecuted || got.RollbackAt != nil {
		t.Fatalf("ticket must stay executed with rollback_at NULL: %+v", got)
	}
	if ok, _ := s.BeginRollback(ctx, id, 8); !ok {
		t.Fatal("must be reclaimable after persist failure")
	}
	if err := s.FinishRollback(ctx, id, 8, 3, ""); err != nil {
		t.Fatalf("retry: %v", err)
	}
	got, _ = s.Get(ctx, id)
	if got.Status != model.TicketRolledBack || got.RollbackBy == nil || *got.RollbackBy != 8 {
		t.Fatalf("unexpected: %+v", got)
	}
}

// 执行超时、结果未定的 failed（exec_unknown）可以回滚；普通 failed 不行。
func TestChangeTicketStore_RollbackUnknownOutcome(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()

	plain := seedTicket(t, pool, s, 0)
	_ = s.Approve(ctx, plain, 7, "")
	if ok, _ := s.BeginExecute(ctx, plain); !ok {
		t.Fatal("begin execute")
	}
	if err := s.FinishExecute(ctx, plain, 0, 5, "Error 1064", false); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if got, _ := s.Get(ctx, plain); got.ExecUnknown {
		t.Fatalf("plain failure must not be flagged unknown: %+v", got)
	}
	if ok, _ := s.BeginRollback(ctx, plain, 7); ok {
		s.unlockRollback(plain)
		t.Fatal("plain failed must not roll back")
	}

	unknown := seedTicket(t, pool, s, 1)
	_ = s.Approve(ctx, unknown, 7, "")
	if ok, _ := s.BeginExecute(ctx, unknown); !ok {
		t.Fatal("begin execute")
	}
	if err := s.FinishExecute(ctx, unknown, 0, 5, "context deadline exceeded", true); err != nil {
		t.Fatalf("finish: %v", err)
	}
	got, _ := s.Get(ctx, unknown)
	if got.Status != model.TicketFailed || !got.ExecUnknown {
		t.Fatalf("want failed + exec_unknown, got %+v", got)
	}
	if ok, _ := s.BeginRollback(ctx, unknown, 7); !ok {
		t.Fatal("unknown-outcome failure must be rollback-able")
	}
	if err := s.FinishRollback(ctx, unknown, 7, 2, ""); err != nil {
		t.Fatalf("finish rollback: %v", err)
	}
	if got, _ = s.Get(ctx, unknown); got.Status != model.TicketRolledBack {
		t.Fatalf("want rolled_back, got %+v", got)
	}
}

// 不存在的工单：返回 false 而不是 error（占位 UPDATE 0 行的同一口径）。
// LockBatch 对同一批次互斥，UnlockBatch 后可再次占位。
func TestChangeTicketStore_MissingAndBatchLock(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	if ok, err := s.BeginExecute(ctx, 999999); ok || err != nil {
		t.Fatalf("nonexistent execute = %v, %v", ok, err)
	}
	if ok, err := s.BeginRollback(ctx, 999999, 7); ok || err != nil {
		t.Fatalf("nonexistent rollback = %v, %v", ok, err)
	}

	if !s.LockBatch("b1") || s.LockBatch("b1") {
		t.Fatal("same batch must be mutually exclusive")
	}
	s.UnlockBatch("b1")
	if !s.LockBatch("b1") {
		t.Fatal("lock must be reusable after unlock")
	}
}

// persistRetry：存储层故障用全新 ctx 再试一次；取消 / 状态不符 / 不存在不重试。
func TestChangeTicketStore_PersistRetry(t *testing.T) {
	calls := 0
	// 第一次失败、重试成功
	flaky := func(ctx context.Context) error {
		calls++
		if calls == 1 {
			return errors.New("connection reset")
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("retry ctx must be fresh: %v", err)
		}
		return nil
	}
	if err := persistRetry(context.Background(), flaky); err != nil || calls != 2 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}

	for _, c := range []struct {
		name string
		err  error
	}{
		{"请求被取消", context.Canceled},
		{"状态已变化", ErrTicketState},
		{"工单不存在", ErrTicketNotFound},
	} {
		calls := 0
		err := persistRetry(context.Background(), func(context.Context) error {
			calls++
			return c.err
		})
		if !errors.Is(err, c.err) || calls != 1 {
			t.Fatalf("%s: err = %v, calls = %d", c.name, err, calls)
		}
	}

	// 两次都失败：返回第一次的错误
	first := errors.New("first")
	calls = 0
	err := persistRetry(context.Background(), func(context.Context) error {
		calls++
		if calls == 1 {
			return first
		}
		return errors.New("second")
	})
	if !errors.Is(err, first) || calls != 2 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

// 停在 executing 的运行期出口：本进程还在执行时不能重置；结果落库失败后可以，
// 推回 approved 并留下「可能已经生效」的提示，之后能再执行。
func TestChangeTicketStore_RecoverOne(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)
	_ = s.Approve(ctx, id, 7, "")
	if ok, _ := s.BeginExecute(ctx, id); !ok {
		t.Fatal("begin execute")
	}

	// 有人在执行：不重置
	if ok, err := s.RecoverOne(ctx, id); err != nil || ok {
		t.Fatalf("recover while executing: ok = %v, err = %v", ok, err)
	}
	// 落库失败（ctx 取消，不会重试）：状态停在 executing
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.FinishExecute(cctx, id, 1, 1, "", false); err == nil {
		t.Fatal("finish with cancelled ctx must fail")
	}
	got, _ := s.Get(ctx, id)
	if got.Status != model.TicketExecuting {
		t.Fatalf("status = %s, want executing", got.Status)
	}

	if ok, err := s.RecoverOne(ctx, id); err != nil || !ok {
		t.Fatalf("recover: ok = %v, err = %v", ok, err)
	}
	got, _ = s.Get(ctx, id)
	if got.Status != model.TicketApproved || !strings.Contains(got.ExecError, "结果未定") {
		t.Fatalf("recovered = %+v", got)
	}
	// 已有的历史报错要留着（追加而不是覆盖）；不在 executing 的再点返回 false
	if _, err := pool.Exec(ctx, `UPDATE change_ticket SET status = 'executing', exec_error = $1 WHERE id = $2`, "已有说明", id); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.RecoverOne(ctx, id); !ok {
		t.Fatal("recover again")
	}
	// E'\n' 会落成反斜杠 + n 两个字符（verifier 的转义），这里按那个字面量断言
	if got, _ = s.Get(ctx, id); !strings.Contains(got.ExecError, "结果未定") ||
		!strings.Contains(got.ExecError, "已有说明") || got.ExecError == "已有说明" {
		t.Fatalf("recovered note must keep the old error too, got %q", got.ExecError)
	}
	if ok, err := s.RecoverOne(ctx, id); err != nil || ok {
		t.Fatalf("recover non-executing: ok = %v, err = %v", ok, err)
	}
	if ok, err := s.RecoverOne(ctx, 999999); err != nil || ok {
		t.Fatalf("recover missing: ok = %v, err = %v", ok, err)
	}
	// 推回后可以再执行
	if ok, _ := s.BeginExecute(ctx, id); !ok {
		t.Fatal("re-execute after recover")
	}
	_ = s.FinishExecute(ctx, id, 1, 1, "", false)
}

// 「核实未生效、无需回滚」：只认前向结果未定的 failed / rollback_failed，
// 标成 rolled_back 后批次里的前序才能回滚。
func TestChangeTicketStore_SkipRollback(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	seedID := seedTicket(t, pool, s, 0)
	var uid, dsID int64
	if err := pool.QueryRow(ctx, `SELECT user_id, datasource_id FROM change_ticket WHERE id = $1`, seedID).Scan(&uid, &dsID); err != nil {
		t.Fatalf("seed lookup: %v", err)
	}
	mk := func(sql string) model.ChangeTicket {
		return model.ChangeTicket{UserID: uid, DatasourceID: dsID, Database: "shop", Title: "t", SQLText: sql, RollbackSQL: "SELECT 1"}
	}
	ids, _, err := s.CreateBatch(ctx, []model.ChangeTicket{mk("UPDATE a SET x = 1"), mk("ALTER TABLE cfg ADD COLUMN c INT")})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		_ = s.Approve(ctx, id, 7, "")
	}
	// 第 1 张执行成功；第 2 张超时、结果未定
	if ok, _ := s.BeginExecute(ctx, ids[0]); !ok {
		t.Fatal("begin seq 1")
	}
	_ = s.FinishExecute(ctx, ids[0], 1, 1, "", false)
	if ok, _ := s.BeginExecute(ctx, ids[1]); !ok {
		t.Fatal("begin seq 2")
	}
	_ = s.FinishExecute(ctx, ids[1], 0, 1, "context deadline exceeded", true)

	// 已执行成功的不能标记；不存在的 404 口径
	if err := s.SkipRollback(ctx, ids[0], 7, "x"); !errors.Is(err, ErrTicketState) {
		t.Fatalf("skip executed: %v", err)
	}
	if err := s.SkipRollback(ctx, 999999, 7, "x"); !errors.Is(err, ErrTicketNotFound) {
		t.Fatalf("skip missing: %v", err)
	}
	// 后序结果未定，前序回滚不了
	if ok, _ := s.BeginRollback(ctx, ids[0], 7); ok {
		t.Fatal("seq 1 must not roll back while seq 2 is unknown")
	}
	if err := s.SkipRollback(ctx, ids[1], 7, "查过，列不存在"); err != nil {
		t.Fatalf("skip: %v", err)
	}
	got, _ := s.Get(ctx, ids[1])
	if got.Status != model.TicketRolledBack || !strings.Contains(got.RollbackError, "无需回滚") ||
		!strings.Contains(got.RollbackError, "查过") || got.RollbackBy == nil || *got.RollbackBy != 7 {
		t.Fatalf("ticket = %+v", got)
	}
	// 重复标记：状态已变
	if err := s.SkipRollback(ctx, ids[1], 7, "x"); !errors.Is(err, ErrTicketState) {
		t.Fatalf("skip twice: %v", err)
	}
	if ok, _ := s.BeginRollback(ctx, ids[0], 7); !ok {
		t.Fatal("seq 1 must roll back after seq 2 is skipped")
	}
	_ = s.FinishRollback(ctx, ids[0], 7, 0, "")

	// 回滚失败且前向结果未定的也可以标记
	third, _, err := s.CreateBatch(ctx, []model.ChangeTicket{mk("UPDATE a SET x = 1"), mk("ALTER TABLE cfg ADD COLUMN d INT")})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range third {
		_ = s.Approve(ctx, id, 7, "")
	}
	if ok, _ := s.BeginExecute(ctx, third[0]); !ok {
		t.Fatal("begin")
	}
	_ = s.FinishExecute(ctx, third[0], 1, 1, "", false)
	if ok, _ := s.BeginExecute(ctx, third[1]); !ok {
		t.Fatal("begin")
	}
	_ = s.FinishExecute(ctx, third[1], 0, 1, "context deadline exceeded", true)
	if ok, _ := s.BeginRollback(ctx, third[1], 7); !ok {
		t.Fatal("begin rollback")
	}
	_ = s.FinishRollback(ctx, third[1], 7, 0, "Error 1091: can't drop")
	got, _ = s.Get(ctx, third[1])
	if got.Status != model.TicketRollbackFailed {
		t.Fatalf("status = %s", got.Status)
	}
	// 普通 failed（结果确定没生效）不在列
	plain := seedTicket(t, pool, s, 1)
	_ = s.Approve(ctx, plain, 7, "")
	if ok, _ := s.BeginExecute(ctx, plain); !ok {
		t.Fatal("begin")
	}
	_ = s.FinishExecute(ctx, plain, 0, 1, "Error 1064", false)
	if err := s.SkipRollback(ctx, plain, 7, "x"); !errors.Is(err, ErrTicketState) {
		t.Fatalf("skip plain failed: %v", err)
	}
	if err := s.SkipRollback(ctx, third[1], 7, "d 列本来就不存在"); err != nil {
		t.Fatalf("skip rollback_failed: %v", err)
	}
	if got, _ = s.Get(ctx, third[1]); got.Status != model.TicketRolledBack {
		t.Fatalf("status = %s", got.Status)
	}
}

// 快照与回滚来源能落库、能读回；执行成功后可以补写（INSERT 的主键只有执行后才知道）。
func TestChangeTicketStore_SnapshotAndGeneratedRollback(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 6)

	// 提交时带上快照（JSONB）与来源标记
	snap := []byte(`{"kind":"sql","meta":{"table":"a","key":["id"]}}`)
	var uid, dsID int64
	if err := pool.QueryRow(ctx, `SELECT user_id, datasource_id FROM change_ticket WHERE id = $1`, id).Scan(&uid, &dsID); err != nil {
		t.Fatalf("read ids: %v", err)
	}
	ids, _, err := s.CreateBatch(ctx, []model.ChangeTicket{{
		UserID: uid, DatasourceID: dsID, Database: "shop", Title: "t2",
		SQLText: "INSERT INTO a (v) VALUES (1)", RollbackSource: model.RollbackNone, Snapshot: snap,
	}})
	if err != nil {
		t.Fatalf("create with snapshot: %v", err)
	}
	got, err := s.Get(ctx, ids[0])
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	// JSONB 会被规范化（键序、空格），只校验语义
	if got.RollbackSource != model.RollbackNone || !strings.Contains(string(got.Snapshot), `"kind"`) ||
		!strings.Contains(string(got.Snapshot), `"sql"`) {
		t.Fatalf("ticket = %+v snapshot=%s", got, got.Snapshot)
	}

	// 未执行（pending）时不允许补写回滚：那时还没有主键可删
	if err := s.UpdateRollback(ctx, ids[0], "DELETE FROM a WHERE id = 1", model.RollbackAuto, nil); !errors.Is(err, ErrTicketState) {
		t.Fatalf("pending must reject update rollback, got %v", err)
	}

	// 执行成功之后补写
	if err := s.Approve(ctx, ids[0], 7, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if ok, err := s.BeginExecute(ctx, ids[0]); err != nil || !ok {
		t.Fatalf("begin execute: %v %v", ok, err)
	}
	if err := s.FinishExecute(ctx, ids[0], 1, 5, "", false); err != nil {
		t.Fatalf("finish execute: %v", err)
	}
	if err := s.UpdateRollback(ctx, ids[0], "DELETE FROM a WHERE id = 11", model.RollbackAuto, nil); err != nil {
		t.Fatalf("update rollback: %v", err)
	}
	got, err = s.Get(ctx, ids[0])
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	if got.RollbackSource != model.RollbackAuto || got.RollbackSQL != "DELETE FROM a WHERE id = 11" {
		t.Fatalf("after update: %+v", got)
	}
	// 快照不会被空值覆盖
	if len(got.Snapshot) == 0 {
		t.Fatal("snapshot must be kept")
	}
}
