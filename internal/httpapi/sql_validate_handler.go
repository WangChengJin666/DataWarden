package httpapi

import (
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// SQLValidateHandler 提供「这条语句写得对不对」的前置校验。
//
// 与 /query/sql、/change-tickets 的分工：后两者是**执行**入口，本身仍做各自的
// 最终校验；这里只是提前告知，不能当成唯一闸门——直接调接口就绕过去了。
// 前端拿这里的结论决定「执行 / 提交」按钮能不能点。
//
// 本 handler **不写业务审计**：用户每改几个字就会打一次，写进审计会把真正的
// 操作记录冲淡。失败只记服务端日志，用于排查「用户说校验一直报错」。
type SQLValidateHandler struct {
	// Datasrc 用于查数据源类型，可为 nil（此时按 PostgreSQL 处理）。
	Datasrc DatasourceStore
	// Factory 按数据源 ID 构造连接，可为 nil（只做离线检查）。
	//
	// 连库校验需要真的连一次目标库，所以它是**可选**的：装配里没给工厂时，
	// 校验退化成本地检查，前端据 probed=false 展示「基础检查通过」。
	// **每次调用返回的 adapter 归调用方所有，必须 Close。**
	Factory AdapterFactory
	// Enforcer 是授权判定，**不可为 nil**（nil 时一律拒绝连库校验）。
	//
	// 为什么必须有：连库校验会让目标库解析语句，而数据库的报错能区分
	// 「表不存在」与「语法错误」。没有鉴权时，任何登录用户只要知道
	// datasource_id（就是个自增 ID），就能逐个试探某张表、某个库是否存在
	// ——这是一个表名/库名 oracle，比直接查库还隐蔽，因为它不落业务审计。
	// 所以连库校验沿用查询页同一把闸门：ds:<id>:<库>:* 的 read 权限。
	Enforcer querysvcEnforcer
	// Logf 是日志出口，nil 时走 log.Printf。测试里替换掉，避免污染测试输出。
	Logf func(format string, args ...any)
}

// sqlValidateRequest 是校验请求。
type sqlValidateRequest struct {
	// DatasourceID 为 0 表示只做离线检查（查询页尚未选数据源时就是这样）。
	DatasourceID int64 `json:"datasource_id"`
	// Database 是目标库；MySQL 必须有它才能解析裸表名。
	// PostgreSQL 多库（迁移 0042）之后它是 **database**，schema 单独一个字段。
	Database string `json:"database"`
	// Schema 只有 PostgreSQL 用。缺了它拼不出五段鉴权对象，连库校验直接降级
	// （不连库、不报错）：校验只是辅助，不该因为少一个参数挡住用户打字。
	Schema string `json:"schema"`
	// Statements 是前端已拆好的语句。为空时退化为「一整段」。
	Statements []string `json:"statements"`
	// Mode 是 "query" 或 "change"（缺省 query），决定只读 / 写语义。
	Mode string `json:"mode"`
}

// sqlValidateResponse 是校验结果。
//
// Issues 里每项带 index / severity / message / detail / offset，
// 前端据此在编辑器里逐条定位。Probed=false 时前端要把结论改成
// 「基础检查通过」而不是「校验通过」——两者对用户的承诺不同。
type sqlValidateResponse struct {
	Issues       []sqlValidateIssue `json:"issues"`
	Probed       bool               `json:"probed"`
	ProbedReason string             `json:"probed_reason,omitempty"`
}

type sqlValidateIssue struct {
	Index    int    `json:"index"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Detail   string `json:"detail,omitempty"`
	Offset   int    `json:"offset"`
}

// maxValidateStatements 是一次校验请求的语句条数上限。
//
// 为什么必须有：连库校验是**每条语句一次网络往返 + 一次建连**，
// 而 handler 里的连接是在 `Factory` 之后由 adapter 自己新建的。
// 不设上限时，一个请求塞 1000 条语句就等于让服务端去建 1000 次连接
// ——这既是最容易被利用的放大点（请求体很小，代价很大），
// 也没有真实用途：工单页一次最多 20 条（changesvc.maxChangeBatch）。
const maxValidateStatements = 100

// maxValidateStatementLen 是单条语句的长度上限（字符数）。
//
// 与工单侧 `maxDescriptionRunes`（2000）无关：这里限制的是**送给数据库解析**
// 的单条语句长度。超长的语句通常不是手写的，放过去只会让目标库白解析一次。
const maxValidateStatementLen = 100_000

// Validate 是 POST /api/v1/sql/validate 的入口。
func (h *SQLValidateHandler) Validate(c *gin.Context) {
	var req sqlValidateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	stmts := make([]string, 0, len(req.Statements))
	for _, s := range req.Statements {
		if strings.TrimSpace(s) == "" {
			continue
		}
		if len(s) > maxValidateStatementLen {
			c.JSON(http.StatusBadRequest, gin.H{"error": "语句过长，无法校验"})
			return
		}
		stmts = append(stmts, s)
	}
	if len(stmts) > maxValidateStatements {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("一次最多校验 %d 条语句", maxValidateStatements),
		})
		return
	}
	if len(stmts) == 0 {
		c.JSON(http.StatusOK, sqlValidateResponse{Issues: []sqlValidateIssue{}})
		return
	}

	// 数据源类型决定方言与「能不能连库校验」。
	// 查不到类型时按 PostgreSQL 处理：离线检查在 MySQL 与 PG 之间只差 `#` 注释，
	// 猜错最多多报一条，不会挡住正常语句。
	kind := model.TypePostgreSQL
	if req.DatasourceID > 0 && h.Datasrc != nil {
		ds, err := h.Datasrc.Get(c.Request.Context(), req.DatasourceID)
		if err != nil {
			// 「读库失败」与「数据源不存在」必须分开：前者是平台故障，报错让用户重试；
			// 后者是数据源被删了，要明确告诉用户。混成一句 500 会让人不知道该干什么。
			h.logf("sql validate: 读取数据源 %d 失败: %v", req.DatasourceID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "读取数据源失败，请稍后重试"})
			return
		}
		if ds == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "数据源不存在"})
			return
		}
		kind = ds.Type
	}

	opts := changesvc.ValidateOptions{
		Statements: stmts,
		Kind:       kind,
		Dialect:    changesvc.DialectGeneric,
		Mode:       changesvc.ValidateQuery,
	}
	if kind == model.TypeMySQL {
		opts.Dialect = changesvc.DialectMySQL
	}
	if req.Mode == "change" {
		opts.Mode = changesvc.ValidateChange
	}

	// 连库校验只在「能拿到连接 **且** 对该库有 read 授权」时做。
	//
	// 鉴权放在这里而不是更下层：下层（ValidateStatements）是纯计算 + 探测，
	// 不掌握调用者身份；把它做成「谁都能调」的库函数、由 handler 决定是否可以
	// 真正连库，职责最清楚。
	//
	// 没有授权时**不报错**，只是降级成本地检查：校验本身是无害的，
	// 用户没授权时在查询页也只是查不了，不该因为「校验不了」而挡住他打字。
	var ad adapter.Adapter
	probeNote := ""
	if h.Factory != nil && req.DatasourceID > 0 {
		db := strings.TrimSpace(req.Database)
		schema := strings.TrimSpace(req.Schema)
		uid, _, _ := currentUser(c)
		switch {
		case db == "":
			probeNote = "未选择库，数据库校验未执行"
		case kind == model.TypePostgreSQL && schema == "":
			// PG 的鉴权对象是五段，缺 schema 拼不出来——少拼一段不会让判定失败，
			// 只会让它在错误的语义下成功，所以这里不连库。
			probeNote = "未选择 schema，数据库校验未执行"
		case h.Enforcer == nil:
			// 没有装配鉴权一律不连库：宁可少校验，也不能开一个越权探测的口子。
			probeNote = "数据库校验未启用"
		case !h.Enforcer.Enforce(SubjectOf(uid),
			querysvc.SQLAuthzObject(req.DatasourceID, kind, db, schema, "*"), "read"):
			probeNote = "没有该库的查询授权，数据库校验未执行"
		default:
			// PG 必须连到目标 database：PREPARE 解析裸表名依赖连接所在的那个库。
			got, _, err := h.Factory(req.DatasourceID, db)
			if err != nil {
				probeNote = "无法连接数据源，数据库校验未执行：" + err.Error()
			} else {
				ad = got
				defer got.Close()
			}
		}
	}
	// opts.Schema 只对 PG 有意义：探测前把 search_path 切到目标 schema，
	// 否则非 public schema 的裸表名语句会被判成「数据库拒绝了这条语句」，
	// 把一条真实执行没问题的语句挡在提交之前。
	opts.Schema = strings.TrimSpace(req.Schema)
	res := changesvc.ValidateStatements(c.Request.Context(), ad, strings.TrimSpace(req.Database), opts)
	if probeNote != "" && !res.Probed {
		// 工厂失败的说明比「未选择数据源」更具体，优先展示。
		res.ProbedReason = probeNote
	}

	out := sqlValidateResponse{Probed: res.Probed, ProbedReason: res.ProbedReason}
	out.Issues = make([]sqlValidateIssue, 0, len(res.Issues))
	for _, iss := range res.Issues {
		out.Issues = append(out.Issues, sqlValidateIssue{
			Index:    iss.Index,
			Severity: iss.Severity,
			Message:  iss.Message,
			Detail:   iss.Detail,
			Offset:   iss.Offset,
		})
	}
	c.JSON(http.StatusOK, out)
}

func (h *SQLValidateHandler) logf(format string, args ...any) {
	if h.Logf != nil {
		h.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}
