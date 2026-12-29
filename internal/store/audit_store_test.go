package store

import (
	"context"
	"testing"
	"time"
)

// TestAuditStore_ListFiltersAndPaging 先插入若干审计记录，再按条件过滤分页。
//
// **audit_log 不清理——但不是「不能」**：迁移 0022 已经把防篡改触发器
// （audit_log_no_update / audit_log_immutable）移除，且明确要求不要再加回来。
// setupPool 仍然跳过这张表，理由是它是跨用例、跨运行共享的审计流水，
// 清掉会抹掉真实使用留下的行；平台本身也不提供任何删除审计的接口。
//
// 所以每个用例必须用足够独特的动作名 / 操作人做过滤，
// 不能断言「总条数等于几」——库里还有其他用例与真实使用留下的行。
// 这也是这张表唯一的写法，别为了「用例好写」去清它。
func TestAuditStore_ListFiltersAndPaging(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	// 用带纳秒的时间戳造一个只属于本次运行的动作名，避免与其他用例/真实数据串味。
	uniq := "test.audit_" + time.Now().Format("150405.000000000")
	actor := "audit-user-" + time.Now().Format("150405.000")

	for _, row := range []struct {
		action string
		object string
		detail string
	}{
		{uniq, "datasource:11", `{"ticket": "T-1", "db": "shop"}`},
		{uniq, "datasource:12", `{"ticket": "T-2", "db": "crm"}`},
		{uniq + ".other", "user:5", `{"note": "shop"}`},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
			 VALUES ($1, $2, $3, $4, $5::jsonb, '127.0.0.1', 'go-test')`,
			999, actor, row.action, row.object, row.detail); err != nil {
			t.Fatalf("insert audit: %v", err)
		}
	}

	// 按动作精确匹配：不应把 uniq.other 也带出来（这正是「前缀匹配会混类」那条）。
	items, total, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("want 2 rows, got total=%d len=%d", total, len(items))
	}
	// 顺序必须是最新在前（id 倒序）。
	if items[0].ID < items[1].ID {
		t.Fatalf("rows not ordered by id desc: %d, %d", items[0].ID, items[1].ID)
	}
	if items[0].Action != uniq || items[0].ActorName != actor {
		t.Fatalf("unexpected row: %+v", items[0])
	}

	// 分页：limit/offset 生效，但 total 仍是符合条件的总数。
	page, total, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("list page: %v", err)
	}
	if total != 2 || len(page) != 1 {
		t.Fatalf("paging broken: total=%d len=%d", total, len(page))
	}
	if page[0].ID != items[1].ID {
		t.Fatalf("offset not applied: got id %d, want %d", page[0].ID, items[1].ID)
	}

	// 关键字命中 detail（JSONB 文本）与 object 两处。
	byKeyword, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Keyword: "T-2"})
	if err != nil {
		t.Fatalf("list keyword: %v", err)
	}
	if len(byKeyword) != 1 || byKeyword[0].Object != "datasource:12" {
		t.Fatalf("keyword on detail failed: %+v", byKeyword)
	}
	byObject, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Keyword: "crm"})
	if err != nil {
		t.Fatalf("list keyword object: %v", err)
	}
	if len(byObject) != 1 {
		t.Fatalf("keyword on detail value failed: %+v", byObject)
	}

	// 对象前缀：datasource: 应同时命中 11 与 12，但不会命中 user:5。
	byPrefix, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Object: "datasource:"})
	if err != nil {
		t.Fatalf("list prefix: %v", err)
	}
	if len(byPrefix) != 2 {
		t.Fatalf("object prefix failed: %+v", byPrefix)
	}

	// 纯数字形式的操作人按 actor_id 匹配（页面上复制的是 id 也能查）。
	//
	// 再加一个动作条件把范围收到本用例：actor_id=999 是本文件自己约定的，
	// 但**不保证**别的用例没用过它——audit_log 不能清表，只用 id 过滤
	// 迟早会撞上别人的数据，断言 2 条就会莫名失败。
	byID, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: "999"})
	if err != nil {
		t.Fatalf("list by id: %v", err)
	}
	if len(byID) != 2 {
		t.Fatalf("actor id lookup failed: %+v", byID)
	}
}

// TestAuditStore_KeywordWildcardIsLiteral 守住「用户搜的 % 不是通配符」。
//
// 不转义时搜 "%" 会把整张表捞出来，用户看起来像「搜索没生效」，
// 而且很容易误以为筛选条件坏了。
func TestAuditStore_KeywordWildcardIsLiteral(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := "test.like_" + time.Now().Format("150405.000000000")
	actor := "audit-like-" + time.Now().Format("150405.000")
	for _, k := range []string{"axb", "a_b"} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
			 VALUES (998, $1, $2, 'system', jsonb_build_object('k', $3::text), '', '')`,
			actor, uniq, k); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	got, _, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Keyword: "a_b"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("underscore treated as wildcard: got %d rows", len(got))
	}
}

func TestAuditStore_ActionsDistinct(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := "test.actions_" + time.Now().Format("150405.000000000")
	if _, err := pool.Exec(ctx,
		`INSERT INTO audit_log (actor_id, actor_name, action, object, detail) VALUES (997, 'x', $1, 'system', '{}'::jsonb)`,
		uniq); err != nil {
		t.Fatalf("insert: %v", err)
	}

	actions, err := s.Actions(ctx)
	if err != nil {
		t.Fatalf("actions: %v", err)
	}
	found := false
	for _, a := range actions {
		if a == uniq {
			found = true
		}
	}
	if !found {
		t.Fatalf("action %q missing from %v", uniq, actions)
	}
}

// TestAuditStore_ObjectExactMatch 守住「按对象精确筛选」。
//
// 只做前缀匹配时输入 "datasource:1" 会把 datasource:14 一起捞出来，
// 而用户输入完整标识时他要的显然只有那一个。精确匹配走
// object_type/object_id 两列（迁移 0021），并保留 object = 原串 的兜底
// 让迁移前的历史记录也能被搜到。
func TestAuditStore_ObjectExactMatch(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := "test.obj_" + time.Now().Format("150405.000000000")
	actor := "audit-obj-" + time.Now().Format("150405.000")

	// 三条记录：同一数据源 1 与 14，外加一条只有原始 object 的历史形态
	ins := `INSERT INTO audit_log (actor_id, actor_name, action, object, object_type, object_id, detail, ip, user_agent)
	        VALUES (996, $1, $2, $3, $4, $5, '{}'::jsonb, '', '')`
	for _, row := range []struct {
		object  string
		oType   string
		oID     any
	}{
		{"datasource:1", "datasource", 1},
		{"datasource:14", "datasource", 14},
		// 模拟迁移前的旧记录：新列为空
		{"datasource:1", "", nil},
	} {
		if _, err := pool.Exec(ctx, ins, actor, uniq, row.object, row.oType, row.oID); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	// 精确 "datasource:1" 应命中 2 条（新形态 1 条 + 旧形态 1 条），
	// 且**不能**把 14 算进来。
	got, total, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Object: "datasource:1"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 2 || len(got) != 2 {
		t.Fatalf("want 2 rows for datasource:1, got total=%d len=%d (%+v)", total, len(got), got)
	}
	for _, r := range got {
		if r.Object == "datasource:14" {
			t.Fatalf("prefix leaked into exact match: %+v", r)
		}
	}

	// 精确 "datasource:14" 只应有 1 条
	_, total14, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Object: "datasource:14"})
	if err != nil {
		t.Fatalf("list 14: %v", err)
	}
	if total14 != 1 {
		t.Fatalf("want 1 row for datasource:14, got %d", total14)
	}

	// 只给类型（"datasource:"）时仍是前缀匹配，三条全中
	_, totalAll, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Object: "datasource:"})
	if err != nil {
		t.Fatalf("list prefix: %v", err)
	}
	if totalAll != 3 {
		t.Fatalf("want 3 rows for datasource: prefix, got %d", totalAll)
	}
}

// TestAuditStore_ObjectByName 守住「按名字查对象」。
//
// 用户知道的是数据源叫什么（「订单库」），不是它编到几号。只支持
// "datasource:14" 的写法等于要求使用者先自己去查一遍 id。
//
// 三条路径都要能命中，否则「按名字搜」会时灵时不灵：
//   subject  —— 写入时的名字快照（迁移 0021 之后）
//   detail   —— 历史记录 subject 为空，名字只在 detail 里
//   object   —— 原串前缀（输入 "datasource" 这种不带冒号的类型名时）
func TestAuditStore_ObjectByName(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := "test.objname_" + time.Now().Format("150405.000000000")
	actor := "audit-objname-" + time.Now().Format("150405.000")
	name := "订单库" + time.Now().Format("150405")

	// 1) 新形态：subject 有名字快照
	if _, err := pool.Exec(ctx,
		`INSERT INTO audit_log (actor_id, actor_name, action, object, object_type, object_id, subject, detail, ip, user_agent)
		 VALUES (995, $1, $2, 'datasource:21', 'datasource', 21, $3, '{}'::jsonb, '', '')`,
		actor, uniq, name); err != nil {
		t.Fatalf("insert subject row: %v", err)
	}
	// 2) 历史形态：subject 为空，名字只在 detail 里
	if _, err := pool.Exec(ctx,
		`INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
		 VALUES (995, $1, $2, 'datasource:22', jsonb_build_object('name', $3::text), '', '')`,
		actor, uniq, name); err != nil {
		t.Fatalf("insert detail row: %v", err)
	}
	// 3) 不相干的记录，不能被名字匹配带出来
	if _, err := pool.Exec(ctx,
		`INSERT INTO audit_log (actor_id, actor_name, action, object, subject, detail, ip, user_agent)
		 VALUES (995, $1, $2, 'datasource:23', '别的库', '{}'::jsonb, '', '')`,
		actor, uniq); err != nil {
		t.Fatalf("insert other row: %v", err)
	}

	got, total, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Object: name})
	if err != nil {
		t.Fatalf("list by name: %v", err)
	}
	if total != 2 || len(got) != 2 {
		t.Fatalf("want 2 rows by name, got total=%d len=%d (%+v)", total, len(got), got)
	}
	for _, r := range got {
		if r.Object == "datasource:23" {
			t.Fatalf("name search leaked an unrelated row: %+v", r)
		}
	}

	// 名字里的 % 必须是字面量，不能变成通配（同 Keyword 的口径）。
	if _, n, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, Object: "%"}); err != nil {
		t.Fatalf("list by percent: %v", err)
	} else if n != 0 {
		t.Fatalf("percent treated as wildcard: got %d rows", n)
	}
}

// TestAuditStore_SourceAndResult 覆盖来源入口与结果维度两个筛选。
//
// result 的判定是**动作名后缀**（_failed / _denied），外加 detail.result
// （见 TestAuditStore_ResultFromDetail：有一批 action 成功与失败共用一个不带
// 后缀的动作名，action 是检索主键不能改）。三条断言分别守住
// 「成功不把失败算进来」「失败不把被拒算进来」「被拒只挑 denied」。
func TestAuditStore_SourceAndResult(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := "test.res_" + time.Now().Format("150405.000000000")
	actor := "audit-res-" + time.Now().Format("150405.000")

	ins := `INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
	        VALUES (994, $1, $2, 'system', jsonb_build_object('source', $3::text), '', '')`
	for _, row := range []struct {
		action string
		source string
	}{
		{uniq + "_ok", "web"},
		{uniq + "_failed", "web"},
		{uniq + "_denied", "mcp"},
	} {
		if _, err := pool.Exec(ctx, ins, actor, row.action, row.source); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	// 用 Actor 把范围收进本用例（audit_log 不能清表，动作名带纳秒只是更保险）。
	bySource, n, err := s.List(ctx, AuditFilter{Actor: actor, Source: "web"})
	if err != nil {
		t.Fatalf("list source: %v", err)
	}
	if n != 2 || len(bySource) != 2 {
		t.Fatalf("source=web: want 2, got total=%d len=%d", n, len(bySource))
	}
	byMCP, n, err := s.List(ctx, AuditFilter{Actor: actor, Source: "mcp"})
	if err != nil {
		t.Fatalf("list source mcp: %v", err)
	}
	if n != 1 || len(byMCP) != 1 || byMCP[0].Action != uniq+"_denied" {
		t.Fatalf("source=mcp should be the denied row only: %+v", byMCP)
	}

	byDenied, n, err := s.List(ctx, AuditFilter{Actor: actor, Result: "denied"})
	if err != nil {
		t.Fatalf("list denied: %v", err)
	}
	if n != 1 || byDenied[0].Action != uniq+"_denied" {
		t.Fatalf("result=denied: %+v", byDenied)
	}
	byFailed, n, err := s.List(ctx, AuditFilter{Actor: actor, Result: "failed"})
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if n != 1 || byFailed[0].Action != uniq+"_failed" {
		t.Fatalf("result=failed: %+v", byFailed)
	}
	byOK, n, err := s.List(ctx, AuditFilter{Actor: actor, Result: "success"})
	if err != nil {
		t.Fatalf("list success: %v", err)
	}
	if n != 1 || byOK[0].Action != uniq+"_ok" {
		t.Fatalf("result=success: %+v", byOK)
	}
}

// TestAuditStore_IPPrefix 守住 IP 筛选按前缀匹配。
//
// 排查「某台机器做过什么」时，用户手里往往只有 10.0.0. 这样的前缀。
// 同时必须验证它是**独立列**匹配：把 IP 塞进 Keyword 会连 detail 里
// 出现同一串数字的记录一起捞出来。
func TestAuditStore_IPPrefix(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := "test.ip_" + time.Now().Format("150405.000000000")
	actor := "audit-ip-" + time.Now().Format("150405.000")

	ins := `INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
	        VALUES (993, $1, $2, 'system', $3::jsonb, $4, '')`
	for _, row := range []struct {
		detail string
		ip     string
	}{
		{`{"note":"10.0.0.5"}`, "192.168.1.5"}, // IP 只在 detail 里出现，不该被 IP 条件命中
		{`{}`, "10.0.0.5"},
		{`{}`, "10.0.1.9"},
	} {
		if _, err := pool.Exec(ctx, ins, actor, uniq, row.detail, row.ip); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	got, n, err := s.List(ctx, AuditFilter{Action: uniq, Actor: actor, IP: "10.0.0."})
	if err != nil {
		t.Fatalf("list by ip: %v", err)
	}
	if n != 1 || len(got) != 1 || got[0].IP != "10.0.0.5" {
		t.Fatalf("ip prefix: want only 10.0.0.5, got total=%d %+v", n, got)
	}
}

// TestAuditStore_ResultFromDetail 守住「不带后缀的 action 靠 detail.result 分档」。
//
// 为什么需要：元数据四件套（datasource.databases / schemas / tables / columns /
// schema）成功与失败/拒绝**共用一个 action**，action 是审计检索的主键不能改。
// 只按后缀判的话，审计页选「失败」/「被拒绝」筛不出它们的任何失败与越权拒绝，
// 选「成功」反而把它们当成功返回——DBA 用「只看被拒绝的」排查越权会得到空结果。
//
// 历史记录没有 result 键，必须继续按后缀判（COALESCE 兜住），否则旧记录会被
// 全部踢出「成功」。
//
// 变异：把 audit_store.go 里三处 detail->>'result' 判据去掉 / 去掉 COALESCE → 红。
func TestAuditStore_ResultFromDetail(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewAuditStore(pool)

	uniq := "test.detailres_" + time.Now().Format("150405.000000000")
	actor := "audit-detailres-" + time.Now().Format("150405.000")

	ins := `INSERT INTO audit_log (actor_id, actor_name, action, object, detail, ip, user_agent)
	        VALUES (993, $1, $2, 'system', $3::jsonb, '', '')`
	// 同一个 action 名，四种 detail：成功 / 历史形态成功 / failed / denied。
	for _, detail := range []string{
		`{"source":"web","count":3}`,
		`{"source":"web","database":"shop"}`,
		`{"source":"web","error":"boom","result":"failed"}`,
		`{"source":"web","error":"no permission","result":"denied"}`,
		// 未知取值：按 success 归（NOT IN 语义）。把判据改成 `= ''`（只认
		// 「无 result 键」为成功）会让这一行掉出 success → 本用例红。
		`{"source":"web","result":"weird"}`,
	} {
		if _, err := pool.Exec(ctx, ins, actor, uniq, detail); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	// 后缀与 detail.result 是 **OR**：这条 action 带 _denied、detail.result 写 failed，
	// 两侧都会命中——两条判据任一为真即归入该维度。把它放进夹具是为了让
	// 「去掉任一条判据」都改变条数：去掉 detail 判据 → denied/failed 各少 1；
	// 去掉后缀判据 → 同样各少 1。两条判据缺一不可。
	if _, err := pool.Exec(ctx, ins, actor, uniq+"_denied",
		`{"source":"web","error":"boom","result":"failed"}`); err != nil {
		t.Fatalf("insert suffix row: %v", err)
	}
	// 纯后缀行（不带 detail.result）：没有它的话，把 failed 分支的
	// `a.action LIKE '%\_failed'` 删掉，本用例仍绿（其余两行都靠 detail.result 命中），
	// 「两条判据缺一不可」就成了假声明。
	if _, err := pool.Exec(ctx, ins, actor, uniq+"_failed",
		`{"source":"web","error":"boom"}`); err != nil {
		t.Fatalf("insert suffix-failed row: %v", err)
	}

	byDenied, n, err := s.List(ctx, AuditFilter{Actor: actor, Result: "denied"})
	if err != nil {
		t.Fatalf("list denied: %v", err)
	}
	if n != 2 || len(byDenied) != 2 {
		t.Fatalf("result=denied: want 2（detail.result=denied + action 后缀 _denied）, got total=%d len=%d: %+v",
			n, len(byDenied), byDenied)
	}

	byFailed, n, err := s.List(ctx, AuditFilter{Actor: actor, Result: "failed"})
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if n != 3 || len(byFailed) != 3 {
		t.Fatalf("result=failed: want 3（detail.result=failed 两条 + 纯后缀 _failed 一条）, got total=%d: %+v", n, byFailed)
	}

	byOK, n, err := s.List(ctx, AuditFilter{Actor: actor, Result: "success"})
	if err != nil {
		t.Fatalf("list success: %v", err)
	}
	// 三条成功形态：当前成功（不写 result）、无 result 键的历史形态、未知取值。
	// 少了前两条说明 COALESCE 没兜住历史记录；少了第三条说明判据被改成了 `= ''`。
	if n != 3 || len(byOK) != 3 {
		t.Fatalf("result=success: want 3（当前成功 + 历史形态 + 未知取值）, got total=%d: %+v", n, byOK)
	}
}
