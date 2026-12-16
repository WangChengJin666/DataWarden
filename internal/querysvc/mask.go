package querysvc

import (
	"strings"

	"github.com/opensourceprj/datawarden/internal/adapter"
)

// QueryResult 是 adapter 结果集的别名，便于在 service 层直接使用。
type QueryResult = adapter.QueryResult

// MaskRule 定义一类列的脱敏方式，按列名关键字匹配。
type MaskRule struct {
	// ColumnKeywords 命中任一关键字即套用该规则（小写比较）。
	ColumnKeywords []string
	// Apply 接收原值，返回脱敏结果。
	Apply func(string) string
}

// Rules 是一组有序的脱敏规则。先匹配先生效。
type Rules []MaskRule

// DefaultRules 返回结果脱敏规则。
//
// **当前返回空规则集**：按需求「查询结果不再自动脱敏，所有字段原文显示」，
// SQL / MongoDB 的网页查询、导出 Excel 与 MCP 共用同一套 Rules，一并切到
// 「不脱敏」。脱敏机制本身保留（Rules / Mask / MaskResult 仍在），
// 将来要恢复字段级脱敏时只需在这里补规则，调用点不用动；
// 恢复时须同步更新 `web/src/pages/QueryPage.tsx` 的查询规则提示与
// `internal/mcp/server.go` 的 query_sql 描述（它们此前承诺了自动脱敏）。
//
// 原来的规则（phone/mobile/tel、id_card/identity/cert_no、email/mail、
// bank/card_no/account_no，按列名关键字匹配）已随本次需求清空。
func DefaultRules() Rules {
	return nil
}

// Mask 对单个值按列名套用规则。未命中任何规则、或规则集为空时原值返回。
func (r Rules) Mask(column, value string) string {
	if value == "" {
		return value
	}
	lc := strings.ToLower(column)
	for _, rule := range r {
		for _, kw := range rule.ColumnKeywords {
			if strings.Contains(lc, kw) {
				return rule.Apply(value)
			}
		}
	}
	return value
}

// MaskResult 就地脱敏整个结果集。对行比列短的情况安全跳过。
// 规则集为空时什么都不做（DefaultRules 当前为空，结果全部原文返回）。
func (r Rules) MaskResult(res *QueryResult) {
	if res == nil || len(r) == 0 {
		return
	}
	for rowIdx, row := range res.Rows {
		for colIdx, col := range res.Columns {
			if colIdx >= len(row) {
				break
			}
			s, ok := row[colIdx].(string)
			if !ok {
				continue
			}
			res.Rows[rowIdx][colIdx] = r.Mask(col, s)
		}
	}
}

// maskKeep 返回一个"保留前 head 位与后 tail 位、中间打星"的脱敏函数。
// 值过短时整体打星，避免保留部分反而泄露信息。
func maskKeep(head, tail int) func(string) string {
	return func(v string) string {
		runes := []rune(v)
		if len(runes) <= head+tail {
			return "***"
		}
		return string(runes[:head]) + strings.Repeat("*", len(runes)-head-tail) + string(runes[len(runes)-tail:])
	}
}

// maskEmail 保留本地部分前 2 位与完整域名。
//
// 当前未被 DefaultRules 引用（规则集已清空），保留供将来恢复字段级脱敏时用；
// 在此之前它不产生任何脱敏效果。
func maskEmail(v string) string {
	at := strings.IndexByte(v, '@')
	if at <= 0 {
		return "***"
	}
	local := v[:at]
	if len(local) <= 2 {
		return "**" + v[at:]
	}
	return local[:2] + "***" + v[at:]
}
