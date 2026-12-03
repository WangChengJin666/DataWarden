package httpapi

import (
	"context"
	"log"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/notify"
)

// notifyDeps 是通知依赖，由 NewRouter 注入，与 auditDeps 同一形态：
// 只在启动时赋值一次，运行期只读。
var notifyDeps struct {
	notifier notify.Notifier
	baseURL  string
}

// SetNotifier 由 NewRouter 调用。notifier 为 nil 表示没配渠道（不发）。
// baseURL 为空时通知里不带链接——宁可不给，也不要发出本机地址。
func SetNotifier(n notify.Notifier, baseURL string) {
	notifyDeps.notifier = n
	notifyDeps.baseURL = baseURL
}

// notifyEvent 投递一条通知并写审计。
//
// 三条硬规矩（改这里之前先读 AGENTS.md「阶段三」）：
//
//  1. **正文只放单据号、事件名、状态与链接**。SQL 正文、人名、数据源 host 与
//     账号一律不进消息体：群消息会被转发、截图、长期留存，平台管不到。
//     这里的 lines 由各调用点自己拼，所以每处都要按这条来写。
//  2. **不阻断业务**。notifier 在装配时已包成 Async（投递即返回），这里
//     再兜一层：投递本身出错（队列满）只写日志与审计，绝不影响响应。
//  3. **投递与否都留审计**。审计是事实，「这条通知发出去了没有」事后要能答。
//     正文只记事件名、单据号、结果，不记消息体。
//
// 用独立 ctx：调用点大多在审批 / 执行落库之后，请求 ctx 可能已经取消，
// 而「审批成功但没通知到」正是最需要留痕的情况。
func notifyEvent(c *gin.Context, source, typ string, lines []string, path string, query map[string]string, detail map[string]any) {
	n := notifyDeps.notifier
	if n == nil {
		return
	}
	ev := notify.Event{
		Source: source,
		Type:   typ,
		Title:  notifyTitle(typ),
		Lines:  lines,
		URL:    notify.Link(notifyDeps.baseURL, path, query),
	}

	ctx, cancel := context.WithTimeout(context.Background(), notifyDeliverTimeout)
	defer cancel()
	err := n.Notify(ctx, ev)

	actorID, actorName := int64(0), ""
	if c != nil {
		actorID, actorName, _ = currentUser(c)
	}
	rec := map[string]any{
		"event": typ,
		"ok":    err == nil,
	}
	for k, v := range detail {
		rec[k] = v
	}
	if err != nil {
		rec["error"] = err.Error()
		log.Printf("notify %s: %v", typ, err)
	}
	auditEventCtx(ctx, c, actorID, actorName, "notify.send", datasourceIDOf(detail), rec)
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
		return "【数据变更】工单审批通过，开始执行"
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
// 不含申请人姓名与申请理由：理由是申请人自己写的自由文本，可能带上业务背景、
// 甚至账号密码；群成员未必都该看到。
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
