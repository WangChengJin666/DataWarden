package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/store"
)

// EventRecorder 是 HTTP 层写审计的最小接口，复用 querysvc.Auditor。
type EventRecorder interface {
	Record(ctx context.Context, e querysvc.AuditEvent) error
}

// auditDeps 存放审计依赖，由路由装配时注入。
// 用包级变量是为了避免每个 handler 都多一个字段；
// 只在 NewRouter 里赋值一次，运行期只读。
var auditDeps EventRecorder

// SetAuditor 由 NewRouter 调用，注入审计实现。
func SetAuditor(a EventRecorder) { auditDeps = a }

// auditEvent 记录一次业务审计。审计失败不阻断请求，只影响可观测性。
func auditEvent(c *gin.Context, actorID int64, actorName, action string, datasourceID int64, detail map[string]any) {
	auditEventCtx(c.Request.Context(), c, actorID, actorName, action, datasourceID, detail)
}

// auditActor 是一次审计的操作人身份。
//
// 抽成结构是因为有两条上报路径：HTTP 侧从 gin 上下文里取 role / IP / UA，
// MCP 侧只有 Identity（没有 gin 上下文）。两条路径的差别只在「身份从哪来」，
// 落库与吞错的逻辑必须只有一份。
type auditActor struct {
	ID   int64
	Name string
	Role string
	IP   string
	UA   string
}

// auditActorEventCtx 是**数据源类动作**的唯一审计上报实现，两条入口都收敛到这里。
//
// （账号类动作走 auditAccountEventCtx，它有自己的一份实现——不要把这里
// 读成「全站唯一」，那会让后人以为账号类也已收敛。）
//
// 行为约定（改这里等于改全站审计的失败语义）：
//   - 审计失败 / panic 一律吞掉，只留一行日志。调用点无一例外是「业务已生效」
//     之后才写审计的，回 500 会让操作人重试——对回滚类工单重试是让语句再跑一遍。
//   - 写失败必须留日志：`_ =` 会把它彻底吞掉，表现为「动作生效了、审计一条没落」，
//     而事后没有任何线索能解释为什么少了这条记录。
func auditActorEventCtx(ctx context.Context, a auditActor, action string, datasourceID int64, detail map[string]any) {
	auditActorEventWith(ctx, auditDeps, a, action, datasourceID, detail)
}

// auditActorEventWith 是显式指定写入器的版本。
//
// 为什么需要它：包级 auditDeps 是 NewRouter 时才赋值的，而 MCPDeps 在 main 里
// 更早构造、测试里也常常绕开 NewRouter 直接拼（见 MCPDeps.Audit 的注释）。
// MCP 侧走包级会让「只装 MCPDeps.Audit、不走 NewRouter」的装配下审计静默全丢。
//
// 落库与吞错的逻辑仍然只有这一份：auditActorEventCtx 委托到这里，
// 差别只在「写入器从哪来」。
func auditActorEventWith(ctx context.Context, rec EventRecorder, a auditActor, action string, datasourceID int64, detail map[string]any) {
	if rec == nil {
		return
	}
	if detail == nil {
		detail = map[string]any{}
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("audit %s: recovered panic (ignored): %v", action, r)
		}
	}()
	object, objectType, objectID := auditObjectFor(datasourceID, detail)
	if err := rec.Record(ctx, querysvc.AuditEvent{
		ActorID:    a.ID,
		ActorName:  a.Name,
		ActorRole:  a.Role,
		Action:     action,
		Object:     object,
		ObjectType: objectType,
		ObjectID:   objectID,
		Detail:     detail,
		IP:         a.IP,
		UserAgent:  a.UA,
	}); err != nil {
		log.Printf("audit %s: record failed (ignored): %v", action, err)
	}
}

// auditEventCtx 是 auditEvent 的带 ctx 版本。
//
// 用在「操作已经脱离请求生命周期」的地方：工单的执行 / 回滚用的是独立 ctx
// （审批人关页面不应中断一条正在跑的 DDL），它们的审计也必须用独立 ctx——
// 否则客户端一超时，语句照常执行完、状态也落了库，唯独审计因请求 ctx 已取消
// 而丢掉，而且越是耗时长、越需要留痕的语句越容易丢。
func auditEventCtx(ctx context.Context, c *gin.Context, actorID int64, actorName, action string, datasourceID int64, detail map[string]any) {
	// 身份提取自己也必须被 recover 包住。
	//
	// 这三行（roleOf / ClientIP / UserAgent）在重构前位于本函数自身的
	// defer recover 之内；把落库逻辑抽到 auditActorEventCtx 之后，它们
	// 落到了那个 recover 的**保护范围之外**——一旦 panic 会冒泡到业务
	// handler（工单审批 / 执行 / 回滚 / 流转都调这里），而这些调用点无一
	// 例外是「业务已生效」之后才写审计的，回 500 会让操作人重试，对回滚
	// 类工单重试是让语句再跑一遍。
	//
	// 当前 gin 的 ClientIP()/UserAgent()/roleOf 都不会 panic，所以这是
	// 契约回归而非可复现缺陷——但注释与「落库与吞错逻辑只有一份」的声明
	// 不能与实际保护范围不符。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("audit %s: recovered panic while reading actor (ignored): %v", action, r)
		}
	}()
	// c 允许为 nil：MCP 入口（令牌调用方）没有 gin 上下文，只有
	// context 里的 Identity。此处**必须显式判空**——早先这里直接
	// c.ClientIP()/roleOf(c)，nil 时会 panic，而 panic 被 recover
	// 吞成一行日志，表现为「MCP 提的单子通知发了，但 notify.send 审计
	// 一条都没落」。用 recover 兜 nil 不是边界，是掩盖。
	//
	// 连 c.Request 一起判：gin 的正常路径里它恒非 nil，
	// 但手工 CreateTestContext 或极早期中间件里可能是 nil，而这里 panic
	// 的代价是「审计静默丢失」，宁可多一个判断。
	a := auditActor{ID: actorID, Name: actorName}
	if c != nil && c.Request != nil {
		a.Role = roleOf(c)
		a.IP = c.ClientIP()
		a.UA = c.Request.UserAgent()
	}
	auditActorEventCtx(ctx, a, action, datasourceID, detail)
}

// auditObjectFor 推导一条审计的 object / object_type / object_id。
//
// 抽成函数是因为**不止一处需要这个规则**：auditEventCtx 用它，MCP 的
// 建单审计（没有 gin 上下文，只能自己组 AuditEvent）也要用它。
// 早先 MCP 那边是照着抄一遍，抄的东西不会跟着改——哪天「工单类动作
// 再提一级」或「object 原串也换成 ticket:x」，两条入口就悄悄分叉了，
// 而审计是不报错的，分叉只会表现为「审计页上按对象查少了几条」。
//
// 规则：object 原串记数据源（动的确实是那个库），但业务主体
// 若带 ticket_id 则提成 ticket ——「按对象查」才能精确找到某张工单的全部记录。
//
// 因此 object 与 objectType 在工单类动作上是**故意不一致**的
// （`datasource:14` + `ticket/7`）：object 回答「动了哪个库」，
// object_type/object_id 回答「业务上在操作哪张单」。落库后两个字段各自
// 独立查询，历史数据也是这个形态，不要为了「看起来一致」把它改掉。
func auditObjectFor(datasourceID int64, detail map[string]any) (object, objectType string, objectID int64) {
	object, objectType = "system", "system"
	if datasourceID > 0 {
		object = "datasource:" + itoaInt64(datasourceID)
		objectType, objectID = "datasource", datasourceID
	}
	if tid := detailInt64(detail, "ticket_id"); tid > 0 {
		objectType, objectID = "ticket", tid
	}
	// 环境是「配置类对象」，不带数据源 id。它**不能**借用 datasourceID
	// 这个参数传：那会落成 `datasource:5`，而 5 号数据源是另一条记录——
	// 审计页按对象查会串到完全无关的数据源上，而且这种错误是静默的
	// （审计从不报错）。
	//
	// 判定顺序放在 ticket 之后、与 datasource 并列：一个动作只会是其中一类，
	// 真的同时出现（理论上不该有）也以更具体的业务主体为准。
	//
	// **必须加 datasourceID == 0 这个前提**：datasource.create / update 的细节里
	// 本来就带 env_id（那是「这条数据源被设成了哪个环境」的记录），
	// 不加前提会把 `datasource.update` 的 object 改写成 `datasource_env:3`——
	// 审计页按数据源查历史会静默少一条，按环境查又会多出一条「设置环境」。
	// 这种回归没有任何地方会报错，只能靠这里的前提挡住。
	if datasourceID == 0 {
		if eid := detailInt64(detail, "env_id"); eid > 0 {
			object, objectType, objectID = "datasource_env:"+itoaInt64(eid), "datasource_env", eid
		}
	}
	return object, objectType, objectID
}

// roleOf 取当前请求的操作人角色。
//
// **必须在请求里取并落库**：app_user.role 会变（开发者被提成 DBA），
// 若审计页按当前角色显示，历史记录会跟着"改口"——
// 一条三个月前由开发者提交的申请，会在提权后显示成"DBA 提交的"。
// 审计要回答的是"当时以什么身份做的"。
func roleOf(c *gin.Context) string {
	if c == nil {
		return ""
	}
	if v, ok := c.Get(ctxRole); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// splitAuditObject 把 "datasource:14" / "user:7" / "notify:1" 拆成类型与编号。
// 拆不出来返回空类型，由 audit.Logger 再兜一次底。
func splitAuditObject(object string) (string, int64) {
	kind, raw, ok := strings.Cut(object, ":")
	if !ok {
		return "", 0
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return kind, 0
	}
	return kind, id
}

// detailInt64 从 detail 里取一个整数。JSON 反序列化成的数字是 float64，
// 但 handler 直接构造的是 int64 / int，两种都认。
func detailInt64(detail map[string]any, key string) int64 {
	switch v := detail[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	}
	return 0
}

func itoaInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// parseID 从路径参数取正整数 ID。失败时已写入 400 响应。
func parseID(c *gin.Context, name string) (int64, bool) {
	raw := c.Param(name)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid " + name})
		return 0, false
	}
	return id, true
}

// parseQueryID 解析查询参数里的正整数 id。失败时已写入 400 响应。
//
// 与 parseID 分开：parseID 只认路径参数（名字固定），查询参数需要
// 自带原始字符串，而且错误提示要带上参数名，否则前端看到
// 「invalid id」不知道是哪个参数错了。
func parseQueryID(c *gin.Context, name, raw string) (int64, bool) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid " + name})
		return 0, false
	}
	return id, true
}

// auditAccountEvent 记录账号体系（用户 / 组）的审计事件。
//
// 与 auditEvent 分开是因为后者把 object 钉死成 datasource:<id>，
// 而这里要记 group:<id> / user:<id>。硬塞进旧函数会让它变成
// 「猜对象类型」的函数，比多几行代码更糟。
func auditAccountEvent(c *gin.Context, actorID int64, actorName, action, object string, detail map[string]any) {
	auditAccountEventCtx(c.Request.Context(), c, actorID, actorName, action, object, detail)
}

// auditAccountEventCtx 是 auditAccountEvent 的带 ctx 版本。
//
// 用在「操作已经脱离请求生命周期」的地方：手动离职同步跑的是独立 ctx
// （管理员关页面或网关超时都不该中断它），它的审计也必须用同一个独立 ctx——
// 否则客户端一超时，同步照常跑完、账号照常被停用，唯独「这次同步发生过」
// 这条记录因为请求 ctx 已取消而丢掉；而越耗时（上限 10 分钟）、越需要留痕的
// 那一次越容易丢。与 auditEventCtx 同一约定。
func auditAccountEventCtx(ctx context.Context, c *gin.Context, actorID int64, actorName, action, object string, detail map[string]any) {
	if auditDeps == nil {
		return
	}
	if detail == nil {
		detail = map[string]any{}
	}
	// 审计失败不能冒泡到响应：这条路径上的动作（审批、撤销授权、改配置）
	// 都**已经生效**了，回一个 500 只会让人以为没成功、再操作一次。
	// 审计实现本身出错只记日志，这也是包级变量的既有约定（详见 auditEventCtx）。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("audit %s: recovered panic (ignored): %v", action, r)
		}
	}()
	objectType, objectID := splitAuditObject(object)
	// 与 auditEventCtx 同口径判空：c / c.Request 为 nil 时直接取 ClientIP() 会 panic，
	// 而上面的 recover 会把 panic 吞成一行日志——表现是「动作生效了，审计一条没落」。
	role, ip, ua := "", "", ""
	if c != nil && c.Request != nil {
		role = roleOf(c)
		ip = c.ClientIP()
		ua = c.Request.UserAgent()
	}
	// 写失败必须留一行日志：`_ =` 会把它彻底吞掉，表现为「动作生效了、
	// 审计一条没落」，而事后没有任何线索能解释为什么少了这条记录。
	if err := auditDeps.Record(ctx, querysvc.AuditEvent{
		ActorID:    actorID,
		ActorName:  actorName,
		ActorRole:  role,
		Action:     action,
		Object:     object,
		ObjectType: objectType,
		ObjectID:   objectID,
		Detail:     detail,
		IP:         ip,
		UserAgent:  ua,
	}); err != nil {
		log.Printf("audit %s: record failed (ignored): %v", action, err)
	}
}

// writeBindError 把 JSON 绑定失败转成对用户可读的中文提示。
//
// 为什么不能直接 c.JSON(..., gin.H{"error": err.Error()})：
// gin 的 binding 错误长这样——
//
//	Key: 'createUserReq.Role' Error:Field validation for 'Role' failed on the 'required' tag
//
// 它把内部类型名（createUserReq）、字段名、校验 tag 全暴露给前端，
// 既是信息泄露（能据此推断后端结构），也没法给用户看：
// 用户不知道 "createUserReq" 是什么，更不知道 "required tag" 该怎么处理。
//
// 输出的是**白名单内的 JSON 字段名**，而不是「反射出来的字段名」：
// 只有确认了这个字段确实对外公开，才把名字写进响应。认不出来就退化成
// 「请求参数不合法」，宁可少说，也不要把内部标识符漏出去。
func writeBindError(c *gin.Context, err error) {
	var ve validator.ValidationErrors
	if errors.As(err, &ve) && len(ve) > 0 {
		parts := make([]string, 0, len(ve))
		for _, fe := range ve {
			name, ok := publicFieldName(fe.StructField())
			if !ok {
				// 认不出这个字段：可能是不对外暴露的内部字段，
				// 也可能将来新增字段忘了登记。两种情况下都不该把名字漏出去。
				parts = append(parts, "请求参数不合法")
				continue
			}
			switch fe.Tag() {
			case "required":
				parts = append(parts, name+" 必填")
			default:
				parts = append(parts, name+" 格式不正确")
			}
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "参数不合法：" + strings.Join(parts, "，")})
		return
	}

	// 类型不匹配（如 {"group_id": "abc"} 传给 *int64）不会走 validator，
	// 而是 UnmarshalTypeError，文本形如：
	//   json: cannot unmarshal string into Go struct field createUserReq.group_id of type int64
	//
	// 注意 ute.Field 在嵌套结构里可能是 "Outer.Inner" 这种**含 Go 字段名**的路径，
	// 直接返回会有泄露风险。这里只取最后一段并按白名单校验，
	// 不通过就整段丢弃。同理不输出 ute.Type.String()（会得到 "*int64"）。
	var ute *json.UnmarshalTypeError
	if errors.As(err, &ute) {
		field := ute.Field
		if i := strings.LastIndexByte(field, '.'); i >= 0 {
			field = field[i+1:]
		}
		if !isPublicField(field) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式不正确"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "参数 " + field + " 的格式不正确"})
		return
	}

	// JSON 语法错误（不是合法的 JSON 对象）属于客户端问题，也不带内部细节。
	c.JSON(http.StatusBadRequest, gin.H{"error": "请求体格式不正确，应为 JSON 对象"})
}

// publicFieldNames 是允许出现在错误提示里的 JSON 字段名白名单。
//
// 用显式列表而不是反射遍历 json tag：反射会把**所有**带 tag 的字段都认为
// 「对外公开」，包括将来有人加的内部字段。白名单是开白名单（默认拒绝），
// 新加字段忘了登记时表现是提示语变笼统，而不是泄露内部名字——前者可接受。
var publicFieldNames = map[string]struct{}{
	"username": {}, "email": {}, "role": {}, "status": {}, "group_id": {},
	"name": {}, "description": {},
	// old_password / new_password 是自己改密码的字段。只把字段名放进白名单，
	// 值永远不会出现在提示里——writeBindError 只输出名字。
	"old_password": {}, "new_password": {},
	// 数据更新工单。SQL 正文（sql_text / rollback_sql）只露字段名，
	// 值不会进提示——不过值本来就是用户自己写的，这里只是保持「只报名字」的统一做法。
	// description 沿用上面「数据源 / 组」那一栏已登记的同名键；它的两个前身
	// title / reason 仍登记：老调用方还在带，提示语要能报出名字。
	"datasource_id": {}, "database": {}, "title": {}, "reason": {},
	"sql_text": {}, "rollback_sql": {},
	// 批次提交的语句列表（每项是 sql_text / rollback_sql），同样只报名字。
	"statements": {},
}

// isPublicField 判断该 JSON 字段名是否允许出现在响应里。
func isPublicField(name string) bool {
	_, ok := publicFieldNames[name]
	return ok
}

// publicFieldName 把 Go 结构体字段名映射成白名单内的 JSON 字段名。
//
// 查 tag 而不是硬编码 structField→json 映射：字段改名后这边不用跟着改。
// 返回 ok=false 表示「这个字段不该对外露出名字」，由调用方降级处理。
func publicFieldName(structField string) (string, bool) {
	types := []reflect.Type{
		reflect.TypeOf(createUserReq{}),
		reflect.TypeOf(updateUserReq{}),
		reflect.TypeOf(groupReq{}),
		reflect.TypeOf(changeOwnPasswordReq{}),
		reflect.TypeOf(createChangeTicketReq{}),
	}
	for _, t := range types {
		f, ok := t.FieldByName(structField)
		if !ok {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			return "", false
		}
		name, _, _ := strings.Cut(tag, ",")
		if !isPublicField(name) {
			return "", false
		}
		return name, true
	}
	return "", false
}

// writeStoreError 把 store 层的哨兵错误映射成 HTTP 状态码。
//
// 分档依据是「调用方该怎么处理」而不是「技术上哪里错了」：
//   - 404：目标资源不存在，换个 id 再来
//   - 409：资源存在，但当前状态不允许这个操作（已删除、最后一名超管、重名）
//   - 503：并发冲突下的暂时忙，等一会儿重试
//   - 500：我们自己出问题了，且响应体里不能带内部细节
//
// 关于错误文案的语言，本项目按「这个错误的文本是否原本就写给用户看」分四类，
// 不要机械统一成某一种写法（会二选一地弄坏某一类）：
//
//  1. 主动拼给用户看的业务提示（用户名已占用、只剩最后一名超管……）
//     → 写中文常量，直接回显。本函数 switch 里的分支属于这一类。
//  2. 驱动 / 数据库的原始错误（SQL 语法错、Mongo 管道不合法、连接失败）
//     → **保留原文**，因为那正是用户排错所需；但要经
//     conn_test_handler.go 里 friendlyConnError 那种「分类后附加可读说明」
//     的处理，而不是原样透传。注意那套样板是「消费英文」，不是「保留原文」。
//  3. 我们自己代码层的故障（panic 恢复、内部 invariant 失败）
//     → 必须有中文同类（"internal error"），不能把 Go 的 panic 文本回给前端。
//  4. 认证类失败（登录、令牌）
//     → 保持英文，且刻意不区分「用户不存在」与「密码错」，避免被用来枚举账号。
//
// 判据的落点：能回显的前提是「文本里不含内部标识符」（结构体名、表名、
// SQLSTATE）。binding 错误、不必回显的 store 错误都走过脱敏，
// 所以 writeBindError 输出的是白名单内的 JSON 字段名。
func writeStoreError(c *gin.Context, err error) {
	// 客户端主动取消（关标签页、切页面）时不该记 5xx。
	// 用 c.Abort 而不是 c.JSON：连接已断，写 body 只会产生
	// "write on hijacked connection" 这类噪声日志。
	if errors.Is(err, context.Canceled) {
		c.Abort()
		return
	}

	switch {
	case errors.Is(err, store.ErrUserNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "用户不存在或已被删除"})
	case errors.Is(err, store.ErrGroupNotFound):
		// 与 ErrGroupMissing 刻意区分：这里是「对着一个已删的组直接操作」，
		// 用户该做的是返回列表刷新；而 GroupMissing 是「表单里带了个已删的组」，
		// 该做的是重开组下拉重选。文案相同会让用户不知道点哪儿。
		c.JSON(http.StatusNotFound, gin.H{"error": "该用户组已被删除或不存在"})
	case errors.Is(err, store.ErrGroupMissing):
		c.JSON(http.StatusNotFound, gin.H{"error": "你选择的用户组已不存在，请刷新后重新选择"})
	case errors.Is(err, store.ErrUsernameTaken):
		c.JSON(http.StatusConflict, gin.H{"error": "用户名已被占用，请换一个"})
	case errors.Is(err, store.ErrGroupNameTaken):
		c.JSON(http.StatusConflict, gin.H{"error": "组名已被占用，请换一个"})
	case errors.Is(err, store.ErrUserDeleted):
		c.JSON(http.StatusConflict, gin.H{"error": "该账号已被删除，无法再修改"})
	case errors.Is(err, store.ErrLastSuperAdmin):
		c.JSON(http.StatusConflict, gin.H{"error": "不能移除最后一名可用的超级管理员"})
	case errors.Is(err, store.ErrAccountBusy):
		// 等超管集合锁超时。用 503 而不是 500：这不是服务坏了，
		// 是并发冲突下的暂时忙，调用方等一会儿重试即可。
		// 也不能用 429——那表示「你请求太频繁」，而这里是内部串行锁竞争。
		c.Header("Retry-After", "1")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "账号管理操作繁忙，请稍后重试"})
	default:
		// 绝不把内部错误原文返回：err.Error() 可能包含 SQL 片段、表名、
		// 驱动层的连接串信息。前端展示「操作失败，请查看服务端日志」足够，
		// 真实原因留给服务端日志。
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
	}
}
