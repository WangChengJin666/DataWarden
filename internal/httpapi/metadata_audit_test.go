package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

// 本文件守网页侧元数据接口的审计留痕。
//
// 为什么需要：MCP 侧早就有 datasource.* 审计，网页侧此前只有 databases / schemas
// 两个接口写了（且不带 source），tables / columns / schema 三个接口**零留痕**——
// 用户在页面上翻过哪些表、看过哪张表的列、把哪个库的完整结构拉走了，事后完全查不到。
// 审计从不报错，缺口只能靠用例钉住。
//
// 另一层：审计页按来源入口筛选是 detail->>'source' 精确匹配，**缺键会让记录在
// 两个入口下都不命中**。所以每条断言都验 source。

// schemaReaderAdapter 实现 adapter.SchemaReader，让 /schema 的两条路径都可达：
// 整库授权走 ListSchema，只授部分表走 ListTableSchema。
//
// 字段刻意叫 schemaTables 而不是 tables：okAdapter 自己就有 tables 字段，
// 同名会遮蔽内嵌字段，读代码时分不清用的是哪个。
type schemaReaderAdapter struct {
	// 内嵌**指针**：okAdapter 的方法都定义在 *okAdapter 上，值内嵌要靠取地址才
	// 拿得到完整方法集——能编译但脆（将来哪处按值调用就会 nil 解引用）。
	*okAdapter
	// schemaTables 是 ListSchema 的返回（整库授权路径）。
	schemaTables []adapter.TableColumns
	// perTable 是 ListTableSchema 的返回（部分表授权路径）；查不到即空切片 + nil，
	// 与接口约定一致（表不存在不算故障）。
	perTable map[string][]string
	// listErr 让两条路径都失败，用来守「读取失败也留痕」。
	listErr error
}

func (a *schemaReaderAdapter) ListSchema(ctx context.Context, scope string) ([]adapter.TableColumns, error) {
	if a.listErr != nil {
		return nil, a.listErr
	}
	return a.schemaTables, nil
}

func (a *schemaReaderAdapter) ListTableSchema(ctx context.Context, scope, table string) ([]string, error) {
	if a.listErr != nil {
		return nil, a.listErr
	}
	return a.perTable[table], nil
}

// newAuditedMetadata 造一个装好审计器的元数据路由。
//
// 用 installAudit（装包级 auditDeps）而不是显式注入：网页侧 handler 走的就是
// auditEvent → auditEventCtx → 包级写入器，与生产装配同一条路径。
func newAuditedMetadata(t *testing.T, h *MetadataHandler) (*gin.Engine, *memAuditRecorder) {
	t.Helper()
	audit := &memAuditRecorder{}
	installAudit(t, audit)
	return newMetadataRouter(t, h), audit
}

// getMetadata 发一次带固定 UA 的 GET。
//
// UA 必须显式设：审计里的 user_agent 是「这条记录从哪个客户端来的」唯一线索，
// 而 httptest 默认不带（会是空串，变异「漏传 UA」就测不出来）。
func getMetadata(t *testing.T, r *gin.Engine, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("User-Agent", "web-test/1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// assertWebAudit 取该 action **唯一**的一条审计，并断言来源入口与身份五件套。
//
// 条数必须恰好 1：漏写与重复写都要红（重复写会让「按动作统计」翻倍）。
// 身份逐字段断言而不是绑在一起：上一轮 MCP 侧就是 IP 与 UA 写在同一个 if 里，
// 变异「漏传 UA」时红色只来自 IP，等于 UA 没有守卫。
func assertWebAudit(t *testing.T, audit *memAuditRecorder, action string) querysvc.AuditEvent {
	t.Helper()
	evs := audit.byAction(action)
	if len(evs) != 1 {
		t.Fatalf("%s 审计条数 = %d, want 1（漏写与重复写都必须红）", action, len(evs))
	}
	e := evs[0]
	if e.Detail["source"] != "web" {
		t.Errorf("%s detail.source = %v, want web", action, e.Detail["source"])
	}
	if e.ActorID != 1 || e.ActorName != "alice" {
		t.Errorf("%s actor = (%d,%q), want (1,alice)", action, e.ActorID, e.ActorName)
	}
	if e.ActorRole != string(model.RoleDeveloper) {
		t.Errorf("%s actor_role = %q, want developer", action, e.ActorRole)
	}
	if e.IP != "192.0.2.1" {
		t.Errorf("%s ip = %q, want 192.0.2.1（httptest 的 RemoteAddr）", action, e.IP)
	}
	if e.UserAgent != "web-test/1" {
		t.Errorf("%s user_agent = %q, want web-test/1", action, e.UserAgent)
	}
	return e
}

// assertSuccessCount 断言成功记录带**非零**条数、且不带 error。
//
// 下界必须写：只判「等于 len」的话，把实现改成硬编码 0 也能过（那时 len 恰好
// 也是 0 就更测不出来了）。
func assertSuccessCount(t *testing.T, e querysvc.AuditEvent, want int) {
	t.Helper()
	got, ok := e.Detail["count"].(int)
	if !ok || got != want || got == 0 {
		t.Errorf("detail.count = %#v, want int %d（非 0）", e.Detail["count"], want)
	}
	if _, dup := e.Detail["error"]; dup {
		t.Errorf("成功记录不应带 error，实际 %v", e.Detail["error"])
	}
}

// assertFailureRecord 断言失败 / 被拒记录带**非空** error、且不带 count。
//
// error 必须非空字符串：空串会让 valueText 判「渲染不出」，摘要退回主模板，
// 整条记录读起来像成功（第一轮复核 High H2 的由来）。
// 「不带 count」是回归保护而非变异哨兵：带上它摘要同样走失败变体，
// 但「条数」会被误读成「拉到了几条」。
func assertFailureRecord(t *testing.T, e querysvc.AuditEvent, want string) {
	t.Helper()
	msg, ok := e.Detail["error"].(string)
	if !ok || msg == "" {
		t.Fatalf("detail.error = %#v, want 非空字符串", e.Detail["error"])
	}
	if want != "" && !strings.Contains(msg, want) {
		t.Errorf("detail.error = %q, want 含 %q", msg, want)
	}
	if _, dup := e.Detail["count"]; dup {
		t.Errorf("失败 / 被拒记录不应带 count，实际 %v", e.Detail["count"])
	}
	// 结果维度必须写：缺了它，这条失败/拒绝记录在审计页「结果」维度会被归成
	// 成功（audit_store 的 success 判据是 COALESCE(detail->>'result','')
	// NOT IN ('denied','failed')，而这批 action 都没有 _denied / _failed 后缀）。
	//
	// 放在这里而不是逐个子用例调 assertResult：502 / 503 分支有 9 处，
	// 逐个加断言会漏，删掉任一处的 `"result": "failed"` 都不该绿。
	//
	// ⚠ 这条只挡「缺失」不挡「写错值」：把某处 `"failed"` 改成 `"denied"`
	// （故障误报成越权）本断言不红。502 / 503 分支用 assertFailedRecord 钉死值。
	if r, ok := e.Detail["result"].(string); !ok || (r != "failed" && r != "denied") {
		t.Errorf("detail.result = %#v, want \"failed\" 或 \"denied\"", e.Detail["result"])
	}
}

// assertResult 断言结果维度。
//
// 为什么必须单独一条：这批 action 成功与失败/拒绝**共用一个不带后缀的动作名**，
// 审计页「结果」筛选是 action 后缀 **或** detail.result（见 audit_store.go）。
// 少写这个键，403 越权拒绝与 502 故障在筛选维度上都会被归成「成功」，
// DBA 用「只看被拒绝的」排查越权会得到空结果。
//
// 变异：删掉任一失败/拒绝分支的 `"result": ...` → 对应子用例红。
func assertResult(t *testing.T, e querysvc.AuditEvent, want string) {
	t.Helper()
	got, ok := e.Detail["result"].(string)
	if !ok || got != want {
		t.Errorf("detail.result = %#v, want %q", e.Detail["result"], want)
	}
}

// TestMetadata_ListDatabases_Audits 守住 /databases 的成功与失败都带 source=web。
//
// 变异：删掉任一分支的 auditEvent 或其中的 "source": "web" → 红。
func TestMetadata_ListDatabases_Audits(t *testing.T) {
	t.Run("成功记非空条数", func(t *testing.T) {
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				return &okAdapter{databases: []string{"shop", "pay"}}, nil
			}),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/databases"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.databases")
		assertSuccessCount(t, e, 2)
	})

	t.Run("失败记错误", func(t *testing.T) {
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				return &errAdapter{err: errors.New("connection refused")}, nil
			}),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/databases"); w.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.databases")
		assertFailedRecord(t, e, "connection refused")
	})
}

// TestMetadata_ListSchemas_Audits 守住 /schemas 的成功、失败与**库级拒绝**都留痕。
//
// 库级拒绝是本轮新增：此前这条 403 一条记录都不写，而「枚举这个库有哪些 schema」
// 本身就是探查行为。
func TestMetadata_ListSchemas_Audits(t *testing.T) {
	t.Run("成功记库名与非空条数", func(t *testing.T) {
		ad := &pgSchemaAdapter{okAdapter: &okAdapter{}, schemas: []string{"public", "pay"}}
		r, audit := newAuditedMetadata(t, pgSchemaHandler(ad, nil, allowAll{}))
		if w := getMetadata(t, r, "/datasources/1/schemas?db=shop"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schemas")
		if e.Detail["database"] != "shop" {
			t.Errorf("detail.database = %v, want shop", e.Detail["database"])
		}
		assertSuccessCount(t, e, 2)
	})

	t.Run("失败记错误", func(t *testing.T) {
		ad := &pgSchemaAdapter{okAdapter: &okAdapter{}, err: errors.New("permission denied for database")}
		r, audit := newAuditedMetadata(t, pgSchemaHandler(ad, nil, allowAll{}))
		if w := getMetadata(t, r, "/datasources/1/schemas?db=shop"); w.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schemas")
		assertFailedRecord(t, e, "permission denied")
	})

	t.Run("库级无权限也留痕且不连库", func(t *testing.T) {
		called := false
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				called = true
				return &pgSchemaAdapter{okAdapter: &okAdapter{}, schemas: []string{"public"}}, nil
			}),
			Enforcer: denyAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/schemas?db=shop"); w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schemas")
		assertFailureRecord(t, e, "no permission on this database")
		assertResult(t, e, "denied")
		if e.Detail["database"] != "shop" {
			t.Errorf("detail.database = %v, want shop", e.Detail["database"])
		}
		if called {
			t.Error("库级无权限时不应建连")
		}
	})
}

// TestMetadata_ListTables_Audits 守住 /tables 的成功与失败留痕（此前零审计）。
func TestMetadata_ListTables_Audits(t *testing.T) {
	t.Run("成功记库名、schema 与非空条数", func(t *testing.T) {
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				return &okAdapter{tables: []string{"orders", "users"}}, nil
			}),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/tables?db=shop&schema=public"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.tables")
		if e.Detail["database"] != "shop" || e.Detail["schema"] != "public" {
			t.Errorf("detail.database/schema = %v/%v, want shop/public", e.Detail["database"], e.Detail["schema"])
		}
		assertSuccessCount(t, e, 2)
	})

	t.Run("失败记错误", func(t *testing.T) {
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				return &errAdapter{err: errors.New("timeout")}, nil
			}),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/tables?db=shop&schema=public"); w.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.tables")
		assertFailedRecord(t, e, "timeout")
	})

	// 回归保护（不是变异哨兵）：Redis 没有表的概念，返回空清单即没有暴露面，
	// 写一条 count: 0 会与「真的列出了 0 张表」混在一起。
	t.Run("Redis 无暴露面不写审计", func(t *testing.T) {
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				t.Error("Redis 不应构造 adapter")
				return &okAdapter{}, nil
			}),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/2/tables?db=0"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		if evs := audit.byAction("datasource.tables"); len(evs) != 0 {
			t.Errorf("Redis 的空清单不该留痕，实际 %d 条", len(evs))
		}
	})
}

// TestMetadata_Columns_Audits 守住 /columns 的成功、失败与**表级拒绝**都留痕。
func TestMetadata_Columns_Audits(t *testing.T) {
	t.Run("成功记库表名与非空列数", func(t *testing.T) {
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				// argRows 必须注入：okAdapter 默认返回空行，列数恒 0 时
				// count 断言会退化成「必须是 int 0」，失去区分力。
				return &okAdapter{argRows: [][]any{{"id"}, {"name"}}}, nil
			}),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/columns?db=shop&schema=public&table=orders"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.columns")
		// 表名是这条记录的关键：少了它只知道「看了某个库的某张表」。
		if e.Detail["table"] != "orders" || e.Detail["database"] != "shop" {
			t.Errorf("detail.table/database = %v/%v, want orders/shop", e.Detail["table"], e.Detail["database"])
		}
		assertSuccessCount(t, e, 2)
	})

	t.Run("失败记错误", func(t *testing.T) {
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				return &errAdapter{err: errors.New("timeout")}, nil
			}),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/columns?db=shop&schema=public&table=orders"); w.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.columns")
		assertFailedRecord(t, e, "timeout")
	})

	t.Run("表级无权限也留痕且不连库", func(t *testing.T) {
		called := false
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				called = true
				return &okAdapter{argRows: [][]any{{"id"}}}, nil
			}),
			Enforcer: denyAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/columns?db=shop&schema=public&table=orders"); w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.columns")
		assertFailureRecord(t, e, "no permission on this table")
		assertResult(t, e, "denied")
		if e.Detail["table"] != "orders" {
			t.Errorf("detail.table = %v, want orders（被拒也要记清是哪张表）", e.Detail["table"])
		}
		if called {
			t.Error("表级无权限时不应建连")
		}
	})
}

// TestMetadata_Schema_Audits 守住 /schema（一次拉走整库表与字段）的五条路径都留痕。
//
// 这个接口是元数据里最大的一口：成功、403（一张表都没授到）、无法确认授权、
// 建连失败、读取失败各有一条独立路径，每条都要有自己的用例——把两条路径写进
// 一条用例等于空转（删掉其中一处审计，另一处还在，断言照样绿）。
func TestMetadata_Schema_Audits(t *testing.T) {
	t.Run("整库授权成功记非空条数", func(t *testing.T) {
		ad := &schemaReaderAdapter{okAdapter: &okAdapter{}, schemaTables: []adapter.TableColumns{
			{Table: "orders", Columns: []string{"id", "amount"}},
			{Table: "users", Columns: []string{"id"}},
		}}
		h := &MetadataHandler{
			Store:    seedDS(),
			Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return ad, nil }),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/schema?db=shop&schema=public"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schema")
		if e.Detail["database"] != "shop" || e.Detail["schema"] != "public" {
			t.Errorf("detail.database/schema = %v/%v, want shop/public", e.Detail["database"], e.Detail["schema"])
		}
		assertSuccessCount(t, e, 2)
	})

	// 只授部分表走 listGrantedSchema，与整库是两条路径：审计若被挪进 wholeDB
	// 分支里，只有本子用例会红。
	t.Run("只授部分表也记条数", func(t *testing.T) {
		ad := &schemaReaderAdapter{okAdapter: &okAdapter{}, perTable: map[string][]string{"orders": {"id", "amount"}}}
		h := &MetadataHandler{
			Store:   &grantStorer{memDatasources: seedDS(), scopes: []string{"shop:orders"}},
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) { return ad, nil }),
			// 只放行这一张表：整库通配（ds:1:shop:public:*）被拒 → 走逐表路径。
			Enforcer: partialAuthz{allowObj: "ds:1:shop:public:orders"},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/schema?db=shop&schema=public"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schema")
		assertSuccessCount(t, e, 1)
	})

	t.Run("一张表都没授到 403 留痕", func(t *testing.T) {
		called := false
		h := &MetadataHandler{
			// 授权在别的库上 → grantedTables 对 shop 返回空。
			Store: &grantStorer{memDatasources: seedDS(), scopes: []string{"other:payments"}},
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				called = true
				return &schemaReaderAdapter{okAdapter: &okAdapter{}}, nil
			}),
			Enforcer: partialAuthz{allowObj: "ds:1:shop:public:orders"},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/schema?db=shop&schema=public"); w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schema")
		assertFailureRecord(t, e, "no permission on this database")
		assertResult(t, e, "denied")
		if called {
			t.Error("一张表都没授到时不应建连")
		}
	})

	t.Run("无法确认授权 502 留痕", func(t *testing.T) {
		h := &MetadataHandler{
			// plainStorer 故意不实现 scopeLister：grantedTables 会报装配缺陷。
			Store:    &plainStorer{memDatasources: seedDS()},
			Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return &schemaReaderAdapter{okAdapter: &okAdapter{}}, nil }),
			Enforcer: denyAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/schema?db=shop&schema=public"); w.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schema")
		assertFailedRecord(t, e, "GrantScopes")
	})

	t.Run("建连失败 502 留痕", func(t *testing.T) {
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				return nil, errors.New("bad tls config")
			}),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/schema?db=shop&schema=public"); w.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schema")
		assertFailedRecord(t, e, "bad tls config")
	})

	t.Run("读取失败 502 留痕", func(t *testing.T) {
		ad := &schemaReaderAdapter{okAdapter: &okAdapter{}, listErr: errors.New("connection reset by peer")}
		h := &MetadataHandler{
			Store:    seedDS(),
			Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return ad, nil }),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/schema?db=shop&schema=public"); w.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schema")
		assertFailedRecord(t, e, "connection reset")
	})

	// 回归保护（不是变异哨兵）：不支持批量能力的适配器返回空清单，没有暴露面。
	t.Run("不支持批量能力不写审计", func(t *testing.T) {
		h := &MetadataHandler{
			Store:    seedDS(),
			Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/schema?db=shop&schema=public"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		if evs := audit.byAction("datasource.schema"); len(evs) != 0 {
			t.Errorf("空清单不该留痕，实际 %d 条", len(evs))
		}
	})
}

// TestMetadata_NotFoundAudits 守住五个接口的 404 都留痕。
//
// 任何登录用户都能用任意整数 id 试「这个数据源存不存在」——404 与否本身就是
// 存在性探针，而此前这条路径一条审计都不写，枚举完全无痕迹。
//
// 变异：删掉任一接口 404 分支的 auditMetaEvent → 对应子用例红。
func TestMetadata_NotFoundAudits(t *testing.T) {
	cases := []struct {
		name         string
		path         string
		action       string
		wantDatabase string
		wantSchema   string
	}{
		{"databases", "/datasources/9/databases", "datasource.databases", "", ""},
		{"schemas", "/datasources/9/schemas?db=shop", "datasource.schemas", "shop", ""},
		{"tables", "/datasources/9/tables?db=shop&schema=public", "datasource.tables", "shop", "public"},
		{"columns", "/datasources/9/columns?db=shop&schema=public&table=orders", "datasource.columns", "shop", "public"},
		{"schema", "/datasources/9/schema?db=shop&schema=public", "datasource.schema", "shop", "public"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := &MetadataHandler{
				Store: seedDS(),
				Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
					t.Error("数据源不存在时不应建连")
					return &okAdapter{}, nil
				}),
				Enforcer: allowAll{},
			}
			r, audit := newAuditedMetadata(t, h)
			if w := getMetadata(t, r, c.path); w.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404, body=%s", w.Code, w.Body.String())
			}
			e := assertWebAudit(t, audit, c.action)
			// 词表与查询侧 precheckSQL / MCP ensureLibraryVisible 的 reason 逐字对齐。
			assertFailureRecord(t, e, "datasource missing")
			assertResult(t, e, "failed")
			// 主体键必须留：只写 error 的话，事后答不出「它试的是哪个库的哪张表」。
			if c.wantDatabase != "" && e.Detail["database"] != c.wantDatabase {
				t.Errorf("%s detail.database = %#v, want %q", c.action, e.Detail["database"], c.wantDatabase)
			}
			if c.wantSchema != "" && e.Detail["schema"] != c.wantSchema {
				t.Errorf("%s detail.schema = %#v, want %q", c.action, e.Detail["schema"], c.wantSchema)
			}
		})
	}

	// 「不存在」与「读失败」在响应上都是 404（既有行为），但审计必须能分开：
	// 前者是有人在枚举 id，后者是平台库瞬断，处置完全不同。
	t.Run("读失败与不存在必须能分开", func(t *testing.T) {
		store := seedDS()
		store.getErr = map[int64]error{1: errors.New("connection reset by peer")}
		h := &MetadataHandler{
			Store:    store,
			Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/1/tables?db=shop&schema=public"); w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.tables")
		assertFailureRecord(t, e, "datasource read failed")
		assertResult(t, e, "failed")
	})
}

// TestMetadata_ListDatabases_RedisAudits 守住 Redis 列 db 的三条路径都留痕。
//
// 装配缺失（RedisFactory 没装 / 工厂给的 Queryer 不能列 db）此前直接 503、
// 一条审计都不写——而 MCP 侧同类场景本轮刚补上 redis.failed reason="not configured"。
// 两条入口对同一件事必须同口径。
func TestMetadata_ListDatabases_RedisAudits(t *testing.T) {
	t.Run("成功记 db 号条数", func(t *testing.T) {
		lister := &stubDBLister{info: &redisq.DBInfo{Count: 3, NonEmpty: []int{0}, ScanMaxKeys: 100}}
		h, _ := redisMetadataHandler(lister, allowAll{}, nil)
		r, audit := newAuditedMetadata(t, h)
		w := getMetadata(t, r, "/datasources/2/databases")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.databases")
		assertSuccessCount(t, e, 3)
		// 只验条数不够：把 non_empty 混进 items、或者把 db 号生成规则改坏而长度
		// 仍为 3，本用例照样绿。响应体内容才是「它到底列出了什么」。
		var resp dbListResp
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应失败: %v, body=%s", err, w.Body.String())
		}
		if len(resp.Items) != 3 || resp.Items[0] != "0" || resp.Items[1] != "1" || resp.Items[2] != "2" {
			t.Errorf("items = %#v, want [\"0\" \"1\" \"2\"]", resp.Items)
		}
		if len(resp.NonEmpty) != 1 || resp.NonEmpty[0] != "0" {
			t.Errorf("non_empty = %#v, want [\"0\"]", resp.NonEmpty)
		}
		if resp.ScanMaxKeys != 100 {
			t.Errorf("scan_max_keys = %d, want 100", resp.ScanMaxKeys)
		}
	})

	t.Run("列 db 失败记错误", func(t *testing.T) {
		lister := &stubDBLister{err: errors.New("LOADING Redis is loading the dataset in memory")}
		h, _ := redisMetadataHandler(lister, allowAll{}, nil)
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/2/databases"); w.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.databases")
		assertFailedRecord(t, e, "LOADING")
	})

	t.Run("装配缺失 503 也留痕", func(t *testing.T) {
		// lister 与 factoryErr 都为 nil → redisMetadataHandler 不装 RedisFactory。
		h, _ := redisMetadataHandler(nil, allowAll{}, nil)
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/2/databases"); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.databases")
		assertFailedRecord(t, e, "redis metadata not configured")
	})
}

// TestMetadata_ListSchemas_NonPGGate 守住库级闸门对**非 PG** 同样生效。
//
// 早先只有 PG 走闸门，非 PG 直接回 200 空清单：零授权用户能靠「403 还是 200」
// 区分数据源类型，再配合 404 与否探出存在性——白送的类型 / 存在性探针。
//
// 前端两个调用点都标了 skipAuthRedirect，403 只会降级成手填，不会跳登录。
func TestMetadata_ListSchemas_NonPGGate(t *testing.T) {
	t.Run("非 PG 无库权限也 403 且留痕", func(t *testing.T) {
		called := false
		h := &MetadataHandler{
			Store: seedDS(),
			Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
				called = true
				return &okAdapter{}, nil
			}),
			Enforcer: denyAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		// 2 号数据源是 Redis（非 PG）。
		if w := getMetadata(t, r, "/datasources/2/schemas?db=0"); w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403（非 PG 同样过库级闸门）, body=%s", w.Code, w.Body.String())
		}
		e := assertWebAudit(t, audit, "datasource.schemas")
		assertFailureRecord(t, e, "no permission on this database")
		assertResult(t, e, "denied")
		if called {
			t.Error("被拒时不应建连")
		}
	})

	// 回归保护（不是变异哨兵）：有权限的非 PG 仍回 200 空清单，且不写审计
	// （不连库、无暴露面；写 count: 0 会与「真的列出了 0 个 schema」混在一起）。
	t.Run("非 PG 有权限回空清单且不写审计", func(t *testing.T) {
		h := &MetadataHandler{
			Store:    seedDS(),
			Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return &okAdapter{}, nil }),
			Enforcer: allowAll{},
		}
		r, audit := newAuditedMetadata(t, h)
		if w := getMetadata(t, r, "/datasources/2/schemas?db=0"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		if evs := audit.byAction("datasource.schemas"); len(evs) != 0 {
			t.Errorf("非 PG 的空清单不该留痕，实际 %d 条", len(evs))
		}
	})
}

// TestMetadata_AuditSurvivesRequestCancel 守住「客户端断连后审计仍要落」——
// **每个分支**都要守，不只是 /tables 成功那条。
//
// 元数据审计写在最多 catalogTimeout（8s）的目标库往返**之后**：网关超时或
// 探查者主动断连会取消请求 ctx，用请求 ctx 写审计就会「数据已经拉走、审计一条没落」。
// spy 拒绝已取消的 ctx（守 pgx 语义），所以把**任一分支**的 auditMetaEvent 换回
// auditEvent，对应子用例会红。
//
// 早先只有 /tables 成功一条：把 403 / 404 / 其它接口的审计换回请求 ctx，全部用例仍绿。
func TestMetadata_AuditSurvivesRequestCancel(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		action  string
		enforce querysvcEnforcer
	}{
		{"tables 成功", "/datasources/1/tables?db=shop&schema=public", "datasource.tables", allowAll{}},
		{"databases 成功", "/datasources/1/databases", "datasource.databases", allowAll{}},
		{"columns 成功", "/datasources/1/columns?db=shop&schema=public&table=orders", "datasource.columns", allowAll{}},
		{"schema 成功", "/datasources/1/schema?db=shop&schema=public", "datasource.schema", allowAll{}},
		{"schemas 403", "/datasources/1/schemas?db=shop", "datasource.schemas", denyAll{}},
		{"columns 403", "/datasources/1/columns?db=shop&schema=public&table=orders", "datasource.columns", denyAll{}},
		{"tables 404", "/datasources/9/tables?db=shop&schema=public", "datasource.tables", allowAll{}},
		{"schema 404", "/datasources/9/schema?db=shop&schema=public", "datasource.schema", allowAll{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spy := &redisAuditSpy{}
			installAudit(t, spy)
			h := &MetadataHandler{
				Store: seedDS(),
				// schemaReaderAdapter 同时实现 Adapter 与 SchemaReader：/schema 的
				// 整库路径要它，用 okAdapter 会在类型断言处早退（那条分支刻意不写审计）。
				Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
					return &schemaReaderAdapter{
						okAdapter: &okAdapter{
							databases: []string{"shop"},
							tables:    []string{"orders"},
							argRows:   [][]any{{"id"}},
						},
						schemaTables: []adapter.TableColumns{{Table: "orders", Columns: []string{"id"}}},
					}, nil
				}),
				Enforcer: c.enforce,
			}
			r := newMetadataRouter(t, h)

			req := httptest.NewRequest(http.MethodGet, c.path, nil)
			req.Header.Set("User-Agent", "web-test/1")
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // 客户端已断连
			req = req.WithContext(ctx)
			r.ServeHTTP(httptest.NewRecorder(), req)

			if len(spy.events) != 1 {
				t.Fatalf("ctx 已取消时审计条数 = %d, want 1（审计必须用脱离请求的 ctx）, events = %+v",
					len(spy.events), spy.events)
			}
			if spy.events[0].Action != c.action {
				t.Errorf("action = %q, want %q", spy.events[0].Action, c.action)
			}
			if spy.events[0].Detail["source"] != "web" {
				t.Errorf("detail.source = %v, want web", spy.events[0].Detail["source"])
			}
		})
	}
}

// deadlineSpy 记录审计 ctx 上的 deadline。
type deadlineSpy struct {
	events   []querysvc.AuditEvent
	deadline time.Time
	hasDL    bool
}

func (s *deadlineSpy) Record(ctx context.Context, e querysvc.AuditEvent) error {
	s.events = append(s.events, e)
	s.deadline, s.hasDL = ctx.Deadline()
	return nil
}

// TestMetadata_AuditTimeout 守住审计 ctx 带 3s 上界。
//
// WithoutCancel 去掉父 ctx 的取消与 deadline 之后，WithTimeout 是**唯一的**
// 保险丝：去掉它，审计写入就变成既不可取消也无上界——审计库挂住时 handler
// goroutine 与 pgx 连接被无限期占用，而 21 个调用点里包含「任意登录用户可
// 无成本触发的 404 枚举」这条最容易被刷的路径。
//
// 变异：把 context.WithTimeout(context.WithoutCancel(base), metaAuditTimeout)
// 改成 context.WithoutCancel(base) → 本用例红。
func TestMetadata_AuditTimeout(t *testing.T) {
	spy := &deadlineSpy{}
	installAudit(t, spy)
	h := &MetadataHandler{
		Store:    seedDS(),
		Factory:  legacyFactory(func(int64) (adapter.Adapter, error) { return &okAdapter{tables: []string{"orders"}}, nil }),
		Enforcer: allowAll{},
	}
	r := newMetadataRouter(t, h)
	getMetadata(t, r, "/datasources/1/tables?db=shop&schema=public")

	if len(spy.events) != 1 {
		t.Fatalf("审计条数 = %d, want 1, events = %+v", len(spy.events), spy.events)
	}
	if !spy.hasDL {
		t.Fatal("审计 ctx 没有 deadline：WithoutCancel 之后 WithTimeout 是唯一的保险丝")
	}
	if d := time.Until(spy.deadline); d <= 0 || d > metaAuditTimeout {
		t.Errorf("审计 ctx 的 deadline 距今 %v，want (0, %v]", d, metaAuditTimeout)
	}
}

// TestMetadata_AllAuditSitesUseDetachedContext 用源码级断言守住「全文件只有一条
// 审计路径」。
//
// 运行时用例只能覆盖走得到的分支；源码级断言能挡住「新加一个分支时顺手用了
// auditEvent（请求 ctx）」。这条是**补充**而不是替代：它挡不住改函数名，
// 运行时那几条挡不住没被用例覆盖的分支。
func TestMetadata_AllAuditSitesUseDetachedContext(t *testing.T) {
	b, err := os.ReadFile("metadata_handler.go")
	if err != nil {
		t.Fatalf("读取 metadata_handler.go 失败（文件改名了？请同步本用例）: %v", err)
	}
	src := string(b)
	if strings.Contains(src, "auditEvent(") {
		t.Error("metadata_handler.go 里出现了裸 auditEvent(...)：所有审计点必须走 " +
			"auditMetaEvent（脱离请求 ctx + 3s 上界）")
	}
	// `auditEventCtx(` 不含 `auditEvent(` 这个子串（"auditEvent" 后面是 "C"），
	// 只查上面那条的话，新增分支写 `auditEventCtx(c.Request.Context(), c, …)`
	// 会静默通过——而那正是「把某个分支换回请求 ctx」的等价形态。
	// 全文件只允许 auditMetaEvent 内部那一处调用它。
	if n := strings.Count(src, "auditEventCtx("); n != 1 {
		t.Errorf("auditEventCtx( 出现 %d 次，want 1（只允许 auditMetaEvent 内部那一处）", n)
	}
	if n := strings.Count(src, "auditActorEventCtx("); n != 0 {
		t.Errorf("auditActorEventCtx( 出现 %d 次，want 0（必须走 auditMetaEvent）", n)
	}
	// 按**调用形态** `auditMetaEvent(c,` 计数而不是裸名字：注释里写一句
	// `auditMetaEvent(` 就会抬高裸计数，掩盖「删掉一个真实调用点」。
	// 当前 23 处（21 处原有 + ListTables 零授权分支 + Redis 零授权分支）。
	// 新增审计点不必改本用例，但删掉任意一处会掉到 22 → 红。
	if n := strings.Count(src, "auditMetaEvent(c,"); n < 23 {
		t.Errorf("auditMetaEvent(c, 调用点 = %d, want >= 23", n)
	}
}

// TestMetadata_ListTables_ZeroGrantAuditsDenied 守住「零授权的表清单探查记成 denied」。
//
// tablesFor 在只授到别的库（或本库一张表都没授到）时返回空切片，与「库里真的
// 没有表」在响应上完全同形。响应必须**保持 200 空清单**——listTables 的调用点
// 没有标 skipAuthRedirect，回 403 会让前端 clearSession() 把用户踢进
// 「登录 → 403 → 再登录」死循环；但审计必须记成 denied，否则这类探查在
// 「结果」维度被归成成功，DBA「只看被拒绝的」筛不出来（/schemas /columns /schema
// 同场景都是 denied）。
//
// 变异：把 ListTables 里的 `if !granted` 分支删掉 → 本用例红（result 变缺失）。
func TestMetadata_ListTables_ZeroGrantAuditsDenied(t *testing.T) {
	h := &MetadataHandler{
		// 授权在别的库上 → tablesFor 对 shop 展开后为空。
		Store: &grantStorer{memDatasources: seedDS(), scopes: []string{"other:payments"}},
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
			t.Error("零授权时不应建连")
			return &okAdapter{}, nil
		}),
		Enforcer: partialAuthz{allowObj: "ds:1:shop:public:orders"},
	}
	r, audit := newAuditedMetadata(t, h)
	w := getMetadata(t, r, "/datasources/1/tables?db=shop&schema=public")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（响应保持空清单）, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Errorf("响应应是空数组, body=%s", w.Body.String())
	}
	e := assertWebAudit(t, audit, "datasource.tables")
	assertFailureRecord(t, e, "no permission on this database")
	assertResult(t, e, "denied")
}

// TestMetadata_ListTables_EmptyLibraryStaysSuccess 是上一条的回归保护（不是变异哨兵）：
// 库里真的没有表时 granted 为 true，审计必须仍是成功记录（count: 0、无 result）。
func TestMetadata_ListTables_EmptyLibraryStaysSuccess(t *testing.T) {
	h := &MetadataHandler{
		Store: seedDS(),
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
			return &okAdapter{tables: nil}, nil
		}),
		// 整库授权 → 走 listAllTables，连库后真的返回空。
		Enforcer: partialAuthz{allowObj: "ds:1:shop:public:*"},
	}
	r, audit := newAuditedMetadata(t, h)
	if w := getMetadata(t, r, "/datasources/1/tables?db=shop&schema=public"); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	e := assertWebAudit(t, audit, "datasource.tables")
	if _, has := e.Detail["result"]; has {
		t.Errorf("真的 0 张表是成功记录，不应带 result，实际 %v", e.Detail["result"])
	}
	if _, has := e.Detail["error"]; has {
		t.Errorf("真的 0 张表不应带 error，实际 %v", e.Detail["error"])
	}
}

// TestMetadata_ListSchemas_TableLevelGrantIsDenied 钉住「表级授权不含库级权限」。
//
// 闸门扩到非 PG 之后，只授到 key 前缀级（ds:<id>:<db>:<前缀>）的用户会被 403：
// 请求对象是 ds:<id>:<db>:*，而 keyMatch 只在**模式串**含 * 时做前缀匹配。
// 这是与 PG 拉齐口径的有意后果（列 schema 清单是库级能力），不是回归；
// 但它必须有用例钉住，否则下一轮会被当成缺陷重提。
//
// 同时钉住 403 的 result=denied：这类用户「没有该库的库级权限」是准确表述，
// 不该被记成 failed，也不该漏掉（漏了就归成 success）。
func TestMetadata_ListSchemas_TableLevelGrantIsDenied(t *testing.T) {
	h := &MetadataHandler{
		Store: seedDS(),
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
			t.Error("被拒时不应建连")
			return &okAdapter{}, nil
		}),
		// 2 号数据源是 Redis（非 PG），db=0；策略只放行 key 前缀 user:*。
		Enforcer: partialAuthz{allowObj: "ds:2:0:user:*"},
	}
	r, audit := newAuditedMetadata(t, h)
	if w := getMetadata(t, r, "/datasources/2/schemas?db=0"); w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（表级授权不含库级权限）, body=%s", w.Code, w.Body.String())
	}
	e := assertWebAudit(t, audit, "datasource.schemas")
	assertFailureRecord(t, e, "no permission on this database")
	assertResult(t, e, "denied")
}

// TestMetadata_ListTables_RedisZeroGrantAuditsDenied 守住 Redis 的 /tables 零授权也留痕。
//
// Redis 没有表的概念，早退分支「有权限时刻意不写审计」（无暴露面）。但零授权
// 必须是例外：否则任意登录用户枚举 Redis 数据源的 /tables 是**零痕迹**的，
// 比「记成成功」更差。响应仍是 200 空清单（不构成类型探针）。
//
// 变异：把 Redis 早退里那段 `if !h.allowed(...)` 的审计删掉 → 本用例红。
func TestMetadata_ListTables_RedisZeroGrantAuditsDenied(t *testing.T) {
	h := &MetadataHandler{
		Store: seedDS(),
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
			t.Error("Redis 的 /tables 不应建连")
			return &okAdapter{}, nil
		}),
		Enforcer: denyAll{},
	}
	r, audit := newAuditedMetadata(t, h)
	if w := getMetadata(t, r, "/datasources/2/tables?db=0"); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	e := assertWebAudit(t, audit, "datasource.tables")
	assertFailureRecord(t, e, "no permission on this database")
	assertResult(t, e, "denied")
}

// TestMetadata_ListTables_WholeDBScopeIsNotDenied 守住「整库 scope 不被误判成零授权」。
//
// splitScope 把 `shop:*` / `shop:` 的 `*` 与空表清单都吃掉 → tables 为空。
// 这类 scope 是整库授权，只是 Casbin 策略还没生效（刷新窗口）才走到
// GrantScopes 分支。此时 granted 必须为 true，否则会把「持有整库授权、
// 策略延迟」记成 denied 假阳性（DBA 会以为有人在越权）。
//
// 变异：把 tablesFor 里 `granted = true`（append 之后那行）删掉 → 红。
func TestMetadata_ListTables_WholeDBScopeIsNotDenied(t *testing.T) {
	h := &MetadataHandler{
		Store: &grantStorer{memDatasources: seedDS(), scopes: []string{"shop:*"}},
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
			t.Error("策略未生效时走 GrantScopes 分支，不应连库")
			return &okAdapter{}, nil
		}),
		// 策略层对 shop 无权限（模拟刷新窗口），只有 grant_record 里有整库 scope。
		Enforcer: partialAuthz{allowObj: "ds:1:other:public:x"},
	}
	r, audit := newAuditedMetadata(t, h)
	if w := getMetadata(t, r, "/datasources/1/tables?db=shop&schema=public"); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	e := assertWebAudit(t, audit, "datasource.tables")
	if got := e.Detail["result"]; got != nil {
		t.Errorf("整库 scope（策略延迟）不该记成 denied/失败，实际 result=%v", got)
	}
	if _, has := e.Detail["error"]; has {
		t.Errorf("整库 scope 不该带 error，实际 %v", e.Detail["error"])
	}
}

// assertFailedRecord = assertFailureRecord + 钉死 result 为 "failed"。
func assertFailedRecord(t *testing.T, e querysvc.AuditEvent, want string) {
	t.Helper()
	assertFailureRecord(t, e, want)
	assertResult(t, e, "failed")
}

// TestMetadata_ListTables_WholeSourceScopeIsNotDenied 守住整源授权 scope `*` 不被记成 denied。
func TestMetadata_ListTables_WholeSourceScopeIsNotDenied(t *testing.T) {
	h := &MetadataHandler{
		Store: &grantStorer{memDatasources: seedDS(), scopes: []string{"*"}},
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
			t.Error("策略未生效时走 GrantScopes 分支，不应连库")
			return &okAdapter{}, nil
		}),
		Enforcer: partialAuthz{allowObj: "ds:1:other:public:x"},
	}
	r, audit := newAuditedMetadata(t, h)
	if w := getMetadata(t, r, "/datasources/1/tables?db=shop&schema=public"); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	e := assertWebAudit(t, audit, "datasource.tables")
	if got := e.Detail["result"]; got != nil {
		t.Errorf("整源授权 scope `*`（策略延迟）不该记成 denied/失败，实际 result=%v", got)
	}
}

// TestMetadata_ListTables_DirtyWildcardScopeStaysDenied 守住脏通配 scope 不被放行。
//
// 整源授权只认**整串** `*`。`*:*` / `*:shop` 是 NormalizeScope 拒绝、SyncGrants
// 不生成任何策略的脏数据（grant_store 注释确认是「显示得对、实际不生效」的存量）。
// 若按「splitScope 首段是 `*`」放行，零有效授权的枚举会从 denied 降级成 success，
// `*:shop` 还会把 "shop" 当成本库可见表名回出去。
//
// 变异：把 `sc == authz.ScopeAllDatabases` 放宽成 `sdb == "*"` → 本用例红。
func TestMetadata_ListTables_DirtyWildcardScopeStaysDenied(t *testing.T) {
	for _, sc := range []string{"*:*", "*:shop"} {
		t.Run(sc, func(t *testing.T) {
			h := &MetadataHandler{
				Store: &grantStorer{memDatasources: seedDS(), scopes: []string{sc}},
				Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
					t.Error("零有效授权时不应连库")
					return &okAdapter{}, nil
				}),
				Enforcer: partialAuthz{allowObj: "ds:1:other:public:x"},
			}
			r, audit := newAuditedMetadata(t, h)
			if w := getMetadata(t, r, "/datasources/1/tables?db=shop&schema=public"); w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
			}
			e := assertWebAudit(t, audit, "datasource.tables")
			assertFailureRecord(t, e, "no permission on this database")
			assertResult(t, e, "denied")
		})
	}
}

// TestMetadata_Schema_WholeSourceScopeNotDenied 守住 /schema 的整源授权不被假拒绝。
//
// 与 /tables 同一个 bug 的第二个实例，后果更严重：/tables 只是审计假阳性（响应仍是
// 200 空清单），/schema 是**用户可见的 403 假拒绝** —— Casbin 策略刷新窗口内整源
// 授权用户 wholeDB=false、grantedTables 返回空，回 403 + denied。
//
// 变异：把 Schema 里那段 `hasWholeSourceScope` 复查删掉 → 本用例红。
func TestMetadata_Schema_WholeSourceScopeNotDenied(t *testing.T) {
	h := &MetadataHandler{
		Store: &grantStorer{memDatasources: seedDS(), scopes: []string{"*"}},
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
			return &schemaReaderAdapter{
				okAdapter:    &okAdapter{},
				schemaTables: []adapter.TableColumns{{Table: "orders", Columns: []string{"id"}}},
			}, nil
		}),
		// 策略层对 shop 无权限（模拟刷新窗口），只有 grant_record 里有整源 scope。
		Enforcer: partialAuthz{allowObj: "ds:1:other:public:x"},
	}
	r, audit := newAuditedMetadata(t, h)
	if w := getMetadata(t, r, "/datasources/1/schema?db=shop&schema=public"); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（整源授权不该被假拒绝）, body=%s", w.Code, w.Body.String())
	}
	e := assertWebAudit(t, audit, "datasource.schema")
	if got := e.Detail["result"]; got != nil {
		t.Errorf("整源授权（策略延迟）不该记成 denied/失败，实际 result=%v", got)
	}
}

// TestMetadata_Schema_DirtyWildcardScopeStaysDenied 是 /schema 兜底的另一半：
// 脏通配 scope（`*:*` / `*:shop`，SyncGrants skipped、策略上完全不生效）必须仍回
// 403 + denied。hasWholeSourceScope 只认整串 `*`，所以这两个形态进不来。
//
// 与 TestMetadata_Schema_WholeSourceScopeNotDenied 构成双向：整源 + 策略窗口 → 200，
// 脏 scope → 403。少了任一半，「放宽」与「收紧」两个方向都无哨兵。
//
// 变异：把 hasWholeSourceScope 的 `sc == authz.ScopeAllDatabases` 放宽成
// `strings.HasPrefix(sc, "*")` → 本用例红。
func TestMetadata_Schema_DirtyWildcardScopeStaysDenied(t *testing.T) {
	for _, sc := range []string{"*:*", "*:shop"} {
		t.Run(sc, func(t *testing.T) {
			h := &MetadataHandler{
				Store: &grantStorer{memDatasources: seedDS(), scopes: []string{sc}},
				Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
					t.Error("零有效授权时不应连库")
					return &schemaReaderAdapter{okAdapter: &okAdapter{}}, nil
				}),
				Enforcer: partialAuthz{allowObj: "ds:1:other:public:x"},
			}
			r, audit := newAuditedMetadata(t, h)
			if w := getMetadata(t, r, "/datasources/1/schema?db=shop&schema=public"); w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403（脏通配 scope 不该被当成整源授权）, body=%s", w.Code, w.Body.String())
			}
			e := assertWebAudit(t, audit, "datasource.schema")
			assertFailureRecord(t, e, "no permission on this database")
			assertResult(t, e, "denied")
		})
	}
}
