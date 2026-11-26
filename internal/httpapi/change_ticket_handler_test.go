package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/redisq"
	"github.com/opensourceprj/datawarden/internal/store"
)

// memTickets 是内存工单存储，严格按条件更新语义实现（状态不符即失败）。
type memTickets struct {
	mu      sync.Mutex
	next    int64
	items   map[int64]*model.ChangeTicket
	execErr error // 非 nil 时模拟 FinishExecute 两次落库都失败
	// rollbackErr 非 nil 时模拟「回滚语句跑完、两次落库都没记上」
	rollbackErr error
	// beginErr / getErr 非 nil 时模拟平台库在「占位」/「读取」这一步故障
	beginErr, getErr error
	batchBusy        map[string]struct{}
	// failOnce 非 nil 时，落结果的第一次调用失败、第二次成功（模拟 store 的 persistRetry）。
	// 用它验证「重试成功就不该报 persist_failed」。
	failOnce    error
	finishCalls int
}

func newMemTickets() *memTickets {
	return &memTickets{items: map[int64]*model.ChangeTicket{}, next: 1, batchBusy: map[string]struct{}{}}
}

// LockBatch / UnlockBatch 与 store 同语义：同一批次同时只能有一个在执行 / 回滚。
func (m *memTickets) LockBatch(batchID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.batchBusy[batchID]; busy {
		return false
	}
	m.batchBusy[batchID] = struct{}{}
	return true
}

func (m *memTickets) UnlockBatch(batchID string) {
	m.mu.Lock()
	delete(m.batchBusy, batchID)
	m.mu.Unlock()
}

func (m *memTickets) Create(ctx context.Context, t *model.ChangeTicket) (int64, error) {
	ids, _, err := m.CreateBatch(ctx, []model.ChangeTicket{*t})
	if err != nil {
		return 0, err
	}
	return ids[0], nil
}

// CreateBatch 与 store 同语义：多张时生成 batch_id、按顺序赋 seq；单张 batch_id 为空。
func (m *memTickets) CreateBatch(_ context.Context, list []model.ChangeTicket) ([]int64, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	batchID := ""
	if len(list) > 1 {
		batchID = "b" + strconv.FormatInt(m.next, 10)
	}
	ids := make([]int64, 0, len(list))
	for i := range list {
		t := list[i]
		t.ID = m.next
		m.next++
		t.Status = model.TicketPending
		t.BatchID, t.Seq = batchID, i+1
		cp := t
		m.items[t.ID] = &cp
		ids = append(ids, t.ID)
	}
	return ids, batchID, nil
}

func (m *memTickets) ListByBatch(_ context.Context, batchID string) ([]model.ChangeTicket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []model.ChangeTicket{}
	for _, t := range m.items {
		if t.BatchID == batchID {
			out = append(out, *t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

func (m *memTickets) Get(_ context.Context, id int64) (*model.ChangeTicket, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return nil, store.ErrTicketNotFound
	}
	cp := *t
	return &cp, nil
}

func (m *memTickets) ListByStatus(_ context.Context, status string) ([]model.ChangeTicket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []model.ChangeTicket{}
	for _, t := range m.items {
		if status == "" || string(t.Status) == status {
			out = append(out, *t)
		}
	}
	return out, nil
}

func (m *memTickets) ListByUser(_ context.Context, userID int64) ([]model.ChangeTicket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []model.ChangeTicket{}
	for _, t := range m.items {
		if t.UserID == userID {
			out = append(out, *t)
		}
	}
	return out, nil
}

func (m *memTickets) transition(id int64, from, to model.ChangeTicketStatus, mut func(*model.ChangeTicket)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return store.ErrTicketNotFound
	}
	if t.Status != from {
		return store.ErrTicketState
	}
	t.Status = to
	if mut != nil {
		mut(t)
	}
	return nil
}

func (m *memTickets) Approve(ctx context.Context, id, reviewerID int64, comment string) error {
	// 与真实 store 一样检查 ctx：过期的 ctx 下审批必须失败（见 ApproveBatchApproveCtxPerTicket）
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.transition(id, model.TicketPending, model.TicketApproved, func(t *model.ChangeTicket) {
		t.ReviewerID, t.ReviewComment = &reviewerID, comment
	})
}

func (m *memTickets) Reject(_ context.Context, id, reviewerID int64, comment string) error {
	return m.transition(id, model.TicketPending, model.TicketRejected, func(t *model.ChangeTicket) {
		t.ReviewerID, t.ReviewComment = &reviewerID, comment
	})
}

func (m *memTickets) Cancel(_ context.Context, id, userID int64) error {
	m.mu.Lock()
	t, ok := m.items[id]
	// pending / approved 可撤（后者是批次里轮不到执行的那些），executing 起不可撤，与 store 一致。
	allowed := ok && t.UserID == userID && (t.Status == model.TicketPending || t.Status == model.TicketApproved)
	status := model.TicketPending
	if ok {
		status = t.Status
	}
	m.mu.Unlock()
	if !allowed {
		return store.ErrTicketState
	}
	return m.transition(id, status, model.TicketCanceled, nil)
}

func (m *memTickets) BeginExecute(_ context.Context, id int64) (bool, error) {
	if m.beginErr != nil {
		return false, m.beginErr
	}
	m.mu.Lock()
	t, ok := m.items[id]
	blocked := false
	if ok && t.BatchID != "" {
		// 与 store 的 NOT EXISTS 子查询同语义：前序有未执行成功的就不能执行。
		for _, p := range m.items {
			if p.BatchID == t.BatchID && p.Seq < t.Seq && p.Status != model.TicketExecuted {
				blocked = true
			}
		}
	}
	m.mu.Unlock()
	if blocked || !ok {
		return false, nil
	}
	err := m.transition(id, model.TicketApproved, model.TicketExecuting, nil)
	if errors.Is(err, store.ErrTicketState) {
		return false, nil
	}
	return err == nil, err
}

func (m *memTickets) FinishExecute(ctx context.Context, id int64, affected int64, elapsedMs int64, execErr string, unknown bool) error {
	return retryPersist(func() error { return m.finishExecuteOnce(ctx, id, affected, elapsedMs, execErr, unknown) })
}

func (m *memTickets) finishExecuteOnce(_ context.Context, id int64, affected int64, elapsedMs int64, execErr string, unknown bool) error {
	// 与 store 一致：存储层故障（failOnce）再试一次，两次都失败才算没记上。
	if err := m.takeTransient(); err != nil {
		return err
	}
	if m.execErr != nil {
		return m.execErr
	}
	to := model.TicketExecuted
	if execErr != "" {
		to = model.TicketFailed
	} else if unknown {
		// 与 store 一致：没有报错就不打「结果未定」标记
		unknown = false
	}
	return m.transition(id, model.TicketExecuting, to, func(t *model.ChangeTicket) {
		now := time.Now()
		t.ExecutedAt, t.ExecElapsedMs, t.AffectedRows, t.ExecError, t.ExecUnknown = &now, elapsedMs, affected, execErr, unknown
	})
}

func (m *memTickets) BeginRollback(_ context.Context, id, by int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		// 与 store 一致：占位 UPDATE 0 行，不是「不存在」错误。
		return false, nil
	}
	// 与 store 一致：executed（且未回滚过）、rollback_failed、结果未定的 failed 可回滚。
	claimable := (t.Status == model.TicketExecuted && t.RollbackAt == nil) ||
		t.Status == model.TicketRollbackFailed || (t.Status == model.TicketFailed && t.ExecUnknown)
	if !claimable {
		return false, nil
	}
	// 后序可能仍生效（executing / executed / rollback_failed / 结果未定的 failed）的不能先回滚（必须逆序）。
	for _, n := range m.items {
		if n.BatchID == t.BatchID && t.BatchID != "" && n.Seq > t.Seq &&
			(n.Status == model.TicketExecuted || n.Status == model.TicketExecuting ||
				n.Status == model.TicketRollbackFailed || (n.Status == model.TicketFailed && n.ExecUnknown)) {
			return false, nil
		}
	}
	t.RollbackBy = &by
	return true, nil
}

// recoveredNoteStub 与 store.recoveredNote 同口径（测试里不引用未导出常量，保持同一句话）。
const recoveredNoteStub = "[结果未定] 上次执行途中服务重启，这条语句可能已经在目标库生效，只是结果没有记上。" +
	"执行之前请先到目标库核实；重新执行会让语句再跑一遍。"

// RecoverOne / SkipRollback 与 store 同语义。
func (m *memTickets) RecoverOne(_ context.Context, id int64) (bool, error) {
	err := m.transition(id, model.TicketExecuting, model.TicketApproved, func(t *model.ChangeTicket) {
		// 与 store 一致：**追加**而不是仅在为空时写，历史报错要留着
		if t.ExecError == "" {
			t.ExecError = recoveredNoteStub
		} else {
			t.ExecError = recoveredNoteStub + "\n" + t.ExecError
		}
	})
	if errors.Is(err, store.ErrTicketState) || errors.Is(err, store.ErrTicketNotFound) {
		return false, nil
	}
	return err == nil, err
}

// skipRollbackNoteStub 与 store.skipRollbackNote 同口径：前端按前缀 "[无需回滚]" 判断。
const skipRollbackNoteStub = "[无需回滚] DBA 已到目标库核实：前向语句没有生效，没有需要撤回的改动。"

func (m *memTickets) SkipRollback(_ context.Context, id, by int64, note string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return store.ErrTicketNotFound
	}
	if !t.ExecUnknown || (t.Status != model.TicketFailed && t.Status != model.TicketRollbackFailed) {
		return store.ErrTicketState
	}
	now := time.Now()
	t.Status, t.RollbackAt, t.RollbackBy, t.RollbackAffectedRows, t.RollbackError =
		model.TicketRolledBack, &now, &by, 0, skipRollbackNoteStub+" "+note
	return nil
}

// UpdateRollback 与 store 同语义：只在 executed 状态补齐回滚语句。
func (m *memTickets) UpdateRollback(_ context.Context, id int64, rollbackSQL, source string, snap []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return store.ErrTicketNotFound
	}
	if t.Status != model.TicketExecuted {
		return store.ErrTicketState
	}
	if rollbackSQL != "" {
		t.RollbackSQL = rollbackSQL
	}
	t.RollbackSource = source
	if len(snap) > 0 {
		t.Snapshot = snap
	}
	return nil
}

func (m *memTickets) FinishRollback(ctx context.Context, id, by int64, affected int64, rollbackErr string) error {
	return retryPersist(func() error { return m.finishRollbackOnce(ctx, id, by, affected, rollbackErr) })
}

func (m *memTickets) finishRollbackOnce(_ context.Context, id, by int64, affected int64, rollbackErr string) error {
	if err := m.takeTransient(); err != nil {
		return err
	}
	if m.rollbackErr != nil {
		return m.rollbackErr
	}
	to := model.TicketRolledBack
	if rollbackErr != "" {
		to = model.TicketRollbackFailed
	}
	m.mu.Lock()
	t, ok := m.items[id]
	if !ok {
		m.mu.Unlock()
		return store.ErrTicketNotFound
	}
	if t.RollbackBy == nil || *t.RollbackBy != by {
		// 与 store 一致：FinishRollback 只认本次占位人（rollback_by = by）
		m.mu.Unlock()
		return store.ErrTicketState
	}
	// 首次回滚从 executed（或结果未定的 failed）起，重试从 rollback_failed 起
	from := model.TicketExecuted
	if t.Status == model.TicketRollbackFailed || t.Status == model.TicketFailed {
		from = t.Status
	}
	m.mu.Unlock()
	return m.transition(id, from, to, func(t *model.ChangeTicket) {
		now := time.Now()
		t.RollbackAt, t.RollbackAffectedRows, t.RollbackError = &now, affected, rollbackErr
	})
}

// takeTransient 模拟 store.persistRetry：failOnce 只让第一次落库失败，随后清掉。
// 它被刻意放在两次尝试之间——调用方（FinishExecute / FinishRollback）会为
// 存储层故障再调一次，与 store 的实现对齐；只有两次都失败才算真的没记上。
func (m *memTickets) takeTransient() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finishCalls++
	if m.failOnce != nil {
		err := m.failOnce
		m.failOnce = nil
		return err
	}
	return nil
}

// retryPersist 与 store.persistRetry 同口径：存储层故障再试一次。
func retryPersist(fn func() error) error {
	err := fn()
	if err == nil {
		return nil
	}
	return fn()
}

// changeStub 是可写的 adapter 替身：记录执行过的语句，返回预设结果。
type changeStub struct {
	// snapshotRows 是「执行前取原值」那条 SELECT 返回的行；nil 表示命中了零行。
	snapshotRows [][]any
	// tableMissing 为 true 时模拟「读不到表结构」（表名写错 / 账号看不到这张表）。
	tableMissing bool
	// keyCount 是读回的主键个数（模拟 MySQL 的 LAST_INSERT_ID 推算）。
	keyCount int
	readOnly bool
	execErr  error
	affected int64
	// failOn 非 nil 时，语句包含该子串即返回 execErr，用于模拟「第 N 条失败」。
	failOn string
	// delay 让每次执行阻塞一会儿，用来验证「预算不该在语句之前就开始算」。
	delay time.Duration
	got    []string
}

func (s *changeStub) Ping(context.Context) error                           { return nil }
func (s *changeStub) ListDatabases(context.Context) ([]string, error)      { return nil, nil }
func (s *changeStub) ListTables(context.Context, string) ([]string, error) { return nil, nil }
func (s *changeStub) Query(context.Context, string, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (s *changeStub) QueryWithArgs(context.Context, string, []any, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (s *changeStub) Close() error { return nil }

// TableMeta 提供表结构：只有 snapshotRows 非空时才认为「读到了表」。
func (s *changeStub) TableMeta(_ context.Context, schema, table string) (*adapter.TableMeta, error) {
	if s.tableMissing {
		return nil, fmt.Errorf("table not found in stub")
	}
	return &adapter.TableMeta{
		Schema:    schema,
		Table:     table,
		Qualified: "`" + schema + "`.`" + table + "`",
		Quote:     func(v string) string { return "`" + v + "`" },
		Columns:   []adapter.ColumnMeta{{Name: "id", DataType: "int"}, {Name: "v", DataType: "varchar"}},
		Key:       []string{"id"},
	}, nil
}

// QueryInDatabaseWithArgs 只服务快照那条 SELECT：返回预置的行。
func (s *changeStub) QueryInDatabaseWithArgs(context.Context, string, string, []any, int) (*adapter.QueryResult, error) {
	res := &adapter.QueryResult{Columns: []string{"id", "v"}}
	for _, r := range s.snapshotRows {
		res.Rows = append(res.Rows, r)
	}
	res.RowCount = len(res.Rows)
	return res, nil
}

// LastInsertKeys 模拟 MySQL 的自增主键：返回从 1 起的 keyCount 个。
func (s *changeStub) LastInsertKeys(context.Context, string, string, int) ([]string, error) {
	out := make([]string, 0, s.keyCount)
	for i := 1; i <= s.keyCount; i++ {
		out = append(out, strconv.Itoa(i))
	}
	return out, nil
}

// AutoIncrementSeq 模拟「执行前的自增起点」：替身里固定从 1 开始。
func (s *changeStub) AutoIncrementSeq(context.Context, string, string, string) (int64, bool, error) {
	if s.keyCount <= 0 {
		return 0, false, nil
	}
	return 1, true, nil
}

// LastInsertRange 模拟「执行后的区间」：起点 1，终点 keyCount。
func (s *changeStub) LastInsertRange(_ context.Context, _, _ string, from int64) (int64, int64, bool, error) {
	if s.keyCount <= 0 || from <= 0 {
		return 0, 0, false, nil
	}
	return from, int64(s.keyCount), true, nil
}

func (s *changeStub) ProbeWrite(context.Context) error {
	if s.readOnly {
		return adapter.ErrReadOnlyAccount
	}
	return nil
}

func (s *changeStub) ExecInDatabase(ctx context.Context, _, sql string) (int64, error) {
	s.got = append(s.got, sql)
	if s.delay > 0 && (s.failOn == "" || strings.Contains(sql, s.failOn)) {
		// 与真实驱动一致：超时 / 取消时带着 ctx 的错误返回，没有结果可报。
		// 设了 failOn 时只有命中的语句阻塞：同批里其余语句要在超时之内正常跑完。
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if s.failOn != "" && !strings.Contains(sql, s.failOn) {
		return s.affected, nil
	}
	return s.affected, s.execErr
}

type changeFixture struct {
	tickets *memTickets
	stub    *changeStub
	enf     *recordingEnforcer
	datasrc *memDatasources
	handler *ChangeTicketHandler
	engine  *gin.Engine
	// factoryErr 非 nil 时 AdapterFactory 直接失败（连不上目标库）
	factoryErr error
}

func newChangeFixture(t *testing.T, role string, readOnly bool) *changeFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	f := &changeFixture{
		tickets: newMemTickets(),
		stub:    &changeStub{readOnly: readOnly, affected: 5},
		enf:     &recordingEnforcer{allowed: true},
		datasrc: &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "mysql主库", Type: model.TypeMySQL},
			{ID: 2, Name: "redis", Type: model.TypeRedis},
		}},
	}
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	f.handler = &ChangeTicketHandler{
		Tickets:  f.tickets,
		Datasrc:  f.datasrc,
		Factory: func(int64) (adapter.Adapter, error) {
			if f.factoryErr != nil {
				return nil, f.factoryErr
			}
			return f.stub, nil
		},
		Service:  &changesvc.Service{Timeout: time.Second},
		Enforcer: f.enf,
	}
	f.engine = NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "correct", "bob": "correct"}, role: role}, Issuer: issuer},
		Change:      f.handler,
	})
	return f
}

func (f *changeFixture) do(t *testing.T, token, method, path, body string) (int, map[string]any) {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

const validTicket = `{"datasource_id":1,"database":"shop","title":"改配置","reason":"运营要求",` +
	`"sql_text":"UPDATE cfg SET v = 2 WHERE id = 1","rollback_sql":"UPDATE cfg SET v = 1 WHERE id = 1"}`

// 提交校验：单条里塞多条语句要报条数；DROP TABLE 要拒；缺回滚语句要拒；Redis 要拒。
func TestChangeTicket_Create_Validation(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		want     int
		contains string
	}{
		{"单条里塞多条语句", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","sql_text":"UPDATE a SET x = 1; UPDATE b SET y = 2;","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "当前包含 2 条"},
		{"DROP TABLE", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","sql_text":"DROP TABLE a","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "DROP TABLE"},
		// 回滚语句不再由任何人填写：只校验变更语句本身
		{"只给变更语句即可", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","sql_text":"UPDATE a SET x = 1"}`, http.StatusCreated, ""},
		// 旧调用方带来的 rollback_sql 被忽略，不会覆盖平台自动生成的语句
		{"旧的 rollback_sql 被忽略", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}`, http.StatusCreated, ""},
		{"旧的 rollback_sql 不合法也忽略", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","sql_text":"UPDATE a SET x = 1","rollback_sql":"TRUNCATE TABLE a"}`, http.StatusCreated, ""},
		// 「不支持的类型」现在不再存在：四种数据源都能提工单。这条改测「语句形态与类型不匹配」，
		// Redis 上写 SQL 会被命令白名单拒掉。
		{"Redis 上写 SQL", `{"datasource_id":2,"database":"0","title":"t","reason":"r","sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "Redis 变更命令不合法"},
		{"缺原因", `{"datasource_id":1,"database":"shop","title":"t","sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "变更原因"},
		// statements 形式
		{"第 2 条语句为空", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","statements":[{"sql_text":"UPDATE a SET x = 1"},{"sql_text":"  "}]}`, http.StatusBadRequest, "第 2 条"},
		{"第 2 条是 DROP TABLE", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","statements":[{"sql_text":"UPDATE a SET x = 1","rollback_sql":"UPDATE a SET x = 0"},{"sql_text":"DROP TABLE b","rollback_sql":"SELECT 1"}]}`, http.StatusBadRequest, "第 2 条"},
		{"超过上限", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","statements":[` + strings.Repeat(`{"sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"},`, maxChangeBatch+1) + `{"sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}]}`, http.StatusBadRequest, "一次最多提交"},
		{"未传 statements 时按单条处理", validTicket, http.StatusCreated, ""},
		{"statements 为空数组时回退到单条", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","statements":[],"sql_text":"UPDATE a SET x = 1"}`, http.StatusCreated, ""},
		{"两种写法同时给", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","sql_text":"UPDATE a SET x = 1","statements":[{"sql_text":"UPDATE b SET y = 2"}]}`, http.StatusBadRequest, "只能用一种写法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newChangeFixture(t, "developer", false)
			code, body := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", c.body)
			if code != c.want {
				t.Fatalf("status = %d, body = %v", code, body)
			}
			if c.contains != "" && !strings.Contains(body["error"].(string), c.contains) {
				t.Fatalf("error = %q, want contains %q", body["error"], c.contains)
			}
			if c.want != http.StatusCreated && len(f.tickets.items) != 0 {
				t.Fatal("invalid ticket must not be stored")
			}
		})
	}
}

// 四种数据源都能提交工单：类型不再被拒，语句形态按类型分别校验（需要手写回滚）。
func TestChangeTicket_Create_AllDatasourceTypes(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "pg", Type: model.TypePostgreSQL},
		{ID: 2, Name: "redis", Type: model.TypeRedis},
		{ID: 3, Name: "mongo", Type: model.TypeMongoDB},
		{ID: 4, Name: "mysql", Type: model.TypeMySQL},
	}}
	f := newChangeFixture(t, "developer", false)
	f.datasrc = ds
	f.handler.Datasrc = ds
	// Redis 的变更链路需要 RedisFactory（真实装配里是复用的客户端）；
	// 这里给一个不会真的连库的执行器：提交阶段只用到写权限探测（替身返回可写），
	// 真正执行 Redis 命令的行为在 changesvc / redisq 的测试里覆盖。
	f.handler.RedisFactory = func(context.Context, int64) (*RedisTarget, error) {
		// 生产环境这里是 redisq.QueryService（包着复用的客户端）；测试不连库，
		// 给一个 nil 客户端的 QueryService —— 提交阶段只用到写权限探测（替身放行）。
		return &RedisTarget{Query: redisq.NewQueryService(nil, 0)}, nil
	}

	cases := []struct {
		name   string
		body   string
		status int
	}{
		{"postgresql", `{"datasource_id":1,"database":"public","title":"t","reason":"r","sql_text":"UPDATE cfg SET v = 1 WHERE id = 1","rollback_sql":"UPDATE cfg SET v = 0 WHERE id = 1"}`, http.StatusCreated},
		{"redis", `{"datasource_id":2,"database":"3","title":"t","reason":"r","sql_text":"SET a 1\nHSET h f v","rollback_sql":"DEL a"}`, http.StatusCreated},
		{"mongodb", `{"datasource_id":3,"database":"shop","title":"t","reason":"r","sql_text":"db.users.updateOne({\"_id\": 1}, {\"$set\": {\"a\": 2}})","rollback_sql":"db.users.updateOne({\"_id\": 1}, {\"$set\": {\"a\": 1}})"}`, http.StatusCreated},
		{"mysql", `{"datasource_id":4,"database":"shop","title":"t","reason":"r","sql_text":"UPDATE cfg SET v = 1 WHERE id = 1","rollback_sql":"UPDATE cfg SET v = 0 WHERE id = 1"}`, http.StatusCreated},
		// 命令不在白名单 / 操作不受支持
		{"redis 只读命令", `{"datasource_id":2,"database":"3","title":"t","reason":"r","sql_text":"GET a","rollback_sql":"DEL a"}`, http.StatusBadRequest},
		{"redis 清库", `{"datasource_id":2,"database":"3","title":"t","reason":"r","sql_text":"FLUSHALL","rollback_sql":"DEL a"}`, http.StatusBadRequest},
		{"mongo aggregate", `{"datasource_id":3,"database":"shop","title":"t","reason":"r","sql_text":"db.users.aggregate([])","rollback_sql":"SELECT 1"}`, http.StatusBadRequest},
		{"mongo 无条件删除", `{"datasource_id":3,"database":"shop","title":"t","reason":"r","sql_text":"db.users.deleteMany({})","rollback_sql":"SELECT 1"}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			token := loginAndGetToken(t, f.engine, "alice", "correct")
			code, body := f.do(t, token, http.MethodPost, "/api/v1/change-tickets", c.body)
			if code != c.status {
				t.Fatalf("status = %d, body = %v", code, body)
			}
		})
	}
}


// 平台能自动生成回滚时，回滚语句可以不填：工单上会带上来源标记与采集到的快照，
// 这条 INSERT 的主键要等执行后才读得到，所以先留空（rollback_source=none）。
func TestChangeTicket_Create_AutoRollback(t *testing.T) {
	// 用 dba 角色：后面的审批（= 执行）要过角色门禁
	f := newChangeFixture(t, "dba", false)
	f.datasrc.items = []model.Datasource{
		{ID: 1, Name: "mysql主库", Type: model.TypeMySQL},
		{ID: 5, Name: "pg", Type: model.TypePostgreSQL},
	}
	token := loginAndGetToken(t, f.engine, "alice", "correct")

	// 表结构与「命中的行」都由替身提供：update 能自动生成回滚，insert 要等执行后补。
	f.stub.snapshotRows = [][]any{{int64(1), "old"}}
	body := `{"datasource_id":1,"database":"shop","title":"改配置","reason":"r",` +
		`"sql_text":"UPDATE cfg SET v = 'new' WHERE id = 1"}`
	code, resp := f.do(t, token, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", code, resp)
	}
	tk := f.tickets.items[int64(resp["id"].(float64))]
	if tk.RollbackSource != model.RollbackAuto || tk.RollbackSQL == "" {
		t.Fatalf("ticket = %+v", tk)
	}
	if !strings.Contains(tk.RollbackSQL, "WHERE `id` = 1") {
		t.Fatalf("rollback = %q", tk.RollbackSQL)
	}
	// 快照落库：回滚要按它生成（含执行前取到的原值）
	if len(tk.Snapshot) == 0 || !strings.Contains(string(tk.Snapshot), "'old'") {
		t.Fatalf("snapshot = %s (warn %q)", tk.Snapshot, tk.RollbackWarning)
	}

	// INSERT：表结构读得到、主键由数据库生成 → 提交时先留空，执行后补
	f.stub.keyCount = 2
	// 之前那条 UPDATE 用的是 affected=5，这里改回 2 行让「读回几个主键」与它对上
	f.stub.affected = 2
	body = `{"datasource_id":1,"database":"shop","title":"插一行","reason":"r",` +
		`"sql_text":"INSERT INTO cfg (v) VALUES ('a'), ('b')"}`
	code, resp = f.do(t, token, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("insert status = %d, body = %v", code, resp)
	}
	tk = f.tickets.items[int64(resp["id"].(float64))]
	if tk.RollbackSource != model.RollbackNone || tk.RollbackSQL != "" {
		t.Fatalf("insert ticket = %+v (回滚要等执行后读主键)", tk)
	}

	// 审批（= 执行）成功后补上回滚语句：DELETE ... WHERE id IN (读回的主键)
	// 换个人提交最后一张：默认 fixture 里所有账号都是同一角色，但对「别人的工单」
	// 才能审批——先以 alice 提交、再切 bob 审批会拿到不同的 user_id。
	bob := loginAndGetToken(t, f.engine, "bob", "correct")
	id := int64(resp["id"].(float64))
	f.tickets.mu.Lock()
	f.tickets.items[id].UserID = 99 // 装作别人提交的
	f.tickets.mu.Unlock()
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["status"] != string(model.TicketExecuted) {
		t.Fatalf("approve = %d %v", code, resp)
	}
	tk = f.tickets.items[id]
	if tk.RollbackSource != model.RollbackAuto || !strings.HasPrefix(tk.RollbackSQL, "DELETE FROM `shop`.`cfg` WHERE `id` IN (") {
		t.Logf("exec log: %v", f.stub.got)
		t.Fatalf("after execute: source=%s rollback=%q status=%s err=%v snap=%s warn=%q",
			tk.RollbackSource, tk.RollbackSQL, tk.Status, resp["error"], tk.Snapshot, tk.RollbackWarning)
	}
}

// 多条语句：按顺序建出多张工单并绑定批次，标题带序号，单张不带。
func TestChangeTicket_CreateBatch(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	// 两条都能自动回滚（DDL 现在不允许提交：结构变更无法自动撤销）
	body := `{"datasource_id":1,"database":"shop","title":"上线","reason":"r","statements":[` +
		`{"sql_text":"UPDATE a SET v = 1 WHERE id = 1"},` +
		`{"sql_text":"INSERT INTO a (v) VALUES (2)"}]}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", code, resp)
	}
	ids := resp["ids"].([]any)
	batchID := resp["batch_id"].(string)
	if len(ids) != 2 || batchID == "" || resp["id"] != ids[0] {
		t.Fatalf("body = %v", resp)
	}
	first := f.tickets.items[int64(ids[0].(float64))]
	second := f.tickets.items[int64(ids[1].(float64))]
	if first.Title != "上线（1/2）" || second.Title != "上线（2/2）" || first.Seq != 1 || second.Seq != 2 || first.BatchID != batchID {
		t.Fatalf("tickets = %+v / %+v", first, second)
	}

	// 申请人可以看自己的批次
	code, resp = f.do(t, alice, http.MethodGet, "/api/v1/change-batches/"+batchID, "")
	if code != http.StatusOK || len(resp["items"].([]any)) != 2 {
		t.Fatalf("list batch status = %d, body = %v", code, resp)
	}
	// 单张：batch_id 为空
	code, resp = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", validTicket)
	if code != http.StatusCreated || resp["batch_id"] != "" {
		t.Fatalf("single status = %d, body = %v", code, resp)
	}
}

// 整批通过：按 seq 顺序执行；中途失败即停，后面的保持 pending；已执行的跳过不重复跑。
func TestChangeTicket_ApproveBatch_StopsOnFailure(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2", "UPDATE c SET z = 3")

	f.stub.failOn, f.stub.execErr = "UPDATE b", errors.New("Error 1054: Unknown column 'y'")
	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{"comment":"可以"}`)
	if code != http.StatusOK || body["stopped"] != true {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	results := body["results"].([]any)
	if len(results) != 2 || results[1].(map[string]any)["status"] != string(model.TicketFailed) {
		t.Fatalf("results = %v", results)
	}
	if !strings.Contains(results[1].(map[string]any)["error"].(string), "Unknown column") {
		t.Fatalf("results = %v", results)
	}
	if len(f.stub.got) != 2 || f.tickets.items[ids[2]].Status != model.TicketPending {
		t.Fatalf("executed = %v, third = %s", f.stub.got, f.tickets.items[ids[2]].Status)
	}

	// 再点整批通过：第 1 张跳过，第 2 张是 failed → 立刻停止，第 3 张仍 pending
	f.stub.failOn, f.stub.execErr = "", nil
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	results = body["results"].([]any)
	if code != http.StatusOK || body["stopped"] != true || len(results) != 2 || len(f.stub.got) != 2 {
		t.Fatalf("status = %d, results = %v", code, results)
	}
	if results[0].(map[string]any)["skipped"] != true {
		t.Fatalf("executed ticket must be skipped, got %v", results[0])
	}

	// 整批回滚：未生效的（failed / pending）跳过，只回滚已生效的第 1 张
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	if code != http.StatusOK || body["stopped"] != false {
		t.Fatalf("rollback status = %d, body = %v", code, body)
	}
	if len(f.stub.got) != 3 || f.stub.got[2] != "ROLLBACK a" || f.tickets.items[ids[0]].Status != model.TicketRolledBack {
		t.Fatalf("executed = %v", f.stub.got)
	}
}

// 整批通过全部成功，再整批逆序回滚。
func TestChangeTicket_BatchApproveAndRollbackOrder(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2", "UPDATE c SET z = 3")

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusOK || body["stopped"] != false {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if strings.Join(f.stub.got, "|") != "UPDATE a SET x = 1|UPDATE b SET y = 2|UPDATE c SET z = 3" {
		t.Fatalf("executed = %v", f.stub.got)
	}
	// 单张回滚第 1 张被拦：后面的还生效着，必须逆序
	code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(ids[0]))+"/rollback", `{}`)
	if code != http.StatusConflict || len(f.stub.got) != 3 {
		t.Fatalf("out-of-order rollback status = %d", code)
	}

	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	if code != http.StatusOK || body["stopped"] != false {
		t.Fatalf("rollback status = %d, body = %v", code, body)
	}
	if strings.Join(f.stub.got[3:], "|") != "ROLLBACK c|ROLLBACK b|ROLLBACK a" {
		t.Fatalf("rollback order = %v", f.stub.got[3:])
	}
	for _, id := range ids {
		if f.tickets.items[id].Status != model.TicketRolledBack {
			t.Fatalf("ticket %d = %s", id, f.tickets.items[id].Status)
		}
	}
}

// 批次里只要有自己提交的工单就整批拒绝，一张都不执行；非 DBA 不能操作别人的批次。
func TestChangeTicket_BatchGuards(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	// 当前登录用户在 memUsers 里固定是 uid=1
	_, batchID := seedBatch(f, 1, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	code, _ := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusConflict || len(f.stub.got) != 0 {
		t.Fatalf("self approve status = %d, exec count = %d", code, len(f.stub.got))
	}
	// 自己的批次可以看
	if code, _ := f.do(t, alice, http.MethodGet, "/api/v1/change-batches/"+batchID, ""); code != http.StatusOK {
		t.Fatalf("own batch list status = %d", code)
	}

	// 开发者：不能看别人的批次（回 404 而不是 403——403 会被前端当成掉线强制重登），也不能整批通过
	f2 := newChangeFixture(t, "developer", false)
	alice2 := loginAndGetToken(t, f2.engine, "alice", "correct")
	_, other := seedBatch(f2, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	if code, body := f2.do(t, alice2, http.MethodGet, "/api/v1/change-batches/"+other, ""); code != http.StatusNotFound {
		t.Fatalf("developer list others batch status = %d, body = %v", code, body)
	}
	if code, _ := f2.do(t, alice2, http.MethodPost, "/api/v1/change-batches/"+other+"/approve", `{}`); code != http.StatusForbidden {
		t.Fatalf("developer approve batch status = %d", code)
	}
	// 不存在的批次
	if code, _ := f.do(t, alice, http.MethodGet, "/api/v1/change-batches/nope", ""); code != http.StatusNotFound {
		t.Fatalf("unknown batch status = %d", code)
	}
}

// 整批回滚中途失败：停在失败的那张；修正后再点，失败的那张重试，已回滚的跳过。
// approved 的工单（轮不到执行的）申请人可以撤销。
func TestChangeTicket_RollbackBatchRetry(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")

	// 两张都执行
	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusOK || body["stopped"] != false {
		t.Fatalf("approve status = %d, body = %v", code, body)
	}
	// 第 2 张的回滚失败
	f.stub.failOn, f.stub.execErr = "ROLLBACK b", errors.New("Error 1451: foreign key")
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	results := body["results"].([]any)
	if code != http.StatusOK || body["stopped"] != true || len(results) != 1 {
		t.Fatalf("rollback status = %d, body = %v", code, body)
	}
	if results[0].(map[string]any)["status"] != string(model.TicketRollbackFailed) {
		t.Fatalf("results = %v", results)
	}
	if f.tickets.items[ids[0]].Status != model.TicketExecuted {
		t.Fatalf("seq 1 must be untouched, got %s", f.tickets.items[ids[0]].Status)
	}

	// 单张回滚第 1 张：后序回滚失败（可能仍生效），被拦
	code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(ids[0]))+"/rollback", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("out-of-order rollback status = %d", code)
	}

	// 修正后重试整批回滚：第 2 张重试成功，第 1 张接着回滚
	f.stub.failOn, f.stub.execErr = "", nil
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	results = body["results"].([]any)
	if code != http.StatusOK || body["stopped"] != false || len(results) != 2 {
		t.Fatalf("retry status = %d, body = %v", code, body)
	}
	if strings.Join(f.stub.got[2:], "|") != "ROLLBACK b|ROLLBACK b|ROLLBACK a" {
		t.Fatalf("executed = %v", f.stub.got)
	}

	// 再点一次：全部跳过，不再执行
	_, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	results = body["results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["skipped"] != true || len(f.stub.got) != 5 {
		t.Fatalf("results = %v, executed = %v", results, f.stub.got)
	}
}

// 批次执行中途失败后：剩余 pending 的轮不到执行，申请人可撤销后重新提交；
// 已通过的（approved）同样可撤。
func TestChangeTicket_CancelStuckBatchTickets(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct") // uid=1
	ids, batchID := seedBatch(f, 1, "UPDATE a SET x = 1", "UPDATE b SET y = 2", "UPDATE c SET z = 3")
	// 自己提交的批次不能整批审批：直接把第 1 张标成 failed、第 2 张标成 approved 来模拟「中途失败」
	f.tickets.mu.Lock()
	f.tickets.items[ids[0]].Status = model.TicketFailed
	f.tickets.items[ids[1]].Status = model.TicketApproved
	f.tickets.mu.Unlock()

	// 第 2 张轮不到执行
	code, _ := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(ids[1]))+"/execute", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("execute stuck ticket status = %d", code)
	}
	// 整批再点：申请人本人是 uid=1，自审拦截（409）；中途失败后的批次不能由申请人整批审批
	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("self approve status = %d, body = %v", code, body)
	}

	// 申请人撤销 approved 与 pending 的
	for _, id := range ids[1:] {
		code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(id))+"/cancel", `{}`)
		if code != http.StatusOK {
			t.Fatalf("cancel %d status = %d", id, code)
		}
	}
	if f.tickets.items[ids[1]].Status != model.TicketCanceled || f.tickets.items[ids[2]].Status != model.TicketCanceled {
		t.Fatal("stuck tickets must be cancelable")
	}
}

// 批次里已有 approved（崩溃恢复后）的工单：整批通过直接执行，不再审批；非 DBA 的回滚入口 403。
func TestChangeTicket_ApproveBatchApprovedAndGuards(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	_ = f.tickets.Approve(context.Background(), ids[0], 7, "早先批过")
	f.tickets.mu.Lock()
	before := len(f.tickets.items[ids[0]].ReviewComment)
	f.tickets.mu.Unlock()

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{"comment":"这次的意见"}`)
	if code != http.StatusOK || body["stopped"] != false {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if len(f.stub.got) != 2 {
		t.Fatalf("executed = %v", f.stub.got)
	}
	// 早先的审批意见不被覆盖
	f.tickets.mu.Lock()
	after := f.tickets.items[ids[0]].ReviewComment
	f.tickets.mu.Unlock()
	if before == 0 || after != "早先批过" {
		t.Fatalf("review comment overwritten: %q", after)
	}

	// 不存在的批次
	for _, path := range []string{"/approve", "/rollback"} {
		if code, _ := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/nope"+path, `{}`); code != http.StatusNotFound {
			t.Fatalf("unknown batch %s status = %d", path, code)
		}
	}
	// 开发者不能整批回滚（角色门禁，刻意 403）
	f2 := newChangeFixture(t, "developer", false)
	alice2 := loginAndGetToken(t, f2.engine, "alice", "correct")
	_, other := seedBatch(f2, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	if code, _ := f2.do(t, alice2, http.MethodPost, "/api/v1/change-batches/"+other+"/rollback", `{}`); code != http.StatusForbidden {
		t.Fatalf("developer rollback batch status = %d", code)
	}
	// 自动执行未配置：整批回滚同样 503，且不连库
	f4 := newChangeFixture(t, "dba", false)
	f4.handler.Service = nil
	alice4 := loginAndGetToken(t, f4.engine, "alice", "correct")
	_, bid4 := seedBatch(f4, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	if code, _ := f4.do(t, alice4, http.MethodPost, "/api/v1/change-batches/"+bid4+"/rollback", `{}`); code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured rollback status = %d", code)
	}
	if len(f4.stub.got) != 0 {
		t.Fatalf("nothing may run without service, got %v", f4.stub.got)
	}
	// 自动执行未配置：一张都不批
	f3 := newChangeFixture(t, "dba", false)
	f3.handler.Service = nil
	alice3 := loginAndGetToken(t, f3.engine, "alice", "correct")
	_, bid := seedBatch(f3, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	code, _ = f3.do(t, alice3, http.MethodPost, "/api/v1/change-batches/"+bid+"/approve", `{}`)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured status = %d", code)
	}
	for _, tk := range f3.tickets.items {
		if tk.Status != model.TicketPending {
			t.Fatalf("no ticket may be approved, got %s", tk.Status)
		}
	}
}

// 批次的各个停止分支：不是 pending / approved / executed 的工单让整批通过停下；
// 正在执行的让整批回滚停下（不能当成「没有可回滚内容」跳过）；
// 批次被别的请求占着时，结果行带工单状态并停止。
func TestChangeTicket_BatchStopBranches(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")

	// 第 2 张被申请人撤销：第 1 张照常执行，整批通过走到第 2 张时停下
	_ = f.tickets.Cancel(context.Background(), ids[1], 2)
	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	results := body["results"].([]any)
	if code != http.StatusOK || body["stopped"] != true || len(results) != 2 || len(f.stub.got) != 1 {
		t.Fatalf("canceled: status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}
	if row := results[0].(map[string]any); row["status"] != string(model.TicketExecuted) {
		t.Fatalf("seq 1 row = %v", row)
	}
	if row := results[1].(map[string]any); row["status"] != string(model.TicketCanceled) || row["error"] == "" {
		t.Fatalf("canceled row = %v", row)
	}

	// 批次被另一个请求占着（它正在回滚第 1 张）：审批已落库，但占不到执行权就不连库，
	// 结果行带工单当前状态
	ids2, batch2 := seedBatch(f, 2, "UPDATE c SET z = 3", "UPDATE d SET w = 4")
	f.tickets.LockBatch(batch2)
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batch2+"/approve", `{}`)
	results = body["results"].([]any)
	f.tickets.UnlockBatch(batch2)
	if code != http.StatusOK || body["stopped"] != true || len(results) != 1 || len(f.stub.got) != 1 {
		t.Fatalf("busy: status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}
	if row := results[0].(map[string]any); row["status"] != string(model.TicketApproved) || !strings.Contains(row["error"].(string), "正在执行或回滚") {
		t.Fatalf("busy row = %v", row)
	}
	// 占位释放后同一批可以正常通过
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batch2+"/approve", `{}`)
	if code != http.StatusOK || body["stopped"] != false || len(f.stub.got) != 3 {
		t.Fatalf("after unlock: status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}

	// 第 2 张卡在 executing（进程执行途中崩溃、还没重启）：整批回滚必须停，不能报「全部完成」
	f.tickets.mu.Lock()
	f.tickets.items[ids2[1]].Status = model.TicketExecuting
	f.tickets.mu.Unlock()
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batch2+"/rollback", `{}`)
	results = body["results"].([]any)
	if code != http.StatusOK || body["stopped"] != true || len(results) != 1 || len(f.stub.got) != 3 {
		t.Fatalf("executing: status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}
	if row := results[0].(map[string]any); row["status"] != string(model.TicketExecuting) || !strings.Contains(row["error"].(string), "正在执行中") {
		t.Fatalf("executing row = %v", row)
	}
}

// 回滚语句跑完、结果落库失败：接口照常返回工单的最终状态；再点整批回滚时
// 这张（rollback_at 仍为空）能重新占位，不会被「已占过位」卡死。
func TestChangeTicket_RollbackBatchAfterPersistFailure(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusOK || body["stopped"] != false {
		t.Fatalf("approve status = %d, body = %v", code, body)
	}

	f.tickets.rollbackErr = errors.New("pq: the database system is shutting down")
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	f.tickets.rollbackErr = nil
	results := body["results"].([]any)
	if code != http.StatusOK || len(results) != 1 || results[0].(map[string]any)["status"] != string(model.TicketRolledBack) {
		t.Fatalf("rollback status = %d, body = %v", code, body)
	}
	// 响应必须明说「结果没记上」，不能只报 rolled_back 让人以为已经撤干净
	if row := results[0].(map[string]any); row["persist_failed"] != true || !strings.Contains(row["error"].(string), "结果未记上") {
		t.Fatalf("persist failure must be surfaced: %v", row)
	}
	// 语句确实在目标库上跑过，只是状态没记上：批次在这里就停，并说明真实原因
	// （表里第 2 张仍是 executed，序号更小的那张此刻回滚不了）
	f.tickets.mu.Lock()
	st := f.tickets.items[ids[1]].Status
	f.tickets.mu.Unlock()
	if body["stopped"] != true || len(f.stub.got) != 3 || st != model.TicketExecuted {
		t.Fatalf("executed = %v, seq 2 status = %s, stopped = %v", f.stub.got, st, body["stopped"])
	}
	if msg := body["message"].(string); !strings.Contains(msg, "结果没有记上") || strings.Contains(msg, "序号更小") {
		t.Fatalf("stop message must state the real cause, got %q", msg)
	}

	// 再点：第 2 张重新占位并回滚，第 1 张接着回滚
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	results = body["results"].([]any)
	if code != http.StatusOK || body["stopped"] != false || len(results) != 2 || len(f.stub.got) != 5 {
		t.Fatalf("retry status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}
	for _, id := range ids {
		if f.tickets.items[id].Status != model.TicketRolledBack {
			t.Fatalf("ticket %d = %s", id, f.tickets.items[id].Status)
		}
	}
}

// 客户端断连 / 超时后，语句执行与审计都要继续：审计不能挂在请求 ctx 上，
// 也不能用「在 run 开头就启动」的预算——语句一跑长，审计就写不进去。
// 直接调 run，给它一个 ctx 已取消的请求，并让语句耗时超过审计预算。
type ctxCheckAuditor struct {
	events []querysvc.AuditEvent
	bad    int // 收到时 ctx 已经取消 / 过期的次数
}

func (a *ctxCheckAuditor) Record(ctx context.Context, e querysvc.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		a.bad++
		return err
	}
	a.events = append(a.events, e)
	return nil
}

func TestChangeTicket_AuditSurvivesRequestCancel(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	rec := &ctxCheckAuditor{}
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(nil) })
	// 审计预算远小于语句耗时：如果 ctx 在 run 开头就建，到这里必然已过期
	oldAudit, oldPersist := changeAuditTimeout, changePersistTimeout
	changeAuditTimeout, changePersistTimeout = 50*time.Millisecond, 2*time.Second
	t.Cleanup(func() { changeAuditTimeout, changePersistTimeout = oldAudit, oldPersist })
	f.stub.delay = 200 * time.Millisecond

	id, _ := f.tickets.Create(context.Background(), &model.ChangeTicket{
		UserID: 2, DatasourceID: 1, Database: "shop", Title: "改配置", Reason: "r",
		SQLText: "UPDATE cfg SET v = 2 WHERE id = 1", RollbackSQL: "UPDATE cfg SET v = 1 WHERE id = 1",
	})
	_ = f.tickets.Approve(context.Background(), id, 7, "")
	tk, _ := f.tickets.Get(context.Background(), id)

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/x", nil).WithContext(cctx)

	o := f.handler.run(c, 1, "alice", tk, runExecute)
	if o.code != 0 || o.body["status"] != model.TicketExecuted {
		t.Fatalf("outcome = %+v", o)
	}
	if len(f.stub.got) != 1 {
		t.Fatalf("statement must still run, got %v", f.stub.got)
	}
	if rec.bad != 0 || len(rec.events) != 1 || rec.events[0].Action != "change.execute" ||
		rec.events[0].Detail["sql"] != tk.SQLText || rec.events[0].Detail["persist_failed"] != false {
		t.Fatalf("audit: bad ctx = %d, events = %+v", rec.bad, rec.events)
	}
}

// 整批通过的审批 ctx 每张各建一个：第 1 张语句跑得比审批预算长，后面的照样能批。
func TestChangeTicket_ApproveBatchApproveCtxPerTicket(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	_, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	old := changeApproveTimeout
	changeApproveTimeout = 100 * time.Millisecond
	t.Cleanup(func() { changeApproveTimeout = old })
	f.stub.delay = 250 * time.Millisecond

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{"comment":"可以"}`)
	if code != http.StatusOK || body["stopped"] != false || len(f.stub.got) != 2 {
		t.Fatalf("status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}
}

// 整批通过时某张「语句成功、状态没记上」：批次在这一张就停并说明真实原因，
// 不再往下走（下一张一定会被顺序约束拦下，显示成「工单已被处理」）。
func TestChangeTicket_ApproveBatchStopsOnPersistFailure(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	f.tickets.execErr = errors.New("pq: the database system is shutting down")
	defer func() { f.tickets.execErr = nil }()

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	results := body["results"].([]any)
	if code != http.StatusOK || body["stopped"] != true || len(results) != 1 || len(f.stub.got) != 1 {
		t.Fatalf("status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}
	row := results[0].(map[string]any)
	if row["persist_failed"] != true || row["error"].(string) == "" {
		t.Fatalf("row = %v", row)
	}
	if !strings.Contains(body["message"].(string), "结果没有记上") {
		t.Fatalf("message = %q", body["message"])
	}
	// 第 2 张没被碰
	if f.tickets.items[ids[1]].Status != model.TicketPending {
		t.Fatalf("seq 2 must stay pending, got %s", f.tickets.items[ids[1]].Status)
	}
}

// seedBatch 以 uid 的名义建一个批次，回滚语句固定为 ROLLBACK <表名>。
func seedBatch(f *changeFixture, uid int64, sqls ...string) ([]int64, string) {
	list := make([]model.ChangeTicket, 0, len(sqls))
	for _, sql := range sqls {
		parts := strings.Fields(sql)
		table := ""
		if len(parts) > 1 {
			table = parts[1]
		}
		list = append(list, model.ChangeTicket{
			UserID: uid, DatasourceID: 1, Database: "shop", Title: "批量", Reason: "r",
			SQLText: sql, RollbackSQL: "ROLLBACK " + table,
		})
	}
	ids, batchID, err := f.tickets.CreateBatch(context.Background(), list)
	if err != nil {
		panic(err)
	}
	return ids, batchID
}

// 开发者提交：需要目标库的查询授权 + 数据源账号可写。
func TestChangeTicket_Create_Permission(t *testing.T) {
	// 无查询授权 → 400（403 会被前端当成掉线并强制重登），且不连库
	f := newChangeFixture(t, "developer", false)
	f.enf.allowed = false
	code, body := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", validTicket)
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if f.enf.lastObj != "ds:1:shop:*" {
		t.Fatalf("enforce object = %q, want ds:1:shop:*", f.enf.lastObj)
	}

	// 账号只读 → 400，提示该数据源只有查询权限
	f = newChangeFixture(t, "developer", true)
	code, body = f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", validTicket)
	if code != http.StatusBadRequest || !strings.Contains(body["error"].(string), "只有查询权限") {
		t.Fatalf("status = %d, body = %v", code, body)
	}

	// 管理角色免授权：Enforcer 拒绝也不影响
	f = newChangeFixture(t, "dba", false)
	f.enf.allowed = false
	code, body = f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", validTicket)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", code, body)
	}
}

// 审批通过即自动执行；非 DBA 不能审；不能自审；驳回要填原因。
func TestChangeTicket_ReviewAndAutoExecute(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	// 当前登录用户在 memUsers 里固定是 uid=1
	mine, _ := f.tickets.Create(context.Background(), &model.ChangeTicket{
		UserID: 1, DatasourceID: 1, Database: "shop", Title: "自己的单", Reason: "r",
		SQLText: "UPDATE cfg SET v = 2 WHERE id = 1", RollbackSQL: "UPDATE cfg SET v = 1 WHERE id = 1",
	})
	// 自审拦截（通过 / 驳回都拦）
	code, _ := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(mine))+"/approve", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("self approve status = %d", code)
	}
	code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(mine))+"/reject", `{"comment":"x"}`)
	if code != http.StatusConflict {
		t.Fatalf("self reject status = %d", code)
	}

	// 别人提交的单子
	id, _ := f.tickets.Create(context.Background(), &model.ChangeTicket{
		UserID: 2, DatasourceID: 1, Database: "shop", Title: "改配置", Reason: "运营要求",
		SQLText: "UPDATE cfg SET v = 2 WHERE id = 1", RollbackSQL: "UPDATE cfg SET v = 1 WHERE id = 1",
	})
	ticketID := strconv.Itoa(int(id))
	// 驳回必须填原因
	code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+ticketID+"/reject", `{"comment":""}`)
	if code != http.StatusBadRequest {
		t.Fatalf("reject without comment status = %d", code)
	}

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+ticketID+"/approve", `{"comment":"可以"}`)
	if code != http.StatusOK {
		t.Fatalf("approve status = %d, body = %v", code, body)
	}
	if body["status"] != string(model.TicketExecuted) || body["affected_rows"].(float64) != 5 {
		t.Fatalf("approve body = %v", body)
	}
	if len(f.stub.got) != 1 || !strings.HasPrefix(f.stub.got[0], "UPDATE cfg SET v = 2") {
		t.Fatalf("executed sql = %v", f.stub.got)
	}
	// 再执行一次：已被执行，409，且不会第二次连库
	code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+ticketID+"/execute", `{}`)
	if code != http.StatusConflict || len(f.stub.got) != 1 {
		t.Fatalf("re-execute status = %d, exec count = %d", code, len(f.stub.got))
	}

	// 回滚：执行回滚语句，状态 rolled_back；再回滚 409
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+ticketID+"/rollback", `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketRolledBack) {
		t.Fatalf("rollback status = %d, body = %v", code, body)
	}
	if f.stub.got[len(f.stub.got)-1] != "UPDATE cfg SET v = 1 WHERE id = 1" {
		t.Fatalf("rollback sql = %q", f.stub.got[len(f.stub.got)-1])
	}
	code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+ticketID+"/rollback", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("re-rollback status = %d", code)
	}
}

// 执行失败不是 500：工单落 failed，错误原文返回给审批人。
func TestChangeTicket_ExecuteFailureIsRecorded(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	f.stub.execErr = errors.New("Error 1054: Unknown column 'v'")
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id, _ := f.tickets.Create(context.Background(), &model.ChangeTicket{
		UserID: 2, DatasourceID: 1, Database: "shop", Title: "改配置", Reason: "运营要求",
		SQLText: "UPDATE cfg SET v = 2 WHERE id = 1", RollbackSQL: "UPDATE cfg SET v = 1 WHERE id = 1",
	})

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(id))+"/approve", `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketFailed) {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if !strings.Contains(body["error"].(string), "Unknown column") {
		t.Fatalf("error = %q", body["error"])
	}
	got, _ := f.tickets.Get(context.Background(), int64(id))
	if got.Status != model.TicketFailed || got.ExecError == "" {
		t.Fatalf("stored ticket = %+v", got)
	}
}

// 列表：开发者只能看自己的；DBA 可按状态看全部；撤销只能撤自己的 pending。
func TestChangeTicket_ListAndCancel(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", validTicket)

	if code, _ := f.do(t, alice, http.MethodGet, "/api/v1/change-tickets", ""); code != http.StatusForbidden {
		t.Fatalf("developer list all status = %d", code)
	}
	code, body := f.do(t, alice, http.MethodGet, "/api/v1/change-tickets/mine", "")
	if code != http.StatusOK || len(body["items"].([]any)) != 1 {
		t.Fatalf("mine status = %d, body = %v", code, body)
	}
	items := body["items"].([]any)
	ticketID := strconv.Itoa(int(items[0].(map[string]any)["id"].(float64)))
	code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+ticketID+"/cancel", `{}`)
	if code != http.StatusOK {
		t.Fatalf("cancel status = %d", code)
	}

	// DBA 看全部
	f2 := newChangeFixture(t, "dba", false)
	alice2 := loginAndGetToken(t, f2.engine, "alice", "correct")
	f2.do(t, alice2, http.MethodPost, "/api/v1/change-tickets", validTicket)
	if code, _ := f2.do(t, alice2, http.MethodGet, "/api/v1/change-tickets?status=pending", ""); code != http.StatusOK {
		t.Fatalf("dba list status = %d", code)
	}
	if code, _ := f2.do(t, alice2, http.MethodGet, "/api/v1/change-tickets?status=oops", ""); code != http.StatusBadRequest {
		t.Fatalf("invalid status = %d", code)
	}
}

// 单独审批批次里的第 2 张、而第 1 张还没处理：审批已经落库，但按顺序轮不到它执行。
// 必须回 200 + approved + deferred 并说明原因——回 409「工单已被处理」会让审批人
// 以为没批上，再点通过只会一直 409。
func TestChangeTicket_ApproveBatchTicketDeferredByOrder(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	p := "/api/v1/change-tickets/" + strconv.Itoa(int(ids[1]))

	code, body := f.do(t, alice, http.MethodPost, p+"/approve", `{"comment":"可以"}`)
	if code != http.StatusOK || body["status"] != string(model.TicketApproved) || body["deferred"] != true {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if !strings.Contains(body["error"].(string), "没有执行") || !strings.Contains(body["error"].(string), "整批通过") {
		t.Fatalf("error = %q", body["error"])
	}
	if tk, _ := f.tickets.Get(context.Background(), ids[1]); tk.Status != model.TicketApproved || len(f.stub.got) != 0 {
		t.Fatalf("ticket = %s, executed = %v", tk.Status, f.stub.got)
	}

	// 再点单张通过：它已经是 approved，store 只认 pending，409 且不会重复审批 / 执行
	code, _ = f.do(t, alice, http.MethodPost, p+"/approve", `{}`)
	if code != http.StatusConflict || len(f.stub.got) != 0 {
		t.Fatalf("second approve: status = %d, executed = %v", code, f.stub.got)
	}

	// 整批通过从已审批的第 2 张继续：第 1 张先执行，第 2 张随后执行
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusOK || body["stopped"] != false || len(f.stub.got) != 2 {
		t.Fatalf("batch approve: status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}
}

// 整批通过时批次正被另一请求占着：审批已落库但不能执行，批次停在这张，
// 结果行是 approved + 原因，而不是笼统的「工单已被处理」。
func TestChangeTicket_ApproveBatchDeferredWhenBatchBusy(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	f.tickets.mu.Lock()
	f.tickets.batchBusy[batchID] = struct{}{}
	f.tickets.mu.Unlock()

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	results := body["results"].([]any)
	if code != http.StatusOK || body["stopped"] != true || len(results) != 1 || len(f.stub.got) != 0 {
		t.Fatalf("status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}
	row := results[0].(map[string]any)
	if row["status"] != string(model.TicketApproved) || row["deferred"] != true ||
		!strings.Contains(row["error"].(string), "正在执行或回滚") {
		t.Fatalf("row = %v", row)
	}
	if tk, _ := f.tickets.Get(context.Background(), ids[0]); tk.Status != model.TicketApproved {
		t.Fatalf("ticket = %s", tk.Status)
	}
}

// 语句执行超时：没拿到目标库的结果，改动可能已生效。工单记 failed + exec_unknown，
// 错误带「[结果未定]」，并且这张可以回滚。
func TestChangeTicket_ExecuteTimeoutOutcomeUnknown(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	f.handler.Service = &changesvc.Service{Timeout: 50 * time.Millisecond}
	f.stub.delay = 300 * time.Millisecond
	id, _ := f.tickets.Create(context.Background(), &model.ChangeTicket{
		UserID: 2, DatasourceID: 1, Database: "shop", Title: "改配置", Reason: "运营要求",
		SQLText: "ALTER TABLE cfg ADD COLUMN c INT", RollbackSQL: "ALTER TABLE cfg DROP COLUMN c",
	})
	p := "/api/v1/change-tickets/" + strconv.Itoa(int(id))

	code, body := f.do(t, alice, http.MethodPost, p+"/approve", `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketFailed) || body["exec_unknown"] != true {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if !strings.Contains(body["error"].(string), "[结果未定]") || !strings.Contains(body["error"].(string), "回滚") {
		t.Fatalf("error = %q", body["error"])
	}
	got, _ := f.tickets.Get(context.Background(), id)
	if got.Status != model.TicketFailed || !got.ExecUnknown {
		t.Fatalf("stored ticket = %+v", got)
	}

	// 再点通过：pending 已不在，409 且不重复执行
	f.stub.delay = 0
	code, _ = f.do(t, alice, http.MethodPost, p+"/approve", `{}`)
	if code != http.StatusConflict || len(f.stub.got) != 1 {
		t.Fatalf("re-approve status = %d, executed = %v", code, f.stub.got)
	}

	// 结果未定 → 可回滚
	code, body = f.do(t, alice, http.MethodPost, p+"/rollback", `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketRolledBack) {
		t.Fatalf("rollback status = %d, body = %v", code, body)
	}
	if len(f.stub.got) != 2 || !strings.Contains(f.stub.got[1], "DROP COLUMN") {
		t.Fatalf("executed = %v", f.stub.got)
	}
}

// 整批回滚不跳过「结果未定」的 failed：跳过并回「全部完成」会让 DBA 以为整批撤干净了。
func TestChangeTicket_RollbackBatchRetriesUnknownOutcome(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	f.handler.Service = &changesvc.Service{Timeout: 30 * time.Millisecond}
	f.stub.delay = 150 * time.Millisecond
	f.stub.failOn = "UPDATE a" // 只有第 1 条会超时

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusOK || body["stopped"] != true {
		t.Fatalf("approve: status = %d, body = %v", code, body)
	}
	first, _ := f.tickets.Get(context.Background(), ids[0])
	if first.Status != model.TicketFailed || !first.ExecUnknown {
		t.Fatalf("first ticket = %+v", first)
	}

	f.stub.delay, f.stub.failOn = 0, ""
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	results := body["results"].([]any)
	if code != http.StatusOK || len(results) != 2 {
		t.Fatalf("rollback: status = %d, body = %v", code, body)
	}
	// 逆序：第 2 张没执行过 → 跳过；第 1 张结果未定 → 真的回滚
	if results[0].(map[string]any)["skipped"] != true || results[1].(map[string]any)["skipped"] == true {
		t.Fatalf("results = %v", results)
	}
	if len(f.stub.got) != 2 || f.tickets.items[ids[0]].Status != model.TicketRolledBack {
		t.Fatalf("executed = %v, first = %s", f.stub.got, f.tickets.items[ids[0]].Status)
	}
}

// ---- 第 5 轮复核补的用例 ----

// 占位这一步平台库故障：503 并明说「本次没有执行」，审批已生效、工单停在 approved，
// 之后可以再执行。不能回 500 让人以为审批没批上。
func TestChangeTicket_BeginClaimFailureIsNotExecuted(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id, _ := f.tickets.Create(context.Background(), &model.ChangeTicket{
		UserID: 2, DatasourceID: 1, Database: "shop", Title: "改配置", Reason: "r",
		SQLText: "UPDATE cfg SET v = 2 WHERE id = 1", RollbackSQL: "UPDATE cfg SET v = 1 WHERE id = 1",
	})
	p := "/api/v1/change-tickets/" + strconv.Itoa(int(id))
	f.tickets.beginErr = errors.New("pq: the database system is shutting down")

	code, body := f.do(t, alice, http.MethodPost, p+"/approve", `{}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(body["error"].(string), "本次没有执行") {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if msg := body["error"].(string); !strings.HasPrefix(msg, "无法确认执行占位，本次没有执行") ||
		!strings.Contains(msg, "重置为待执行") {
		t.Fatalf("error = %q", msg)
	}
	if strings.Contains(body["error"].(string), "shutting down") {
		t.Fatal("store error text must not leak")
	}
	got, _ := f.tickets.Get(context.Background(), id)
	if got.Status != model.TicketApproved || len(f.stub.got) != 0 {
		t.Fatalf("ticket = %s, executed = %v", got.Status, f.stub.got)
	}

	// 平台库恢复后可以再执行
	f.tickets.beginErr = nil
	code, body = f.do(t, alice, http.MethodPost, p+"/execute", `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketExecuted) || len(f.stub.got) != 1 {
		t.Fatalf("retry status = %d, body = %v", code, body)
	}
}

// 停在 executing 的工单：409 的提示要区分「正在执行中」，并指向运行期出口「重置为待执行」。
func TestChangeTicket_ExecutingTicketHasRuntimeExit(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	f.tickets.mu.Lock()
	f.tickets.items[ids[0]].Status = model.TicketExecuting
	f.tickets.mu.Unlock()
	p := "/api/v1/change-tickets/" + strconv.Itoa(int(ids[0]))

	for _, action := range []string{"execute", "rollback"} {
		code, body := f.do(t, alice, http.MethodPost, p+"/"+action, `{}`)
		if code != http.StatusConflict || !strings.Contains(body["error"].(string), "正在执行中") ||
			!strings.Contains(body["error"].(string), "重置为待执行") {
			t.Fatalf("%s: status = %d, body = %v", action, code, body)
		}
	}
	// 整批通过 / 整批回滚都停在它这里，且不再说「可整批回滚」
	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusOK || body["stopped"] != true {
		t.Fatalf("approve batch: %d %v", code, body)
	}
	if row := body["results"].([]any)[0].(map[string]any); row["status"] != string(model.TicketExecuting) ||
		!strings.Contains(row["error"].(string), "重置为待执行") {
		t.Fatalf("row = %v", row)
	}
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	rows := body["results"].([]any)
	if row := rows[len(rows)-1].(map[string]any); code != http.StatusOK || body["stopped"] != true ||
		!strings.Contains(row["error"].(string), "重置为待执行") {
		t.Fatalf("rollback batch: %d %v", code, body)
	}

	// 非 DBA 不能重置
	f2 := newChangeFixture(t, "developer", false)
	alice2 := loginAndGetToken(t, f2.engine, "alice", "correct")
	if code, _ := f2.do(t, alice2, http.MethodPost, p+"/recover", `{}`); code != http.StatusForbidden {
		t.Fatalf("developer recover status = %d", code)
	}

	// 重置：回到 approved，带上「可能已经生效」的提示
	code, body = f.do(t, alice, http.MethodPost, p+"/recover", `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketApproved) {
		t.Fatalf("recover status = %d, body = %v", code, body)
	}
	got, _ := f.tickets.Get(context.Background(), ids[0])
	if got.Status != model.TicketApproved || !strings.Contains(got.ExecError, "结果未定") {
		t.Fatalf("recovered ticket = %+v", got)
	}
	// 不是 executing 的再点：409，不重复处理
	code, _ = f.do(t, alice, http.MethodPost, p+"/recover", `{}`)
	if code != http.StatusConflict || len(f.stub.got) != 0 {
		t.Fatalf("second recover status = %d, executed = %v", code, f.stub.got)
	}
	// 整批通过从它继续
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusOK || body["stopped"] != false || len(f.stub.got) != 2 {
		t.Fatalf("approve after recover: %d %v %v", code, body, f.stub.got)
	}
}

// 「执行失败 / 超时」**并且**状态没记上：批次文案必须说真实原因（表里是 executing），
// 不能按执行失败去提示「可整批回滚」——照做只会得到「正在执行中」。
func TestChangeTicket_ApproveBatchFailedAndPersistFailed(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	f.tickets.execErr = errors.New("pq: the database system is shutting down")
	f.stub.execErr = errors.New("Error 1064: syntax error")

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	row := body["results"].([]any)[0].(map[string]any)
	if code != http.StatusOK || body["stopped"] != true || len(body["results"].([]any)) != 1 {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if row["status"] != string(model.TicketFailed) || row["persist_failed"] != true ||
		row["exec_unknown"] != false {
		t.Fatalf("row = %v", row)
	}
	if err := row["error"].(string); !strings.Contains(err, "Error 1064") || !strings.Contains(err, "结果未记上") ||
		strings.Contains(err, "shutting down") {
		t.Fatalf("error = %q", err)
	}
	msg := body["message"].(string)
	if !strings.Contains(msg, "结果没有记上") || !strings.Contains(msg, "执行中") || strings.Contains(msg, "可整批回滚") {
		t.Fatalf("message = %q", msg)
	}
	if f.tickets.items[ids[0]].Status != model.TicketExecuting || f.tickets.items[ids[1]].Status != model.TicketPending {
		t.Fatal("ticket 1 must stay executing, ticket 2 untouched")
	}

	// 重置后从它继续；上一轮的 1064 留在 exec_error 里，重置不覆盖已有的提示
	f.tickets.execErr, f.stub.execErr = nil, nil
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(ids[0]))+"/recover", `{}`)
	if code != http.StatusOK {
		t.Fatalf("recover = %d %v", code, body)
	}
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	if code != http.StatusOK || body["stopped"] != false || len(f.stub.got) != 3 {
		t.Fatalf("approve after recover = %d %v %v", code, body, f.stub.got)
	}
}

// 回滚失败 + 落库失败：批次用回滚路径的文案，仍停在它这里（表里是 executed）。
func TestChangeTicket_RollbackBatchFailedAndPersistFailed(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	if code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`); code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	f.tickets.rollbackErr = errors.New("connection reset")
	f.stub.execErr = errors.New("Error 1054: Unknown column 'c'")

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	results := body["results"].([]any)
	row := results[0].(map[string]any)
	if code != http.StatusOK || body["stopped"] != true || len(results) != 1 {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if row["status"] != string(model.TicketRollbackFailed) || row["persist_failed"] != true ||
		row["rollback_unknown"] != false || row["exec_unknown"] != false {
		t.Fatalf("row = %v", row)
	}
	msg := body["message"].(string)
	if !strings.Contains(msg, "结果没有记上") || !strings.Contains(msg, "已执行") || strings.Contains(msg, "再次整批回滚") {
		t.Fatalf("message = %q", msg)
	}
	if f.tickets.items[ids[1]].Status != model.TicketExecuted || f.tickets.items[ids[0]].Status != model.TicketExecuted {
		t.Fatal("both must stay executed")
	}
}

// 回滚语句超时：文案不能沿用前向的那段（「可对这张工单点回滚」），
// 响应字段也用 rollback_unknown 而不是 exec_unknown。
func TestChangeTicket_RollbackTimeoutHasOwnWording(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id, _ := f.tickets.Create(context.Background(), &model.ChangeTicket{
		UserID: 2, DatasourceID: 1, Database: "shop", Title: "改配置", Reason: "r",
		SQLText: "UPDATE cfg SET v = 2 WHERE id = 1", RollbackSQL: "UPDATE cfg SET v = 1 WHERE id = 1",
	})
	p := "/api/v1/change-tickets/" + strconv.Itoa(int(id))
	if code, body := f.do(t, alice, http.MethodPost, p+"/approve", `{}`); code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	f.handler.Service = &changesvc.Service{Timeout: 50 * time.Millisecond}
	f.stub.delay = 300 * time.Millisecond

	code, body := f.do(t, alice, http.MethodPost, p+"/rollback", `{}`)
	errText, _ := body["error"].(string)
	if code != http.StatusOK || body["status"] != string(model.TicketRollbackFailed) ||
		body["rollback_unknown"] != true || body["exec_unknown"] != false {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if !strings.Contains(errText, "[结果未定]") || !strings.Contains(errText, "再次回滚会让回滚语句再执行一遍") ||
		strings.Contains(errText, "点「回滚」") {
		t.Fatalf("error = %q", errText)
	}
}

// 前向结果未定的工单回滚失败（回滚语句本来就不适用）：整批回滚的提示要指向「无需回滚」，
// 标记之后前序才能撤、剩余的才能继续。
func TestChangeTicket_SkipRollbackUnblocksBatch(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "ALTER TABLE cfg ADD COLUMN c INT", "UPDATE c SET z = 3")
	f.handler.Service = &changesvc.Service{Timeout: 30 * time.Millisecond}
	f.stub.delay, f.stub.failOn = 150*time.Millisecond, "ADD COLUMN"
	if code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`); code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	mid, _ := f.tickets.Get(context.Background(), ids[1])
	if mid.Status != model.TicketFailed || !mid.ExecUnknown || f.tickets.items[ids[0]].Status != model.TicketExecuted {
		t.Fatalf("states: %+v / %s", mid, f.tickets.items[ids[0]].Status)
	}

	// 回滚语句要删的列不存在
	f.stub.delay, f.stub.failOn = 0, ""
	f.stub.execErr = errors.New("Error 1091: Can't DROP 'c'; check that column/key exists")
	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	msg, _ := body["message"].(string)
	if code != http.StatusOK || body["stopped"] != true || len(body["results"].([]any)) != 2 ||
		!strings.Contains(msg, "无需回滚") {
		t.Fatalf("rollback = %d %v", code, body)
	}

	p := "/api/v1/change-tickets/" + strconv.Itoa(int(ids[1]))
	// 必须填核实说明；已执行成功的工单不能标记；开发者不能标记
	if code, body := f.do(t, alice, http.MethodPost, p+"/skip-rollback", `{"comment":"  "}`); code != http.StatusBadRequest ||
		!strings.Contains(body["error"].(string), "核实说明") {
		t.Fatalf("blank comment = %d %v", code, body)
	}
	if code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(ids[0]))+"/skip-rollback", `{"comment":"x"}`); code != http.StatusConflict {
		t.Fatalf("executed ticket = %d %v", code, body)
	}
	f2 := newChangeFixture(t, "developer", false)
	if code, _ := f2.do(t, loginAndGetToken(t, f2.engine, "alice", "correct"), http.MethodPost, p+"/skip-rollback", `{"comment":"x"}`); code != http.StatusForbidden {
		t.Fatalf("developer = %d", code)
	}
	// 批次正在执行 / 回滚时不能标记：它改的是别人顺序判断的输入
	if !f.tickets.LockBatch(batchID) {
		t.Fatal("lock batch")
	}
	if code, body := f.do(t, alice, http.MethodPost, p+"/skip-rollback", `{"comment":"x"}`); code != http.StatusConflict ||
		!strings.Contains(body["error"].(string), "正在执行或回滚") {
		t.Fatalf("batch busy = %d %v", code, body)
	}
	f.tickets.UnlockBatch(batchID)

	code, body = f.do(t, alice, http.MethodPost, p+"/skip-rollback", `{"comment":"查了 information_schema，cfg 没有 c 列"}`)
	if code != http.StatusOK || body["status"] != string(model.TicketRolledBack) {
		t.Fatalf("skip = %d %v", code, body)
	}
	got, _ := f.tickets.Get(context.Background(), ids[1])
	if got.Status != model.TicketRolledBack || !strings.Contains(got.RollbackError, "无需回滚") ||
		!strings.Contains(got.RollbackError, "information_schema") || got.ExecUnknown != true {
		t.Fatalf("ticket = %+v", got)
	}
	if len(f.stub.got) != 3 {
		t.Fatalf("skip must not touch the target db: %v", f.stub.got)
	}

	// 再点整批回滚：第 3 张没执行过 → 跳过；第 2 张已是 rolled_back → 跳过；第 1 张能撤了
	f.stub.execErr = nil
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	if code != http.StatusOK || body["stopped"] != false || f.tickets.items[ids[0]].Status != model.TicketRolledBack {
		t.Fatalf("rollback after skip = %d %v", code, body)
	}
}

// 平台库读写失败：500 + 通用提示，错误原文（含 SQLSTATE / 连接信息）不回给前端。
func TestChangeTicket_StoreErrorIsOpaque(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	f.tickets.getErr = errors.New("failed to connect to `host=10.0.0.9 user=datawarden`: 53300 too_many_connections")
	for _, action := range []string{"approve", "reject", "execute", "rollback"} {
		code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/1/"+action, `{"comment":"x"}`)
		if code != http.StatusInternalServerError || body["error"] != "工单数据暂时无法读写，请稍后重试；操作没有生效" {
			t.Fatalf("%s: status = %d, body = %v", action, code, body)
		}
		if strings.Contains(body["error"].(string), "10.0.0.9") {
			t.Fatalf("%s leaked store error", action)
		}
	}
	if code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/1/skip-rollback", `{"comment":"x"}`); code != http.StatusInternalServerError {
		t.Fatalf("skip-rollback = %d %v", code, body)
	}
}

// ---- 第 6 轮复核补的用例 ----

// 连不上目标库 / 目标库不存在：语句一条都没发出去，错误文本要明说「没有执行」，
// 批次不能提示「已生效的改动可整批回滚」。
func TestChangeTicket_NotStartedIsNotFailure(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")

	// 建 adapter 就失败
	f.factoryErr = errors.New("dial tcp 10.0.0.9:3306: connect: connection refused")
	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(ids[0]))+"/approve", `{}`)
	errText, _ := body["error"].(string)
	if code != http.StatusOK || body["status"] != string(model.TicketFailed) {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if !strings.Contains(errText, "[没有执行]") || body["exec_unknown"] != false {
		t.Fatalf("error = %q, unknown = %v", errText, body["exec_unknown"])
	}
	if f.tickets.items[ids[0]].Status != model.TicketFailed {
		t.Fatalf("ticket = %s", f.tickets.items[ids[0]].Status)
	}

	// 选不到目标库（MySQL USE 失败）同样归成「没有执行」。
	// 上一段把第 1 张落成了 failed，这里重置成待审批并按批次重建场景。
	f.factoryErr = nil
	f.tickets.mu.Lock()
	for _, id := range ids {
		f.tickets.items[id].Status = model.TicketPending
	}
	f.tickets.mu.Unlock()
	f.stub.execErr = fmt.Errorf("%w: Error 1049: Unknown database 'shoppp'", adapter.ErrTargetDatabase)
	code, body = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	errText, _ = body["results"].([]any)[0].(map[string]any)["error"].(string)
	if code != http.StatusOK || body["stopped"] != true {
		t.Fatalf("batch: %d %v", code, body)
	}
	if !strings.Contains(errText, "[没有执行]") {
		t.Fatalf("row error = %q", errText)
	}
	if !strings.Contains(errText, "没能连上目标库") {
		t.Fatalf("row error must say nothing ran: %q", errText)
	}
}

// 落结果第一次失败、重试成功：不能报成 persist_failed。
func TestChangeTicket_PersistRetrySucceeds(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id, _ := f.tickets.Create(context.Background(), &model.ChangeTicket{
		UserID: 2, DatasourceID: 1, Database: "shop", Title: "改配置", Reason: "r",
		SQLText: "UPDATE cfg SET v = 2 WHERE id = 1", RollbackSQL: "UPDATE cfg SET v = 1 WHERE id = 1",
	})
	f.tickets.failOnce = errors.New("connection reset by peer")

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(id))+"/approve", `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketExecuted) || body["persist_failed"] != false {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if got, _ := f.tickets.Get(context.Background(), id); got.Status != model.TicketExecuted {
		t.Fatalf("ticket = %s", got.Status)
	}
	if f.tickets.finishCalls != 2 {
		t.Fatalf("finish calls = %d, want 2 (一次失败 + 一次重试)", f.tickets.finishCalls)
	}
}

// 回滚超时（rollback_unknown）不是「回滚语句不适用」：批次不能用 batchRollbackNotApplicable
// 引导去点「无需回滚」，否则会把真实结果盖掉。
func TestChangeTicket_RollbackUnknownOutcomeIsNotNotApplicable(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "ALTER TABLE cfg ADD COLUMN c INT")
	// 目标库替身不区分数据源：直接摆好场景——第 1 张已执行，第 2 张前向结果未定。
	// 后者就是「回滚语句本来可能不适用」的那一类，但这次是**回滚语句自己超时**。
	f.tickets.mu.Lock()
	f.tickets.items[ids[0]].Status = model.TicketExecuted
	f.tickets.items[ids[1]].Status = model.TicketFailed
	f.tickets.items[ids[1]].ExecUnknown = true
	f.tickets.mu.Unlock()
	f.handler.Service = &changesvc.Service{Timeout: 30 * time.Millisecond}
	f.stub.delay = 150 * time.Millisecond

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/rollback", `{}`)
	msg, _ := body["message"].(string)
	if code != http.StatusOK || body["stopped"] != true {
		t.Fatalf("rollback = %d %v", code, body)
	}
	// 文案里出现「不要把它标成无需回滚」正是要断言的行为
	if !strings.Contains(msg, "不要把它标成「无需回滚」") || !strings.Contains(msg, "撤回可能已经生效") {
		t.Fatalf("message = %q", msg)
	}
	row := body["results"].([]any)[0].(map[string]any)
	if row["rollback_unknown"] != true || row["status"] != string(model.TicketRollbackFailed) {
		t.Fatalf("row = %v", row)
	}
}

// 单张审批路径上「审批已落库、批次锁被占」：回 200 + deferred，前端才能正确说「审批生效了」。
func TestChangeTicket_ApproveDeferredKeepTicketID(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	if !f.tickets.LockBatch(batchID) {
		t.Fatal("lock batch")
	}
	defer f.tickets.UnlockBatch(batchID)

	code, body := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(ids[0]))+"/approve", `{}`)
	if code != http.StatusOK || body["deferred"] != true || body["status"] != string(model.TicketApproved) {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if body["ticket_id"] == nil || body["error"] == nil {
		t.Fatalf("body = %v", body)
	}
	if got, _ := f.tickets.Get(context.Background(), ids[0]); got.Status != model.TicketApproved {
		t.Fatalf("ticket = %s", got.Status)
	}
}

// 无需回滚：核实说明限长；取锁后状态已变（上一轮整批回滚已经处理掉这张）就拒。
func TestChangeTicket_SkipRollbackGuards(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	ids, batchID := seedBatch(f, 2, "UPDATE a SET x = 1", "ALTER TABLE cfg ADD COLUMN c INT")
	f.handler.Service = &changesvc.Service{Timeout: 30 * time.Millisecond}
	f.stub.delay, f.stub.failOn = 150*time.Millisecond, "ADD COLUMN"
	_, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-batches/"+batchID+"/approve", `{}`)
	p := "/api/v1/change-tickets/" + strconv.Itoa(int(ids[1]))

	long := strings.Repeat("核", 2001)
	if code, body := f.do(t, alice, http.MethodPost, p+"/skip-rollback", `{"comment":"`+long+`"}`); code != http.StatusBadRequest ||
		!strings.Contains(body["error"].(string), "2000") {
		t.Fatalf("long comment = %d %v", code, body)
	}

	// 锁之后状态已被改成 rolled_back（模拟上一轮整批回滚刚好处理完它）
	f.tickets.mu.Lock()
	f.tickets.items[ids[1]].Status = model.TicketRolledBack
	f.tickets.mu.Unlock()
	if code, body := f.do(t, alice, http.MethodPost, p+"/skip-rollback", `{"comment":"查过"}`); code != http.StatusConflict {
		t.Fatalf("stale = %d %v", code, body)
	}
	if f.tickets.items[ids[1]].RollbackError != "" {
		t.Fatal("rejected request must not write anything")
	}
}
