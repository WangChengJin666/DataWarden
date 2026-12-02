package redisq

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// 自动回滚：执行前采集命令涉及 key 的**前置状态**，执行成功后据此生成撤销命令。
//
// 为什么按 key 全量快照而不是命令级逆操作：Redis 的值类型可能被命令改变
// （SET 覆盖一个 hash，INCR 把字符串变成另一个数字），命令级逆操作要处理
// 类型漂移、元素顺序、TTL 丢失等一堆边界。快照 + 重建只有一条规则：
// **把 key 恢复成我动它之前的样子**，对所有命令都成立。
//
// 代价是被删掉的 list / zset 整体进快照（上限 MaxSnapshotElements 个元素）：
// 超出上限时如实告警「这一条无法自动回滚」，而不是生成一段不完整的恢复命令——
// 那会让 DBA 误以为点一下就能撤回。

// MaxSnapshotElements 是单个集合类型 key 快照的元素上限。
//
// 取 1000 与查询侧 maxItemsPerCollection 一致：变更多半是改几个字段或删小对象，
// 几千个元素的 list 整体重建既慢又不安全（重建期间的写入会丢）。
const MaxSnapshotElements = 1000

// TTLKind 表示原 key 的过期语义。
//
// Deprecated: **不要再用它判分支**，改成看 TTLMs / TTLSeconds 哪个 > 0。
//
// 原因：历史上这个枚举的第二项叫 TTLSeconds（值 1），改成毫秒后第二项叫 TTLMs，
// 数值仍是 1。库里存的老快照 {"ttl_kind":1,"ttl_seconds":300} 反序列化后
// TTLKind 恰好等于 TTLMs、而 TTLMs 字段是 0——按枚举判分支会把历史工单的
// 「恢复 300 秒过期」变成「永不过期」。
//
// 现在保留它只为两件事：让旧 JSON 能原样读进来（多一个字段不影响解码），
// 以及让 Snapshot 写出的快照形状与历史一致、便于对照排查。
type TTLKind int

const (
	// TTLNone：key 不过期，或原本不存在（新建的 key 回滚时应删除）。
	TTLNone TTLKind = iota
	// TTLMs：带过期时间，值为剩余毫秒数。仅用于标记，判分支请看 TTLMs 字段。
	TTLMs
)

// RedisSnapshot 是一个 key 的前置状态。
type RedisSnapshot struct {
	Key string `json:"key"`
	// Type 是原来的类型：string / hash / list / set / zset / none（原本不存在）。
	Type string `json:"type"`
	// Value 是 string 的原值（Type=string）。base64，避免二进制与换行破坏落库。
	Value string `json:"value,omitempty"`
	// ValueEncoding 标明 Value 是否是二进制（binary 时前端只展示大小）。
	ValueBinary bool `json:"value_binary,omitempty"`
	// Fields 是 hash 的字段（Type=hash）。
	Fields map[string]string `json:"fields,omitempty"`
	// Items 是 list / set / zset 的元素（zset 为 "member:score"）。
	Items []string `json:"items,omitempty"`
	// Truncated 表示元素数超出上限，**这一条无法自动回滚**。
	Truncated bool `json:"truncated,omitempty"`
	// TTLKind / TTLMs 记录原过期时间。
	TTLKind TTLKind `json:"ttl_kind"`
	// TTLMs 是剩余毫秒数（TTLMs 时有效）。
	TTLMs int64 `json:"ttl_ms,omitempty"`
	// TTLSeconds 是历史快照字段（毫秒精度上线前写入的）。
	//
	// 保留它是因为库里已经存了按这个字段生成的快照，删掉字段会让老工单回滚不了。
	// 注意：**BuildRollback 按「哪个字段 > 0」判分支，不看 TTLKind**——
	// 旧枚举 TTLSeconds 与新的 TTLMs 数值都是 1，看枚举会把历史快照判错。
	TTLSeconds int64 `json:"ttl_seconds,omitempty"`
}

// Exists 表示 key 在执行前是存在的。
func (s RedisSnapshot) Exists() bool { return s.Type != "" && s.Type != "none" }

// SnapshotKeys 采集一组 key 的前置状态，按 key 排序去重以保证输出稳定。
//
// **单个 key 采集失败不能中断整次采集**（fail-closed）：以前是遇错直接返回 err，
// 调用方（changesvc.SnapshotChange）于是拿到「没有快照」+ 一句告警，回滚语句为空，
// 工单照样能提交——若那张工单还有别的 key 采集成功过，回滚就只剩「新建 key 的 DEL」
// 这一半。现在把失败的那一条记成 Truncated（BuildRollback 会为它出告警、不生成任何命令），
// 其余 key 的快照照常返回，由调用方判断整单还能不能回滚。
//
// 但「客户端没装配」（c == nil / c.rdb == nil）不是单 key 失败，而是整次采集都做不了：
// 这时返回 error 而不是一堆 unknown 快照——调用方会把它翻译成「连不上、没有自动回滚」，
// 与「个别 key 读不到」分开报，用户才知道该去查连接还是拆工单。
func (c *Client) SnapshotKeys(ctx context.Context, keys []string) ([]RedisSnapshot, error) {
	if c == nil || c.rdb == nil {
		// 客户端没装配：整次采集都做不了，如实报错。
		return nil, fmt.Errorf("redis connection is not configured")
	}
	seen := map[string]bool{}
	out := make([]RedisSnapshot, 0, len(keys))
	for _, k := range keys {
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		s, err := c.Snapshot(ctx, k)
		if err != nil {
			// 读不到原值：按「快照不可用」落一条，让回滚生成阶段如实告警并拒绝这条的回滚。
			out = append(out, RedisSnapshot{Key: k, Type: "unknown", Truncated: true})
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// Snapshot 采集单个 key 的前置状态。
//
// 任何一种类型读不到元素时都**返回错误**，不能「吞掉错误、留下空 Items」：
// BuildRollback 把空 Items 当成「这个集合本来就是空的」，生成的 DEL 会被当成
// 完整的回滚——回滚一执行就把整个 key 删了，原内容再也回不来。
// 读不到就说读不到，由调用方（SnapshotKeys）落成 Truncated，回滚阶段如实告警。
func (c *Client) Snapshot(ctx context.Context, key string) (RedisSnapshot, error) {
	if c == nil || c.rdb == nil {
		return RedisSnapshot{}, fmt.Errorf("redis connection is not configured")
	}
	s := RedisSnapshot{Key: key, Type: "none"}
	typ, err := c.Read(ctx, "TYPE", key)
	if err != nil {
		return s, fmt.Errorf("type %s: %w", key, err)
	}
	s.Type, _ = typ.(string)
	if !s.Exists() {
		return s, nil
	}

	// 过期时间用 PTTL（毫秒）而不是 TTL（秒）：
	// TTL 对「剩 0.6 秒」返回 0，而下面的判据是 n > 0，于是被当成「没有过期时间」，
	// 回滚就会发 PERSIST —— 把一个马上过期的 key 变成永不过期。
	// 毫秒精度下 600 就是 600，不会退化成「无 TTL」。
	//
	// 仍然是 -1 表示永不过期、-2 表示 key 不存在（刚被并发删掉）。
	if v, err := c.Read(ctx, "PTTL", key); err == nil {
		if n, ok := v.(int64); ok && n > 0 {
			s.TTLKind, s.TTLMs = TTLMs, n
		}
	}

	switch s.Type {
	case "string":
		v, err := c.Read(ctx, "GET", key)
		if err != nil {
			return s, fmt.Errorf("get %s: %w", key, err)
		}
		raw, _ := v.(string)
		s.Value = base64.StdEncoding.EncodeToString([]byte(raw))
		s.ValueBinary = !isText([]byte(raw))
	case "hash":
		v, err := c.Read(ctx, "HGETALL", key)
		if err != nil {
			return s, fmt.Errorf("hgetall %s: %w", key, err)
		}
		s.Fields = toStringMap(v)
		// 读回来是空：要么 hash 真是空的（Redis 里空的 hash 会被自动删除，所以基本不可能），
		// 要么返回值解析失败。两种情况都不能声称「能还原」，按不可回滚处理。
		if len(s.Fields) == 0 {
			return s, fmt.Errorf("hgetall %s: 读不到字段（返回值为空或无法解析）", key)
		}
		if len(s.Fields) > MaxSnapshotElements {
			s.Truncated = true
			s.Fields = nil
		}
	case "list":
		v, err := c.Read(ctx, "LRANGE", key, "0", strconv.Itoa(MaxSnapshotElements))
		if err != nil {
			return s, fmt.Errorf("lrange %s: %w", key, err)
		}
		s.Items = toStringSlice(v)
		// TYPE 说是 list、LRANGE 却读不到元素：不能当成「空 list」——那会让回滚只发一个 DEL。
		if len(s.Items) == 0 {
			return s, fmt.Errorf("lrange %s: 读不到元素（返回值为空或无法解析）", key)
		}
		s.Truncated = len(s.Items) >= MaxSnapshotElements
	case "set":
		v, err := c.Read(ctx, "SMEMBERS", key)
		if err != nil {
			return s, fmt.Errorf("smembers %s: %w", key, err)
		}
		s.Items = toStringSlice(v)
		// 同上：空 set 在 Redis 里不存在，读空只可能是解析失败。
		// 这条曾经真的踩过：快照里 set 的元素丢了、Items 为空，BuildRollback 生成的
		// 回滚就只有 `DEL <key>`——DBA 一点回滚，整个 set 直接没了。
		if len(s.Items) == 0 {
			return s, fmt.Errorf("smembers %s: 读不到元素（返回值为空或无法解析）", key)
		}
		if len(s.Items) > MaxSnapshotElements {
			s.Items = nil
			s.Truncated = true
		}
	case "zset":
		v, err := c.Read(ctx, "ZRANGE", key, "0", strconv.Itoa(MaxSnapshotElements), "WITHSCORES")
		if err != nil {
			return s, fmt.Errorf("zrange %s: %w", key, err)
		}
		// **必须走带分数的解析**：Do("ZRANGE", ..., "WITHSCORES") 返回的是
		// `[][]interface{}{{"m", 1.5}, ...}`（每个元素是一对），不是扁平数组。
		// 按扁平数组切会得到 "[m 1.5]" 这种 garbage，回滚生成时切不出 score，
		// 轻则回滚语句残缺、重则整条判成不可回滚。
		s.Items, err = zsetItems(v)
		if err != nil {
			return s, fmt.Errorf("zrange %s: %w", key, err)
		}
		if len(s.Items) == 0 {
			return s, fmt.Errorf("zrange %s: 读不到元素（返回值为空或无法解析）", key)
		}
		s.Truncated = len(s.Items) >= MaxSnapshotElements
	default:
		// stream / bitmap / HLL / geo 等：不做快照，标记为不可回滚。
		s.Truncated = true
	}
	return s, nil
}

// KeysTouched 列出命令清单会涉及的 key（用于采集快照与鉴权）。
//
// 按命令逐个取「第一个参数」——Redis 的命令约定就是 key 在最前面。
// 保守地多取几个（比如 RENAME 取两个、DEL 取全部）比漏取安全：
// 漏取的 key 不会进快照，回滚就会把它落下。
func KeysTouched(cmds []RedisCommand) []string {
	var out []string
	for _, c := range cmds {
		switch c.Name {
		case "DEL", "UNLINK":
			out = append(out, c.Args...)
		case "RENAME", "RENAMENX":
			if len(c.Args) >= 2 {
				out = append(out, c.Args[0], c.Args[1])
			}
		default:
			if len(c.Args) > 0 {
				out = append(out, c.Args[0])
			}
		}
	}
	return out
}

// RollbackPlan 是自动生成的回滚结果。
type RollbackPlan struct {
	// Commands 是撤销命令（按恢复顺序），空表示生成失败。
	Commands []string
	// Warning 非空表示无法完全自动回滚，内容为给用户看的原因。
	Warning string
}

// BuildRollback 根据前置快照生成撤销命令。
//
// 规则只有一条：把每个 key 恢复成快照里的样子。
//   - 原本不存在 → DEL（新建的 key 撤掉）
//   - string → SET（原值）+ EXPIRE（原 TTL）
//   - hash → DEL + HSET 全量
//   - list / set / zset → DEL + RPUSH / SADD / ZADD 全量
//
// 集合类（hash / list / set / zset）的「全量」必须真的读到了元素：
// 读到 0 个元素时**整条 key 判为不可回滚**（只出告警、不生成 DEL）。历史上这里
// 生成的是裸 `DEL <key>`——快照采集曾经把 SMEMBERS 的返回值吞成空，回滚被当成
// 「完整还原」直接执行，一执行就把整个 key 删掉了。空集合在 Redis 里本就不存在
// （元素被删光时 key 自己会消失），所以「读到 0 个」只可能是快照不完整。
//
// 顺序上先 DEL 再重建：原类型可能与现在不同（SET 覆盖了 hash），
// 不先删掉会报 WRONGTYPE。
//
// 为什么不用 RESTORE 打 RDB：那要构造二进制 payload，出错时排查困难，
// 而且 RESTORE 已被产品禁止出现在变更清单里——回滚自己用会形成例外，
// 例外迟早会被误认为「用户也能用」。
func BuildRollback(snaps []RedisSnapshot) RollbackPlan {
	var (
		cmds []string
		warn []string
	)
	// incomplete 预判一遍「集合类快照没有元素」的情况：这些 key 一条命令都不生成，
	// 否则会先 DEL 一条、什么也不重建，等于把 key 删掉。
	incomplete := func(s RedisSnapshot) bool {
		if !s.Exists() || s.Truncated {
			return false
		}
		switch s.Type {
		case "hash":
			return len(s.Fields) == 0
		case "list", "set", "zset":
			return len(s.Items) == 0
		}
		return false
	}
	// 删除类命令放前面：先清掉现存状态再重建，避免类型冲突
	for _, s := range snaps {
		// Truncated 要在这里单独告警：下面重建循环的第一个分支只处理「不存在」，
		// 漏掉告警会让「无法自动回滚」变成一条静默的空清单。
		if s.Exists() && s.Truncated {
			warn = append(warn, fmt.Sprintf("%s（%s）内容过多或类型不支持快照", s.Key, s.Type))
			continue
		}
		if !s.Exists() || incomplete(s) {
			continue
		}
		switch s.Type {
		case "string", "hash", "list", "set", "zset":
			cmds = append(cmds, "DEL "+quoteKey(s.Key))
		}
	}
	for _, s := range snaps {
		if incomplete(s) {
			warn = append(warn, fmt.Sprintf("%s（%s）没有读到原内容", s.Key, s.Type))
			continue
		}
		if !s.Exists() || s.Truncated {
			// 原本不存在：上面没有 DEL，这里补一条——新建的 key 要删掉
			if !s.Exists() {
				cmds = append(cmds, "DEL "+quoteKey(s.Key))
			}
			continue
		}
		switch s.Type {
		case "string":
			raw, err := base64.StdEncoding.DecodeString(s.Value)
			if err != nil {
				warn = append(warn, s.Key+" 原值解码失败")
				continue
			}
			cmds = append(cmds, "SET "+quoteKey(s.Key)+" "+quoteArg(string(raw)))
		case "hash":
			args := []string{"HSET", quoteKey(s.Key)}
			for _, f := range sortedMapKeys(s.Fields) {
				args = append(args, quoteArg(f), quoteArg(s.Fields[f]))
			}
			cmds = append(cmds, strings.Join(args, " "))
		case "list":
			parts := []string{"RPUSH", quoteKey(s.Key)}
			for _, it := range s.Items {
				parts = append(parts, quoteArg(it))
			}
			cmds = append(cmds, strings.Join(parts, " "))
		case "set":
			parts := []string{"SADD", quoteKey(s.Key)}
			for _, it := range s.Items {
				parts = append(parts, quoteArg(it))
			}
			cmds = append(cmds, strings.Join(parts, " "))
		case "zset":
			parts := []string{"ZADD", quoteKey(s.Key)}
			for _, it := range s.Items {
				// 元素形态 "member:score"，按最后一个冒号切（member 可能含冒号）
				i := strings.LastIndex(it, ":")
				if i < 0 {
					continue
				}
				parts = append(parts, it[i+1:], quoteArg(it[:i]))
			}
			// member 全都切不出 score 时 ZADD 只剩 key：执行会报错，不能算作回滚
			if len(parts) < 3 {
				warn = append(warn, fmt.Sprintf("%s（zset）快照元素格式异常", s.Key))
				continue
			}
			cmds = append(cmds, strings.Join(parts, " "))
		}
		// 恢复原 TTL。用 PEXPIRE（毫秒）而不是 EXPIRE（秒）：
		//   1) 快照记的是剩余毫秒，秒级换算会丢精度；
		//   2) 更重要的是「剩 600 毫秒」换算成 0 秒，而 EXPIRE key 0 等价于 DEL，
		//      回滚会把 key 直接删掉。
		// PERSIST 处理「原来不过期、现在被 EXPIRE 设了过期」的情况。
		// 判据只用「哪个数值字段有值」，**不看 TTLKind**。
		//
		// 原因是枚举值撞车：毫秒精度上线前 TTLSeconds 的数值是 1，
		// 而新的 TTLMs 也是 1（都是从 TTLNone=0 往后数）。库里存的旧快照
		// {"ttl_kind":1,"ttl_seconds":300} 反序列化后 TTLKind==TTLMs 但 TTLMs==0，
		// 按枚举分支走会三个都不命中、落到 PERSIST —— 把历史工单的回滚
		// 从「恢复 300 秒过期」变成「永不过期」。
		//
		// 数值字段没有这个歧义：新快照只有 TTLMs>0，历史快照只有 TTLSeconds>0，
		// 两者互斥（Snapshot 的赋值语句保证）。
		switch {
		case s.TTLMs > 0:
			cmds = append(cmds, fmt.Sprintf("PEXPIRE %s %d", quoteKey(s.Key), s.TTLMs))
		case s.TTLSeconds > 0:
			// 历史快照（毫秒精度上线前写的）：只有秒数，退回 EXPIRE。
			// 这类快照的秒数一定 > 0（写入时判过 n > 0），不会出现 EXPIRE 0。
			cmds = append(cmds, fmt.Sprintf("EXPIRE %s %d", quoteKey(s.Key), s.TTLSeconds))
		case s.Exists():
			cmds = append(cmds, "PERSIST "+quoteKey(s.Key))
		}
	}
	// 去重：一条变更可能同时碰到「原 key 被删 + 同名 key 被新建」（DEL k 后 SET k），
	// 或 RENAME 的两端撞在同一个 key 上。同一个 key 连着两条 DEL 不算错，但回滚清单
	// 是给人审的，重复行只会让人怀疑清单是不是自己拼错了。
	cmds = dedupeKeepOrder(cmds)
	plan := RollbackPlan{Commands: cmds}
	if len(warn) > 0 {
		plan.Warning = "以下内容无法自动生成回滚：" + strings.Join(warn, "、") +
			"。请把这几条命令拆到单独的工单，或改用能还原的类型/命令"
	}
	return plan
}

// dedupeKeepOrder 去掉重复命令（保留首次出现的顺序）。
func dedupeKeepOrder(cmds []string) []string {
	if len(cmds) < 2 {
		return cmds
	}
	out := cmds[:0]
	seen := make(map[string]bool, len(cmds))
	for _, c := range cmds {
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// quoteKey 给 key 加引号（只在必要时）。
func quoteKey(k string) string { return quoteArg(k) }

// needsQuote 判断参数是否必须加引号：不加引号会被下游「改坏」的字符。
//
// 三类：
//
//  1. `SplitArgs` 的切分字符（空格 / 制表 / 回车 / 换行）、引号、反斜杠——
//     不加引号会被拆成多个参数。
//  2. `#` —— `stripInlineComment` 会把「前面是空白的 #」当行注释截断。
//     原值 `#x` 生成的 `SET k #x` 会被截成 `SET k`，回滚直接失败。
//  3. Unicode 空白 —— `ParseRedisScript` 先对整行 `strings.TrimSpace`（Go 按
//     unicode.IsSpace 判），原值 `x\u3000` 生成的 `SET k x\u3000` 行尾全角空格
//     会被 TrimSpace 裁掉，回滚「成功」但值静默变了。
//
// 前端的 quoteRedisArg（web/src/pages/changes/redisCommands.ts）必须与这里同构：
// 两处都是「把值拼成命令文本」的唯一入口，不一致的表现是「界面上看着对、
// 回滚/执行时值变了」，而这类错误没有任何报错，只能靠对拍测试发现。
func needsQuote(s string) bool {
	for _, r := range s {
		switch r {
		case ' ', '\t', '\r', '\n', '"', '\'', '#', '\\':
			return true
		}
		// 与 strings.TrimSpace 的判定保持一致（unicode.IsSpace）
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// quoteArg 在参数含空白、引号或为空时用双引号包裹并转义。
//
// 不加引号的简单参数保持原样：回滚清单是给人看的，
// 每个 key 都包一层引号会让语句难读。
func quoteArg(s string) string {
	if s == "" {
		return `""`
	}
	if !needsQuote(s) {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// sortedMapKeys 返回排序后的 map 键，保证回滚清单稳定（同样的快照生成同样的文本）。
func sortedMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// 小规模插入排序：hash 字段通常只有几个，避免为此引入 sort 的额外分支
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// toStringSlice 把 go-redis 返回的 []interface{} 转成 []string。
func toStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		out = append(out, toStr(e))
	}
	return out
}

// toStringMap 把 HGETALL 的返回值转成字段表。
//
// **必须同时认两种形态**：go-redis 的 Do("HGETALL") 返回的是
// `map[interface{}]interface{}`（不是 []any），而 RESP2 下若走的是
// 扁平数组形态则是 []any。只认 []any 会让「值明明取到了」的 hash
// 永远解析成空表——快照因此被判成「没读到原内容」，提交被拒。
// （界面取值走的是 HGetAll().Result()，返回 map[string]string，
// 所以查询页能正常显示，快照却读不到，这个差异正是 SHOW 的表象。）
func toStringMap(v any) map[string]string {
	switch t := v.(type) {
	case map[interface{}]interface{}:
		out := make(map[string]string, len(t))
		for k, val := range t {
			out[toStr(k)] = toStr(val)
		}
		return out
	case map[string]interface{}:
		out := make(map[string]string, len(t))
		for k, val := range t {
			out[k] = toStr(val)
		}
		return out
	case map[string]string:
		return t
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(arr)/2)
	for i := 0; i+1 < len(arr); i += 2 {
		out[toStr(arr[i])] = toStr(arr[i+1])
	}
	return out
}

func toStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

// isText 判断字节串是否是可展示文本。复用 detectStringEncoding 的判定，
// 避免「快照说能展示、查询页却显示十六进制」这种两套口径。
func isText(b []byte) bool {
	return detectStringEncoding(b) == EncodingText
}

// zsetItems 解析 `ZRANGE key 0 N WITHSCORES` 的返回值，元素格式为 "member:score"。
//
// go-redis 的 Do 返回 `[][]interface{}{{"m", 1.5}, ...}`：每个元素是一对
// [member, score]，score 可能被解析成 float64 或字符串（RESP3 / RESP2 不同）。
// 同时兼容扁平数组 `[m, 1.5, n, 2]`——两种形态都要认，判错了回滚就会缺元素。
//
// score 用 'f', -1 格式化（与查询侧一致）：%v 对 0.1+0.2 这类浮点会露出长尾。
func zsetItems(v any) ([]string, error) {
	pair := func(member, score any) string {
		var sc string
		switch t := score.(type) {
		case float64:
			sc = strconv.FormatFloat(t, 'f', -1, 64)
		case string:
			sc = t
		default:
			sc = toStr(score)
		}
		return toStr(member) + ":" + sc
	}
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		// 先判是不是「每个元素都是一对」的形态
		nested := len(t) > 0
		for _, e := range t {
			if _, ok := e.([]any); !ok {
				nested = false
				break
			}
		}
		if nested {
			for _, e := range t {
				p := e.([]any)
				if len(p) < 2 {
					continue
				}
				out = append(out, pair(p[0], p[1]))
			}
			return out, nil
		}
		for i := 0; i+1 < len(t); i += 2 {
			out = append(out, pair(t[i], t[i+1]))
		}
		return out, nil
	}
	return nil, fmt.Errorf("zrange 返回值形态未知（%T）", v)
}
