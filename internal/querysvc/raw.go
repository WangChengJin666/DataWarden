package querysvc

import (
	"fmt"
	"strings"

	"github.com/opensourceprj/datawarden/internal/adapter"
)

// 本文件把 Mongo / Redis 查询里「与 HTTP 无关」的那部分抽出来。
//
// 为什么抽：网页侧（*gin.Context）与 MCP 侧（标准 context）是两条入口，
// 但它们的**判定与执行必须完全一致**。「各写一份」是历史上反复出问题的地方
// （Mongo 回滚生成与解析对不上、Redis 快照与执行用的 db 不一致）。
// 所以凡是有两条入口的能力，都收成一个纯函数，两边都调它。

// NormalizeMongoInput 把两种输入形式归一成 (collection, op, args)。
//
// 形式二（原生命令）优先：写了命令行就按命令行解析，避免与集合字段
// 混用产生歧义。这与 httpapi.mongo_handler 原来的行为完全一致，
// 注意 args 的形态——集合+过滤那条会包一层括号，原生命令那条不会。
func NormalizeMongoInput(collection, filter, command string) (col, op, args string, err error) {
	cmd := strings.TrimSpace(command)
	if cmd != "" {
		q, perr := adapter.ParseMongoQuery(cmd)
		if perr != nil {
			return "", "", "", perr
		}
		return q.Collection, q.Op, q.Args, nil
	}

	collection = strings.TrimSpace(collection)
	if collection == "" {
		return "", "", "", fmt.Errorf("collection field is required")
	}
	filter = strings.TrimSpace(filter)
	if filter == "" {
		filter = "{}"
	}
	// 只允许对象字面量：不接受把任意语句塞进 filter
	if !strings.HasPrefix(filter, "{") {
		return "", "", "", fmt.Errorf("filter must be a JSON object")
	}
	return collection, "find", "(" + filter + ")", nil
}

// RedisSubject 返回用于鉴权的那个字符串：key 优先，其次 pattern。
// 两者都空时返回空串，由调用方报参数错误。
func RedisSubject(key, pattern string) string {
	if key != "" {
		return key
	}
	return pattern
}
