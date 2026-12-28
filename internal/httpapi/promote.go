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
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// PromoteRequest 是流转的 HTTP 入参。
type PromoteRequest struct {
	TargetDatasourceID int64 `json:"target_datasource_id" binding:"required"`
	// TargetDatabase 为空时继承原单的 database。
	// 允许改是因为测试与生产的库名不一定一致（shop_test / shop），
	// 但不填时预填原值能省掉大部分输入。
	TargetDatabase string `json:"target_database"`
	// TargetDBName 是 PostgreSQL 的目标 **database**（迁移 0042）。
	// 为空时继承原单的 db_name；原单是存量单（该列为空）时必须显式填写，
	// 否则无从知道该把语句发到哪个库。
	TargetDBName string `json:"target_db_name"`
}

// promoteOutcome 是 promoteTicket 的完整结果，内含审计与通知要的字段。
//
// SourceTicketID 与 TargetDatasourceID 等放在外层而不是塞进 PromoteResult：
// PromoteResult 是「给前端的响应要点」，这里是「给审计与通知的内部事实」，
// 两者混在一起会让 ticketResult() 依赖一堆前端用不到的字段。
type promoteOutcome struct {
	PromoteResult
	SourceTicketID     int64
	TargetDatasourceID int64
	Database           string
	FromEnvName        string
	StatementCount     int
	SQLList            []string
	Description        string
	// Duplicate 为 true 表示这是一张**没能撤掉**的重复单：另一路已经把
	// 同一张原单流转成功了，本次建出来的单是并发撞车的残留。
	// 它决定通知正文是否带告警，也决定 change.submit 审计里留不留证据。
	Duplicate bool
}

// PromoteResult 是流转成功的结果（前端要的那几项）。
type PromoteResult struct {
	TicketID       int64
	DatasourceName string
	EnvName        string
	// Recorded 为 false 表示新单建成了，但**本次**的流转记录没写进去。
	// 这是有意接受的残留：见 promoteTicket 末尾的说明。
	//
	// ⚠ 它**不表示「库里没有指向源单的记录」**：并发撞车那条路径上，记录其实
	// 已被另一路写成功（正因为 source_ticket_id 唯一才拒了本次），那里的
	// Recorded 也是 false。所以前端要按 Duplicate 优先判——单看 Recorded 会把
	// 「多出一张重复单」显示成「流转记录没写入」，两句话指向完全不同的处置。
	Recorded bool
	// Warning 非空时要随 201 一起下发给前端（前端用 warning 弹窗，
	// 不是 success —— 当成功报的话人会再点一次，那就是第二张生产单）。
	Warning string
}

// ticketResult 把流转结果转成通知 / 审计共用的 BuildTicketResult。
//
// 走这个转换而不是在通知处另拼一份正文：网页提交与流转必须共用
// changeTicketSubmitLines，否则同一条消息在群里会出现两种格式。
func (o *promoteOutcome) ticketResult() *BuildTicketResult {
	return &BuildTicketResult{
		TicketID:       o.TicketID,
		DatasourceID:   o.TargetDatasourceID,
		Database:       o.Database,
		DatasourceName: o.DatasourceName,
		Description:    o.Description,
		StatementCount: o.StatementCount,
		SQLList:        o.SQLList,
		PromotedFrom: &PromotedFrom{
			TicketID:  o.SourceTicketID,
			EnvName:   o.FromEnvName,
			ToEnvName: o.EnvName,
			// 并发补偿没撤掉时，这张单是残留的重复单：通知正文必须打标。
			Suspect: o.Duplicate,
		},
	}
}

// Promote 把一张已执行成功的工单流转到另一个数据源，生成待审批的新工单。
// 目标可以是任意**同类型**的数据源，不要求同组、同应用或任何配对关系。
//
// 权限是「申请人本人或 DBA」（与 Get 同口径），**不是** DBA 专属：
// 流转目标由操作人自选、新单走完整审批，所以申请人自己发起一单生产变更
// 并不越权——它只是一张待审批单，真正放行仍要 DBA 点头。
func (h *ChangeTicketHandler) Promote(c *gin.Context) {
	uid, username, role := currentUser(c)
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var req PromoteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}

	actor := Actor{
		UserID:    uid,
		Username:  username,
		Role:      model.Role(role),
		IP:        c.ClientIP(),
		UserAgent: c.Request.UserAgent(),
	}
	res, err := h.promoteTicket(c.Request.Context(), actor, id, req)
	if err != nil {
		// 被拒的流转尝试也要留痕。
		//
		// 不记的话，审计里只能看到**成功**的流转——有人反复把一张
		// partial_failed 的单往生产推（这正是最该被看见的行为），
		// 事后一条痕迹都查不到，只剩 HTTP 访问日志（多数部署不保留）。
		//
		// 记的是「谁、什么时候、想把哪张单推到哪个数据源、被什么理由拦下」。
		// 状态码与文案仍由 writePromoteError 决定，这里只补审计；
		// 审计自身有 recover，不会把一次业务拒绝变成 500。
		auditPromoteDenied(c, actor, id, req, err)
		writePromoteError(c, err)
		return
	}

	// 新单已在目标库采过快照、落了库，剩下的都是跨切面副作用：
	// 它们必须自己吞掉错误（审计侧有 recover，通知侧由 Safe 包住），
	// 任何冒泡出去的 500 都会让操作人重试——而重试是再建一张生产单。
	actx, acancel := context.WithTimeout(context.Background(), changeAuditTimeout)
	defer acancel()
	// ticket_id 放**源单**而不是新单：auditObjectFor 用 ticket_id 决定
	// object_type/object_id（「按对象查」的口径）。这个动作的业务主体是
	// 「原单被流转走了」——DBA 在工单 #12 的详情页点「审计」时，必须能看到
	// 「谁把它流转到哪」；若记在新单上，按原单查永远少这一条，而按新单查
	// 又会看到一条「在它自己身上发生的流转」（新单从没被流转过，读起来矛盾）。
	// 新单号单独用 target_ticket_id 记，两边都能串起来。
	auditDetail := map[string]any{
		"ticket_id":        id,
		"target_ticket_id": res.TicketID,
		// source_ticket_id 与 ticket_id 同值，**不是冗余**：审计按 detail 存自由
		// JSON，历史记录的 change.promote 只有 source_ticket_id 而没有
		// target_ticket_id（那时 ticket_id 记的是新单）。新旧两批记录要能用
		// 同一套字段读出来，所以两个键都写。
		"source_ticket_id":   id,
		"from_env":           res.FromEnvName,
		"to_env":             res.EnvName,
		"database":           res.Database,
		"promotion_recorded": res.Recorded,
	}
	if res.Warning != "" {
		// 降级路径必须留下证据：这条新单是**本次操作**建出来的，
		// 而它的 change.submit 通知在下面对应的分支里已经发过了。
		// 不记这一句的话，事后有人看到「一张来源不明的生产待审批单」时，
		// 审计里只能查到 change.promote，串不起「谁建的、为什么留下来了」。
		auditDetail["warning"] = res.Warning
	}
	if res.Duplicate {
		// 与 warning 分开记：duplicate 是**可判定**的事实（另一路流转成功了），
		// warning 是给人看的处置建议。事后按这个键能一次捞出所有并发撞车残留单，
		// 而不用在自由文本里做字符串匹配。
		auditDetail["duplicate_of_promotion"] = true
	}
	auditEventCtx(actx, c, uid, username, "change.promote", res.TargetDatasourceID, auditDetail)

	// 通知明细走 changeTicketSubmitDetail（与网页建单同一份：ticket_id + datasource_id）。
	// datasource_id 是 notify.send 审计的 object 依据（datasourceIDOf），
	// 缺了它这条通知审计会落到 system 上，事后按数据源查不到这次流转。
	// 原单号单独补进去，让审计里「通知」与「流转」两条能互相串起来。
	notifyDetail := changeTicketSubmitDetail(res.ticketResult())
	notifyDetail["source_ticket_id"] = id
	if res.Duplicate {
		notifyDetail["duplicate_of_promotion"] = true
	}
	// 申请人是**新单的提交人**（流转操作人自己），与网页建单那条同口径；
	// 提交事件没有审批人。
	notifyEvent(c, "change", "change.submit",
		changeTicketSubmitLines(res.ticketResult()),
		"/changes/review", map[string]string{"ticket": itoaInt64(res.TicketID)},
		notifyDetail, uid, 0)

	out := gin.H{
		"id":            res.TicketID,
		"promoted_from": id,
		"env_name":      res.EnvName,
		"datasource":    res.DatasourceName,
	}
	if !res.Recorded {
		// 仍然回 201：新单**已经建成**，回 500 会让人以为没成功再点一次，
		// 那才是真正的危害（第二张生产单）。用 warning 说清残留。
		warning := res.Warning
		if warning == "" {
			warning = "新工单已创建，但流转记录没有写入。请到「我的工单」确认；" +
				"若原工单仍显示可流转，请勿重复操作并联系管理员。"
		}
		out["promotion_recorded"] = false
		out["warning"] = warning
	}
	if res.Duplicate {
		// 告诉前端「这张单是重复单」。通知与审计里已经有告警，但**审批人真正
		// 做决定的地方是工单详情/审批页**，不是群消息（群消息会被划过去、
		// 换班的人看不到）。不往回带这个标记的话，它就只能靠人回忆。
		out["duplicate"] = true
	}
	c.JSON(http.StatusCreated, out)
}

// promoteTicket 是流转的完整编排。
//
// 与 createTicket 的分工：createTicket 只管「按入参建单」；这里负责
// 「读原单 → 校验前置条件 → 拼说明 → 调 createTicket → 落流转记录」。
// 不把流转塞进 createTicket：它是网页与 MCP 共用的建单函数，给它加一条
// 「原单」语义会让普通提交与流转提交在每个分支里都分叉一次。
//
// 校验顺序刻意把便宜的放前面：回滚 → 状态 → 已流转 → 类型 → 建单
// （这一步才连目标库、采快照）。建单失败时**不留流转记录**，原单可再流转。
//
// 「回滚」排在「状态」之前是故意的：已回滚的单状态是 rolled_back，
// 若先判状态，提示会是「只有执行成功的工单才能流转」——而用户明明成功过，
// 只是又把变更撤回了，这句话会让人以为是另一回事。
func (h *ChangeTicketHandler) promoteTicket(ctx context.Context, actor Actor, sourceID int64, req PromoteRequest) (*promoteOutcome, error) {
	if h.Service == nil {
		return nil, fmt.Errorf("change service not configured")
	}

	src, err := h.Tickets.Get(ctx, sourceID)
	if err != nil {
		if errors.Is(err, store.ErrTicketNotFound) {
			return nil, &inputError{msg: msgTicketNotFound, notFound: true}
		}
		return nil, err
	}
	// 不是自己的单子一律说「不存在」，与 Get 同口径：
	// 用 403 会让前端拦截器清会话跳登录（client.ts 对 403 一律 clearSession）。
	if !actor.Role.IsPrivileged() && src.UserID != actor.UserID {
		return nil, &inputError{msg: msgTicketNotFound, notFound: true}
	}

	// 回滚检查放在状态检查**之前**：已回滚的单子状态是 rolled_back，
	// 被状态检查先拦住时提示是「只有执行成功的工单才能流转」——
	// 而用户明明执行成功过（只是又撤回了），提示会让人以为是另一回事。
	for _, it := range src.Items {
		if it.RollbackAt != nil {
			return nil, &inputError{msg: "这张工单已经回滚过，不能流转（请重新提交）"}
		}
	}
	// 只放行「全部语句都执行成功」的单子。
	//
	// partial_failed 必须拒：它的定义是「至少一条语句生效、且有语句未成功」
	// （model.go 的 ChangeTicketStatus 注释）。若照流转，statementsOf 会把
	// **全部**子单语句搬到生产——包括在测试环境已经失败的那一条，
	// 而新单是按「一整张待审批单」进入审批的，审批人从说明里看不出哪条失败过。
	// 更糟的是 partial_failed 里还可能有 exec_unknown（结果未定）的子单：
	// 它在测试环境到底做了什么没人知道，把它再往生产发一遍是纯赌博。
	if src.Status != model.TicketExecuted {
		return nil, &inputError{msg: "只有全部语句执行成功的工单才能流转到其他数据源；" +
			"这张工单有未成功的语句，请先处理（继续执行或回滚）后再流转"}
	}
	if src.PromotedToTicketID != nil {
		return nil, &inputError{msg: fmt.Sprintf("这张工单已经流转到 #%d，不能重复流转", *src.PromotedToTicketID)}
	}
	// 再查一次记录：上面的 PromotedToTicketID 来自 store 的反查，
	// 极端情况（历史数据、装配缺失）下可能是空的。
	//
	// **查询报错时不能继续**：这是第二道「是否已流转」的判据，不是给提示
	// 润色。 perr 非空时若照旧往下走，一张已经流转过的源单会被再建
	// 一张新单——最终防线（source_ticket_id 的 UNIQUE）会撞车，但撞
	// 车后的补偿（Discard）也有失败可能，那时就真的留下
	// 两张生产单了。宁可这一单报 500 让人重试，也不要在
	// 「不知道有没有流转过」的状态下建单。
	existing, perr := h.Tickets.GetPromotionBySource(ctx, sourceID)
	if perr != nil {
		return nil, fmt.Errorf("查阅流转记录失败: %w", perr)
	}
	if existing != nil {
		return nil, &inputError{msg: fmt.Sprintf("这张工单已经流转到 #%d，不能重复流转", existing.TargetTicketID)}
	}

	// 「真的不存在」与「读不出来」必须分开：平台库瞬断时若照旧报
	// 「源数据源不存在」，用户会以为数据源被删了去重建，而真相是数据库连不上。
	// errors.Is 之外的一切错误都往上抛（走 5xx），审计落「internal error」。
	// ⚠ 刻意保持严格的 Get，没有改成 GetForEdit（复核意见提过，这里说明为什么不改）：
	//   流转后续要调 createTicket，而建单会探写权限、必须拿真密码连库，走的是严格路径。
	//   也就是说密码解不开时，流转**最终一定失败**——把前置读改成容忍只会把
	//   失败点往后挪，报错从「读取源数据源失败」变成建单阶段的错误，收益为零，
	//   却会让人误以为「流转不再受密钥影响」。
	srcDS, err := h.Datasrc.Get(ctx, src.DatasourceID)
	if err != nil {
		if !isDatasourceMissing(err) {
			return nil, fmt.Errorf("读取源数据源失败: %w", err)
		}
		return nil, &inputError{msg: "源数据源不存在"}
	}
	if req.TargetDatasourceID == src.DatasourceID {
		return nil, &inputError{msg: "目标数据源与源数据源是同一个，请选择另一个环境的数据源"}
	}
	dstDS, err := h.Datasrc.Get(ctx, req.TargetDatasourceID)
	if err != nil {
		if !isDatasourceMissing(err) {
			return nil, fmt.Errorf("读取目标数据源失败: %w", err)
		}
		return nil, &inputError{msg: "目标数据源不存在"}
	}
	// 唯一的硬约束：源与目标的**数据源类型必须一致**。
	//
	// 为什么不按「环境名相似」「库名相同」（以及曾经引入过的实例组）去配对：
	//   1) 一个环境里有两套同名库是常态，按名字配对会把 order 库的测试单
	//      流转到另一个团队的 order 生产库——这是纯粹的误伤；
	//   2) 类型是唯一「必然导致失败」的事实：把 MySQL 的语句与平台生成的
	//      MySQL 形态回滚发到 PostgreSQL 目标库，语法与回滚都跑不通。
	//      环境、组、库名是否「该配到一起」属于操作人与审批人的判断，
	//      平台用一个必须提前维护准确的归类去代替判断，维护不到位就卡住流转。
	// 因此这里只判类型；其余一切（要不要流转到那台库）交给审批环节。
	if dstDS.Type != srcDS.Type {
		return nil, &inputError{msg: fmt.Sprintf("目标数据源是 %s，源数据源是 %s，类型不同无法流转",
			dstDS.Type, srcDS.Type)}
	}

	database := strings.TrimSpace(req.TargetDatabase)
	if database == "" {
		database = src.Database
	}
	// Redis 不绑定库：db 号是每次请求带上的，必须先归一成非负整数再往下走。
	if dstDS.Type == model.TypeRedis {
		normalized, dbErr := normalizeTicketRedisDB(database)
		if dbErr != nil {
			return nil, &inputError{msg: dbErr.Error()}
		}
		database = normalized
	}
	if database == "" {
		return nil, &inputError{msg: "请填写目标库"}
	}

	// PostgreSQL 多库（迁移 0042）：目标 database 单独一个字段，不填就继承原单
	// （测试与生产的库名通常同名）。存量单没有可继承的值，必须让操作人显式指定：
	// 猜一个库等于把语句发到没打算改的库上。
	dbName := ""
	if dstDS.Type == model.TypePostgreSQL {
		dbName = strings.TrimSpace(req.TargetDBName)
		if dbName == "" {
			dbName = strings.TrimSpace(src.DBName)
		}
		if dbName == "" {
			return nil, &inputError{msg: "请填写目标 database（PostgreSQL 工单必须指定目标库）"}
		}
	}

	desc := promoteDescription(src, srcDS, actor)
	res, err := h.createTicket(ctx, actor, CreateTicketInput{
		DatasourceID: req.TargetDatasourceID,
		Database:     database,
		DBName:       dbName,
		Description:  desc,
		Statements:   statementsOf(src),
		PromotedFrom: &PromotedFrom{
			TicketID:  src.ID,
			EnvName:   srcDS.EnvName,
			ToEnvName: dstDS.EnvName,
		},
	})
	if err != nil {
		return nil, err
	}

	out := &promoteOutcome{
		SourceTicketID:     src.ID,
		TargetDatasourceID: req.TargetDatasourceID,
		Database:           database,
		FromEnvName:        srcDS.EnvName,
		StatementCount:     res.StatementCount,
		SQLList:            res.SQLList,
		Description:        res.Description,
		PromoteResult: PromoteResult{
			TicketID:       res.TicketID,
			DatasourceName: dstDS.Name,
			EnvName:        dstDS.EnvName,
			Recorded:       true,
		},
	}

	// 流转记录用独立短超时 ctx：它是平台库上的一条 INSERT，不该跟着请求走——
	// 上面的 createTicket 可能已经跑了几十秒（逐条采快照），
	// 请求 ctx 这时可能已经被客户端断开取消了。
	pctx, pcancel := context.WithTimeout(context.Background(), changePersistTimeout)
	defer pcancel()
	p := &model.ChangeTicketPromotion{
		SourceTicketID: src.ID, TargetTicketID: res.TicketID,
		FromEnvID: srcDS.EnvID, ToEnvID: dstDS.EnvID,
		FromEnvName: srcDS.EnvName, ToEnvName: dstDS.EnvName,
		PromotedBy: actor.UserID,
	}
	if perr := h.Tickets.CreatePromotion(pctx, p); perr != nil {
		// 并发：另一路已经流转过同一张原单（UNIQUE 拒了本次记录）。
		//
		// 此时本次刚建的那张单必须撤掉再报 409 ——「409 + 留一张没人知道的
		// 生产待审批单」比两种错误都糟：操作人看到「不能重复流转」以为什么都没发生，
		// 而列表里实际躺着两张来源相同的单，DBA 分不清该批哪张。
		// 补偿要用 Discard 而不是 Cancel：Cancel 只认 pending / approved，
		// 而这张新单可能已经被自动执行链路推过 approved（审批通过即执行），
		// 用 Cancel 撤必然拿到 ErrTicketState ——「撤销失败」的残留单就此留在库里。
		if errors.Is(perr, store.ErrTicketPromoted) {
			log.Printf("change ticket %d promote: concurrent promotion, discarding duplicate ticket %d",
				src.ID, res.TicketID)
			cctx, ccancel := context.WithTimeout(context.Background(), changePersistTimeout)
			defer ccancel()
			if cerr := h.Tickets.Discard(cctx, res.TicketID, actor.UserID); cerr != nil {
				// 撤不掉就只能如实返回 201：那张单确实存在，不能说「没成功」，
				// 否则操作人会以为可以再点一次。文案里不许出现「已撤销」。
				//
				// 走到这里的前提不是「子单一定已经在执行」，而是 Discard 失败：
				// 有可能是那张单在几毫秒内已被推过审批、进了执行态（Discard 只认
				// pending/未回滚），也有可能是数据库瞬断。两种情况下这张单都还在，
				// 所以文案只说「未能自动撤销」+「可能已经执行过」，不替人下结论。
				log.Printf("change ticket %d promote: discard duplicate ticket %d failed: %v",
					src.ID, res.TicketID, cerr)
				// 这一张单是**残留的重复单**：必须让通知正文带上告警，
				// 否则生产群里收到的消息与正常流转单逐字相同，
				// DBA 顺手一通过就是在生产库上把同一段变更又放行一次。
				// Recorded 保持 false（本次没写成记录），但**必须同时置 Duplicate**：
				// 单独看 Recorded 会把这条读成「流转记录丢了、原单看起来仍可流转」，
				// 而真相是「记录在另一路手里，本次多建了一张撤不掉的单」。
				// 前端按 Duplicate 优先判，才不会把标题写成「记录没有写入」。
				out.Recorded = false
				out.Duplicate = true
				out.Warning = fmt.Sprintf("这张工单刚刚已被其他人流转过；本次误建的工单 #%d 未能自动撤销"+
					"（它可能已经在目标库执行过），请立刻到工单列表核实并处理。", res.TicketID)
				return out, nil
			}
			return nil, &inputError{msg: fmt.Sprintf(
				"这张工单刚刚已被（另一处操作）流转过，本次未重复流转；误建的工单 #%d 已撤销",
				res.TicketID)}
		}
		// 其它写失败不能把「建单成功」变成失败：新单已经在目标库采过快照、落了库，
		// 回 500 会让人再点一次 → 第二张生产单。降级成 warning 返回。
		//
		// 代价是：原单看起来仍可流转（反查不到记录），残留是一张「没有记录的
		// 待审批单」——它无害，最坏是被 DBA 拒掉，不会造成重复执行。
		log.Printf("change ticket %d promote record: %v", res.TicketID, perr)
		out.Recorded = false
		// 同样必须给 warning，不能只把 Recorded 置 false。
		//
		// 不给的话：审计 detail 里只有 promotion_recorded=false，没有 warning，
		// 摘要走主模板渲染成「源单 #12 → 新单 #24」——读起来是流转成功了。
		// 而实际原单那边什么都没记上，它还显示「可流转」，有人会再点一次。
		// AGENTS.md 里承诺「两种降级都要留痕」，这里就是另一种。
		out.Warning = fmt.Sprintf("工单 #%d 已建成，但流转记录没有写入（原单可能仍显示可流转）；"+
			"请勿重复流转，并到工单列表核实这张新单。", res.TicketID)
	}
	return out, nil
}

// statementsOf 取原单的全部语句（按子单顺序）。
//
// 已回滚的单子、以及「有语句未成功」的单子在 promoteTicket 里就拒掉了，
// 所以到这里 Items 必定全部是 executed，不必再筛。
func statementsOf(t *model.ChangeTicket) []string {
	out := make([]string, 0, len(t.Items))
	for _, it := range t.Items {
		out = append(out, it.SQLText)
	}
	return out
}

// promoteDescription 拼新单的变更说明。
//
// 追加而不是替换：审批人在生产单上看到的说明必须包含申请人原来写的「为什么改」。
// 来源行是**平台生成**的，不接受前端传入——否则人可以在流转时把说明改成别的，
// 而原单上那段审批过的描述与生产单上的对不上，审批记录也就失去意义了。
//
// 长度必须收敛在 maxDescriptionRunes 以内：网页建单入口按这个上限校验，
// 但 createTicket 内部不校验，而这里会给原说明再追加一段来源行。
// 不截断的话，一张说明恰好写满 2000 字的原单流转出来的新单会静默超限——
// 「平台自己生成了一条违反自己规则的说明」。
func promoteDescription(src *model.ChangeTicket, srcDS *model.Datasource, actor Actor) string {
	var tail strings.Builder
	tail.WriteString("\n\n—— 由工单 #")
	tail.WriteString(itoaInt64(src.ID))
	tail.WriteString(" 从「")
	// 空环境名要用占位替换：数据源允许不设环境标签，EnvName 那时是空串，
	// 原样拼进去会得到「从「」流转而来」——审批人在生产单上看到这句话，
	// 会以为平台坏了，或者更糟：以为「来源不明所以不用当回事」。
	tail.WriteString(envDisplayName(srcDS.EnvName))
	tail.WriteString("」流转而来（原目标：")
	tail.WriteString(srcDS.Name)
	tail.WriteString(" / ")
	tail.WriteString(src.Database)
	tail.WriteString("），")
	tail.WriteString(time.Now().Format("2006-01-02 15:04"))
	tail.WriteString(" by ")
	tail.WriteString(actor.Username)

	head := strings.TrimSpace(src.Description)
	// 预算 = 上限 - 来源行，**两边都按 rune 算**。
	//
	// 不能用 tail.Len()（字节数）：上限 maxDescriptionRunes 数的是 rune，
	// 而来源行里全是中文（「从「测试」流转而来」），一个汉字三字节，
	// 字节数远大于 rune 数。混用会把 budget 压小、白切掉几十个汉字
	// （实测 68 rune 的来源行占 110 字节 → 白切 42 字），
	// 而这一段是**审批人在生产单上看到的说明**，切掉的是「为什么改」。
	tailStr := tail.String()
	tailRunes := len([]rune(tailStr))
	// 原说明为空（申请人没写描述）时只留来源行——这与下面 budget 用尽
	// 的处置是同一件事，所以先统一判掉，别让两个分支各返回一份。
	if head == "" {
		return strings.TrimPrefix(tailStr, "\n\n")
	}
	if budget := maxDescriptionRunes - tailRunes; budget <= 0 {
		// 理论上到不了（来源行最长也就几十字，而 maxDescriptionRunes 是两千）；
		// 真到了说明上限被调小或 actor.Username 异常长。留一行日志当证据：
		// 此时落库的说明**不含原说明**，那是一张平台自己生成了半截说明的流转单，
		// 事后没人能从库里看出「为什么没有原说明」。
		log.Printf("change ticket %d promote: description budget exhausted (tail=%d runes, max=%d), "+
			"keeping source line only", src.ID, tailRunes, maxDescriptionRunes)
		return strings.TrimPrefix(tailStr, "\n\n")
	} else if r := []rune(head); len(r) > budget {
		head = string(r[:budget])
	}
	return head + tail.String()
}

// msgTicketNotFound 是「单据不存在」的统一文案。
//
// 只作文案用，**不再参与状态码判定**：早先 writePromoteError 写的是
// `ie.Error() == msgTicketNotFound`，改一次标点就会让所有 404 静默变 409，
// 而前端只按状态码分流。现在由 inputError.notFound 字段决定。
const msgTicketNotFound = "工单不存在"

// promoteAbortKind 把「请求为什么中断」分出来。
//
// 不是为了状态码（那由 writePromoteError 管），而是为了审计与日志：
//   - 都不落 change.promote_denied：一个用户没看见，一个是没等到结果，
//     记成「被拒」会让事后按 reason 检索捞出一堆假故障；
//   - 但日志必须分得开。合并成 `Canceled || DeadlineExceeded` 之后，
//     grep "promote timed out" 再也捞不到超时尝试——「排除平台慢还是有人
//     手贱点了取消」这件事就失去了证据（第 12 轮复核 High 2 的初衷）。
//
// 抽成独立函数是为了**可测**：整条流转链路的用例只能观测到状态码与审计条数，
// 「超时走了哪个分支」在行为上不可见（两条分支都是不落审计），于是
// 「把它们合并」这个回归没有任何用例能抓住（第 15 轮复核 M2 实测）。
// 一张表把分类本身钉住，才不依赖日志字符串去猜。
type promoteAbortKindValue int

const (
	// promoteAbortNone 表示不是中断类错误，按正常的「被拒」处理。
	promoteAbortNone promoteAbortKindValue = iota
	// promoteAbortCancelled：调用方主动放弃（关页面、切页面、客户端超时断开）。
	promoteAbortCancelled
	// promoteAbortTimedOut：平台自己等了太久，结果未知。
	promoteAbortTimedOut
)

// promoteAbortKind 判定「这次失败是不是中断造成的」。
//
// 两层判据，缺一不可：
//
//  1. errors.Is 认哨兵。这是最精确的一层，覆盖测试注入与包装过的取消。
//
//  2. ctx.Err() —— 请求上下文自己已经结束。这一层是 4b35cd5 之后补的，
//     原因是 HTTP/2（第 16 轮复核 M3）：
//
//     HTTP/1 下用户关页面只关 Done() 通道，下游拿到的是普通的「查询失败」，
//     所以老注释说「这条分支本来就很少命中」。但 HTTP/2 下 server 的 cancelCtx
//     会把取消原因塞进 Errors()，context.Cause 能拿到
//     net/http/internal.ErrRequestCanceled —— 那是**独立的** errors.New
//     （"net/http: request canceled"），**没有**实现 Is(context.Canceled)，
//     实测 errors.Is 返回 false。于是它一路冒到入口，落到 promoteAbortNone，
//     结果就是「用户关页面 → 平台记一条 reason=internal error 的流转被拒」，
//     正是第 12 轮 High 2 想消掉的东西换个来源又回来了。现在 HTTPS 站点
//     全走 h2，这不是罕见路径。
//
// 为什么用 ctx.Err() 而不是去匹配那个错误字符串：ctx 结束是**平台自己知道的
// 事实**，比反推某个错误对象从哪来可靠得多；stdlib 的内部错误名也不是
// 稳定契约，哪天改了字符串匹配就静默失效。
//
// ## 已知代价（写清楚，别在评审里再争一次）
//
// 「ctx 已结束」会**盖过**业务语义：业务拒绝（inputError）、
// store.ErrTicketNotFound 恰逢取消时，会先被归成「中断」。
//   - 响应：取消走 `c.Abort()`，**状态码停在 200、body 为空**（实测；不是 504，
//     也不是「写不回去就都一样」）。超时走 504 + 提示。也就是说，如果 ctx 结束
//     但连接其实还能读（服务端超时、反向代理先撤了请求），用户拿到的会是
//     「200 空响应」——比 500 更难懂，这是**有意的取舍**，靠「正常路径下客户端
//     确实已经断开」这条假设兜住。别把它读成「没有用户可见差异」。
//   - 审计：这类请求**不落 denied**（这正是本函数想要的：不给「被拒」留假记录）；
//   - 日志：措辞变成 "promote cancelled" / "promote timed out"，仍能看出「有人试过」。
//
// 唯一**例外**是 ErrAuthzNotConfigured：它代表部署缺陷，被 ctx 吞成「取消」后
// 事后查不出「有人在这个窗口试过、且平台没配好」。所以两处使用点都把它
// 排在 promoteAbortKind **之前**：writePromoteError 的 503 分支在前，
// auditPromoteDenied 的 case 里也有一个 Authz 分支（见那里的注释）。
// 由 TestPromoteAuthzNotConfigured_WinsOverCancelledCtx 钉住。
//
// 顺序：先认 ctx（更权威），再认哨兵（更具体）。两者同时成立时 ctx 说了算，
// 不会出现「ctx 已取消却报超时」。
func promoteAbortKind(ctx context.Context, cause error) promoteAbortKindValue {
	if ctx != nil {
		switch ctx.Err() {
		case context.Canceled:
			return promoteAbortCancelled
		case context.DeadlineExceeded:
			return promoteAbortTimedOut
		}
	}
	switch {
	case errors.Is(cause, context.Canceled):
		return promoteAbortCancelled
	case errors.Is(cause, context.DeadlineExceeded):
		return promoteAbortTimedOut
	default:
		return promoteAbortNone
	}
}

// auditPromoteDenied 记一条「流转被拒」的审计。
//
// 动作名用 change.promote_denied 而不是复用 change.promote：后者在审计里
// 是「确实建了一张新单」的意思，混进被拒记录会让「按动作统计流转次数」
// 直接失真。检索时两个动作名分开查，语义才站得住。
//
// object 挂**源单**（与成功的 change.promote 一致）：DBA 在工单详情页点
// 「审计」时，被拒的尝试和成功的流转应该出现在同一处。
func auditPromoteDenied(c *gin.Context, actor Actor, sourceID int64, req PromoteRequest, cause error) {
	// 客户端已经走了就不记。
	//
	// 用户点了取消 / 关了页面，请求 ctx 被取消，这里记下来的是「一次用户
	// 自己都没看见的拒绝」，而且 reason 会落成「internal error」——
	// 事后按 reason 检索会捞出一堆假故障。与 writeStoreError 那边
	// 「客户端取消不记 5xx」是同一个口径。
	//
	// 取消与超时**都不能**当作「被拒」记下来，但两者的理由不同（第 12 轮复核 High 2）：
	// Canceled 是「调用方主动放弃」，结果对被拒这件事没有意义；
	// DeadlineExceeded 是「等了这么久还没结果」——落在流转路径上几乎必然是
	// 目标库或平台库慢，**结果未知**——把它当业务拒绝抹掉，事后既
	// 查不到「有人试过但超时了」，也没法区分「真的被规则拒了」。它应该按
	// 故障处理：状态码见 writePromoteError（504）；「不落 denied 审计」是本节
	// 下面的 switch promoteAbortKind(cause) 的职责，不在 writePromoteError 里
	// （第 15 轮复核 L2：
	// 原来两句并成一句引用，读到的人会去 writePromoteError 找跳审计的分支）。
	//
	// 注意 stdlib 的 http 请求 ctx 是 *http.cancelCtx：关页面只关 Done()
	// 通道、Errors() 仍为 nil，所以这条分支在「关页面」场景下本来就很少命中
	// （补充：HTTP/2 下 server 同样用 cancelCtx 包装，但取消原因会进 Errors()，
	// context.Cause 能拿到 http2errRequestCanceled——那是「取消原因」不是
	// 「取消与否」，errors.Is(cause, Canceled) 对两者的判定结果一致，不影响本分支）。
	// 真正会命中它的是被包装了取消语义的 error（如某天查询改成跟随请求 ctx）。
	// 取消与超时各走一条**独立**分支，不是 `Canceled || DeadlineExceeded`
	// 合成一个——合并之后事后按日志再也分不清「有人取消」与「平台超时」，
	// 而那正是第 12 轮想补救的事情（grep "promote timed out" 要捞得到）。
	// 分类逻辑抽在 promoteAbortKind 里，以便用表驱动单测直接钉住这个区分，
	// 不必依赖整条链路的日志输出（第 15 轮复核 M2）。
	switch promoteAbortKind(c.Request.Context(), cause) {
	case promoteAbortCancelled:
		// 部署故障先于中断判定：ctx 已结束时 ErrAuthzNotConfigured 会被归成
		// 「取消」而在这里 return，审计里就只剩一行 "promote cancelled"，
		// 事后搜不到「有人在这个窗口试过、且授权判定器没装配」。
		// 与 writePromoteError 的 503 分支同一条顺序，两处都必须有。
		if errors.Is(cause, ErrAuthzNotConfigured) {
			break
		}
		// 留一行日志：不落审计就没有任何痕迹，反复被中断的流转尝试
		// 事后零证据（第 12 轮复核 Low）。
		log.Printf("promote cancelled: actor=%d/%s source=%d target=%d",
			actor.UserID, actor.Username, sourceID, req.TargetDatasourceID)
		return
	case promoteAbortTimedOut:
		// 部署故障同样不能被超时吞掉：见上面 cancelled 分支的说明。
		if errors.Is(cause, ErrAuthzNotConfigured) {
			break
		}
		// 超时同样不落「被拒」：它不是判定结果，而是「没等到结果」。
		// 与 Canceled 的区别：Canceled 是调用方放弃（用户都没看见），
		// 超时是平台自己等了太久（有人真的在等，结果未知）。两者都不该
		// 出现在「被拒绝」的检索结果里，但日志必须能分开。
		log.Printf("promote timed out: actor=%d/%s source=%d target=%d",
			actor.UserID, actor.Username, sourceID, req.TargetDatasourceID)
		return
	}
	actx, acancel := context.WithTimeout(context.Background(), changeAuditTimeout)
	defer acancel()
	// 理由取给人看的那句（inputError 的文案）；内部故障不把底层错误原样写进
	// 审计——那里面可能带连接串、主机名。
	reason := cause.Error()
	var ie *inputError
	if errors.As(cause, &ie) {
		reason = ie.Error()
	} else if errors.Is(cause, ErrAuthzNotConfigured) {
		reason = "authorization service not configured"
	} else if !errors.Is(cause, store.ErrTicketNotFound) {
		reason = "internal error"
	}
	d := map[string]any{
		"ticket_id":            sourceID,
		"source_ticket_id":     sourceID,
		"target_datasource_id": req.TargetDatasourceID,
		"reason":               reason,
	}
	// 请求没带库名时它会继承原单的库，而这一步还没走到——真正落到哪个库
	// 这时是**未知**的，写个空串进去会让「目标库名」那一行整条消失
	// （detailRows 会跳过空值），事后不知道想推到哪个库。
	// 不写这个键，读的人看到的是「没指定」，而不是「指向空库名」。
	if req.TargetDatabase != "" {
		d["target_database"] = req.TargetDatabase
	}
	auditEventCtx(actx, c, actor.UserID, actor.Username, "change.promote_denied", sourceID, d)
}

// writePromoteError 把流转编排的错误映射成状态码。
//
// 业务性拒绝一律 409：客户端对 403 会清会话跳登录，
// 把「目标类型不一致」这类业务原因报成 403 等于把人踢下线。
// 只有「工单不存在」用 404，与 Get 同口径。
func writePromoteError(c *gin.Context, err error) {
	// 部署故障必须排在中断判定**之前**：请求 ctx 已结束时（HTTP/2 关页面、
	// 客户端断开）promoteAbortKind 会把它归成「取消」，于是 503 被吞成
	// 200 空响应、审计里也只剩 "promote cancelled" 一行——一次部署缺陷
	// 在事后检索里变成「用户点了取消」。
	//
	// 顺序由 TestPromoteAuthzNotConfigured_WinsOverCancelledCtx 钉住。
	// 业务拒绝（inputError）则刻意排在中断**之后**：两者口径不同，见下方注释。
	if errors.Is(err, ErrAuthzNotConfigured) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authz not configured"})
		return
	}
	switch promoteAbortKind(c.Request.Context(), err) {
	case promoteAbortCancelled:
		// 客户端主动放弃（关标签页、切页面、断网）：用 c.Abort 而不是 c.JSON。
		// 连接已经断了，写 body 只会产生 "write on hijacked connection" 这类噪声。
		c.Abort()
		return
	case promoteAbortTimedOut:
		// 超时是**结果未知**，不是业务拒绝（第 12 轮复核 High 2）：用户看到
		// 「被拒」会以为规则挡住了，实际可能只是库慢、单子已经建出来了。
		// 504 让前端提示「超时，请刷新确认」。
		log.Printf("promote timed out: %v", err)
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "请求超时，结果未知，请刷新工单列表确认是否已建单"})
		return
	}
	// 中断判定**不再在这里各写一份 errors.Is**：审计侧一直用的是
	// promoteAbortKind（带「请求 ctx 已结束」第二层判据，认 HTTP/2 关页面），
	// 两处各写一份的直接后果是「审计判中断、响应判 500」——同一个失败
	// 审计里没有记录、日志里却多一条假故障（第 17 轮复核 H1 实测：
	// ctx 已取消 + 查询报 connection reset → 响应 500 internal error）。
	// 现在两处调用同一个函数，「哪一类错误算中断」只有一处定义。
	//
	// 已知代价：ctx 已结束时业务拒绝也会被归成中断（响应写不回去、
	// denied 审计不落）。见 promoteAbortKind 注释里的「已知代价」。
	var ie *inputError
	if errors.As(err, &ie) {
		msg := ie.Error()
		// 用 notFound 标记而不是比文案：文案改了不该影响状态码。
		if ie.notFound {
			c.JSON(http.StatusNotFound, gin.H{"error": msg})
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": msg})
		return
	}
	if errors.Is(err, store.ErrTicketNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": msgTicketNotFound})
		return
	}
	log.Printf("promote change ticket: %v", err)
	c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
}
