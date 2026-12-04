package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// fakeAuditStore 记录收到的筛选条件，并回一组固定的日志。
//
// 用替身而不是连库：这条接口的价值全在「参数怎么被解析、权限怎么被拦」，
// 与 SQL 无关（SQL 由 store 层的用例覆盖）。连库跑反而会让用例
// 依赖 audit_log 的存量数据——那张表有触发器、测试不能清理。
type fakeAuditStore struct {
	items   []model.AuditLog
	total   int
	actions []string
	// names 是名称对照表；namesErr 用于验证「取名字失败不影响列表」。
	names    map[int64]string
	namesErr error
	called   int
	got      store.AuditFilter
}

func (f *fakeAuditStore) List(_ context.Context, flt store.AuditFilter) ([]model.AuditLog, int, error) {
	f.called++
	f.got = flt
	return f.items, f.total, nil
}

func (f *fakeAuditStore) Actions(_ context.Context) ([]string, error) {
	return f.actions, nil
}

func (f *fakeAuditStore) DatasourceNames(_ context.Context) (map[int64]string, error) {
	if f.namesErr != nil {
		return nil, f.namesErr
	}
	return f.names, nil
}

// auditAdminCtx 构造一个带指定角色的 gin 上下文。
//
// 名字带 Admin 前缀是为了避开 notify_hook.go 里生产代码的 auditCtx
// （那个是「带独立 ctx 写审计」，与测试无关）。
func auditAdminCtx(role model.Role) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/audit-logs", nil)
	c.Set(ctxUserID, int64(7))
	c.Set(ctxUsername, "root")
	c.Set(ctxRole, string(role))
	return c, rec
}

// TestAuditLogList_OnlySuperAdmin 是所有用例里最重要的一条：
// 审计日志的读取权限**只能是超管**。dba 能读到，就等于
// 「被审计对象可以翻看针对自己的记录」，审计这层约束会落空。
func TestAuditLogList_OnlySuperAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, role := range []model.Role{model.RoleDeveloper, model.RoleDBA} {
		fs := &fakeAuditStore{}
		h := &AuditLogHandler{Store: fs}
		c, rec := auditAdminCtx(role)
		h.List(c)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("role %s: want 403, got %d", role, rec.Code)
		}
		// 被拦下的请求绝不能碰到 store：碰了说明判定写在查询之后，
		// 将来某次改动很容易让它变成「查了再判断」而泄露数据。
		if fs.called != 0 {
			t.Fatalf("role %s: store must not be called when forbidden", role)
		}
	}
}

func TestAuditLogList_SuperAdminOK(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now()
	fs := &fakeAuditStore{
		items: []model.AuditLog{{ID: 2, ActorName: "alice", Action: "change.execute", Object: "datasource:3", CreatedAt: now}},
		total: 41,
		names: map[int64]string{3: "订单库"},
	}
	h := &AuditLogHandler{Store: fs}
	c, rec := auditAdminCtx(model.RoleSuperAdmin)
	c.Request = httptest.NewRequest(http.MethodGet,
		"/api/v1/audit-logs?action=change.execute&actor=12&object=datasource:&keyword=orders&limit=50&offset=100", nil)
	h.List(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if fs.got.Action != "change.execute" || fs.got.Actor != "12" ||
		fs.got.Object != "datasource:" || fs.got.Keyword != "orders" {
		t.Fatalf("filter not passed through: %+v", fs.got)
	}
	if fs.got.Limit != 50 || fs.got.Offset != 100 {
		t.Fatalf("paging not passed through: %+v", fs.got)
	}

	var resp auditLogResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Total != 41 || len(resp.Items) != 1 {
		t.Fatalf("unexpected body: %+v", resp)
	}
	// 回显的分页参数必须与请求一致，否则前端算出的页码会错位。
	if resp.Limit != 50 || resp.Offset != 100 {
		t.Fatalf("limit/offset not echoed: %+v", resp)
	}
	// 名称对照表要跟列表一起下发：前端靠它把 datasource:3 显示成「订单库」。
	if resp.DatasourceNames[3] != "订单库" {
		t.Fatalf("datasource names missing: %+v", resp.DatasourceNames)
	}
}

// TestAuditLogList_NamesFailureKeepsList 守住「翻译失败不能拖垮列表」。
//
// 名称只是让人更好读，不是判定依据。查名称的那条 SQL 一旦出错
// （比如将来 datasource 表改名），列表必须照常返回原始 object，
// 而不是整个接口 500——那会让审计页在最需要它的时候打不开。
func TestAuditLogList_NamesFailureKeepsList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fs := &fakeAuditStore{
		items:    []model.AuditLog{{ID: 1, Object: "datasource:9"}},
		total:    1,
		namesErr: errNamesBoom,
	}
	h := &AuditLogHandler{Store: fs}
	c, rec := auditAdminCtx(model.RoleSuperAdmin)
	h.List(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200 even when names fail, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp auditLogResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 || resp.DatasourceNames == nil {
		t.Fatalf("list lost when names fail: %+v", resp)
	}
}

var errNamesBoom = errors.New("names query failed")

// TestAuditLogList_BadTime 覆盖时间参数：区间反了要明确拒绝。
//
// 静默返回空列表是最坏的处理方式——用户看到「无记录」会以为
// 那段时间真没发生什么，然后去翻数据库，而实际是把两个框填反了。
func TestAuditLogList_BadTime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fs := &fakeAuditStore{}
	h := &AuditLogHandler{Store: fs}

	for _, q := range []string{
		"since=not-a-time",
		"until=2026-13-45",
		"since=2026-12-05&until=2026-12-01",
	} {
		c, rec := auditAdminCtx(model.RoleSuperAdmin)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/audit-logs?"+q, nil)
		h.List(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d (%s)", q, rec.Code, rec.Body.String())
		}
	}
	if fs.called != 0 {
		t.Fatal("invalid params must not reach the store")
	}
}

// TestParseAuditTime_DateIsLocal 守住「纯日期按本地时区解释」这条。
//
// 用 time.Parse 会得到 UTC 零点，在东八区上「查 12-03」实际从
// 12-03 08:00 算起，当天上午的记录全部查不到——而这个 bug 只在
// 非 UTC 机器上出现，CI 里跑 UTC 是发现不了的。
func TestParseAuditTime_DateIsLocal(t *testing.T) {
	got, err := parseAuditTime("2026-12-03")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := time.Date(2026, 12, 3, 0, 0, 0, 0, time.Local)
	if !got.Equal(want) {
		t.Fatalf("want %s, got %s", want, got)
	}

	// RFC3339 必须保留时区偏移，不能被改成本地时间。
	got, err = parseAuditTime("2026-12-03T08:00:00+00:00")
	if err != nil {
		t.Fatalf("parse rfc3339: %v", err)
	}
	if _, off := got.Zone(); off != 0 {
		t.Fatalf("RFC3339 offset lost: %s", got)
	}
}

func TestAuditLogActions_OnlySuperAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fs := &fakeAuditStore{actions: []string{"change.execute", "query.execute"}}
	h := &AuditLogHandler{Store: fs}

	c, rec := auditAdminCtx(model.RoleDBA)
	h.Actions(c)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("dba: want 403, got %d", rec.Code)
	}

	c, rec = auditAdminCtx(model.RoleSuperAdmin)
	h.Actions(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("superadmin: want 200, got %d", rec.Code)
	}
}

// TestAuditLogList_SourceAndResult 覆盖两个新增筛选的解析与校验。
//
// 重点在**非法值要 400 而不是忽略**：忽略的话用户会拿到全量列表，
// 而界面上条件明明选着——症状和「筛选不生效」完全一样，看不出是参数写错了。
func TestAuditLogList_SourceAndResult(t *testing.T) {
	gin.SetMode(gin.TestMode)

	ok := &fakeAuditStore{items: []model.AuditLog{{ID: 1}}, total: 1}
	h := &AuditLogHandler{Store: ok}
	c, rec := auditAdminCtx(model.RoleSuperAdmin)
	c.Request = httptest.NewRequest(http.MethodGet,
		"/api/v1/audit-logs?source=mcp&result=denied&ip=10.0.0.&object=%E8%AE%A2%E5%8D%95%E5%BA%93", nil)
	h.List(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ok.got.Source != "mcp" || ok.got.Result != "denied" || ok.got.IP != "10.0.0." {
		t.Fatalf("source/result/ip not passed through: %+v", ok.got)
	}
	// 中文对象名（URL 编码的「订单库」）必须原样传到 store，由它去匹配 subject。
	if ok.got.Object != "订单库" {
		t.Fatalf("object name not passed through: %q", ok.got.Object)
	}

	for _, q := range []string{
		"source=cli",
		"result=partial",
	} {
		bad := &fakeAuditStore{}
		bh := &AuditLogHandler{Store: bad}
		c, rec := auditAdminCtx(model.RoleSuperAdmin)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/audit-logs?"+q, nil)
		bh.List(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d", q, rec.Code)
		}
		if bad.called != 0 {
			t.Fatalf("%s: invalid enum must not reach the store", q)
		}
	}
}

// TestAuditLogList_OffsetBeyondTotalFallsBack 守住 offset 越界时回退第一页。
//
// 场景：翻到第 20 页后改了条件（只剩 2 条），或从收藏的 URL 进来。
// 回一页空白看起来像「没有记录」，实际数据在、只是页码错了。
func TestAuditLogList_OffsetBeyondTotalFallsBack(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sw := &pagedAuditStore{total: 3, rows: []model.AuditLog{{ID: 9}, {ID: 8}, {ID: 7}}}
	h := &AuditLogHandler{Store: sw}
	c, rec := auditAdminCtx(model.RoleSuperAdmin)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/audit-logs?offset=1000", nil)
	h.List(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp auditLogResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Offset != 0 || len(resp.Items) != 3 {
		t.Fatalf("offset not clamped to first page: %+v", resp)
	}
	if sw.called != 2 {
		t.Fatalf("want 2 store calls (retry on first page), got %d", sw.called)
	}
}

// TestAuditLogList_OffsetBeyondTotalKeepsEmptyWhenNoData 守住回退不滥用。
//
// total=0 时不该再查一次：那会多一次毫无意义的查询，而且「真的没有记录」
// 是正常结果，不该被当成页码错误。
func TestAuditLogList_OffsetBeyondTotalKeepsEmptyWhenNoData(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sw := &pagedAuditStore{total: 0}
	h := &AuditLogHandler{Store: sw}
	c, rec := auditAdminCtx(model.RoleSuperAdmin)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/audit-logs?offset=40", nil)
	h.List(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	if sw.called != 1 {
		t.Fatalf("must not retry when total=0, got %d calls", sw.called)
	}
}

// pagedAuditStore 是一个按 offset 真正切片的替身，用于验证越界回退。
type pagedAuditStore struct {
	rows   []model.AuditLog
	total  int
	called int
}

func (p *pagedAuditStore) List(_ context.Context, f store.AuditFilter) ([]model.AuditLog, int, error) {
	p.called++
	if f.Offset >= len(p.rows) {
		return nil, p.total, nil
	}
	off := f.Offset
	if off < 0 {
		off = 0
	}
	limit := f.Limit
	if limit <= 0 || off+limit > len(p.rows) {
		limit = len(p.rows) - off
	}
	return p.rows[off : off+limit], p.total, nil
}

func (p *pagedAuditStore) Actions(_ context.Context) ([]string, error) { return nil, nil }

func (p *pagedAuditStore) DatasourceNames(_ context.Context) (map[int64]string, error) {
	return nil, nil
}

// auditObjectFor 的对象推导：环境 / 实例组只在「不针对某个数据源」时才接管。
//
// 这条守的是一个真实的回归：datasource.create / update 的明细里本来就带
// env_id / group_id（「这条数据源被设成了哪个环境/组」），若环境分支不看
// datasourceID，`datasource.update` 的 object 会被改写成 `datasource_env:3`——
// 审计页按数据源查历史静默少一条，按环境查又多出一条「设置环境」。
// 这种错误没有登录会报错，只能靠用例挡住。
func TestAuditObjectFor(t *testing.T) {
	cases := []struct {
		name       string
		datasource int64
		detail     map[string]any
		wantObject string
		wantType   string
		wantID     int64
	}{
		{
			name:       "datasource update keeps the datasource object",
			datasource: 5,
			detail:     map[string]any{"env_id": int64(3), "group_id": int64(7)},
			wantObject: "datasource:5", wantType: "datasource", wantID: 5,
		},
		{
			name:       "env action owns the object",
			datasource: 0,
			detail:     map[string]any{"env_id": int64(3)},
			wantObject: "datasource_env:3", wantType: "datasource_env", wantID: 3,
		},
		{
			name:       "group action owns the object",
			datasource: 0,
			detail:     map[string]any{"group_id": int64(7)},
			wantObject: "ds_group:7", wantType: "ds_group", wantID: 7,
		},
		{
			name:       "ticket beats datasource on the object type",
			datasource: 5,
			detail:     map[string]any{"ticket_id": int64(42)},
			wantObject: "datasource:5", wantType: "ticket", wantID: 42,
		},
		{
			name:       "nothing to identify",
			datasource: 0,
			detail:     nil,
			wantObject: "system", wantType: "system", wantID: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			object, typ, id := auditObjectFor(c.datasource, c.detail)
			if object != c.wantObject || typ != c.wantType || id != c.wantID {
				t.Errorf("auditObjectFor = (%q, %q, %d), want (%q, %q, %d)",
					object, typ, id, c.wantObject, c.wantType, c.wantID)
			}
		})
	}
}
