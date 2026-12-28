package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/store"
)

// Actor 是一次变更的提交人。两条入口（网页 POST /change-tickets 与
// MCP submit_change_ticket）都构造这个结构，不各自拆字段——
// 否则漏传 Role 会让审计里的「操作当时的角色」变成空串，
// 而那是事后判断「谁以什么身份做的」的唯一依据。
type Actor struct {
	UserID    int64
	Username  string
	Role      model.Role
	IP        string
	UserAgent string
}

// CreateTicketInput 是建单的输入。字段与 createChangeTicketReq 对应，
// 但已去掉 HTTP 相关的 binding tag 与过时的兼容字段（title / reason / rollback_sql）。
type CreateTicketInput struct {
	DatasourceID int64
	Database     string
	// DBName 是 PostgreSQL 的目标 **database**（迁移 0042 的 change_ticket.db_name）。
	//
	// PG 一条连接只绑一个 database，审批通过后由平台自动执行，执行时才知道
	// 该连哪个库，所以建单时必须记下。PG 必填；其它类型留空——它们的
	// Database 已经包含库维度。
	DBName       string
	Description  string
	Statements   []string
	// PromotedFrom 非空表示这次建单是「流转」产生的。
	//
	// 只用于生成说明前缀、通知正文与落库的来源标记，**不参与任何校验**：
	// 流转的前置校验（原单全部语句执行成功、没有回滚过、还没流转过、
	// 目标与源**类型相同**）全在 promoteTicket 里。
	// 建单函数保持「给什么建什么」，不要在写路径上再加一份会分叉的规则。
	//
	// 注意：Suspect 只影响通知正文的告警行，**不影响落库**——
	// 残留单仍要写 promoted_from_ticket_id（溯源是对的，删了就找不到原单）。
	PromotedFrom *PromotedFrom
	// ScheduledAt 是计划执行时刻；nil 表示立即执行。
	//
	// 校验在 createTicket 里**再做一次**（validateScheduledAt）。HTTP 层的
	// parseScheduledAt 只覆盖网页入口；这个字段是导出的，MCP 或将来任何调用方
	// 都能直接塞一个时间进来。重复一次不是冗余，是「规则只有一处、入口有多处」
	// 的唯一可靠写法。
	ScheduledAt *time.Time
}

// PromotedFrom 描述「这张单是从哪一张单、从哪个环境流转来的」。
//
// 单独一个结构体而不是几个平铺字段：它要么整体有值、要么整体为空。
// 平铺后一定会出现「TicketID 有值但 EnvName 空」的中间态，
// 而那种单子在通知正文里会打出「由 #12 从「」流转到「」」。
type PromotedFrom struct {
	// TicketID 是原单（源环境那张已执行的单）。
	TicketID int64
	// EnvName / ToEnvName 是流转时的环境名快照。
	// 用快照而不是回查数据源：环境后来被改名或数据源换了环境标签，
	// 这条历史记录仍应显示「当时是从哪到哪」。
	EnvName   string
	ToEnvName string
	// Suspect 为 true 表示这张单是「并发流转撞车后没能撤掉」的残留重复单。
	// 它**确实**是从原单建出来的，但另一路已经成功流转过一次，所以这张单
	// 不该被当成正常流转单放行。通知正文与落库的 promoted_from_ticket_id
	// 都要据此打标：否则 DBA 群里会收到一条看起来完全正常的生产待审批单。
	Suspect bool
}

// BuildTicketResult 是建单成功的结果。
type BuildTicketResult struct {
	TicketID     int64
	DatasourceID int64
	Database     string
	// DBName 是 PostgreSQL 的目标 database（迁移 0042），审计与通知正文要用。
	DBName         string
	DatasourceName string
	// Description 是**实际落库**的变更说明（已 trim）。
	// 调用方写审计时必须用这个，不要用入参里的原文：
	// 网页入口在 binding 后 trim 过一次、createTicket 内部又 trim 一次，
	// MCP 入口只 trim 在内部——用入参会让两条入口的审计值不一致。
	Description    string
	StatementCount int
	SQLList        []string
	// Items 是落库后的子单（含平台生成的回滚语句），供需要时回显。
	Items []model.ChangeTicketItem
	// PromotedFrom 原样带给调用方（通知正文与审计要用）。
	PromotedFrom *PromotedFrom
	// ScheduledAt 原样带给调用方（通知正文与审计要用）。
	ScheduledAt *time.Time
}

// ErrAuthzNotConfigured 表示授权判定器没有装配。
//
// 不用 inputError 包一层：这类故障与用户输入无关，回 400「你填错了」
// 会把部署问题说成用户问题，排障会往错误的方向走。
var ErrAuthzNotConfigured = errors.New("authz not configured")

// inputError 标记「用户能改的输入问题」，与内部故障区分开。
//
// 调用方据此决定状态码：网页回 400，MCP 原样作为工具错误返回（模型可以
// 据此改参数重试）。内部故障对 MCP 只给一句脱敏后的通用文案。
//
// UserActionable 是**跨包**的判定出口：internal/mcp 用它实现
// appmcp.UserInputError，从而不必依赖 httpapi 的私有类型。
type inputError struct {
	msg string
	// notFound 为真表示「要操作的对象不存在」，路由层据此回 404，
	// 而不是该入口自己的默认错误码——`Create` 的默认是 400、`Promote` 的默认是 409。
	// 两个入口给不同默认码是对的：建单时「你提交的对象不在」读作 404，
	// 流转时「这个请求被业务规则挡住」读作 409。别去「统一」成一种。
	//
	// 用字段而不是「比较错误文案」判：文案是给人看的，随时可能改
	// （加标点、换说法、补上下文），改一次就会让一个 404 悄悄变成 4xx 里别的码，
	// 而没有任何测试会报出来——前端只按状态码分流。
	notFound bool
}

func (e *inputError) Error() string { return e.msg }

// UserActionable 表示「这条错误改参数就能解决」，MCP 侧可原样交给模型。
func (e *inputError) UserActionable() bool { return true }

// isDatasourceMissing 判定「数据源这行真的不存在」，而不是「读取失败」。
//
// 抽成函数是因为这个判定在 promote（源 + 目标）、createTicket、授权申请
// 四处各写过一遍。四处逐字重复的危险在于**改一处漏三处**：第 12 轮复核
// 修了 promote 的两处，createTicket 与授权申请两处直到第 13/14 轮才补齐，
// 中间那段时间同一个缺陷在两条入口上原样存活——用户看到「数据源不存在」
// 去重建数据源，而真相只是平台库瞬断。
//
// 判据只能是哨兵：store.Get 用 %w 包装 ErrDatasourceNotFound，
// errors.Is 穿透包装链才算「不存在」。任何别的错误（连接失败、超时、
// 语法错）都必须由调用方当成 5xx 处理，不能引导用户去核对或重建数据源。
func isDatasourceMissing(err error) bool {
	return errors.Is(err, store.ErrDatasourceNotFound)
}

// createTicket 是网页与 MCP 共用的建单编排：
// 取数据源 → 归一目标库 → 逐条校验 → 库级授权 → 探写权限 → 逐条快照与生成回滚 → 落库。
//
// 校验顺序刻意把便宜的放前面：语句形态 → 数据源类型 → 开发者授权 →
// 写权限探测（要连目标库）。先连库再报「语句不合法」是白白浪费一次连接。
//
// 为什么不拆成「校验」与「建单」两个导出函数：中间产物（父子单结构）只对
// 建单有意义，拆开会让调用方有机会「只校验不建单」，那正是设计文档明确
// 否掉的「预演」路径——预演与真提交之间隔着数据漂移，得到的结论并不可信。
func (h *ChangeTicketHandler) createTicket(ctx context.Context, actor Actor, in CreateTicketInput) (*BuildTicketResult, error) {
	if h.Service == nil {
		return nil, fmt.Errorf("change service not configured")
	}
	ds, err := h.Datasrc.Get(ctx, in.DatasourceID)
	if err != nil {
		// 读失败 ≠ 不存在：平台库瞬断时不能说「数据源不存在」，
		// 那会把用户引向重建数据源（第 12 轮复核 High，与 promote 同源）。
		if !isDatasourceMissing(err) {
			return nil, fmt.Errorf("读取数据源失败: %w", err)
		}
		// notFound 标记让路由层回 404 而不是 400：400 读作「你填的请求有问题」，
		// 用户会去翻表单；404 才读作「这个数据源不在了」，对应「核对数据源」这个
		// 正确处置。它同时是测试的抓手——状态码不分叉，断言就无从下手
		// （第 15 轮复核 High 1：把哨兵判定删掉、%w 改 %v，httpapi 包照样全绿）。
		return nil, &inputError{msg: "数据源不存在", notFound: true}
	}
	if !ChangeTypeSupported(ds.Type) {
		return nil, &inputError{msg: "该数据源类型不支持数据更新工单"}
	}

	// 计划时间的兜底校验：网页入口已经在 parseScheduledAt 挡过一次，
	// 这里挡的是「绕过 HTTP 层的调用方」（MCP、内部调用、测试）。
	// 放在取数据源之后、连库之前——便宜且不依赖目标库。
	if err := validateScheduledAt(in.ScheduledAt, time.Now()); err != nil {
		return nil, &inputError{msg: err.Error()}
	}

	database := strings.TrimSpace(in.Database)
	// Redis 的目标库是 db 号：数据源不绑定 db，申请人提交时自己选。
	//
	// 校验后归一成纯十进制（"03" → "3"），之后的授权判定、工单落库、
	// 执行时建连接用的都是这个归一值。三者必须同源：此前鉴权对象拼的是
	// 原始串、连接却取 "x/3" 的尾段，持 ds:<id>:3:* 的人提交 "3:x/5"
	// 就能通过授权、却把快照和写入落在 db 5。
	if ds.Type == model.TypeRedis {
		normalized, dbErr := normalizeTicketRedisDB(database)
		if dbErr != nil {
			return nil, &inputError{msg: dbErr.Error()}
		}
		database = normalized
	}

	// PostgreSQL 多库（迁移 0042）：目标 database 单独一个字段，database 在 PG 上
	// 是 schema。缺 db_name 一律拒绝——回落引导库等于把语句发到没打算改的库上。
	// 白名单（ds.Databases）在这里再核一次：建单要连库，不能等到执行时才发现
	// 这个库压根没开放。
	dbName := ""
	if ds.Type == model.TypePostgreSQL {
		dbName = strings.TrimSpace(in.DBName)
		if dbName == "" {
			return nil, &inputError{msg: "PostgreSQL 工单必须指定目标 database（db_name）"}
		}
		if !ds.AllowsDatabase(dbName) {
			return nil, &inputError{msg: fmt.Sprintf("该数据源未开放库「%s」，无法提交该库的工单", dbName)}
		}
	}

	stmts := make([]string, 0, len(in.Statements))
	for i, raw := range in.Statements {
		s := strings.TrimSpace(raw)
		prefix := ""
		if len(in.Statements) > 1 {
			prefix = fmt.Sprintf("第 %d 条：", i+1)
		}
		if s == "" {
			return nil, &inputError{msg: prefix + "变更语句不能为空"}
		}
		// 逐条校验（放在取到数据源之后：`#` 是否算注释取决于方言）。
		// SQL 走原有通用校验（条数 / 禁止关键字 / 方言），Redis 与 MongoDB
		// 走各自的命令或操作白名单——它们不是 SQL，不能塞进同一条词法规则里。
		if dialectOK(ds.Type) {
			if verr := changesvc.ValidateChangeSQL(s, dialectOf(ds.Type)); verr != nil {
				return nil, &inputError{msg: prefix + changeSQLErrorText(verr)}
			}
		} else {
			normalized, _, perr := changesvc.Prepare(ds.Type, s)
			if perr != nil {
				return nil, &inputError{msg: prefix + changeStatementErrorText(ds.Type, perr)}
			}
			s = normalized
		}
		stmts = append(stmts, s)
	}

	// 开发者必须对目标库有查询授权：能提工单的人至少应该是能看这个库的人，
	// 否则工单成了绕过授权体系触达数据的旁路（审批人未必核对申请人有没有权限）。
	if !actor.Role.IsPrivileged() {
		if h.Enforcer == nil {
			// 不是 inputError：装配缺失不是用户能改的问题。
			// 网页回 503（部署问题），MCP 回脱敏后的通用文案。
			return nil, ErrAuthzNotConfigured
		}
		// 鉴权对象与 querysvc 用同一条拼装函数：PG 是五段（db_name + schema），
		// 其它类型是四段（库名）。两边各拼一份，迟早只改一处。
		authzDB, authzSchema := database, ""
		if ds.Type == model.TypePostgreSQL {
			authzDB, authzSchema = dbName, database
		}
		obj := querysvc.SQLAuthzObject(in.DatasourceID, ds.Type, authzDB, authzSchema, "*")
		if !h.Enforcer.Enforce(SubjectOf(actor.UserID), obj, "read") {
			return nil, &inputError{msg: "你对目标库没有查询授权，无法提交该库的变更工单"}
		}
	}

	// 打开一次变更连接：写权限探测、前置状态采集、自动回滚生成都在它上面做。
	backend, closeBackend, err := (&ChangeBackend{SQL: h.Factory, Redis: h.RedisFactory}).Open(ds, database, dbName, false)
	if err != nil {
		// 「后端没装配」也是部署缺陷，不能包成 inputError：
		// 否则网页回 400「无法连接数据源：变更执行未配置」，把配置问题说成用户的问题。
		// 这条与下面 probeBackend 的判断是**两个来源**，两处都要有——
		// 只补一处等于把病灶挪了个位置。
		if errors.Is(err, ErrChangeBackendNotConfigured) {
			return nil, ErrAuthzNotConfigured
		}
		return nil, &inputError{msg: "无法连接数据源：" + err.Error()}
	}
	defer closeBackend()
	if perr := probeBackend(ctx, backend); perr != nil {
		// 探写权限的三类失败各有明确的中文提示。**不能**直接透传 perr.Error()：
		// 那是英文（"datasource account has no write privilege"），用户看不懂，
		// 也不知道下一步该找谁。这里与 writeChangeError 的文案保持一致。
		switch {
		case errors.Is(perr, adapter.ErrReadOnlyAccount):
			return nil, &inputError{msg: "该数据源账号只有查询权限，无法提交更新工单。请联系 DBA 为该数据源配置具备写权限的账号"}
		case errors.Is(perr, adapter.ErrWriteUnsupported):
			return nil, &inputError{msg: "该数据源类型不支持数据更新工单"}
		}
		// 「没装配」是部署问题，不是用户填错了：包成 inputError 会让网页回 400、
		// MCP 把英文原文透给模型，排障会往错误的方向走。用与鉴权未配置同一个哨兵。
		if errors.Is(perr, ErrChangeBackendNotConfigured) {
			return nil, ErrAuthzNotConfigured
		}
		// 其余是探测/连接类错误：保留原文——那是用户排错所需，且只含目标库的报错信息。
		return nil, &inputError{msg: perr.Error()}
	}

	// 逐条采集前置状态并生成回滚语句。生成不了就直接拒绝提交：
	// 平台上每一张工单都必须能回滚，不允许存在「点回滚什么都不会发生」的工单。
	target := changesvc.Target{DatasourceID: ds.ID, Type: ds.Type, Database: database}
	parent := model.ChangeTicket{
		UserID:       actor.UserID,
		DatasourceID: in.DatasourceID,
		Database:     database,
		DBName:       dbName,
		Description:  strings.TrimSpace(in.Description),
		ScheduledAt:  in.ScheduledAt,
		// 来源标记：详情页据此显示「↑ 来自 #12」，也是「这单是流转来的」在库里
		// 唯一的一处记录（change_ticket_promotion 那边的 source/target 是双向索引）。
		PromotedFromTicketID: promotedFromTicketID(in.PromotedFrom),
		// 整段原文按提交顺序拼回去：详情展示与审计用，真正执行的是子单的 sql_text。
		SQLText: strings.Join(stmts, ";\n"),
	}
	for i, st := range stmts {
		prefix := ""
		if len(stmts) > 1 {
			prefix = fmt.Sprintf("第 %d 条：", i+1)
		}
		snap, gen := h.Service.SnapshotChange(ctx, target, &backend, st)
		source := model.RollbackAuto
		if gen == "" {
			source = model.RollbackNone
		}
		// 「执行后才知道主键」的插入类变更允许先空着：执行成功会补上。
		pending := source == model.RollbackNone && insertPendingRollback(ds.Type, st)
		if gen == "" && !pending {
			msg := prefix + "这条变更无法生成回滚语句，不能提交"
			if snap != nil && snap.Warning != "" {
				msg = prefix + snap.Warning
			}
			return nil, &inputError{msg: msg}
		}
		if pending && snap != nil && snap.Warning != "" {
			// 能补回滚，但提交时看不到内容：把原因带到子单上，审批人要知道
			// 「执行后才有回滚语句」而不是「这条回滚不了」。
			snap.Warning = ""
		}
		warn := ""
		if snap != nil {
			warn = snap.Warning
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
		parent.Items = append(parent.Items, model.ChangeTicketItem{
			Seq:             i + 1,
			SQLText:         st,
			RollbackSQL:     gen,
			RollbackSource:  source,
			RollbackWarning: warn,
			Snapshot:        snapJSON,
		})
	}

	id, err := h.Tickets.CreateTicket(ctx, &parent)
	if err != nil {
		return nil, err
	}
	return &BuildTicketResult{
		TicketID:       id,
		DatasourceID:   in.DatasourceID,
		Database:       database,
		DBName:         dbName,
		DatasourceName: ds.Name,
		Description:    strings.TrimSpace(in.Description),
		StatementCount: len(stmts),
		SQLList:        stmts,
		Items:          parent.Items,
		PromotedFrom:   in.PromotedFrom,
		ScheduledAt:    in.ScheduledAt,
	}, nil
}

// promotedFromTicketID 把 PromotedFrom 转成落库用的 *int64。
//
// 单独一个函数而不是内联：in.PromotedFrom 为 nil 时不能取 .TicketID，
// 内联写法得先声明临时变量再取地址，反而更容易写错。
func promotedFromTicketID(p *PromotedFrom) *int64 {
	if p == nil {
		return nil
	}
	id := p.TicketID
	return &id
}
