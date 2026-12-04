package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// AuditLogStore 是审计日志的只读查询接口，由 store.AuditStore 实现。
//
// 只读是刻意的：平台不能给自己留一个「删掉不利于自己的记录」的入口。
//
// 这条约束现在**只靠代码纪律**，不再有数据库触发器兜底（迁移 0022 移除了
// 防篡改触发器，因为它拦不住 TRUNCATE、又让清理测试数据必须先去禁用）。
// 所以：AuditLogStore 接口只声明读方法，任何「删除审计」的需求都应该
// 通过库账号权限在数据库侧处理，而不是在平台里加接口。
type AuditLogStore interface {
	List(ctx context.Context, f store.AuditFilter) ([]model.AuditLog, int, error)
	Actions(ctx context.Context) ([]string, error)
	// DatasourceNames 返回 id → 名称，用于把 object 里的 datasource:14
	// 翻译成人能看懂的名字（见 auditLogResp 的 DatasourceNames）。
	DatasourceNames(ctx context.Context) (map[int64]string, error)
}

// AuditLogHandler 暴露审计日志的查询接口。
//
// 权限只给 superadmin，与账号管理 / 通知配置同口径，而不是给 DBA：
// 审计日志里同时包含「谁审批了谁」「谁改了通知配置」「谁把谁提成了超管」，
// 它的读取者天然必须比被审计者更高一级。给 DBA 的话，一个被审计对象
// （DBA 自己大量动作都在里面）能看到针对自己的记录与配置变更痕迹，
// 这会让「审计」这层约束落空。
//
// 另一条理由：detail 里可能带用户提交的 SQL 正文、工单内容、
// 数据源名称等敏感信息，能全量翻这个列表的人越少越好。
type AuditLogHandler struct {
	Store AuditLogStore
}

// auditLogResp 是一页审计日志。
type auditLogResp struct {
	Items []model.AuditLog `json:"items"`
	Total int              `json:"total"`
	// Limit / Offset 回显归一后的实际值：前端按传参算页码，
	// 若服务端把 limit 从 1000 压到 200 而不告知，页码就全错位了。
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
	// DatasourceNames 是 id → 数据源名称的对照表，**随每一页一起下发**。
	//
	// 为什么放在响应里而不是加一个新的 /datasources/names 接口：
	// 前端要渲染的只是「这一页出现过的几个 id」，多打一个请求既慢又多了
	// 一处要同步的失败处理；而数据源数量在生产上是两位数，
	// 每页带一份对照表的代价可以忽略。
	//
	// object 本身保持原样（datasource:14 这种程序标识不能改，它是审计事实）。
	// 翻译放在展示层，这样「记录长什么样」与「怎么显示」两件事不会互相污染。
	DatasourceNames map[int64]string `json:"datasource_names"`
}

// List 分页查询审计日志。
//
// 查询参数全部可选：action / actor / object / source / result / keyword / ip /
// since / until / limit / offset。
// 时间格式只认 RFC3339（`2026-12-03T00:00:00+08:00`）或日期（`2026-12-03`，按本地时区解释），
// 后者方便手工拼 URL 排查（`until=2026-12-04` 即「到 12-04 零点，含整个 12-03」）。
func (h *AuditLogHandler) List(c *gin.Context) {
	if _, _, ok := requireSuperAdmin(c); !ok {
		return
	}
	if h.Store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "审计日志查询未配置"})
		return
	}

	f := store.AuditFilter{
		Action:  strings.TrimSpace(c.Query("action")),
		Actor:   strings.TrimSpace(c.Query("actor")),
		Object:  strings.TrimSpace(c.Query("object")),
		Source:  strings.TrimSpace(c.Query("source")),
		Keyword: strings.TrimSpace(c.Query("keyword")),
		IP:      strings.TrimSpace(c.Query("ip")),
	}
	// source / result 是枚举，非法值直接拒绝而不是忽略：忽略的话用户以为
	// 条件生效了，实际拿到的是全量列表——和「筛选不生效」长得一模一样。
	if f.Source != "" && f.Source != "web" && f.Source != "mcp" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "source 只能是 web 或 mcp"})
		return
	}
	switch v := strings.TrimSpace(c.Query("result")); v {
	case "":
	case "success", "failed", "denied":
		f.Result = v
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "result 只能是 success / failed / denied"})
		return
	}
	if raw := c.Query("limit"); raw != "" {
		n, ok := parseNonNegative(c, "limit", raw)
		if !ok {
			return
		}
		f.Limit = int(n)
	}
	if raw := c.Query("offset"); raw != "" {
		n, ok := parseNonNegative(c, "offset", raw)
		if !ok {
			return
		}
		f.Offset = int(n)
	}
	if raw := c.Query("since"); raw != "" {
		t, err := parseAuditTime(raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "since 不是合法时间，格式应为 2006-01-02 或 2006-01-02T15:04:05Z07:00"})
			return
		}
		f.Since = t
	}
	if raw := c.Query("until"); raw != "" {
		t, err := parseAuditTime(raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "until 不是合法时间，格式应为 2006-01-02 或 2006-01-02T15:04:05Z07:00"})
			return
		}
		f.Until = t
	}
	// 时间区间反了直接拒绝而不是静默返回空列表：用户看到「无记录」会以为
	// 那段时间真的什么都没有，然后回去翻数据库——可实际上是他把两个框填反了。
	if !f.Since.IsZero() && !f.Until.IsZero() && !f.Since.Before(f.Until) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "开始时间必须早于结束时间"})
		return
	}

	items, total, err := h.Store.List(c.Request.Context(), f)
	if err != nil {
		// 不把 SQL 错误原文回给前端（writeStoreError 的统一口径），
		// 但这条接口是只读排查工具，给一句固定的中文即可。
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取审计日志失败"})
		return
	}
	// offset 越界时回退到第一页。
	//
	// 典型场景：翻到第 20 页后再改条件（结果只剩 2 条），或者从收藏的 URL
	// 进来。回一页空白看起来像「没有记录」，而实际上数据在，只是页码错了。
	// 这里只在**确实有记录**时才回退——否则「真的没有」也会被当成页码错，
	// 来回重查一次（total=0 时回退也拿不到东西，多一次查询毫无意义）。
	if len(items) == 0 && total > 0 && f.Offset > 0 {
		f.Offset = 0
		items, _, err = h.Store.List(c.Request.Context(), f)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "读取审计日志失败"})
			return
		}
	}
	// 名称对照表取失败**不影响列表**：这一列的用途是「更好读」，
	// 而不是判定依据。前端拿不到就退回显示原始 object。
	names, err := h.Store.DatasourceNames(c.Request.Context())
	if err != nil {
		names = map[int64]string{}
	}
	// 回显实际生效的分页参数（空值被 store 归一成默认值）。
	if f.Limit <= 0 {
		f.Limit = auditDefaultLimit
	}
	c.JSON(http.StatusOK, auditLogResp{
		Items: items, Total: total, Limit: f.Limit, Offset: f.Offset,
		DatasourceNames: names,
	})
}

// auditDefaultLimit 与 store 的默认页大小一致。这里只用于「回显」，
// 真正的裁剪在 store 里（那是唯一能保证所有调用方都受约束的地方）。
const auditDefaultLimit = 200

// Actions 返回出现过的审计动作清单，供页面上的下拉过滤。
//
// 与 List 分开：这个结果变化很慢，前端只需要在进入页面时取一次，
// 不必跟着每次翻页重拉。
func (h *AuditLogHandler) Actions(c *gin.Context) {
	if _, _, ok := requireSuperAdmin(c); !ok {
		return
	}
	if h.Store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "审计日志查询未配置"})
		return
	}
	actions, err := h.Store.Actions(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取审计动作清单失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": actions})
}

// parseNonNegative 解析非负整数查询参数。失败时已写入 400 响应。
func parseNonNegative(c *gin.Context, name, raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid " + name})
		return 0, false
	}
	return n, true
}

// parseAuditTime 解析审计查询的时间参数。
//
// 只认两种形态，不做模糊猜测：RFC3339（带时区，前端产出）与纯日期
// （按**服务器本地时区**解释，方便手工拼 URL 时「查今天」）。
// 用 time.ParseInLocation 解析日期是关键——用 time.Parse 会按 UTC 解释，
// 在东八区上「查 12-03」会覆盖到 12-03 08:00 才开始，上午的记录全丢。
func parseAuditTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	return time.ParseInLocation("2006-01-02", raw, time.Local)
}
