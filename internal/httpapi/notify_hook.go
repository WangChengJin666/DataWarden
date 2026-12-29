package httpapi

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/notify"
)

// NotifyUserLookup 是通知正文里「把用户 id 换成名字」所需的最小存储能力。
//
// 只声明一个方法而不是复用 UserStore：通知是横切关注点，它只需要「这个人叫什么」，
// 声明整个账号管理接口会让测试替身不得不实现一堆用不到的方法，
// 也让「通知到底读了什么」在签名上看不出来。
//
// 由 store.UserStore 实现（Get 返回 model.UserView，含 Username 与 DisplayName）。
type NotifyUserLookup interface {
	Get(ctx context.Context, id int64) (*model.UserView, error)
}

var notifyUsers atomic.Pointer[NotifyUserLookup]

// SetNotifyUserLookup 由 NewRouter 装配。没装配时通知正文不带人名行——
// 宁可不带，也不要在审批路径上因为「查不到名字」把请求拖住或变成 500。
func SetNotifyUserLookup(l NotifyUserLookup) {
	if l == nil {
		notifyUsers.Store(nil)
		return
	}
	notifyUsers.Store(&l)
}

// notifyUserName 把用户 id 换成给人看的名字：优先姓名（display_name），
// 姓名为空时回落登录名（钉钉建出来的账号姓名可能还没补上）。
//
// 三条硬规矩：
//  1. **短超时**（复用 notifyLookupTimeout）：通知发生在审批 / 执行落库之后，
//     平台库一慢不能把已经生效的审批拖住。
//  2. **失败即空**：查不到（账号已删 / 库瞬断 / 没装配）都返回空串，
//     由 notify 侧过滤掉空行，消息仍然可读（还有单号与目标库）。
//  3. **只读展示名**：姓名不参与任何判定，这里也不会拿它做别的事。
func notifyUserName(id int64) string {
	if id <= 0 {
		return ""
	}
	p := notifyUsers.Load()
	if p == nil || *p == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyLookupTimeout)
	defer cancel()
	v, err := (*p).Get(ctx, id)
	if err != nil || v == nil {
		return ""
	}
	if n := strings.TrimSpace(v.DisplayName); n != "" {
		return n
	}
	return strings.TrimSpace(v.Username)
}

// applicantLine 是消息正文里的「申请人」行。查不到名字时返回空串（整行不发）。
func applicantLine(userID int64) string {
	if n := notifyUserName(userID); n != "" {
		return "申请人：" + n
	}
	return ""
}

// reviewerLine 是消息正文里的「审批人」行，只在审批类事件上出现。
func reviewerLine(userID int64) string {
	if n := notifyUserName(userID); n != "" {
		return "审批人：" + n
	}
	return ""
}

// isApprovalEvent 判断一个工单事件是不是「审批操作」。
//
// 只有审批动作才带审批人：执行结果（executed / failed / rolled_back…）是平台
// 或 DBA 触发的后续动作，那一行「审批人」对读消息的人没有增量信息，
// 而定时执行那条更是平台自己跑的——写上审批人反而会让人以为有人刚点过。
func isApprovalEvent(typ string) bool {
	switch typ {
	case "change.approve", "change.approve_deferred", "change.reject":
		return true
	}
	return false
}

// notifyDep 是通知依赖的一个不可变快照。
//
// 早先用普通 struct 装 notifier + baseURL，注释写「运行期只读」——
// 配置搬到页面之后这句话就不成立了：保存配置会在运行期改写 baseURL，
// 与审批路径上的并发读构成 data race（string 头是 ptr+len，撕裂读理论上
// 能读到不配套的一对）。改成 atomic.Pointer 存整个快照，
// 「换配置」与「读配置」不会再看到半新半旧的组合。
type notifyDep struct {
	notifier notify.Notifier
	baseURL  string
}

var notifyDeps atomic.Pointer[notifyDep]

func init() {
	notifyDeps.Store(&notifyDep{})
}

// SetNotifier 由 NewRouter 调用。notifier 为 nil 表示没配渠道（不发）。
// baseURL 为空时通知里不带链接——宁可不给，也不要发出本机地址。
func SetNotifier(n notify.Notifier, baseURL string) {
	notifyDeps.Store(&notifyDep{notifier: n, baseURL: baseURL})
}

// SetBaseURL 在**运行期**更新平台对外地址（配置页保存后调用）。
//
// 只改 baseURL、不碰 notifier：渠道的替换由 notify.Hub 负责，
// 链接的地址在这里。整体换快照保证并发读不会读到「新渠道 + 旧地址」。
func SetBaseURL(baseURL string) {
	for {
		cur := notifyDeps.Load()
		next := &notifyDep{notifier: cur.notifier, baseURL: baseURL}
		if notifyDeps.CompareAndSwap(cur, next) {
			return
		}
	}
}

// Safe 把通知器包成「永不 panic、永不阻塞调用方」的实现。
//
// 为什么需要这层：通知是在**审批请求路径**上投递的，而审批已经落库、
// 语句可能已经开始执行了。这时如果通知链路 panic，gin.Recovery 会把请求
// 收成 500 —— 审批人看到「失败」会再点一次通过（第二次会 409 或触发重跑），
// 而实际上第一次已经生效。用户看到的那个 500 栈就是这类问题的样子。
//
// 因此这里不是「防御性编程」，而是**必须的边界**：任何一条从通知里冒出来的
// panic 都只能变成一条日志，不能变成对审批结果的影响。
func Safe(n notify.Notifier) notify.Notifier {
	if n == nil {
		return nil
	}
	return safeNotifier{inner: n}
}

type safeNotifier struct{ inner notify.Notifier }

func (s safeNotifier) Name() string { return s.inner.Name() }

func (s safeNotifier) Notify(ctx context.Context, e notify.Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("通知渠道 panic（已拦截，不影响业务）: %v", r)
		}
	}()
	return s.inner.Notify(ctx, e)
}

// notifyEvent 投递一条通知并写审计。
//
// 三条硬规矩（改这里之前先读 AGENTS.md「阶段三」）：
//
//  1. **正文只放单据号、事件名、状态、链接与人名**。SQL 正文、变更说明、申请理由、
//     数据源 host 与账号一律不进消息体：群消息会被转发、截图、长期留存，平台管不到。
//     这里的 lines 由各调用点自己拼，所以每处都要按这条来写。
//     申请人 / 审批人**是**要带的（见 applicantLine / reviewerLine 的注释）：
//     群里只看得到单号时，没人知道该找谁；姓名只是展示名，不参与任何判定。
//  2. **不阻断业务**。notifier 在装配时已包成 Async（投递即返回），这里
//     再兜一层：投递本身出错（队列满）只写日志与审计，绝不影响响应。
//  3. **投递与否都留审计**。审计是事实，「这条通知发出去了没有」事后要能答。
//     正文只记事件名、单据号、结果，不记消息体。
//
// applicantID / reviewerID 是**必填参数**而不是可选：编译期逼每个调用点想清楚
// 「这条消息里该出现谁」。reviewerID 传 0 表示这条不是审批动作（提交 / 执行结果）。
//
// 用独立 ctx：调用点大多在审批 / 执行落库之后，请求 ctx 可能已经取消，
// 而「审批成功但没通知到」正是最需要留痕的情况。
func notifyEvent(c *gin.Context, source, typ string, lines []string, path string, query map[string]string,
	detail map[string]any, applicantID, reviewerID int64) {
	notifyEventAs(c, actorIDOf(c), actorNameOf(c), source, typ, lines, path, query, detail, applicantID, reviewerID)
}

// notifyEventAs 是 notifyEvent 的「自己给操作人」版本。
//
// 为什么需要它：MCP 那条入口没有 *gin.Context（工具只拿得到 context.Context
// 里的 Identity），而 audit 的 actor 又是必填的。把 actor 与 ctx 挪成显式参数，
// 两条入口就能共用同一段投递 + 审计逻辑，而不是在 mcp_handler 里另抄一份——
// 抄一份的后果是「网页发的消息有链接、MCP 发的没有」这类不对称，很难被发现。
//
// c 允许为 nil（MCP 入口没有 gin 上下文）：此时 ip / ua / role 落空串。
// 这个「允许 nil」在 auditEventCtx 里必须真的判空，否则 panic 会被它的
// recover 吞成一行日志，表现为审计静默丢失。
func notifyEventAs(c *gin.Context, actorID int64, actorName string,
	source, typ string, lines []string, path string, query map[string]string,
	detail map[string]any, applicantID, reviewerID int64) {
	dep := notifyDeps.Load()
	n := dep.notifier
	if n == nil {
		return
	}
	// 最后一层保险：连链接拼装 / 审计细节都包进来。宁可少一条通知与一条审计，
	// 也不能让审批请求因为「通知写错了」而 500（见 Safe 的注释）。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("notify %s: recovered panic (ignored): %v", typ, r)
		}
	}()
	// 人名行在这里统一拼，而不是让每个调用点自己 append：
	// 「申请人 / 审批人」是所有事件共有的字段，散在 7 个调用点里必然有人漏，
	// 而漏掉不会有任何测试变红（消息照发，只是少一行）。
	//
	// 复制一份再 append：调用点传进来的切片可能是它自己 append 出来的，
	// 直接 append 会顺手改到别处（notifyChange 的注释里已经踩过这个坑）。
	body := make([]string, 0, len(lines)+2)
	body = append(body, lines...)
	body = append(body, applicantLine(applicantID), reviewerLine(reviewerID))

	ev := notify.Event{
		Source: source,
		Type:   typ,
		Title:  notifyTitle(typ),
		Lines:  body,
		URL:    notify.Link(dep.baseURL, path, query),
	}

	dctx, dcancel := context.WithTimeout(context.Background(), notifyDeliverTimeout)
	defer dcancel()
	err := n.Notify(dctx, ev)

	rec := map[string]any{
		"event": typ,
		"ok":    err == nil,
	}
	for k, v := range detail {
		rec[k] = v
	}
	// 来源入口必须补齐：审计页的「来源入口」筛选是 detail->>'source' 精确
	// 匹配（store/audit_store.go），缺键 = 两个入口下都不命中。MCP 路径的
	// 调用点显式写了 source:"mcp"，网页调用点（工单 / 授权 / 流转）一个都
	// 没写——按「来源 = 网页」筛时网页触发的通知会整批消失，让人误以为通知
	// 全是 AI 触发的。调用方显式写了就不覆盖。
	if _, ok := rec["source"]; !ok {
		rec["source"] = "web"
	}
	if err != nil {
		rec["error"] = err.Error()
		log.Printf("notify %s: %v", typ, err)
	}
	actx, acancel := auditCtx()
	defer acancel()
	auditEventCtx(actx, c, actorID, actorName, "notify.send", datasourceIDOf(detail), rec)
}

// auditCtx 给 notify.send 审计单独开一个 ctx。
//
// **不能复用投递用的那个 ctx**：它只有 3 秒，是给「入队」花的预算；
// 一旦投递本身耗掉大半（同步渠道 / 渠道关闭 + 重试），紧接着写审计时
// 这个 ctx 已过期，pgx 立刻返回 context canceled，而审计失败是被吞掉的——
// 「这条通知没发出去」这个最该留痕的场景，恰好最可能写不进审计。
// 投递超时与审计写入超时是两件事，各用各的。
func auditCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), notifyAuditTimeout)
}

// notifyAuditTimeout 是 notify.send 审计的写入上限。
//
// 取 3 秒而不是工单侧 audit 的 10 秒：notifyEvent 是**同步**调用，且发生在
// 审批 / 执行落库之后、响应返回之前；一次审批最多三条通知（approve + 结果
// + deferred），10 秒 × 3 会把「通知不能拖慢业务」这条硬约束反向突破。
// 审计丢了只影响可观测性，拖慢审批会诱发重复操作，取舍明确。
const notifyAuditTimeout = 3 * time.Second

func actorIDOf(c *gin.Context) int64 {
	if c == nil {
		return 0
	}
	id, _, _ := currentUser(c)
	return id
}

func actorNameOf(c *gin.Context) string {
	if c == nil {
		return ""
	}
	_, name, _ := currentUser(c)
	return name
}

// notifyDeliverTimeout 是「投递到队列」的上限。真正的发送在 Async 的后台协程里，
// 这里等的是入队，正常情况下是微秒级；给 3 秒是为了让被包成同步实现的
// 测试替身（以及将来某个同步渠道）也不至于挂住请求。
const notifyDeliverTimeout = 3 * time.Second

// datasourceIDOf 从审计明细里取数据源 id，让 notify.send 的 object 与
// 同一条业务链路（如 change.approve）对得上，事后按 object 查能串起来。
func datasourceIDOf(detail map[string]any) int64 {
	switch v := detail["datasource_id"].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

// notifyTitle 是消息首行。事件名 → 人话。
//
// 写成查表而不是在每个调用点各拼一句：同一类事件（submit / approve / reject）
// 在授权与工单两边应该有同一种说法，否则群里几条消息风格各异。
func notifyTitle(typ string) string {
	switch typ {
	case "grant.submit":
		return "【授权申请】有待审批的新申请"
	case "grant.approve":
		return "【授权申请】审批通过"
	case "grant.reject":
		return "【授权申请】已驳回"
	case "change.submit":
		return "【数据变更】有待审批的新工单"
	case "change.approve":
		return "【数据变更】工单审批通过"
	// 审批通过但本次没执行（工单被占用 / 状态刚被改动 / 占位失败）：
	// 必须单独说一句「没有执行」，否则群里只看到「审批通过」，
	// 没人知道还得去点一次执行。
	case "change.approve_deferred":
		return "【数据变更】工单审批通过，但本次没有执行"
	case "change.reject":
		return "【数据变更】工单已驳回"
	case "change.executed":
		return "【数据变更】工单已执行完成"
	case "change.partial_failed":
		return "【数据变更】工单部分成功，需要处理"
	case "change.failed":
		return "【数据变更】工单执行失败，需要处理"
	case "change.rolled_back":
		return "【数据变更】工单已回滚"
	case "change.rollback_failed":
		return "【数据变更】工单回滚失败，需要处理"
	}
	return "【" + typ + "】"
}

// changeNotifyLines 拼工单类消息的正文。
//
// 只含：单据号、目标库、语句条数、结果状态与受影响行数。
// **不含**变更说明与 SQL：说明是给审批人在平台上看的，它经常包含业务口径与
// 客户名；SQL 更是原样带着表结构与数据特征。需要细节的人点链接回平台，
// 那里每看一次都有审计。
//
// datasourceName 允许为空（部分路径只拿到了 id），空值由 notify 侧过滤掉。
func changeNotifyLines(ticketID int64, dsName, database string, statements int, status model.ChangeTicketStatus, affected int64) []string {
	lines := []string{
		"工单：#" + strconv.FormatInt(ticketID, 10),
		"数据源：" + dsName,
		"目标库：" + database,
		"语句：" + strconv.Itoa(statements) + " 条",
	}
	if status != "" {
		lines = append(lines, "状态："+changeStatusText(status))
	}
	if affected > 0 {
		lines = append(lines, "受影响行数："+strconv.FormatInt(affected, 10))
	}
	return lines
}

// grantNotifyLines 拼授权申请类消息的正文。
//
// 不含申请理由：理由是申请人自己写的自由文本，可能带上业务背景、
// 甚至账号密码；群成员未必都该看到。申请人姓名由 notifyEvent 统一补。
func grantNotifyLines(requestID int64, dsName string, days int, canExport bool) []string {
	lines := []string{
		"申请单：#" + strconv.FormatInt(requestID, 10),
		"数据源：" + dsName,
		"有效期：" + strconv.Itoa(days) + " 天",
	}
	if canExport {
		// 导出是数据外带能力，审批人必须看见它——这条不是装饰。
		lines = append(lines, "诉求：含**导出**权限")
	}
	return lines
}

// deliverChangeSubmitted 在「没有 gin.Context」的入口上投递「有新工单待审批」。
//
// 目前只有 MCP 的 submit_change_ticket 走这里（工具拿不到 gin.Context）。
// 抽出来的原因不是复用代码量，而是**口径一致**：消息正文、跳转链接、
// 审计动作三者必须与网页那一份逐字相同。若在 MCP 侧另拼一遍，
// 「网页发的带链接、MCP 发的不带」这类差异没有任何测试会报出来。
//
// actorID / actorName 必须是**真实的提交人**，不能图省事传 0 或空串：
// notify.send 审计靠它与同一张单子的 change.submit 对上人。早先这里写死
// -1，审计页上那条通知记录挂在「系统」名下，按人根本查不出是谁触发的。
func deliverChangeSubmitted(actorID int64, actorName string, res *BuildTicketResult) {
	if res == nil {
		return
	}
	// detail 里带 source=mcp：审计里要能区分「这条通知是网页提的单触发的
	// 还是脚本提的单触发的」。放进 detail 而不是另加一个参数——多一个
	// 与 detail 并列的 map 只会让 10 个参数的函数更容易错位。
	detail := changeTicketSubmitDetail(res)
	detail["source"] = "mcp"
	// 申请人就是提单人自己；这条是提交事件，没有审批人。
	notifyEventAs(nil, actorID, actorName,
		"change", "change.submit",
		changeTicketSubmitLines(res),
		"/changes/review", map[string]string{"ticket": itoaInt64(res.TicketID)},
		detail, actorID, 0)
}

// deliverGrantSubmitted 在「没有 gin.Context」的入口上投递「有新授权申请待审批」。
//
// 目前只有 MCP 的 request_grant 走这里（工具拿不到 gin.Context）。
// 与 deliverChangeSubmitted 同一理由：正文、跳转链接、审计动作三者必须与
// 网页那一份（GrantRequestHandler.Create）逐字相同，另拼一遍必然分叉。
//
// actorID / actorName 必须是真实申请人：notify.send 审计靠它与同一张申请单对上人。
// 申请人不带进 detail——人名行由 notifyEventAs 统一补，detail 里再放一份会分叉。
func deliverGrantSubmitted(actorID int64, actorName string, requestID int64, dsName string, dsID int64, days int, canExport bool) {
	notifyEventAs(nil, actorID, actorName,
		"grant", "grant.submit",
		grantNotifyLines(requestID, dsName, days, canExport),
		"/review", map[string]string{"request": itoaInt64(requestID)},
		// source=mcp：审计里要能区分这条通知是网页点的还是脚本触发的。
		map[string]any{"request_id": requestID, "datasource_id": dsID, "source": "mcp"},
		actorID, 0)
}

// changeTicketSubmitLines 是「新工单待审批」消息的正文。
//
// 网页与 MCP 两条入口共用一份：这两处各写一遍时，改了一处忘了另一处，
// 群里就会出现两种格式的消息，而没有任何测试会报出来。
//
// 流转产生的单子多一行来源：否则 DBA 群会收到两条一模一样的「新工单待审批」，
// 第二条没人知道为什么要再批一次——而「要不要把同一段变更再放行到生产」
// 恰恰是审批人最需要知道的那件事。
func changeTicketSubmitLines(res *BuildTicketResult) []string {
	if res == nil {
		return nil
	}
	lines := changeNotifyLines(res.TicketID, res.DatasourceName, res.Database,
		res.StatementCount, model.TicketPending, 0)
	if p := res.PromotedFrom; p != nil && p.TicketID > 0 {
		lines = append(lines, promoteSourceLine(p))
		if p.Suspect {
			// 与来源行并列成**独立一条**，不塞进来源行里。
			// 塞进去的话，频道把单条消息按换行折成卡片 / 一行一个气泡时，
			// 告警会跟着来源行一起被折进「来源：」那段的视觉从属位置，
			// 看着像是来源的补充说明，而不是「这张单可能是重复单」这件更要紧的事。
			lines = append(lines, promoteSuspectLine(p.TicketID))
		}
	}
	// 定时单要在提交通知里就标明执行时间：审批人据此决定先批哪张，
	// 而「凌晨 2 点执行」与「立即执行」的处理优先级完全不同。
	//
	// 提交时就已过点的要单独说：平台只补跑 24 小时以内的，更早的单
	// 审批通过后也不会自动执行。一律写「审批通过后自动执行」的话，
	// 一张前天提交、今天才被看到的单，群里会告诉审批人「批了就会跑」，
	// 而真相是批了还得有人点一次「执行」。
	if res.ScheduledAt != nil {
		lines = append(lines, scheduledSubmitLine(res.ScheduledAt, time.Now()))
	}
	return lines
}

// scheduledSubmitLine 是提交通知里的「执行时间」行。
//
// 按计划时间与 24 小时补跑窗口分三档，与 DueScheduled 的判据同源
// （窗口值是 store.ScheduledCatchUpWindow，不另抄数字）。
//
// now 由调用方传入：函数内部取两次时钟会让边界判定漂移几毫秒，
// 更麻烦的是边界值在测试里根本测不准——恰好 now-24h 的单会因为
// 「造数据用的 now」与「函数里取的 now」差几毫秒而随机落到两侧。
func scheduledSubmitLine(at *time.Time, now time.Time) string {
	label := "执行时间：定时 " + at.Format("2006-01-02 15:04")
	if at.After(now) {
		return label + "（审批通过后自动执行）"
	}
	if at.After(now.Add(-scheduleCatchUpWindow)) {
		// 已过点但还在补跑窗口内：审批通过后调度器会立刻补跑。
		//
		// 这一档刻意不写「若审批时已经出窗则需手动执行」：提交通知的读者
		// 是刚看到新单的人，他要判断的是「这张单急不急」；补一句依赖
		// 未来审批时刻的条件，反而让人以为现在就得动手。真正的处置
		// 指引在审批那一刻由 Approve 的四档给（那时才知道确切状态），
		// 也在下面出窗那一档单独给出。
		// 不写成「审批通过后由平台补跑」：这是一句绝对承诺，而计划时间可能
		// 在审批那一刻已经滑出 24h 窗口（提交与审批之间隔着几小时是常态），
		// 那时审批通过也不会补跑。改成带条件的表述——读者是刚看到新单的人，
		// 要判断的是「急不急」，而「若仍在窗口内」不会让他误以为现在就动手。
		return label + "（已到点，审批通过时若仍在补跑窗口内将由平台补跑）"
	}
	return label + "（已超过 24 小时补跑窗口，通过后需手动点「执行」）"
}

// changeApproveScheduledLines 是「审批通过了一张定时单」的群消息正文。
//
// 必须写清「到点才执行」。照搬立即执行那条的正文，群里看到「已通过」会
// 以为语句已经跑了——而这张单要到几小时后才动生产库。
//
// now 由调用方传入，而不是在这里各取一次时钟：Approve 要用同一个时刻
// 既生成群消息又分档出响应正文。两处各取一次 time.Now() 时，若正好
// 跨过 24h 补跑窗口边界，群消息会说「平台已接管」而正文回「请手动点
// 执行」——正是本函数注释里要消灭的那种自相矛盾。
//
// 三档与 Approve 的响应正文严格一致（见 change_ticket_handler.go 的定时分支）。
// 群消息和网页提示说的必须是同一件事：一边说「平台正在跑」、另一边说
// 「请手动点执行」，两个人都不知道该信哪个，最后往往是一起去点、撞占位 409。
func changeApproveScheduledLines(t *model.ChangeTicket, now time.Time) []string {
	lines := changeNotifyLines(t.ID, t.DatasourceName, t.Database, len(t.Items), model.TicketApproved, 0)
	at := t.ScheduledAt.Format("2006-01-02 15:04")
	// 档位由 approveScheduledBranch 统一判，与 Approve 的响应正文共用同一个
	// 判据：两处各写一套 switch 时，「两边一起改错」不会有任何用例变红。
	switch approveScheduledBranch(t, now) {
	case approveBranchClaimedExpired:
		// 已认领但计划时间早已出补跑窗口：那个非空的 fired_at 是
		// MarkScheduleMissed 写的，平台已放弃这一轮。
		lines = append(lines, "执行时间：定时 "+at+"（已超过 24 小时补跑窗口，平台不会自动执行，需手动点「执行」）")
	case approveBranchClaimed:
		// 已认领、仍在补跑窗口内。这一档绝不能说「需手动点执行」——
		// 点了必然撞上执行占位。措辞也刻意不含「手动」二字：带「无需手动」
		// 的句子照样会被一眼扫成操作指引，测试里用禁用词正则盯着这一条。
		//
		// 也不说「正在执行」：认领与开跑之间进程可能崩掉，那时这张单会停在
		// 原处最多 30 分钟（ReleaseStaleClaims 宽限）才被重新认领。说「已接管」
		// 既如实，又与响应正文（deferredScheduledFired）同一口径。
		lines = append(lines, "执行时间：定时 "+at+"（平台已接管，不需要再做任何操作）")
	case approveBranchFuture:
		lines = append(lines, "执行时间：定时 "+at+"（到点自动执行）")
	default:
		lines = append(lines, "执行时间：定时 "+at+"（已过，平台不会自动执行，需手动点「执行」）")
	}
	return lines
}

// promoteSourceLine 是流转单的来源行，网页 / MCP / 降级残留三条路径共用。
//
// 空环境名必须换成「未设置环境」再拼：EnvName 是 COALESCE(e.name, 空串) 的
// 结果，数据源没有环境标签时就是空串（新建数据源允许不选环境）。
// 原样拼进去会得到「从「」流转到「」」——审批人看到这句话会以为平台坏了。
func promoteSourceLine(p *PromotedFrom) string {
	return "来源：由工单 #" + strconv.FormatInt(p.TicketID, 10) +
		" 从「" + envDisplayName(p.EnvName) + "」流转到「" + envDisplayName(p.ToEnvName) + "」"
}

// promoteSuspectLine 是重复单的告警行，只在 Suspect 为真时出现。
//
// 这类单是并发流转撞车后**没能撤掉**的残留重复单，另一路已经成功流转过。
// 不标出来的话，群里的这条消息与正常流转单逐字相同，DBA 顺手一通过
// 就是在生产库上把同一段变更再放行一次。
func promoteSuspectLine(sourceTicketID int64) string {
	return "⚠ 这是重复单：这张工单可能已经被另一处流转过，" +
		"通过前请先核对原单 #" + strconv.FormatInt(sourceTicketID, 10) +
		" 与目标库的实际状态，避免同一段变更被执行两次。"
}

// envDisplayName 把空环境名换成占位说明。
//
// 只在**展示**处兜底：数据模型里 EnvName 为空仍是合法状态（没设环境标签），
// 落到审计与通知里则必须是给人看的话。
//
// 判空用 TrimSpace、返回值却是原串（不做 trim）：环境名首尾的空格是 DBA
// 自己填的，悄悄裁掉会让「我明明存的是 ' 生产 '」和通知里对不上账；
// 而全是空格的串在展示上等价于没填，必须走占位分支，否则会拼出
// 「从「   」流转到「生产」」。
func envDisplayName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "未设置环境"
	}
	return name
}

// firstSQL 取首条语句，供审计 detail 的 "sql" 字段使用。
//
// 用函数而不是 res.SQLList[0]：createTicket 成功返回时 SQLList 必非空，
// 但「必非空」是靠调用链的对称性推出来的，一个裸下标让这条不变量
// 以 panic 的形式失效（而 panic 在审计路径上会被 recover 吞成一行日志）。
func firstSQL(res *BuildTicketResult) string {
	if res == nil || len(res.SQLList) == 0 {
		return ""
	}
	return res.SQLList[0]
}

// changeTicketSubmitDetail 是 notify.send 审计的明细，两条入口同样共用。
func changeTicketSubmitDetail(res *BuildTicketResult) map[string]any {
	if res == nil {
		return map[string]any{}
	}
	return map[string]any{"ticket_id": res.TicketID, "datasource_id": res.DatasourceID}
}
