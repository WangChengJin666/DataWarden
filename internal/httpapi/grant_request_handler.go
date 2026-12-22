package httpapi

import (
	"context"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/authz"
	"github.com/opensourceprj/datawarden/internal/model"
)

// GrantRequestStore 是申请单持久化接口。
type GrantRequestStore interface {
	Create(ctx context.Context, r *model.GrantRequest) (int64, error)
	Get(ctx context.Context, id int64) (*model.GrantRequest, error)
	ListByStatus(ctx context.Context, status string, limit int) ([]model.GrantRequest, error)
	ListByUser(ctx context.Context, userID int64, limit int) ([]model.GrantRequest, error)
	// AppliedDatasourceIDs 返回该用户「当前无需再申请」的数据源集合：
	// 既有待审批申请单，也有生效中的授权。
	// 申请页据此把操作列换成「已申请」。
	AppliedDatasourceIDs(ctx context.Context, userID int64) (map[int64]bool, error)
	Approve(ctx context.Context, reqID, reviewerID int64, comment string) (*model.Grant, error)
	Reject(ctx context.Context, reqID, reviewerID int64, comment string) error
	Cancel(ctx context.Context, reqID, userID int64) error
}

// ApplyableDatasourceLister 列出开放申请的数据源。
type ApplyableDatasourceLister interface {
	ListApplyable(ctx context.Context) ([]model.Datasource, error)
	// GetForEdit：申请授权只看 open_query / apply_enabled，与密码无关。
	// 用它而不是严格的 Get——换错主密钥不该让开发者连申请都提交不了。
	GetForEdit(ctx context.Context, id int64) (*model.Datasource, error)
}

type GrantRequestHandler struct {
	Requests  GrantRequestStore
	Datasrc   ApplyableDatasourceLister
	OnApprove func(ctx context.Context, g *model.Grant) // 审批通过后刷新权限缓存
}

type createGrantRequestReq struct {
	DatasourceID int64 `json:"datasource_id" binding:"required"`
	// Scope 已不再要求前端提交：申请粒度是「数据源」，审批通过即拥有
	// 该数据源下所有库表的查询权限。字段保留是为了兼容旧客户端
	// （它们仍会传库名），非空时会被忽略——见 Create。
	Scope  string `json:"scope"`
	Days   int    `json:"days" binding:"required"`
	Reason string `json:"reason" binding:"required"`
	// CanExport 是申请人的可选诉求：是否要「把查询结果导出成 Excel」的权限。
	//
	// 服务端不会替申请人补默认值——不传就是不要。这条不能反过来：
	// 默认给 true 会让「没想清楚就提交」的人拿到导出权限，
	// 而审批人看到的是自己批了、却未必注意到导出那一行。
	CanExport bool `json:"can_export"`
}

// applyableItem 是「可申请的数据源」列表的一行。
//
// 内嵌完整的数据源结构而不是另建精简视图：这个接口只给已登录用户看，
// 而 Datasource 的 JSON 里本来就不含密码（只有详情接口回显），
// 所以沿用原字段即可，前端不必改已有的读取代码。
//
// Applied 表示当前用户在该数据源上「已经有权限或已经在排队」：
// 有待审批的申请单，或者持有生效中的授权。为 true 时前端把操作列
// 显示成「已申请」——否则同一数据源能反复提交，审批队列里堆一串
// 一模一样的单子；而审批通过之后按钮还写着「申请授权」，更是让人
// 以为权限没批下来。
type applyableItem struct {
	model.Datasource
	Applied bool `json:"applied"`
}

// ListApplyable 返回开发者可申请的数据源，并标注哪些已经申请过。
func (h *GrantRequestHandler) ListApplyable(c *gin.Context) {
	items, err := h.Datasrc.ListApplyable(c.Request.Context())
	if err != nil {
		// 这个接口对**所有登录用户**开放：错误细节（含库名 / 密钥指纹）
		// 只进日志，不回显给普通开发者。
		log.Printf("list applyable datasources: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}

	uid, _, _ := currentUser(c)
	// 查已申请集合失败不该让整个申请页打不开：此时最多是「已申请」
	// 标记缺失，用户多点一次申请会在 Create(409) 被挡回来。
	// 比起让人看不到任何数据源，这个降级方向更安全。
	applied, err := h.Requests.AppliedDatasourceIDs(c.Request.Context(), uid)
	if err != nil {
		applied = nil
	}

	// 申请页对**所有登录用户**开放，不该带出「这条数据源的密码解不开」这种
	// 内部运维状态（虽然只是布尔，但对开发者毫无意义）。管理页仍会显示它。
	for i := range items {
		items[i].PasswordUndecryptable = false
	}

	out := make([]applyableItem, 0, len(items))
	for _, d := range items {
		out = append(out, applyableItem{Datasource: d, Applied: applied[d.ID]})
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

// Create 提交申请。粒度是数据源：审批通过即拥有该数据源下所有库表的查询权限。
//
// 为什么不再收「申请哪个库」：
//   - 授权模型本来就是「数据源 + 库」，一库一申请等于让人为了查两个库
//     跑两遍审批，而库里有什么表由数据库决定，用户填的库名还可能拼错，
//     拼错的表现是审批通过后用不了，双方都看不出来；
//   - 范围白名单也拦不住任何东西——真正的判定在 querysvc，
//     库级鉴权（ds:<id>:<库>:*），表名不参与鉴权。
//
// 落库的 scope 固定为 authz.ScopeAllDatabases，生成策略 ds:<id>:*:*。
// 不校验「库是否存在」：那要求申请时就连接目标库，既慢又会因账号/网络
// 问题把「提交申请」这个动作变成不可用。
func (h *GrantRequestHandler) Create(c *gin.Context) {
	var req createGrantRequestReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 身份检查放在最前面，早于所有参数校验：管理角色传一个非法 days
	// 不该先收到 400，那会让人以为「改改天数就能提交」。
	//
	// 状态码用 409 而不是 403，理由是前端全局拦截器：
	// web/src/api/client.ts 对**任何 403** 都 clearSession() + 跳登录页，
	// 因为那个分支的本意是「你的角色在别处被改了，本地缓存的身份过期了」。
	// 而这里的语义恰恰相反——不是「你没有权限」，而是「你的身份不需要这个操作」。
	// 用 403 的后果是：token 陈旧（例如管理员刚被降级，JWT 里还是 dba）
	// 的用户点提交 → 被踢下线 → 重新登录拿到新身份 → 再点还是 403 → 再被踢，
	// 在「登录死循环」里出不来，而他真实的问题（已经不是管理员了）完全看不出来。
	// 409 与工单侧的「业务拒绝」同口径：请求本身合法，只是当前状态不允许。
	uid, _, role := currentUser(c)
	if model.Role(role).IsPrivileged() {
		c.JSON(http.StatusConflict, gin.H{
			"error": "当前角色已拥有全部数据源的查询权限，无需提交授权申请",
		})
		return
	}

	ds, err := h.Datasrc.GetForEdit(c.Request.Context(), req.DatasourceID)
	if err != nil {
		// 读失败 ≠ 不存在（与 promote / createTicket 同一处修正）。
		//
		// 申请人看到的差别是「这个数据源不存在」vs「服务暂时不可用」：
		// 前者会让人去核对数据源名称、甚至找管理员重建，而真相往往只是
		// 平台库瞬断。404 在这里是**错误处置的引导**，不能拿来兜故障。
		if !isDatasourceMissing(err) {
			log.Printf("grant request: read datasource %d: %v", req.DatasourceID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "datasource not found"})
		return
	}
	// 免申请查询的数据源（迁移 0040）：开发者本来就能直接查，提交申请只会
	// 在审批队列里堆一张 DBA 没法处理（也不该批）的单子。
	//
	// 必须排在 apply_enabled **之前**：open_query=true 且 apply_enabled=false
	// 是自洽配置（既然免申请，就不需要申请入口），先命中下面那条会把
	// 「这个源免申请」误报成「这个源不开放申请」，调用方按提示去开申请入口就错了。
	// （两条现在都是 409；403 会让前端清会话跳登录，所以业务性拒绝统一用 409。）
	if ds.OpenQuery {
		c.JSON(http.StatusConflict, gin.H{
			"error": "该数据源已开启免申请查询，无需提交授权申请",
		})
		return
	}
	// 业务性拒绝统一用 409，不用 403：web/src/api/client.ts 对**任何 403** 都
	// clearSession() + 跳登录页（那个分支的本意是「本地缓存的身份过期了」）。
	// 这里的语义恰恰相反——请求本身合法，只是该数据源当前不开放申请
	// （例如 DBA 刚把 apply_enabled 关掉，而页面还没刷新）。
	if !ds.ApplyEnabled {
		c.JSON(http.StatusConflict, gin.H{"error": "该数据源当前不开放授权申请"})
		return
	}
	if req.Days <= 0 || req.Days > ds.MaxApplyDays {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "days must be between 1 and " + itoaInt(ds.MaxApplyDays),
		})
		return
	}

	// 已持有待审批申请或生效授权就拒绝重复提交。
	//
	// 前端会把这类数据源标成「已申请」，但那是展示层——手工调接口
	// 或者两个浏览器标签页同时点，都还能塞进第二条。审批人看到两条
	// 一模一样的单子，批掉一条另一条还挂着，用户会以为申请没成功。
	// 判定必须在服务端，且要与 ListApplyable 用同一个方法，
	// 否则会出现「按钮禁用但接口能提交」或「按钮可点却被拒绝」的错位。
	applied, err := h.Requests.AppliedDatasourceIDs(c.Request.Context(), uid)
	if err == nil && applied[req.DatasourceID] {
		c.JSON(http.StatusConflict, gin.H{
			"error": "该数据源已有待审批的申请或生效中的授权，无需重复申请",
		})
		return
	}

	id, err := h.Requests.Create(c.Request.Context(), &model.GrantRequest{
		UserID:       uid,
		DatasourceID: req.DatasourceID,
		// 服务端决定，不接受客户端指定：
		// 若照抄请求里的 scope，旧客户端传的 "shop" 会落成一条只覆盖
		// 单个库的授权，与新口径（整个数据源）不一致，
		// 而界面上两者看起来都是「已授权」。
		Scope:  authz.ScopeAllDatabases,
		Days:   req.Days,
		Reason: req.Reason,
		// 导出权限跟着申请走：审批通过时原样复制到 grant_record。
		// 这里照抄客户端的值是安全的——它决定的是「申请什么」，
		// 而不是「得到什么」；后者由审批动作产生。
		CanExport: req.CanExport,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// 通知 DBA 群。用独立 ctx：它与本次请求的成败无关，
	// 请求刚结束就取消 ctx 的话，异步渠道里那条入队操作也会被掐掉。
	// 申请人是提单人自己；提交事件没有审批人（传 0）。
	notifyEvent(c, "grant", "grant.submit",
		grantNotifyLines(id, ds.Name, req.Days, req.CanExport),
		"/review", map[string]string{"request": itoaInt64(id)},
		map[string]any{"request_id": id, "datasource_id": ds.ID}, uid, 0)

	c.JSON(http.StatusCreated, gin.H{"id": id})
}

// ListMine 返回当前用户自己的申请单。
func (h *GrantRequestHandler) ListMine(c *gin.Context) {
	uid, _, _ := currentUser(c)
	items, err := h.Requests.ListByUser(c.Request.Context(), uid, 50)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// ListPending 供 DBA 查看待审批列表。支持 status 查询参数。
func (h *GrantRequestHandler) ListPending(c *gin.Context) {
	_, _, role := currentUser(c)
	if !model.Role(role).IsPrivileged() {
		c.JSON(http.StatusForbidden, gin.H{"error": "only dba can review grant requests"})
		return
	}

	status := c.Query("status")
	// 必须区分「没传 status」和「显式传空 status=」：
	// 前端「全部」tab 传的是 status=（空串），语义是不过滤；
	// 而 Curl / 旧客户端不带该参数时应默认只看待审批。
	// 若只看 status == ""，两者都会被当成「全部」，默认视图就漏掉已审批的待办提示。
	if _, ok := c.GetQuery("status"); !ok {
		status = string(model.RequestPending)
	}
	items, err := h.Requests.ListByStatus(c.Request.Context(), status, 100)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

type reviewReq struct {
	Comment string `json:"comment"`
}

// Approve 审批通过。不能审批自己的申请。
func (h *GrantRequestHandler) Approve(c *gin.Context) {
	uid, username, role := currentUser(c)
	if !model.Role(role).IsPrivileged() {
		c.JSON(http.StatusForbidden, gin.H{"error": "only dba can review grant requests"})
		return
	}

	id, ok := parseID(c, "id")
	if !ok {
		return
	}

	// 自审拦截：授权类申请必须由别人复核（与数据更新工单不同，见下面注释）
	existing, err := h.Requests.Get(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "grant request not found"})
		return
	}
	if existing.UserID == uid {
		// 授权申请**刻意保留**自审拦截：管理员与 DBA 对所有数据源本来就免授权、
		// 直接可查，不需要走申请，而授予权限必须由别人复核。数据更新工单已放开自审
		// （见 change_ticket_handler.go），两者口径不同是刻意的，改动前请先确认需求。
		c.JSON(http.StatusForbidden, gin.H{"error": "cannot approve your own request"})
		return
	}

	var req reviewReq
	_ = c.ShouldBindJSON(&req)

	g, err := h.Requests.Approve(c.Request.Context(), id, uid, req.Comment)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}

	auditEvent(c, uid, username, "grant.approve", existing.DatasourceID, map[string]any{
		"request_id": id,
		"user_id":    existing.UserID,
		"scope":      existing.Scope,
		"days":       existing.Days,
		"can_export": existing.CanExport,
		"grant_id":   g.ID,
	})

	// 先刷新策略，再发通知。
	//
	// 顺序是有讲究的：OnApprove 负责重建 Casbin（可能要几十毫秒，还可能失败）。
	// 如果先发通知，策略刷新失败时群里已经宣布「授权已通过」，而申请人实际
	// 还查不了数据——一条错误的好消息比晚几毫秒的准确消息糟糕得多。
	// 早先这里的注释就是这么写的，但代码写反了，改成与注释一致。
	if h.OnApprove != nil {
		h.OnApprove(c.Request.Context(), g)
	}

	// 数据源名：判空 + 短超时 + 失败即空，三件事都在这个 helper 里，
	// 与工单侧共用同一份实现（早先这里裸调用，测试构造不带 Datasrc 时会 panic）。
	dsName := datasourceNameForNotify(h.Datasrc, existing.DatasourceID, "")

	// 申请人是**申请单上的那个人**（existing.UserID），不是当前审批人：
	// 群里读「审批通过」的人要知道这条授权是给谁的。审批人另起一行。
	notifyEvent(c, "grant", "grant.approve",
		append(grantNotifyLines(id, dsName, existing.Days, existing.CanExport), "有效期至："+g.ExpiresAt.Format("2006-01-02 15:04")),
		"/review", map[string]string{"request": itoaInt64(id)},
		map[string]any{"request_id": id, "grant_id": g.ID, "datasource_id": existing.DatasourceID},
		existing.UserID, uid)

	c.JSON(http.StatusOK, gin.H{"grant_id": g.ID, "expires_at": g.ExpiresAt})
}

// Reject 驳回申请。
func (h *GrantRequestHandler) Reject(c *gin.Context) {
	uid, username, role := currentUser(c)
	if !model.Role(role).IsPrivileged() {
		c.JSON(http.StatusForbidden, gin.H{"error": "only dba can review grant requests"})
		return
	}

	id, ok := parseID(c, "id")
	if !ok {
		return
	}

	var req reviewReq
	_ = c.ShouldBindJSON(&req)
	if strings.TrimSpace(req.Comment) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "comment is required when rejecting"})
		return
	}

	existing, err := h.Requests.Get(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "grant request not found"})
		return
	}
	if existing.UserID == uid {
		// 同上：授权申请的自审拦截刻意保留，与数据更新工单的口径不同。
		c.JSON(http.StatusForbidden, gin.H{"error": "cannot reject your own request"})
		return
	}

	if err := h.Requests.Reject(c.Request.Context(), id, uid, req.Comment); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}

	auditEvent(c, uid, username, "grant.reject", existing.DatasourceID, map[string]any{
		"request_id": id,
		"comment":    req.Comment,
	})
	// 驳回理由不进群消息：它是审批人的自由文本，可能提到申请人的具体行为，
	// 而群里可能坐着不相关的人。要理由的人点链接回平台看。
	// 申请人与审批人两行照给：驳回更需要一个「找谁」的名字。
	notifyEvent(c, "grant", "grant.reject",
		[]string{"申请单：#" + itoaInt64(id), "状态：已驳回"},
		"/review", map[string]string{"request": itoaInt64(id)},
		map[string]any{"request_id": id, "datasource_id": existing.DatasourceID},
		existing.UserID, uid)
	c.JSON(http.StatusOK, gin.H{"status": "rejected"})
}

// Cancel 申请人撤销自己的待审申请。
func (h *GrantRequestHandler) Cancel(c *gin.Context) {
	uid, username, _ := currentUser(c)
	id, ok := parseID(c, "id")
	if !ok {
		return
	}

	if err := h.Requests.Cancel(c.Request.Context(), id, uid); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	auditEvent(c, uid, username, "grant.cancel", 0, map[string]any{"request_id": id})
	c.JSON(http.StatusOK, gin.H{"status": "canceled"})
}

// splitScope 把 "库" / "库:*" / "库:t1,t2" 拆成库名与表清单。
//
// "*" 必须归一成「无非表清单」：
// 整库授权在内部统一表示成 tables 为空（与 model.ApplyScope.Tables 的语义一致）。
// 若把 "*" 当成一个表名放进 tables，后续：
//   - tablesFor 会把它追加进表下拉，界面上多出一项叫 "*"
//   - 元数据接口会去找一张名为 "*" 的表，整库配置永远匹配不上
//
// scope = "*"（authz.ScopeAllDatabases，即整个数据源）返回库名为 "*"：
// 调用方 tablesFor 拿它跟真实库名比，永远不相等，于是走「去库列表里
// 取授权范围」那条分支——这正好是对的，整源授权的用户能看到哪些库
// 本来就要由 ListDatabases 的逐库鉴权决定，不能在这里凭空生成。
func splitScope(scope string) (db string, tables []string) {
	parts := strings.SplitN(scope, ":", 2)
	db = strings.TrimSpace(parts[0])
	if len(parts) < 2 {
		return db, nil
	}
	for _, t := range strings.Split(parts[1], ",") {
		s := strings.TrimSpace(t)
		// "*" 单独出现表示整库，等价于不写表清单
		if s == "" || s == "*" {
			continue
		}
		tables = append(tables, s)
	}
	return db, tables
}

func containsStr(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func itoaInt(v int) string {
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
