package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// seedTicket 建一个用户、一个数据源和一张 pending 工单（n 条语句），返回父单 id。
//
// 每张工单各建一对用户 / 数据源：用户名与数据源名都唯一，
// 一个用例里建两张工单时复用同一对会撞唯一键。
func seedTicket(t *testing.T, pool *pgxpool.Pool, s *ChangeTicketStore, n int, sqls ...string) int64 {
	t.Helper()
	if len(sqls) == 0 {
		sqls = []string{"UPDATE a SET x = 1"}
	}
	ctx := context.Background()
	var uid, dsID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO app_user (username, password_hash, role) VALUES ($1, 'x', 'developer') RETURNING id`,
		"tkt_u_"+strconv.Itoa(n),
	).Scan(&uid); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port, db_name, password) VALUES ($1, 'mysql', 'h', 1, '', '') RETURNING id`,
		"tkt_ds_"+strconv.Itoa(n),
	).Scan(&dsID); err != nil {
		t.Fatalf("seed datasource: %v", err)
	}
	tk := &model.ChangeTicket{
		UserID: uid, DatasourceID: dsID, Database: "shop",
		Description: "t", SQLText: strings.Join(sqls, ";\n"),
	}
	for _, sql := range sqls {
		tk.Items = append(tk.Items, model.ChangeTicketItem{SQLText: sql, RollbackSQL: "UPDATE a SET x = 0"})
	}
	id, err := s.CreateTicket(ctx, tk)
	if err != nil {
		t.Fatalf("create ticket: %v", err)
	}
	return id
}

// mustUID / mustDSID 从已有工单反查 user / datasource：
// seedTicket 会把它们用完就丢，而构造带额外字段的工单需要它们。
func mustUID(t *testing.T, pool *pgxpool.Pool, ticketID int64) int64 {
	t.Helper()
	var uid int64
	if err := pool.QueryRow(context.Background(),
		`SELECT user_id FROM change_ticket WHERE id = $1`, ticketID).Scan(&uid); err != nil {
		t.Fatalf("lookup uid: %v", err)
	}
	return uid
}

func mustDSID(t *testing.T, pool *pgxpool.Pool, ticketID int64) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(),
		`SELECT datasource_id FROM change_ticket WHERE id = $1`, ticketID).Scan(&id); err != nil {
		t.Fatalf("lookup datasource id: %v", err)
	}
	return id
}

// seedSeq 是 seedScheduled 用的计数器。
//
// seedTicket 的 n 参数决定用户名与数据源名后缀，重复会撞唯一键。
// 已有用例用了 0..9，这里从 1000 起编号，避开它们。
var seedSeq int

func nextSeq(t *testing.T) int {
	t.Helper()
	seedSeq++
	return 1000 + seedSeq
}

// seedScheduled 建一张带计划时间的工单；approve 为真时同时审批通过（推到 approved）。
func seedScheduled(t *testing.T, pool *pgxpool.Pool, s *ChangeTicketStore, at time.Time, approve bool) int64 {
	t.Helper()
	ctx := context.Background()
	id := seedTicket(t, pool, s, nextSeq(t), "UPDATE a SET x = 1")
	if _, err := pool.Exec(ctx, `UPDATE change_ticket SET scheduled_at = $2 WHERE id = $1`, id, at.UTC()); err != nil {
		t.Fatalf("set scheduled_at: %v", err)
	}
	if approve {
		if err := s.Approve(ctx, id, 1, "ok"); err != nil {
			t.Fatalf("approve scheduled ticket: %v", err)
		}
	}
	return id
}

// ---------- 准备 / 断言辅助 ----------
//
// 「本该成功」的准备步骤一律走这些 helper：出错当场失败并带上 id，
// 而不是在离根因很远的地方以「状态不对」失败。故意期望被拒的调用不经过它们。

// mustGet 读父单（含子单），出错即失败。
func mustGet(t *testing.T, s *ChangeTicketStore, id int64) *model.ChangeTicket {
	t.Helper()
	got, err := s.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get ticket %d: %v", id, err)
	}
	return got
}

// mustItems 按执行顺序列出子单，出错即失败。
func mustItems(t *testing.T, s *ChangeTicketStore, id int64) []model.ChangeTicketItem {
	t.Helper()
	items, err := s.ListItems(context.Background(), id)
	if err != nil {
		t.Fatalf("list items of ticket %d: %v", id, err)
	}
	return items
}

// mustBegin 断言一次占位成功。
func mustBegin(t *testing.T, ok bool, err error, what string) {
	t.Helper()
	if err != nil || !ok {
		t.Fatalf("%s: ok = %v, err = %v", what, ok, err)
	}
}

// mustDone 断言一次本该成功的调用没有报错。
func mustDone(t *testing.T, err error, what string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// mustExec 直接改库造状态（模拟崩溃残留等），失败即报，免得下游断言指向别处。
func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// execItem 占位并落一条子单的执行结果（affected / execErr / unknown 见 FinishItemExecute）。
func execItem(t *testing.T, s *ChangeTicketStore, itemID int64, affected int64, execErr string, unknown bool) {
	t.Helper()
	ok, err := s.BeginItemExecute(context.Background(), itemID)
	mustBegin(t, ok, err, fmt.Sprintf("BeginItemExecute item %d", itemID))
	mustDone(t, s.FinishItemExecute(context.Background(), itemID, affected, 1, execErr, unknown),
		fmt.Sprintf("FinishItemExecute item %d", itemID))
}

// approveAndBegin 审批并占住父单执行权：pending → approved → executing。
func approveAndBegin(t *testing.T, s *ChangeTicketStore, id int64) {
	t.Helper()
	ctx := context.Background()
	mustDone(t, s.Approve(ctx, id, 7, ""), "approve")
	ok, err := s.BeginTicketExecute(ctx, id)
	mustBegin(t, ok, err, "BeginTicketExecute")
}

// runAll 把一张工单从头跑到全部执行成功：
// Approve → BeginTicketExecute → 逐条 Begin/FinishItemExecute → FinishTicketExecute。
// 每条子单都按 affected 落结果。
func runAll(t *testing.T, s *ChangeTicketStore, id int64, items []model.ChangeTicketItem, affected int64) {
	t.Helper()
	approveAndBegin(t, s, id)
	for _, it := range items {
		execItem(t, s, it.ID, affected, "", false)
	}
	mustDone(t, s.FinishTicketExecute(context.Background(), id), "FinishTicketExecute")
}

// soleItem 返回工单唯一一条子单的 id（只用于确定是单语句的工单；多语句工单用 mustItems）。
func soleItem(t *testing.T, s *ChangeTicketStore, id int64) int64 {
	t.Helper()
	items := mustItems(t, s, id)
	if len(items) != 1 {
		t.Fatalf("ticket %d has %d items, want 1", id, len(items))
	}
	return items[0].ID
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
	ok, err := s.BeginTicketExecute(ctx, id)
	if err != nil || !ok {
		t.Fatalf("BeginTicketExecute = %v, %v", ok, err)
	}
	ok, err = s.BeginItemExecute(ctx, soleItem(t, s, id))
	if err != nil || !ok {
		t.Fatalf("first BeginItemExecute = %v, %v", ok, err)
	}
	// 执行中再点一次：抢占失败，不会执行第二遍
	ok, err = s.BeginItemExecute(ctx, soleItem(t, s, id))
	if err != nil || ok {
		t.Fatalf("second BeginItemExecute must fail, got %v, %v", ok, err)
	}
	if err := s.FinishItemExecute(ctx, soleItem(t, s, id), 12, 34, "", false); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := s.FinishTicketExecute(ctx, id); err != nil {
		t.Fatalf("finish ticket: %v", err)
	}
	got := mustGet(t, s, id)
	if got.Status != model.TicketExecuted || got.Items[0].AffectedRows != 12 || got.Items[0].ExecutedAt == nil {
		t.Fatalf("unexpected ticket: %+v", got)
	}
}

// 回滚只能一次，且只有 executed 能回滚。
func TestChangeTicketStore_RollbackOnce(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)
	items := mustItems(t, s, id)

	// 未执行不能回滚
	ok, err := s.BeginItemRollback(ctx, items[0].ID, 7)
	if err != nil || ok {
		t.Fatalf("rollback before execute must fail, got %v, %v", ok, err)
	}

	runAll(t, s, id, items, 1)

	ok, err = s.BeginTicketRollback(ctx, id, 7)
	if err != nil || !ok {
		t.Fatalf("first BeginTicketRollback = %v, %v", ok, err)
	}
	ok, err = s.BeginItemRollback(ctx, items[0].ID, 7)
	if err != nil || !ok {
		t.Fatalf("first BeginItemRollback = %v, %v", ok, err)
	}
	ok, err = s.BeginItemRollback(ctx, items[0].ID, 8)
	if err != nil || ok {
		t.Fatalf("second BeginItemRollback must fail, got %v, %v", ok, err)
	}
	if err := s.FinishItemRollback(ctx, items[0].ID, 7, 3, ""); err != nil {
		t.Fatalf("finish rollback: %v", err)
	}
	if err := s.FinishTicketRollback(ctx, id, 7, 3, ""); err != nil {
		t.Fatalf("finish ticket rollback: %v", err)
	}
	got := mustGet(t, s, id)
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
	ok, err := s.BeginItemExecute(ctx, soleItem(t, s, id))
	if err != nil || ok {
		t.Fatalf("BeginItemExecute on pending must fail, got %v, %v", ok, err)
	}
	if err := s.FinishItemExecute(ctx, soleItem(t, s, id), 0, 5, "boom", false); !errors.Is(err, ErrTicketState) {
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
	item2 := soleItem(t, s, id2)
	approveAndBegin(t, s, id2)
	execItem(t, s, item2, 0, "Error 1064: syntax", false)
	mustDone(t, s.FinishTicketExecute(ctx, id2), "FinishTicketExecute")
	got := mustGet(t, s, id2)
	if got.Status != model.TicketFailed || got.Items[0].ExecError != "Error 1064: syntax" {
		t.Fatalf("unexpected ticket: %+v", got)
	}

	// 启动恢复：子单 executing → approved，父单按子单重算成 failed
	mustExec(t, pool, `UPDATE change_ticket_item SET status = 'executing' WHERE id = $1`, item2)
	mustExec(t, pool, `UPDATE change_ticket SET status = 'executing' WHERE id = $1`, id2)
	n, err := s.RecoverStuck(ctx)
	if err != nil || n != 1 {
		t.Fatalf("RecoverStuck = %d, %v", n, err)
	}
	got = mustGet(t, s, id2)
	if got.Status != model.TicketFailed || got.Items[0].Status != model.TicketApproved {
		t.Fatalf("after recover parent = %s item = %s", got.Status, got.Items[0].Status)
	}
}

// 回滚失败可以重试：同一进程内并发重试只有一个能进，成功后不能再回滚。
func TestChangeTicketStore_RollbackRetry(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)
	items := mustItems(t, s, id)
	it := items[0].ID
	runAll(t, s, id, items, 1)

	// 第一次回滚失败
	ok, err := s.BeginTicketRollback(ctx, id, 7)
	mustBegin(t, ok, err, "first BeginTicketRollback")
	ok, err = s.BeginItemRollback(ctx, it, 7)
	mustBegin(t, ok, err, "first BeginItemRollback")
	if ok, _ := s.BeginItemRollback(ctx, it, 8); ok {
		s.unlockRollback(it)
		t.Fatal("concurrent rollback must be rejected")
	}
	if err := s.FinishItemRollback(ctx, it, 7, 0, "Error 1451: foreign key"); err != nil {
		t.Fatalf("finish rollback: %v", err)
	}
	if err := s.FinishTicketRollback(ctx, id, 7, 0, "Error 1451: foreign key"); err != nil {
		t.Fatalf("finish ticket rollback: %v", err)
	}
	got := mustGet(t, s, id)
	if got.Status != model.TicketRollbackFailed || got.RollbackError == "" ||
		got.Items[0].Status != model.TicketRollbackFailed || got.Items[0].RollbackError == "" {
		t.Fatalf("unexpected ticket: %+v", got)
	}

	// 重试成功
	ok, err = s.BeginTicketRollback(ctx, id, 8)
	mustBegin(t, ok, err, "BeginTicketRollback on rollback_failed")
	ok, err = s.BeginItemRollback(ctx, it, 8)
	mustBegin(t, ok, err, "BeginItemRollback on rollback_failed item")
	// 占位未释放时，另一个人的重试会被进程内占位挡住（rollback_at 已写、
	// 数据库条件拦不住，只能靠 rollbackBusy）
	if ok, _ := s.BeginItemRollback(ctx, it, 9); ok {
		s.unlockRollback(it)
		t.Fatal("rollback in flight must not be taken by another caller")
	}
	// 落结果只认本次占位人（8），拿 7 去落会被状态校验挡下
	if err := s.FinishItemRollback(ctx, it, 7, 3, ""); !errors.Is(err, ErrTicketState) {
		t.Fatalf("finish by non-claimant: want ErrTicketState, got %v", err)
	}
	if err := s.FinishItemRollback(ctx, it, 8, 3, ""); err != nil {
		t.Fatalf("finish retry: %v", err)
	}
	if err := s.FinishTicketRollback(ctx, id, 8, 3, ""); err != nil {
		t.Fatalf("finish ticket rollback: %v", err)
	}
	got = mustGet(t, s, id)
	if got.Status != model.TicketRolledBack || got.RollbackAffectedRows != 3 || got.RollbackError != "" {
		t.Fatalf("unexpected ticket after retry: %+v", got)
	}
	if got.RollbackBy == nil || *got.RollbackBy != 8 {
		t.Fatalf("rollback_by must be the retrying operator, got %+v", got.RollbackBy)
	}
	// 已回滚的不能再回滚；占位已释放（不会因为残留锁而误报 busy）
	ok, err = s.BeginItemRollback(ctx, it, 8)
	if err != nil || ok {
		t.Fatalf("rolled_back must not roll back again: ok = %v, err = %v, ticket %+v", ok, err, mustGet(t, s, id))
	}
	ok, err = s.BeginTicketRollback(ctx, id, 8)
	if err != nil || ok {
		t.Fatalf("rolled_back parent must not be claimable again: ok = %v, err = %v", ok, err)
	}
}

// 首次回滚已占位、但结果落库失败：工单停在 executed 且 rollback_at 为空，
// 仍可再次占位（0285b3f 之前会永久卡死），占位也确实被释放。
func TestChangeTicketStore_RollbackReclaimAfterPersistFailure(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)
	items := mustItems(t, s, id)
	it := items[0].ID
	runAll(t, s, id, items, 1)

	ok, err := s.BeginTicketRollback(ctx, id, 7)
	mustBegin(t, ok, err, "first BeginTicketRollback")
	ok, err = s.BeginItemRollback(ctx, it, 7)
	mustBegin(t, ok, err, "first BeginItemRollback")
	// 已取消的 ctx：落库在触库前就失败，等价于「语句跑完、结果没记上」
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.FinishItemRollback(cctx, it, 7, 0, ""); err == nil {
		t.Fatal("finish with canceled ctx must fail")
	}
	got := mustGet(t, s, id)
	if got.Status != model.TicketExecuted || got.Items[0].RollbackAt != nil {
		t.Fatalf("ticket must stay executed with rollback_at NULL: %+v", got)
	}
	// 父单落结果也失败：rollback_at 同样为空，仍可再次占位
	if err := s.FinishTicketRollback(cctx, id, 7, 0, ""); err == nil {
		t.Fatal("finish ticket with canceled ctx must fail")
	}
	ok, err = s.BeginTicketRollback(ctx, id, 8)
	mustBegin(t, ok, err, "BeginTicketRollback after persist failure")
	ok, err = s.BeginItemRollback(ctx, it, 8)
	mustBegin(t, ok, err, "BeginItemRollback after persist failure")
	if err := s.FinishItemRollback(ctx, it, 8, 3, ""); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if err := s.FinishTicketRollback(ctx, id, 8, 3, ""); err != nil {
		t.Fatalf("retry ticket rollback: %v", err)
	}
	got = mustGet(t, s, id)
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
	plainItem := soleItem(t, s, plain)
	approveAndBegin(t, s, plain)
	execItem(t, s, plainItem, 0, "Error 1064", false)
	mustDone(t, s.FinishTicketExecute(ctx, plain), "FinishTicketExecute")
	if got := mustGet(t, s, plain); got.Items[0].ExecUnknown {
		t.Fatalf("plain failure must not be flagged unknown: %+v", got)
	}
	// 父单 failed 且没有结果未定的子单：整单不可回滚；子单也不可
	if ok, err := s.BeginTicketRollback(ctx, plain, 7); err != nil || ok {
		s.unlockClaim(plain)
		t.Fatalf("plain failed parent must not roll back: ok = %v, err = %v", ok, err)
	}
	if ok, err := s.BeginItemRollback(ctx, plainItem, 7); err != nil || ok {
		s.unlockRollback(plainItem)
		t.Fatalf("plain failed must not roll back: ok = %v, err = %v", ok, err)
	}

	unknown := seedTicket(t, pool, s, 1)
	unknownItem := soleItem(t, s, unknown)
	approveAndBegin(t, s, unknown)
	execItem(t, s, unknownItem, 0, "context deadline exceeded", true)
	mustDone(t, s.FinishTicketExecute(ctx, unknown), "FinishTicketExecute")
	got := mustGet(t, s, unknown)
	if got.Status != model.TicketFailed || !got.Items[0].ExecUnknown {
		t.Fatalf("want failed + exec_unknown, got %+v", got)
	}
	ok, err := s.BeginTicketRollback(ctx, unknown, 7)
	mustBegin(t, ok, err, "BeginTicketRollback on unknown-outcome failure")
	ok, err = s.BeginItemRollback(ctx, unknownItem, 7)
	mustBegin(t, ok, err, "BeginItemRollback on unknown-outcome item")
	if err := s.FinishItemRollback(ctx, unknownItem, 7, 2, ""); err != nil {
		t.Fatalf("finish rollback: %v", err)
	}
	if err := s.FinishTicketRollback(ctx, unknown, 7, 2, ""); err != nil {
		t.Fatalf("finish ticket rollback: %v", err)
	}
	if got = mustGet(t, s, unknown); got.Status != model.TicketRolledBack {
		t.Fatalf("want rolled_back, got %+v", got)
	}
}

// 不存在的工单 / 子单：返回 false 而不是 error（占位 UPDATE 0 行的同一口径）。
// LockTicket 对同一张工单互斥，UnlockTicket 后可再次占位。
func TestChangeTicketStore_MissingAndLockTicket(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	if ok, err := s.BeginTicketExecute(ctx, 999999); ok || err != nil {
		t.Fatalf("nonexistent ticket execute = %v, %v", ok, err)
	}
	if ok, err := s.BeginItemExecute(ctx, 999999); ok || err != nil {
		t.Fatalf("nonexistent item execute = %v, %v", ok, err)
	}
	if ok, err := s.BeginTicketRollback(ctx, 999999, 7); ok || err != nil {
		t.Fatalf("nonexistent ticket rollback = %v, %v", ok, err)
	}
	if ok, err := s.BeginItemRollback(ctx, 999999, 7); ok || err != nil {
		t.Fatalf("nonexistent item rollback = %v, %v", ok, err)
	}

	if !s.LockTicket(1) || s.LockTicket(1) {
		t.Fatal("same ticket must be mutually exclusive")
	}
	s.UnlockTicket(1)
	if !s.LockTicket(1) {
		t.Fatal("lock must be reusable after unlock")
	}
	s.UnlockTicket(1)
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

	// 第一次是存储错误、重试时得到状态不符：那是真实结论，返回它而不是第一次的错误
	first := errors.New("first")
	err := persistRetry(context.Background(), func(context.Context) error {
		calls++
		if calls == 1 {
			return first
		}
		return ErrTicketState
	})
	if !errors.Is(err, ErrTicketState) {
		t.Fatalf("retry ending in ErrTicketState: err = %v", err)
	}

	// 两次都失败：返回第一次的错误
	calls = 0
	err = persistRetry(context.Background(), func(context.Context) error {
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
func TestChangeTicketStore_RecoverItem(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)
	it := soleItem(t, s, id)
	approveAndBegin(t, s, id)
	ok, err := s.BeginItemExecute(ctx, it)
	mustBegin(t, ok, err, "BeginItemExecute")

	// 有人在执行：不重置
	if ok, err := s.RecoverItem(ctx, it); err != nil || ok {
		t.Fatalf("recover while executing: ok = %v, err = %v", ok, err)
	}
	// 落库失败（ctx 取消，不会重试）：状态停在 executing
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.FinishItemExecute(cctx, it, 1, 1, "", false); err == nil {
		t.Fatal("finish with cancelled ctx must fail")
	}
	got := mustGet(t, s, id)
	if got.Status != model.TicketExecuting || got.Items[0].Status != model.TicketExecuting {
		t.Fatalf("parent = %s item = %s, want executing", got.Status, got.Items[0].Status)
	}
	// 执行遍历到此结束，handler 解除 BeginTicketExecute 的占位（子单仍卡在 executing）
	if err := s.FinishTicketExecute(ctx, id); err != nil {
		t.Fatal(err)
	}

	ok, err = s.RecoverItem(ctx, it)
	mustBegin(t, ok, err, "RecoverItem")
	got = mustGet(t, s, id)
	if got.Status != model.TicketFailed || got.Items[0].Status != model.TicketApproved ||
		!strings.Contains(got.Items[0].ExecError, "结果未定") {
		t.Fatalf("recovered = %s %+v", got.Status, got.Items)
	}
	// 已有的历史报错要留着（追加而不是覆盖）；不在 executing 的再点返回 false
	mustExec(t, pool, `UPDATE change_ticket_item SET status = 'executing', exec_error = $1 WHERE id = $2`, "已有说明", it)
	ok, err = s.RecoverItem(ctx, it)
	mustBegin(t, ok, err, "RecoverItem again")
	if got = mustGet(t, s, id); !strings.Contains(got.Items[0].ExecError, "结果未定") ||
		!strings.Contains(got.Items[0].ExecError, "已有说明") || got.Items[0].ExecError == "已有说明" {
		t.Fatalf("recovered note must keep the old error too, got %q", got.Items[0].ExecError)
	}
	if ok, err := s.RecoverItem(ctx, it); err != nil || ok {
		t.Fatalf("recover non-executing: ok = %v, err = %v", ok, err)
	}
	if ok, err := s.RecoverItem(ctx, 999999); err != nil || ok {
		t.Fatalf("recover missing: ok = %v, err = %v", ok, err)
	}
	// 推回后父单 failed，可以续跑（failed 的子单被推回 approved，再执行）
	ok, err = s.BeginTicketExecute(ctx, id)
	mustBegin(t, ok, err, "BeginTicketExecute after recover")
	execItem(t, s, it, 1, "", false)
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")
}

// RecoverItem 的父单顺手重算：父单停在 executing、recover 后已没有 executing 的子单时，
// 父单按子单重算（这里 [executed, approved] → partial_failed），不用等 handler 再调 FinishTicketExecute。
func TestChangeTicketStore_RecoverItemRecalculatesParent(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items := mustItems(t, s, id)
	approveAndBegin(t, s, id)
	execItem(t, s, items[0].ID, 1, "", false)
	ok, err := s.BeginItemExecute(ctx, items[1].ID)
	mustBegin(t, ok, err, "BeginItemExecute item 2")
	// 第 2 条跑完但结果没记上：子单停在 executing，父单还停在 executing
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.FinishItemExecute(cctx, items[1].ID, 1, 1, "", false); err == nil {
		t.Fatal("finish with cancelled ctx must fail")
	}
	got := mustGet(t, s, id)
	if got.Status != model.TicketExecuting || got.Items[1].Status != model.TicketExecuting {
		t.Fatalf("before recover parent = %s item = %s, want executing", got.Status, got.Items[1].Status)
	}

	ok, err = s.RecoverItem(ctx, items[1].ID)
	mustBegin(t, ok, err, "RecoverItem")
	got = mustGet(t, s, id)
	if got.Status != model.TicketPartialFailed || got.Items[1].Status != model.TicketApproved ||
		!strings.Contains(got.Items[1].ExecError, "结果未定") {
		t.Fatalf("after recover parent = %s items = %+v", got.Status, got.Items)
	}
	// 执行遍历结束：handler 一定调 FinishTicketExecute 解除占位（父单已被重算成 partial_failed，
	// 这次调用本身会返回 ErrTicketState，只起解锁作用）
	if err := s.FinishTicketExecute(ctx, id); !errors.Is(err, ErrTicketState) {
		t.Fatalf("FinishTicketExecute after recalculation = %v, want ErrTicketState", err)
	}
	// 重算后照常续跑
	ok, err = s.BeginTicketExecute(ctx, id)
	mustBegin(t, ok, err, "BeginTicketExecute after recover")
	execItem(t, s, items[1].ID, 1, "", false)
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")
	if got = mustGet(t, s, id); got.Status != model.TicketExecuted {
		t.Fatalf("status after resume = %s, want executed", got.Status)
	}
}

// RefreshStatus 只动 executing 的父单：有 executing 子单 → executing；没有 → 按子单重算；
// 非 executing 的父单返回 false 且不改。
func TestChangeTicketStore_RefreshStatus(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items := mustItems(t, s, id)

	// 非 executing（pending）：不改、返回 false
	ok, err := s.RefreshStatus(ctx, id)
	if err != nil || ok {
		t.Fatalf("refresh pending ticket: ok = %v, err = %v", ok, err)
	}
	if got := mustGet(t, s, id); got.Status != model.TicketPending {
		t.Fatalf("pending ticket must stay pending, got %s", got.Status)
	}

	approveAndBegin(t, s, id)
	execItem(t, s, items[0].ID, 1, "", false)
	// 第 2 条跑完但结果没记上：停在 executing
	ok, err = s.BeginItemExecute(ctx, items[1].ID)
	mustBegin(t, ok, err, "BeginItemExecute item 2")
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.FinishItemExecute(cctx, items[1].ID, 1, 1, "", false); err == nil {
		t.Fatal("finish with cancelled ctx must fail")
	}

	// 还有 executing 的子单：父单保持 executing
	ok, err = s.RefreshStatus(ctx, id)
	mustBegin(t, ok, err, "RefreshStatus with executing item")
	if got := mustGet(t, s, id); got.Status != model.TicketExecuting {
		t.Fatalf("parent = %s, want executing", got.Status)
	}

	// 子单结果落了（失败），父单仍停在 executing：重算成 partial_failed
	if err := s.FinishItemExecute(ctx, items[1].ID, 0, 1, "boom", false); err != nil {
		t.Fatalf("finish item 2: %v", err)
	}
	ok, err = s.RefreshStatus(ctx, id)
	mustBegin(t, ok, err, "RefreshStatus without executing item")
	got := mustGet(t, s, id)
	if got.Status != model.TicketPartialFailed {
		t.Fatalf("parent = %s, want partial_failed", got.Status)
	}

	// 已不是 executing：返回 false 且状态不变
	ok, err = s.RefreshStatus(ctx, id)
	if err != nil || ok {
		t.Fatalf("refresh non-executing ticket: ok = %v, err = %v", ok, err)
	}
	if got = mustGet(t, s, id); got.Status != model.TicketPartialFailed {
		t.Fatalf("status = %s, want partial_failed", got.Status)
	}
}

// FinishTicketExecute 只在父单仍是 executing 时写：其它状态返回 ErrTicketState。
func TestChangeTicketStore_FinishTicketExecuteGuard(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0)

	if err := s.FinishTicketExecute(ctx, id); !errors.Is(err, ErrTicketState) {
		t.Fatalf("finish non-executing ticket: want ErrTicketState, got %v", err)
	}
	if got := mustGet(t, s, id); got.Status != model.TicketPending {
		t.Fatalf("status = %s, want pending", got.Status)
	}
	// 不存在的父单同样是 0 行，按「不存在」报
	if err := s.FinishTicketExecute(ctx, 999999); !errors.Is(err, ErrTicketNotFound) {
		t.Fatalf("finish missing ticket: want ErrTicketNotFound, got %v", err)
	}

	// 占位之后才能落：子单都还是 approved（一条没跑）→ failed
	approveAndBegin(t, s, id)
	if err := s.FinishTicketExecute(ctx, id); err != nil {
		t.Fatalf("finish executing ticket: %v", err)
	}
	if got := mustGet(t, s, id); got.Status != model.TicketFailed {
		t.Fatalf("status = %s, want failed", got.Status)
	}
}

// 执行失败后自动回滚：已生效的子单全部撤回、没有 executed 留下时，父单派生成 rolled_back
// （不是 failed）；还有 executed 没撤掉时仍是 partial_failed。
func TestChangeTicketStore_DerivedStatusAfterAutoRollback(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items := mustItems(t, s, id)
	approveAndBegin(t, s, id)
	execItem(t, s, items[0].ID, 1, "", false)
	execItem(t, s, items[1].ID, 0, "Error 1054: Unknown column 'y'", false)

	// 自动回滚第 1 条（第 2 条普通 failed，没有可回滚的内容）
	rollbackItem(t, s, items[0].ID)
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")
	if got := mustGet(t, s, id); got.Status != model.TicketRolledBack {
		t.Fatalf("status = %s, want rolled_back", got.Status)
	}

	// 两条都生效、只撤了一条：partial_failed，手动整单回滚的入口还在
	id2 := seedTicket(t, pool, s, 1, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items2 := mustItems(t, s, id2)
	approveAndBegin(t, s, id2)
	execItem(t, s, items2[0].ID, 1, "", false)
	execItem(t, s, items2[1].ID, 1, "", false)
	rollbackItem(t, s, items2[1].ID)
	mustDone(t, s.FinishTicketExecute(ctx, id2), "FinishTicketExecute")
	if got := mustGet(t, s, id2); got.Status != model.TicketPartialFailed {
		t.Fatalf("status = %s, want partial_failed", got.Status)
	}
	// 之后的整单回滚仍可占位（只撤剩下那条）
	ok, err := s.BeginTicketRollback(ctx, id2, 7)
	mustBegin(t, ok, err, "BeginTicketRollback after partial auto rollback")
}

// rollbackItem 占位并落一条子单的回滚结果（成功）。
func rollbackItem(t *testing.T, s *ChangeTicketStore, itemID int64) {
	t.Helper()
	ctx := context.Background()
	ok, err := s.BeginItemRollback(ctx, itemID, 7)
	mustBegin(t, ok, err, fmt.Sprintf("BeginItemRollback item %d", itemID))
	mustDone(t, s.FinishItemRollback(ctx, itemID, 7, 1, ""), fmt.Sprintf("FinishItemRollback item %d", itemID))
}

// 「核实未生效、无需回滚」：只认前向结果未定的 failed / rollback_failed，
// 标成 rolled_back 后工单里的前序才能回滚。
func TestChangeTicketStore_SkipItemRollback(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	// 一张两条语句的工单：第 1 条执行成功；第 2 条超时、结果未定
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "ALTER TABLE cfg ADD COLUMN c INT")
	items := mustItems(t, s, id)
	if len(items) != 2 {
		t.Fatalf("list items = %d, want 2", len(items))
	}
	approveAndBegin(t, s, id)
	execItem(t, s, items[0].ID, 1, "", false)
	execItem(t, s, items[1].ID, 0, "context deadline exceeded", true)
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")

	// 已执行成功的不能标记；不存在的 404 口径
	if err := s.SkipItemRollback(ctx, items[0].ID, 7, "x"); !errors.Is(err, ErrTicketState) {
		t.Fatalf("skip executed: %v", err)
	}
	if err := s.SkipItemRollback(ctx, 999999, 7, "x"); !errors.Is(err, ErrTicketNotFound) {
		t.Fatalf("skip missing: %v", err)
	}
	// 后序结果未定，前序回滚不了
	if ok, err := s.BeginItemRollback(ctx, items[0].ID, 7); err != nil || ok {
		s.unlockRollback(items[0].ID)
		t.Fatalf("seq 1 must not roll back while seq 2 is unknown: ok = %v, err = %v", ok, err)
	}
	if err := s.SkipItemRollback(ctx, items[1].ID, 7, "查过，列不存在"); err != nil {
		t.Fatalf("skip: %v", err)
	}
	got := mustGet(t, s, id)
	if got.Items[1].Status != model.TicketRolledBack || !strings.Contains(got.Items[1].RollbackError, "无需回滚") ||
		!strings.Contains(got.Items[1].RollbackError, "查过") || got.Items[1].RollbackBy == nil || *got.Items[1].RollbackBy != 7 {
		t.Fatalf("item = %+v", got.Items[1])
	}
	// 重复标记：状态已变
	if err := s.SkipItemRollback(ctx, items[1].ID, 7, "x"); !errors.Is(err, ErrTicketState) {
		t.Fatalf("skip twice: %v", err)
	}
	ok, err := s.BeginItemRollback(ctx, items[0].ID, 7)
	mustBegin(t, ok, err, "BeginItemRollback seq 1 after skip")
	if err := s.FinishItemRollback(ctx, items[0].ID, 7, 0, ""); err != nil {
		t.Fatalf("finish rollback seq 1: %v", err)
	}

	// 回滚失败且前向结果未定的也可以标记
	id2 := seedTicket(t, pool, s, 1, "UPDATE a SET x = 1", "ALTER TABLE cfg ADD COLUMN d INT")
	items2 := mustItems(t, s, id2)
	approveAndBegin(t, s, id2)
	execItem(t, s, items2[0].ID, 1, "", false)
	execItem(t, s, items2[1].ID, 0, "context deadline exceeded", true)
	mustDone(t, s.FinishTicketExecute(ctx, id2), "FinishTicketExecute")
	ok, err = s.BeginTicketRollback(ctx, id2, 7)
	mustBegin(t, ok, err, "BeginTicketRollback")
	ok, err = s.BeginItemRollback(ctx, items2[1].ID, 7)
	mustBegin(t, ok, err, "BeginItemRollback seq 2")
	if err := s.FinishItemRollback(ctx, items2[1].ID, 7, 0, "Error 1091: can't drop"); err != nil {
		t.Fatalf("finish rollback seq 2: %v", err)
	}
	if err := s.FinishTicketRollback(ctx, id2, 7, 0, "Error 1091: can't drop"); err != nil {
		t.Fatalf("finish ticket rollback: %v", err)
	}
	got = mustGet(t, s, id2)
	if got.Items[1].Status != model.TicketRollbackFailed {
		t.Fatalf("status = %s", got.Items[1].Status)
	}
	// 普通 failed（结果确定没生效）不在列
	plain := seedTicket(t, pool, s, 2)
	plainItem := soleItem(t, s, plain)
	approveAndBegin(t, s, plain)
	execItem(t, s, plainItem, 0, "Error 1064", false)
	mustDone(t, s.FinishTicketExecute(ctx, plain), "FinishTicketExecute")
	if err := s.SkipItemRollback(ctx, plainItem, 7, "x"); !errors.Is(err, ErrTicketState) {
		t.Fatalf("skip plain failed: %v", err)
	}
	if err := s.SkipItemRollback(ctx, items2[1].ID, 7, "d 列本来就不存在"); err != nil {
		t.Fatalf("skip rollback_failed: %v", err)
	}
	if got = mustGet(t, s, id2); got.Items[1].Status != model.TicketRolledBack {
		t.Fatalf("status = %s", got.Items[1].Status)
	}
}

// 续跑拒绝「有子单已回滚」：[executed, failed(unknown)] → 第 2 条被标记无需回滚 →
// 父单仍是 partial_failed，但回滚过的工单不能再续跑（只能重新提交）。
func TestChangeTicketStore_ResumeRejectedAfterRollback(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "ALTER TABLE cfg ADD COLUMN c INT")
	items := mustItems(t, s, id)
	approveAndBegin(t, s, id)
	execItem(t, s, items[0].ID, 1, "", false)
	execItem(t, s, items[1].ID, 0, "context deadline exceeded", true)
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")
	if got := mustGet(t, s, id); got.Status != model.TicketPartialFailed {
		t.Fatalf("status = %s, want partial_failed", got.Status)
	}
	// DBA 到目标库核实：第 2 条没生效，标成无需回滚。父单不动（仍是 partial_failed）
	if err := s.SkipItemRollback(ctx, items[1].ID, 7, "查过，列不存在"); err != nil {
		t.Fatalf("skip: %v", err)
	}
	got := mustGet(t, s, id)
	if got.Status != model.TicketPartialFailed || got.Items[1].Status != model.TicketRolledBack {
		t.Fatalf("after skip parent = %s item = %s", got.Status, got.Items[1].Status)
	}
	// 父单状态本身满足续跑条件，但有子单已回滚：必须被拒，且什么都不改
	ok, err := s.BeginTicketExecute(ctx, id)
	if err != nil || ok {
		s.unlockClaim(id)
		t.Fatalf("ticket with rolled-back item must not resume: ok = %v, err = %v", ok, err)
	}
	got = mustGet(t, s, id)
	if got.Status != model.TicketPartialFailed || got.Items[0].Status != model.TicketExecuted ||
		got.Items[1].Status != model.TicketRolledBack || got.Items[1].ExecError != "context deadline exceeded" {
		t.Fatalf("rejected resume must not touch the ticket: %s %+v", got.Status, got.Items)
	}
}

// 驳回：pending → rejected，子单保持 pending；非 pending → ErrTicketState；不存在 → ErrTicketNotFound。
func TestChangeTicketStore_Reject(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items := mustItems(t, s, id)

	if err := s.Reject(ctx, id, 7, "风险太大"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	got := mustGet(t, s, id)
	if got.Status != model.TicketRejected || got.ReviewerID == nil || *got.ReviewerID != 7 ||
		got.ReviewComment != "风险太大" || got.ReviewedAt == nil {
		t.Fatalf("after reject = %+v", got)
	}
	if len(got.Items) != len(items) {
		t.Fatalf("items = %+v", got.Items)
	}
	for i, it := range got.Items {
		if it.Status != model.TicketPending || it.ID != items[i].ID {
			t.Fatalf("item %d after reject = %+v, want pending / unchanged", i+1, it)
		}
	}
	// 驳回后不能再审批、不能执行
	if err := s.Approve(ctx, id, 8, ""); !errors.Is(err, ErrTicketState) {
		t.Fatalf("approve rejected ticket = %v, want ErrTicketState", err)
	}
	if ok, err := s.BeginTicketExecute(ctx, id); err != nil || ok {
		t.Fatalf("rejected ticket must not execute: ok = %v, err = %v", ok, err)
	}
	// 已不是 pending：ErrTicketState
	if err := s.Reject(ctx, id, 8, "again"); !errors.Is(err, ErrTicketState) {
		t.Fatalf("reject twice = %v, want ErrTicketState", err)
	}
	// 不存在：ErrTicketNotFound
	if err := s.Reject(ctx, 999999, 7, "x"); !errors.Is(err, ErrTicketNotFound) {
		t.Fatalf("reject missing = %v, want ErrTicketNotFound", err)
	}
}

// ListByStatus / ListByUser：子单一次取齐后按父单归位，状态过滤与用户过滤生效；
// 没有子单时 Items 是空切片而不是 nil。
func TestChangeTicketStore_ListTickets(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	idA := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	idB := seedTicket(t, pool, s, 1)
	uidA := mustGet(t, s, idA).UserID
	uidB := mustGet(t, s, idB).UserID

	// find 在列表里按 id 找父单，找不到即失败。
	find := func(list []model.ChangeTicket, id int64) model.ChangeTicket {
		t.Helper()
		for _, tk := range list {
			if tk.ID == id {
				return tk
			}
		}
		t.Fatalf("ticket %d not in list of %d", id, len(list))
		return model.ChangeTicket{}
	}
	checkItems := func(tk model.ChangeTicket, want int) {
		t.Helper()
		if len(tk.Items) != want || tk.Items == nil {
			t.Fatalf("ticket %d items = %+v, want %d", tk.ID, tk.Items, want)
		}
		for i, it := range tk.Items {
			if it.TicketID != tk.ID || it.Seq != i+1 {
				t.Fatalf("ticket %d item %d = %+v, not attached to its parent", tk.ID, i+1, it)
			}
		}
	}

	// 全部：两张都在，各自子单归位（2 条 / 1 条，不能挂反）
	all, err := s.ListByStatus(ctx, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("ListByStatus(\"\") = %d tickets, err %v", len(all), err)
	}
	checkItems(find(all, idA), 2)
	checkItems(find(all, idB), 1)

	// 状态过滤
	pending, err := s.ListByStatus(ctx, string(model.TicketPending))
	if err != nil || len(pending) != 2 {
		t.Fatalf("ListByStatus(pending) = %d tickets, err %v", len(pending), err)
	}
	if none, err := s.ListByStatus(ctx, string(model.TicketApproved)); err != nil || len(none) != 0 || none == nil {
		t.Fatalf("ListByStatus(approved) = %+v, %v, want empty non-nil", none, err)
	}
	if err := s.Approve(ctx, idA, 7, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	approved, err := s.ListByStatus(ctx, string(model.TicketApproved))
	if err != nil || len(approved) != 1 || approved[0].ID != idA {
		t.Fatalf("ListByStatus(approved) = %+v, err %v", approved, err)
	}
	checkItems(approved[0], 2)
	pending, err = s.ListByStatus(ctx, string(model.TicketPending))
	if err != nil || len(pending) != 1 || pending[0].ID != idB {
		t.Fatalf("ListByStatus(pending) after approve = %+v, err %v", pending, err)
	}

	// 用户过滤
	mine, err := s.ListByUser(ctx, uidA)
	if err != nil || len(mine) != 1 || mine[0].ID != idA || mine[0].UserID != uidA {
		t.Fatalf("ListByUser(A) = %+v, err %v", mine, err)
	}
	checkItems(mine[0], 2)
	mine, err = s.ListByUser(ctx, uidB)
	if err != nil || len(mine) != 1 || mine[0].ID != idB {
		t.Fatalf("ListByUser(B) = %+v, err %v", mine, err)
	}
	checkItems(mine[0], 1)
	mine, err = s.ListByUser(ctx, 999999)
	if err != nil || len(mine) != 0 || mine == nil {
		t.Fatalf("ListByUser(nobody) = %+v, %v, want empty non-nil", mine, err)
	}

	// 没有子单的父单（手工删掉）：Items 是 [] 而不是 nil
	mustExec(t, pool, `DELETE FROM change_ticket_item WHERE ticket_id = $1`, idB)
	all, err = s.ListByStatus(ctx, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("ListByStatus(\"\") = %d tickets, err %v", len(all), err)
	}
	checkItems(find(all, idB), 0)
	checkItems(find(all, idA), 2)
}

// 快照与回滚来源能落库、能读回；执行成功后可以补写（INSERT 的主键只有执行后才知道）。
func TestChangeTicketStore_SnapshotAndGeneratedRollback(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()

	// 提交时带上快照（JSONB）与来源标记
	snap := []byte(`{"kind":"sql","meta":{"table":"a","key":["id"]}}`)
	var uid, dsID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO app_user (username, password_hash, role) VALUES ('tkt_snap_u', 'x', 'developer') RETURNING id`,
	).Scan(&uid); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port, db_name, password) VALUES ('tkt_snap_ds', 'mysql', 'h', 1, '', '') RETURNING id`,
	).Scan(&dsID); err != nil {
		t.Fatalf("seed datasource: %v", err)
	}
	id, err := s.CreateTicket(ctx, &model.ChangeTicket{
		UserID: uid, DatasourceID: dsID, Database: "shop", Description: "t2",
		SQLText: "INSERT INTO a (v) VALUES (1)",
		Items: []model.ChangeTicketItem{{
			SQLText: "INSERT INTO a (v) VALUES (1)", RollbackSQL: "SELECT 1",
			RollbackSource: model.RollbackNone, Snapshot: snap,
		}},
	})
	if err != nil {
		t.Fatalf("create with snapshot: %v", err)
	}
	it := soleItem(t, s, id)
	got := mustGet(t, s, id)
	// JSONB 会被规范化（键序、空格），只校验语义
	if got.Items[0].RollbackSource != model.RollbackNone || !strings.Contains(string(got.Items[0].Snapshot), `"kind"`) ||
		!strings.Contains(string(got.Items[0].Snapshot), `"sql"`) {
		t.Fatalf("item = %+v snapshot=%s", got.Items[0], got.Items[0].Snapshot)
	}

	// 未执行（pending）时不允许补写回滚：那时还没有主键可删
	if err := s.UpdateItemRollback(ctx, it, "DELETE FROM a WHERE id = 1", model.RollbackAuto, "", nil); !errors.Is(err, ErrTicketState) {
		t.Fatalf("pending must reject update rollback, got %v", err)
	}

	// 执行成功之后补写
	approveAndBegin(t, s, id)
	execItem(t, s, it, 1, "", false)
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")
	if err := s.UpdateItemRollback(ctx, it, "DELETE FROM a WHERE id = 11", model.RollbackAuto, "", nil); err != nil {
		t.Fatalf("update rollback: %v", err)
	}
	got = mustGet(t, s, id)
	if got.Items[0].RollbackSource != model.RollbackAuto || got.Items[0].RollbackSQL != "DELETE FROM a WHERE id = 11" ||
		got.Items[0].RollbackWarning != "" {
		t.Fatalf("after update: %+v", got.Items[0])
	}
	// 执行后才判定「回滚不了」的子单：原因要落库，空值不覆盖已有说明
	if err := s.UpdateItemRollback(ctx, it, "", model.RollbackNone, "表没有主键", nil); err != nil {
		t.Fatalf("update warning: %v", err)
	}
	if err := s.UpdateItemRollback(ctx, it, "", model.RollbackNone, "", nil); err != nil {
		t.Fatalf("update empty warning: %v", err)
	}
	got = mustGet(t, s, id)
	if got.Items[0].RollbackWarning != "表没有主键" || got.Items[0].RollbackSource != model.RollbackNone ||
		got.Items[0].RollbackSQL != "DELETE FROM a WHERE id = 11" {
		t.Fatalf("after warning: %+v", got.Items[0])
	}
	// 快照不会被空值覆盖
	if len(got.Items[0].Snapshot) == 0 {
		t.Fatal("snapshot must be kept")
	}
}

// 多语句工单：一张父单 + N 条子单， seq 从 1 起；前一条没执行成功，后一条不能执行；逆序回滚。
func TestChangeTicketStore_TicketOrder(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET id = 1", "UPDATE b SET id = 2", "UPDATE c SET id = 3")

	got, err := s.Get(ctx, id)
	if err != nil || len(got.Items) != 3 || got.Items[0].Seq != 1 || got.Items[2].Seq != 3 {
		t.Fatalf("ticket items = %+v, err %v", got.Items, err)
	}
	if got.SQLText != "UPDATE a SET id = 1;\nUPDATE b SET id = 2;\nUPDATE c SET id = 3" {
		t.Fatalf("parent sql_text = %q", got.SQLText)
	}
	if got.Items[1].TicketID != id {
		t.Fatalf("item ticket_id = %d, want %d", got.Items[1].TicketID, id)
	}

	if err := s.Approve(ctx, id, 7, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	got = mustGet(t, s, id)
	for i, it := range got.Items {
		if it.Status != model.TicketApproved {
			t.Fatalf("after approve item %d status = %s", i+1, it.Status)
		}
	}

	ok, err := s.BeginTicketExecute(ctx, id)
	mustBegin(t, ok, err, "BeginTicketExecute on approved ticket")
	if ok, err := s.BeginItemExecute(ctx, got.Items[1].ID); err != nil || ok {
		t.Fatalf("item 2 must not execute before item 1: ok = %v, err = %v", ok, err)
	}
	for i := range got.Items {
		execItem(t, s, got.Items[i].ID, 1, "", false)
	}
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")
	got = mustGet(t, s, id)
	if got.Status != model.TicketExecuted {
		t.Fatalf("parent status = %s, want executed", got.Status)
	}

	ok, err = s.BeginTicketRollback(ctx, id, 7)
	mustBegin(t, ok, err, "BeginTicketRollback on executed ticket")
	if ok, err := s.BeginItemRollback(ctx, got.Items[0].ID, 7); err != nil || ok {
		t.Fatalf("item 1 must not roll back while item 2 is still in effect: ok = %v, err = %v", ok, err)
	}
	for i := 2; i >= 0; i-- {
		ok, err := s.BeginItemRollback(ctx, got.Items[i].ID, 7)
		mustBegin(t, ok, err, fmt.Sprintf("BeginItemRollback item %d", i+1))
		if err := s.FinishItemRollback(ctx, got.Items[i].ID, 7, 1, ""); err != nil {
			t.Fatalf("item %d finish rollback: %v", i+1, err)
		}
	}
	if err := s.FinishTicketRollback(ctx, id, 7, 3, ""); err != nil {
		t.Fatalf("finish ticket rollback: %v", err)
	}
	got = mustGet(t, s, id)
	if got.Status != model.TicketRolledBack || got.RollbackAffectedRows != 3 {
		t.Fatalf("parent = %s affected %d, want rolled_back / 3", got.Status, got.RollbackAffectedRows)
	}
	if ok, err := s.BeginTicketExecute(ctx, id); err != nil || ok {
		t.Fatalf("rolled_back ticket must not resume: ok = %v, err = %v", ok, err)
	}
}

// 逆序回滚的后序检查：后序子单是 rollback_failed 或 executing 时，前序都不可回滚。
func TestChangeTicketStore_RollbackBlockedByLaterItem(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items := mustItems(t, s, id)
	runAll(t, s, id, items, 1)

	ok, err := s.BeginTicketRollback(ctx, id, 7)
	mustBegin(t, ok, err, "BeginTicketRollback")
	// 第 2 条回滚失败：它仍是 rollback_failed，第 1 条不能回滚
	ok, err = s.BeginItemRollback(ctx, items[1].ID, 7)
	mustBegin(t, ok, err, "BeginItemRollback item 2")
	if err := s.FinishItemRollback(ctx, items[1].ID, 7, 0, "Error 1451: foreign key"); err != nil {
		t.Fatalf("finish rollback item 2: %v", err)
	}
	if ok, err := s.BeginItemRollback(ctx, items[0].ID, 7); err != nil || ok {
		s.unlockRollback(items[0].ID)
		t.Fatalf("item 1 must not roll back while item 2 is rollback_failed: ok = %v, err = %v", ok, err)
	}
	// 后序是 executing（占着「可能正在生效」）：同样不可回滚
	mustExec(t, pool, `UPDATE change_ticket_item SET status = 'executing' WHERE id = $1`, items[1].ID)
	if ok, err := s.BeginItemRollback(ctx, items[0].ID, 7); err != nil || ok {
		s.unlockRollback(items[0].ID)
		t.Fatalf("item 1 must not roll back while item 2 is executing: ok = %v, err = %v", ok, err)
	}
	if got := mustGet(t, s, id); got.Items[0].Status != model.TicketExecuted || got.Items[0].RollbackAt != nil {
		t.Fatalf("item 1 must be untouched: %+v", got.Items[0])
	}
}

// 中途失败 → 父单 partial_failed；继续执行把失败的推回 approved，已执行的跳过；第一条就失败 → failed。
func TestChangeTicketStore_ResumeAfterPartialFailure(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items := mustItems(t, s, id)
	approveAndBegin(t, s, id)
	execItem(t, s, items[0].ID, 1, "", false)
	execItem(t, s, items[1].ID, 0, "boom", false)
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")
	got := mustGet(t, s, id)
	if got.Status != model.TicketPartialFailed {
		t.Fatalf("status = %s, want partial_failed", got.Status)
	}

	ok, err := s.BeginTicketExecute(ctx, id)
	mustBegin(t, ok, err, "BeginTicketExecute resume on partial_failed")
	got = mustGet(t, s, id)
	if got.Items[0].Status != model.TicketExecuted || got.Items[1].Status != model.TicketApproved ||
		!strings.Contains(got.Items[1].ExecError, "[续跑]") {
		t.Fatalf("after resume items = %+v", got.Items)
	}
	execItem(t, s, items[1].ID, 1, "", false)
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")
	got = mustGet(t, s, id)
	if got.Status != model.TicketExecuted {
		t.Fatalf("status after resume = %s, want executed", got.Status)
	}

	id2 := seedTicket(t, pool, s, 1, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items2 := mustItems(t, s, id2)
	approveAndBegin(t, s, id2)
	execItem(t, s, items2[0].ID, 0, "boom", false)
	mustDone(t, s.FinishTicketExecute(ctx, id2), "FinishTicketExecute")
	if got = mustGet(t, s, id2); got.Status != model.TicketFailed {
		t.Fatalf("status = %s, want failed", got.Status)
	}
}

// 审批 / 撤销作用在父单上并联动子单；executing 时拒绝。
func TestChangeTicketStore_ApproveCancelTicket(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	got := mustGet(t, s, id)
	uid := got.UserID
	items := got.Items

	if err := s.Cancel(ctx, id, 999); !errors.Is(err, ErrTicketState) {
		t.Fatalf("cancel by others = %v, want ErrTicketState", err)
	}
	if ok, err := s.BeginTicketExecute(ctx, id); err != nil || ok {
		t.Fatalf("pending ticket must not execute: ok = %v, err = %v", ok, err)
	}
	if err := s.Approve(ctx, id, 7, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	got = mustGet(t, s, id)
	if got.Status != model.TicketApproved || got.ReviewerID == nil || *got.ReviewerID != 7 ||
		got.Items[1].Status != model.TicketApproved {
		t.Fatalf("after approve = %+v", got)
	}
	if err := s.Approve(ctx, id, 8, ""); !errors.Is(err, ErrTicketState) {
		t.Fatalf("second approve = %v", err)
	}
	ok, err := s.BeginTicketExecute(ctx, id)
	mustBegin(t, ok, err, "BeginTicketExecute")
	ok, err = s.BeginItemExecute(ctx, items[0].ID)
	mustBegin(t, ok, err, "BeginItemExecute item 1")
	if err := s.Cancel(ctx, id, uid); !errors.Is(err, ErrTicketState) {
		t.Fatalf("cancel while executing = %v, want ErrTicketState", err)
	}
	if ok, err := s.BeginTicketExecute(ctx, id); err != nil || ok {
		t.Fatalf("executing ticket must not be claimed again: ok = %v, err = %v", ok, err)
	}
	if err := s.FinishItemExecute(ctx, items[0].ID, 1, 1, "", false); err != nil {
		t.Fatalf("finish item 1: %v", err)
	}
	// 没占位就落结果：状态不符（executing 守卫）
	if err := s.FinishItemExecute(ctx, items[1].ID, 0, 0, "boom", false); !errors.Is(err, ErrTicketState) {
		t.Fatalf("finish without claim: want ErrTicketState, got %v", err)
	}
	if err := s.FinishTicketExecute(ctx, id); err != nil {
		t.Fatalf("finish ticket: %v", err)
	}
	if got = mustGet(t, s, id); got.Status != model.TicketPartialFailed || got.Items[1].Status != model.TicketApproved {
		t.Fatalf("after partial run = %s %+v", got.Status, got.Items)
	}

	// pending 可以撤
	id2 := seedTicket(t, pool, s, 1)
	got2 := mustGet(t, s, id2)
	if err := s.Cancel(ctx, id2, got2.UserID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	got2 = mustGet(t, s, id2)
	if got2.Status != model.TicketCanceled || got2.Items[0].Status != model.TicketCanceled {
		t.Fatalf("after cancel = %+v", got2)
	}
	if ok, err := s.BeginTicketExecute(ctx, id2); err != nil || ok {
		t.Fatalf("canceled ticket must not execute: ok = %v, err = %v", ok, err)
	}

	// approved 也可以撤：审批已落库但还没执行
	id3 := seedTicket(t, pool, s, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	if err := s.Approve(ctx, id3, 7, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	got3 := mustGet(t, s, id3)
	if err := s.Cancel(ctx, id3, got3.UserID); err != nil {
		t.Fatalf("cancel approved: %v", err)
	}
	got3 = mustGet(t, s, id3)
	if got3.Status != model.TicketCanceled {
		t.Fatalf("after cancel approved = %s", got3.Status)
	}
	for i, it := range got3.Items {
		if it.Status != model.TicketCanceled {
			t.Fatalf("item %d after cancel approved = %s, want canceled", i+1, it.Status)
		}
	}
	// 撤销后不能执行，也不能再撤
	if ok, err := s.BeginTicketExecute(ctx, id3); err != nil || ok {
		t.Fatalf("canceled ticket must not execute: ok = %v, err = %v", ok, err)
	}
	if err := s.Cancel(ctx, id3, got3.UserID); !errors.Is(err, ErrTicketState) {
		t.Fatalf("cancel twice = %v, want ErrTicketState", err)
	}
}

// 整单回滚：中途停下 → rollback_failed，可重试；全部撤回 → rolled_back。
// 子单状态必须跟着变：只改父单状态（比如 BeginItemRollback 退化成永远不占位）必须被抓住。
func TestChangeTicketStore_TicketRollbackRetry(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items := mustItems(t, s, id)
	runAll(t, s, id, items, 1)

	ok, err := s.BeginTicketRollback(ctx, id, 9)
	mustBegin(t, ok, err, "BeginTicketRollback")
	// 逆序：第 2 条回滚失败
	ok, err = s.BeginItemRollback(ctx, items[1].ID, 9)
	mustBegin(t, ok, err, "BeginItemRollback item 2")
	if err := s.FinishItemRollback(ctx, items[1].ID, 9, 0, "dependency"); err != nil {
		t.Fatalf("finish rollback item 2: %v", err)
	}
	if err := s.FinishTicketRollback(ctx, id, 9, 0, "第 2 条未完成"); err != nil {
		t.Fatalf("finish ticket rollback: %v", err)
	}
	got := mustGet(t, s, id)
	if got.Status != model.TicketRollbackFailed || got.RollbackError == "" {
		t.Fatalf("parent = %s %q", got.Status, got.RollbackError)
	}
	if got.Items[1].Status != model.TicketRollbackFailed || got.Items[1].RollbackError != "dependency" {
		t.Fatalf("item 2 must be rollback_failed with its error: %+v", got.Items[1])
	}
	if got.Items[0].Status != model.TicketExecuted || got.Items[0].RollbackAt != nil {
		t.Fatalf("item 1 must be untouched while item 2 is not rolled back: %+v", got.Items[0])
	}

	ok, err = s.BeginTicketRollback(ctx, id, 9)
	mustBegin(t, ok, err, "BeginTicketRollback on rollback_failed")
	// 第 2 条还没撤回：第 1 条不能回滚
	if ok, err := s.BeginItemRollback(ctx, items[0].ID, 9); err != nil || ok {
		s.unlockRollback(items[0].ID)
		t.Fatalf("item 1 must not roll back while item 2 is rollback_failed: ok = %v, err = %v", ok, err)
	}
	ok, err = s.BeginItemRollback(ctx, items[1].ID, 9)
	mustBegin(t, ok, err, "BeginItemRollback item 2 retry")
	if err := s.FinishItemRollback(ctx, items[1].ID, 9, 1, ""); err != nil {
		t.Fatalf("finish rollback item 2: %v", err)
	}
	ok, err = s.BeginItemRollback(ctx, items[0].ID, 9)
	mustBegin(t, ok, err, "BeginItemRollback item 1")
	if err := s.FinishItemRollback(ctx, items[0].ID, 9, 1, ""); err != nil {
		t.Fatalf("finish rollback item 1: %v", err)
	}
	if err := s.FinishTicketRollback(ctx, id, 9, 2, ""); err != nil {
		t.Fatalf("finish ticket rollback: %v", err)
	}
	got = mustGet(t, s, id)
	if got.Status != model.TicketRolledBack || got.RollbackAffectedRows != 2 {
		t.Fatalf("parent = %s affected %d", got.Status, got.RollbackAffectedRows)
	}
	for i := range got.Items {
		if got.Items[i].Status != model.TicketRolledBack || got.Items[i].RollbackAffectedRows != 1 || got.Items[i].RollbackAt == nil {
			t.Fatalf("item %d after rollback = %+v, want rolled_back / affected 1", i+1, got.Items[i])
		}
	}
	if ok, err := s.BeginTicketRollback(ctx, id, 10); err != nil || ok {
		t.Fatalf("rolled_back ticket must not be claimable: ok = %v, err = %v", ok, err)
	}
}

// RecoverStuck：子单 executing → approved，父单按子单重算成 partial_failed，可续跑。
func TestChangeTicketStore_RecoverStuckParent(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	id := seedTicket(t, pool, s, 0, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	items := mustItems(t, s, id)
	approveAndBegin(t, s, id)
	execItem(t, s, items[0].ID, 1, "", false)
	ok, err := s.BeginItemExecute(ctx, items[1].ID) // 停在这里（模拟进程崩溃）
	mustBegin(t, ok, err, "BeginItemExecute item 2")
	// 遍历结束解除占位
	mustDone(t, s.FinishTicketExecute(ctx, id), "FinishTicketExecute")
	n, err := s.RecoverStuck(ctx)
	if err != nil || n != 1 {
		t.Fatalf("RecoverStuck = %d, %v", n, err)
	}
	got := mustGet(t, s, id)
	if got.Status != model.TicketPartialFailed || got.Items[1].Status != model.TicketApproved ||
		!strings.Contains(got.Items[1].ExecError, "[结果未定]") {
		t.Fatalf("after recover = %s %+v", got.Status, got.Items)
	}
	ok, err = s.BeginTicketExecute(ctx, id)
	mustBegin(t, ok, err, "BeginTicketExecute after RecoverStuck")
}

// Get 要带回数据源类型：详情 / 审批页据它决定怎么渲染变更语句
// （Redis 的命令按行高亮命令名）。工单表本身没有类型列，靠 select 里 JOIN datasource 多取一列。
func TestGet_CarriesDatasourceType(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	id := seedTicket(t, pool, s, 3) // seedTicket 建的是 mysql 数据源

	got := mustGet(t, s, id)
	if got.DatasourceType != model.TypeMySQL {
		t.Errorf("DatasourceType = %q, want %q", got.DatasourceType, model.TypeMySQL)
	}
}

// 列表接口也要带（列表里点开详情时不会重新取一次父单）。
func TestListByUser_CarriesDatasourceType(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	id := seedTicket(t, pool, s, 4)

	got := mustGet(t, s, id)
	list, err := s.ListByUser(context.Background(), got.UserID)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if len(list) == 0 {
		t.Fatal("expected at least one ticket")
	}
	for _, tk := range list {
		if tk.DatasourceType == "" {
			t.Errorf("ticket %d 的 DatasourceType 为空", tk.ID)
		}
	}
}

// ---------- 跨数据源流转（旧名「跨环境流转」） ----------

// 流转记录：一张单只能流转一次。靠 source_ticket_id 上的 UNIQUE 保证——
// 先查再插有竞态窗口，两个人同时点会建出两张相同的生产单。
func TestCreatePromotion_UniqueSource(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewChangeTicketStore(pool)

	src := seedTicket(t, pool, s, 21, "UPDATE t SET a = 1 WHERE id = 1")
	dst1 := seedTicket(t, pool, s, 22, "UPDATE t SET a = 2 WHERE id = 2")
	dst2 := seedTicket(t, pool, s, 23, "UPDATE t SET a = 3 WHERE id = 3")

	// promoted_by 有外键指向 app_user，用原单的申请人即可。
	srcTicket := mustGet(t, s, src)
	by := srcTicket.UserID

	p := &model.ChangeTicketPromotion{
		SourceTicketID: src, TargetTicketID: dst1,
		FromEnvName: "测试", ToEnvName: "生产", PromotedBy: by,
	}
	if err := s.CreatePromotion(ctx, p); err != nil {
		t.Fatalf("first create promotion: %v", err)
	}
	if p.ID == 0 {
		t.Fatal("promotion id not back-filled")
	}

	// 第二次：同一原单再流转 → 被唯一约束拒
	again := &model.ChangeTicketPromotion{SourceTicketID: src, TargetTicketID: dst2, PromotedBy: by}
	if err := s.CreatePromotion(ctx, again); !errors.Is(err, ErrTicketPromoted) {
		t.Fatalf("second promotion: err = %v, want ErrTicketPromoted", err)
	}
}

// promoted_to_ticket_id 必须在 List 与 Get 两处都填上：
// 只填 List 的话，详情弹窗里已流转的工单还显示「流转」按钮，点下去才吃 409。
func TestPromotedTo_FilledInListAndGet(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewChangeTicketStore(pool)

	src := seedTicket(t, pool, s, 31, "UPDATE t SET a = 1 WHERE id = 1")
	dst := seedTicket(t, pool, s, 32, "UPDATE t SET a = 2 WHERE id = 2")

	by := mustGet(t, s, src).UserID
	if err := s.CreatePromotion(ctx, &model.ChangeTicketPromotion{
		SourceTicketID: src, TargetTicketID: dst, PromotedBy: by,
	}); err != nil {
		t.Fatalf("create promotion: %v", err)
	}

	// 用 ListByStatus 拿全量列表（status 传空），不依赖某个人名下的工单集合：
	// seedTicket 每次建独立用户，原单与新单的申请人不是同一个。
	list, err := s.ListByStatus(ctx, "")
	if err != nil {
		t.Fatalf("ListByStatus: %v", err)
	}
	var srcRow, dstRow *model.ChangeTicket
	for i := range list {
		switch list[i].ID {
		case src:
			srcRow = &list[i]
		case dst:
			dstRow = &list[i]
		}
	}
	if srcRow == nil || dstRow == nil {
		t.Fatalf("both tickets should be listed (src=%d dst=%d)", src, dst)
	}
	if srcRow.PromotedToTicketID == nil || *srcRow.PromotedToTicketID != dst {
		t.Errorf("list: source promoted_to = %v, want %d", srcRow.PromotedToTicketID, dst)
	}
	// 这里**不**断言 target 的 promoted_from：它是 createTicket 写入的表字段
	// （见「createTicket 支持来自哪张单」那一环），本测试直接调 CreatePromotion，
	// 没有走建单路径，所以它必然是 nil。真正保证「流转来的单能显示来源」的
	// 是那一环的用例，断言写在这里只会得到一个与实现无关的假失败。

	got := mustGet(t, s, src)
	if got.PromotedToTicketID == nil || *got.PromotedToTicketID != dst {
		t.Errorf("get: promoted_to = %v, want %d", got.PromotedToTicketID, dst)
	}
	// Get 走的是另一个入口（scan + fillPromotedTo 各一份），必须单独验证，
	// 否则「列表对了、详情没填」这种典型漏改会漏过去。
	if gotRow := mustGet(t, s, src); gotRow.PromotedToTicketID == nil {
		t.Error("get: source promoted_to should be filled")
	}
}

// GetPromotionBySource：没有记录时返回 (nil, nil)，不是哨兵错误。
func TestGetPromotionBySource_NotFoundReturnsNil(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewChangeTicketStore(pool)

	id := seedTicket(t, pool, s, 41, "UPDATE t SET a = 1 WHERE id = 1")
	p, err := s.GetPromotionBySource(ctx, id)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if p != nil {
		t.Fatalf("want nil promotion, got %+v", p)
	}
}

// Discard 与 Cancel 的边界：Discard 不按状态判，只认「建单人 + 没有执行证据」。
//
// 这是跨数据源流转撞并发时的补偿手段（httpapi/promote.go）。用它而不是 Cancel 的
// 原因就在这个用例里：新单在撞上 UNIQUE 时可能已经被审批通过、甚至已经执行完，
// 而 Cancel 只认 pending / approved —— 用它撤必然 ErrTicketState，
// 于是「已自动撤销」变成谎话，残留一张没人知道的生产待审批单。
func TestChangeTicketStore_Discard(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()

	// 1) pending 可作废
	id1 := seedTicket(t, pool, s, 10)
	t1 := mustGet(t, s, id1)
	if err := s.Discard(ctx, id1, t1.UserID+999); !errors.Is(err, ErrTicketState) {
		t.Fatalf("discard by non-owner = %v, want ErrTicketState", err)
	}
	if err := s.Discard(ctx, id1, t1.UserID); err != nil {
		t.Fatalf("discard pending: %v", err)
	}
	if got := mustGet(t, s, id1); got.Status != model.TicketCanceled ||
		got.Items[0].Status != model.TicketCanceled {
		t.Fatalf("after discard = %s / %s", got.Status, got.Items[0].Status)
	}

	// 2) 父单已进 executing（自动执行链路已经开始，子单还没落结果）：
	//    Cancel 撤不掉（它只认 pending / approved），Discard 必须能撤——
	//    这正是多一个 Discard 的理由。撞 UNIQUE 的那一刻新单随时可能处在这个状态。
	id2 := seedTicket(t, pool, s, 11, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	t2 := mustGet(t, s, id2)
	if err := s.Approve(ctx, id2, 7, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	ok2, err2 := s.BeginTicketExecute(ctx, id2)
	mustBegin(t, ok2, err2, "BeginTicketExecute id2")
	if err := s.Cancel(ctx, id2, t2.UserID); !errors.Is(err, ErrTicketState) {
		t.Fatalf("Cancel while executing = %v, want ErrTicketState (that is why Discard exists)", err)
	}
	if err := s.Discard(ctx, id2, t2.UserID); err != nil {
		t.Fatalf("discard executing ticket with no executed items: %v", err)
	}
	if got := mustGet(t, s, id2); got.Status != model.TicketCanceled {
		t.Fatalf("after discard = %s, want canceled", got.Status)
	}

	// 2b) 子单停在 executing（占位已写、结果未落）同样不能作废：
	//     executed_at 此刻仍是空的，只按它判会把「正在执行」当成「没执行」，
	//     作废掉一条正在往生产库写数据的单，紧接着执行线程还会照常落结果。
	idExec := seedTicket(t, pool, s, 13, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	tExec := mustGet(t, s, idExec)
	if err := s.Approve(ctx, idExec, 7, "ok"); err != nil {
		t.Fatalf("approve idExec: %v", err)
	}
	okE, errE := s.BeginTicketExecute(ctx, idExec)
	mustBegin(t, okE, errE, "BeginTicketExecute idExec")
	okE, errE = s.BeginItemExecute(ctx, tExec.Items[0].ID)
	mustBegin(t, okE, errE, "BeginItemExecute idExec item 1")
	if err := s.Discard(ctx, idExec, tExec.UserID); !errors.Is(err, ErrTicketState) {
		t.Fatalf("discard while an item is executing = %v, want ErrTicketState", err)
	}
	gotExec := mustGet(t, s, idExec)
	if gotExec.Items[0].Status != model.TicketExecuting {
		t.Fatalf("item 1 status = %s, want executing (discard must not touch it)", gotExec.Items[0].Status)
	}
	// 父单也必须是 executing：只断言子单不够 —— 曾经在这里漏过一条，
	// 当时若子单条件被放宽，父单已被改成 canceled 而子单仍是 executing，
	// 执行线程随后 FinishItemExecute 会命中 0 行、结果悬空，人却以为单子撤干净了。
	if gotExec.Status != model.TicketExecuting {
		t.Fatalf("parent status = %s, want executing (discard must not cancel a running ticket)", gotExec.Status)
	}

	// 2c) 子单「执行过又回滚过」同样不能作废：
	//     这条路径在复核里被指出过——回滚失败/完成后子单状态是 rolled_back
	//     或 rollback_failed，其中 rollback_failed **不在** status 黑名单里，
	//     过去只靠 executed_at 间接拦住。这里手工清掉 executed_at 再测，
	//     证明 rollback_at 那条判据是**独立**生效的，不是被 executed_at 顺带挡住。
	idRB := seedTicket(t, pool, s, 14, "UPDATE a SET x = 1")
	tRB := mustGet(t, s, idRB)
	if err := s.Approve(ctx, idRB, 7, "ok"); err != nil {
		t.Fatalf("approve idRB: %v", err)
	}
	okRB, errRB := s.BeginTicketExecute(ctx, idRB)
	mustBegin(t, okRB, errRB, "BeginTicketExecute idRB")
	okRB, errRB = s.BeginItemExecute(ctx, tRB.Items[0].ID)
	mustBegin(t, okRB, errRB, "BeginItemExecute idRB item 1")
	if err := s.FinishItemExecute(ctx, tRB.Items[0].ID, 1, 1, "", false); err != nil {
		t.Fatalf("finish idRB item: %v", err)
	}
	// 手工造「回滚过、且 executed_at 被清空」的残留：状态改成 rollback_failed，
	// executed_at 置 NULL。这正是「只靠 status + executed_at 判据会漏掉」的形态。
	if _, err := pool.Exec(ctx,
		`UPDATE change_ticket_item
		    SET status = 'rollback_failed', rollback_at = now(), executed_at = NULL
		  WHERE id = $1`, tRB.Items[0].ID); err != nil {
		t.Fatalf("seed rollback_failed item: %v", err)
	}
	if err := s.Discard(ctx, idRB, tRB.UserID); !errors.Is(err, ErrTicketState) {
		t.Fatalf("discard a ticket whose item was rolled back = %v, want ErrTicketState"+
			" (rollback_at 判据必须独立生效，不能只靠 executed_at)", err)
	}

	// 3) 已经有语句真的执行过 → 不能作废：作废等于把「改过什么」抹掉
	id3 := seedTicket(t, pool, s, 12, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	t3 := mustGet(t, s, id3)
	if err := s.Approve(ctx, id3, 7, "ok"); err != nil {
		t.Fatalf("approve id3: %v", err)
	}
	ok, err := s.BeginTicketExecute(ctx, id3)
	mustBegin(t, ok, err, "BeginTicketExecute id3")
	ok, err = s.BeginItemExecute(ctx, t3.Items[0].ID)
	mustBegin(t, ok, err, "BeginItemExecute id3 item 1")
	if err := s.FinishItemExecute(ctx, t3.Items[0].ID, 1, 1, "", false); err != nil {
		t.Fatalf("finish item: %v", err)
	}
	if err := s.Discard(ctx, id3, t3.UserID); !errors.Is(err, ErrTicketState) {
		t.Fatalf("discard a ticket with executed items = %v, want ErrTicketState", err)
	}
	// 结果没被抹掉：那条子单仍是 executed
	if got := mustGet(t, s, id3); got.Items[0].Status != model.TicketExecuted {
		t.Fatalf("item 1 status = %s, want executed (discard must not touch it)", got.Items[0].Status)
	}
}

// 定时工单的落库与取数：scheduled_at 必须能从父单读回来，
// NULL 时模型里是 nil（「立即执行」）。
func TestChangeTicketStore_ScheduledAtRoundTrip(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()

	// 立即执行：不填，读完必须是 nil
	plain := seedTicket(t, pool, s, 1)
	if got := mustGet(t, s, plain); got.ScheduledAt != nil {
		t.Fatalf("plain ticket ScheduledAt = %v, want nil", got.ScheduledAt)
	}

	// 定时单：seedTicket 不支持带时间，这里直接建一张
	at := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	tk := &model.ChangeTicket{
		UserID: mustUID(t, pool, plain), DatasourceID: mustDSID(t, pool, plain),
		Database: "shop", Description: "定时", SQLText: "UPDATE a SET x = 1",
		ScheduledAt: &at,
		Items:       []model.ChangeTicketItem{{SQLText: "UPDATE a SET x = 1", RollbackSQL: "UPDATE a SET x = 0"}},
	}
	id, err := s.CreateTicket(ctx, tk)
	if err != nil {
		t.Fatalf("create scheduled ticket: %v", err)
	}
	got := mustGet(t, s, id)
	if got.ScheduledAt == nil || !got.ScheduledAt.Equal(at) {
		t.Fatalf("ScheduledAt = %v, want %v", got.ScheduledAt, at)
	}
	if got.ScheduledFiredAt != nil {
		t.Fatalf("ScheduledFiredAt = %v, want nil", got.ScheduledFiredAt)
	}
}

// 该跑的单：status=approved、有计划时间、没被认领、已到点、且在 24 小时窗口内。
func TestChangeTicketStore_DueScheduled(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now()

	due := seedScheduled(t, pool, s, now.Add(-time.Minute), true)      // 该跑
	pending := seedScheduled(t, pool, s, now.Add(-time.Minute), false) // 没审批
	future := seedScheduled(t, pool, s, now.Add(time.Hour), true)      // 还没到点
	stale := seedScheduled(t, pool, s, now.Add(-25*time.Hour), true)   // 超过 24 小时
	plain := seedTicket(t, pool, s, 4)                                 // 没有计划时间

	ids, err := s.DueScheduled(ctx, now, 10)
	if err != nil {
		t.Fatalf("DueScheduled: %v", err)
	}
	set := map[int64]bool{}
	for _, id := range ids {
		set[id] = true
	}
	if !set[due] {
		t.Fatalf("due ticket %d missing from %v", due, ids)
	}
	for name, id := range map[string]int64{"pending": pending, "future": future, "stale": stale, "plain": plain} {
		if set[id] {
			t.Fatalf("%s ticket %d must not be due", name, id)
		}
	}
}

// 认领只有一次：第二次必须失败，状态不对 / 已被认领也不许认领。
// 认领与「标记漏跑」必须互斥：已出窗的单不许被认领。
//
// 回归哨兵（H1）：早先 ClaimScheduled 只有 `fired_at IS NULL` 一个条件，
// 没有窗口校验。调度器一轮 tick 里先取 DueScheduled / MissedScheduled
// （同一份快照），再逐个 Claim。若计划时间恰在两条语句之间跨过 24h 边界，
// 一张被 MissedScheduled 判定出窗的单仍能被认领成功，紧接着
// MarkScheduleMissed 又会把它覆盖成漏跑哨兵 —— 平台永远不跑它，
// 还发一条假的「漏跑」告警；审批人重读到的也是哨兵，会被告知
// 「平台已放弃」，与真实的「已认领」相反。
//
// 修法：认领与 DueScheduled 同口径（`scheduled_at > now - 窗口`），
// 两条 UPDATE 的谓词因此互斥，谁先谁后都不会双写。
//
// 变异哨兵：把 ClaimScheduled 的窗口条件删掉 → 本用例红。
func TestChangeTicketStore_ClaimRefusesExpired(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	// 恰在窗口外（与 DueScheduled 的 `>` 左开互补）。
	expired := seedScheduled(t, pool, s, now.Add(-ScheduledCatchUpWindow), true)
	if ok, err := s.ClaimScheduled(ctx, expired, now); err != nil || ok {
		t.Fatalf("已出窗的单不该被认领 = %v, %v", ok, err)
	}
	if got := mustGet(t, s, expired); got.ScheduledFiredAt != nil {
		t.Fatal("认领失败却写入了 fired_at")
	}

	// 窗口内仍然可认领（不能为了防覆盖把正常路径也堵死）。
	fresh := seedScheduled(t, pool, s, now.Add(-time.Minute), true)
	if ok, err := s.ClaimScheduled(ctx, fresh, now); err != nil || !ok {
		t.Fatalf("窗口内的单必须能认领 = %v, %v", ok, err)
	}
}

func TestChangeTicketStore_ClaimScheduledOnce(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now()
	id := seedScheduled(t, pool, s, now.Add(-time.Minute), true)

	ok, err := s.ClaimScheduled(ctx, id, now)
	if err != nil || !ok {
		t.Fatalf("first ClaimScheduled = %v, %v", ok, err)
	}
	ok, err = s.ClaimScheduled(ctx, id, now)
	if err != nil || ok {
		t.Fatalf("second ClaimScheduled = %v, %v (must fail)", ok, err)
	}
	if got := mustGet(t, s, id); got.ScheduledFiredAt == nil {
		t.Fatal("ScheduledFiredAt must be set after claim")
	}

	// 没审批的单不许认领
	other := seedScheduled(t, pool, s, now.Add(-time.Minute), false)
	if ok, err := s.ClaimScheduled(ctx, other, now); err != nil || ok {
		t.Fatalf("claim unapproved = %v, %v (must fail)", ok, err)
	}
}

// 陈旧认领的释放：认领之后进程崩溃的单子必须能被救回来。
//
// 这张单的状态组合（approved + fired_at 非空）对三个查询都不可见：
// DueScheduled / MissedScheduled / MarkScheduleMissed 全都要求 fired_at IS NULL。
// 不释放就是永久卡死：平台不执行、不发漏跑告警，前端还显示「定时执行中」。
//
// 变异哨兵：把 ReleaseStaleClaims 的 WHERE 去掉 `scheduled_fired_at IS NOT NULL`
// 或把 `status = 'approved'` 去掉，本用例的对应断言会红。
func TestChangeTicketStore_ReleaseStaleClaims(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now()

	// ① 认领后卡住（刚认领，还没超过 grace）→ 不许动：它可能正在正常开跑。
	fresh := seedScheduled(t, pool, s, now.Add(-time.Minute), true)
	if ok, err := s.ClaimScheduled(ctx, fresh, now); err != nil || !ok {
		t.Fatalf("claim fresh: %v, %v", ok, err)
	}
	// ② 认领后卡住很久 → 必须释放。
	stale := seedScheduled(t, pool, s, now.Add(-2*time.Minute), true)
	if ok, err := s.ClaimScheduled(ctx, stale, now); err != nil || !ok {
		t.Fatalf("claim stale: %v, %v", ok, err)
	}
	// 把它的 fired_at 往回拨到 grace 之外：模拟「认领后进程被杀」。
	if _, err := pool.Exec(ctx,
		`UPDATE change_ticket SET scheduled_fired_at = $2 WHERE id = $1`,
		stale, now.Add(-2*time.Hour).UTC()); err != nil {
		t.Fatalf("age fired_at: %v", err)
	}

	n, err := s.ReleaseStaleClaims(ctx, now, 30*time.Minute)
	if err != nil {
		t.Fatalf("ReleaseStaleClaims: %v", err)
	}
	if n != 1 {
		t.Fatalf("released %d rows, want 1（只有 ② 该被释放）", n)
	}
	if got := mustGet(t, s, stale); got.ScheduledFiredAt != nil {
		t.Fatalf("stale 的 fired_at 应被清空，实际 = %v", got.ScheduledFiredAt)
	}
	if got := mustGet(t, s, fresh); got.ScheduledFiredAt == nil {
		t.Fatal("fresh 的 fired_at 不该被清（它可能正在执行）")
	}
	// 释放之后必须重新进入执行路径——这才是「救回来」的意义所在。
	due, err := s.DueScheduled(ctx, now, 10)
	if err != nil {
		t.Fatalf("DueScheduled: %v", err)
	}
	found := false
	for _, d := range due {
		if d == stale {
			found = true
		}
	}
	if !found {
		t.Fatalf("释放后 stale(%d) 必须重新出现在 DueScheduled 里, got %v", stale, due)
	}

	// ③ 已经跑到 executing 的单即使 fired_at 很旧也不许释放：
	// 那是真在跑（或 RecoverStuck 的活），抢回来会让语句再跑一遍。
	running := seedScheduled(t, pool, s, now.Add(-3*time.Minute), true)
	if ok, err := s.ClaimScheduled(ctx, running, now); err != nil || !ok {
		t.Fatalf("claim running: %v, %v", ok, err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE change_ticket SET status = 'executing', scheduled_fired_at = $2 WHERE id = $1`,
		running, now.Add(-2*time.Hour).UTC()); err != nil {
		t.Fatalf("mark executing: %v", err)
	}
	if _, err := s.ReleaseStaleClaims(ctx, now, 30*time.Minute); err != nil {
		t.Fatalf("ReleaseStaleClaims: %v", err)
	}
	if got := mustGet(t, s, running); got.ScheduledFiredAt == nil {
		t.Fatal("executing 的单不许被释放（抢回来会让语句再跑一遍）")
	}
}

// 已确认漏跑的单绝不能被 ReleaseStaleClaims 清回未认领。
//
// scheduled_fired_at 这一个列承载了两种结论：调度器认领成功，以及
// MarkScheduleMissed 打的「这一轮不跑了」。ReleaseStaleClaims 只该救前一种
// （认领后崩溃），救后一种是错的——清回之后它立刻又被 MissedScheduled
// 选中、又被标一次，于是每隔 grace 就重复写一条「漏跑」审计与通知，
// 直到有人手动处理为止。一条本该只发一次的告警会变成每半小时刷屏。
//
// 变异哨兵：把 ReleaseStaleClaims 的 `AND scheduled_at > $1 - 24h` 去掉 → 本用例红。
func TestChangeTicketStore_ReleaseStaleClaims_SkipsMissed(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now()

	// 计划时间在 48 小时前：已出 24h 补跑窗口。
	id := seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)
	ok, err := s.MarkScheduleMissed(ctx, id, now)
	if err != nil || !ok {
		t.Fatalf("MarkScheduleMissed = %v, %v", ok, err)
	}
	// 把漏跑标记的时间拨到 grace 之外，模拟「标记已过去很久」。
	if _, err := pool.Exec(ctx,
		`UPDATE change_ticket SET scheduled_fired_at = $2 WHERE id = $1`,
		id, now.Add(-2*time.Hour).UTC()); err != nil {
		t.Fatalf("age fired_at: %v", err)
	}

	n, err := s.ReleaseStaleClaims(ctx, now, 30*time.Minute)
	if err != nil {
		t.Fatalf("ReleaseStaleClaims: %v", err)
	}
	if n != 0 {
		t.Fatalf("released %d rows, want 0（漏跑单不该被释放）", n)
	}
	if got := mustGet(t, s, id); got.ScheduledFiredAt == nil {
		t.Fatal("漏跑单的 fired_at 被清空了：它会被再次标记，告警变成每 grace 一次的噪音")
	}
	// 也不能重新进入执行路径。
	due, err := s.DueScheduled(ctx, now, 10)
	if err != nil {
		t.Fatalf("DueScheduled: %v", err)
	}
	for _, d := range due {
		if d == id {
			t.Fatalf("漏跑单(%d) 不该出现在 DueScheduled 里", id)
		}
	}
}

// 认领后崩溃、恢复时**已出补跑窗口**的单不能卡死。
//
// 这是上一轮 P1（认领后崩溃 → 永久卡死）在边界上的残留：修法给
// ReleaseStaleClaims 加了「计划时间在 24h 窗口内」的条件，于是停机超过
// 一天才恢复的场景，那张单既不在 due（出窗）、也不在 missed（fired_at
// 非空）、也不会被释放——永远停在 approved，前端还显示「定时执行中」，
// 连漏跑告警都没有。停机越久越容易撞上，而这恰恰是最需要告警的场景。
//
// 期望：出窗的陈旧认领直接落成「漏跑」（fired_at 保留、可被 MissedScheduled
// 之外的路径标记），至少要让 DueScheduled 与 MissedScheduled 的解释自洽。
//
// 变异哨兵：把 ReleaseStaleClaims 的窗口条件去掉（本用例绿、SkipsMissed 红）；
// 或把出窗分支删掉（本用例红）。
// 认领时刻比计划时间晚很多、且已出窗的单，也必须被释放并落成漏跑。
//
// 回归哨兵（C1）：早先第 2 步用「fired_at <= scheduled_at + 1 分钟」判断
// 「这是认领，不是漏跑标记」。但认领时刻本来就可能比计划时间晚一小时以上
// （停机恢复后积压、某轮执行耗时数分钟），那种真实认领既过不了 1 分钟判据、
// 又已出窗 → 第 2 步不释放、DueScheduled 不要（出窗）、MissedScheduled
// 也不收（fired_at 非空）→ 工单永久停在 approved，连漏跑告警都没有。
//
// 现在判据是结构性的：MarkScheduleMissed 写哨兵 scheduled_at + 窗口 + 1 秒，
// 所以 `fired_at <= scheduled_at + 窗口` ⇔ 认领。把哨兵改成更小的值、
// 或把这一步的条件改回 1 分钟，本用例都会红。
// MarkScheduleMissed 写的 fired_at 必须能与「认领」结构性区分。
//
// 变异哨兵：把漏跑标记从哨兵值改回 `now()` → 本用例红。
//
// 为什么要单独守：`now()` 在多数场景下「看起来」也能区分（认领离计划时间
// 只有几秒，漏跑标记离 24 小时以上），但认领可能比计划时间晚很久
// （停机恢复积压、某轮执行耗时数分钟）。那时 `now()` 写下的漏跑标记
// 与一个真实认领在时间上无法区分，ReleaseStaleClaims 会把漏跑标记
// 当成陈旧认领反复释放 → 漏跑告警每 grace 刷一遍，工单结论反复被抹掉。
//
// 哨兵值 scheduled_at + 窗口 + 1 秒 的语义：它必然严格晚于窗口边界，
// 于是「fired_at > scheduled_at + 窗口」⇔「这是漏跑标记」是结构性的。
func TestChangeTicketStore_MarkMissedWritesSentinel(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	scheduledAt := now.Add(-48 * time.Hour)
	id := seedScheduled(t, pool, s, scheduledAt, true)
	ok, err := s.MarkScheduleMissed(ctx, id, now)
	if err != nil || !ok {
		t.Fatalf("MarkScheduleMissed = %v, %v", ok, err)
	}

	got := mustGet(t, s, id)
	if got.ScheduledFiredAt == nil {
		t.Fatal("漏跑标记没写进去")
	}
	// 必须是**精确的哨兵值** scheduled_at + 窗口 + 1 秒，而不只是「晚于边界」。
	//
	// 为什么不能只断言「晚于边界」：被测的 `now()` 恰好也在边界之后
	// （计划时间取 now-48h，窗口 24h，边界就在 now-24h），
	// 于是「写 now()」这个变异会活下来——它离边界正好一个模糊的间隔。
	// 断言精确值才能钉住「漏跑标记与认领在时间轴上不重叠」这个结构性质。
	want := scheduledAt.Add(ScheduledCatchUpWindow).Add(time.Second)
	if !got.ScheduledFiredAt.Equal(want) {
		t.Fatalf("漏跑标记 = %v, want 哨兵值 %v（scheduled_at + 窗口 + 1s）；"+
			"写成 now() 会让它与真实认领在时间上重叠", got.ScheduledFiredAt.UTC(), want.UTC())
	}
}

func TestChangeTicketStore_ReleaseStaleClaims_LateClaimIsReleased(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	// 计划时间 48h 前（已出窗），认领发生在计划时间之后 10 分钟。
	id := seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)
	if _, err := pool.Exec(ctx,
		`UPDATE change_ticket SET scheduled_fired_at = scheduled_at + interval '10 minutes' WHERE id = $1`,
		id); err != nil {
		t.Fatalf("seed late claim: %v", err)
	}

	n, err := s.ReleaseStaleClaims(ctx, now, 30*time.Minute)
	if err != nil {
		t.Fatalf("ReleaseStaleClaims: %v", err)
	}
	if n == 0 {
		t.Fatalf("晚于计划时间 10 分钟的陈旧认领必须被释放（否则永久卡死）")
	}
	if got := mustGet(t, s, id); got.ScheduledFiredAt != nil {
		t.Fatal("释放后 fired_at 必须清空")
	}
	// 释放之后必须能被漏跑路径选中，否则「释放」只是把卡死换了个形状。
	missed, err := s.MissedScheduled(ctx, now, 10)
	if err != nil {
		t.Fatalf("MissedScheduled: %v", err)
	}
	found := false
	for _, d := range missed {
		if d == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("释放后的出窗单必须进入漏跑路径（missed=%v）", missed)
	}
}

// 第 2 步释放后，MarkScheduleMissed 必须能把它落成漏跑；落成之后再也不释放。
//
// 这条守住「释放 → 落结论」的闭环：只释放不落结论，下一 tick 会再释放一次，
// 而 DueScheduled 永不收它，等于每 grace 刷一遍日志、工单仍无结论。
func TestChangeTicketStore_ReleaseStaleClaims_LateClaimSettlesAsMissed(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	id := seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)
	if _, err := pool.Exec(ctx,
		`UPDATE change_ticket SET scheduled_fired_at = scheduled_at + interval '10 minutes' WHERE id = $1`,
		id); err != nil {
		t.Fatalf("seed late claim: %v", err)
	}
	if _, err := s.ReleaseStaleClaims(ctx, now, 30*time.Minute); err != nil {
		t.Fatalf("ReleaseStaleClaims: %v", err)
	}
	ok, err := s.MarkScheduleMissed(ctx, id, now)
	if err != nil || !ok {
		t.Fatalf("MarkScheduleMissed = %v, %v", ok, err)
	}
	// 已经落成漏跑：再释放不得把它退回（否则告警每 grace 刷一遍）。
	n, err := s.ReleaseStaleClaims(ctx, now, 30*time.Minute)
	if err != nil {
		t.Fatalf("ReleaseStaleClaims(2): %v", err)
	}
	if n != 0 {
		t.Fatalf("漏跑已落结论却被释放 %d 行", n)
	}
	if got := mustGet(t, s, id); got.ScheduledFiredAt == nil {
		t.Fatal("漏跑标记被清空了")
	}
}

func TestChangeTicketStore_ReleaseStaleClaims_ExpiredClaimDoesNotHang(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now()

	// 计划时间 48 小时前（已出窗），fired_at 就在计划时间之后几秒——
	// 这正是「认领后进程崩溃、服务停机一天多才恢复」的形状：
	// 认领发生在 scheduled_at 刚过点时，而恢复已经是 24 小时之后。
	id := seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)
	if _, err := pool.Exec(ctx,
		`UPDATE change_ticket SET scheduled_fired_at = scheduled_at + interval '5 seconds' WHERE id = $1`,
		id); err != nil {
		t.Fatalf("set fired_at: %v", err)
	}

	if _, err := s.ReleaseStaleClaims(ctx, now, 30*time.Minute); err != nil {
		t.Fatalf("ReleaseStaleClaims: %v", err)
	}

	// 不管走哪条路（释放后归漏跑、还是直接落漏跑），这张单都必须
	// 「有一个调度器说得清的归宿」：要么可被判为漏跑，要么回到 due。
	// 判据：两者之中至少一处能选中它，不能两头都落空。
	due, err := s.DueScheduled(ctx, now, 10)
	if err != nil {
		t.Fatalf("DueScheduled: %v", err)
	}
	inDue := false
	for _, d := range due {
		if d == id {
			inDue = true
		}
	}
	missed, err := s.MissedScheduled(ctx, now, 10)
	if err != nil {
		t.Fatalf("MissedScheduled: %v", err)
	}
	inMissed := false
	for _, d := range missed {
		if d == id {
			inMissed = true
		}
	}
	if !inDue && !inMissed {
		got := mustGet(t, s, id)
		t.Fatalf("出窗的陈旧认领两头都落空：due=%v missed=%v status=%s fired_at=%v\n"+
			"这张单会永久卡在 approved、前端显示「定时执行中」、也不会发漏跑告警",
			inDue, inMissed, got.Status, got.ScheduledFiredAt)
	}
}

// 真正的漏跑标记在 ReleaseStaleClaims 跑过多轮之后必须纹丝不动。
//
// 这条与上一条是一对：上一轮修「漏跑单被反复释放」时加了「窗口内才释放」，
// 这一轮修「出窗陈旧认领卡死」时又加了「出窗也释放」，两条判据必须
// **同时**成立——必须靠「fired_at 是不是在计划时间附近写的」区分。
// 若不区分，漏跑单每过 grace 就被释放一次、又被标一次，告警变成噪音。
//
// 连跑三轮模拟连续几次 tick：每一轮都不许动它。
//
// 变异哨兵：把第 2 步的 `scheduled_fired_at <= scheduled_at + interval '1 minute'`
// 条件删掉 → 本用例红（漏跑单被释放）。
func TestChangeTicketStore_ReleaseStaleClaims_MissedStaysPutAcrossTicks(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now()

	// 计划时间 48 小时前 → 出窗；由 MarkScheduleMissed 正式落成漏跑。
	id := seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)
	if ok, err := s.MarkScheduleMissed(ctx, id, now); err != nil || !ok {
		t.Fatalf("MarkScheduleMissed = %v, %v", ok, err)
	}
	originalFiredAt := *mustGet(t, s, id).ScheduledFiredAt

	for i := 0; i < 3; i++ {
		// 每轮都往后推 40 分钟（越过 grace），模拟时间流逝。
		tick := now.Add(time.Duration(i+1) * 40 * time.Minute)
		if _, err := s.ReleaseStaleClaims(ctx, tick, 30*time.Minute); err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
		got := mustGet(t, s, id)
		if got.ScheduledFiredAt == nil {
			t.Fatalf("第 %d 轮把漏跑单释放了：它会立刻被重新标记，告警变成每 grace 一次的噪音", i+1)
		}
		if !got.ScheduledFiredAt.Equal(originalFiredAt) {
			t.Fatalf("第 %d 轮改写了漏跑标记的时间：%v → %v", i+1, originalFiredAt, got.ScheduledFiredAt)
		}
	}
	// 漏跑单也不该被重新标记（MarkScheduleMissed 只能成功一次）。
	if ok, err := s.MarkScheduleMissed(ctx, id, now); err != nil || ok {
		t.Fatalf("漏跑单被重复标记 = %v, %v（告警会重复发）", ok, err)
	}
}
// 漏跑标记：只对「有计划时间、没被认领、已过点且超 24 小时」的单生效，且同样只能写一次。
// MissedScheduled 选中它、MarkScheduleMissed 必须也写得进去——两者用同一个 now。
//
// 变异哨兵：把 MarkScheduleMissed 的 `scheduled_at <= $3 - 窗口` 改成 `<` → 本用例红。
//
// 为什么必须单独钉：MissedScheduled 的边界（`<=`）已由
// TestChangeTicketStore_ScheduledBoundaryBelongsToMissed 守住，但**写**的那一侧
// 没有守护。两处差一时会出现「每 tick 都选中、却永远写不进」——工单一直停在
// approved，告警永远发不出来，而且没有任何报错。
//
// 用同一个 now 造数据与查询：若一边用 time.Now() 另取时钟，毫秒漂移会让
// 恰好落在边界上的值随机滑向两侧，改坏运算符也照样绿。
func TestChangeTicketStore_MarkMissedAtWindowEdge(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	// 计划时间恰好落在 now - 窗口：这是「已出窗」的闭区间端点。
	edge := now.Add(-ScheduledCatchUpWindow)
	id := seedScheduled(t, pool, s, edge, true)

	missed, err := s.MissedScheduled(ctx, now, 10)
	if err != nil {
		t.Fatalf("MissedScheduled: %v", err)
	}
	selected := false
	for _, d := range missed {
		if d == id {
			selected = true
		}
	}
	if !selected {
		t.Fatalf("恰在窗口边界的单必须被漏跑查询选中（missed=%v）", missed)
	}
	if ok, err := s.MarkScheduleMissed(ctx, id, now); err != nil || !ok {
		t.Fatalf("恰在窗口边界的单必须能被标记为漏跑 = %v, %v", ok, err)
	}
}

func TestChangeTicketStore_MarkScheduleMissed(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now()
	id := seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)

	ok, err := s.MarkScheduleMissed(ctx, id, now)
	if err != nil || !ok {
		t.Fatalf("MarkScheduleMissed = %v, %v", ok, err)
	}
	// 第二次必须是 false：这条是「每张单只告警一次」的唯一事实，
	// 每轮都发一遍会把这个告警变成噪音。
	ok, err = s.MarkScheduleMissed(ctx, id, now)
	if err != nil || ok {
		t.Fatalf("second MarkScheduleMissed = %v, %v (must fail)", ok, err)
	}

	// 窗口内（未超 24 小时）的单不该被标成漏跑：它还在该执行的集合里，
	// 标了就等于把一次本该执行的变更悄悄咽掉。
	recent := seedScheduled(t, pool, s, time.Now().Add(-time.Hour), true)
	if ok, err := s.MarkScheduleMissed(ctx, recent, now); err != nil || ok {
		t.Fatalf("mark within window = %v, %v (must fail)", ok, err)
	}

	// 没审批的单不许标记：审批前它根本不算「该跑没跑」。
	unapproved := seedScheduled(t, pool, s, time.Now().Add(-48*time.Hour), false)
	if ok, err := s.MarkScheduleMissed(ctx, unapproved, now); err != nil || ok {
		t.Fatalf("mark unapproved = %v, %v (must fail)", ok, err)
	}
}

// ScheduledCatchUpWindow 的值必须有下限守护：它一旦被改小，
// 「漏跑」与「还在跑」的边界整体前移，凌晨跑的单可能当天中午就被判漏跑。
//
// 这条用例是与「常量改成 1 小时」这个变异配套的：此前没有任何用例断言
// 窗口的实际值，改小后 store 层 5 条用例全绿，只有 httpapi 的文案用例
// 偶然变红——也就是说这个业务上最敏感的数字，在数据层完全没有守护。
//
// 断言区间而不是精确值：允许微调（比如调整到 36 小时），但不允许缩到
// 让补跑失去意义的量级。
func TestScheduledCatchUpWindow_Sane(t *testing.T) {
	if ScheduledCatchUpWindow < 6*time.Hour {
		t.Fatalf("补跑窗口 %v 太小：一次夜间停机就会让当晚的定时单全部判成漏跑", ScheduledCatchUpWindow)
	}
	if ScheduledCatchUpWindow > 72*time.Hour {
		t.Fatalf("补跑窗口 %v 太大：服务停了三天后一开机就把三天前的意图全跑一遍", ScheduledCatchUpWindow)
	}
}

// 计划时间在 now-2h 的单必须落在 due 一侧（不在 missed）。
//
// 这是「窗口值被人改小」的**行为级**哨兵：常量改成 1h 时，
// 一张 2 小时前的单会从 due 掉进 missed，而它是完全正常的补跑对象。
// 与上面那条区间断言互补——那条守配置量级，这条守实际行为。
func TestDueScheduled_CatchesRecentPast(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now()

	id := seedScheduled(t, pool, s, now.Add(-2*time.Hour), true)

	due, err := s.DueScheduled(ctx, now, 10)
	if err != nil {
		t.Fatalf("DueScheduled: %v", err)
	}
	found := false
	for _, d := range due {
		if d == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("2 小时前到点的单必须能补跑（due=%v）", due)
	}
	missed, err := s.MissedScheduled(ctx, now, 10)
	if err != nil {
		t.Fatalf("MissedScheduled: %v", err)
	}
	for _, d := range missed {
		if d == id {
			t.Fatalf("2 小时前到点的单不该被判漏跑")
		}
	}
}

// 24 小时分界点的归属：恰好 now-24h 的单只属于 missed，不属于 due。
//
// 这条钉的是一个具体的运算符方向（due 用 `>` 而不是 `>=`）。改成 `>=`
// 会让同一张单既被执行、又被标成漏跑——两个查询各自「看起来对」，
// 只有把边界值精确摆出来才看得见冲突。
//
// 关键在**用同一个 now 变量**既造数据又查询：如果让 scheduled_at 由
// time.Now() 另算一次，两次调用之间的毫秒级漂移会让这张单落在
// 「严格大于」或「严格小于」的任意一侧，测试就变成了掷骰子。
func TestChangeTicketStore_ScheduledBoundaryBelongsToMissed(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()

	// 截到秒：库里是 timestamptz（微秒精度），边界值本身必须能被精确存下，
	// 否则纳秒被截断后就不再「恰好等于」分界点了。
	now := time.Now().Truncate(time.Second)
	at := now.Add(-24 * time.Hour)
	id := seedScheduled(t, pool, s, at, true)

	due, err := s.DueScheduled(ctx, now, 100)
	if err != nil {
		t.Fatalf("DueScheduled: %v", err)
	}
	for _, got := range due {
		if got == id {
			t.Fatal("恰好 now-24h 的单不该出现在 DueScheduled 里（应归 missed）")
		}
	}

	missed, err := s.MissedScheduled(ctx, now, 100)
	if err != nil {
		t.Fatalf("MissedScheduled: %v", err)
	}
	found := false
	for _, got := range missed {
		if got == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("恰好 now-24h 的单必须归 MissedScheduled，实际 missed = %v", missed)
	}
}

// MissedScheduled 取的是「已过 24 小时窗口、仍没人认领」的单：
// 它必须与 DueScheduled 的结果**完全不相交**——一边执行一边告警，
// 或者一张单两边都出现，都是生产事故。
func TestChangeTicketStore_MissedScheduled(t *testing.T) {
	pool := setupPool(t)
	s := NewChangeTicketStore(pool)
	ctx := context.Background()
	now := time.Now()

	overdue := seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)
	claimed := seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)
	within := seedScheduled(t, pool, s, now.Add(-time.Minute), true)
	plain := seedTicket(t, pool, s, nextSeq(t), "UPDATE a SET x = 1")

	// 直接写 fired_at 而不是走 ClaimScheduled：认领现在带「仍在补跑窗口内」
	// 的条件（否则会与 MarkScheduleMissed 抢同一行），而这张单计划时间
	// 已出窗，走认领必然失败。这里要的是「历史上有过结论」这个状态本身。
	if _, err := pool.Exec(ctx,
		`UPDATE change_ticket SET scheduled_fired_at = now() WHERE id = $1`, claimed); err != nil {
		t.Fatalf("seed claimed fired_at: %v", err)
	}

	ids, err := s.MissedScheduled(ctx, now, 100)
	if err != nil {
		t.Fatalf("MissedScheduled: %v", err)
	}
	got := make(map[int64]bool, len(ids))
	for _, id := range ids {
		got[id] = true
	}
	if !got[overdue] {
		t.Fatalf("overdue %d missing from %v", overdue, ids)
	}
	for name, id := range map[string]int64{
		"已认领": claimed, "窗口内": within, "无计划时间": plain,
	} {
		if got[id] {
			t.Fatalf("%s 的单 %d 不该出现在 MissedScheduled 里: %v", name, id, ids)
		}
	}

	// 与 DueScheduled 严格互补：两张单各自只能出现在一侧。
	//
	// 这里不能只写「交集为空」——交集断言在 fixture 的两种时间差足够大时
	// 恒成立（overdue 在 -48h、within 在 -1m，任何一侧查询写错都不会让
	// 它们同时出现），是空转断言。所以逐个断言「谁在哪一侧」。
	due, err := s.DueScheduled(ctx, now, 100)
	if err != nil {
		t.Fatalf("DueScheduled: %v", err)
	}
	inDue := make(map[int64]bool, len(due))
	for _, id := range due {
		inDue[id] = true
	}
	if !inDue[within] {
		t.Fatalf("窗口内的单 %d 必须在 DueScheduled 里，实际 due = %v", within, due)
	}
	for name, id := range map[string]int64{
		"已过窗口(overdue)": overdue, "已认领": claimed, "无计划时间": plain,
	} {
		if inDue[id] {
			t.Fatalf("%s 的单 %d 不该出现在 DueScheduled 里: %v", name, id, due)
		}
	}
	for _, id := range due {
		if got[id] {
			t.Fatalf("ticket %d appears in both due and missed", id)
		}
	}

	// 标记之后就退出该集合，第二个参数 limit 也要生效。
	if ok, err := s.MarkScheduleMissed(ctx, overdue, now); err != nil || !ok {
		t.Fatalf("mark: %v, %v", ok, err)
	}
	if ids, err = s.MissedScheduled(ctx, now, 100); err != nil {
		t.Fatalf("MissedScheduled after mark: %v", err)
	} else if len(ids) != 0 {
		t.Fatalf("after mark = %v, want empty", ids)
	}

	seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)
	seedScheduled(t, pool, s, now.Add(-48*time.Hour), true)
	if ids, err = s.MissedScheduled(ctx, now, 1); err != nil {
		t.Fatalf("MissedScheduled limit: %v", err)
	} else if len(ids) != 1 {
		t.Fatalf("limit = %v, want 1 条", ids)
	}
}
