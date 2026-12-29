package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// ---------- M1：建连前的库级预检 ----------

// reviewCountingFactory 记录工厂被调了几次：预检必须在**建连之前**拦住，
// 否则零授权用户仍能触发一次目标库连接。
// （denyEnforcer / allowAll 复用本包既有的替身，见 metadata_handler_test.go。）
type reviewCountingFactory struct {
	calls int
	ad    adapter.Adapter
	ds    *model.Datasource
	err   error
}

func (f *reviewCountingFactory) make(_ int64, _ string) (adapter.Adapter, *model.Datasource, error) {
	f.calls++
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.ad, f.ds, nil
}

// TestQuery_PrecheckBlocksWhitelistOracle 守住「未授权用户不能靠报错试出库名」。
//
// 没有预检时：工厂先跑，白名单外的库回 400「数据源未开放库」，白名单内的库
// 回 403「no permission」——两条不同的响应就是一台白名单探测机，而
// /datasources/:id/databases 是刻意按授权过滤掉这些库名的。
//
// 变异哨兵：
//   - 删掉 ExecuteSQL 里的 precheckSQL 调用 → 工厂会被调用（calls != 0）且响应分档；
//   - 把「读不到数据源」与「无权限」拆成两句 → 「不存在」那条用例会红。
func TestQuery_PrecheckBlocksWhitelistOracle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "pg", Type: model.TypePostgreSQL, Databases: []string{"shop"}},
	}}

	newHandler := func(f *reviewCountingFactory, enf querysvc.Enforcer) *QueryHandler {
		return &QueryHandler{
			Service:  &querysvc.Service{Enforcer: enf},
			Factory:  f.make,
			Datasrc:  ds,
			Enforcer: enf,
		}
	}

	post := func(h *QueryHandler, body string) *httptest.ResponseRecorder {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(ctxUserID, int64(7))
			c.Set(ctxUsername, "alice")
			c.Set(ctxRole, string(model.RoleDeveloper))
			c.Next()
		})
		r.POST("/query/sql", h.ExecuteSQL)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/query/sql", strings.NewReader(body)))
		return w
	}

	// 状态码必须是 **409**：403 在本项目里专指「身份过期」，前端拦截器会对它
	// clearSession() 跳登录——业务拒绝用 403 会把「这个库没授权」变成死循环。
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	// 1) 零授权 + 白名单内的库 → 409，且**没有建连**
	f := &reviewCountingFactory{}
	w := post(newHandler(f, denyAll{}), `{"datasource_id":1,"database":"shop","schema":"public","sql":"SELECT 1"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（403 会让前端清会话跳登录）, body=%s", w.Code, w.Body.String())
	}
	if f.calls != 0 {
		t.Errorf("无权限时不该建连，工厂被调用 %d 次", f.calls)
	}

	// 2) 零授权 + 白名单外的库 → **同一句**，不能靠文案区分
	w2 := post(newHandler(f, denyAll{}), `{"datasource_id":1,"database":"salary","schema":"public","sql":"SELECT 1"}`)
	if w2.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body=%s", w2.Code, w2.Body.String())
	}
	if w.Body.String() != w2.Body.String() {
		t.Errorf("白名单内外给出了不同的响应，构成探测口：\n 内=%s\n 外=%s", w.Body.String(), w2.Body.String())
	}

	// 3) 数据源不存在 → 同一句（存在性探针）
	w3 := post(newHandler(f, denyAll{}), `{"datasource_id":999,"database":"shop","schema":"public","sql":"SELECT 1"}`)
	if w3.Code != http.StatusConflict || w3.Body.String() != w.Body.String() {
		t.Errorf("不存在的数据源必须与无权限同一句：code=%d body=%s", w3.Code, w3.Body.String())
	}

	// 4) 读数据源失败 → **500**，不能谎报成「无权限」：
	//    平台库瞬断说成 409 会让人去核对数据源名甚至找管理员重建。
	dsReadErr := &memDatasources{
		items:  []model.Datasource{{ID: 1, Name: "pg", Type: model.TypePostgreSQL}},
		getErr: map[int64]error{1: errors.New("connection reset")},
	}
	h4 := &QueryHandler{
		Service:  &querysvc.Service{},
		Factory:  (&reviewCountingFactory{}).make,
		Datasrc:  dsReadErr,
		Enforcer: denyAll{},
	}
	w4 := post(h4, `{"datasource_id":1,"database":"shop","schema":"public","sql":"SELECT 1"}`)
	if w4.Code != http.StatusInternalServerError {
		t.Errorf("读失败必须 500：code=%d body=%s", w4.Code, w4.Body.String())
	}
	if strings.Contains(w4.Body.String(), "connection reset") {
		t.Errorf("内部错误原文不该回显：%s", w4.Body.String())
	}

	// 5) 预检装配缺失（nil）时保持既有行为：工厂会被调用
	f2 := &reviewCountingFactory{err: errors.New("数据源未开放库 \"salary\"")}
	w5 := post(&QueryHandler{Service: &querysvc.Service{}, Factory: f2.make}, `{"datasource_id":1,"database":"salary","schema":"public","sql":"SELECT 1"}`)
	if f2.calls != 1 {
		t.Errorf("未装配预检时应照常走工厂，calls = %d", f2.calls)
	}
	if w5.Code != http.StatusBadRequest {
		t.Errorf("未装配预检时工厂错误照旧回 400：code=%d body=%s", w5.Code, w5.Body.String())
	}

	// 6) PG 缺 schema 必须在预检就回 400 且**不建连**：
	//    放行到工厂的话，白名单外的库回「未开放库」、白名单内的库回「请先选择 schema」，
	//    探测口子在这条路径上原样留着。
	f3 := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL}}
	w6 := post(newHandler(f3, allowAll{}), `{"datasource_id":1,"database":"shop","sql":"SELECT 1"}`)
	if w6.Code != http.StatusBadRequest || !strings.Contains(w6.Body.String(), "schema") {
		t.Errorf("PG 缺 schema 应回 400 且点名 schema：code=%d body=%s", w6.Code, w6.Body.String())
	}
	if f3.calls != 0 {
		t.Errorf("PG 缺 schema 时不该建连，工厂被调用 %d 次", f3.calls)
	}

	// 6b) **无权限** + 缺 schema 必须是 409 而不是 400：
	//     否则零授权用户发一个不带 schema 的请求就能探出
	//     「这个 id 存在、而且是 PostgreSQL」。
	f3b := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL}}
	w6b := post(newHandler(f3b, denyAll{}), `{"datasource_id":1,"database":"shop","sql":"SELECT 1"}`)
	if w6b.Code != http.StatusConflict {
		t.Errorf("无权限 + 缺 schema 应回 409（不能靠 400 探出类型与存在性）：code=%d body=%s",
			w6b.Code, w6b.Body.String())
	}
	if f3b.calls != 0 {
		t.Errorf("无权限时不该建连，工厂被调用 %d 次", f3b.calls)
	}

	// 7) 预检拒绝必须留审计：querysvc 的 query.denied 只在它自己拒绝时写，
	//    预检在它之前就拦下了，不补一条的话未授权查询尝试在审计里是空白。
	//
	// 断言**条数**而不是「至少一条」：只断言非空的话，把 denyPrecheck 里的
	// auditDenied 删掉（PG 缺 schema 那条路径仍会写）也照样绿。
	denied := audit.byAction("query.denied")
	if len(denied) < 4 {
		t.Fatalf("预检拒绝应当逐条留审计（无权限 / 白名单外 / 不存在 / 缺 schema），实际 %d 条", len(denied))
	}
	for _, ev := range denied {
		// 阶段必须是独立的 stage 键：**不能**把阶段写进 source——source 是入口维度，
		// querysvc 恒写 "web"|"mcp"，预检若写第三个取值（source=precheck），
		// 按 source 过滤（「只看 AI 调用的」/「只看网页的」）会静默漏掉全部预检拒绝。
		if ev.Detail["stage"] != "precheck" {
			t.Errorf("审计 detail.stage = %v, want precheck", ev.Detail["stage"])
		}
		// source 必须写 "web"（与 querysvc 同口径）。
		//
		// 早先这里断言的是「预检审计**不该**占用 source 键」，把一个 bug 钉成了期望行为：
		// 那条担心只对 source=precheck 成立，而**不写** source 的后果更糟——这条记录
		// 在「只看网页」与「只看 AI 调用」两个入口下**都不命中**（筛选是
		// detail->>'source' 精确匹配）。同一个 query.denied action 里 querysvc 写的行
		// 有 source、预检写的行没有，「只看网页」会静默漏掉全部网页预检拒绝——
		// 恰恰是最该留痕的一类。
		if ev.Detail["source"] != "web" {
			t.Errorf("预检审计 detail.source = %v, want web（不写会让它在两个来源筛选下都不命中）",
				ev.Detail["source"])
		}
		// 补齐 querysvc 恒写的字段，否则审计页 SQL 列对预检拒绝是空的
		if _, ok := ev.Detail["datasource_id"]; !ok {
			t.Errorf("预检审计缺 datasource_id：%v", ev.Detail)
		}
	}
}

// ---------- H2：connect_db 不得绕过白名单 ----------

// TestDatasource_RejectsConnectDB 守住「PG 不再支持 connect_db」。
//
// 多库之后调用方指定的 database 是鉴权对象的一部分、白名单也按它判；
// connect_db 若还生效，语句会落在另一个库上（鉴权对象与执行目标不一致），
// 而界面上完全看不出来。配置侧直接拒绝，比让它静默失效好。
func TestDatasource_RejectsConnectDB(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ds := &memDatasources{}
	r := buildRouterWithStore(t, ds, "dba")
	tok := loginAndGetToken(t, r, "alice", "correct")

	w := doDatasourceReq(t, r, tok, http.MethodPost, "/api/v1/datasources", map[string]any{
		"name": "pg", "type": "postgresql", "host": "h", "port": 5432,
		"username": "ro", "password": "pw",
		"options": map[string]string{"connect_db": "salary"},
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "connect_db") {
		t.Errorf("文案必须点名 connect_db：%s", w.Body.String())
	}
	if len(ds.items) != 0 {
		t.Errorf("被拒的配置不该落库，实际 %d 条", len(ds.items))
	}
}

// ---------- M2：回滚不受当前白名单约束 ----------

// TestChangeBackend_RollbackBypassesWhitelist 守住「白名单收窄后仍能回滚」。
//
// 工单执行时白名单放行了 db shop，事后 DBA 把它收窄成 orders——此时点回滚
// 若仍过闸门，语句当初改进去的数据就再也撤不回来。回滚的目标库是工单里
// 已经记死的既成事实，不该受**当前**白名单约束。
//
// 变异哨兵：把 Open 里 `rollback && f.SQLRollback != nil` 改成 `false`
// → 这条用例会红（回滚走了带闸门的工厂）。
func TestChangeBackend_RollbackBypassesWhitelist(t *testing.T) {
	strict := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL}}
	loose := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypePostgreSQL}}
	b := &ChangeBackend{SQL: strict.make, SQLRollback: loose.make}
	ds := &model.Datasource{ID: 1, Type: model.TypePostgreSQL}

	// 执行：必须走带闸门的工厂
	if _, closeFn, err := b.Open(ds, "public", "shop", false); err != nil {
		t.Fatalf("Open(执行): %v", err)
	} else {
		closeFn()
	}
	if strict.calls != 1 || loose.calls != 0 {
		t.Errorf("执行路径：strict=%d loose=%d, want 1/0", strict.calls, loose.calls)
	}

	// 回滚：必须走不校验白名单的工厂
	if _, closeFn, err := b.Open(ds, "public", "shop", true); err != nil {
		t.Fatalf("Open(回滚): %v", err)
	} else {
		closeFn()
	}
	if loose.calls != 1 {
		t.Errorf("回滚路径应当走 SQLRollback，loose=%d", loose.calls)
	}

	// 没装配 SQLRollback 时回滚回落 SQL（保持既有行为）
	only := &reviewCountingFactory{ad: &okAdapter{}, ds: ds}
	b2 := &ChangeBackend{SQL: only.make}
	if _, closeFn, err := b2.Open(ds, "public", "shop", true); err != nil {
		t.Fatalf("Open(回滚, 未装配 SQLRollback): %v", err)
	} else {
		closeFn()
	}
	if only.calls != 1 {
		t.Errorf("未装配 SQLRollback 时应回落 SQL，calls = %d", only.calls)
	}
}

// ---------- L1：db 通配符四处都拒 ----------

// TestMetadata_RejectsWildcardDB 守住 /schemas、/tables、/columns、/schema
// 四个接口都不接受 `?db=*`。
//
// 通配字符不是合法库名：`?db=*` 会让 allowed() 命中整源授权，进而拿 "*"
// 去连库 / 查 information_schema——查不到东西，但语义上不该被接受，
// 而且会白白建一次连接。早先只有 /schema 判了。
func TestMetadata_RejectsWildcardDB(t *testing.T) {
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)
	for _, path := range []string{
		"/datasources/1/schemas?db=*",
		"/datasources/1/tables?db=*&schema=public",
		"/datasources/1/columns?db=*&table=orders&schema=public",
		"/datasources/1/schema?db=*&schema=public",
		"/datasources/1/tables?db=shop%",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400, body=%s", path, w.Code, w.Body.String())
		}
	}
}

// 编译期确认替身与接口对得上。
var (
	_ querysvc.Enforcer = denyAll{}
	_ querysvc.Enforcer = allowAll{}
	_ json.Marshaler    = json.RawMessage(nil)
	_                   = context.Background
)

// TestQuery_ErrForbiddenIs409 守住 querysvc 拒绝时的状态码。
//
// 预检已用同一套判定拦下绝大多数，剩下的是策略重建窗口（SyncGrants 先清后加）
// 里的漏网之鱼——用 403 会让前端 clearSession() 跳登录，把一次权限抖动变成
// 「被踢下线」。业务性拒绝一律 409。
func TestQuery_ErrForbiddenIs409(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := &reviewCountingFactory{ad: &okAdapter{}, ds: &model.Datasource{ID: 1, Type: model.TypeMySQL}}
	// 不装配预检（Datasrc/Enforcer 为 nil）→ 走 querysvc 自己的鉴权
	h := &QueryHandler{
		Service: &querysvc.Service{Enforcer: denyAll{}},
		Factory: f.make,
	}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxUserID, int64(7))
		c.Set(ctxUsername, "alice")
		c.Set(ctxRole, string(model.RoleDeveloper))
		c.Next()
	})
	r.POST("/query/sql", h.ExecuteSQL)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/query/sql",
		strings.NewReader(`{"datasource_id":1,"database":"shop","sql":"SELECT 1"}`)))
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409（403 会让前端清会话跳登录）, body=%s", w.Code, w.Body.String())
	}
}
