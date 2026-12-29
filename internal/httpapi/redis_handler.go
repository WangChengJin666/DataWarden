package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

// RedisTarget 描述一次 Redis 查询的目标，由工厂按「数据源 + db 号」解析。
type RedisTarget struct {
	Query    redisq.Queryer
	Database int // db 号，用于鉴权 object 拼接
}

// RedisTargetFactory 按数据源 ID 与 db 号解析出可用的 Redis 连接。
//
// db 号由请求携带，数据源本身不绑定 db：一个 Redis 数据源覆盖整个实例，
// 查询 / 导出 / 工单各自指定要落在哪个 db 上（连接按「数据源 + db」复用）。
// 鉴权对象 ds:<id>:<db>:<key> 里的 db 段也来自这里，所以传进来的 db
// 必须是用户在界面上选的那个，不能在工厂里替换成别的值。
type RedisTargetFactory func(ctx context.Context, datasourceID int64, db int) (*RedisTarget, error)

type RedisHandler struct {
	// Enforcer 做 key 级鉴权，与 SQL 的表级鉴权对应
	Enforcer querysvc.Enforcer
	Factory  RedisTargetFactory
}

type redisQueryReq struct {
	DatasourceID int64 `json:"datasource_id" binding:"required"`
	// DB 是本次查询落在哪个 db。数据源不绑定 db，所以每次查询自己指定；
	// 不传按 0（与 Redis 客户端的默认值一致，旧调用方不带这个字段也能用）。
	DB       int    `json:"db"`
	Key      string `json:"key"`
	Pattern  string `json:"pattern"`
	RowLimit int    `json:"row_limit"`
}

// Query 执行 Redis 查询。
//
// 鉴权粒度：Redis 没有表的概念，用 ds:<id>:<db>:<key/pattern> 作为 object。
// 由于授权通常给的是某个前缀（如 user:1001），而实际 key 会比它长
// （user:1001:name），因此鉴权时逐级向上取候选，任意一个命中即放行。
//
// db 段是请求里选的 db 号，而申请通过拿到的是整数据源授权
// （ds:<id>:*:*）。这两者要对上，只能靠候选里那一项 "*"——它拼出的
// 对象是 ds:<id>:<db>:*，被整源授权的 keyMatch 命中，覆盖任意 db 下的
// 任意 key。库级授权（ds:<id>:3:*）则只会命中 db 3，与 SQL 的口径一致。
// 因此 KeyCandidates 末尾的 "*" 不能去掉，否则整源授权对 Redis
// 完全无效（SQL / Mongo 走的是 ds:<id>:<库>:*，不受影响，症状会显得
// 很奇怪：「别的数据源能用，Redis 一律 403」）。
func (h *RedisHandler) Query(c *gin.Context) {
	if h.Factory == nil || h.Enforcer == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "redis query not configured"})
		return
	}

	var req redisQueryReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}

	subject := querysvc.RedisSubject(req.Key, req.Pattern)
	if subject == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "either key or pattern is required"})
		return
	}
	// 参数问题是 400，先于连接与权限：负数 db 到驱动层才报错的话，
	// 用户看到的是一句看不懂的 SELECT 失败。
	if req.DB < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "redis db 号不能为负数"})
		return
	}

	uid, username, _ := currentUser(c)

	// 先鉴权、后建连接。db 在进工厂之前就是已知的 req.DB，没有理由先连：
	// 反过来的话任何登录用户都能让服务端对任意数据源、任意 db 发起连接，
	// 并从驱动报错里推断出实例的 db 数量。
	user := SubjectOf(uid)
	if !h.EnforceKey(user, req.DatasourceID, req.DB, subject) {
		h.auditWeb(c, uid, username, "redis.denied", req.DatasourceID, map[string]any{
			"db":      req.DB,
			"key":     req.Key,
			"pattern": req.Pattern,
			"source":  "web",
		})
		c.JSON(http.StatusForbidden, gin.H{"error": "no permission for this redis key or pattern"})
		return
	}

	target, err := h.Factory(c.Request.Context(), req.DatasourceID, req.DB)
	if err != nil {
		h.auditWeb(c, uid, username, "redis.failed", req.DatasourceID, map[string]any{
			"db":      req.DB,
			"key":     req.Key,
			"pattern": req.Pattern,
			"error":   err.Error(),
			"source":  "web",
		})
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// 鉴权是按 req.DB 判的，真正连上的必须也是它。工厂若返回了别的 db，
	// 等于拿着 db A 的授权去读 db B，宁可 500 也不能继续。
	if target.Database != req.DB {
		h.auditWeb(c, uid, username, "redis.failed", req.DatasourceID, map[string]any{
			// db 记鉴权依据（req.DB），target_db 记工厂实际连上的那个：
			// 这一分支没有执行任何查询，写 target.Database 会让摘要
			// 「db N · key」读起来像「db N 被查了」，而 N 恰恰是未被授权的库。
			"db":        req.DB,
			"target_db": target.Database,
			"key":       req.Key,
			"pattern":   req.Pattern,
			"error":     "redis target db mismatch",
			"source":    "web",
		})
		c.JSON(http.StatusInternalServerError, gin.H{"error": "redis target db mismatch"})
		return
	}

	res, err := target.Query.Query(c.Request.Context(), redisq.QueryRequest{
		Key:      req.Key,
		Pattern:  req.Pattern,
		RowLimit: req.RowLimit,
	})
	if err != nil {
		h.auditWeb(c, uid, username, "redis.failed", req.DatasourceID, map[string]any{
			"db":      target.Database,
			"key":     req.Key,
			"pattern": req.Pattern,
			"error":   err.Error(),
			"source":  "web",
		})
		code := http.StatusInternalServerError
		if errors.Is(err, redisq.ErrPatternTooBroad) {
			code = http.StatusBadRequest
		}
		c.JSON(code, gin.H{"error": err.Error()})
		return
	}

	// 把实际使用的 db 回给前端：结果卡片要标明「这是 db N 的数据」。
	// 用 target.Database 而不是 req.DB，展示的必须是真正连上的那个。
	// res 判空：Queryer 是可替换的接口，替身返回 (nil, nil) 时下面取字段会 panic。
	if res == nil {
		log.Printf("redis query ds=%d db=%d: queryer returned nil result", req.DatasourceID, target.Database)
		h.auditWeb(c, uid, username, "redis.failed", req.DatasourceID, map[string]any{
			"db":      target.Database,
			"key":     req.Key,
			"pattern": req.Pattern,
			"error":   "queryer returned nil result",
			"source":  "web",
		})
		c.JSON(http.StatusInternalServerError, gin.H{"error": "redis query returned no result"})
		return
	}
	res.DB = target.Database
	h.auditWeb(c, uid, username, "redis.execute", req.DatasourceID, map[string]any{
		"db":        target.Database,
		"key":       req.Key,
		"pattern":   req.Pattern,
		"row_count": len(res.Items),
		"truncated": res.Truncated,
		"source":    "web",
	})
	c.JSON(http.StatusOK, res)
}

// RedisToolArgs 是 MCP 侧调用 Redis 查询的入参。
//
// 用独立结构而不是复用 redisQueryReq：那个是 HTTP 绑定用的（带 json tag
// 与 binding），直接传给工具层会让「参数从哪来」变得含糊。
type RedisToolArgs struct {
	UserID int64
	Role   model.Role
	// Username / IP / UA 只用于审计。MCP 侧没有 gin 上下文，这三样必须由
	// 调用方从 Identity 里带下来，否则写出去的审计记录会缺操作人与来源 IP
	// ——「谁查了这个 key」就答不出来了。
	Username     string
	IP           string
	UA           string
	DatasourceID int64
	DB           int
	Key          string
	Pattern      string
	RowLimit     int
}

// queryRedisForTool 是 MCP 侧的 Redis 查询入口，与 Query 走**同一套**
// key 级鉴权与同一个 Queryer。返回 rows 是每条 key 的文本行（与查询页
// 展示的 Items 同源），便于模型直接读。
//
// 为什么不复用 Query：它的入参出参都是 gin/HTTP 形状（绑定、auditEvent）。
// 但鉴权与执行必须完全一致，所以这里调的是同样两个下层能力
// （EnforceKey 与 target.Query.Query），不重写判定。
//
// **审计必须与 Query 一样写**：这里早先一条都不写，于是 AI 客户端查 Redis
// 的行为在审计里只剩一条不含 key 的 mcp.call，事后无法回答「它查了哪个 key」。
// MCP 的 SQL / Mongo 走 querysvc（审计在 service 内部写），只有 Redis 因为
// 鉴权在 handler 上而漏了。三个分支（拒绝 / 失败 / 成功）都要写，缺一个就
// 等于「这种情况没发生过」。
func (h *RedisHandler) queryRedisForTool(ctx context.Context, a RedisToolArgs) ([][]any, []string, bool, error) {
	if h.Factory == nil || h.Enforcer == nil {
		return nil, nil, false, &toolInputError{"Redis 查询未配置"}
	}
	subject := querysvc.RedisSubject(a.Key, a.Pattern)
	if subject == "" {
		return nil, nil, false, &toolInputError{"key 与 pattern 至少给一个"}
	}
	if a.DB < 0 {
		return nil, nil, false, &toolInputError{"redis db 号不能为负数"}
	}
	// 先鉴权、后建连接，与 Query 同序同因。
	if !h.EnforceKey(SubjectOf(a.UserID), a.DatasourceID, a.DB, subject) {
		h.auditTool(ctx, a, "redis.denied", map[string]any{
			"db":      a.DB,
			"key":     a.Key,
			"pattern": a.Pattern,
		})
		return nil, nil, false, &toolInputError{"你对这个 key（或匹配模式）没有权限"}
	}
	target, err := h.Factory(ctx, a.DatasourceID, a.DB)
	if err != nil {
		// 与 Query 一致：建连失败也留一条，否则「用户说报错」在审计里查不到。
		h.auditTool(ctx, a, "redis.failed", map[string]any{
			"db":      a.DB,
			"key":     a.Key,
			"pattern": a.Pattern,
			"error":   err.Error(),
		})
		return nil, nil, false, &toolInputError{"无法连接该数据源"}
	}
	// 鉴权按 a.DB 判，真正连上的必须也是它；不一致宁可报错也不能继续读别的库。
	if target.Database != a.DB {
		h.auditTool(ctx, a, "redis.failed", map[string]any{
			// 与网页侧同口径：db 记鉴权依据，target_db 记工厂实际连上的。
			"db":        a.DB,
			"target_db": target.Database,
			"key":       a.Key,
			"pattern":   a.Pattern,
			"error":     "redis target db mismatch",
		})
		return nil, nil, false, fmt.Errorf("redis target db mismatch")
	}
	res, err := target.Query.Query(ctx, redisq.QueryRequest{
		Key:      a.Key,
		Pattern:  a.Pattern,
		RowLimit: a.RowLimit,
	})
	if err != nil {
		h.auditTool(ctx, a, "redis.failed", map[string]any{
			"db":      target.Database,
			"key":     a.Key,
			"pattern": a.Pattern,
			"error":   err.Error(),
		})
		if errors.Is(err, redisq.ErrPatternTooBroad) {
			return nil, nil, false, &toolInputError{err.Error()}
		}
		return nil, nil, false, err
	}
	if res == nil {
		h.auditTool(ctx, a, "redis.failed", map[string]any{
			"db":      target.Database,
			"key":     a.Key,
			"pattern": a.Pattern,
			"error":   "queryer returned nil result",
		})
		return nil, nil, false, fmt.Errorf("redis query returned no result")
	}
	// res.Items 是 []*KeyValue，**不是** key 字符串列表：直接塞进 rows 会把整个
	// 结构体序列化给模型（含 value / fields / hex），既超量又可能泄露不该给的值。
	// 展开成 (key, type, value) 三列：string 给 value，hash 给字段数，
	// 集合类给元素数——与查询页展示的信息量对齐。
	cols := []string{"key", "type", "value"}
	rows := make([][]any, 0, len(res.Items))
	for _, kv := range res.Items {
		if kv == nil {
			continue
		}
		rows = append(rows, []any{kv.Key, kv.Type, redisValueSummary(kv)})
	}
	h.auditTool(ctx, a, "redis.execute", map[string]any{
		"db":        target.Database,
		"key":       a.Key,
		"pattern":   a.Pattern,
		"row_count": len(res.Items),
		"truncated": res.Truncated,
	})
	return rows, cols, res.Truncated, nil
}

// auditTool 给 MCP 侧的 Redis 查询写审计。
//
// 走 auditActorEventCtx 而不是 auditEvent：这里没有 gin 上下文，
// 身份只能从 RedisToolArgs 带下来。**不要**为此伪造一个 gin.Context——
// 那会让 c.ClientIP() 悄悄返回空，把「审计里的来源 IP 恒为空」变成常态。
//
// source 固定写 "mcp"：审计页按来源入口筛选时，MCP 的 Redis 查询要能被
// 单独捞出来（网页侧那条写的是 "web"）。
func (h *RedisHandler) auditTool(ctx context.Context, a RedisToolArgs, action string, detail map[string]any) {
	// **不复用请求 ctx**：MCP 客户端断连 / 超时会让它取消，而审计失败是被
	// 吞掉的——表现为「查过了、审计一条没落」，且越容易断连的场景（客户端
	// 等不及就关连接）越容易丢。redis.denied 恰恰是最该留痕的那类。
	// 口径同 change_ticket_handler 的 changeAuditTimeout。
	actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), redisAuditTimeout)
	defer acancel()
	// 拷贝一份再写 source：直接改调用方传进来的 map 是「函数悄悄改入参」，
	// 将来若有人把同一个 map 复用于两条 action 会互相污染。
	merged := make(map[string]any, len(detail)+1)
	for k, v := range detail {
		merged[k] = v
	}
	merged["source"] = "mcp"
	auditActorEventCtx(actx, auditActor{
		ID:   a.UserID,
		Name: a.Username,
		Role: string(a.Role),
		IP:   a.IP,
		UA:   a.UA,
	}, action, a.DatasourceID, merged)
}

// auditWeb 是网页侧 Redis 审计入口，与 MCP 侧的 auditTool 同口径：
//
//  1. **不复用请求 ctx**：客户端断连 / 网关超时会取消它，而审计失败是被吞掉的
//     ——表现为「查过了、审计一条没落」。同一故障不能因为入口不同就一个留痕
//     一个丢（MCP 侧已经是独立 ctx）。
//  2. 3 秒上限：审计只影响可观测性，不能反过来拖住请求。
func (h *RedisHandler) auditWeb(c *gin.Context, uid int64, username, action string, dsID int64, detail map[string]any) {
	actx, acancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), redisAuditTimeout)
	defer acancel()
	auditEventCtx(actx, c, uid, username, action, dsID, detail)
}

// redisAuditTimeout 是 MCP Redis 审计的写入上限。
//
// 取 3 秒，与 notifyAuditTimeout 同口径：审计只影响可观测性，不能反过来
// 拖住 MCP 工具调用。
const redisAuditTimeout = 3 * time.Second

// redisValueSummary 把一条 Redis 值压成一行可读摘要。
//
// 不做完整的值展开：MCP 的场景是「先看一眼这个 key 是什么、大概长什么样」，
// 要看具体值应改用精确 key 查询（Exact 模式下 items 只有一条）。
func redisValueSummary(kv *redisq.KeyValue) string {
	switch {
	case kv.Value != "":
		return kv.Value
	case kv.Fields != nil:
		return fmt.Sprintf("hash，%d 个字段", len(kv.Fields))
	case kv.Items != nil:
		return fmt.Sprintf("%s，%d 个元素", kv.Type, len(kv.Items))
	}
	return ""
}

// redisPreviewReq 是工单「界面编辑值」的取值请求。
type redisPreviewReq struct {
	DatasourceID int64  `json:"datasource_id" binding:"required"`
	DB           int    `json:"db"`
	Key          string `json:"key" binding:"required"`
}

// redisPreviewResp 是取值结果。字段与查询页的 RedisKeyValue 对齐，
// 只多出 exists / ttl_ms / element_count 三个界面需要的判定值。
type redisPreviewResp struct {
	DB         int               `json:"db"`
	Key        string            `json:"key"`
	Exists     bool              `json:"exists"`
	Type       string            `json:"type"`
	Value      string            `json:"value,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
	Items      []string          `json:"items,omitempty"`
	Encoding   string            `json:"encoding,omitempty"`
	Hex        string            `json:"hex,omitempty"`
	Size       int               `json:"size,omitempty"`
	// TTLMs 语义：>0 剩余毫秒、-1 永不过期、-2 key 不存在、-3 没读到（PTTL 失败）。
	// -3 必须与 -1 分开：前者是读失败，界面不能显示成「永不过期」。
	TTLMs      int64             `json:"ttl_ms"`
	ElementCnt int64             `json:"element_count"`
	// UnsupportedType 非空表示「这个 key 存在，但它的类型改不了」（stream / geo 等）。
	// 这不是错误：界面据此显示「请切到命令模式」，而不是弹一个 500。
	UnsupportedType string `json:"unsupported_type,omitempty"`
}

// kvTypeOrUnknown 取返回值里的类型名，取不到给 "unknown"。
// 只在「类型不支持」的分支用：那里不保证 kv 非 nil。
func kvTypeOrUnknown(kv *redisq.KeyValue) string {
	if kv != nil && kv.Type != "" {
		return kv.Type
	}
	return "unknown"
}

// Preview 供数据更新工单的「界面编辑值」使用：按 key 取当前值、剩余过期时间与元素总数。
//
// 为什么单独开一个端点而不是复用 /query/redis：
//   - 它不接受 pattern，只接受精确 key——工单只能改一个确定的 key；
//   - 它需要 ttl_ms（毫秒三态）与 element_count，查询接口没有也不该有
//     （KeyValue.TTL 是秒，0 无法区分「马上过期」与「永不过期」）。
//
// 鉴权与查询完全同构：同一个 EnforceKey（内部走 KeyCandidates），
// 先鉴权后建连接，不存在「没权限也能读」的旁路。
// 只读：不写任何平台库，只在最后写一条审计。
func (h *RedisHandler) Preview(c *gin.Context) {
	if h.Factory == nil || h.Enforcer == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "redis query not configured"})
		return
	}

	var req redisPreviewReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}
	req.Key = strings.TrimSpace(req.Key)
	// 通配符 key 在这里就拒：下到目标库也只会是一句模糊查询，
	// 而工单语义要求「就是这一个 key」。
	if !redisq.IsExactKey(req.Key) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "只能对单个精确 key 取值，不能带通配符（* ? [）"})
		return
	}
	if req.DB < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "redis db 号不能为负数"})
		return
	}

	uid, username, _ := currentUser(c)
	user := SubjectOf(uid)
	if !h.EnforceKey(user, req.DatasourceID, req.DB, req.Key) {
		h.auditWeb(c, uid, username, "redis.change_preview_denied", req.DatasourceID, map[string]any{
			"db":     req.DB,
			"key":    req.Key,
			"source": "web",
		})
		c.JSON(http.StatusForbidden, gin.H{"error": "你对这个 key 没有读授权，无法在界面上编辑它"})
		return
	}

	target, err := h.Factory(c.Request.Context(), req.DatasourceID, req.DB)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// 鉴权按 req.DB 判，连上的必须也是它（与 Query 同一条理由）
	if target.Database != req.DB {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "redis target db mismatch"})
		return
	}

	kv, ttlMs, count, err := target.Query.FetchKey(c.Request.Context(), req.Key)
	if errors.Is(err, redisq.ErrUnsupportedValueType) {
		// 类型名先定下来，再决定这次是「产品限制」还是「故障」——审计必须跟着真实结果走。
		// 之前审计写在判定之前，unknown 分支回 500 却记了一条成功的 change_preview，
		// 排查「用户说点了取值报错」时会被它误导。
		typ := kvTypeOrUnknown(kv)
		if typ == "unknown" {
			// 类型拿不到是故障，不是「产品限制」：不能回 200 + unsupported_type，
			// 否则前端会把 exists 判成 false 切到「新建」模式，
			// 用户在那里写值就等于用 SET 覆盖掉一个 stream/geo —— 恰好是界面想避免的事。
			h.auditWeb(c, uid, username, "redis.change_preview_failed", req.DatasourceID, map[string]any{
				"db":     target.Database,
				"key":    req.Key,
				"reason": "unknown_type",
				"source": "web",
			})
			c.JSON(http.StatusInternalServerError, gin.H{"error": "无法识别该 key 的类型，请稍后重试或改用「高级：直接写命令」"})
			return
		}
		// 产品限制，不是故障：回 200 并把类型告出去，前端据 READONLY_HINT 给出原因。
		h.auditWeb(c, uid, username, "redis.change_preview", req.DatasourceID, map[string]any{
			"db":     target.Database,
			"key":    req.Key,
			"reason": "unsupported_type",
			"source": "web",
		})
		c.JSON(http.StatusOK, redisPreviewResp{
			DB:     target.Database,
			Key:    req.Key,
			// 走到这里 typ 一定是真实类型名（unknown 上面已拒），key 确实存在
			Exists: typ != "none",
			Type:   typ,
			// 不支持类型时 Fetch 没读成功，TTL 是「没读到」而不是「不存在」或「永不过期」。
			// 用 -3（TTLUnknown）：-2 会被前端判成「key 不存在」，而这里 key 明明存在；
			// 也不能用 -1，那会被显示成「永不过期」。
			TTLMs:           redisq.TTLUnknown,
			UnsupportedType: typ,
		})
		return
	}
	if err != nil {
		h.auditWeb(c, uid, username, "redis.change_preview_failed", req.DatasourceID, map[string]any{
			"db":     target.Database,
			"key":    req.Key,
			"error":  err.Error(),
			"source": "web",
		})
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if kv == nil {
		// err == nil 但结果为空：同样是「没拿到该拿的值」的一次故障，
		// 必须留审计——否则排查时只看到「用户说报错」却查不到任何记录。
		h.auditWeb(c, uid, username, "redis.change_preview_failed", req.DatasourceID, map[string]any{
			"db":     target.Database,
			"key":    req.Key,
			"reason": "empty_result",
			"source": "web",
		})
		c.JSON(http.StatusInternalServerError, gin.H{"error": "redis preview returned no result"})
		return
	}

	h.auditWeb(c, uid, username, "redis.change_preview", req.DatasourceID, map[string]any{
		"db":     target.Database,
		"key":    req.Key,
		"type":   kv.Type,
		"source": "web",
	})
	// exists 与 ttl_ms 必须自洽：Fetch 的 TYPE 与 PTTL 是两条命令，中间 key 可能被删。
	// PTTL 返回 -2 就是「取的时候已经不在了」，这时不能一边说 exists 一边给 -2——
	// 前端会拿 exists 去决定「编辑已有值」还是「新建」，两个信号矛盾时它选哪个都不对。
	exists := kv.Type != "none" && ttlMs != -2
	c.JSON(http.StatusOK, redisPreviewResp{
		DB:         target.Database,
		Key:        kv.Key,
		Exists:     exists,
		Type:       kv.Type,
		Value:      kv.Value,
		Fields:     kv.Fields,
		Items:      kv.Items,
		Encoding:   string(kv.Encoding),
		Hex:        kv.Hex,
		Size:       kv.Size,
		TTLMs:      ttlMs,
		ElementCnt: count,
	})
}

// SubjectOf 把用户 ID 转成 Casbin 的 subject 形式。
func SubjectOf(uid int64) string {
	return "u:" + strconv.FormatInt(uid, 10)
}

// EnforceKey 判断用户是否有权访问给定的 key 或 pattern。
// 候选对象由具体到宽泛依次尝试，任意一个命中即放行。
func (h *RedisHandler) EnforceKey(user string, dsID int64, db int, subject string) bool {
	return enforceRedisKey(h.Enforcer, user, dsID, db, subject)
}

// enforceRedisKey 是 key 级鉴权的唯一实现，查询与导出共用。
//
// 两处必须是同一套判定：导出若自己拼一遍候选，改了其中一处就会
// 出现「查得到、导出时却说没权限」（或反过来）的不一致。
func enforceRedisKey(enf ExportDenier, user string, dsID int64, db int, subject string) bool {
	base := fmt.Sprintf("ds:%d:%d", dsID, db)
	for _, cand := range KeyCandidates(subject) {
		if enf.Enforce(user, base+":"+cand, "read") {
			return true
		}
	}
	return false
}

// KeyCandidates 生成 key 的授权候选对象（由具体到宽泛）。
//
// 对 "user:1001:name" 依次返回：
//
//	user:1001:name          精确 key
//	user:1001:*             该前缀下的所有 key
//	user:1001
//	user:*
//	user
//	*                       整个 db（授权 ds:<id>:<db>:*）
//
// 最后那一项 "*" 是整数据源授权（ds:<id>:*:*）对 Redis 生效的唯一途径：
// 它拼出 ds:<id>:<db>:*，命中后即放行。删掉它，整源授权的用户
// 查 Redis 会一律 403。
//
// 若 subject 本身含通配符（如 "order:1:*"），先截取其字面前缀再展开，
// 避免把 * 当成层级的一部分。
func KeyCandidates(subject string) []string {
	if i := strings.IndexAny(subject, "*?["); i >= 0 {
		subject = strings.TrimSuffix(subject[:i], ":")
	}
	if subject == "" {
		return []string{"*"}
	}

	out := []string{subject}
	parts := strings.Split(subject, ":")
	for i := len(parts) - 1; i > 0; i-- {
		prefix := strings.Join(parts[:i], ":")
		out = append(out, prefix+":*", prefix)
	}
	out = append(out, "*")
	return out
}
