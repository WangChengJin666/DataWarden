package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/store"
)

// ChangeTicketStore 是工单持久化接口。
//
// Begin* 返回 bool 表示「是否抢占成功」：并发两次执行 / 回滚只有一次能成立，
// handler 据此决定要不要真的去连库，这是防双执行的第一道闸。
type ChangeTicketStore interface {
	Create(ctx context.Context, t *model.ChangeTicket) (int64, error)
	Get(ctx context.Context, id int64) (*model.ChangeTicket, error)
	ListByStatus(ctx context.Context, status string) ([]model.ChangeTicket, error)
	ListByUser(ctx context.Context, userID int64) ([]model.ChangeTicket, error)
	Approve(ctx context.Context, id, reviewerID int64, comment string) error
	Reject(ctx context.Context, id, reviewerID int64, comment string) error
	Cancel(ctx context.Context, id, userID int64) error
	BeginExecute(ctx context.Context, id int64) (bool, error)
	FinishExecute(ctx context.Context, id int64, affected int64, elapsedMs int64, execErr string) error
	BeginRollback(ctx context.Context, id, by int64) (bool, error)
	FinishRollback(ctx context.Context, id int64, affected int64, rollbackErr string) error
}

// ChangeTicketHandler 处理数据更新工单：提交、审批（通过即自动执行）、回滚。
//
// 权限口径：
//   - 提交：developer 须对目标库有 read 授权（与查询同一粒度），管理角色免授权；
//   - 审批 / 执行 / 回滚：仅 dba / superadmin（model.Role.IsPrivileged）；
//   - 不能审批自己的工单。
type ChangeTicketHandler struct {
	Tickets  ChangeTicketStore
	Datasrc  DatasourceStore
	Factory  AdapterFactory
	Service  *changesvc.Service
	Enforcer querysvc.Enforcer
	// ExecTimeout 是执行（含回滚）的总超时，含落库时间。
	// 0 表示取 Service.Timeout 再加 30 秒。
	ExecTimeout time.Duration
}

type createChangeTicketReq struct {
	DatasourceID int64  `json:"datasource_id" binding:"required"`
	Database     string `json:"database" binding:"required"`
	Title        string `json:"title" binding:"required"`
	Reason       string `json:"reason"`
	SQLText      string `json:"sql_text" binding:"required"`
	RollbackSQL  string `json:"rollback_sql" binding:"required"`
}

// Create 提交工单。
//
// 校验顺序刻意把便宜的放前面：语句形态 → 数据源类型 → 开发者授权 →
// 写权限探测（要连目标库）。先连库再报「语句不合法」是白白浪费一次连接。
func (h *ChangeTicketHandler) Create(c *gin.Context) {
	var req createChangeTicketReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}
	req.Database = strings.TrimSpace(req.Database)
	req.Title = strings.TrimSpace(req.Title)
	req.SQLText = strings.TrimSpace(req.SQLText)
	req.RollbackSQL = strings.TrimSpace(req.RollbackSQL)

	if err := changesvc.ValidateChangeSQL(req.SQLText); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": changeSQLErrorText(err, false)})
		return
	}
	if err := changesvc.ValidateRollbackSQL(req.RollbackSQL); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "回滚语句不合法：" + changeSQLErrorText(err, true)})
		return
	}
	if req.Reason == "" || len([]rune(req.Reason)) > 2000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "变更原因必填，且不超过 2000 字"})
		return
	}

	uid, username, role := currentUser(c)

	// 仅 MySQL / PostgreSQL 支持变更工单。
	// 先查数据源再建 adapter：Redis 根本不走 adapter.New，让它在那里报
	// 「unsupported type」不如在这里说清楚是产品上不支持。
	ds, err := h.Datasrc.Get(c.Request.Context(), req.DatasourceID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "数据源不存在"})
		return
	}
	if ds.Type != model.TypeMySQL && ds.Type != model.TypePostgreSQL {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅 MySQL / PostgreSQL 数据源支持数据更新工单"})
		return
	}

	// 开发者必须对目标库有查询授权：能提工单的人至少应该是能看这个库的人，
	// 否则工单成了绕过授权体系触达数据的旁路（审批人未必核对申请人有没有权限）。
	if !model.Role(role).IsPrivileged() {
		if h.Enforcer == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authz not configured"})
			return
		}
		obj := fmt.Sprintf("ds:%d:%s:*", req.DatasourceID, req.Database)
		if !h.Enforcer.Enforce(SubjectOf(uid), obj, "read") {
			// 用 400 而不是 403：前端把 403 统一当成「权限被改了」并强制重新登录，
			// 而这里只是选了一个没授权的库，重新登录解决不了问题。
			c.JSON(http.StatusBadRequest, gin.H{"error": "你对目标库没有查询授权，无法提交该库的变更工单"})
			return
		}
	}

	// 写权限探测：账号只有查询权限时在申请时就拦住，而不是等审批通过执行才失败。
	if err := h.probeWrite(c.Request.Context(), req.DatasourceID); err != nil {
		writeChangeError(c, err)
		return
	}

	id, err := h.Tickets.Create(c.Request.Context(), &model.ChangeTicket{
		UserID:       uid,
		DatasourceID: req.DatasourceID,
		Database:     req.Database,
		Title:        req.Title,
		Reason:       req.Reason,
		SQLText:      req.SQLText,
		RollbackSQL:  req.RollbackSQL,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	auditEvent(c, uid, username, "change.submit", req.DatasourceID, map[string]any{
		"ticket_id": id,
		"database":  req.Database,
		"title":     req.Title,
		"sql":       req.SQLText,
	})
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

// probeWrite 连目标库探测写权限，并负责关闭 adapter。
func (h *ChangeTicketHandler) probeWrite(ctx context.Context, dsID int64) error {
	if h.Factory == nil {
		return errors.New("change ticket handler is not configured")
	}
	ad, err := h.Factory(dsID)
	if err != nil {
		return fmt.Errorf("无法连接数据源：%w", err)
	}
	defer ad.Close()
	if err := adapter.ProbeWrite(ctx, ad); err != nil {
		return err
	}
	return nil
}

// ListMine 返回当前用户自己的工单。
func (h *ChangeTicketHandler) ListMine(c *gin.Context) {
	uid, _, _ := currentUser(c)
	items, err := h.Tickets.ListByUser(c.Request.Context(), uid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// List 供 DBA 按状态查看工单。status 为空表示全部。
func (h *ChangeTicketHandler) List(c *gin.Context) {
	if _, _, ok := h.requirePrivileged(c); !ok {
		return
	}
	status := c.Query("status")
	if status != "" && !model.ChangeTicketStatus(status).Valid() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
		return
	}
	items, err := h.Tickets.ListByStatus(c.Request.Context(), status)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// Approve 审批通过并**立即执行**。
//
// 先落 approved 再执行：状态提交之后工单就不会因为进程崩溃而丢失；
// 执行途中崩溃会停在 executing，由启动时 RecoverStuck 推回 approved。
// 执行用独立 ctx（不继承请求）：审批人关掉页面不应中断一条正在跑的 DDL。
func (h *ChangeTicketHandler) Approve(c *gin.Context) {
	uid, username, ok := h.requirePrivileged(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var req reviewReq
	_ = c.ShouldBindJSON(&req)

	existing, err := h.Tickets.Get(c.Request.Context(), id)
	if err != nil {
		writeChangeError(c, err)
		return
	}
	if existing.UserID == uid {
		// 409 而不是 403：前端的 403 拦截会强制重新登录，而自审是请求与工单状态的冲突
		c.JSON(http.StatusConflict, gin.H{"error": "不能审批自己提交的工单"})
		return
	}

	if err := h.Tickets.Approve(c.Request.Context(), id, uid, req.Comment); err != nil {
		writeChangeError(c, err)
		return
	}
	auditEvent(c, uid, username, "change.approve", existing.DatasourceID, map[string]any{
		"ticket_id": id,
		"user_id":   existing.UserID,
		"comment":   req.Comment,
	})

	// 自动执行。Service / Factory 未配置时停在 approved，由 DBA 手动执行。
	if h.Service == nil || h.Factory == nil {
		c.JSON(http.StatusOK, gin.H{"ticket_id": id, "status": model.TicketApproved})
		return
	}
	res := h.run(c, uid, username, existing, false)
	c.JSON(http.StatusOK, res)
}

// Reject 驳回工单，必须填写原因。
func (h *ChangeTicketHandler) Reject(c *gin.Context) {
	uid, username, ok := h.requirePrivileged(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var req reviewReq
	_ = c.ShouldBindJSON(&req)
	if strings.TrimSpace(req.Comment) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "驳回必须填写原因"})
		return
	}
	existing, err := h.Tickets.Get(c.Request.Context(), id)
	if err != nil {
		writeChangeError(c, err)
		return
	}
	if existing.UserID == uid {
		c.JSON(http.StatusConflict, gin.H{"error": "不能审批自己提交的工单"})
		return
	}
	if err := h.Tickets.Reject(c.Request.Context(), id, uid, req.Comment); err != nil {
		writeChangeError(c, err)
		return
	}
	auditEvent(c, uid, username, "change.reject", existing.DatasourceID, map[string]any{
		"ticket_id": id,
		"comment":   req.Comment,
	})
	c.JSON(http.StatusOK, gin.H{"status": model.TicketRejected})
}

// Cancel 申请人在审批前撤销自己的工单。
func (h *ChangeTicketHandler) Cancel(c *gin.Context) {
	uid, username, _ := currentUser(c)
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	if err := h.Tickets.Cancel(c.Request.Context(), id, uid); err != nil {
		writeChangeError(c, err)
		return
	}
	auditEvent(c, uid, username, "change.cancel", 0, map[string]any{"ticket_id": id})
	c.JSON(http.StatusOK, gin.H{"status": model.TicketCanceled})
}

// Execute 手动执行一张 approved 的工单。
//
// 正常流程用不到（审批通过即自动执行），它存在的场景是：进程在自动执行
// 途中崩溃，工单被 RecoverStuck 推回 approved。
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
		writeChangeError(c, err)
		return
	}
	c.JSON(http.StatusOK, h.run(c, uid, username, existing, false))
}

// Rollback 执行工单的回滚语句。不走审批，仅 DBA / superadmin，仅一次。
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
		writeChangeError(c, err)
		return
	}
	c.JSON(http.StatusOK, h.run(c, uid, username, existing, true))
}

// run 是执行与回滚共用的编排：抢占 → 连库执行 → 落结果 → 审计。
//
// 返回的 map 里 status 是最终状态；执行失败不会变成 HTTP 错误，
// 而是作为工单结果（error）返回——审批人需要看到「通过成功但执行失败」
// 这件事的完整信息，而不是一个 500。写入响应失败时返回 nil，调用方直接返回即可。
func (h *ChangeTicketHandler) run(c *gin.Context, uid int64, username string, t *model.ChangeTicket, rollback bool) gin.H {
	if h.Service == nil || h.Factory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "change ticket service not configured"})
		return nil
	}

	// 执行不继承请求 ctx：审批人关页面不应中断一条正在跑的 DDL。
	// 落库也用同一个 ctx，超时取「语句超时 + 30 秒余量」。
	ctx, cancel := context.WithTimeout(context.Background(), h.execTimeout())
	defer cancel()

	sqlText, action := t.SQLText, "change.execute"
	var ok bool
	var err error
	if rollback {
		sqlText, action = t.RollbackSQL, "change.rollback"
		ok, err = h.Tickets.BeginRollback(ctx, t.ID, uid)
	} else {
		ok, err = h.Tickets.BeginExecute(ctx, t.ID)
	}
	if err != nil {
		writeChangeError(c, err)
		return nil
	}
	if !ok {
		// 没抢到：要么已被别人执行，要么状态不对（如从未执行过的工单不能回滚）
		c.JSON(http.StatusConflict, gin.H{"error": "工单已被处理或当前状态不允许该操作，请刷新后查看"})
		return nil
	}

	ad, adErr := h.Factory(t.DatasourceID)
	var res changesvc.Result
	var execErr error
	if adErr != nil {
		execErr = adErr
	} else {
		defer ad.Close()
		res, execErr = h.Service.Execute(ctx, ad, t.Database, sqlText)
	}

	errText := ""
	if execErr != nil {
		errText = execErr.Error()
		log.Printf("change ticket %d %s failed: %v", t.ID, action, execErr)
	}
	// 落结果的失败只记日志：语句已经在目标库执行了，这时给审批人回 500
	// 只会让人以为「没执行」而再点一次。工单会停在 executing，
	// 由下次启动的 RecoverStuck 推回 approved，DBA 可据此决定是否重试。
	if rollback {
		if err := h.Tickets.FinishRollback(ctx, t.ID, res.AffectedRows, errText); err != nil {
			log.Printf("change ticket %d finish rollback: %v", t.ID, err)
		}
	} else if err := h.Tickets.FinishExecute(ctx, t.ID, res.AffectedRows, res.ElapsedMs, errText); err != nil {
		log.Printf("change ticket %d finish execute: %v", t.ID, err)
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
	auditEvent(c, uid, username, action, t.DatasourceID, map[string]any{
		"ticket_id":     t.ID,
		"sql":           sqlText,
		"affected_rows": res.AffectedRows,
		"elapsed_ms":    res.ElapsedMs,
		"error":         errText,
	})
	return gin.H{
		"ticket_id":     t.ID,
		"status":        finalStatus,
		"affected_rows": res.AffectedRows,
		"elapsed_ms":    res.ElapsedMs,
		"error":         errText,
	}
}

// execTimeout 是整次执行（含落库）的上限。
func (h *ChangeTicketHandler) execTimeout() time.Duration {
	base := 5 * time.Minute
	if h.Service != nil && h.Service.Timeout > 0 {
		base = h.Service.Timeout
	}
	if h.ExecTimeout > 0 {
		return h.ExecTimeout
	}
	return base + 30*time.Second
}

// requirePrivileged 要求 dba / superadmin。失败时已写入 403。
func (h *ChangeTicketHandler) requirePrivileged(c *gin.Context) (int64, string, bool) {
	uid, username, role := currentUser(c)
	if !model.Role(role).IsPrivileged() {
		c.JSON(http.StatusForbidden, gin.H{"error": "仅 DBA 或超级管理员可以处理数据更新工单"})
		return 0, "", false
	}
	return uid, username, true
}

// changeSQLErrorText 把语句校验错误转成给用户看的中文提示。
//
// changesvc 的哨兵错误文本是英文（它们是给代码识别的），这里按类型翻译；
// 多语句错误本身已带条数，是写给用户看的，直接回显。
func changeSQLErrorText(err error, rollback bool) string {
	var ms *changesvc.MultiStatementError
	switch {
	case errors.As(err, &ms):
		return ms.Error()
	case errors.Is(err, changesvc.ErrEmptySQL):
		if rollback {
			return "回滚语句不能为空"
		}
		return "变更语句不能为空"
	case errors.Is(err, changesvc.ErrForbiddenStatement):
		// 错误文本形如 "statement is not allowed in a change ticket: DROP TABLE"
		kw := ""
		if i := strings.LastIndex(err.Error(), ": "); i >= 0 {
			kw = err.Error()[i+2:]
		}
		if rollback {
			return "回滚语句不允许 " + kw + "：它无法恢复数据，请换一种回滚方式"
		}
		return "工单不允许执行 " + kw + "：这类语句的回滚语句无法恢复数据，请改用其他方式处理"
	}
	return err.Error()
}

// writeChangeError 把工单链路上的错误映射成 HTTP 状态码与中文提示。
//
// 与 writeStoreError 分开：那边的哨兵集合是账号体系的，混在一起会让
// 「这条错误属于哪个领域」难以从调用点看出来。
func writeChangeError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrTicketNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "工单不存在"})
	case errors.Is(err, store.ErrTicketState):
		c.JSON(http.StatusConflict, gin.H{"error": "工单已被处理或当前状态不允许该操作，请刷新后查看"})
	case errors.Is(err, adapter.ErrReadOnlyAccount):
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "该数据源账号只有查询权限，无法提交更新工单。请联系 DBA 为该数据源配置具备写权限的账号",
		})
	case errors.Is(err, adapter.ErrWriteUnsupported):
		c.JSON(http.StatusBadRequest, gin.H{"error": "该数据源类型不支持数据更新工单"})
	case errors.Is(err, changesvc.ErrEmptySQL),
		errors.Is(err, changesvc.ErrForbiddenStatement):
		c.JSON(http.StatusBadRequest, gin.H{"error": changeSQLErrorText(err, false)})
	default:
		// 探测/连接类错误保留原文：那是用户排错所需，且只含目标库的报错信息。
		msg := err.Error()
		if msg == "" || strings.Contains(msg, "internal error") {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
	}
}
