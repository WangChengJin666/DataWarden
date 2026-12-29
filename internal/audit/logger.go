package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// Logger 把审计事件写入 audit_log 表。
//
// 这是**唯一**写审计的地方，且只做 INSERT。audit_log 上曾经有一个
// BEFORE UPDATE OR DELETE 的防篡改触发器，已在迁移 0022 移除
// （TRUNCATE 本来就不受行级触发器约束，真正的边界在库账号权限上）。
// 因此这里的纪律更重要：不要在这里或别处加「修改 / 删除审计记录」的能力，
// 平台也没有提供任何这样的接口。
//
// 写入时除了原始的 action / object / detail，还会补三样东西（迁移 0021 加的列）：
//
//	object_type + object_id —— 把 "datasource:14" 拆成可精确筛选的两列
//	subject                 —— 主体名快照（数据源名 / 用户名 / 工单号）
//	summary                 —— 一句人话描述，列表直接显示
//
// **为什么在写库时算，而不是在页面上算**：
// 主体名（数据源叫什么、用户叫什么）在记录发生的当时是确定的，
// 之后可能改名甚至删除。审计的价值恰恰在于「当时是什么样」，
// 所以必须快照。放在页面上现查会有两个后果：改名后历史记录跟着变，
// 删除后直接查不到（这也是旧页面「做了什么」列经常空白的成因之一）。
type Logger struct {
	pool *pgxpool.Pool
	// Names 用于把 id 翻译成主体名。可为 nil：拿不到名字就只记 id。
	// 依赖一个窄接口而不是整个 store，是为了让 logger 的测试不必连库。
	Names NameResolver
}

// NameResolver 提供主体名查询。
type NameResolver interface {
	// DatasourceName 返回数据源名称；不存在时返回空串。
	DatasourceName(ctx context.Context, id int64) string
	// Username 返回用户名；不存在时返回空串。
	Username(ctx context.Context, id int64) string
}

func NewLogger(pool *pgxpool.Pool) *Logger {
	return &Logger{pool: pool}
}

// WithNames 注入名称解析器，返回自身便于链式装配。
func (l *Logger) WithNames(r NameResolver) *Logger {
	l.Names = r
	return l
}

// Record 实现 querysvc.Auditor 接口。
func (l *Logger) Record(ctx context.Context, e querysvc.AuditEvent) error {
	detail, err := json.Marshal(e.Detail)
	if err != nil {
		return fmt.Errorf("marshal audit detail: %w", err)
	}
	if len(detail) == 0 {
		detail = []byte("{}")
	}

	objectType, objectID := splitObject(e)
	subject := l.resolveSubject(ctx, objectType, objectID, e)
	summary := BuildSummary(e.Action, e.Detail)

	// object_id 用 NULL 而不是 0 表示「没有编号」：
	// 0 会让 idx_audit_object 上出现大量无意义的 (kind, 0)，
	// 也让「查这个对象」时多一个要排除的特例。
	var objectIDArg any
	if objectID > 0 {
		objectIDArg = objectID
	}

	_, err = l.pool.Exec(ctx,
		`INSERT INTO audit_log (actor_id, actor_name, actor_role, action, object,
		                        object_type, object_id, subject, summary,
		                        detail, ip, user_agent, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, now())`,
		e.ActorID, e.ActorName, e.ActorRole, e.Action, e.Object,
		objectType, objectIDArg, subject, summary,
		detail, e.IP, e.UserAgent,
	)
	if err != nil {
		return fmt.Errorf("insert audit log: %w", err)
	}
	return nil
}

// resolveSubject 解析主体名快照。
//
// 优先用调用方已经填好的 Subject（handler 手里有现成的名字时直接传，
// 省一次查询）；没有才从 detail 里取，最后才反查库。
func (l *Logger) resolveSubject(ctx context.Context, objectType string, objectID int64, e querysvc.AuditEvent) string {
	if e.Subject != "" {
		return e.Subject
	}
	// detail 里常带着主体名（datasource 系列有 name，user 系列有 username），
	// 直接用，不必再查库。
	for _, k := range []string{"name", "username"} {
		if v, ok := e.Detail[k].(string); ok && v != "" {
			return v
		}
	}
	if objectID <= 0 || l.Names == nil {
		return ""
	}
	switch objectType {
	case "datasource":
		return l.Names.DatasourceName(ctx, objectID)
	case "user":
		return l.Names.Username(ctx, objectID)
	}
	return ""
}

// splitObject 把构造好的 Object 拆成类型与编号。
//
// 显式给了 ObjectType 时以它为准：工单类审计的 Object 是 "datasource:<id>"
// （实际动的是那个库），但业务主体是工单，handler 会显式给出 ticket_id，
// 这里据此改判。判不出来就留空，由展示层回退到原始 object 字符串。
func splitObject(e querysvc.AuditEvent) (string, int64) {
	if e.ObjectType != "" {
		return e.ObjectType, e.ObjectID
	}
	kind, raw, ok := strings.Cut(e.Object, ":")
	if !ok {
		if e.Object == "" || e.Object == "system" {
			return "system", 0
		}
		return "", 0
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return kind, 0
	}
	return kind, id
}

// BuildSummary 生成一句话描述。
//
// **为什么会有一份 Go 实现**：迁移 0021 起 summary 落库，
// 目的是让「看审计」不依赖前端版本——直接查库的人（DBA 排障、导出报表）
// 也应该看到人话，而不是 JSON。前端仍保留一份模板，用于**迁移前的历史记录**
// （那些行 summary 为空，只能按 detail 现算）。
//
// 两边必须同步：这里只覆盖高频动作，认不出来返回空串（前端会回退到
// 「取前两个字段」）。**不要**为了覆盖全部动作在这里堆一次性分支——
// 那种代码没人维护，而一旦和前端漂移，现象是「同一行两处显示不一致」。
func BuildSummary(action string, d map[string]any) string {
	tpl, ok := pickTemplate(action, d)
	if !ok || len(d) == 0 {
		return ""
	}
	units := summaryUnits[action]
	// 用正则切而不是 strings.Split(tpl, " · ")：
	// 分隔符里的「·」是多字节字符，依赖字面量完全一致极容易在编辑时
	// 悄悄坏掉（少一个空格就整条模板变成一段，摘要直接空掉）。
	// 正则允许两侧任意空白，容错更高。
	parts := summarySep.Split(tpl, -1)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if text, ok := fillPart(part, d, units); ok {
			out = append(out, text)
		}
	}
	// 一段都没渲染出来时返回空串而不是 ""：
	// 调用方据此判断「有没有可用摘要」，空串会让前端以为拿到了摘要却显示空白。
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, " · ")
}

// summaryVariant 是按**同一条记录的内容**换模板的少数场景。
//
// 只有 change.promote 用它：正常流转与「并发撞车残留」用的是同一套字段，
// 但读起来必须是两句不同的话——撞车时那条新单**不是本次流转的产物**，
// 写「源单 #12 → 新单 #24」会被读成「流转成功了」，而实际记录是
// 「另一路已经流转成功，这张是撤不掉的残留重复单」。
//
// 为什么不给每条记录存一个 action 别名：action 是审计检索的主键，
// 换名等于让同一个动作出现在两个检索词下。模板按内容选，action 不变。
var summaryVariant = map[string]func(map[string]any) (string, bool){
	// 元数据四件套：成功与失败共用一个 action（action 是审计检索的主键，
	// 换名等于让同一个动作出现在两个检索词下——与 change.promote 同一理由），
	// 而失败分支的 detail 只有 error、没有 count。主模板的「共 {count}」段会被
	// fillPart 整段丢掉，摘要退化成「库 shop」——**读起来像成功**。
	//
	// 这里给它一条自带失败痕迹的形态。注意**不带 error 原文**：
	// 驱动错误里常有 host / 端口 / 库表名，摘要会进列表、会被截图转发。
	"datasource.databases": metadataFailedVariant(""),
	"datasource.schemas":   metadataFailedVariant("库 {database} · "),
	"datasource.tables":    metadataFailedVariant("库 {database} · "),
	"datasource.columns":   metadataFailedVariant("库 {database} · 表 {table} · "),
	"datasource.schema":    metadataFailedVariant("库 {database} · "),
	"change.promote": func(d map[string]any) (string, bool) {
		// duplicate_of_promotion 为真 = 撞车残留（见 promote.go 的审计组装）。
		if v, ok := d["duplicate_of_promotion"].(bool); ok && v {
			return "源单 #{ticket_id} → 重复单 #{target_ticket_id}（撤除未果） · 库 {database}", true
		}
		// 写流转记录失败：新单**建出来了**，但「源单已流转到它」这层关系
		// 没落库。主模板读起来是「流转成功」，而列表只认 summary，
		// 光在 detail 里补 warning 没人看得见（第 12 轮复核 Medium）。
		// 摘要必须自己带上失败痕迹，否则这张单在列表里就是「正常流转」。
		if v, ok := d["promotion_recorded"].(bool); ok && !v {
			return "源单 #{ticket_id} → 新单 #{target_ticket_id} · 库 {database} · 流转记录未写入", true
		}
		// 历史记录（早期版本）只有 source_ticket_id，没有 target_ticket_id，
		// 而那时 ticket_id 记的是**新单**。主模板缺 target_ticket_id 会整段
		// 被 fillPart 丢掉，摘要只剩「库 xxx」——看着像记录坏了。
		// 这里给它一条能完整读出来的形态。
		//
		// 判「能不能渲染」而不是「键在不在」：JSON round-trip 之后
		// `null` 与「键缺失」在 detail 里是两种形态（前端读到的是 null），
		// 按 key 存在性判，两边会对同一条记录给出不同结论。
		// valueText 对 nil 返回 ok=false，与 fillPart 同一口径。
		// 前端 summaryVariantOf 必须用**同一口径**（null 或空串都算渲染不出），
		// 否则 `0`/`""` 两种历史形态两边会给出不同结论（第 12 轮复核 Medium）。
		_, targetOK := valueText("target_ticket_id", d["target_ticket_id"], nil)
		_, srcOK := valueText("source_ticket_id", d["source_ticket_id"], nil)
		if srcOK && !targetOK {
			return "源单 #{source_ticket_id} → 新单 #{ticket_id} · 库 {database}", true
		}
		return "", false
	},
}

// failureErrorText 判 detail.error 是不是「一条真的错误文本」。
//
// 口径刻意比 valueText **窄**：只认非空字符串。两条理由：
//   - 前端 summaryVariantOf 必须逐字复刻同一口径。valueText 对数字 / 布尔 /
//     对象各有分支（数字一律可渲染、对象渲染不出），在两处各维护一份完整语义
//     迟早漂移——上一轮就实测出三处不一致（纯空白串、数字 0、对象）；
//   - 所有写入点写的都是 err.Error() 或固定非空串，窄口径对现状零影响。
//
// 空串**不算**：与 valueText 对空串的处理一致（渲染不出）。判成失败会让摘要
// 退回主模板，整条记录读起来像成功——那正是这个变体要防的退化。
func failureErrorText(d map[string]any) (string, bool) {
	s, ok := d["error"].(string)
	if !ok || s == "" {
		return "", false
	}
	return s, true
}

// metadataFailedVariant 造一个「元数据拉取失败」的变体函数。
//
// prefix 是成功模板里除「共 {count}」之外的前缀（失败时 count 不存在）。
// 判定走 failureErrorText（判**内容**而不是「键在不在」）：JSON round-trip 之后
// null 与键缺失在 detail 里是两种形态，前端读到的是 null，按 key 存在性判会让
// 两边对同一条记录给出不同结论。
func metadataFailedVariant(prefix string) func(map[string]any) (string, bool) {
	return func(d map[string]any) (string, bool) {
		if _, ok := failureErrorText(d); !ok {
			return "", false
		}
		// 拒绝与故障共用 error 键，但摘要必须能分开：「谁在越权探查」是这个
		// 变体最该一眼看出的信号，而「平台/目标库故障」不是。区分靠 detail.result
		// （写入点显式写的 denied / failed），**不能**靠 error 文案匹配——那会随
		// 驱动错误文案变化而漂移。
		//
		// 缺 result 键（历史记录）一律按「拉取失败」：猜成 denied 会制造假阳性
		// 越权告警，猜成 failed 至少不冤枉人。
		//
		// ⚠ 跨层耦合：审计页的「结果」**筛选**判据是「action 后缀 **或** detail.result」
		// （audit_store.go），而这里的**摘要**要求 error 先是非空字符串。两套判据可能对同一条记录给出
		// 相反结论——只写 result 不写 error 的写入点，筛选归 denied、摘要却退回主模板
		// 读作成功。当前所有 denied 写入点都同时写了 error，但新增写入点时必须成对写。
		if r, _ := d["result"].(string); r == "denied" {
			return prefix + "无权限", true
		}
		return prefix + "拉取失败", true
	}
}

// pickTemplate 取该动作用的模板，优先看内容变体。
func pickTemplate(action string, d map[string]any) (string, bool) {
	if f, ok := summaryVariant[action]; ok {
		if tpl, hit := f(d); hit {
			return tpl, true
		}
	}
	tpl, ok := summaryTemplates[action]
	return tpl, ok
}

// summarySep 切分模板的分隔符。两侧空白可有可无。
var summarySep = regexp.MustCompile(`\s*·\s*`)

// summaryUnits 按动作覆盖字段单位。
//
// row_count 在不同数据源上根本不是一回事：SQL 是「行」、Mongo 是「条」、
// Redis 是「个 key」。统一写「行」会直接误导人（1 个 key 不是 1 行）。
var summaryUnits = map[string]map[string]string{
	"query.execute": {"row_count": " 行"},
	"export.sql":    {"row_count": " 行"},
	"mongo.execute": {"row_count": " 条"},
	"export.mongo":  {"row_count": " 条"},
	// 「个 key」而不是「个」：前端 REVERSED_UNITS 一直是「个 key」，
	// 两端不一致会让同一条记录在「新记录（后端落 summary）」与
	// 「历史记录（前端重算）」两条路径上读成两句话。
	"redis.execute": {"row_count": " 个 key"},
	// MCP 的一次工具调用耗时是毫秒级，不写单位会让人以为是秒
	"mcp.call": {"elapsed_ms": " ms"},
}

// summaryTemplates 与 web/src/pages/AuditLogPage.tsx 的 actionMeta.summary 对齐。
// 改这里请同步改前端（前端那份还负责历史记录）。占位符写作 {key}。
var summaryTemplates = map[string]string{
	"query.execute":               "库 {database} · 返回 {row_count} · 耗时 {elapsed_ms}",
	"query.failed":                "库 {database}",
	"query.denied":                "库 {database} · 无权限",
	"mongo.execute":               "{op} {collection} · 返回 {row_count} · 耗时 {elapsed_ms}",
	"mongo.failed":                "{op} {collection}",
	"mongo.denied":                "{collection} · 无权限",
	// key / pattern **必须写成带字面量的非独占段**（`key {key}` 而不是 `{key}`）：
	// 独占段会查 partLabels / 前端 summaryPrefix，而 key 与 pattern 在两端的前缀表
	// 里状态不同（后端 partLabels 没有这两个键 → 渲染裸值；前端回落 detailLabels →
	// 渲染「键名 user:1」），同一条记录新旧两种渲染会读成两句话。带字面量的段两边
	// 都不查前缀表，天然一致。
	//
	// 两段各占一格：fillPart 对取不到值的占位符是**整段丢弃**，所以 key-only 与
	// pattern-only 都能各自渲染出一段，缺的那段自动消失。不能把两个占位符塞进
	// 同一段——那会让任一方为空时整段（含另一个）一起消失。
	"redis.execute":               "db {db} · key {key} · pattern {pattern} · 返回 {row_count}",
	"redis.failed":                "db {db} · key {key} · pattern {pattern} · 实际连上 {target_db}",
	"redis.denied":                "db {db} · key {key} · pattern {pattern} · 无权限",
	"redis.change_preview":        "db {db} · key {key}",
	"redis.change_preview_denied": "db {db} · key {key}",
	"redis.change_preview_failed": "db {db} · key {key}",
	"export.sql":                  "库 {database} · 导出 {row_count} · {bytes}",
	"export.mongo":                "{collection} · 导出 {row_count} · {bytes}",
	"export.redis":                "db {db} · {keys} · {bytes}",
	"grant.approve":               "申请单 #{request_id} · 批给 {user_id} · {days} · {can_export}",
	"grant.reject":                "申请单 #{request_id}",
	"grant.cancel":                "申请单 #{request_id}",
	"grant.revoke":                "授权 #{grant_id} · 对象 {target_user} · {scope}",
	"grant.set_export":            "授权 #{grant_id} · 对象 {target_user} · {can_export}",

	// 流转：一条记录把「源单 → 新单」串起来。两个号都必须写——
	// 只写 ticket_id（= 源单）的话，查审计的人会把这条读成「源单被提交了一次」，
	// 而它真正记录的是「源单被复制成了另一张单」。
	//
	// 这里的 `#` 是**手写在模板里**的：fillPart 只对「整段就是一个占位符」的
	// 情况补 partLabels 前缀，嵌在句子里的 {ticket_id} 只替换值——不会自己
	// 长出 `#`，不写就是「源单 12 → 新单 24」。
	//
	// ⚠ 别照抄前端写模板的习惯（第 15 轮复核 High 2 的由来）：
	//   - 前端 `actionMeta.summary` 那批是**更早的兜底模板**，惯例不写 `#`，
	//     靠 renderSummary 的 badgePrefix 补——但 badgePrefix 里只有
	//     target_user / datasource_id，**管不到 ticket_id / request_id / grant_id**。
	//     那是既有偏差，不在本功能范围内，别为它去改后端模板。
	//   - 前端 `summaryVariantOf` 那批（本功能的三种流转形态）是**按后端
	//     逐字复刻**的，必须与这里一字不差，包括 `#`。同一行在两处显示成
	//     两种样子的代价是：只看列表的人以为单号丢了。
	// 判断标准只有一个：**这段模板是谁的兜底，就以谁的口径为准**。

	// 被拒与成功分开两个 action：混用会让「按动作统计流转次数」把被拒的
	// 也算进去。这条模板必须存在——BuildSummary 查不到模板就返回空串，
	// 空串会被 Record 原样写进 audit_log.summary，而前端 rowSummary 优先
	// 用 r.summary，于是前端的 actionMeta 摘要、detailLabels.reason 全都
	// 用不上，「为什么被拒」这一整条信息在列表与详情里一起消失。
	"change.submit":           "工单 #{ticket_id} · 库 {database} · {statements}",
	"change.promote":          "源单 #{ticket_id} → 新单 #{target_ticket_id} · 库 {database}",
	"change.promote_denied":   "工单 #{ticket_id} · {reason}",
	"change.approve":          "工单 #{ticket_id} · 库 {database} · {statements}",
	"change.approve_deferred": "工单 #{ticket_id}",
	"change.reject":           "工单 #{ticket_id}",
	"change.cancel":           "工单 #{ticket_id}",
	"change.execute":          "工单 #{ticket_id} · 库 {database} · 第 {seq} 条 · 影响 {affected_rows} · 耗时 {elapsed_ms}",
	"change.executed":         "工单 #{ticket_id} · 第 {seq} 条 · 影响 {affected_rows}",
	"change.failed":           "工单 #{ticket_id} · 库 {database} · 第 {seq} 条",
	"change.partial_failed":   "工单 #{ticket_id}",
	"change.rollback":         "工单 #{ticket_id} · 库 {database} · 第 {seq} 条 · 影响 {affected_rows}",
	"change.rolled_back":      "工单 #{ticket_id} · 第 {seq} 条 · 影响 {affected_rows}",
	"change.rollback_failed":  "工单 #{ticket_id} · 第 {seq} 条",
	"change.recover":          "工单 #{ticket_id} · 第 {seq} 条",
	"change.skip_rollback":    "工单 #{ticket_id} · 第 {seq} 条",
	// 定时执行：两条都必须存在。查不到模板时 BuildSummary 返回空串，
	// 而前端 rowSummary 优先用 r.summary —— 空串会让列表里这一行显示成
	// 「—」，看起来像记录坏了。missed 那条必须自己带「计划时间已过」，
	// 否则读起来与正常触发一模一样。
	// 文案与 web/src/pages/AuditLogPage.tsx 的 actionMeta.summary 逐字一致（含 `#`）。
	"change.schedule_fired":  "工单 #{ticket_id} · 库 {database}",
	"change.schedule_missed": "工单 #{ticket_id} · 库 {database} · 计划时间已过",
	"datasource.create":       "「{name}」· {type} · {host}",
	// password_reset=false 时那一段会消失，此时摘要只剩名字——
	// 这是合理的（「改了什么」只能靠详情看），但不能变成空串，
	// 否则列表里这一行会显示成「—」，看起来像记录坏了。
	"datasource.update":    "「{name}」· {password_reset}",
	"datasource.test":      "主机 {host} · {ok}",
	"datasource.databases": "共 {count}",
	// datasource.schemas 早就在写审计（metadata_handler.go / MCP），却一直没有
	// 模板——查不到模板 BuildSummary 返回空串，列表这一行显示成「—」。
	"datasource.schemas":   "库 {database} · 共 {count}",
	"datasource.tables":    "库 {database} · 共 {count}",
	"datasource.columns":   "库 {database} · 表 {table} · 共 {count}",
	// 一次拉走整库的表与字段（元数据里最大的一口），与单表的 columns 刻意分开。
	"datasource.schema":    "库 {database} · 共 {count}",
	"datasource.delete":    "",
	"user.create":          "用户 {username} · {role}",
	"user.update":           "{user_id}",
	"user.status":           "{user_id} · {status}",
	"user.delete":           "{user_id}",
	"user.reset_password":   "{user_id}",
	"group.create":         "「{name}」",
	"group.update":         "「{name}」",
	"group.delete":         "「{name}」",
	"notify.config":        "{enabled} · {has_webhook}",
	"notify.send":          "事件 {event} · {ok}",
	// 个人访问令牌与 AI 客户端（MCP）调用。
	// mcp.call 的摘要不含 SQL：SQL body 由 querysvc 自己在 query.execute 里记，
	// 这里只回答「哪个令牌调了哪个工具、成没成、多快」。
	"token.create":  "「{name}」· {prefix} · {ttl_days}",
	"token.delete":  "「{name}」· {prefix}",
	"token.disable": "「{name}」· {prefix}",
	"token.enable":  "「{name}」· {prefix}",
	"mcp.call":      "{tool} · {ok} · 耗时 {elapsed_ms}",

	// 钉钉扫码登录。每一条都必须存在：BuildSummary 查不到模板会返回空串，
	// 而前端 rowSummary 优先用 r.summary —— 空串会让这一行显示成「—」。
	// 文案与 web/src/pages/AuditLogPage.tsx 的 actionMeta.summary 逐字一致。
	"auth.dingtalk_login":       "钉钉扫码登录",
	"user.dingtalk_auto_create": "手机号 {username} · 自动建号",
	"user.dingtalk_bind":        "账号 {username} · 绑定钉钉",
	"user.dingtalk_set_password": "首次设置密码",
	"user.dingtalk_sync_disabled": "账号 {username} · 钉钉已离职",
	"dingtalk.config":           "启用 {enabled} · AppKey {has_app_key} · AppSecret {has_app_secret}",
	// 手动同步单独两个 action：成功只带 disabled，失败只带分类后的 reason。
	// 模板里**刻意不放任何布尔占位符**——ok 在两边都被硬编码成通知语义
	// （「发送成功 / 发送失败」），只给一边加语义化 case 会让同一动作的
	// 新记录与历史记录出现两种口径。
	"dingtalk.sync":        "手动同步 · 停用 {disabled}",
	"dingtalk.sync_failed": "手动同步失败 · 原因 {reason}",
	// 重置同步基线：判据失效 / 名单骤降被拦下之后唯一的受支持恢复路径，
	// 事后必须能查到「是谁在什么时候把基线清掉的」。
	"dingtalk.baseline_reset": "重置同步基线 · 原在职 {previous_count}",
}

// partLabels 是单占位符段落的前缀（如 {days} → 「有效期 7 天」）。
//
// 只列**值本身不带语义**的字段。像 ok / can_export 这类值已经是
// 「发送成功」「允许导出」，再套标签就会读成「是否成功 发送成功」。
var partLabels = map[string]string{
	"days":       "有效期 ",
	"request_id": "申请单 #",
	"ticket_id":  "工单 #",
	"grant_id":   "授权 #",
}

// fillPart 渲染一段模板。任一占位符取不到值就整段丢弃——
// 残缺的 detail（失败记录没有 row_count）不能让摘要里留下「· ·」。
func fillPart(part string, d map[string]any, units map[string]string) (string, bool) {
	// 整段就是一个占位符，且值本身不带语义：补个说法。
	if key, ok := singlePlaceholder(part); ok {
		v, ok := valueText(key, d[key], units)
		if !ok {
			return "", false
		}
		return partLabels[key] + v, true
	}
	out := part
	for {
		start := strings.IndexByte(out, '{')
		if start < 0 {
			break
		}
		rel := strings.IndexByte(out[start:], '}')
		if rel < 0 {
			break
		}
		end := start + rel
		key := out[start+1 : end]
		v, ok := valueText(key, d[key], units)
		if !ok {
			return "", false
		}
		out = out[:start] + v + out[end+1:]
	}
	return out, true
}

// singlePlaceholder 判断「整段就是一个 {字段}」。
//
// 必须校验**除首尾大括号外不含第二个大括号**：早先只判了首尾，
// 于是「「{name}」」这种带引号的段被误判成纯占位符，key 取成「「{name}」，
// 当然取不到值，整段（连同后面能渲染的段）一起被丢弃——
// 表现出来就是「修改数据源」这类记录摘要全空。
func singlePlaceholder(part string) (string, bool) {
	if len(part) < 3 || part[0] != '{' || part[len(part)-1] != '}' {
		return "", false
	}
	inner := part[1 : len(part)-1]
	if strings.ContainsAny(inner, "{} ") {
		return "", false
	}
	return inner, true
}

// valueText 把 detail 里的值转成摘要文本。认不出来返回 ok=false。
func valueText(key string, raw any, units map[string]string) (string, bool) {
	switch v := raw.(type) {
	case nil:
		return "", false
	case bool:
		switch key {
		case "ok":
			if v {
				return "发送成功", true
			}
			return "发送失败", true
		case "can_export":
			if v {
				return "允许导出", true
			}
			return "不可导出", true
		case "password_reset":
			if v {
				return "同时重置了登录密码", true
			}
			return "", false
		case "has_webhook", "has_secret":
			if v {
				return "已配置", true
			}
			return "未配置", true
		case "has_app_key", "has_app_secret":
			if v {
				return "已配置", true
			}
			return "未配置", true
		case "login_active":
			// 钉钉配置的专用键：不能沿用通知的 active（「会发送 / 不会发送」），
			// 那会让钉钉记录读成通知语义。前端 friendlyBool 有同名 case，逐字一致。
			if v {
				return "可扫码登录", true
			}
			return "不可扫码登录", true
		case "cleared":
			// 与前端 friendlyBool 同名 case 逐字一致：凭据被清空是一件事，
			// 没清空就不该在摘要里出现「否」。当前模板没引用它，
			// 补上是为了以后有人写进模板时两边口径不分叉。
			if v {
				return "已清空凭据", true
			}
			return "", false
		case "app_key_changed", "app_secret_changed":
			// false 渲染成空：这两个键描述「发生了什么」，没变更就不该出现「否」
			// ——与 password_reset 同一口径。前端 friendlyBool 同步。
			if v {
				return "有变更", true
			}
			return "", false
		case "enabled":
			if v {
				return "已启用", true
			}
			return "未启用", true
		}
		if v {
			return "是", true
		}
		return "否", true
	case int:
		if key == "bytes" {
			return fileSize(v), true
		}
		if key == "user_id" || key == "target_user" {
			return "用户 #" + strconv.Itoa(v), true
		}
		return strconv.Itoa(v) + pickUnit(key, units), true
	case int32:
		if key == "user_id" || key == "target_user" {
			return "用户 #" + strconv.FormatInt(int64(v), 10), true
		}
		return strconv.FormatInt(int64(v), 10) + pickUnit(key, units), true
	case int64:
		if key == "bytes" {
			return fileSize(v), true
		}
		if key == "user_id" || key == "target_user" {
			return "用户 #" + strconv.FormatInt(v, 10), true
		}
		return strconv.FormatInt(v, 10) + pickUnit(key, units), true
	case float64:
		// bytes 必须单独处理：直接格式化会得到 2334100 这种裸字节数，
		// 读者无法判断「2.2 MB」还是「2 KB」
		if key == "bytes" {
			return fileSize(v), true
		}
		if key == "user_id" || key == "target_user" {
			return "用户 #" + strconv.FormatFloat(v, 'f', -1, 64), true
		}
		return strconv.FormatFloat(v, 'f', -1, 64) + pickUnit(key, units), true
	case string:
		if v == "" {
			return "", false
		}
		switch key {
		case "ok":
			if v == "true" {
				return "发送成功", true
			}
			return "发送失败", true
		case "can_export":
			if v == "true" {
				return "允许导出", true
			}
			return "不可导出", true
		case "enabled":
			if v == "true" {
				return "已启用", true
			}
			return "未启用", true
		case "status":
			switch v {
			case "disabled":
				return "停用", true
			case "active":
				return "启用", true
			}
		case "bytes":
			return fileSize(raw), true
		}
		return v, true
	default:
		return "", false
	}
}

// unitOf 是给**模板里没写单位**的字段补单位。
// 模板里已经写了「行」「条」的，这里必须给出空串，否则会拼成「12000 行 行」。
// 当前约定：只有 affected_rows / elapsed_ms / statements / days / count / keys
// 在模板里不写单位，其余都在模板里明说。
// pickUnit 先看 action 级覆盖，再回落到通用表。
func pickUnit(key string, units map[string]string) string {
	if u, ok := units[key]; ok {
		return u
	}
	return unitOf(key)
}

func unitOf(key string) string {
	switch key {
	case "row_count":
		// SQL / Mongo 是「行 / 条」，Redis 是「个 key」——语义随数据源变，
		// 所以不在这里定，由调用方按 action 传入（见 BuildSummary 的 units）。
		return ""
	case "affected_rows":
		return " 行"
	case "elapsed_ms":
		return " ms"
	case "statements":
		return " 条"
	case "days":
		return " 天"
	case "count":
		return " 个"
	case "keys":
		return " 个"
	}
	return ""
}

// fileSize 把字节数换成 KB / MB。detail 里存的是字节，人读不了。
func fileSize(raw any) string {
	var n float64
	switch v := raw.(type) {
	case float64:
		n = v
	case int64:
		n = float64(v)
	case int:
		n = float64(v)
	default:
		return ""
	}
	if n <= 0 {
		return ""
	}
	if n >= 1024*1024 {
		return fmt.Sprintf("%.1f MB", n/1024/1024)
	}
	return fmt.Sprintf("%.0f KB", n/1024)
}
