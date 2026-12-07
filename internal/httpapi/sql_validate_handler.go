package httpapi

import (
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/model"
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
	Factory AdapterFactory
	// Logf 是日志出口，nil 时走 log.Printf。测试里替换掉，避免污染测试输出。
	Logf func(format string, args ...any)
}

// sqlValidateRequest 是校验请求。
type sqlValidateRequest struct {
	// DatasourceID 为 0 表示只做离线检查（查询页尚未选数据源时就是这样）。
	DatasourceID int64 `json:"datasource_id"`
	// Database 是目标库；MySQL 必须有它才能解析裸表名。
	Database string `json:"database"`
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

// Validate 是 POST /api/v1/sql/validate 的入口。
func (h *SQLValidateHandler) Validate(c *gin.Context) {
	var req sqlValidateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	stmts := make([]string, 0, len(req.Statements))
	for _, s := range req.Statements {
		if strings.TrimSpace(s) != "" {
			stmts = append(stmts, s)
		}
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

	// 连库校验只在能拿到连接时做。拿不到连接（没配置工厂 / 构造失败）不影响
	// 离线结论，只是把 probed 置 false 并说明原因。
	var ad adapter.Adapter
	probeNote := ""
	if h.Factory != nil && req.DatasourceID > 0 {
		got, err := h.Factory(req.DatasourceID)
		if err != nil {
			probeNote = "无法连接数据源，数据库校验未执行：" + err.Error()
		} else {
			ad = got
			defer got.Close()
		}
	}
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
