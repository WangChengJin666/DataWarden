package httpapi

import (
	"context"
	"log"
	"sync/atomic"
	"time"

	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// mcpRecorder 是 MCP 审计上报的包级依赖，与 auditDeps / notifyDeps 同一形态。
//
// 为什么不用 auditEventCtx：那条路径的入参是 *gin.Context（要取 ClientIP 与
// User-Agent），而 MCP 工具只有标准 context。为了不让每个工具都伪造一个
// gin.Context（那会掩盖「这里其实没有 gin 上下文」的事实，也会让 c.ClientIP()
// 悄悄返回空），单独开一条只依赖标准 context 的上报路径。
type mcpRecorder struct {
	auditor querysvc.Auditor
}

var mcpRecorderDeps atomic.Pointer[mcpRecorder]

// setMCPRecorder 在装配时调用一次。
func setMCPRecorder(a querysvc.Auditor) {
	mcpRecorderDeps.Store(&mcpRecorder{auditor: a})
}

// mcpAuditTimeout 是写一条 mcp.call 审计的预算。
// 请求可能在工具返回后立即结束，所以用自己的短超时，不跟随请求 ctx。
const mcpAuditTimeout = 3 * time.Second

// recordMCPCall 写一条 mcp.call 审计。
//
// 必须吞掉错误与 panic：它在工具执行**之后**调用，此时查询或建单可能已经生效，
// 任何冒泡成 500 的异常都会让调用方（模型）以为没成功而重试——
// 对建单来说就是重复开单。
func recordMCPCall(uid int64, username, role, tool string,
	ok bool, elapsedMs int64, errText string, datasourceID int64) {
	dep := mcpRecorderDeps.Load()
	if dep == nil || dep.auditor == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("mcp.call audit: recovered panic (ignored): %v", r)
		}
	}()

	// 能定位到数据源的调用挂 datasource，不涉及具体数据源的（list_datasources）
	// 挂 token 维度——两种都用上才能回答「这个令牌干了什么」。
	object, objectType, objectID := "system", "token", int64(0)
	if datasourceID > 0 {
		object, objectType, objectID = "datasource:"+itoaInt64(datasourceID), "datasource", datasourceID
	}
	detail := map[string]any{
		"tool":       tool,
		"ok":         ok,
		"elapsed_ms": elapsedMs,
		"source":     "mcp",
	}
	if errText != "" {
		detail["error"] = errText
	}
	actx, cancel := context.WithTimeout(context.Background(), mcpAuditTimeout)
	defer cancel()
	if err := dep.auditor.Record(actx, querysvc.AuditEvent{
		ActorID:    uid,
		ActorName:  username,
		ActorRole:  role,
		Action:     "mcp.call",
		Object:     object,
		ObjectType: objectType,
		ObjectID:   objectID,
		Detail:     detail,
	}); err != nil {
		log.Printf("mcp.call audit write failed: %v", err)
	}
}
