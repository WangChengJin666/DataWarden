package audit

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/db"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/testutil"
)

func setupPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	testutil.SkipIfShort(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestLogger_RecordsEvent(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()

	logger := NewLogger(pool)
	actorID := time.Now().UnixNano() // 唯一标识，避免与其他测试数据混在一起

	err := logger.Record(ctx, querysvc.AuditEvent{
		ActorID:   actorID,
		ActorName: "alice",
		Action:    "query.execute",
		Object:    "datasource:7",
		Detail:    map[string]any{"sql": "SELECT 1", "row_count": 1},
		IP:        "10.0.0.1",
		UserAgent: "test-agent",
		At:        time.Now(),
	})
	if err != nil {
		t.Fatalf("record: %v", err)
	}

	var (
		actorName string
		action    string
		detail    []byte
	)
	err = pool.QueryRow(ctx,
		`SELECT actor_name, action, detail FROM audit_log
		 WHERE actor_id = $1 ORDER BY id DESC LIMIT 1`, actorID,
	).Scan(&actorName, &action, &detail)
	if err != nil {
		t.Fatalf("query back: %v", err)
	}
	if actorName != "alice" {
		t.Errorf("actor_name = %q", actorName)
	}
	if action != "query.execute" {
		t.Errorf("action = %q", action)
	}

	var parsed map[string]any
	if err := json.Unmarshal(detail, &parsed); err != nil {
		t.Fatalf("detail is not valid json: %v", err)
	}
	if parsed["sql"] != "SELECT 1" {
		t.Errorf("detail.sql = %v", parsed["sql"])
	}
	if parsed["row_count"] != float64(1) {
		t.Errorf("detail.row_count = %v", parsed["row_count"])
	}
}

func TestLogger_HandlesNilDetail(t *testing.T) {
	pool := setupPool(t)
	logger := NewLogger(pool)

	err := logger.Record(context.Background(), querysvc.AuditEvent{
		ActorID: time.Now().UnixNano(),
		Action:  "test.nil_detail",
		Detail:  nil,
		At:      time.Now(),
	})
	if err != nil {
		t.Fatalf("nil detail should not error: %v", err)
	}
}

// TestLogger_NoImmutabilityTrigger 断言 audit_log 上**没有**防篡改触发器。
//
// 这条用例是「反向」的：早期的 TestLogger_AuditLogIsImmutable 断言
// UPDATE/DELETE 会被触发器拦住，而迁移 0022 明确移除了那个触发器
// （TRUNCATE 本来就不受行级触发器约束，真正的边界在库账号权限上）。
//
// 保留这条断言的理由：**防止有人好心地把它加回来**。加了之后
// 「清理测试数据」会立刻报 append-only，而改回来的人往往不知道
// 0001_init.sql 每次启动都会重跑——排查成本很高，不如在这里直接挡住。
func TestLogger_NoImmutabilityTrigger(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()

	var trigCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_trigger WHERE tgrelid = 'audit_log'::regclass AND NOT tgisinternal`,
	).Scan(&trigCount); err != nil {
		t.Fatalf("count triggers: %v", err)
	}
	if trigCount != 0 {
		t.Fatalf("audit_log 上不应有自定义触发器（迁移 0022 已移除），实际有 %d 个", trigCount)
	}

	var fnCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_proc WHERE proname = 'audit_log_immutable'`,
	).Scan(&fnCount); err != nil {
		t.Fatalf("count function: %v", err)
	}
	if fnCount != 0 {
		t.Fatalf("audit_log_immutable 函数应已删除，实际还有 %d 个", fnCount)
	}

	// UPDATE / DELETE 现在应当可以直接执行。用独立的动作名定位本用例的行，
	// 不依赖 ID 范围——库里可能有其他并发写入。
	marker := "test.no_trigger_" + time.Now().Format("150405.000000000")
	if err := NewLogger(pool).Record(ctx, querysvc.AuditEvent{
		ActorID: 1, Action: marker, Object: "system", At: time.Now(),
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE audit_log SET action = $1 WHERE action = $2`, marker+".updated", marker); err != nil {
		t.Fatalf("UPDATE 应可执行（触发器已移除）: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM audit_log WHERE action LIKE $1`, marker+"%"); err != nil {
		t.Fatalf("DELETE 应可执行（触发器已移除）: %v", err)
	}
}

// TestBuildSummary 覆盖摘要生成的三个关键约定：
//
//  1. 认不出 action 时返回空串（前端会回退到「取前两个字段」），
//     **不能**返回半截文本——半截摘要比没有更误导；
//  2. 缺字段的段落必须整段消失，不能留下「· 」或「库 」这种残渣，
//     失败记录天然缺 row_count / elapsed_ms，这是常态不是异常；
//  3. 写在这些测试里的期望文案必须与 web/src/pages/AuditLogPage.tsx
//     的 actionMeta.summary 一致，两边漂移会表现为「同一行两处显示不一样」。
func TestBuildSummary(t *testing.T) {
	cases := []struct {
		action string
		detail map[string]any
		want   string
	}{
		{
			// 工单执行的完整形态：序号写成「第 N 条」，影响行数带单位
			"change.execute",
			map[string]any{"ticket_id": int64(42), "seq": int64(1), "database": "shop", "affected_rows": int64(3), "elapsed_ms": int64(41)},
			"工单 #42 · 库 shop · 第 1 条 · 影响 3 行 · 耗时 41 ms",
		},
		{
			// 流转：源单与新单两个号都要在。只写 ticket_id 会让人读成
			// 「源单被提交了一次」，而这条记录说的是「源单被复制成了另一张单」。
			// 两个号的 `#` 都得手写：它们嵌在句子里，走不到 partLabels 的前缀逻辑。
			"change.promote",
			map[string]any{"ticket_id": int64(12), "target_ticket_id": int64(24), "database": "shop"},
			"源单 #12 → 新单 #24 · 库 shop",
		},
		{
			// 撞车残留必须换一句话说。
			//
			// 这条新单**不是本次流转的产物**：另一路已经把源单流转走了，
			// 这一张是那次操作建出来的、又撤不掉的重复单。
			// 写成「源单 #12 → 新单 #24」会被读成「流转成功了」，
			// 而 detail 里明明是 promotion_recorded=false + duplicate_of_promotion=true。
			//
			// **这条同时锁住两个变体的优先级**：撞车记录一定带着
			// promotion_recorded=false（记录没写进去才撞的车），所以
			// 「写记录失败」那条变体绝不能排在它前面——否则撞车单会显示成
			// 「流转记录未写入」，读起来像「本次流转建了单但没记账」，
			// 而事实是「这张单是别人那次操作留下的、撤不掉」。
			"change.promote",
			map[string]any{"ticket_id": int64(12), "target_ticket_id": int64(24), "database": "shop",
				"promotion_recorded": false, "duplicate_of_promotion": true, "warning": "某段很长的话"},
			"源单 #12 → 重复单 #24（撤除未果） · 库 shop",
		},
		{
			// 写流转记录失败（非撞车）：新单**建出来了**，但「源单已流转到它」
			// 这层关系没落库。主模板读起来是「流转成功了」，而列表只认
			// summary（前端 rowSummary 优先用 r.summary）——详情里那条
			// warning 没人看得见。摘要必须自己带上失败痕迹。
			//
			// 没有这条用例时，删掉 summaryVariant 里那个分支，
			// ./internal/audit/ 与 ./internal/httpapi/ 全绿（第 13 轮复核实测）。
			"change.promote",
			map[string]any{"ticket_id": int64(12), "target_ticket_id": int64(24), "database": "shop",
				"promotion_recorded": false, "warning": "流转记录没有写入"},
			"源单 #12 → 新单 #24 · 库 shop · 流转记录未写入",
		},
		{
			// 被拒的流转尝试。
			//
			// 这条模板**必须有**：BuildSummary 查不到模板就返回空串，
			// 空串被 Record 原样写进 audit_log.summary，而前端 rowSummary
			// 优先用 r.summary——于是前端的 actionMeta 摘要与
			// detailLabels.reason 全都用不上，「为什么被拒」在列表和详情里
			// 一起消失。没有这条用例，漏加模板不会有任何测试报错。
			"change.promote_denied",
			map[string]any{"ticket_id": int64(12), "source_ticket_id": int64(12),
				"target_datasource_id": int64(3), "reason": "这张工单有未成功的语句"},
			"工单 #12 · 这张工单有未成功的语句",
		},
		{
			// 历史记录：只有 source_ticket_id，没有 target_ticket_id，
			// 那时 ticket_id 记的是**新单**。主模板缺 target_ticket_id
			// 会把整段丢掉，摘要只剩「库 shop」，看着像记录坏了。
			"change.promote",
			map[string]any{"ticket_id": int64(24), "source_ticket_id": int64(12), "database": "shop"},
			"源单 #12 → 新单 #24 · 库 shop",
		},
		{
			// 失败的执行没有 affected_rows / elapsed_ms：中间两段必须消失，
			// 不能拼出「影响  行 · 耗时  ms」
			"change.failed",
			map[string]any{"ticket_id": int64(42), "seq": int64(2), "database": "crm", "error": "duplicate key"},
			"工单 #42 · 库 crm · 第 2 条",
		},
		{
			// 布尔字段按语义化，不能是「是 / 否」
			"grant.approve",
			map[string]any{"request_id": int64(7), "user_id": int64(5), "days": int64(7), "can_export": true},
			"申请单 #7 · 批给 用户 #5 · 有效期 7 天 · 允许导出",
		},
		{
			"grant.approve",
			map[string]any{"request_id": int64(8), "user_id": int64(11), "days": int64(30), "can_export": false},
			"申请单 #8 · 批给 用户 #11 · 有效期 30 天 · 不可导出",
		},
		{
			// bytes 必须换成 KB/MB：detail 里是字节数，直接显示没人看得懂
			"export.sql",
			map[string]any{"database": "shop", "row_count": int64(12000), "bytes": int64(2334100)},
			"库 shop · 导出 12000 行 · 2.2 MB",
		},
		{
			// Redis 的 row_count 是「key 个数」，单位必须与前端 REVERSED_UNITS
			// 逐字一致——两端漂移会让同一条记录在「新记录（后端落 summary）」
			// 与「历史记录（前端重算）」两条路径上读成两句话。
			//
			// key / pattern 是带字面量的非独占段：独占段会查 partLabels（后端）
			// 与 summaryPrefix→detailLabels（前端）两张不同的表，必然漂移。
			"redis.execute",
			map[string]any{"db": int64(2), "key": "user:1", "row_count": int64(1)},
			"db 2 · key user:1 · 返回 1 个 key",
		},
		{
			// pattern-only：key 为空串，那一段必须整段消失，**不能**留下
			// 「key  · 」这种残渣，也不能把 pattern 一起丢掉。
			// 变异：把模板里 {pattern} 那段删掉 → 红。
			"redis.execute",
			map[string]any{"db": int64(2), "pattern": "user:*", "row_count": int64(5)},
			"db 2 · pattern user:* · 返回 5 个 key",
		},
		{
			// 失败 / 被拒两条模板此前**没有任何用例**：把 {db} 误改成 {database}
			// 只有 execute 会红，另两条静默失效。
			"redis.failed",
			map[string]any{"db": int64(2), "key": "user:1", "error": "connection reset"},
			"db 2 · key user:1",
		},
		{
			"redis.failed",
			map[string]any{"db": int64(2), "pattern": "user:*", "error": "pattern too broad"},
			"db 2 · pattern user:*",
		},
		{
			// db 错配：鉴权按 db 2 判、工厂实际连上 db 9。这一分支**没有执行
			// 任何查询**，摘要必须能看出「实际连上了哪个未授权的库」，
			// 否则读起来像「db 2 被查了」。
			// 变异：把模板里的 `· 实际连上 {target_db}` 段删掉 → 红。
			"redis.failed",
			map[string]any{"db": int64(2), "target_db": int64(9), "key": "user:1", "error": "redis target db mismatch"},
			"db 2 · key user:1 · 实际连上 9",
		},
		{
			"redis.denied",
			map[string]any{"db": int64(2), "key": "user:1"},
			"db 2 · key user:1 · 无权限",
		},
		{
			// 越权尝试最该留痕的就是「他试图查哪个模式」，pattern-only 的
			// denied 摘要在补 pattern 之前只剩「db 2 · 无权限」。
			"redis.denied",
			map[string]any{"db": int64(2), "pattern": "user:*"},
			"db 2 · pattern user:* · 无权限",
		},
		{
			// password_reset 为 false 表示「这次没动密码」，是噪音不是信息
			"datasource.update",
			map[string]any{"name": "订单库", "password_reset": false},
			"「订单库」",
		},
		{
			"datasource.update",
			map[string]any{"name": "订单库", "password_reset": true},
			"「订单库」 · 同时重置了登录密码",
		},
		{
			// 账号类 detail 里只有 user_id（没有 username），要靠别名渲染
			"user.status",
			map[string]any{"user_id": int64(1), "status": "disabled"},
			"用户 #1 · 停用",
		},
		{
			"notify.send",
			map[string]any{"event": "change.rolled_back", "ok": true},
			"事件 change.rolled_back · 发送成功",
		},
		{
			// 定时执行开始：这张单没人点，摘要要说清是哪张单、哪个库。
			// 回归保护：模板被删掉时 BuildSummary 返回空串，列表那一行显示成「—」。
			"change.schedule_fired",
			map[string]any{"ticket_id": int64(31), "database": "shop"},
			"工单 #31 · 库 shop",
		},
		{
			// 漏跑：必须出现「计划时间已过」，否则读起来跟正常触发一样。
			// 变异哨兵：删掉「· 计划时间已过」那一段，本用例红。
			"change.schedule_missed",
			map[string]any{"ticket_id": int64(32), "database": "shop"},
			"工单 #32 · 库 shop · 计划时间已过",
		},
		{
			// 未登记的 action：返回空串，交给前端回退。
			// 若这里改成返回 detail 的 JSON，前端会显示一坨原始结构。
			"some.future.action",
			map[string]any{"x": 1},
			"",
		},
		{
			// detail 为空也不能 panic（早期有 handler 传 nil）
			"change.submit",
			nil,
			"",
		},
	}
	for _, c := range cases {
		if got := BuildSummary(c.action, c.detail); got != c.want {
			t.Errorf("%s: want %q, got %q", c.action, c.want, got)
		}
	}
}

// TestSplitObject 守住 Object 的拆解规则。
//
// 拆错了会影响「按对象精确筛选」：把 datasource:14 拆成类型空、编号 0，
// 页面上点「这个数据源」就什么也查不到。
func TestSplitObject(t *testing.T) {
	cases := []struct {
		in       querysvc.AuditEvent
		wantKind string
		wantID   int64
	}{
		{querysvc.AuditEvent{Object: "datasource:14"}, "datasource", 14},
		{querysvc.AuditEvent{Object: "user:7"}, "user", 7},
		{querysvc.AuditEvent{Object: "system"}, "system", 0},
		{querysvc.AuditEvent{Object: ""}, "system", 0},
		// 畸形值不 panic，且不臆造编号
		{querysvc.AuditEvent{Object: "datasource"}, "", 0},
		{querysvc.AuditEvent{Object: "datasource:abc"}, "datasource", 0},
		// 显式给出的 ObjectType 优先：工单类审计的 object 仍是数据源
		{querysvc.AuditEvent{Object: "datasource:13", ObjectType: "ticket", ObjectID: 42}, "ticket", 42},
	}
	for _, c := range cases {
		kind, id := splitObject(c.in)
		if kind != c.wantKind || id != c.wantID {
			t.Errorf("%q: want (%s,%d), got (%s,%d)", c.in.Object, c.wantKind, c.wantID, kind, id)
		}
	}
}

// TestDingTalkTemplates_HaveNoSoloSegment 守住钉钉的三条模板里没有 solo 段。
//
// solo 段（整段就是一个 {key}）在两边的渲染路径不同：后端查 partLabels 补前缀，
// 前端查 summaryPrefix 再回落 detailLabels。两张表只要有一处不一致，同一条记录
// 就会在列表与详情里读成两句话，而审计从不报错——这类漂移只能靠这条断言挡住。
//
// 变异哨兵：把任一模板改回 solo 形态（如 "手动同步失败 · {reason}"），这条会红。
func TestDingTalkTemplates_HaveNoSoloSegment(t *testing.T) {
	for _, action := range []string{
		"dingtalk.config", "dingtalk.sync", "dingtalk.sync_failed", "dingtalk.baseline_reset",
	} {
		tpl, ok := summaryTemplates[action]
		if !ok {
			t.Fatalf("%s 缺少模板：BuildSummary 查不到会返回空串，列表里这一行会显示成「—」", action)
		}
		for _, part := range summarySep.Split(tpl, -1) {
			if key, solo := singlePlaceholder(part); solo {
				t.Fatalf("%s 的模板段 %q 是 solo 占位符（key=%s），前后端补前缀的表不同，必然漂移", action, part, key)
			}
		}
	}
}

// TestRedisTemplates_HaveNoSoloSegment 守住 redis 查询三条模板里没有 solo 段。
//
// 与 TestDingTalkTemplates_HaveNoSoloSegment 同一个道理：solo 段（整段就是一个
// {key}）在两边的渲染路径不同——后端查 partLabels（没有 key / pattern → 裸值），
// 前端查 summaryPrefix（也没有）再回落 detailLabels（有 key:'键名' /
// pattern:'匹配模式'）→ 带字段名前缀。同一条记录在「新记录」与「历史记录」两条
// 路径上会读成两句话，而审计从不报错。
//
// 变异哨兵：把任一条改回 `· {key}` 或 `· {pattern}` 形态，这条会红。
func TestRedisTemplates_HaveNoSoloSegment(t *testing.T) {
	for _, action := range []string{
		"redis.execute", "redis.failed", "redis.denied",
		// change_preview 三条没有 pattern 形态，但 {key} 同样不能是独占段。
		"redis.change_preview", "redis.change_preview_denied", "redis.change_preview_failed",
	} {
		tpl, ok := summaryTemplates[action]
		if !ok {
			t.Fatalf("%s 缺少模板：BuildSummary 查不到会返回空串，列表里这一行会显示成「—」", action)
		}
		for _, part := range summarySep.Split(tpl, -1) {
			if key, solo := singlePlaceholder(part); solo {
				t.Fatalf("%s 的模板段 %q 是 solo 占位符（key=%s），前后端补前缀的表不同，必然漂移", action, part, key)
			}
		}
	}
}

// TestRedisTemplates_CoverPattern 守住三条模板都带 {pattern} 段。
//
// pattern 是 Redis 查询唯一的条件表达式（Redis 没有语句，条件就是 key 或匹配
// 模式）。模板只认 {key} 时，pattern-only 记录的摘要会把「查了什么」整段丢掉，
// 与「审计列表看不出查了什么条件」是同一个病。补这一条是因为 AI 客户端查 Redis
// 绝大多数走 SCAN pattern 而不是精确 key。
//
// 变异哨兵：把任一条模板里的 `· pattern {pattern}` 段删掉，这条会红。
func TestRedisTemplates_CoverPattern(t *testing.T) {
	for _, action := range []string{"redis.execute", "redis.failed", "redis.denied"} {
		tpl := summaryTemplates[action]
		if !strings.Contains(tpl, "{pattern}") {
			t.Errorf("%s 的模板 %q 不含 {pattern}：pattern-only 的记录会丢掉查询条件", action, tpl)
		}
		if !strings.Contains(tpl, "{key}") {
			t.Errorf("%s 的模板 %q 不含 {key}", action, tpl)
		}
		// key 与 pattern 必须**各占一段**：塞进同一段（`{key}{pattern}`）会让
		// 任一方为空时整段连同另一个一起被 fillPart 丢弃——key 查询与
		// pattern 查询都会整段消失。**必须按段断言**，只查整串里有没有
		// 占位符发现不了这种写法。
		var keySeg, patternSeg bool
		for _, part := range summarySep.Split(tpl, -1) {
			switch {
			case strings.Contains(part, "{key}"):
				keySeg = true
				if strings.Contains(part, "{pattern}") {
					t.Errorf("%s 的模板段 %q 把 {key} 与 {pattern} 放在同一段：任一方为空时整段一起被丢弃", action, part)
				}
			case strings.Contains(part, "{pattern}"):
				patternSeg = true
			}
		}
		if !keySeg {
			t.Errorf("%s 的模板 %q 里 {key} 不在独立的一段中", action, tpl)
		}
		if !patternSeg {
			t.Errorf("%s 的模板 %q 里 {pattern} 不在独立的一段中", action, tpl)
		}
	}
}

// TestBuildSummary_DingTalk 钉住三条钉钉摘要的最终文案。
//
// 与 web/src/pages/AuditLogPage.tsx 的 actionMeta.summary 逐字对应：
// 任何一边改了措辞而另一边没跟，这条会红。
func TestBuildSummary_DingTalk(t *testing.T) {
	cases := []struct {
		action string
		detail map[string]any
		want   string
	}{
		{"dingtalk.config", map[string]any{
			"enabled": true, "has_app_key": true, "has_app_secret": false,
		}, "启用 已启用 · AppKey 已配置 · AppSecret 未配置"},
		{"dingtalk.sync", map[string]any{"disabled": 0}, "手动同步 · 停用 0"},
		{"dingtalk.sync_failed", map[string]any{"reason": "钉钉服务暂时不可用"},
			"手动同步失败 · 原因 钉钉服务暂时不可用"},
		{"dingtalk.baseline_reset", map[string]any{"previous_count": 120},
			"重置同步基线 · 原在职 120"},
	}
	for _, c := range cases {
		if got := BuildSummary(c.action, c.detail); got != c.want {
			t.Errorf("%s: want %q, got %q", c.action, c.want, got)
		}
	}
}

// TestBuildSummary_MetadataFailedVariant 钉住元数据四件套的失败变体。
//
// 元数据成功与失败共用一个 action（action 是审计检索的主键，换名等于让同一个
// 动作出现在两个检索词下），而失败分支的 detail 只有 error、没有 count。
// 主模板的「共 {count}」段会被 fillPart 整段丢掉，摘要退化成「库 shop」——
// **读起来像成功**。变体必须自己带上失败痕迹。
//
// 与 web/src/pages/AuditLogPage.tsx 的 summaryVariantOf 逐字对应。
//
// 变异：把 metadataFailedVariant 里的 `return prefix + "拉取失败", true`
// 改成 `return "", false` → 失败用例红（退化成主模板）。
func TestBuildSummary_MetadataFailedVariant(t *testing.T) {
	cases := []struct {
		name   string
		action string
		detail map[string]any
		want   string
	}{
		{
			name: "databases 失败", action: "datasource.databases",
			detail: map[string]any{"error": "connection refused"},
			want:   "拉取失败",
		},
		{
			name: "schemas 失败", action: "datasource.schemas",
			detail: map[string]any{"database": "shop", "error": "connection refused"},
			want:   "库 shop · 拉取失败",
		},
		{
			name: "tables 失败", action: "datasource.tables",
			detail: map[string]any{"database": "shop", "schema": "", "error": "connection refused"},
			want:   "库 shop · 拉取失败",
		},
		{
			name: "columns 失败", action: "datasource.columns",
			detail: map[string]any{"database": "shop", "schema": "", "table": "orders", "error": "connection refused"},
			want:   "库 shop · 表 orders · 拉取失败",
		},
		{
			name: "schema 失败", action: "datasource.schema",
			detail: map[string]any{"database": "shop", "error": "no permission on this database"},
			want:   "库 shop · 拉取失败",
		},
	}
	for _, c := range cases {
		if got := BuildSummary(c.action, c.detail); got != c.want {
			t.Errorf("%s: want %q, got %q", c.name, c.want, got)
		}
	}
}

// TestBuildSummary_MetadataSuccessUsesMainTemplate 守住成功记录仍走主模板。
//
// 与失败变体配对：没有这条的话，把 metadataFailedVariant 改成「无条件返回
// 失败文案」，成功记录会跟着变成「拉取失败」，而失败用例照样绿。
func TestBuildSummary_MetadataSuccessUsesMainTemplate(t *testing.T) {
	cases := []struct {
		action string
		detail map[string]any
		want   string
	}{
		{"datasource.databases", map[string]any{"count": 12}, "共 12 个"},
		{"datasource.schemas", map[string]any{"database": "shop", "count": 3}, "库 shop · 共 3 个"},
		{"datasource.tables", map[string]any{"database": "shop", "count": 8}, "库 shop · 共 8 个"},
		{"datasource.columns", map[string]any{"database": "shop", "table": "orders", "count": 5},
			"库 shop · 表 orders · 共 5 个"},
		{"datasource.schema", map[string]any{"database": "shop", "count": 20}, "库 shop · 共 20 个"},
	}
	for _, c := range cases {
		if got := BuildSummary(c.action, c.detail); got != c.want {
			t.Errorf("%s: want %q, got %q", c.action, c.want, got)
		}
	}
}

// TestMetadataFailedVariant_IgnoresEmptyError 守住「error 不是一条真的错误文本就不算失败」。
//
// 口径与后端 failureErrorText 一致：**只认非空字符串**；前端 errorRenderable 逐字同口径。
//
// 为什么把数字 / 布尔 / 对象也钉住：早先后端用 valueText（数字一律可渲染、
// 对象渲染不出），前端用 renderable（数字要求 > 0、对象一律 true），两边在
// `error: 0` 与 `error: {}` 上结论**相反**——注释却写着「同一口径」。现在统一成
// 「只认非空字符串」，这条用例是后端那一半的守卫（前端那一半由
// TestVariants_MatchFrontend 的口径断言守）。
//
// 变异：把 failureErrorText 改回 valueText、或改成按 `d["error"] != nil` 判 → 红。
func TestMetadataFailedVariant_IgnoresEmptyError(t *testing.T) {
	for _, detail := range []map[string]any{
		{"database": "shop", "count": 3},                            // 键缺失
		{"database": "shop", "count": 3, "error": nil},              // null
		{"database": "shop", "count": 3, "error": ""},               // 空串
		{"database": "shop", "count": 3, "error": 0},                // 数字 0（valueText 会算可渲染）
		{"database": "shop", "count": 3, "error": 123},              // 非零数字
		{"database": "shop", "count": 3, "error": false},            // 布尔
		{"database": "shop", "count": 3, "error": []any{}},          // 空数组
		{"database": "shop", "count": 3, "error": map[string]any{"msg": "x"}}, // 对象
	} {
		got := BuildSummary("datasource.schemas", detail)
		if strings.Contains(got, "拉取失败") {
			t.Errorf("detail=%v 不该走失败变体，got %q", detail, got)
		}
	}

	// 反面：非空字符串**必须**算失败——包括纯空白串（后端不 trim，
	// 前端 errorRenderable 也不 trim，两边必须一致）。
	for _, detail := range []map[string]any{
		{"database": "shop", "error": "connection refused"},
		{"database": "shop", "error": "  "},
	} {
		got := BuildSummary("datasource.schemas", detail)
		if got != "库 shop · 拉取失败" {
			t.Errorf("detail=%v 应走失败变体，got %q", detail, got)
		}
	}
}

// TestMetadataFailedVariant_ResultTiers 守住「拒绝」与「故障」在摘要层能分开。
//
// 两者共用 error 键（error 文案随驱动变化，不能拿来分档），靠 detail.result 区分。
// 「谁在越权探查」是这个变体最该一眼看出的信号，抹平成一句「拉取失败」会让
// DBA 在列表里看不出越权。
//
// 缺 result 键（历史记录 / MCP 侧尚未补齐）必须按**失败**算：猜成 denied 会
// 制造假阳性越权告警，猜成 failed 至少不冤枉人。
//
// 变异：把 metadataFailedVariant 里的 `r == "denied"` 去掉 / 改成 `r != "failed"`
// / 改成读 error 文案 → 对应子用例红。
func TestMetadataFailedVariant_ResultTiers(t *testing.T) {
	cases := []struct {
		name   string
		detail map[string]any
		want   string
	}{
		{"无 result 键按失败", map[string]any{"database": "shop", "error": "boom"}, "库 shop · 拉取失败"},
		{"result=failed", map[string]any{"database": "shop", "error": "boom", "result": "failed"}, "库 shop · 拉取失败"},
		{"result=denied", map[string]any{"database": "shop", "error": "boom", "result": "denied"}, "库 shop · 无权限"},
		// 未知取值 / 类型错都按失败：判成 denied 会制造假阳性越权告警。
		{"result=success 仍按失败", map[string]any{"database": "shop", "error": "boom", "result": "success"}, "库 shop · 拉取失败"},
		{"result 为数字", map[string]any{"database": "shop", "error": "boom", "result": 1}, "库 shop · 拉取失败"},
		{"result 为布尔", map[string]any{"database": "shop", "error": "boom", "result": true}, "库 shop · 拉取失败"},
		{"result 为空串", map[string]any{"database": "shop", "error": "boom", "result": ""}, "库 shop · 拉取失败"},
		{"denied 但 error 不是文本", map[string]any{"database": "shop", "error": 0, "result": "denied"}, "库 shop"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := BuildSummary("datasource.schemas", c.detail)
			if got != c.want {
				t.Errorf("detail=%v\n  got  = %q\n  want = %q", c.detail, got, c.want)
			}
		})
	}

	// 前缀逐条都要带上「无权限」形态，不能只有 schemas 有。
	for action, prefix := range map[string]string{
		"datasource.databases": "",
		"datasource.tables":    "库 {database} · ",
		"datasource.columns":   "库 {database} · 表 {table} · ",
		"datasource.schema":    "库 {database} · ",
	} {
		got := BuildSummary(action, map[string]any{
			"database": "shop", "table": "orders", "error": "boom", "result": "denied",
		})
		if !strings.HasSuffix(got, "无权限") {
			t.Errorf("%s 的 denied 变体应以「无权限」收尾，got %q（prefix=%q）", action, got, prefix)
		}
	}
}
