package mcp

import "regexp"

// 下面几条规则针对的是**目标库返回的原生报错**。这类报错里常带库名、表名、
// 主机与端口——它们对修语法没用，对探测目标库结构很有用。
//
// 但也不能一句话不说：模型需要看到「near 'FORM users'」才能自我修正。
// 所以策略是「去标识、留语法提示」，而不是整段替换成一句话。
var (
	// 'shop.orders_x' 或 "public.orders" 或 `db`.`tbl` 这类限定名
	reQuotedQualified = regexp.MustCompile("('[^']*\\.[^']*'|\"[^\"]*\\.[^\"]*\"|`[^`]*`\\.`[^`]*`)")
	// Table 'xxx' doesn't exist / relation "xxx" does not exist
	reTableRef = regexp.MustCompile(`(?i)(table|relation|collection|database|schema)\s+('[^']*'|"[^"]*")`)
	// 10.1.2.3:3306
	reHostPort = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}:\d{1,5}\b`)
	// 裸 IP
	reBareIP = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)
	// password=xxx / pwd: xxx
	reSecret = regexp.MustCompile(`(?i)(password|passwd|pwd)\s*[=:]\s*\S+`)
)

// redactNativeError 把目标库的原生报错处理成「可以给模型看」的文本。
//
// 保留：错误码、near/at 提示、动词短语（does not exist / syntax error）。
// 遮蔽：库名表名、主机端口、凭据。
func redactNativeError(s string) string {
	if s == "" {
		return ""
	}
	out := reSecret.ReplaceAllString(s, "$1=***")
	out = reHostPort.ReplaceAllString(out, "***")
	out = reBareIP.ReplaceAllString(out, "***")
	out = reQuotedQualified.ReplaceAllString(out, "'…'")
	out = reTableRef.ReplaceAllString(out, "$1 '…'")
	return out
}
