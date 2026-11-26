package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	"github.com/opensourceprj/datawarden/internal/store"
)

// memTickets 是内存工单存储，严格按条件更新语义实现（状态不符即失败）。
type memTickets struct {
	mu      sync.Mutex
	next    int64
	items   map[int64]*model.ChangeTicket
	execErr error // 非 nil 时模拟 FinishExecute 之前的落库失败
}

func newMemTickets() *memTickets { return &memTickets{items: map[int64]*model.ChangeTicket{}, next: 1} }

func (m *memTickets) Create(_ context.Context, t *model.ChangeTicket) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.ID = m.next
	m.next++
	t.Status = model.TicketPending
	cp := *t
	m.items[t.ID] = &cp
	return t.ID, nil
}

func (m *memTickets) Get(_ context.Context, id int64) (*model.ChangeTicket, error) {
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

func (m *memTickets) Approve(_ context.Context, id, reviewerID int64, comment string) error {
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
	allowed := ok && t.UserID == userID
	m.mu.Unlock()
	if !allowed {
		return store.ErrTicketState
	}
	return m.transition(id, model.TicketPending, model.TicketCanceled, nil)
}

func (m *memTickets) BeginExecute(_ context.Context, id int64) (bool, error) {
	err := m.transition(id, model.TicketApproved, model.TicketExecuting, nil)
	if errors.Is(err, store.ErrTicketState) {
		return false, nil
	}
	return err == nil, err
}

func (m *memTickets) FinishExecute(_ context.Context, id int64, affected int64, elapsedMs int64, execErr string) error {
	if m.execErr != nil {
		return m.execErr
	}
	to := model.TicketExecuted
	if execErr != "" {
		to = model.TicketFailed
	}
	return m.transition(id, model.TicketExecuting, to, func(t *model.ChangeTicket) {
		now := time.Now()
		t.ExecutedAt, t.ExecElapsedMs, t.AffectedRows, t.ExecError = &now, elapsedMs, affected, execErr
	})
}

func (m *memTickets) BeginRollback(_ context.Context, id, by int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return false, store.ErrTicketNotFound
	}
	if t.Status != model.TicketExecuted || t.RollbackBy != nil {
		return false, nil
	}
	t.RollbackBy = &by
	return true, nil
}

func (m *memTickets) FinishRollback(_ context.Context, id int64, affected int64, rollbackErr string) error {
	to := model.TicketRolledBack
	if rollbackErr != "" {
		to = model.TicketRollbackFailed
	}
	return m.transition(id, model.TicketExecuted, to, func(t *model.ChangeTicket) {
		now := time.Now()
		t.RollbackAt, t.RollbackAffectedRows, t.RollbackError = &now, affected, rollbackErr
	})
}

// changeStub 是可写的 adapter 替身：记录执行过的语句，返回预设结果。
type changeStub struct {
	readOnly bool
	execErr  error
	affected int64
	got      []string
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

func (s *changeStub) ProbeWrite(context.Context) error {
	if s.readOnly {
		return adapter.ErrReadOnlyAccount
	}
	return nil
}

func (s *changeStub) ExecInDatabase(_ context.Context, _, sql string) (int64, error) {
	s.got = append(s.got, sql)
	return s.affected, s.execErr
}

type changeFixture struct {
	tickets *memTickets
	stub    *changeStub
	enf     *recordingEnforcer
	datasrc *memDatasources
	handler *ChangeTicketHandler
	engine  *gin.Engine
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
		Factory:  func(int64) (adapter.Adapter, error) { return f.stub, nil },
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

// 提交校验：多条语句要报条数；DROP TABLE 要拒；缺回滚语句要拒；Redis 要拒。
func TestChangeTicket_Create_Validation(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		want     int
		contains string
	}{
		{"多条语句", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","sql_text":"UPDATE a SET x = 1; UPDATE b SET y = 2;","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "当前包含 2 条"},
		{"DROP TABLE", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","sql_text":"DROP TABLE a","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "DROP TABLE"},
		{"缺回滚", `{"datasource_id":1,"database":"shop","title":"t","reason":"r","sql_text":"UPDATE a SET x = 1"}`, http.StatusBadRequest, "rollback_sql"},
		{"Redis", `{"datasource_id":2,"database":"0","title":"t","reason":"r","sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "MySQL / PostgreSQL"},
		{"缺原因", `{"datasource_id":1,"database":"shop","title":"t","sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "变更原因"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newChangeFixture(t, "developer", false)
			code, body := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", c.body)
			if code != c.want {
				t.Fatalf("status = %d, body = %v", code, body)
			}
			if !strings.Contains(body["error"].(string), c.contains) {
				t.Fatalf("error = %q, want contains %q", body["error"], c.contains)
			}
			if len(f.tickets.items) != 0 {
				t.Fatal("invalid ticket must not be stored")
			}
		})
	}
}

// 开发者提交：需要目标库的查询授权 + 数据源账号可写。
func TestChangeTicket_Create_Permission(t *testing.T) {
	// 无查询授权 → 403，且不连库
	f := newChangeFixture(t, "developer", false)
	f.enf.allowed = false
	code, body := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", validTicket)
	if code != http.StatusForbidden {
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
	if code != http.StatusForbidden {
		t.Fatalf("self approve status = %d", code)
	}
	code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+strconv.Itoa(int(mine))+"/reject", `{"comment":"x"}`)
	if code != http.StatusForbidden {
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
