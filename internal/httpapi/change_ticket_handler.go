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
// 父单方法以父单 id 为参数；*Item 方法以子单 id 为参数。
type ChangeTicketStore interface {
	// CreateTicket 建出一张父单与它的全部子单（单事务），返回父单 id。
	CreateTicket(ctx context.Context, t *model.ChangeTicket) (int64, error)
	// CreatePromotion / GetPromotionBySource 是跨数据源流转（旧名「跨环境流转」）记录的读写。
	//
	// 防重复流转**不能**靠「先 GetPromotionBySource 再 CreatePromotion」：
	// 两步之间有竞态窗口，两个人同时点会双双查到「没流转过」，
	// 然后各建一张生产单。最终防线是 source_ticket_id 上的 UNIQUE，
	// store 把冲突翻译成 ErrTicketPromoted。
	CreatePromotion(ctx context.Context, p *model.ChangeTicketPromotion) error
	GetPromotionBySource(ctx context.Context, sourceTicketID int64) (*model.ChangeTicketPromotion, error)
	// Get 返回父单及其子单。
	Get(ctx context.Context, id int64) (*model.ChangeTicket, error)
	ListByStatus(ctx context.Context, status string) ([]model.ChangeTicket, error)
	ListByUser(ctx context.Context, userID int64) ([]model.ChangeTicket, error)
	ListItems(ctx context.Context, ticketID int64) ([]model.ChangeTicketItem, error)
	Approve(ctx context.Context, id, reviewerID int64, comment string) error
	Reject(ctx context.Context, id, reviewerID int64, comment string) error
	Cancel(ctx context.Context, id, userID int64) error
	// Discard 作废一张「刚建成、还没有任何执行证据」的工单，供平台自己补偿用。
	//
	// 与 Cancel 的区别是**不按状态判**：Cancel 只认 pending / approved，
	// 而流转撞并发时新单可能已被自动执行链路推过 approved，用 Cancel 必然失败，
	// 于是「已自动撤销」就成了谎话。Discard 只认「建单人 + 一条语句都没执行过」。
	Discard(ctx context.Context, id, ownerID int64) error
	// BeginTicketExecute 把父单推进到 executing（首跑或续跑）；FinishTicketExecute 按子单重算父单状态。
	BeginTicketExecute(ctx context.Context, id int64) (bool, error)
	FinishTicketExecute(ctx context.Context, id int64) error
	// RefreshStatus 对停在 executing 的父单重算状态（子单 recover 后用）。
	RefreshStatus(ctx context.Context, id int64) (bool, error)
	// BeginTicketRollback / FinishTicketRollback 是整单回滚的父单占位与落结果。
	BeginTicketRollback(ctx context.Context, id, by int64) (bool, error)
	FinishTicketRollback(ctx context.Context, id, by int64, affected int64, rollbackErr string) error
	BeginItemExecute(ctx context.Context, id int64) (bool, error)
	// FinishItemExecute 的 unknown 表示没拿到目标库的结果（超时 / 取消），语句可能已生效。
	FinishItemExecute(ctx context.Context, id int64, affected int64, elapsedMs int64, execErr string, unknown bool) error
	BeginItemRollback(ctx context.Context, id, by int64) (bool, error)
	// FinishItemRollback 只认本次占位人（rollback_by = by）：别的操作人改过的行不能被覆盖。
	FinishItemRollback(ctx context.Context, id, by int64, affected int64, rollbackErr string) error
	// RecoverItem 把一条停在 executing 的子单推回 approved（运行期出口）：
	// 仅当本进程没有人在执行它时成立，返回是否生效。
	RecoverItem(ctx context.Context, id int64) (bool, error)
	// SkipItemRollback 由 DBA 标记「前向语句核实未生效、无需回滚」：仅限前向结果未定的
	// failed / rollback_failed，落成 rolled_back 并把说明写进 rollback_error。
	SkipItemRollback(ctx context.Context, id, by int64, note string) error
	// UpdateItemRollback 执行成功后补齐子单的回滚语句（INSERT 的主键只有执行后才知道）。
	UpdateItemRollback(ctx context.Context, id int64, rollbackSQL, source, warning string, snap []byte) error
	// LockTicket / UnlockTicket 在整个执行 / 回滚期按工单占位（见 store.ChangeTicketStore.LockTicket）。
	LockTicket(id int64) bool
	UnlockTicket(id int64)
}

// ChangeTicketHandler 处理数据更新工单：提交、审批（通过即自动执行）、回滚。
//
// 权限口径：
//   - 提交：developer 须对目标库有 read 授权（与查询同一粒度），管理角色免授权；
//   - 审批 / 执行 / 回滚 / 重置卡住的工单 / 标记无需回滚：仅 dba / superadmin（model.Role.IsPrivileged）；
//   - 允许审批自己提交的工单：dba / superadmin 本身免授权，自提的单子若也要等另一个
//     管理角色来批，就成了「自己的操作卡在自己手上」。自审会如实记进审计
//     （reviewer_id 与 user_id 相同），事后可查。
type ChangeTicketHandler struct {
	Tickets ChangeTicketStore
	Datasrc DatasourceStore
	Factory AdapterFactory
	// RollbackFactory 是**回滚专用**的连接工厂：不校验 PG 库白名单。
	//
	// 白名单被收窄之后，已执行的工单仍然必须能回滚——回滚的目标库是工单里
	// 已经记死的既成事实。nil 时回落 Factory（保持既有行为）。
	RollbackFactory AdapterFactory
	// RedisFactory 构造 Redis 连接（变更链路复用查询的客户端）。
	RedisFactory RedisTargetFactory
	Service      *changesvc.Service
	Enforcer     querysvc.Enforcer
	// ExecTimeout 是执行（含回滚）的总超时，含落库时间。
	// 0 表示取 Service.Timeout 再加 30 秒。
	ExecTimeout time.Duration
}

// changeStatementReq 是工单里的一条变更语句（提交后一条语句一个子单）。
//
// 回滚语句**不再由任何人填写**：平台按执行前采集的原值自动生成。
// 接收端刻意保留 `rollback_sql` 字段并忽略它（不报错），是因为旧前端 / 脚本
// 还会带这个字段——直接报「未知字段」会让那些调用方以为整个接口坏了。
//
// 刻意不加 binding tag：嵌套结构的校验错误只能退化成「请求参数不合法」
// （见 publicFieldName），而「第 2 条语句为空」这种提示对用户才有用，
// 所以逐条校验放在 Create 里手写。
type changeStatementReq struct {
	SQLText string `json:"sql_text"`
	// Deprecated: 已忽略，回滚语句由平台生成。
	RollbackSQL string `json:"rollback_sql"`
}

type createChangeTicketReq struct {
	DatasourceID int64  `json:"datasource_id" binding:"required"`
	Database     string `json:"database" binding:"required"`
	// DBName 是 PostgreSQL 的目标 database（迁移 0042）。PG 必填，
	// 其它类型留空——它们的 database 已经包含库维度。
	DBName string `json:"db_name"`
	// Description 是变更说明：为什么改、改什么、影响范围，一段话说完。
	// 它取代了早先分开的 title / reason 两个字段（申请页只填一栏）。
	Description string `json:"description"`
	// Deprecated: 已合并进 description，仍接收但忽略（旧前端 / 脚本还会带）。
	// 只在两者都没给时用它兜底，让老调用方不至于一律 400。
	Title string `json:"title"`
	// Deprecated: 同上，已合并进 description。
	Reason string `json:"reason"`
	// 单条写法（兼容旧前端）：sql_text 直接给。
	SQLText string `json:"sql_text"`
	// Deprecated: 已忽略，回滚语句由平台生成。
	RollbackSQL string `json:"rollback_sql"`
	// 多条写法：按执行顺序给出，每项一条语句。**后端不拆分**；单条写法等价于只有一个元素。
	// 所有语句属于同一张工单（父单 + N 子单），用户只看到一张单子。
	Statements []changeStatementReq `json:"statements"`
	// ScheduledAt 是定时执行的时刻（RFC3339）。空表示立即执行。
	//
	// 用字符串而不是 time.Time：格式错误时我们要给一句中文提示
	// （「定时执行时间格式不正确」），而 time.Time 的 JSON 解码失败
	// 会被 binding 统一成「请求参数不合法」，用户看不出是哪一项错了。
	ScheduledAt string `json:"scheduled_at"`
}

// maxChangeBatch 是一张工单的语句上限。整张工单在一个请求里顺序执行，
// 条数越多请求越长（见前端 CHANGE_TICKET_HTTP_TIMEOUT_MS），也越难让审批人看懂。
const maxChangeBatch = 20

// maxDescriptionRunes 是变更说明的字数上限（按字符算，不是字节）。
// 说明是审批人唯一的判断依据，太短没用、太长没人看。
const maxDescriptionRunes = 2000

// mergeTitleReason 把旧接口的 title / reason 拼成一段变更说明。
//
// 只为兼容老调用方保留：两段都有时用「：」隔开，只有一段时原样返回。
func mergeTitleReason(title, reason string) string {
	switch {
	case title == "":
		return reason
	case reason == "":
		return title
	default:
		return title + "：" + reason
	}
}

// Create 提交工单：一张父单 + N 条子单（每条语句一个子单）。
//
// 真正的编排在 createTicket（change_create.go）：MCP 的 submit_change_ticket
// 走同一个函数。这里只负责 HTTP 层的事——绑参、拼说明、审计、通知、状态码。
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
	req.DBName = strings.TrimSpace(req.DBName)
	req.Description = strings.TrimSpace(req.Description)
	// 老调用方只带 title / reason：拼成一段说明，别让他们平白吃 400。
	if req.Description == "" {
		req.Description = mergeTitleReason(strings.TrimSpace(req.Title), strings.TrimSpace(req.Reason))
	}

	// 归一成语句列表：单条写法等价于只有一个子单的工单。
	// 两种写法同时给时直接拒：静默丢掉其中一半，会让申请人以为另一半天提交了。
	if len(req.Statements) == 0 {
		req.Statements = []changeStatementReq{{SQLText: strings.TrimSpace(req.SQLText)}}
	} else if strings.TrimSpace(req.SQLText) != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "sql_text 与 statements 只能用一种写法"})
		return
	}
	n := len(req.Statements)
	if n > maxChangeBatch {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("一次最多提交 %d 条语句，当前 %d 条", maxChangeBatch, n)})
		return
	}
	if req.Description == "" || len([]rune(req.Description)) > maxDescriptionRunes {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("变更说明必填，且不超过 %d 字", maxDescriptionRunes)})
		return
	}

	scheduledAt, serr := parseScheduledAt(req.ScheduledAt, time.Now())
	if serr != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": serr.Error()})
		return
	}

	uid, username, role := currentUser(c)
	stmts := make([]string, 0, n)
	for _, s := range req.Statements {
		// 旧调用方带过来的回滚语句一律丢弃：回滚只能由平台按原值生成，
		// 接受了它就会出现「平台以为能回滚、实际是别人随手写的一句话」。
		stmts = append(stmts, s.SQLText)
	}

	res, err := h.createTicket(c.Request.Context(), Actor{
		UserID:    uid,
		Username:  username,
		Role:      model.Role(role),
		IP:        c.ClientIP(),
		UserAgent: c.Request.UserAgent(),
	}, CreateTicketInput{
		DatasourceID: req.DatasourceID,
		Database:     req.Database,
		DBName:       req.DBName,
		Description:  req.Description,
		Statements:   stmts,
		ScheduledAt:  scheduledAt,
	})
	if err != nil {
		if errors.Is(err, ErrAuthzNotConfigured) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authz not configured"})
			return
		}
		var ie *inputError
		if errors.As(err, &ie) {
			// 「要操作的对象不存在」用 404，与 writePromoteError 同口径。
			//
			// 早先这里对一切 inputError 都回 400，于是 createTicket 里
			// 「数据源不存在」那个分支对外**永远**是 400，测试也只能断言
			// 一个模糊的「非 500」——第 15 轮复核实测：把 createTicket 的
			// 哨兵判定整个删掉、`%w` 改成 `%v`，httpapi 包照样全绿。
			// 也就是说第 12 轮那个 High（平台库瞬断 → 「数据源不存在」）
			// 在本入口上可以被无声改回去。要让断言有区分力，先得有区分力
			// 的状态码。
			//
			// 400 与 404 的差别对人也是实的：400 读作「你填的请求有问题」，
			// 用户会去翻表单；404 才读作「这个数据源不在了」，对应
			// 「核对数据源 / 找管理员」这个正确处置。
			if ie.notFound {
				c.JSON(http.StatusNotFound, gin.H{"error": ie.Error()})
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": ie.Error()})
			return
		}
		log.Printf("create change ticket (ds=%d): %v", req.DatasourceID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}

	// 独立短超时：提交本身是同步的，但审计不该因为请求刚结束就写不进去
	actx, acancel := context.WithTimeout(context.Background(), changeAuditTimeout)
	defer acancel()
	// 每条语句都记下来：只记第 1 条的话，审计里看不出后面改了什么
	auditEventCtx(actx, c, uid, username, "change.submit", res.DatasourceID, map[string]any{
		"ticket_id":   res.TicketID,
		"database":    res.Database,
		// 用 res.Description（落库值）而不是 req.Description：两条入口
		// （网页 / MCP）在审计里必须是同一个值，否则「按说明检索」会漏单。
		"description": res.Description,
		"statements":  res.StatementCount,
		"sql":         firstSQL(res),
		"sql_list":    res.SQLList,
		// 与 MCP 那条对齐：按 detail->>'source' 过滤时能覆盖全部记录，
		// 否则只有脚本提的单子带来源，网页提的这条查不出来。
		"source": "web",
		// 定时单的计划时间必须进审计：审计是事后唯一的事实来源，
		// 没有这一项就分不出「这张单当时是定时的、几点跑」——
		// 只能靠工单表当前值去猜，而计划时间之后还可能被别的路径改。
		// 没有排期时写 JSON null（detail->>"scheduled_at" 取不到值），
		// 与「立即执行」语义一致。
		"scheduled_at": scheduledAuditValue(res.ScheduledAt),
	})
	// 通知 DBA 群：有新的待审批工单。正文只有单据号、目标库与条数，
	// 不含变更说明与 SQL（见 notifyEvent 的注释）。
	//
	// 直接走 notifyEvent 而不是 deliverChangeSubmitted：只有这里拿得到
	// 真实的 gin 上下文（审计要记 IP 与 User-Agent）。正文与链接在
	// deliverChangeSubmitted 里也是同一份，两条入口不会各说一套。
	//
	// 申请人是提单人自己；提交事件没有审批人（传 0）。
	notifyEvent(c, "change", "change.submit",
		changeTicketSubmitLines(res),
		"/changes/review", map[string]string{"ticket": itoaInt64(res.TicketID)},
		changeTicketSubmitDetail(res), uid, 0)

	c.JSON(http.StatusCreated, gin.H{"id": res.TicketID})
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
	return what + "不合法：" + changeSQLErrorText(err)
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
	return ErrChangeBackendNotConfigured
}

// insertPendingRollback 判断这条变更的回滚是否「要等执行后才能生成」。
//
// 只有 INSERT 会这样：撤回要做的事是「删掉这次插进去的行」，而主键由数据库生成，
// 只有执行后才知道插了哪些。三种数据源都用各自的机制在提交时先记下起点：
//
//	MySQL      —— information_schema 的自增计数器（执行前）→ LAST_INSERT_ID（执行后）
//	PostgreSQL —— pg_sequences 的序列值（执行前）→ currval / 区间（执行后）
//	MongoDB    —— 文档自带 _id（提交时就已知，见 ParseMongoChange 的强制校验）
func insertPendingRollback(t model.DatasourceType, sqlText string) bool {
	switch t {
	case model.TypeMySQL, model.TypePostgreSQL:
		return changesvc.IsInsertStatement(sqlText)
	case model.TypeMongoDB:
		ch, err := adapter.ParseMongoChange(sqlText)
		if err != nil {
			return false
		}
		if ch.Op != adapter.MongoInsertOne && ch.Op != adapter.MongoInsertMany {
			return false
		}
		// 解析阶段已强制要求带 _id，但回滚语句仍要到执行后才有意义
		return len(adapter.InsertedIDs(ch)) > 0
	}
	return false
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

// Get 返回一张工单（父单 + 全部子单）。申请人本人或管理角色可查，其余一律 404：
// 与「不是自己的工单不给看」同一口径——不用 403，前端拦截器会把 403 当掉线强制重登。
func (h *ChangeTicketHandler) Get(c *gin.Context) {
	uid, _, role := currentUser(c)
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	t, err := h.Tickets.Get(c.Request.Context(), id)
	if err != nil {
		writeChangeStoreError(c, err)
		return
	}
	if !model.Role(role).IsPrivileged() && t.UserID != uid {
		c.JSON(http.StatusNotFound, gin.H{"error": "工单不存在"})
		return
	}
	c.JSON(http.StatusOK, t)
}

// Approve 审批通过父单，并按计划时间分流：有计划时间的单只落 approved 等调度器，
// 没有的**立即执行**全部语句。
//
// 先落 approved 再执行：状态提交之后工单就不会因为进程崩溃而丢失；
// 执行途中崩溃会停在 executing，由启动时 RecoverStuck 按子单重算。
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
	// 审批意见会持久化进 review_comment 并入审计，与「核实说明 / 变更原因」同口径限长。
	if len([]rune(req.Comment)) > 2000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "审批意见不超过 2000 字"})
		return
	}

	existing, err := h.Tickets.Get(c.Request.Context(), id)
	if err != nil {
		writeChangeStoreError(c, err)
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
		"ticket_id":  id,
		"user_id":    existing.UserID,
		"database":   existing.Database,
		"statements": len(existing.Items),
		"comment":    req.Comment,
	})

	// 定时单：审批生效、**不执行**，等调度器到点。
	//
	// 这是本功能最要紧的一条分支：漏了它，定时单会在审批瞬间就跑掉。
	// 必须排在下面「Service / Factory 未配置」之前：定时单本来就不该立刻执行，
	// 若走到那条分支，会回一句「平台没有启用自动执行」——那是假的，
	// 会把部署问题诬成「这张单没人管」，而实际它在等计划时间。
	//
	// 具体说法分四档，判据统一在 approveScheduledBranch：还没到点（等调度器）、
	// 已过点没人认领（必须人点「执行」）、已认领且仍在窗口内（平台已接管）、
	// 已认领但早已出窗（平台已放弃）。四档不能合并：处置动作彼此相反，
	// 说错一档 DBA 就会重复审批或去点一个必然 409 的按钮。
	if existing.ScheduledAt != nil {
		// 分档用**审批之后**重读的快照，不能用 existing。
		//
		// existing 是 439 行、Approve 落库**之前**取的。这中间有个真实窗口：
		// 计划时间已过但还在 24h 补跑窗口内的单，调度器会在同一时刻认领它。
		// 若沿用审批前的快照，此时 fired_at 仍是 NULL，于是回一句「平台不会
		// 自动执行，请点『执行』」——而调度器正在跑它。审批人照着点，撞上
		// 执行占位回 409，进而以为审批没生效、反复重试。
		// （这正是上一轮「已认领优先于时间」想修的那类事故，只是窗口更小。）
		//
		// 只有定时单会付这一次读：立即执行的单根本不进这个分支。读失败就退回
		// 原快照——宁可给一个可能略旧的说法，也不能因为「读不到最新状态」
		// 让审批请求变成 500（审批已经落库了）。
		if fresh, gerr := h.Tickets.Get(bctx, id); gerr == nil {
			existing = fresh
		}
		// 已认领（fired_at 非空）的单有两种命运，说反了后果都严重：
		//   计划时间还在 24h 补跑窗口内 → 平台正在/刚刚跑它，什么都别做；
		//   计划时间早已出窗（fired_at 是 MarkScheduleMissed 写的）→ 平台已经
		//   明确放弃这一轮，永远不会再跑，必须人点「执行」。
		// 早先这里只判 fired_at 非空就回「平台已经开始处理」，于是漏跑单的
		// 审批人会一直等一个不会来的执行结果。
		//
		// 群消息与响应正文还必须用**同一个时刻**分档（下面只读一次 now）：
		// 各取一次 time.Now() 时，若恰好跨过 24h 补跑窗口边界，群消息会说
		// 「平台已接管」而正文回「请手动点执行」，两个 DBA 都以为对方该动手。
		now := time.Now()
		claim := changeApproveScheduledLines(existing, now)
		h.notifyChange(c, "change.approve", existing, claim)
		// 四档由 approveScheduledBranch 统一判，与群消息共用同一个判据。
		// **已认领优先于「到点没到点」**：认领之后平台已经在跑它了。
		switch approveScheduledBranch(existing, now) {
		case approveBranchClaimedExpired:
			h.respondTicket(c, h.deferredTicket(c, existing, deferredScheduledMissed))
		case approveBranchClaimed:
			h.respondTicket(c, h.deferredTicket(c, existing, deferredScheduledFired))
		case approveBranchFuture:
			h.respondTicket(c, h.deferredTicket(c, existing, deferredScheduledFuture))
		default:
			h.respondTicket(c, h.deferredTicket(c, existing, deferredScheduledPast))
		}
		return
	}

	// 自动执行。Service / Factory 未配置时停在 approved，由 DBA 手动执行。
	// 与其它「已审批未执行」的分支同一形状（deferred），前端据此提示「通过成功但未执行」。
	if h.Service == nil || h.Factory == nil {
		// 没有自动执行时也要通知：工单停在「已通过待执行」，需要人去点执行。
		h.notifyChange(c, "change.approve", existing,
			changeNotifyLines(existing.ID, existing.DatasourceName, existing.Database,
				len(existing.Items), model.TicketApproved, 0))
		c.JSON(http.StatusOK, gin.H{"ticket_id": id, "status": model.TicketApproved, "deferred": true,
			"stopped": true,
			"error":   "已审批通过，但平台没有启用自动执行，本次没有执行任何语句；稍后由 DBA 在工单里手动执行，不需要重新审批"})
		return
	}

	h.notifyChange(c, "change.approve", existing,
		changeNotifyLines(existing.ID, existing.DatasourceName, existing.Database,
			len(existing.Items), model.TicketApproved, 0))

	h.respondTicket(c, h.runTicket(c, uid, username, existing, runAfterApprove))
}

// datasourceNameForNotify 取数据源名用于通知正文：优先用已有的，没有再查一次。
//
// 三件事必须同时做到，缺一个就会在别的调用点上翻车（这是第二处用到它）：
//  1. **判空 store**：部分测试与将来的装配可能不带 Datasrc，
//     裸调用会 nil 解引用 panic——而这条路径是在审批成功之后。
//  2. **带超时**：审批 / 执行路径上的同步调用，平台库一慢就会把响应拖住。
//  3. **失败即空**：查不到名字不算错，消息里还有单号与目标库，足够定位；
//     空值那一行由发送侧过滤掉。
//
// 用 GetForEdit 而不是严格的 Get：这里只要名字，与密码无关。
// 若用 Get，换错主密钥后连通知正文里的数据源名都会变成空串，
// 把「密钥配错」伪装成「数据源不见了」。
func datasourceNameForNotify(src interface {
	GetForEdit(ctx context.Context, id int64) (*model.Datasource, error)
}, id int64, known string) string {
	if known != "" || src == nil || id <= 0 {
		return known
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyLookupTimeout)
	defer cancel()
	ds, err := src.GetForEdit(ctx, id)
	if err != nil || ds == nil {
		return ""
	}
	return ds.Name
}

// notifyLookupTimeout 是「为通知补查数据源名」的上限。
//
// 500ms 足够一次元数据库单行查询；超过说明平台库有问题，
// 这时更该让审批尽快返回（用户还能重试执行），而不是陪着通知一起挂住。
const notifyLookupTimeout = 500 * time.Millisecond

// notifyChange 是工单类通知的统一入口：补上数据源名与「哪张单子」的跳转链接。
//
// 数据源名在 Create 之外的地方不一定已经填好（列表 / 详情来自 JOIN，审批时
// 拿到的是 Get 的父单），所以这里按 Datasrc 再查一次；查不到就发空值——
// notify 侧会过滤掉空行，消息仍然可读（还有单号）。
//
// 人名也在这里统一给：申请人是工单的 UserID（不是当前操作人——审批 / 执行
// 结果消息里的操作人往往不是提单的人），审批人只在审批类事件上给当前操作人。
// 判据是 isApprovalEvent：执行结果（executed / failed / rolled_back…）与定时
// 执行都不带审批人，否则群里会以为「有人刚刚点过」。
func (h *ChangeTicketHandler) notifyChange(c *gin.Context, typ string, t *model.ChangeTicket, lines []string) {
	// t 为 nil 说明调用点的工单对象没取到：什么都不发比 panic 好。
	// 这条分支曾经真的能走到——通知在审批路径上补发，写错一处就会让整个
	// 请求变成 500，而审批其实已经生效了（用户只会看到「报错了」，然后
	// 重复点通过）。所有通知入口都不允许把错误带进业务响应。
	if t == nil {
		return
	}
	dsName := datasourceNameForNotify(h.Datasrc, t.DatasourceID, t.DatasourceName)
	// 不改调用方传进来的行：它可能是 append 出来的切片，改元素会顺手改到别处。
	// 只把「数据源：」那一行换成查到的名字（调用点可能只拿到了 id）。
	fixed := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.HasPrefix(l, "数据源：") {
			l = "数据源：" + dsName
		}
		fixed = append(fixed, l)
	}
	reviewerID := int64(0)
	if isApprovalEvent(typ) {
		reviewerID = actorIDOf(c)
	}
	// 透传请求的 gin.Context：它只用来取 actor 与 IP 写审计。
	// 早先传 nil，而 auditEventCtx 里会读 c.ClientIP() —— 被 recover 兜住，
	// 代价是**工单链路的 notify.send 审计 100% 丢失**（消息发得出去，查不到记录）。
	notifyEvent(c, "change", typ, fixed,
		"/changes/review", map[string]string{"ticket": itoaInt64(t.ID)},
		map[string]any{"ticket_id": t.ID, "datasource_id": t.DatasourceID},
		t.UserID, reviewerID)
}

// respondTicket 把工单级执行结果写回响应：请求级错误原样回，否则回结果体。
func (h *ChangeTicketHandler) respondTicket(c *gin.Context, o ticketOutcome) {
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
	// 驳回原因同样会持久化并入审计，与「核实说明 / 变更原因」同口径限长。
	if len([]rune(req.Comment)) > 2000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "驳回原因不超过 2000 字"})
		return
	}
	existing, err := h.Tickets.Get(c.Request.Context(), id)
	if err != nil {
		writeChangeStoreError(c, err)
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
	// 驳回原因不进群消息（同授权驳回）。
	h.notifyChange(c, "change.reject", existing, []string{
		"工单：#" + itoaInt64(id), "目标库：" + existing.Database, "状态：已驳回",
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
	dsID := int64(0)
	if cur, gerr := h.Tickets.Get(c.Request.Context(), id); gerr == nil {
		dsID = cur.DatasourceID
	}
	auditEvent(c, uid, username, "change.cancel", dsID, map[string]any{"ticket_id": id})
	c.JSON(http.StatusOK, gin.H{"status": model.TicketCanceled})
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
	case model.TicketPartialFailed:
		return "部分成功"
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
// 但资源级的拒绝（不是自己的工单、没授权的库）不能照抄成 403——那种情况
// 重新登录解决不了，见 Get 与 Create 里的说明。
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
func changeSQLErrorText(err error) string {
	var ms *changesvc.MultiStatementError
	switch {
	case errors.As(err, &ms):
		return ms.Error()
	case errors.Is(err, changesvc.ErrEmptySQL):
		return "变更语句不能为空"
	case errors.Is(err, changesvc.ErrForbiddenStatement):
		// 错误文本形如 "statement is not allowed in a change ticket: DROP TABLE"
		kw := ""
		if i := strings.LastIndex(err.Error(), ": "); i >= 0 {
			kw = err.Error()[i+2:]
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
// 400 还会让人以为是自己请求写错了。只有探测 / 探连（probeBackend）的错误才回原文。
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
		c.JSON(http.StatusBadRequest, gin.H{"error": changeSQLErrorText(err)})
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
