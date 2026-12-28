package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// Execute 手动执行一张 approved 的工单，或对 failed / partial_failed 的工单「继续执行」。
//
// 首跑存在的场景是：审批已落库但没执行（deferred），或进程在自动执行途中崩溃。
// 续跑存在的场景是：第 k 条失败停下了，DBA 核实后决定从这一条重跑。
// 两种入口由 store.BeginTicketExecute 的条件更新区分，handler 不用先判断。
func (h *ChangeTicketHandler) Execute(c *gin.Context) {
	uid, username, ok := h.requirePrivileged(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	existing, err := h.Tickets.Get(c.Request.Context(), id)
	if err != nil {
		writeChangeStoreError(c, err)
		return
	}
	h.respondTicket(c, h.runTicket(c, uid, username, existing, runExecute))
}

// Rollback 整单逆序回滚。不走审批，仅 DBA / superadmin。
func (h *ChangeTicketHandler) Rollback(c *gin.Context) {
	uid, username, ok := h.requirePrivileged(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	existing, err := h.Tickets.Get(c.Request.Context(), id)
	if err != nil {
		writeChangeStoreError(c, err)
		return
	}
	h.respondTicket(c, h.runTicket(c, uid, username, existing, runRollback))
}

// RecoverItem 把一条停在 executing 的子单推回 approved，供 DBA 重试。
//
// 场景只有一个：语句跑完了，结果没能写进子单表（见 runItem 里对 persistErr 的说明）。
// 这时执行、回滚、整单操作全都停在它这里，提示只会说「正在执行中」——
// 在引入这个入口之前，唯一的出口是重启服务。store 保证本进程没有人在执行它时才生效，
// 并顺手对停在 executing 的父单重算状态；推回时会在 exec_error 里留言提醒
// 「这条可能已经生效」，重新执行就是再跑一遍。
//
// 另一个用途：子单都不在 executing、只有父单停在 executing 时（见 recoverStuckTicket），
// 对任意一条点重置都会重算父单状态。
func (h *ChangeTicketHandler) RecoverItem(c *gin.Context) {
	uid, username, ok := h.requirePrivileged(c)
	if !ok {
		return
	}
	t, it, ok := h.itemOf(c)
	if !ok {
		return
	}
	// 与整单执行 / 回滚、SkipItemRollback 互斥：runTicket 全程持这把锁，
	// 持有期间一定有人在跑，下面「没有 executing 子单」的判断也就不会撞上正在跑的遍历。
	if !h.Tickets.LockTicket(t.ID) {
		c.JSON(http.StatusConflict, gin.H{"error": "该工单正在执行或回滚，请等它结束后再重置"})
		return
	}
	defer h.Tickets.UnlockTicket(t.ID)
	// 取到锁之后再读一次：锁之前读到的状态可能已经被上一轮操作改掉了。
	cur, gerr := h.freshGet(t.ID)
	if gerr != nil {
		log.Printf("change ticket %d reload before recover: %v", t.ID, gerr)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "读取工单失败，本次没有修改，请稍后重试"})
		return
	}
	if itemBySeq(cur, it.Seq) == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "工单里没有这一条语句"})
		return
	}
	done, err := h.Tickets.RecoverItem(c.Request.Context(), it.ID)
	if err != nil {
		writeChangeStoreError(c, err)
		return
	}
	if !done {
		if !h.recoverStuckTicket(c, uid, username, cur) {
			// 与 store 一致：本进程有人在执行它时不推回——这句不能说成「状态不对」。
			c.JSON(http.StatusConflict, gin.H{"error": "这条语句当前不在「执行中」，或正在被执行，请刷新后查看"})
		}
		return
	}
	auditEvent(c, uid, username, "change.recover", t.DatasourceID, map[string]any{
		"ticket_id": t.ID, "seq": it.Seq, "item_id": it.ID,
	})
	c.JSON(http.StatusOK, gin.H{"ticket_id": t.ID, "seq": it.Seq, "status": model.TicketApproved})
}

// recoverStuckTicket 是父单停在 executing、却没有任何子单在 executing 时的运行期出口，
// 返回是否已处理（已写响应）。成因：子单结果都已落库，只有父单的 FinishTicketExecute
// 没能写进去（见 runTicket 里对 persistErr 的说明）——这时没有任何子单可供 recover，
// 执行被「正在执行中」挡住，此前只能重启服务。持有工单锁时调用。
func (h *ChangeTicketHandler) recoverStuckTicket(c *gin.Context, uid int64, username string, t *model.ChangeTicket) bool {
	if t.Status != model.TicketExecuting {
		return false
	}
	for i := range t.Items {
		if t.Items[i].Status == model.TicketExecuting {
			return false
		}
	}
	// 不用请求 ctx：它可能已经快到期，而这条 UPDATE 正是把工单救回来的那一下。
	rctx, rcancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer rcancel()
	changed, err := h.Tickets.RefreshStatus(rctx, t.ID)
	if err != nil {
		log.Printf("change ticket %d refresh status: %v", t.ID, err)
		c.JSON(http.StatusConflict, gin.H{"error": "这条语句当前不在「执行中」，但工单状态重算没有写进去，请稍后再试；本次没有执行任何语句"})
		return true
	}
	if !changed {
		return false
	}
	auditEvent(c, uid, username, "change.recover", t.DatasourceID, map[string]any{
		"ticket_id": t.ID, "scope": "ticket",
	})
	body := gin.H{
		"ticket_id": t.ID,
		"scope":     "ticket",
		"message":   "这条语句不在「执行中」，没有改动它；工单之前停在「执行中」是因为父单状态没有记上，已按各条语句的结果重算。",
	}
	if fin, ferr := h.freshGet(t.ID); ferr == nil {
		body["status"] = fin.Status
	}
	c.JSON(http.StatusOK, body)
	return true
}

// skipRollbackDenied 是 SkipItemRollback 的拒绝文案（先判与 store 返回共用一句）。
const skipRollbackDenied = "只有「执行失败且结果未定」或「回滚失败且前向结果未定」的语句可以标记无需回滚，请刷新后查看"

// SkipItemRollback 由 DBA 标记「某条语句的前向结果核实未生效、无需回滚」。
//
// 针对的是这样的死状态：前向语句超时（failed + exec_unknown，其实没生效），逆序回滚
// 走到它时回滚语句必然报错（要删的列根本不存在）→ rollback_failed，之后每次整单回滚都
// 停在它这里，前序已生效的子单也跟着撤不掉。到目标库核实之后，DBA 用这个入口把
// 它标成 rolled_back，前序已生效的子单才能继续回滚。必须填写核实说明。
// 注意它不让工单继续往下执行：已回滚过的工单不能续跑，剩余语句要不要重新提交由申请人决定。
func (h *ChangeTicketHandler) SkipItemRollback(c *gin.Context) {
	uid, username, ok := h.requirePrivileged(c)
	if !ok {
		return
	}
	var req reviewReq
	_ = c.ShouldBindJSON(&req)
	req.Comment = strings.TrimSpace(req.Comment)
	if req.Comment == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "标记无需回滚必须填写核实说明（到目标库查了什么、为什么确认没有生效）"})
		return
	}
	// 它会被持久化进 rollback_error 并在详情里展示，与变更原因同口径限长。
	if len([]rune(req.Comment)) > 2000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "核实说明不超过 2000 字"})
		return
	}
	t, it, ok := h.itemOf(c)
	if !ok {
		return
	}
	// 它改的是**别人顺序判断的输入**（后序是否「可能仍生效」），所以与语句执行 / 回滚互斥：
	// 整单回滚正在跑时标记，会让它这一轮的最初判断与本轮结果对不上。
	if !h.Tickets.LockTicket(t.ID) {
		c.JSON(http.StatusConflict, gin.H{"error": "该工单正在执行或回滚，请等它结束后再标记"})
		return
	}
	defer h.Tickets.UnlockTicket(t.ID)
	// 取到锁之后再读一次：锁之前读到的状态可能已经被上一轮操作改掉了，
	// 而这次写的是「前向没生效」这种定性结论，不能建立在旧快照上。
	cur, gerr := h.freshGet(t.ID)
	if gerr != nil {
		// 读不到就不写：这次操作没有任何效果，不能让人以为已经标上了。
		log.Printf("change ticket %d reload before skip rollback: %v", t.ID, gerr)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "读取工单失败，本次没有修改，请稍后重试"})
		return
	}
	if fresh := itemBySeq(cur, it.Seq); fresh == nil || !skipRollbackAllowed(fresh) {
		c.JSON(http.StatusConflict, gin.H{"error": skipRollbackDenied})
		return
	}
	if err := h.Tickets.SkipItemRollback(c.Request.Context(), it.ID, uid, req.Comment); err != nil {
		if errors.Is(err, store.ErrTicketState) || errors.Is(err, store.ErrTicketNotFound) {
			c.JSON(http.StatusConflict, gin.H{"error": skipRollbackDenied})
			return
		}
		writeChangeStoreError(c, err)
		return
	}
	auditEvent(c, uid, username, "change.skip_rollback", t.DatasourceID, map[string]any{
		"ticket_id": t.ID, "seq": it.Seq, "item_id": it.ID, "comment": req.Comment,
	})
	c.JSON(http.StatusOK, gin.H{"ticket_id": t.ID, "seq": it.Seq, "status": model.TicketRolledBack})
}

// skipRollbackAllowed 与 store.SkipItemRollback 的 WHERE 同口径：只有「前向结果未定」
// 的 failed / rollback_failed 能被标记成无需回滚。handler 先判一次是为了给出
// 可读的理由（store 那边只回 ErrTicketState）。
func skipRollbackAllowed(it *model.ChangeTicketItem) bool {
	return it.ExecUnknown && (it.Status == model.TicketFailed || it.Status == model.TicketRollbackFailed)
}

// itemOf 解析路径里的父单 id 与子单 seq，返回父子单。父单 / 子单不存在都是 404。
func (h *ChangeTicketHandler) itemOf(c *gin.Context) (*model.ChangeTicket, *model.ChangeTicketItem, bool) {
	id, ok := parseID(c, "id")
	if !ok {
		return nil, nil, false
	}
	seq, ok := parseSeq(c, "seq")
	if !ok {
		return nil, nil, false
	}
	t, err := h.Tickets.Get(c.Request.Context(), id)
	if err != nil {
		writeChangeStoreError(c, err)
		return nil, nil, false
	}
	it := itemBySeq(t, seq)
	if it == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "工单里没有这一条语句"})
		return nil, nil, false
	}
	cp := *it
	return t, &cp, true
}

// itemBySeq 在父单的子单里按 seq 找一条。
func itemBySeq(t *model.ChangeTicket, seq int) *model.ChangeTicketItem {
	for i := range t.Items {
		if t.Items[i].Seq == seq {
			return &t.Items[i]
		}
	}
	return nil
}

// parseSeq 解析路径里大于 0 的序号。
func parseSeq(c *gin.Context, name string) (int, bool) {
	n, err := strconv.Atoi(c.Param(name))
	if err != nil || n <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid seq"})
		return 0, false
	}
	return n, true
}

// ticketOutcome 是工单级执行 / 回滚的结果。
//
// code 非 0 表示请求级错误（服务未配置、没抢到执行权、状态不符），
// 此时 body 无效、msg 是给用户看的提示。语句失败**不是**请求级错误，
// 它体现在 results[i].status / error 与 body.stopped 上。
type ticketOutcome struct {
	body gin.H
	code int
	msg  string
}

// runMode 说明 runTicket 是从哪条路径进来的。
type runMode int

const (
	// runExecute：DBA 对工单手动点「执行」/「继续执行」。
	runExecute runMode = iota
	// runAfterApprove：审批刚刚落库，紧接着自动执行。没占到时审批已经生效，
	// 不能回「工单已被处理」——那会让审批人以为没批上、再点一次通过。
	runAfterApprove
	// runRollback：整单回滚。
	runRollback
	// runScheduled：后台调度器到点触发的执行。**没有 gin 上下文**，
	// 操作人是系统身份（uid=0 / "system:scheduler"）。
	//
	// 与 runAfterApprove 的区别：没人守在页面上等结果，所以占位失败时
	// 不能走 deferred 那一套「审批人请这样继续」的口径——那是在对一个
	// 不存在的页面说话。唯一的上游是调度器，它只需要知道「本次有没有执行」，
	// 所以没抢到锁一律按请求级错误返回（code 非 0）。
	runScheduled
)

// 定时执行的操作人身份。uid=0 不是任何真实用户，避免把系统动作
// 记到某个 DBA 头上（事后追责时那个人会一脸茫然）。
//
// 0 是安全的：app_user.id 是 BIGSERIAL，从 1 起分配；审计表的
// actor_id 是 BIGINT NOT NULL DEFAULT 0 且**不挂外键**（见 0001 / 0021），
// 工单子表也不记录执行人 id（只有 rollback_by，定时路径不会写）。
const (
	scheduledActorID   int64 = 0
	scheduledActorName       = "system:scheduler"
)

// runTicket 是工单级编排：父单占位 → 按 seq（回滚为逆序）逐条调 runItem → 父单落结果。
//
// 整张工单在一个请求里串行跑：每条语句的上限是 execTimeout（runItem 内各自计时），
// 调用方的 HTTP 超时必须按条数放大（前端已按 10 分钟 × 条数设置）；
// 即便超时断开，已执行子单的状态与审计都已落库，刷新即可看到进度。
// 不是事务：第 3 条失败时前 2 条已经在目标库生效。所以策略是**停下并自动回滚**
// 此前已生效的语句（见 rollbackItems 与循环里的 autoRollback）——后面的语句多半依赖
// 前面的结果，强行往下跑只会制造更多需要回滚的改动；留一张「改了一半」的工单等人
// 决定，不如当场撤干净，申请人修正后重新提交。
//
// 自动回滚只对「确定执行失败」的子单做：占位没确认、状态没记上这两种情况下子单在表里
// 可能仍是 executing，回滚会被顺序约束挡住，照旧停下并提示手动整单回滚 / 重置。
//
// **c 可以为 nil**（runScheduled 路径）：所有写审计 / 通知的调用都走
// auditEventCtx / notifyEventAs，两者都已显式判空 c。新增任何读 c 的代码
// 时必须在 nil 分支下也成立。
func (h *ChangeTicketHandler) runTicket(c *gin.Context, uid int64, username string, t *model.ChangeTicket, mode runMode) ticketOutcome {
	rollback := mode == runRollback
	// 定时路径没有 gin 上下文，用系统身份填 uid / username。
	// 这两项会落进审计的 actor（与通知的 actor：notifyChange 传 c=nil 时
	// actorIDOf/actorNameOf 也回落成 0 / 空串，这里再补一次是为了让
	// change.execute 审计的 actor 对得上），出现「操作人 0」是预期的，
	// 靠审计 detail 里的 trigger 解释来源。
	if mode == runScheduled {
		uid, username = scheduledActorID, scheduledActorName
	}
	if h.Service == nil || h.Factory == nil {
		return ticketOutcome{code: http.StatusServiceUnavailable, msg: "change ticket service not configured"}
	}

	// 整个执行期按工单占位。放在父单占位 UPDATE 之前：先占到 UPDATE 再发现
	// 工单被占，就得把已经改成 executing 的状态再改回去，没有干净的退路。
	if !h.Tickets.LockTicket(t.ID) {
		if mode == runAfterApprove {
			// 审批已经落库：说实话，并告诉审批人怎么继续。
			return h.deferredTicket(c, t, deferredTicketBusy)
		}
		// 定时路径与 runExecute 同口径：回 code 非 0，RunScheduled 据此返回 error。
		// 不能走 deferred——deferred 的 code 是 0，调度器会把「没抢到」当成「跑完了」。
		return ticketOutcome{code: http.StatusConflict, msg: "该工单正在执行或回滚，请等它结束后再试"}
	}
	defer h.Tickets.UnlockTicket(t.ID)

	// 父单占位用独立的短超时 ctx：它是平台库上的一条 UPDATE，不该吃语句执行的预算。
	bctx, bcancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer bcancel()
	var ok bool
	var err error
	if rollback {
		ok, err = h.Tickets.BeginTicketRollback(bctx, t.ID, uid)
	} else {
		ok, err = h.Tickets.BeginTicketExecute(bctx, t.ID)
	}
	if err != nil {
		if errors.Is(err, store.ErrTicketNotFound) {
			return ticketOutcome{code: http.StatusNotFound, msg: "工单不存在"}
		}
		if errors.Is(err, store.ErrTicketState) {
			return h.takenRun(t.ID)
		}
		// 走到这里 store 已经复核过占位状态（uncertain 时）并对不上：占位没有生效，
		// 语句没有执行。回 503 明说，并提醒工单可能仍显示为「执行中」——
		// 占位 UPDATE 的提交结果不确定、复核又读不到时，表里可能已经是 executing，
		// 那需要的是「重置为待执行」，而不是一直重试。
		log.Printf("change ticket %d begin: %v", t.ID, err)
		// 占位的提交结果不确定、复核又读不到时，表里可能已经是占位成功：先把父单落定。
		h.settleTicket(t.ID, uid, rollback, ticketBeginSettleNote)
		if mode == runAfterApprove {
			// 审批已经落库：回 200 + deferred，否则审批人会以为没批上再点一次通过。
			return h.deferredTicket(c, t, deferredTicketBegin)
		}
		if rollback {
			// 回滚占位只写 rollback_by、不改 status：工单不会显示「执行中」，
			// 「点重置」的指引不适用；rollback_at 仍为 NULL 时可再次整单回滚。
			return ticketOutcome{code: http.StatusServiceUnavailable,
				msg: "无法确认回滚占位，本次没有执行任何回滚语句，请稍后重试；若刷新后工单的可回滚状态异常，请先到目标库核实再操作"}
		}
		return ticketOutcome{code: http.StatusServiceUnavailable,
			msg: "无法确认执行占位，本次没有执行，请稍后重试；审批（如有）已经生效，不需要重新审批。" +
				"如果刷新后这张工单显示为「执行中」，可在「执行明细」里对任意一条语句点「重置」"}
	}
	if !ok {
		if mode == runAfterApprove {
			// 审批已落库而没占到：多半是工单状态刚被别人改动。重新读一次确认，不要凭猜。
			if cur, gerr := h.freshGet(t.ID); gerr == nil && cur.Status == model.TicketApproved {
				return h.deferredTicket(c, t, deferredTicketTaken)
			}
		}
		return h.takenRun(t.ID)
	}

	// 占位后再读一次：必须按**表里的真实状态**决定跳不跳过——跳过已执行的很正常，
	// 跳过「其实没记上、可能已经生效」的那条就是把真正的问题藏起来。
	cur, err := h.freshGet(t.ID)
	if err != nil {
		// 占位已经生效：不落父单结果就退出的话，父单停在执行中且一条语句都没跑，
		// 执行 / 重置 / 撤销全都走不通，只能重启。先落定再回。
		log.Printf("change ticket %d reload after claim: %v", t.ID, err)
		h.settleTicket(t.ID, uid, rollback, ticketSettleNote)
		return ticketOutcome{code: http.StatusServiceUnavailable,
			msg: "读取工单失败，本次没有执行任何语句，工单状态已恢复为可继续执行；若刷新后仍显示「执行中」，请联系管理员"}
	}
	items := cur.Items

	results := make([]gin.H, 0, len(items))
	stopped, stoppedMsg := false, ""
	stopSeq := 0
	rollbackUnknown := false
	var total int64
	autoRolledBack := false

	if rollback {
		rb := h.rollbackItems(c, uid, username, cur, items, &results, false)
		total, stopped, stoppedMsg, stopSeq, rollbackUnknown =
			rb.total, rb.stopped, rb.stoppedMsg, rb.stopSeq, rb.rollbackUnknown
	} else {
		// 正序：已执行的跳过（续跑 / 上次中途停下后再点），approved 的执行，
		// 其它状态不会变成 executed，后面的语句就轮不到执行，没有继续的意义。
		// （标签与 rollbackItems 里的逆序循环分开命名：Go 的标签是函数作用域，重名会编译失败。）
		// 语句执行失败时停下，**并自动回滚此前已生效的语句**（见下面的 autoRollback）。
		autoRollback := false
		loopExec:
		for i := range items {
			it := items[i]
			switch it.Status {
			case model.TicketExecuted:
				results = append(results, itemRow(&it, "skipped", true))
				continue
			case model.TicketApproved:
				// 直接执行（审批刚落库、崩溃后被推回、或续跑时从 failed 推回）。
			case model.TicketExecuting:
				// 多半是结果没记上、并没有人在执行：按「可整单回滚」去点只会得到「正在执行中」。
				results = append(results, itemErr(&it, fmt.Sprintf(
					"第 %d 条显示为「执行中」，无法按顺序继续，工单已停止；后面的语句没有执行。如果确认没有人在执行，可在「执行明细」里把它「重置为待执行」，再先到目标库核实", it.Seq)))
				stopped, stoppedMsg, stopSeq = true, ticketPersistStopped, it.Seq
				break loopExec
			default:
				results = append(results, itemErr(&it, fmt.Sprintf(
					"第 %d 条状态为「%s」，无法按顺序继续，工单已停止；后面的语句没有执行。已生效的改动可整单回滚，未执行的可撤销后重新提交",
					it.Seq, changeStatusText(it.Status))))
				stopped, stoppedMsg, stopSeq = true, ticketExecStopped, it.Seq
				break loopExec
			}
			o := h.runItem(c, uid, username, cur, &it, mode)
			results = append(results, itemResultRow(&it, o))
			total += rowAffected(o)
			switch {
			case o.code != 0:
				// 占位没确认 / 状态不符：这条在表里是什么状态不确定，不能盲目去回滚前面的。
				stopped, stoppedMsg, stopSeq = true, ticketExecStopped, it.Seq
			case o.body["persist_failed"] == true:
				// 先于「执行失败」判断：语句失败（或超时、结果未定）**并且**状态没记上时，
				// 表里这条是 executing 而不是 failed。此时整单回滚会被它挡住（顺序约束），
				// 自动回滚同样会被挡，所以只停下、按执行失败的文案提示「可整单回滚」，
				// DBA 照做会得到「正在执行中」——没有任何人在执行，等不到。
				stopped, stoppedMsg, stopSeq = true, ticketPersistStopped, it.Seq
			case o.body["status"] != model.TicketExecuted:
				// 执行失败：停，并把此前已生效的语句自动回滚。
				stopped, stoppedMsg, stopSeq = true, ticketExecStopped, it.Seq
				autoRollback = true
			}
			if stopped {
				break loopExec
			}
		}
		if autoRollback {
			// 自动回滚必须按**表里的真实状态**走：遍历用的 items 是执行前读的，
			// 刚执行成功的子单在里面还是 approved，拿它判断会被当成「没执行过」跳过。
			// 读不到就不回滚——回滚半截比不回滚更难收拾，按执行失败的文案引导手动整单回滚。
			fresh, ferr := h.freshGet(t.ID)
			if ferr != nil {
				log.Printf("change ticket %d reload before auto rollback: %v", t.ID, ferr)
			} else {
				autoRolledBack = true
				rb := h.rollbackItems(c, uid, username, fresh, fresh.Items, &results, true)
				rollbackUnknown = rollbackUnknown || rb.rollbackUnknown
				if rb.stopped {
					stoppedMsg = fmt.Sprintf("第 %d 条执行失败，已自动开始回滚此前已生效的语句，但回滚中途停止：%s（停在第 %d 条）。"+
						"按提示处理后可再次整单回滚（已回滚的会跳过）；后面的语句没有执行，修正后请重新提交",
						stopSeq, rb.stoppedMsg, rb.stopSeq)
				} else {
					stoppedMsg = fmt.Sprintf("第 %d 条执行失败，已自动回滚此前已生效的全部语句（逐条结果已标注「自动回滚」）；"+
						"后面的语句没有执行。这张工单已回滚、不能「继续执行」，修正后请重新提交", stopSeq)
				}
			}
		}
	}

	// 父单落结果。用独立的短超时 ctx，不与语句执行共用。
	fctx, fcancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer fcancel()
	var persistErr error
	if rollback {
		text := ""
		if stopped {
			text = fmt.Sprintf("%s（停在第 %d 条）", stoppedMsg, stopSeq)
		}
		persistErr = h.Tickets.FinishTicketRollback(fctx, t.ID, uid, total, text)
	} else {
		persistErr = h.Tickets.FinishTicketExecute(fctx, t.ID)
	}
	if persistErr != nil {
		// 落结果的失败只记日志并明说：语句已经在目标库执行了，这时回 500
		// 只会让人以为「没执行」而再点一次。
		log.Printf("change ticket %d finish: %v", t.ID, persistErr)
		stopped = true
		if rollback {
			stoppedMsg = "回滚语句已尝试执行，但工单的回滚状态没有记上，它当前仍显示为「已执行」。" +
				"逐条结果里已经标注了哪些没有记上；本次已执行的部分不会重复执行，" +
				"可以稍后再次对整张工单发起回滚补齐剩余部分，不要重试执行"
		} else {
			stoppedMsg = "语句已尝试执行，但工单状态没有记上，它当前仍显示为「执行中」。在状态落定前，执行、回滚都不会继续；" +
				"可在「执行明细」里对任意一条语句点「重置」，工单会按各条语句的结果重算状态；" +
				"重算前后都不要立即重试（重试会让语句再执行一次）"
		}
	}
	msg := "全部处理完成"
	if stopped {
		msg = stoppedMsg
	}
	body := gin.H{
		"ticket_id":        t.ID,
		"stopped":          stopped,
		"message":          msg,
		"results":          results,
		"affected_rows":    total,
		"persist_failed":   persistErr != nil,
		"rollback_unknown": rollbackUnknown,
		// 执行失败后平台自动回滚了此前已生效的语句：前端据此把结果行标成「自动回滚」，
		// 不与申请人主动点的整单回滚混淆。
		"auto_rollback": autoRolledBack,
	}
	if fin, gerr := h.freshGet(t.ID); gerr == nil {
		body["status"] = fin.Status
		// 通知 DBA 群的**最终结果**：执行是危险动作，做完了必须有人说一句。
		// 放在 freshGet 之后：只有真正落定的状态才值得通知，「落定失败」那条
		// 已经在 stoppedMsg 里让人去页面看，群里发一个「状态未知」只是噪音。
		//
		// 定时路径**只发** notifyScheduledRun，不再叠加 notifyRunResult：
		// 后者发的是一模一样的结果行，两条连在一起就是群里两条「已执行」——
		// 值班人第一反应是「跑了两遍」，而那是这张单最不该被怀疑的事。
		// 定时路径单独发一条并写明触发方式：群里看到「已执行」时，值班人需要
		// 知道这是平台按计划跑的，不是谁半夜点的。立即执行与审批后自动执行
		// 不重复发——它们本来就在人的注视下发生。
		if mode == runScheduled {
			h.notifyScheduledRun(fin, total)
		} else {
			h.notifyRunResult(c, fin, total)
		}
	}
	return ticketOutcome{body: body}
}

// notifyChangeTypeFor 把父单的最终状态映射成通知事件名。
//
// 只通知「有结论」的状态：executing（途中）、approved（等执行）不发——
// 前者在 execute 结束时会有结束事件，后者已由审批事件覆盖。
func notifyChangeTypeFor(s model.ChangeTicketStatus) (string, bool) {
	switch s {
	case model.TicketExecuted:
		return "change.executed", true
	case model.TicketPartialFailed:
		return "change.partial_failed", true
	case model.TicketFailed:
		return "change.failed", true
	case model.TicketRolledBack:
		return "change.rolled_back", true
	case model.TicketRollbackFailed:
		return "change.rollback_failed", true
	}
	return "", false
}

// notifyRunResult 是执行 / 回滚结束后的通知。total 是本次影响行数之和。
func (h *ChangeTicketHandler) notifyRunResult(c *gin.Context, t *model.ChangeTicket, total int64) {
	typ, ok := notifyChangeTypeFor(t.Status)
	if !ok {
		return
	}
	h.notifyChange(c, typ, t,
		changeNotifyLines(t.ID, t.DatasourceName, t.Database, len(t.Items), t.Status, total))
}

// notifyScheduledRun 是定时执行结束的群消息：在常规结果行上补一句触发方式，
// 并用系统身份投递（c 为 nil，走 notifyEventAs）。
//
// 为什么不用 notifyRunResult：它内部走 notifyChange(c, ...)，actor 取自 c；
// c 为 nil 时 actor 会落成空串，而这条消息的来源恰恰是该说清楚的那件事。
// 状态没有结论（极少见）时什么都不发，与 notifyRunResult 同口径——不发比
// 发一条「无类型」的记录好。
func (h *ChangeTicketHandler) notifyScheduledRun(t *model.ChangeTicket, total int64) {
	typ, ok := notifyChangeTypeFor(t.Status)
	if !ok {
		return
	}
	dsName := datasourceNameForNotify(h.Datasrc, t.DatasourceID, t.DatasourceName)
	lines := changeNotifyLines(t.ID, dsName, t.Database, len(t.Items), t.Status, total)
	lines = append(lines, "触发方式：定时任务")
	// trigger 同时进审计 detail：事后按 action=notify.send 查到这条时可以
	// 直接区分它与「有人手动执行后」的那条结果通知。
	//
	// 申请人照给（t.UserID）；审批人**不给**：这条是平台按计划自己跑的，
	// 写上审批人会让人以为有人刚刚点过（见 isApprovalEvent 的注释）。
	notifyEventAs(nil, scheduledActorID, scheduledActorName, "change", typ, lines,
		"/changes/review", map[string]string{"ticket": itoaInt64(t.ID)},
		map[string]any{"ticket_id": t.ID, "datasource_id": t.DatasourceID, "trigger": "scheduled"},
		t.UserID, 0)
}

// itemRow / itemErr / itemResultRow 把子单与结果拼成响应里的一行。
func itemRow(it *model.ChangeTicketItem, key string, v bool) gin.H {
	return gin.H{"item_id": it.ID, "seq": it.Seq, "status": it.Status, key: v}
}

func itemErr(it *model.ChangeTicketItem, msg string) gin.H {
	return gin.H{"item_id": it.ID, "seq": it.Seq, "status": it.Status, "error": msg}
}

func itemResultRow(it *model.ChangeTicketItem, o runOutcome) gin.H {
	if o.code != 0 {
		return gin.H{"item_id": it.ID, "seq": it.Seq, "status": it.Status, "error": o.msg}
	}
	row := gin.H{"item_id": it.ID}
	for k, v := range o.body {
		row[k] = v
	}
	return row
}

// rollbackSummary 是一轮逆序回滚（rollbackItems）的汇总。
type rollbackSummary struct {
	total           int64
	stopped         bool
	stoppedMsg      string
	stopSeq         int
	rollbackUnknown bool
}

// rollbackItems 按 seq **逆序**回滚 items 里可回滚的子单，整单回滚与「执行失败后的自动回滚」
// 共用这一套规则（markAuto 为 true 时结果行带上 auto_rollback 标记）。
//
// 逆序是必须的而不是偏好：第 2 条引用了第 1 条建出来的表，先回滚第 1 条
// 会让第 2 条的回滚语句报错。已经回滚过的跳过，没执行过的没有可回滚的内容也跳过——
// 所以中途失败后再点一次是安全的，不会重复回滚。
// 上次回滚失败的会再试一次：失败多半是因为当时后序的改动还在，逆序走到它时通常就能过了。
// 执行超时、结果未定的（failed 且 exec_unknown）不跳过：语句可能已经生效，
// 跳过它并回「全部完成」会让 DBA 以为整单撤干净了。普通的 failed 才是「没有可回滚的内容」。
//
// 调用方必须传**表里的真实状态**：按执行前的旧快照判断会把刚生效的子单当成「没执行过」。
func (h *ChangeTicketHandler) rollbackItems(c *gin.Context, uid int64, username string,
	t *model.ChangeTicket, items []model.ChangeTicketItem, results *[]gin.H, markAuto bool) rollbackSummary {
	var out rollbackSummary
	appendRow := func(row gin.H) {
		if markAuto {
			row["auto_rollback"] = true
		}
		*results = append(*results, row)
	}
loop:
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		switch it.Status {
		case model.TicketRolledBack:
			appendRow(itemRow(&it, "skipped", true))
			continue
		case model.TicketExecuted, model.TicketRollbackFailed:
			// 可回滚（后者是重试）。
		case model.TicketFailed:
			if !it.ExecUnknown {
				appendRow(itemRow(&it, "skipped", true))
				continue
			}
		case model.TicketExecuting:
			// 正在执行（多半是进程在执行途中崩溃、还没重启）：不是「没有可回滚的内容」，
			// 而是结果未定。标成跳过并回「全部处理完成」会让人以为整单已经撤干净了。
			appendRow(itemErr(&it, fmt.Sprintf(
				"第 %d 条正在执行中，结果未定，整单回滚已停止；请等它结束，或确认没有人在执行后在「执行明细」里把它「重置为待执行」，再先到目标库核实", it.Seq)))
			out.stopped, out.stoppedMsg, out.stopSeq = true, ticketRollbackStopped, it.Seq
			break loop
		default:
			appendRow(itemRow(&it, "skipped", true))
			continue
		}
		o := h.runItem(c, uid, username, t, &it, runRollback)
		appendRow(itemResultRow(&it, o))
		out.total += rowAffected(o)
		switch {
		case o.code != 0:
			out.stopped, out.stoppedMsg, out.stopSeq = true, ticketRollbackStopped, it.Seq
		case o.body["persist_failed"] == true:
			// 先于「没回滚成功」判断：回滚失败（含超时、结果未定）并且状态没记上时，
			// 表里这条仍是 executed，序号更小的一定回滚不了，与其让它在下一轮以
			// 「工单已被处理」停下，不如在这里说明真实原因。
			out.stopped, out.stoppedMsg, out.stopSeq = true, ticketRollbackPersistStopped, it.Seq
		case o.body["rollback_unknown"] == true:
			// 回滚语句超时、结果未定：这不是「回滚语句不适用」，不能引导去点「无需回滚」——
			// 撤回可能已经生效，标成「无需回滚」会把真实结果盖掉。
			out.stopped, out.stoppedMsg, out.stopSeq, out.rollbackUnknown = true, ticketRollbackUnknown, it.Seq, true
		case o.body["status"] != model.TicketRolledBack:
			if it.ExecUnknown {
				// 这条的前向语句结果未定。多半是它其实没生效（超时发生在锁等待阶段），
				// 回滚语句要删的东西根本不存在——再试多少次都一样，后序却卡在这里撤不掉。
				out.stopped, out.stoppedMsg, out.stopSeq = true, ticketRollbackNotApplicable, it.Seq
			} else {
				out.stopped, out.stoppedMsg, out.stopSeq = true, ticketRollbackStopped, it.Seq
			}
		}
		if out.stopped {
			break loop
		}
	}
	return out
}

func rowAffected(o runOutcome) int64 {
	if n, ok := o.body["affected_rows"].(int64); ok {
		return n
	}
	return 0
}

// deferredTicket：审批已生效但本次没有执行。回 200 而不是 409：
// 工单现在确实是 approved，照 409 的提示「刷新后查看」再点通过只会一直 409。
//
// 返回前**补一条 change.approve_deferred 通知**：审批通过的那条消息（在
// runTicket 之前发的）标题是「工单审批通过」，群里看到之后默认语句在跑；
// 而这里实际一条都没执行、需要人去点「执行」。不补这一条，群里就永远
// 停在一个「好像正在执行」的印象上，没人会去点。c 为 nil 时不发
// （测试里直接构造 outcome 的情形）。
func (h *ChangeTicketHandler) deferredTicket(c *gin.Context, t *model.ChangeTicket, why string) ticketOutcome {
	if c != nil {
		h.notifyDeferred(c, t, why)
	}
	return ticketOutcome{body: gin.H{
		"ticket_id": t.ID,
		"status":    model.TicketApproved,
		"deferred":  true,
		"stopped":   true,
		"error":     why,
	}}
}

// notifyDeferred 是「审批通过但没执行」的群消息。
//
// 只发一条短消息（单号 + 目标库 + 原因摘要），原因用固定措辞而不透传
// why 的全文：why 里有操作指引，适合页面不适合群聊。
func (h *ChangeTicketHandler) notifyDeferred(c *gin.Context, t *model.ChangeTicket, why string) {
	if t == nil {
		return
	}
	lines := []string{
		"工单：#" + strconv.FormatInt(t.ID, 10),
		"数据源：" + t.DatasourceName,
		"目标库：" + t.Database,
		"状态：已通过待执行（本次没有执行任何语句）",
	}
	lines = append(lines, deferredReasonLine(t, why, time.Now()))
	h.notifyChange(c, "change.approve_deferred", t, lines)
}

// deferredReasonLine 给出「已通过但没执行」的那一行原因。
//
// 抽成纯函数是为了能直接断言文案：这条消息发到群里就撤不回来，
// 而它最要紧的性质是**不能给错操作指引**——对一张还没到点的定时单
// 说「请手动点执行」，看到的人会去点，语句就提前跑了。
//
// 顺序不能调：`why` 里的两种状态竞争先判，它们说明「本想执行却没跑成」；
// 定时单是「本来就不该现在跑」，必须排在它们之后、兜底之前。
func deferredReasonLine(t *model.ChangeTicket, why string, now time.Time) string {
	switch {
	case strings.Contains(why, "正在执行或回滚"):
		return "原因：该工单正在被执行或回滚"
	case strings.Contains(why, "被别人改动"):
		return "原因：工单状态刚被别人改动"
	case t != nil && t.ScheduledAt != nil:
		// 与 Approve / 群消息共用 approveScheduledBranch，不在这里再判一次时间：
		// 单独判时间会对一张**已认领**的单说「需要手动点执行」，而点了必然
		// 撞上执行占位。当前这条分支在审批路径上不可达（Approve 已提前 return），
		// 但一旦将来普通路径接到定时单，就是同一类错误指引。
		switch approveScheduledBranch(t, now) {
		case approveBranchClaimed:
			return "原因：平台已接管这张定时单，不需要手动操作"
		case approveBranchClaimedExpired:
			return "原因：这张定时单已超过 24 小时补跑窗口，平台不会自动执行，需要手动点「执行」"
		case approveBranchFuture:
			return "原因：这张工单设置了定时执行，平台会在到点后自动执行，不需要手动操作"
		default:
			return "原因：计划执行时间已过，平台不会自动执行，需要手动点「执行」"
		}
	default:
		return "原因：自动执行没有开始，请在工单里手动点「执行」"
	}
}

const (
	deferredTicketBusy = "已审批通过，但本次没有执行：该工单正在被执行或回滚。" +
		"等它结束后，在列表里点「执行」即可继续，不需要重新审批"
	deferredTicketTaken = "已审批通过，但本次没有执行：工单状态刚刚被别人改动。" +
		"请刷新查看；若仍显示「待执行」，点「执行」即可继续，不需要重新审批"
	deferredTicketBegin = "审批已生效，但自动执行没有开始，本次没有执行任何语句，不需要重新审批。" +
		"请刷新查看工单状态：若显示「执行失败」或「待执行」，稍后由 DBA 在工单里手动执行"
	// 定时单在审批通过后的两条说法。future 说「到点会自动跑」，
	// past 说「已经不会自己跑了」——两者的处置完全相反，不能合并成一句。
	deferredScheduledFuture = "已审批通过。这张工单设置了定时执行，平台会在计划时间自动执行，" +
		"本次没有执行任何语句，也无需手动操作，不需要重新审批。"
	deferredScheduledPast = "已审批通过，但计划执行时间已过，平台不会自动执行；" +
		"确认要执行请点「执行」。"
	// deferredScheduledFired：调度器已经认领这张单（fired_at 非空），说明平台
	// 正在或已经在跑它。此时说「平台会在计划时间自动执行」是同义反复，
	// 而说「已过点、请点执行」是**错的**——点了会撞上占位回 409。
	// 这一档必须单独说「已经在处理了」，否则审批人会去点执行、然后看到报错
	// 以为审批没生效。
	//
	// 措辞刻意不出现「点执行」三个字：这一档的处置是「什么都别做」，
	// 而任何带「点执行」的句子（哪怕是「不需要再点执行」）都会被值班人
	// 一眼扫成操作指引。测试里用同一个禁用词正则盯着这一条。
	//
	// 「已认领」不等于「一定在跑」：认领与开跑之间进程可能崩掉，那时这张单
	// 会停在原处最多 30 分钟（调度器的 ReleaseStaleClaims 宽限），之后被
	// 重新认领。所以这里说「已经受理／已接管」并让人去看工单状态，而不是断言
	// 「正在跑」——一个人如果按「正在跑」去等，最长要白等半小时才知道它没动。
	// 反过来也不写「请点执行」：点了必然撞上执行占位。
	deferredScheduledFired = "已审批通过。平台已经受理这张定时单（计划时间已到，调度器已接管），" +
		"本次审批没有执行任何语句，也不需要再做任何操作；" +
		"执行结果请稍后刷新或在「我的工单」查看，若长时间没有变化请联系 DBA 核对。"
	// deferredScheduledMissed：fired_at 非空但计划时间早已出 24h 补跑窗口，
	// 说明这个非空的 fired_at 是 MarkScheduleMissed 写的——平台**已经放弃**
	// 这一轮，它永远不会再自动跑。
	//
	// 不能复用 fired 那一句：说「平台已经开始处理」会让审批人坐在那里
	// 等一个不会来的执行结果，而这张单其实躺着一动不动。
	// 也不能复用 past 那一句：那句的前提是「没人认领过」，而这里已经明确
	// 判过漏跑，直接说「平台不会自动执行」才是事实。
	deferredScheduledMissed = "已审批通过。这张定时单的计划时间已过去超过 24 小时，平台不会再自动执行，" +
		"本次审批也没有执行任何语句；确认要执行请点「执行」，不需要重新审批。"
)

// ticketSettleNote 是占位之后、遍历子单之前出错时写进父单回滚结果的说明。
const ticketSettleNote = "占位后读取工单失败，本次没有执行任何回滚语句"

// ticketBeginSettleNote 是占位提交结果不确定（Begin 出错、复核又读不到）时
// 写进父单回滚结果的说明：成因是占位没确认，不是读取失败。
const ticketBeginSettleNote = "无法确认回滚占位，本次没有执行任何回滚语句"

// settleTicket 在占位之后、遍历子单之前出错时落父单结果并解除占位（unlockClaim 在
// Finish* 里），避免父单停在执行中、没有任何子单可供重置的死状态。
//
// 用独立 ctx：此时平台库多半刚出过错，拿已经用过的 ctx 去写只会再失败一次。
// 落定失败只记日志——那就只能靠启动时的 RecoverStuck。
func (h *ChangeTicketHandler) settleTicket(id, uid int64, rollback bool, text string) {
	fctx, fcancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer fcancel()
	var err error
	if rollback {
		err = h.Tickets.FinishTicketRollback(fctx, id, uid, 0, text)
	} else {
		err = h.Tickets.FinishTicketExecute(fctx, id)
	}
	if err != nil {
		log.Printf("change ticket %d settle after claim: %v", id, err)
	}
}

// 工单中途停止时的说明。两种操作停下的含义不同：执行停在「后面的还没执行」，
// 回滚停在「序号更小的还没撤回」——后者再提示「可整单回滚」就成了循环指引。
const (
	ticketExecStopped = "中途已停止：后面的语句没有执行。已生效的改动可整单回滚；" +
		"核实并修正原因后，DBA 可「继续执行」从失败的这一条重跑，或由申请人撤销后重新提交"
	ticketRollbackStopped = "中途已停止：序号更小的语句尚未回滚。回滚失败多是因为后序的改动还在，修正原因后可再次整单回滚（已回滚的会跳过）"
	// 前向结果未定的语句回滚失败：回滚语句多半本来就不适用，再试也没用。
	ticketRollbackNotApplicable = "中途已停止：有一条语句的前向执行结果未定，它的回滚语句跑不通——很可能是前向语句其实没有生效，回滚语句要撤的东西不存在。" +
		"请先到目标库核实：确认没生效，就对它点「无需回滚」，之后可再次整单回滚（已回滚的会跳过）；已生效则修正原因后再试"
	// 语句已经在目标库跑过、工单状态却没写进去：后面的一定过不了顺序约束，
	// 而且再点一次会让语句重跑。
	ticketPersistStopped = "中途已停止：有一条语句已尝试执行，但结果没有记上，它当前显示为「执行中」。在它的状态落定之前，执行与整单回滚都不会继续；后面的语句没有处理。" +
		"可在「执行明细」里把它「重置为待执行」，先到目标库核实，不要直接重试（重试会让语句再执行一次）"
	ticketRollbackUnknown = "中途已停止：有一条语句的回滚执行超时，没有拿到目标库的结果——撤回可能已经生效，也可能没有。" +
		"请先到目标库核实，再决定是否继续回滚；不要把它标成「无需回滚」，那会盖掉真实结果"
	ticketRollbackPersistStopped = "中途已停止：有一条语句的回滚已尝试执行，但结果没有记上，它当前仍显示为「已执行」。它落定之前其余的都撤不了；后面的语句没有处理。" +
		"请先刷新确认它的状态，不要立即重试（重试会让回滚语句再执行一次）"
)

// takenRun 没占到父单执行权 / 回滚权。重新读一次状态，把「正在执行中」与「已被别人处理」分开说。
//
// 复读用全新的短超时 ctx：调用它时调用方的 bctx 预算多半已经被 Begin 吃掉，
// 拿它去读只会失败，然后退回「工单已被处理」——审批路径下正是要避免的那种回复。
func (h *ChangeTicketHandler) takenRun(id int64) ticketOutcome {
	cur, err := h.freshGet(id)
	if err != nil {
		return ticketOutcome{code: http.StatusConflict, msg: "工单已被处理或当前状态不允许该操作，请刷新后查看"}
	}
	switch cur.Status {
	case model.TicketExecuting:
		return ticketOutcome{code: http.StatusConflict, msg: "这张工单正在执行中，请等它结束后刷新查看结果，不要重复操作。" +
			"如果它长时间停在这里、且确认没有人在执行，可在「执行明细」里把仍在执行的语句「重置为待执行」，再先到目标库核实结果"}
	case model.TicketRolledBack, model.TicketRejected, model.TicketCanceled:
		return ticketOutcome{code: http.StatusConflict,
			msg: fmt.Sprintf("工单当前状态是「%s」，不能执行该操作，请刷新后查看", changeStatusText(cur.Status))}
	}
	return ticketOutcome{code: http.StatusConflict, msg: "工单已被处理或当前状态不允许该操作，请刷新后查看"}
}

// runOutcome 是一条子单执行 / 回滚的结果。
//
// code 非 0 表示请求级错误（没抢到执行权、状态不符），此时 body 无效、msg 是给用户看的提示。
// 语句失败**不是**请求级错误，它体现在 body.status（failed / rollback_failed）与 body.error 里。
type runOutcome struct {
	body gin.H
	code int
	msg  string
}

// runItem 是一条子单的执行与回滚共用的编排：抢占 → 连库执行 → 落结果 → 审计。
//
// 父单的占位、工单锁与遍历由 runTicket 负责，这里只管一条语句。
// body.status 是这条子单的最终状态；执行失败不会变成请求级错误，
// 而是作为子单结果（error）返回——审批人需要看到「通过成功但第 2 条执行失败」
// 这件事的完整信息，而不是一个 500。
func (h *ChangeTicketHandler) runItem(c *gin.Context, uid int64, username string, t *model.ChangeTicket, it *model.ChangeTicketItem, mode runMode) runOutcome {
	if h.Service == nil || h.Factory == nil {
		return runOutcome{code: http.StatusServiceUnavailable, msg: "change ticket service not configured"}
	}
	rollback := mode == runRollback

	// 执行不继承请求 ctx：审批人关页面不应中断一条正在跑的 DDL。每条语句各自计时。
	ctx, cancel := context.WithTimeout(context.Background(), h.execTimeout())
	defer cancel()

	// 占位用独立的短超时 ctx：占位是平台库上的一条 UPDATE，不该吃语句执行的预算，
	// 更不能被它连累——语句跑满超时后才轮不到它，但两者绑在一起就没有退路了。
	bctx, bcancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer bcancel()

	sqlText, action := it.SQLText, "change.execute"
	var ok bool
	var err error
	if rollback {
		sqlText, action = it.RollbackSQL, "change.rollback"
		ok, err = h.Tickets.BeginItemRollback(bctx, it.ID, uid)
	} else {
		ok, err = h.Tickets.BeginItemExecute(bctx, it.ID)
	}
	if err != nil {
		if errors.Is(err, store.ErrTicketNotFound) {
			return runOutcome{code: http.StatusNotFound, msg: "工单不存在"}
		}
		if errors.Is(err, store.ErrTicketState) {
			return runOutcome{code: http.StatusConflict, msg: "这一条语句的状态已变化，请刷新后查看"}
		}
		// store 已经复核过（并且会重试落库）：走到这里说明占位确实没有生效，语句没有执行。
		log.Printf("change ticket %d item %d begin: %v", t.ID, it.Seq, err)
		return runOutcome{code: http.StatusServiceUnavailable,
			msg: "无法确认这一条语句的执行占位，本次没有执行，请稍后重试；如刷新后它显示为「执行中」，请在「执行明细」里重置后再继续"}
	}
	if !ok {
		return runOutcome{code: http.StatusConflict, msg: "这一条语句当前状态不允许该操作，请刷新后查看"}
	}

	// 按数据源类型打开连接（SQL / Redis / MongoDB 三种形态，见 change_backend.go）。
	// 数据源类型与目标库都取自父单，而不是请求——执行阶段没有请求参数可用。
	var res changesvc.Result
	var execErr error
	var execOut changesvc.Outcome
	// notStarted：没能连上目标库（建连接失败，或 MySQL 的 USE 目标库失败），
	// 语句一条都没发出去。它与「语句跑了但报错」对外必须说清楚——
	// 后者才是批准人要去核实效果的那种。
	ds, dsErr := h.Datasrc.Get(ctx, t.DatasourceID)
	notStarted := dsErr != nil
	// 执行前再核一次 Redis 工单的 db 号：提交入口已归一成纯十进制，但存量工单、
	// 手工改库的值没人保证过。规范值与记录不一致就按「没有执行」停下——
	// 不能静默改成规范值去连（授权与快照记录的都是原串），也不能拿 "x/3"
	// 让 ParseDBIndex 取尾段去连。回滚不拦：数据已经改进去了，必须还能撤回。
	dbErr := checkTicketRedisDB(ds, dsErr, rollback, t.Database)
	// PostgreSQL 的目标 database 同样要在执行前核一次：存量工单这一列是空的，
	// 回落引导库等于把语句发到没打算改的库上（见 checkTicketPGDB）。
	pgErr := checkTicketPGDB(ds, dsErr, rollback, t.DBName)
	backend := changesvc.Backend{}
	// closeBackend 初始为 nil 而不是空函数：defer nil() 会 panic，
	// 而这段代码在「数据源读不到」时也必须能安全走完。
	var closeBackend func()
	openErr := dsErr
	if dbErr != nil {
		openErr = dbErr
	}
	if pgErr != nil {
		openErr = pgErr
	}
	snap := decodeSnapshot(it.Snapshot)
	if dsErr == nil && dbErr == nil && pgErr == nil {
		backend, closeBackend, openErr = (&ChangeBackend{
			SQL: h.Factory, SQLRollback: h.RollbackFactory, Redis: h.RedisFactory,
		}).Open(ds, t.Database, t.DBName, rollback)
		notStarted = openErr != nil
		execErr = openErr
	}
	if closeBackend != nil {
		defer closeBackend()
	}
	if openErr != nil {
		execErr = openErr
	}
	if execErr == nil {
		target := changesvc.Target{DatasourceID: ds.ID, Type: ds.Type, Database: t.Database}
		if rollback {
			// 回滚语句原样执行：不再重新推导（重新推导会以「现在的状态」为原值，
			// 回滚就变成了空操作）。这里也必须走执行路径的三条分派。
			execOut = h.Service.ExecuteRaw(ctx, target, &backend, sqlText)
		} else {
			execOut = h.Service.ExecuteChange(ctx, target, &backend, sqlText, snap)
		}
		res = changesvc.Result{
			AffectedRows:   execOut.Affected,
			ElapsedMs:      execOut.ElapsedMs,
			OutcomeUnknown: execOut.OutcomeUnknown,
		}
		execErr = execOut.Err
		if execErr != nil && !res.OutcomeUnknown && errors.Is(execErr, adapter.ErrTargetDatabase) {
			notStarted = true
		}
	}
	if execErr == nil && !rollback {
		// 必须在 FinishItemExecute 之后调用：UpdateItemRollback 的条件是 status = 'executed'，
		// 占位阶段表里还是 executing，提前写一定落 0 行（并被当成「状态不符」）。
		defer func(out changesvc.Outcome) {
			if dsErr == nil {
				h.saveGeneratedRollback(it.ID, out, snap)
			}
		}(execOut)
	}

	unknown := execErr != nil && res.OutcomeUnknown
	errText := ""
	if execErr != nil {
		errText = execErr.Error()
		if notStarted && dbErr == nil && pgErr == nil {
			// 没连上目标库：一条语句都没发出去，不能笼统地说「执行失败」让人去核实效果。
			errText = fmt.Sprintf("[没有执行] 没能连上目标库，语句没有发出去。请检查数据源配置与目标库是否存在。\n%s", errText)
		}
		if unknown {
			// 没拿到目标库的结果：不能报成普通的「执行失败」。普通的失败一定没生效，
			// 而这里改动可能已经落库（MySQL 的 DDL 会隐式提交），子单会记成 failed 但
			// 带上「结果未定」标记，允许回滚。
			// 回滚路径必须换一段话：对结果未定的回滚再点一次，不幂等的回滚语句
			// （SET v = v - 1、INSERT 回补）就是第二次改数据，不能引导用户「点回滚」。
			if rollback {
				errText = fmt.Sprintf("[结果未定] 回滚语句执行超时或被取消，没有拿到目标库的结果，撤回可能已经生效，也可能没有。"+
					"请先到目标库核实，再决定是否再次回滚；再次回滚会让回滚语句再执行一遍。\n%s", errText)
			} else {
				// 有自动回滚时引导「点回滚」；没有回滚语句（例如执行前就失败的子单）时
				// 不能让人去点一个不存在的东西，改成「到目标库核实后手工处理」。
				hasRollback := strings.TrimSpace(it.RollbackSQL) != ""
				hint := "如已生效且需要撤回，可对这张工单点「回滚」。"
				if !hasRollback {
					hint = "这一条没有可执行的回滚语句，核实后请直接在目标库处理。"
				}
				errText = fmt.Sprintf("[结果未定] 语句执行超时或被取消，没有拿到目标库的结果，改动可能已经生效"+
					"（例如 MySQL 的 DDL 会隐式提交）。请到目标库核实；%s\n%s", hint, errText)
			}
		}
		log.Printf("change ticket %d item %d %s failed: %v", t.ID, it.Seq, action, execErr)
	}
	// 落结果的失败只记日志：语句已经在目标库执行了，这时给审批人回 500
	// 只会让人以为「没执行」而再点一次。子单会停在 executing（回滚路径停在已占位），
	// store 已经用独立的 ctx 重试过一次；仍失败时运行期出口是「重置为待执行」（RecoverItem），
	// 或下次启动的 RecoverStuck，DBA 据此决定是否重试。
	//
	// 落库用独立的短超时 ctx，不与语句执行共用：语句跑满超时返回时
	// 原 ctx 已过期，共用的话落库必然失败——执行路径还能靠 RecoverStuck 救回，
	// 回滚路径则会卡在「已占位、未完成」上。
	fctx, fcancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer fcancel()
	var persistErr error
	if rollback {
		persistErr = h.Tickets.FinishItemRollback(fctx, it.ID, uid, res.AffectedRows, errText)
	} else {
		persistErr = h.Tickets.FinishItemExecute(fctx, it.ID, res.AffectedRows, res.ElapsedMs, errText, unknown)
	}
	if persistErr != nil {
		log.Printf("change ticket %d item %d finish %s: %v", t.ID, it.Seq, action, persistErr)
	}

	finalStatus := model.TicketExecuted
	switch {
	case rollback && errText != "":
		finalStatus = model.TicketRollbackFailed
	case rollback:
		finalStatus = model.TicketRolledBack
	case errText != "":
		finalStatus = model.TicketFailed
	}
	// 状态没记上时必须说出来：表里这条仍是 executing / executed（回滚占位还在），
	// 响应里却报「已执行 / 已回滚」的话，DBA 看到就走了，之后有人再点一次，
	// 语句会被重跑——对不幂等的回滚（SET v = v - 1、INSERT 回补）会改坏数据。
	// 只说「没写进去」，不回 persistErr 原文（含 SQLSTATE 等内部细节），原文进审计与服务端日志。
	note := errText
	if persistErr != nil {
		ran := "语句已在目标库执行"
		if errText != "" {
			ran = "语句已尝试执行（结果见上）"
		}
		where := "表里的状态没有更新"
		if !rollback {
			// 执行路径的占位改了 status，落库失败时它停在 executing，所有操作都会停在它这里。
			where = "表里它仍显示为「执行中」，在状态落定前执行、回滚都不会继续"
		}
		note = strings.TrimSpace(errText + "\n" + fmt.Sprintf(
			"[结果未记上] %s，但状态写入失败，%s。请刷新确认工单的当前状态；在确认之前不要重试，重试会让语句再执行一次。",
			ran, where))
		if !rollback {
			note += "可在「执行明细」里把这条语句「重置为待执行」，再先到目标库核实。"
		}
	}
	// 审计的 ctx 在这里才建：它的预算是「写一条审计」的，不是「等语句跑完」的。
	// 建在 runItem 开头的话，语句一超过预算审计就必然写不进去，等于没修。
	actx, acancel := context.WithTimeout(context.Background(), changeAuditTimeout)
	defer acancel()
	ev := map[string]any{
		"ticket_id": t.ID,
		"seq":       it.Seq,
		"item_id":   it.ID,
		// 目标库（Redis 下是 db 号）直接进审计：事后追责时「改的是哪个库 / 哪个 db」
		// 不该靠 ticket_id 再去 join 工单表。
		"database":        t.Database,
		"sql":             sqlText,
		"affected_rows":   res.AffectedRows,
		"elapsed_ms":      res.ElapsedMs,
		"error":           errText,
		"outcome_unknown": unknown,
		"persist_failed":  persistErr != nil,
		"persist_error":   errString(persistErr),
	}
	// 建索引时执行期可能改了名（集合里已有同名索引 → 建成 <名字>_dwrollback）。
	// 只在真改名时记：审计要能回答「库里那个索引到底叫什么」，否则事后对着语句
	// 去库里找，会以为索引没建上。没改名时不记，避免给绝大多数工单加噪音。
	if want, use := execOut.IndexUsed(); use != "" && want != use {
		ev["index_want"] = want
		ev["index_used"] = use
	}
	// 定时触发的子单审计标出来源：actor 是 system:scheduler（uid=0），
	// 光看 actor 说不清是「谁点的」还是「平台按计划跑的」，这一项补上后者。
	// 同时带上原申请人：定时单的实际责任人是提交这张单的人，运维追问
	// 「这是谁要改的」时只凭 actor=0 答不出来，也不该去 join 工单表（工单可能已被清理）。
	if mode == runScheduled {
		ev["trigger"] = "scheduled"
		ev["requested_by"] = t.UserID
	}
	auditEventCtx(actx, c, uid, username, action, t.DatasourceID, ev)
	return runOutcome{body: gin.H{
		"seq":           it.Seq,
		"status":        finalStatus,
		"affected_rows": res.AffectedRows,
		"elapsed_ms":    res.ElapsedMs,
		"error":         note,
		// 结果未定且标记已落库：前端据此给出回滚入口。回滚路径不用它——
		// 回滚结果未定不是「给回滚入口」，而是「再次回滚前先核实」。
		"exec_unknown":     !rollback && unknown && persistErr == nil,
		"rollback_unknown": rollback && unknown && persistErr == nil,
		"persist_failed":   persistErr != nil,
	}}
}

// 落库与审计各自独立的短超时。做成变量是为了能在测试里调小。
var (
	changePersistTimeout = 30 * time.Second
	changeAuditTimeout   = 10 * time.Second
	changeApproveTimeout = 30 * time.Second
)

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// decodeSnapshot 把子单上的快照解出来；解析失败时按「没有快照」处理——
// 快照只影响「能不能自动补回滚」，不该让本来就该跑完的语句执行失败。
func decodeSnapshot(raw []byte) *changesvc.Snapshot {
	if len(raw) == 0 {
		return nil
	}
	var snap changesvc.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		log.Printf("decode change ticket snapshot: %v", err)
		return nil
	}
	return &snap
}

// saveGeneratedRollback 把执行后才生成的回滚语句写回子单（INSERT 的主键）。
//
// 写不进去只记日志：语句已经在目标库生效，这时候回 500 会让人以为没执行。
// 后果是这条子单没有回滚语句可用，DBA 得手写——比「以为执行失败又点一次」轻。
func (h *ChangeTicketHandler) saveGeneratedRollback(id int64, out changesvc.Outcome, snap *changesvc.Snapshot) {
	if out.RollbackSQL == "" && out.RollbackWarning == "" {
		return
	}
	var raw []byte
	if snap != nil {
		if b, err := json.Marshal(snap); err == nil {
			raw = b
		}
	}
	source := model.RollbackAuto
	if out.RollbackSQL == "" {
		source = model.RollbackNone
	}
	ctx, cancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer cancel()
	if err := h.Tickets.UpdateItemRollback(ctx, id, out.RollbackSQL, source, out.RollbackWarning, raw); err != nil {
		log.Printf("change ticket item %d save generated rollback: %v", id, err)
	}
}

// freshGet 用独立的 Background ctx 读一张工单（含子单）：调用方的 ctx 预算可能已经用完。
func (h *ChangeTicketHandler) freshGet(id int64) (*model.ChangeTicket, error) {
	ctx, cancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer cancel()
	return h.Tickets.Get(ctx, id)
}
