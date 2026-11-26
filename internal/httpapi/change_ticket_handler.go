package httpapi

import (
	"context"
	"encoding/json"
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
	// CreateBatch 一次创建一批工单（单事务）。只有一张时 batch_id 为空串。
	CreateBatch(ctx context.Context, list []model.ChangeTicket) (ids []int64, batchID string, err error)
	Get(ctx context.Context, id int64) (*model.ChangeTicket, error)
	ListByStatus(ctx context.Context, status string) ([]model.ChangeTicket, error)
	ListByUser(ctx context.Context, userID int64) ([]model.ChangeTicket, error)
	ListByBatch(ctx context.Context, batchID string) ([]model.ChangeTicket, error)
	Approve(ctx context.Context, id, reviewerID int64, comment string) error
	Reject(ctx context.Context, id, reviewerID int64, comment string) error
	Cancel(ctx context.Context, id, userID int64) error
	BeginExecute(ctx context.Context, id int64) (bool, error)
	// FinishExecute 的 unknown 表示没拿到目标库的结果（超时 / 取消），语句可能已生效。
	FinishExecute(ctx context.Context, id int64, affected int64, elapsedMs int64, execErr string, unknown bool) error
	BeginRollback(ctx context.Context, id, by int64) (bool, error)
	// FinishRollback 只认本次占位人（rollback_by = by）：别的操作人改过的行不能被覆盖。
	FinishRollback(ctx context.Context, id, by int64, affected int64, rollbackErr string) error
	// RecoverOne 把一张停在 executing 的工单推回 approved（运行期出口）：
	// 仅当本进程没有人在执行它时成立，返回是否生效。见 store.ChangeTicketStore.RecoverOne。
	RecoverOne(ctx context.Context, id int64) (bool, error)
	// SkipRollback 由 DBA 标记「前向语句核实未生效、无需回滚」：仅限前向结果未定的
	// failed / rollback_failed，落成 rolled_back 并把说明写进 rollback_error。
	SkipRollback(ctx context.Context, id, by int64, note string) error
	// UpdateRollback 执行成功后补齐回滚语句（INSERT 的主键只有执行后才知道）。
	UpdateRollback(ctx context.Context, id int64, rollbackSQL, source string, snap []byte) error
	// LockBatch / UnlockBatch 在整个语句执行期按批次占位（执行与回滚共用）。
	// 占位 UPDATE 里的顺序约束只看得到已落库的状态：A 正在回滚第 1 张时，
	// B 执行第 2 张会看到第 1 张仍是 executed 而被放行。见 store.ChangeTicketStore.LockBatch。
	LockBatch(batchID string) bool
	UnlockBatch(batchID string)
}

// ChangeTicketHandler 处理数据更新工单：提交、审批（通过即自动执行）、回滚。
//
// 权限口径：
//   - 提交：developer 须对目标库有 read 授权（与查询同一粒度），管理角色免授权；
//   - 审批 / 执行 / 回滚 / 重置卡住的工单 / 标记无需回滚：仅 dba / superadmin（model.Role.IsPrivileged）；
//   - 不能审批自己的工单。
type ChangeTicketHandler struct {
	Tickets ChangeTicketStore
	Datasrc DatasourceStore
	Factory AdapterFactory
	// RedisFactory 构造 Redis 连接（变更链路复用查询的客户端）。
	RedisFactory RedisTargetFactory
	Service      *changesvc.Service
	Enforcer     querysvc.Enforcer
	// ExecTimeout 是执行（含回滚）的总超时，含落库时间。
	// 0 表示取 Service.Timeout 再加 30 秒。
	ExecTimeout time.Duration
}

// changeStatementReq 是批次里的一条语句及其配对的回滚语句。
//
// 刻意不加 binding tag：嵌套结构的校验错误只能退化成「请求参数不合法」
// （见 publicFieldName），而「第 2 条缺少回滚语句」这种提示对用户才有用，
// 所以逐条校验放在 Create 里手写。
type changeStatementReq struct {
	SQLText string `json:"sql_text"`
	// RollbackSQL 选填：不传时由平台按执行前采集的原值自动生成。
	// 传了就作为「申请人指定」的回滚语句——自动生成失败时（DDL / 无主键）用户必须传。
	RollbackSQL string `json:"rollback_sql"`
}

type createChangeTicketReq struct {
	DatasourceID int64  `json:"datasource_id" binding:"required"`
	Database     string `json:"database" binding:"required"`
	Title        string `json:"title" binding:"required"`
	Reason       string `json:"reason"`
	// 单条写法（兼容旧前端）：sql_text / rollback_sql 直接给。
	SQLText     string `json:"sql_text"`
	RollbackSQL string `json:"rollback_sql"`
	// 批量写法：按执行顺序给出，每条配对自己的回滚语句。
	// 拆分与排序在提交前由用户确认（前端完成），服务端不再拆分语句，
	// 只按给定顺序建出多张工单并绑定成一个批次。
	Statements []changeStatementReq `json:"statements"`
}

// maxChangeBatch 是一次提交的语句上限。批次在一个请求里顺序执行，
// 条数越多请求越长（见 CHANGE_TICKET_HTTP_TIMEOUT_MS），也越难让审批人看懂。
const maxChangeBatch = 20

// Create 提交工单。多条语句时拆成多张工单并绑成一个批次。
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

	// 归一成语句列表：单条写法等价于只有一个元素的批次。
	// 两种写法同时给时直接拒：静默丢掉其中一半，会让申请人以为另一半天提交了。
	if len(req.Statements) == 0 {
		req.Statements = []changeStatementReq{{
			SQLText:     strings.TrimSpace(req.SQLText),
			RollbackSQL: strings.TrimSpace(req.RollbackSQL),
		}}
	} else if strings.TrimSpace(req.SQLText) != "" || strings.TrimSpace(req.RollbackSQL) != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "sql_text / rollback_sql 与 statements 只能用一种写法"})
		return
	}
	n := len(req.Statements)
	if n > maxChangeBatch {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("一次最多提交 %d 条语句，当前 %d 条", maxChangeBatch, n)})
		return
	}
	if req.Reason == "" || len([]rune(req.Reason)) > 2000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "变更原因必填，且不超过 2000 字"})
		return
	}

	uid, username, role := currentUser(c)

	// 四种数据源都支持变更工单。先查数据源再建连接：语句形态与目标库语义
	// 都取决于类型（Redis 是 db 号、MongoDB 是库名、PostgreSQL 是 schema）。
	ds, err := h.Datasrc.Get(c.Request.Context(), req.DatasourceID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "数据源不存在"})
		return
	}
	if !ChangeTypeSupported(ds.Type) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该数据源类型不支持数据更新工单"})
		return
	}

	for i, s := range req.Statements {
		s.SQLText = strings.TrimSpace(s.SQLText)
		s.RollbackSQL = strings.TrimSpace(s.RollbackSQL)
		req.Statements[i] = s
		// 逐条校验（放在取到数据源之后：`#` 是否算注释取决于方言）。第几条要报清楚：
	// 审批人按条看，申请人也得知道改哪一条。
		prefix := ""
		if n > 1 {
			prefix = fmt.Sprintf("第 %d 条：", i+1)
		}
		if s.SQLText == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": prefix + "变更语句不能为空"})
			return
		}
		// SQL 走原有的通用校验（条数 / 禁止关键字 / 方言），Redis 与 MongoDB
		// 走各自的命令或操作白名单——它们不是 SQL，不能塞进同一条词法规则里。
		if dialectOK(ds.Type) {
			if err := changesvc.ValidateChangeSQL(s.SQLText, dialectOf(ds.Type)); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": prefix + changeSQLErrorText(err, false)})
				return
			}
			req.Statements[i] = s
		} else {
			normalized, _, err := changesvc.Prepare(ds.Type, s.SQLText)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": prefix + changeStatementErrorText(ds.Type, err)})
				return
			}
			s.SQLText = normalized
			req.Statements[i] = s
		}
		// 申请人填了回滚语句就一并校验；没填由下面自动生成（生成不了会要求补）。
		if s.RollbackSQL != "" {
			if err := changesvc.ValidateRollbackSQL(s.RollbackSQL, dialectOf(ds.Type)); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": prefix + "回滚语句不合法：" + changeSQLErrorText(err, true)})
				return
			}
		}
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

	// 打开一次变更连接：写权限探测、前置状态采集、自动回滚生成都在它上面做。
	// 先探测再建工单：账号只有查询权限时在申请时就拦住，而不是等审批通过执行才失败。
	backend, closeBackend, err := (&ChangeBackend{SQL: h.Factory, Redis: h.RedisFactory}).Open(ds)
	if err != nil {
		writeChangeError(c, fmt.Errorf("无法连接数据源：%w", err))
		return
	}
	defer closeBackend()
	if err := probeBackend(c.Request.Context(), backend); err != nil {
		writeChangeError(c, err)
		return
	}

	// 逐条采集前置状态并生成回滚语句。生成不了（DDL / 无主键 / 命中行超限）时
	// 必须由申请人手写：这里直接拒绝并说明原因，而不是等他提交上来一张
	// 「点了回滚什么都不会发生」的工单。
	target := changesvc.Target{DatasourceID: ds.ID, Type: ds.Type, Database: req.Database}
	tickets := make([]model.ChangeTicket, 0, n)
	for i, st := range req.Statements {
		prefix := ""
		if n > 1 {
			prefix = fmt.Sprintf("第 %d 条：", i+1)
		}
		rollbackSQL, source, snap, warn := st.RollbackSQL, model.RollbackManual, (*changesvc.Snapshot)(nil), ""
		if rollbackSQL == "" {
			var gen string
			snap, gen = h.Service.SnapshotChange(c.Request.Context(), target, &backend, st.SQLText)
			if snap != nil {
				warn = snap.Warning
			}
			rollbackSQL, source = gen, model.RollbackAuto
			if gen == "" {
				source = model.RollbackNone
			}
			// 「执行后才知道主键」的插入类变更允许先空着：执行成功会补上。
			pending := source == model.RollbackNone && insertPendingRollback(ds.Type, st.SQLText)
			if rollbackSQL == "" && !pending {
				msg := prefix + "无法自动生成回滚语句，请手工填写 rollback_sql"
				if warn != "" {
					msg = prefix + warn + "。请手工填写后重试"
				}
				c.JSON(http.StatusBadRequest, gin.H{"error": msg})
				return
			}
		}
		// 申请人自己写的回滚语句同样要过禁止关键字：DROP DATABASE / TRUNCATE 撤不回来
		if source == model.RollbackManual {
			if err := changesvc.ValidateRollbackSQL(rollbackSQL, dialectOf(ds.Type)); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": prefix + "回滚语句不合法：" + changeSQLErrorText(err, true)})
				return
			}
		}
		// 多张时标题带序号：列表里每张是独立一行，不带序号审批人分不清先后。
		title := req.Title
		if n > 1 {
			title = fmt.Sprintf("%s（%d/%d）", req.Title, len(tickets)+1, n)
		}
		// 快照落库。序列化失败只记日志：它影响的是「以后能不能自动回滚」，
		// 不该让工单提交失败（回滚语句此时已经生成好了，人是看得到的）。
		var snapJSON []byte
		if snap != nil {
			b, jerr := json.Marshal(snap)
			if jerr != nil {
				log.Printf("marshal change snapshot (ds=%d): %v", ds.ID, jerr)
			} else if string(b) != "null" {
				snapJSON = b
			}
		}
		tickets = append(tickets, model.ChangeTicket{
			UserID:         uid,
			DatasourceID:   req.DatasourceID,
			Database:       req.Database,
			Title:          title,
			Reason:         req.Reason,
			SQLText:        st.SQLText,
			RollbackSQL:    rollbackSQL,
			RollbackSource: source,
			RollbackWarning: warn,
			Snapshot:       snapJSON,
		})
	}
	ids, batchID, err := h.Tickets.CreateBatch(c.Request.Context(), tickets)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	// 独立短超时：提交本身是同步的，但审计不该因为请求刚结束就写不进去
	actx, acancel := context.WithTimeout(context.Background(), changeAuditTimeout)
	defer acancel()
	sqlList := make([]string, 0, len(tickets))
	for _, tk := range tickets {
		sqlList = append(sqlList, tk.SQLText)
	}
	// 批次把每条语句都记下来：只记第 1 条的话，审计里看不出后面改了什么
	auditEventCtx(actx, c, uid, username, "change.submit", req.DatasourceID, map[string]any{
		"ticket_ids": ids,
		"batch_id":   batchID,
		"database":   req.Database,
		"title":      req.Title,
		"statements": n,
		"sql":        tickets[0].SQLText,
		"sql_list":   sqlList,
	})
	c.JSON(http.StatusCreated, gin.H{"id": ids[0], "ids": ids, "batch_id": batchID})
}

// dialectOf 把数据源类型映射成语句校验用的方言。
//
// 只有 MySQL 的 `#` 是行注释，PostgreSQL 里它是操作符；Redis 与 MongoDB
// 走各自的命令校验（不经过 SQL 词法），方言保持默认值即可。
func dialectOf(t model.DatasourceType) changesvc.Dialect {
	if t == model.TypeMySQL {
		return changesvc.DialectMySQL
	}
	return changesvc.DialectGeneric
}

// dialectOK 表示该数据源的变更语句是 SQL（需要走 SQL 词法校验）。
func dialectOK(t model.DatasourceType) bool {
	return t == model.TypeMySQL || t == model.TypePostgreSQL
}

// changeStatementErrorText 把 Redis / MongoDB 的命令校验错误翻成给用户看的提示。
//
// changesvc.Prepare 返回的错误本身已经交代了「哪条命令不行、为什么」，
// 这里只按类型补上前缀，让用户知道是「命令不在白名单」还是「语法不认识」。
func changeStatementErrorText(t model.DatasourceType, err error) string {
	what := "变更语句"
	if t == model.TypeRedis {
		what = "Redis 变更命令"
	}
	if t == model.TypeMongoDB {
		what = "MongoDB 变更命令"
	}
	return what + "不合法：" + changeSQLErrorText(err, false)
}

// probeBackend 探测数据源账号是否有写权限。
//
// 三种连接形态各自的探测实现见 adapter.ProbeWrite：MySQL 解析 SHOW GRANTS、
// PostgreSQL 查角色与授权、MongoDB 读 connectionStatus 的角色、
// Redis 解析 ACL LIST。都是「申请时的提前拦截」，执行失败才是最终裁决。
func probeBackend(ctx context.Context, b changesvc.Backend) error {
	switch {
	case b.SQL != nil:
		return adapter.ProbeWrite(ctx, b.SQL)
	case b.Redis != nil:
		return adapter.ProbeWrite(ctx, b.Redis.AsAdapter())
	}
	return errors.New("变更执行未配置")
}

// insertPendingRollback 判断这条变更的回滚是否「要等执行后才能生成」。
//
//   - MySQL 的 INSERT：主键由 AUTO_INCREMENT 生成，执行后用会话变量能读回来；
//   - MongoDB 的 insertOne / insertMany 且文档没自带 _id：同理；
//   - 其余情况（PostgreSQL 的 INSERT 没有等价的会话变量）不在此列，
//     自动生成不了就必须手写。
func insertPendingRollback(t model.DatasourceType, sqlText string) bool {
	switch t {
	case model.TypeMySQL:
		return changesvc.IsInsertStatement(sqlText)
	case model.TypeMongoDB:
		ch, err := adapter.ParseMongoChange(sqlText)
		if err != nil {
			return false
		}
		if ch.Op != adapter.MongoInsertOne && ch.Op != adapter.MongoInsertMany {
			return false
		}
		return len(adapter.InsertedIDs(ch)) == 0
	}
	return false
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
		writeChangeStoreError(c, err)
		return
	}
	if existing.UserID == uid {
		// 409 而不是 403：前端的 403 拦截会强制重新登录，而自审是请求与工单状态的冲突
		c.JSON(http.StatusConflict, gin.H{"error": "不能审批自己提交的工单"})
		return
	}

	// 审批落库与审计用独立短超时 ctx：审批一落库，后面「通过即执行」用的是
	// 独立 ctx，客户端此刻断开时变更照常执行，审批的审计不能因此丢掉。
	bctx, bcancel := context.WithTimeout(context.Background(), changeApproveTimeout)
	defer bcancel()
	if err := h.Tickets.Approve(bctx, id, uid, req.Comment); err != nil {
		writeChangeStoreError(c, err)
		return
	}
	auditEventCtx(bctx, c, uid, username, "change.approve", existing.DatasourceID, map[string]any{
		"ticket_id": id,
		"user_id":   existing.UserID,
		"comment":   req.Comment,
	})

	// 自动执行。Service / Factory 未配置时停在 approved，由 DBA 手动执行。
	if h.Service == nil || h.Factory == nil {
		c.JSON(http.StatusOK, gin.H{"ticket_id": id, "status": model.TicketApproved})
		return
	}
	h.respondRun(c, h.run(c, uid, username, existing, runAfterApprove))
}

// respondRun 把单张工单的执行结果写回响应：请求级错误原样回，否则回工单结果。
func (h *ChangeTicketHandler) respondRun(c *gin.Context, o runOutcome) {
	if o.code != 0 {
		c.JSON(o.code, gin.H{"error": o.msg})
		return
	}
	c.JSON(http.StatusOK, o.body)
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
		writeChangeStoreError(c, err)
		return
	}
	if existing.UserID == uid {
		c.JSON(http.StatusConflict, gin.H{"error": "不能审批自己提交的工单"})
		return
	}
	if err := h.Tickets.Reject(c.Request.Context(), id, uid, req.Comment); err != nil {
		writeChangeStoreError(c, err)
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
		writeChangeStoreError(c, err)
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
		writeChangeStoreError(c, err)
		return
	}
	h.respondRun(c, h.run(c, uid, username, existing, runExecute))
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
		writeChangeStoreError(c, err)
		return
	}
	h.respondRun(c, h.run(c, uid, username, existing, runRollback))
}

// Recover 把一张停在 executing 的工单推回 approved，供 DBA 手动执行。
//
// 场景只有一个：语句跑完了，结果没能写进工单表（见 run 里对 persistErr 的说明）。
// 这时执行、回滚、整批操作全都停在它这里，提示只会说「正在执行中」——
// 在引入这个入口之前，唯一的出口是重启服务。store 保证本进程没有人在执行它时才生效；
// 推回时会在 exec_error 里留言提醒「这条可能已经生效」，重新执行就是再跑一遍。
func (h *ChangeTicketHandler) Recover(c *gin.Context) {
	uid, username, ok := h.requirePrivileged(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	// 先读一次：审计要记在数据源上（与 SkipRollback 一致），并且能区分「不存在」与「状态不对」。
	dsID, batchID := int64(0), ""
	if cur, gerr := h.freshGet(id); gerr == nil {
		dsID, batchID = cur.DatasourceID, cur.BatchID
	} else if errors.Is(gerr, store.ErrTicketNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "工单不存在"})
		return
	}
	done, err := h.Tickets.RecoverOne(c.Request.Context(), id)
	if err != nil {
		writeChangeStoreError(c, err)
		return
	}
	if !done {
		// 与 store 一致：本进程有人在执行它时不推回——这句不能说成「状态不对」。
		c.JSON(http.StatusConflict, gin.H{"error": "工单当前不在「执行中」，或正在被执行，请刷新后查看"})
		return
	}
	auditEvent(c, uid, username, "change.recover", dsID, map[string]any{"ticket_id": id, "batch_id": batchID})
	c.JSON(http.StatusOK, gin.H{"ticket_id": id, "status": model.TicketApproved})
}

// SkipRollback 由 DBA 标记「前向语句核实未生效、无需回滚」。
//
// 针对的是这样的死状态：前向语句超时（failed + exec_unknown，其实没生效），逆序回滚
// 走到它时回滚语句必然报错（要删的列根本不存在）→ rollback_failed，之后每次整批回滚都
// 停在它这里，前序已生效的工单也跟着撤不掉。到目标库核实之后，DBA 用这个入口把
// 它标成 rolled_back，前序已生效的工单才能继续回滚。必须填写核实说明。
// 注意它不让批次继续往下执行：rolled_back 的前序与 failed 一样会让整批通过停下，
// 剩余语句要不要重新提交由申请人决定。
func (h *ChangeTicketHandler) SkipRollback(c *gin.Context) {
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
	req.Comment = strings.TrimSpace(req.Comment)
	if req.Comment == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "标记无需回滚必须填写核实说明（到目标库查了什么、为什么确认没有生效）"})
		return
	}
	// 它会被持久化进 rollback_error 并在列表 / 详情里展示，与变更原因同口径限长。
	if len([]rune(req.Comment)) > 2000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "核实说明不超过 2000 字"})
		return
	}
	existing, err := h.Tickets.Get(c.Request.Context(), id)
	if err != nil {
		writeChangeStoreError(c, err)
		return
	}
	// 它改的是**别人顺序判断的输入**（后序是否「可能仍生效」），所以与语句执行 / 回滚互斥：
	// 整批回滚正在跑时标记，会让它这一轮的最初判断与本轮结果对不上。
	if existing.BatchID != "" {
		if !h.Tickets.LockBatch(existing.BatchID) {
			c.JSON(http.StatusConflict, gin.H{"error": "该批次有工单正在执行或回滚，请等它结束后再标记"})
			return
		}
		defer h.Tickets.UnlockBatch(existing.BatchID)
		// 取到锁之后再读一次：锁之前读到的状态可能已经被上一轮操作改掉了，
		// 而这次写的是「前向没生效」这种定性结论，不能建立在旧快照上。
		if cur, gerr := h.freshGet(id); gerr == nil {
			if !skipRollbackAllowed(cur) {
				c.JSON(http.StatusConflict, gin.H{"error": "只有「执行失败且结果未定」或「回滚失败」且前向结果未定的工单可以标记无需回滚，请刷新后查看"})
				return
			}
		}
	}
	if err := h.Tickets.SkipRollback(c.Request.Context(), id, uid, req.Comment); err != nil {
		if errors.Is(err, store.ErrTicketState) {
			c.JSON(http.StatusConflict, gin.H{"error": "只有「执行失败且结果未定」或「回滚失败」且前向结果未定的工单可以标记无需回滚，请刷新后查看"})
			return
		}
		writeChangeStoreError(c, err)
		return
	}
	auditEvent(c, uid, username, "change.skip_rollback", existing.DatasourceID, map[string]any{
		"ticket_id": id, "batch_id": existing.BatchID, "comment": req.Comment,
	})
	c.JSON(http.StatusOK, gin.H{"ticket_id": id, "status": model.TicketRolledBack})
}

// skipRollbackAllowed 与 store.SkipRollback 的 WHERE 同口径：只有「前向结果未定」
// 的 failed / rollback_failed 能被标记成无需回滚。handler 先判一次是为了给出
// 可读的理由（store 那边只回 ErrTicketState）。
func skipRollbackAllowed(t *model.ChangeTicket) bool {
	return t.ExecUnknown && (t.Status == model.TicketFailed || t.Status == model.TicketRollbackFailed)
}

// runOutcome 是单张工单执行 / 回滚的结果。
//
// code 非 0 表示请求级错误（服务未配置、没抢到执行权、状态不符），
// 此时 body 无效、msg 是给用户看的提示。执行失败**不是**请求级错误，
// 它体现在 body.status（failed / rollback_failed）与 body.error 里。
type runOutcome struct {
	body gin.H
	code int
	msg  string
}

var errRunNotConfigured = runOutcome{code: http.StatusServiceUnavailable, msg: "change ticket service not configured"}
var errRunTaken = runOutcome{code: http.StatusConflict, msg: "工单已被处理或当前状态不允许该操作，请刷新后查看"}

// runMode 说明 run 是从哪条路径进来的，决定「没占到」时怎么回。
type runMode int

const (
	// runExecute：对一张 approved 的工单手动点「执行」。
	runExecute runMode = iota
	// runAfterApprove：审批刚刚落库，紧接着自动执行。没占到时审批已经生效，
	// 不能回「工单已被处理」——那会让审批人以为没批上、再点一次通过。
	runAfterApprove
	// runRollback：执行回滚语句。
	runRollback
)

// deferredRun：审批已生效但本次没有执行。回 200 而不是 409：
// 工单现在确实是 approved，照 409 的提示「刷新后查看」再点通过只会一直 409。
func deferredRun(t *model.ChangeTicket, why string) runOutcome {
	return runOutcome{body: gin.H{
		"ticket_id": t.ID,
		"seq":       t.Seq,
		"status":    model.TicketApproved,
		"deferred":  true,
		"error":     why,
	}}
}

const (
	deferredOrder = "已审批通过，但本次没有执行：同批次里序号更小的工单还没有执行成功，按顺序轮不到它。" +
		"等前面的工单处理完后，再点「整批通过」会从这张继续执行，不需要重新提交"
	deferredBatchBusy = "已审批通过，但本次没有执行：该批次有工单正在执行或回滚。" +
		"等它结束后再点「整批通过」会从这张继续执行，不需要重新提交"
)

// takenRun 没占到执行权 / 回滚权。重新读一次状态，把「正在执行中」与「已被别人处理」分开说。
//
// 复读用全新的短超时 ctx：调用它时调用方的 bctx 预算多半已经被 Begin 吃掉，
// 拿它去读只会失败，然后退回「工单已被处理」——审批路径下正是要避免的那种回复。
func (h *ChangeTicketHandler) takenRun(id int64) runOutcome {
	cur, err := h.freshGet(id)
	if err != nil {
		return errRunTaken
	}
	switch cur.Status {
	case model.TicketExecuting:
		return runOutcome{code: http.StatusConflict, msg: "这张工单正在执行中，请等它结束后刷新查看结果，不要重复操作。" +
			"如果它长时间停在这里、且确认没有人在执行，可用「重置为待执行」，再先到目标库核实结果"}
	case model.TicketFailed, model.TicketRolledBack, model.TicketRejected, model.TicketCanceled:
		return runOutcome{code: http.StatusConflict,
			msg: fmt.Sprintf("工单当前状态是「%s」，不能执行该操作，请刷新后查看", changeStatusText(cur.Status))}
	}
	return errRunTaken
}

// decodeSnapshot 把工单上的快照解出来；解析失败时按「没有快照」处理——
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

// saveGeneratedRollback 把执行后才生成的回滚语句写回工单（INSERT 的主键）。
//
// 写不进去只记日志：语句已经在目标库生效，这时候回 500 会让人以为没执行。
// 后果是这张工单没有回滚语句可用，DBA 得手写——比「以为执行失败又点一次」轻。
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
	if err := h.Tickets.UpdateRollback(ctx, id, out.RollbackSQL, source, raw); err != nil {
		log.Printf("change ticket %d save generated rollback: %v", id, err)
	}
}

// freshGet 用独立的 Background ctx 读一张工单：调用方的 ctx 预算可能已经用完。
func (h *ChangeTicketHandler) freshGet(id int64) (*model.ChangeTicket, error) {
	ctx, cancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer cancel()
	return h.Tickets.Get(ctx, id)
}

// run 是执行与回滚共用的编排：抢占 → 连库执行 → 落结果 → 审计。
//
// body.status 是最终状态；执行失败不会变成请求级错误，
// 而是作为工单结果（error）返回——审批人需要看到「通过成功但执行失败」
// 这件事的完整信息，而不是一个 500。单张与批次共用它，所以它不写响应。
func (h *ChangeTicketHandler) run(c *gin.Context, uid int64, username string, t *model.ChangeTicket, mode runMode) runOutcome {
	if h.Service == nil || h.Factory == nil {
		return errRunNotConfigured
	}
	rollback := mode == runRollback

	// 执行不继承请求 ctx：审批人关页面不应中断一条正在跑的 DDL。
	ctx, cancel := context.WithTimeout(context.Background(), h.execTimeout())
	defer cancel()

	// 整个语句执行期按批次占位。放在占位 UPDATE 之前：先占到 UPDATE 再发现
	// 批次被占，就得把已经改成 executing 的状态再改回去，没有干净的退路。
	if t.BatchID != "" {
		if !h.Tickets.LockBatch(t.BatchID) {
			if mode == runAfterApprove {
				// 审批已经落库：说实话，并告诉审批人怎么继续。
				return deferredRun(t, deferredBatchBusy)
			}
			return runOutcome{code: http.StatusConflict, msg: "该批次有工单正在执行或回滚，请等它结束后再试"}
		}
		defer h.Tickets.UnlockBatch(t.BatchID)
	}

	// 占位用独立的短超时 ctx：占位是平台库上的一条 UPDATE，不该吃语句执行的预算，
	// 更不能被它连累——语句跑满超时后才轮不到它，但两者绑在一起就没有退路了。
	bctx, bcancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer bcancel()

	sqlText, action := t.SQLText, "change.execute"
	var ok bool
	var err error
	if rollback {
		sqlText, action = t.RollbackSQL, "change.rollback"
		ok, err = h.Tickets.BeginRollback(bctx, t.ID, uid)
	} else {
		ok, err = h.Tickets.BeginExecute(bctx, t.ID)
	}
	if err != nil {
		if errors.Is(err, store.ErrTicketNotFound) {
			return runOutcome{code: http.StatusNotFound, msg: "工单不存在"}
		}
		if errors.Is(err, store.ErrTicketState) {
			return h.takenRun(t.ID)
		}
		// store 已经复核过（并且会重试落库）：走到这里说明占位确实没有生效（见 BeginExecute），语句没有执行。
		// 回 503 并明说「没有执行」：审批路径下审批已落库，工单停在 approved，稍后可再执行。
		// 走到这里 store 已经复核过占位状态（uncertain 时）并对不上：占位没有生效，
		// 语句没有执行。回 503 明说，并提醒工单可能仍显示为「执行中」——
		// 占位 UPDATE 的提交结果不确定、复核又读不到时，表里可能已经是 executing，
		// 那需要的是「重置为待执行」，而不是一直重试。
		log.Printf("change ticket %d begin: %v", t.ID, err)
		return runOutcome{code: http.StatusServiceUnavailable,
			msg: "无法确认执行占位，本次没有执行，请稍后重试；审批（如有）已经生效，不需要重新审批。" +
				"如果刷新后这张工单显示为「执行中」，说明占位已经写入，请用「重置为待执行」后再继续"}
	}
	if !ok {
		if mode == runAfterApprove {
			// 审批已落库而没占到：多半是批次顺序约束（前序还没执行成功）。重新读一次确认，
			// 不要凭猜——也可能是状态刚被别人改了。
			if cur, gerr := h.freshGet(t.ID); gerr == nil && cur.Status == model.TicketApproved {
				return deferredRun(t, deferredOrder)
			}
		}
		// 没抢到：要么已被别人执行，要么状态不对（如从未执行过的工单不能回滚）
		return h.takenRun(t.ID)
	}

	// 按数据源类型打开连接（SQL / Redis / MongoDB 三种形态，见 change_backend.go）。
	// 数据源类型与目标库都取自工单，而不是请求——执行阶段没有请求参数可用。
	var res changesvc.Result
	var execErr error
	var execOut changesvc.Outcome
	// notStarted：没能连上目标库（建连接失败，或 MySQL 的 USE 目标库失败），
	// 语句一条都没发出去。它与「语句跑了但报错」对外必须说清楚——
	// 后者才是批准人要去核实效果的那种。
	ds, dsErr := h.Datasrc.Get(ctx, t.DatasourceID)
	notStarted := dsErr != nil
	backend := changesvc.Backend{}
	// closeBackend 初始为 nil 而不是空函数：defer nil() 会 panic，
	// 而这段代码在「数据源读不到」时也必须能安全走完（它要回 500 给前端）。
	var closeBackend func()
	// execErr 可能已经被占位逻辑之外的错误占用（data source 读取失败），
	// 只有成功打开连接时才覆盖它。
	openErr := dsErr
	snap := decodeSnapshot(t.Snapshot)
	if dsErr == nil {
		backend, closeBackend, openErr = (&ChangeBackend{SQL: h.Factory, Redis: h.RedisFactory}).Open(ds)
		notStarted = openErr != nil
		execErr = openErr
	}
	if closeBackend != nil {
		defer closeBackend()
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
		// 必须在 FinishExecute 之后调用：UpdateRollback 的条件是 status = 'executed'，
		// 占位阶段表里还是 executing，提前写一定落 0 行（并被当成「状态不符」）。
		defer func(out changesvc.Outcome) {
			if dsErr == nil {
				h.saveGeneratedRollback(t.ID, out, snap)
			}
		}(execOut)
	}

	unknown := execErr != nil && res.OutcomeUnknown
	errText := ""
	if execErr != nil {
		errText = execErr.Error()
		if notStarted {
			// 没连上目标库：一条语句都没发出去，不能笼统地说「执行失败」让人去核实效果。
			errText = fmt.Sprintf("[没有执行] 没能连上目标库，语句没有发出去。请检查数据源配置与目标库是否存在。\n%s", errText)
		}
		if unknown {
			// 没拿到目标库的结果：不能报成普通的「执行失败」。普通的失败一定没生效，
			// 而这里改动可能已经落库（MySQL 的 DDL 会隐式提交），工单会记成 failed 但
			// 带上「结果未定」标记，允许回滚。
			// 回滚路径必须换一段话：对结果未定的回滚再点一次，不幂等的回滚语句
			// （SET v = v - 1、INSERT 回补）就是第二次改数据，不能引导用户「点回滚」。
			if rollback {
				errText = fmt.Sprintf("[结果未定] 回滚语句执行超时或被取消，没有拿到目标库的结果，撤回可能已经生效，也可能没有。"+
					"请先到目标库核实，再决定是否再次回滚；再次回滚会让回滚语句再执行一遍。\n%s", errText)
			} else {
				// 有自动回滚时引导「点回滚」；没有回滚语句（DDL / 需要手工补）时
				// 不能让人去点一个不存在的东西，改成「到目标库核实后手工处理」。
				hasRollback := strings.TrimSpace(t.RollbackSQL) != ""
				hint := "如已生效且需要撤回，可对这张工单点「回滚」。"
				if !hasRollback {
					hint = "这张工单没有可执行的回滚语句（结构变更需手工处理），核实后请直接在目标库处理。"
				}
				errText = fmt.Sprintf("[结果未定] 语句执行超时或被取消，没有拿到目标库的结果，改动可能已经生效"+
					"（例如 MySQL 的 DDL 会隐式提交）。请到目标库核实；%s\n%s", hint, errText)
			}
		}
		log.Printf("change ticket %d %s failed: %v", t.ID, action, execErr)
	}
	// 落结果的失败只记日志：语句已经在目标库执行了，这时给审批人回 500
	// 只会让人以为「没执行」而再点一次。工单会停在 executing（回滚路径停在已占位），
	// store 已经用独立的 ctx 重试过一次；仍失败时运行期出口是「重置为待执行」（Recover），
	// 或下次启动的 RecoverStuck，DBA 据此决定是否重试。
	//
	// 落库用独立的短超时 ctx，不与语句执行共用：语句跑满超时返回时
	// 原 ctx 已过期，共用的话落库必然失败——执行路径还能靠 RecoverStuck 救回，
	// 回滚路径则会卡在「已占位、未完成」上。
	fctx, fcancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer fcancel()
	var persistErr error
	if rollback {
		persistErr = h.Tickets.FinishRollback(fctx, t.ID, uid, res.AffectedRows, errText)
	} else {
		persistErr = h.Tickets.FinishExecute(fctx, t.ID, res.AffectedRows, res.ElapsedMs, errText, unknown)
	}
	if persistErr != nil {
		log.Printf("change ticket %d finish %s: %v", t.ID, action, persistErr)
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
	// 状态没记上时必须说出来：表里这张仍是 executing / executed（回滚占位还在），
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
			where = "表里它仍显示为「执行中」，在状态落定前执行、回滚与整批操作都不会继续"
		}
		note = strings.TrimSpace(errText + "\n" + fmt.Sprintf(
			"[结果未记上] %s，但工单状态写入失败，%s。请刷新确认工单的当前状态；在确认之前不要重试，重试会让语句再执行一次。",
			ran, where))
		if !rollback {
			note += "长时间没有变化时，可用「重置为待执行」把它放回待执行，再先到目标库核实。"
		}
	}
	// 审计的 ctx 在这里才建：它的预算是「写一条审计」的，不是「等语句跑完」的。
	// 建在 run 开头的话，语句一超过预算审计就必然写不进去，等于没修。
	actx, acancel := context.WithTimeout(context.Background(), changeAuditTimeout)
	defer acancel()
	auditEventCtx(actx, c, uid, username, action, t.DatasourceID, map[string]any{
		"ticket_id":       t.ID,
		"batch_id":        t.BatchID,
		"sql":             sqlText,
		"affected_rows":   res.AffectedRows,
		"elapsed_ms":      res.ElapsedMs,
		"error":           errText,
		"outcome_unknown": unknown,
		"persist_failed":  persistErr != nil,
		"persist_error":   errString(persistErr),
	})
	return runOutcome{body: gin.H{
		"ticket_id":     t.ID,
		"seq":           t.Seq,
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

// ListBatch 返回一个批次的全部工单（按执行顺序）。
//
// 申请人可以看自己的批次，其余人须是 DBA / superadmin——与 ListMine / List 同口径。
// 单张工单（batch_id 为空）不在讨论范围：它们没有「同批」可展示。
func (h *ChangeTicketHandler) ListBatch(c *gin.Context) {
	uid, _, role := currentUser(c)
	batchID := strings.TrimSpace(c.Param("batchId"))
	if batchID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "batch_id 必填"})
		return
	}
	items, err := h.Tickets.ListByBatch(c.Request.Context(), batchID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	if len(items) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "批次不存在"})
		return
	}
	// 与 404 同一文案：对非特权用户不区分「批次存在但不是我的」和「不存在」。
	// 更不能用 403——前端拦截器把 403 当成「角色在别处被改了」并强制重新登录，
	// 而这里只是看了一个别人的批次，重新登录解决不了，只会让人反复被踢出去。
	if !model.Role(role).IsPrivileged() {
		for _, t := range items {
			if t.UserID != uid {
				c.JSON(http.StatusNotFound, gin.H{"error": "批次不存在"})
				return
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"batch_id": batchID, "items": items})
}

// ApproveBatch 一键「整批通过」：按 seq 顺序逐张审批并执行，遇失败即停。
//
// 批次不是事务：第 3 条失败时前 2 条已经在目标库生效。所以这里的策略是
// **停**而不是继续——后面的语句多半依赖前面的结果，强行往下跑只会制造
// 更多需要回滚的改动。停下的后续工单（pending / approved）**不能再单独执行**：
// store 的顺序约束要求前序全部执行成功，而失败的工单没有重试入口。
// 出路只有两条：RollbackBatch 把已生效的部分逆序撤回，或申请人把剩余的
// 撤掉后修正语句重新提交。
//
// 请求时长：每张的执行上限是 execTimeout，N 张串行都在这一个请求里。
// 调用方的 HTTP 超时必须按条数放大（前端已按 10 分钟 × 条数设置）；
// 即便超时断开，已执行的工单状态与审计都已落库，重新 GET 批次即可看到进度。
//
// 开始前先检查整批不能有自己提交的工单：执行到一半才发现自审，
// 留下的是「批了一半」的状态，比一开始就拒绝糟得多。
func (h *ChangeTicketHandler) ApproveBatch(c *gin.Context) {
	uid, username, ok := h.requirePrivileged(c)
	if !ok {
		return
	}
	batchID := strings.TrimSpace(c.Param("batchId"))
	var req reviewReq
	_ = c.ShouldBindJSON(&req)

	items, code, msg := h.loadBatch(c, batchID)
	if code != 0 {
		c.JSON(code, gin.H{"error": msg})
		return
	}
	for _, t := range items {
		if t.UserID == uid {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("不能审批自己提交的工单（第 %d 条）", t.Seq)})
			return
		}
	}
	// 自动执行没配置时一张都不要批：批了也只能停在 approved，等人手动执行。
	if h.Service == nil || h.Factory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "自动执行未配置，请对工单逐张处理"})
		return
	}

	// 审批落库与审计用独立 ctx：批次是一个请求串行跑 N 张、每张最长几分钟，
	// 客户端超时 / 关页面是预期内的事。挂着请求 ctx 的话，当前这张跑完后
	// 下一张的 Approve 会因 ctx 取消而失败，批次在无人接收响应的情况下停住，
	// 结果行里还写着「请稍后重试」这种与真实原因无关的话。
	// ctx 每张各建一个：预算是「写一次审批」的，整批共用一个的话，
	// 第 1 张语句跑超过预算，后面的就全都批不了了。

	results := make([]gin.H, 0, len(items))
	for i := range items {
		t := items[i]
		// 每张执行前重读一次（独立 ctx）：落结果没记上时表里会停在 executing，
		// 而这里必须按**表里的真实状态**决定跳不跳过——跳过已执行的很正常，
		// 跳过「其实没记上、可能已经生效」的那张就是把真正的问题藏起来。
		if cur, gerr := h.freshGet(t.ID); gerr == nil {
			t = *cur
		}
		switch t.Status {
		case model.TicketExecuted:
			// 已执行过（上次整批通过中途失败后再点）：跳过，不重复执行。
			results = append(results, gin.H{"ticket_id": t.ID, "seq": t.Seq, "status": t.Status, "skipped": true})
			continue
		case model.TicketApproved:
			// 审批过但没执行成功（如进程崩溃后被 RecoverStuck 推回）：直接执行。
		case model.TicketPending:
		bctx, bcancel := context.WithTimeout(context.Background(), changeApproveTimeout)
		err := h.Tickets.Approve(bctx, t.ID, uid, req.Comment)
		bcancel()
		if err == nil {
			// 审计另起一个 ctx：与 Approve 共用的话，Approve 把预算吃掉时审计静默丢失。
			actx, acancel := context.WithTimeout(context.Background(), changeAuditTimeout)
			auditEventCtx(actx, c, uid, username, "change.approve", t.DatasourceID, map[string]any{
				"ticket_id": t.ID, "batch_id": batchID, "user_id": t.UserID, "comment": req.Comment,
			})
			acancel()
		}
		if err != nil {
				results = append(results, h.stopItem(t, "审批失败", err))
				h.finishBatch(c, batchID, results, true, batchApproveStopped)
				return
			}
			t.Status = model.TicketApproved
		default:
			// rejected / canceled / failed / rolled_back / rollback_failed / executing：
			// 这一张不会变成 executed，后面的语句就轮不到执行，没有继续的意义。
			if t.Status == model.TicketExecuting {
				// 多半是结果没记上、并没有人在执行：按「可整批回滚」去点只会得到「正在执行中」。
				results = append(results, gin.H{
					"ticket_id": t.ID, "seq": t.Seq, "status": t.Status,
					"error": fmt.Sprintf("第 %d 条显示为「执行中」，无法按顺序继续，批次已停止；剩余工单未处理。如果确认没有人在执行，可用「重置为待执行」，再先到目标库核实",
						t.Seq),
				})
			} else {
				results = append(results, gin.H{
					"ticket_id": t.ID, "seq": t.Seq, "status": t.Status,
					"error": fmt.Sprintf("第 %d 条状态为「%s」，无法按顺序继续，批次已停止；剩余工单未处理。已生效的改动可整批回滚，剩余的可撤销后重新提交",
						t.Seq, changeStatusText(t.Status)),
				})
			}
			h.finishBatch(c, batchID, results, true, batchApproveStopped)
			return
		}
		o := h.run(c, uid, username, &t, runAfterApprove)
		if o.code != 0 {
			results = append(results, gin.H{"ticket_id": t.ID, "seq": t.Seq, "status": t.Status, "error": o.msg})
			h.finishBatch(c, batchID, results, true, batchApproveStopped)
			return
		}
		results = append(results, o.body)
		if o.body["deferred"] == true {
			// 审批生效了但没有执行（前序没执行成功 / 批次被占）：这张停在 approved，
			// 后面的轮不到。原因写在结果行里，处理完再点「整批通过」会从它继续。
			h.finishBatch(c, batchID, results, true, batchApproveStopped)
			return
		}
		if o.body["persist_failed"] == true {
			// 先于「执行失败」判断：语句失败（或超时、结果未定）**并且**状态没记上时，
			// 表里这张是 executing 而不是 failed。按执行失败的文案提示「可整批回滚」，
			// DBA 照做会得到「正在执行中」——没有任何人在执行，等不到；再点整批通过
			// 同样停在它这里。真实原因只有一个：结果没记上，先把它落定。
			h.finishBatch(c, batchID, results, true, batchPersistStopped)
			return
		}
		if o.body["status"] != model.TicketExecuted {
			// 执行失败：停。后面的语句多半依赖这一条的结果。
			h.finishBatch(c, batchID, results, true, batchApproveStopped)
			return
		}
	}
	h.finishBatch(c, batchID, results, false, "")
}

// RollbackBatch 整批逆序回滚：从最后一条生效的开始，逐张回滚，遇失败即停。
//
// 逆序是必须的而不是偏好：第 2 条引用了第 1 条建出来的表，先回滚第 1 条
// 会让第 2 条的回滚语句报错。已经回滚过的（rolled_back）跳过，没执行过的
// （pending / rejected / canceled）没有可回滚的内容，也跳过——
// 所以中途失败后再点一次是安全的，不会重复回滚。
// 上次回滚失败的（rollback_failed）会再试一次：失败多半是因为当时后序的
// 改动还在，逆序走到它时通常就能过了；再失败仍然停在这里。
// 执行超时、结果未定的（failed 且 exec_unknown）不跳过：语句可能已经生效，
// 跳过它并回「全部完成」会让 DBA 以为整批撤干净了。普通的 failed 才是「没有可回滚的内容」。
func (h *ChangeTicketHandler) RollbackBatch(c *gin.Context) {
	uid, username, ok := h.requirePrivileged(c)
	if !ok {
		return
	}
	items, code, msg := h.loadBatch(c, strings.TrimSpace(c.Param("batchId")))
	if code != 0 {
		c.JSON(code, gin.H{"error": msg})
		return
	}
	if h.Service == nil || h.Factory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "change ticket service not configured"})
		return
	}

	batchID := items[0].BatchID
	results := make([]gin.H, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		t := items[i]
		switch t.Status {
		case model.TicketRolledBack:
			results = append(results, gin.H{"ticket_id": t.ID, "seq": t.Seq, "status": t.Status, "skipped": true})
			continue
		case model.TicketExecuted, model.TicketRollbackFailed:
			// 可回滚（后者是重试）。
		case model.TicketFailed:
			// 只有执行超时、结果未定的才回滚；普通 failed 跳过（见函数注释）。
			if !t.ExecUnknown {
				results = append(results, gin.H{"ticket_id": t.ID, "seq": t.Seq, "status": t.Status, "skipped": true})
				continue
			}
		case model.TicketExecuting:
			// 正在执行（多半是进程在执行途中崩溃、还没重启）：不是「没有可回滚的内容」，
			// 而是结果未定。标成跳过并回「全部处理完成」会让人以为整批已经撤干净了。
			results = append(results, gin.H{
				"ticket_id": t.ID, "seq": t.Seq, "status": t.Status,
				"error": fmt.Sprintf("第 %d 条正在执行中，结果未定，整批回滚已停止；请等它结束，或确认没有人在执行后用「重置为待执行」，再先到目标库核实", t.Seq),
			})
			h.finishBatch(c, batchID, results, true, batchRollbackStopped)
			return
		default:
			results = append(results, gin.H{"ticket_id": t.ID, "seq": t.Seq, "status": t.Status, "skipped": true})
			continue
		}
		o := h.run(c, uid, username, &t, runRollback)
		if o.code != 0 {
			results = append(results, gin.H{"ticket_id": t.ID, "seq": t.Seq, "status": t.Status, "error": o.msg})
			h.finishBatch(c, batchID, results, true, batchRollbackStopped)
			return
		}
		results = append(results, o.body)
		if o.body["persist_failed"] == true {
			// 同 ApproveBatch，且同样先于「没回滚成功」判断：回滚失败（含超时、结果未定）
			// 并且状态没记上时，表里这张仍是 executed，序号更小的一定回滚不了，
			// 与其让它在下一轮以「工单已被处理」停下，不如在这里说明真实原因。
			h.finishBatch(c, batchID, results, true, batchRollbackPersistStopped)
			return
		}
		if o.body["rollback_unknown"] == true {
			// 回滚语句超时、结果未定：这不是「回滚语句不适用」，不能引导去点「无需回滚」——
			// 撤回可能已经生效，标成「无需回滚」会把真实结果盖掉。
			h.finishBatch(c, batchID, results, true, batchRollbackUnknown)
			return
		}
		if o.body["status"] != model.TicketRolledBack {
			// 回滚语句本身跑不通：分两种原因，提示不同。
			if t.ExecUnknown && o.body["persist_failed"] != true {
				// 这张的前向语句结果未定。多半是它其实没生效（超时发生在锁等待阶段），
				// 回滚语句要删的东西根本不存在——再试多少次都一样，后序却卡在这里撤不掉。
				h.finishBatch(c, batchID, results, true, batchRollbackNotApplicable)
				return
			}
			h.finishBatch(c, batchID, results, true, batchRollbackStopped)
			return
		}
	}
	h.finishBatch(c, batchID, results, false, "")
}

// loadBatch 取出一个批次的全部工单；不存在或是单张工单时给出对应的错误。
func (h *ChangeTicketHandler) loadBatch(c *gin.Context, batchID string) ([]model.ChangeTicket, int, string) {
	if batchID == "" {
		return nil, http.StatusBadRequest, "批次 ID 不能为空"
	}
	items, err := h.Tickets.ListByBatch(c.Request.Context(), batchID)
	if err != nil {
		return nil, http.StatusInternalServerError, "internal error"
	}
	if len(items) == 0 {
		return nil, http.StatusNotFound, "批次不存在"
	}
	return items, 0, ""
}

// stopItem 把 store 的条件更新失败转成批次结果里的一行。
func (h *ChangeTicketHandler) stopItem(t model.ChangeTicket, what string, err error) gin.H {
	// 条件更新 0 行 = 状态在读取之后被别人改了 / 工单已不存在；其余是存储层故障。
	reason := "工单状态已变化，请刷新后查看"
	if err != nil && !errors.Is(err, store.ErrTicketState) && !errors.Is(err, store.ErrTicketNotFound) {
		reason = "请稍后重试"
	}
	return gin.H{"ticket_id": t.ID, "seq": t.Seq, "status": t.Status, "error": what + "：" + reason + "。批次已停止，剩余工单未处理"}
}

// 批次中途停止时的说明。两种操作停下的含义不同：通过停在「后面的还没执行」，
// 回滚停在「序号更小的还没撤回」——后者再提示「可整批回滚」就成了循环指引。
const (
	batchApproveStopped  = "中途已停止：后面的工单未执行。已生效的改动可整批回滚，未执行的可撤销后修正语句重新提交"
	batchRollbackStopped = "中途已停止：序号更小的工单尚未回滚。回滚失败多是因为后序的改动还在，修正原因后可再次整批回滚（已回滚的会跳过）"
	// 前向结果未定的工单回滚失败：回滚语句多半本来就不适用，再试也没用。
	batchRollbackNotApplicable = "中途已停止：有一张工单的前向执行结果未定，它的回滚语句跑不通——很可能是前向语句其实没有生效，回滚语句要撤的东西不存在。" +
		"请先到目标库核实：确认没生效，就对它点「无需回滚」，之后可再次整批回滚（已回滚的会跳过）；已生效则修正原因后再试"
	// 语句已经在目标库跑过、工单状态却没写进去：后面的一定过不了顺序约束，
	// 而且再点一次会让语句重跑。两条路径停下来的样子不同，分开说。
	batchPersistStopped = "中途已停止：有一张工单的语句已尝试执行，但结果没有记上，它当前显示为「执行中」。在它的状态落定之前，整批通过与整批回滚都不会继续；其余工单未处理。" +
		"可用「重置为待执行」放回后先到目标库核实，不要直接重试（重试会让语句再执行一次）"
	batchRollbackUnknown = "中途已停止：有一张工单的回滚语句执行超时，没有拿到目标库的结果——撤回可能已经生效，也可能没有。" +
		"请先到目标库核实，再决定是否继续回滚；不要把它标成「无需回滚」，那会盖掉真实结果"
	batchRollbackPersistStopped = "中途已停止：有一张工单的回滚语句已尝试执行，但结果没有记上，它当前仍显示为「已执行」。它落定之前其余的都撤不了；其余工单未处理。" +
		"请先刷新确认它的状态，不要立即重试（重试会让回滚语句再执行一次）"
)

// finishBatch 写批次的统一响应。results 里的顺序：通过按 seq 升序，回滚按 seq 降序。
// stoppedMsg 非空表示中途停止，它就是给用户看的停止说明。
func (h *ChangeTicketHandler) finishBatch(c *gin.Context, batchID string, results []gin.H, stopped bool, stoppedMsg string) {
	msg := "全部处理完成"
	if stopped {
		msg = stoppedMsg
	}
	c.JSON(http.StatusOK, gin.H{"batch_id": batchID, "stopped": stopped, "message": msg, "results": results})
}

// changeStatusText 是工单状态的中文说法，用于拼提示。
func changeStatusText(s model.ChangeTicketStatus) string {
	switch s {
	case model.TicketPending:
		return "待审批"
	case model.TicketApproved:
		return "已通过待执行"
	case model.TicketExecuting:
		return "执行中"
	case model.TicketExecuted:
		return "已执行"
	case model.TicketFailed:
		return "执行失败"
	case model.TicketRolledBack:
		return "已回滚"
	case model.TicketRollbackFailed:
		return "回滚失败"
	case model.TicketRejected:
		return "已驳回"
	case model.TicketCanceled:
		return "已撤销"
	}
	return string(s)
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
//
// 角色门禁**刻意**用 403：前端拦截器据此清会话并让用户重新登录取最新身份，
// 这正是「角色在别处被改了、本地缓存还是旧值」时需要的行为。
// 但资源级的拒绝（不是自己的批次、没授权的库）不能照抄成 403——那种情况
// 重新登录解决不了，见 ListBatch 与 Create 里的说明。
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

// writeChangeStoreError 处理工单表（平台库）操作返回的错误：只认两个哨兵，
// 其余一律 500 + 通用提示，原文只进日志。
//
// 不走 writeChangeError 的 default：那条分支为了保留目标库的排错信息会把原文
// 以 400 回给前端，而平台库的错误原文带着连接串参数、SQLSTATE 这类内部细节，
// 400 还会让人以为是自己请求写错了。只有探测 / 探连（probeWrite）的错误才回原文。
func writeChangeStoreError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrTicketNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "工单不存在"})
	case errors.Is(err, store.ErrTicketState):
		c.JSON(http.StatusConflict, gin.H{"error": "工单已被处理或当前状态不允许该操作，请刷新后查看"})
	default:
		log.Printf("change ticket store: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "工单数据暂时无法读写，请稍后重试；操作没有生效"})
	}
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
