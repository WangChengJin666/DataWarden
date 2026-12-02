package redisq

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Redis 数据变更用的命令白名单与执行器。
//
// 为什么变更不再复用查询通道：query.go 的 Client 刻意**只暴露只读方法**
// （safety_test.go 用 AST 扫描守着），那是「查询永不能写」的产品红线。
// 变更走这里，白名单逐条核对命令名——不是「拒绝黑名单里的写命令」，
// 而是「只放行这里列出的命令」，Redis 每次新增命令都不会静默地变成可写。
//
// 一条工单对应一段命令清单（每行一条命令，shell 写法），按顺序执行、遇错即停。
// 与 SQL 一张工单一条语句不同：Redis 的「一次业务变更」常常本来就是多个命令
// （DEL + HSET 重建一个对象），要求用户拆成多张工单只会让批次顺序更难维护。
// 但这不等于原子：中途失败时前面已经生效，靠自动回滚按顺序撤。

// 变更执行相关的哨兵错误。
var (
	// ErrWriteUnsupported 表示命令不在变更白名单内（或语法无法解析）。
	ErrWriteUnsupported = errors.New("redis command is not allowed in a change ticket")
	// ErrReadOnlyAccount 表示数据源账号没有任何写权限（ACL 拒绝 / NOAUTH）。
	ErrReadOnlyAccount = errors.New("redis account has no write privilege")
	// ErrForbiddenCommand 表示命令本身被产品禁止（FLUSHALL / CONFIG 等）。
	ErrForbiddenCommand = errors.New("redis command is forbidden")
)

// RedisCommand 是一条解析后的命令。
type RedisCommand struct {
	// Name 是大写命令名。
	Name string
	// Args 是命令名之后的参数（已按 shell 规则拆分）。
	Args []string
	// Line 是原文，用于展示与回滚（回滚直接发原文即可，白名单已校验过）。
	Line string
}

// redisWriteCommands 是变更工单允许执行的命令白名单。
//
// 只收「改哪个 key 一眼可见」的命令：回滚靠执行前对**这些 key** 采集快照、
// 执行后重建原值（见 rollback.go）。所以「一次改多个 key」的命令全部不收：
// MSET 的 key 与值交错出现，容易只记到一半；SORT ... STORE 的目标 key 在选项里，
// 解析错一位回滚就会漏掉一个 key——漏掉的表现是「回滚成功但那些 key 还是新值」，
// 比直接拒绝危险得多。
var redisWriteCommands = map[string]bool{
	"SET":       true, // SET key value [EX/PX/KEEPTTL]：恢复成原值 + 原 TTL；界面改值时用 KEEPTTL 保住毫秒级原 TTL
	"SETEX":     true,
	"PSETEX":    true,
	"SETNX":     true, // 真正写入时才需要回滚（没写进去的话原状态没变）
	"GETSET":    true,
	"GETDEL":    true,
	"APPEND":    true,
	"INCR":      true, // 数值增减：回滚按「原值恢复」而不是反向 DECR（避免溢出 / 类型漂移）
	"DECR":      true,
	"INCRBY":    true,
	"DECRBY":    true,
	"HSET":      true,
	"HSETNX":    true,
	"HMSET":     true,
	"HDEL":      true,
	"HINCRBY":   true,
	"LPUSH":     true,
	"RPUSH":     true,
	"LPOP":      true,
	"RPOP":      true,
	"LSET":      true,
	"LREM":      true,
	"SADD":      true,
	"SREM":      true,
	"ZADD":      true,
	"ZREM":      true,
	"DEL":       true,
	"UNLINK":    true,
	"EXPIRE":    true,
	"PERSIST":   true,
	"RENAME":    true,
	"RENAMENX":  true,
	"EXPIREAT":  true,
	"PEXPIRE":   true,
	"PEXPIREAT": true,
}

// redisMultiKeyCommands 是「一次写多个 key」的命令：白名单里不收，
// 这里单独列出来只为给出可读的提示（用户会想到用 MSET 批量写）。
var redisMultiKeyCommands = map[string]string{
	"MSET":     "MSET 一次写多个 key，回滚清单容易漏掉其中的 key。请拆成多条 SET",
	"MSETNX":   "MSETNX 一次写多个 key，回滚清单容易漏掉其中的 key。请拆成多条 SETNX",
	"BITOP":    "BITOP 会写入目标 key 且源 key 与目标 key 交错，回滚容易漏。请拆成 GET + SETBIT 类操作",
	"PFMERGE":  "PFMERGE 会写入目标 key，且 HyperLogLog 不支持快照还原",
	"PFADD":    "HyperLogLog 不支持快照还原（内部结构不可读回），无法回滚",
	"SETBIT":   "位图不支持快照还原（整段二进制不可读回），请改用 SET 写入完整值",
	"SETRANGE": "SETRANGE 只改一段字节，快照无法精确还原被改的范围",
	"COPY":     "COPY 与目标 key 的交错无法从命令本身判定，请改用 SET 写目标",
	"SORT":     "SORT 带 STORE 会写入目标 key，请直接写目标 key",
}

// redisForbiddenCommands 是即便在白名单里也一律拒绝的命令。
//
// 它们要么清空整库（回滚无从谈起），要么改服务端配置、触发脚本执行，
// 已经超出「改数据」的范围。
var redisForbiddenCommands = map[string]bool{
	"FLUSHALL":  true,
	"FLUSHDB":   true,
	"CONFIG":    true,
	"SHUTDOWN":  true,
	"DEBUG":     true,
	"SCRIPT":    true,
	"FUNCTION":  true,
	"EVAL":      true,
	"EVALSHA":   true,
	"CLUSTER":   true,
	"MIGRATE":   true,
	"RESTORE":   true,
	"SWAPDB":    true,
	"FAILOVER":  true,
	"REPLICAOF": true,
	"SLAVEOF":   true,
}

// ReadOnlyCommands 是变更清单里明确不允许出现的只读命令。
//
// 单独列出来是为了给出可读的提示：用户把 GET 写进变更清单时，
// 说「只能在变更工单里写 SET / HSET 这类修改命令」比说「命令不合法」有用。
var redisReadOnlyCommands = map[string]bool{
	"GET": true, "MGET": true, "HGET": true, "HGETALL": true, "LRANGE": true,
	"SMEMBERS": true, "ZRANGE": true, "SCAN": true, "KEYS": true, "TYPE": true,
	"TTL": true, "PTTL": true, "EXISTS": true, "INFO": true, "DBSIZE": true,
}

// ParseRedisScript 把一段命令清单解析成命令列表。空行与 `#` 注释行被忽略。
func ParseRedisScript(script string) ([]RedisCommand, error) {
	var out []RedisCommand
	for _, raw := range strings.Split(script, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		args, err := SplitArgs(stripInlineComment(line))
		if err != nil {
			return nil, err
		}
		if len(args) == 0 {
			continue
		}
		name := strings.ToUpper(args[0])
		if redisForbiddenCommands[name] {
			return nil, fmt.Errorf("%w: %s 会清空数据或修改服务配置，不允许出现在变更工单里", ErrForbiddenCommand, name)
		}
		if reason, multi := redisMultiKeyCommands[name]; multi {
			return nil, fmt.Errorf("%w: %s", ErrWriteUnsupported, reason)
		}
		if redisReadOnlyCommands[name] {
			return nil, fmt.Errorf("%w: %s 是只读命令，变更工单只能写 SET / HSET / DEL 这类修改命令", ErrWriteUnsupported, name)
		}
		if !redisWriteCommands[name] {
			return nil, fmt.Errorf("%w: %s", ErrWriteUnsupported, name)
		}
		if err := checkRedisArity(name, args[1:]); err != nil {
			return nil, err
		}
		out = append(out, RedisCommand{Name: name, Args: args[1:], Line: line})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("变更命令不能为空")
	}
	return out, nil
}

// checkRedisArity 做最基本的个数校验，把「少写一个参数」在提交时就拦下来。
//
// 不做完整的类型校验：那是服务端的事，做一份半吊子的类型检查只会让
// 合法的边界写法（SET key val EX 60 NX）被误拒。
func checkRedisArity(name string, args []string) error {
	need := func(n int, hint string) error {
		if len(args) < n {
			return fmt.Errorf("%s 需要至少 %d 个参数：%s", name, n, hint)
		}
		return nil
	}
	switch name {
	case "SET":
		return need(2, "SET key value")
	case "SETEX", "PSETEX":
		return need(3, "SETEX key seconds value")
	case "SETNX", "GETSET", "APPEND", "HSETNX":
		return need(2, name+" key ...")
	case "LSET":
		// 不是 2 个：LSET 必须 key index value 三个。之前和 SETNX 并在一组，
		// `LSET k 0` 能过 arity 校验，要等执行到 Redis 才报参数个数错误——
		// 那时前面的命令可能已经生效，回滚要多撤一条。
		return need(3, "LSET key index value")
	case "GETDEL", "INCR", "DECR", "PERSIST":
		return need(1, name+" key")
	case "INCRBY", "DECRBY", "HINCRBY", "EXPIRE", "PEXPIRE", "EXPIREAT", "PEXPIREAT":
		return need(2, name+" key 数值")
	case "HDEL", "SADD", "SREM", "ZREM":
		return need(2, name+" key 成员")
	case "HMSET":
		if len(args) < 3 || len(args)%2 == 0 {
			return fmt.Errorf("HMSET 需要 key 加成对的 field value")
		}
	case "LPUSH", "RPUSH":
		return need(2, "LPUSH key element")
	case "LPOP", "RPOP":
		return need(1, name+" key")
	case "LREM":
		return need(3, "LREM key count element")
	case "ZADD":
		return need(3, "ZADD key score member")
	case "DEL", "UNLINK":
		return need(1, "DEL key")
	case "RENAME", "RENAMENX":
		return need(2, name+" 源 key 目标 key")
	}
	return nil
}

// stripInlineComment 去掉行尾 ` #` 之后的注释。
//
// 只认「前面是空白的 #」：Redis 的 key 里允许出现 #，
// `SET a#b 1` 不是注释。单引号 / 双引号内的 # 也不当注释——
// 那要等拆参数之后才知道，所以这里只在引号外、且前一个字符是空白时才截断。
func stripInlineComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			if c == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '#' && i > 0 && (line[i-1] == ' ' || line[i-1] == '\t'):
			return strings.TrimSpace(line[:i])
		}
	}
	return line
}

// SplitArgs 按 shell 规则拆分一行命令：空格分隔，单 / 双引号包裹，
// 双引号内支持 \n \t \\ \" 转义。
//
// 自定义而不直接用 strings.Fields：值里带空格的 JSON（`SET k '{"a": 1}'`）
// 是最常见的写法，按空白切会把一个值拆成多段。
func SplitArgs(line string) ([]string, error) {
	var (
		out   []string
		cur   strings.Builder
		quote byte
		n     = len(line)
		has   bool
	)
	flush := func() {
		if has {
			out = append(out, cur.String())
			cur.Reset()
			has = false
		}
	}
	for i := 0; i < n; i++ {
		c := line[i]
		switch {
		case quote == '"':
			if c == '\\' && i+1 < n {
				i++
				switch line[i] {
				case 'n':
					cur.WriteByte('\n')
				case 't':
					cur.WriteByte('\t')
				case 'r':
					cur.WriteByte('\r')
				default:
					cur.WriteByte(line[i])
				}
				continue
			}
			if c == '"' {
				quote = 0
				continue
			}
			cur.WriteByte(c)
		case quote == '\'':
			// 单引号内一律按字面，与 shell 一致（Redis CLI 同样不支持 \ 转义）
			if c == '\'' {
				quote = 0
				continue
			}
			cur.WriteByte(c)
		case c == '"' || c == '\'':
			quote = c
			has = true
		case c == ' ' || c == '\t' || c == '\r':
			flush()
		default:
			cur.WriteByte(c)
			has = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("命令里有未闭合的引号：%s", line)
	}
	flush()
	return out, nil
}

// CommandArgs 返回命令与参数拼成的字符串切片（用于 go-redis 的 Do）。
func (c RedisCommand) CommandArgs() []string {
	out := make([]string, 0, len(c.Args)+1)
	out = append(out, c.Name)
	out = append(out, c.Args...)
	return out
}

// WriteProber 探测 Redis 账号是否有写权限。
//
// 判据是 ACL 的 `+@write`：Redis 6+ 每个账号都有一套权限规则，
// GETUSER 返回的 commands 字段是 `-@all +@read +@write` 这种形式。
// 「没有任何 + 项」说明账号无权限（或尚未认证），按只读处理。
//
// 为什么解析 GETUSER 而不是真的写一个探针 key：写探针本身要选一个可能
// 撞上业务命名的 key，还要处理 TTL 与恢复，代价与风险都不划算。
// 这里只是**申请时**的提前拦截：ACL 随时可能被改，最终裁决仍然是执行失败。
func (c *Client) WriteProber(ctx context.Context) error {
	if c == nil || c.rdb == nil {
		// 连接没装配：没有 ACL 可查，放行由执行结果兜底（与下面「查不到 ACL」同一个口径）。
		return nil
	}
	username := c.rdb.Options().Username
	if username == "" {
		// 未配置用户名时走 AUTH <password>（default 账号），没有 ACL 可查：
		// 放行，由执行结果兜底。
		return nil
	}
	info, err := c.rdb.Do(ctx, "ACL", "WHOAMI").Result()
	if err != nil {
		return fmt.Errorf("acl whoami: %w", err)
	}
	if s, ok := info.(string); ok && s == "default" {
		return nil
	}
	// 有 ACL 用户：读命令列表判断是否含写命令。
	raw, err := c.rdb.Do(ctx, "ACL", "LIST").Result()
	if err != nil {
		// ACL 命令被禁用（权限不足）时无法判断，放行由执行兜底。
		return nil
	}
	lines, _ := raw.(string)
	allowed := aclListAllowsWrite(lines, username)
	if !allowed {
		return ErrReadOnlyAccount
	}
	return nil
}

// aclListAllowsWrite 在 `ACL LIST` 的输出里找到该用户，判断其命令规则是否包含写权限。
//
// 输出形如：
//
//	user alice on #abcdef... ~* &* +@all -@dangerous
//	user bob on ... -@all +@read +@write
//
// 规则是从左到右覆盖的：`+@all -@write` 最终没有任何写权限，
// 所以必须**顺序扫描**到最后一个与写相关的规则，而不是「出现过 +@write 就算」。
func aclListAllowsWrite(list, username string) bool {
	for _, line := range strings.Split(list, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "user" || fields[1] != username {
			continue
		}
		allow := false
		for _, f := range fields[2:] {
			switch {
			case f == "+@write" || f == "+@all":
				allow = true
			case f == "-@write" || f == "-@all":
				allow = false
			}
		}
		return allow
	}
	// 找不到该用户：ACL LIST 看不到别人的账号（无 admin 权限），
	// 无法判断，放行由执行兜底。
	return true
}

// Executor 在固定的 db 上执行变更命令清单。
type Executor struct {
	Client *Client
}

// NewExecutor 构造变更执行器。
func NewExecutor(c *Client) *Executor { return &Executor{Client: c} }

// ExecResult 是一次命令执行的汇总。
type ExecResult struct {
	// Applied 是已执行的命令条数（遇错即停时小于清单长度）。
	Applied int
	// Affected 是受影响的行 / 元素数（各命令返回值之和，尽力而为）。
	Affected int64
}

// Exec 按顺序执行命令清单，遇错即停。
//
// 每个命令单独取结果而不是包 MULTI/EXEC：事务里一条命令报错不会中止后续命令，
// 出问题时更难说清「执行到哪了」。逐条执行 + 遇错即停能让失败位置明确，
// 回滚也只需要撤前面已经生效的那几条。
func (e *Executor) Exec(ctx context.Context, cmds []RedisCommand) (ExecResult, error) {
	var res ExecResult
	for i, c := range cmds {
		v, err := e.Client.rdb.Do(ctx, toAnySlice(c.CommandArgs())...).Result()
		if err != nil {
			return res, fmt.Errorf("第 %d 条 %s: %w", i+1, c.Name, err)
		}
		res.Applied = i + 1
		res.Affected += redisAffected(v)
	}
	return res, nil
}

// redisAffected 从命令返回值里取「影响的数量」，取不到按 0。
func redisAffected(v any) int64 {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0
		}
		return n
	case string:
		// INCR 的返回值是写入后的值，不是影响行数；按 1 记。
		if _, err := strconv.ParseInt(n, 10, 64); err == nil {
			return 1
		}
	}
	return 0
}

// toAnySlice 把 []string 转成 []any，go-redis 的 Do 要求后者。
func toAnySlice(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

// queryCommands 是只读探测用的一小撮命令，供执行前采集前置状态使用。
// 单独成表是为了让「读了什么」一眼可见，而不是到处散落 Do("TYPE", ...)。
//
// LLEN / SCARD / ZCARD 是工单取值接口算元素总数用的（Fetch 的元素列表被
// maxItemsPerCollection 截断，界面要告诉用户「共 N 个，只展示前 1000 个」）。
// 只加这三个：白名单每加一项就多一处要复核的面，HLEN / XLEN 之类没需求不加。
var queryCommands = map[string]bool{
	"TYPE": true, "GET": true, "HGETALL": true, "LRANGE": true,
	"SMEMBERS": true, "ZRANGE": true, "TTL": true, "PTTL": true, "EXISTS": true,
	"LLEN": true, "SCARD": true, "ZCARD": true,
}

// Read 执行一条只读探测命令（仅供执行前采集前置状态，不接受用户输入的命令名）。
func (c *Client) Read(ctx context.Context, name string, args ...string) (any, error) {
	if c == nil || c.rdb == nil {
		// 连接没装配（测试替身 / 配置缺失）：不能在这里 panic，
		// 由调用方按「读不到原值」处理（见 redisq.Snapshot）。
		return nil, fmt.Errorf("redis connection is not configured")
	}
	n := strings.ToUpper(name)
	if !queryCommands[n] {
		return nil, fmt.Errorf("read: command %s is not allowed", n)
	}
	return c.rdb.Do(ctx, toAnySlice(append([]string{n}, args...))...).Result()
}
