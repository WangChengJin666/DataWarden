package adapter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// MongoDB 的数据变更。
//
// 用户写的就是 mongosh 里那段命令，平台只认这几种「能推导出回滚」的操作：
//
//	db.users.insertOne({...})            插入一个文档
//	db.users.insertMany([{...}, {...}])  批量插入
//	db.users.updateOne({...}, {$set:{}}) 按条件改一个
//	db.users.updateMany({...}, {...})    按条件改多个
//	db.users.replaceOne({...}, {...})    按条件整条替换（**回滚语句用它**，用户也可手写）
//	db.users.deleteOne({...})            按条件删一个
//	db.users.deleteMany({...})           按条件删多个
//	db.users.drop()                      删除整个集合
//
// replaceOne 必须在白名单里：update 的回滚由平台生成，生成的就是 replaceOne。
// 少了它，回滚脚本会在「解析」阶段就被拒（「replaceOne 不受支持」），
// 而用户提交的 updateOne 是合法的——表现为「变更能执行、回滚一定失败」。
//
// 每个文档的「原样」由执行前采集（见 mongochangesvc），回滚据此生成：
// 更新 / 替换 / 删除的文档按 _id 整套恢复，插入的按 _id 删除，drop 的按原内容重建。
//
// 不支持 aggregate 里带 $merge / $out、批量写命令（bulkWrite）、空条件的
// updateMany / deleteMany：它们的回滚要么无从谈起（$out 会清空目标集合、
// bulkWrite 是多操作混合），要么需要逐条恢复上千条文档（超出快照上限）。
// 这些形态在提交时就被拒绝，而不是留一张「回滚不了」的工单。
//
// 插入的文档**必须自带 _id**：MongoDB 的 _id 由驱动生成，插入后平台读不回来
// （不像 SQL 的自增主键有会话变量），回滚就无从定位。提交时直接拒绝并提示。

// 变更链路（MongoDB）的哨兵错误。
var (
	// ErrMongoUnsupported 表示命令不是受支持的写操作。
	ErrMongoUnsupported = errors.New("mongo command is not allowed in a change ticket")
)

// MongoWriteOp 是一次写操作的类型。
type MongoWriteOp string

const (
	MongoInsertOne  MongoWriteOp = "insertOne"
	MongoInsertMany MongoWriteOp = "insertMany"
	MongoUpdateOne  MongoWriteOp = "updateOne"
	MongoUpdateMany MongoWriteOp = "updateMany"
	// MongoReplaceOne 只出现在**平台生成的回滚语句**里（update 的回滚是
	// replaceOne 整条覆盖，避免 $unset / $inc 之类推不出逆操作）。
	// 它同样是合法的变更操作：用户手写也会接受（与 updateOne 同一套回滚逻辑）。
	MongoReplaceOne MongoWriteOp = "replaceOne"
	MongoDeleteOne  MongoWriteOp = "deleteOne"
	MongoDeleteMany MongoWriteOp = "deleteMany"
	MongoDrop       MongoWriteOp = "drop"
	MongoDropColl   MongoWriteOp = "dropCollection"
	// MongoCreateColl 是 `db.createCollection("名称")`，只出现在**平台生成的回滚语句**里
	// （drop 的回滚第一步就是重建被删的集合）。与 replaceOne 同理：生成侧产出什么，
	// 解析白名单里就必须有什么，否则「drop 能提交、点回滚一定失败」——
	// 而且失败在第 1 条上，后面逐条 insertOne 也不会执行（整体失败，数据不会删一半）。
	MongoCreateColl MongoWriteOp = "createCollection"
)

// MongoChange 是一条解析后的变更操作。
type MongoChange struct {
	// Database 是目标库（db.shop.users 的 shop），空表示用数据源默认库。
	Database string
	// Collection 是集合名。
	Collection string
	Op         MongoWriteOp
	// Filter 是 updateOne / deleteOne 的查询条件原文。
	Filter string
	// Update 是 updateOne / updateMany 的更新文档原文（含 $set 等操作符）。
	Update string
	// Docs 是 insertOne / insertMany 的文档原文（保持原始文本以便审计展示）。
	Docs []string
	// Raw 是原始命令，用于审计与展示。
	Raw string
}

// Signature 返回用于列表展示的简短签名。
func (c *MongoChange) Signature() string { return c.Collection + "." + string(c.Op) }

// mongoChangeRe 匹配 db.<collection>.<op>，与 ParseMongoQuery 同一形态。
var mongoChangeOps = map[string]MongoWriteOp{
	"insertone":      MongoInsertOne,
	"insertmany":     MongoInsertMany,
	"updateone":      MongoUpdateOne,
	"replaceone":     MongoReplaceOne,
	"updatemany":     MongoUpdateMany,
	"deleteone":      MongoDeleteOne,
	"deletemany":     MongoDeleteMany,
	"drop":           MongoDrop,
	"dropcollection": MongoDropColl,
	"createcollection": MongoCreateColl,
}

// ParseMongoChange 解析并校验一条 MongoDB 变更命令。
//
// 这里只做「是什么操作、改哪个集合」的语法解析；过滤条件与更新文档的合法性
// 在真正执行时由驱动解析（此处提前解析一遍，是为了在提交时就指出
// 「JSON 写错了」，而不是等审批通过之后才失败）。
func ParseMongoChange(raw string) (*MongoChange, error) {
	input := strings.TrimSpace(raw)
	input = strings.TrimSuffix(input, ";")
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, fmt.Errorf("变更命令不能为空")
	}
	// 一次只认一条命令。多行塞进同一条时，下面的正则只会匹配到第一个
	// `db.<集合>.<操作>(…)`，其余命令被静默丢弃——「写两条 insertOne、回滚只删一条」
	// 就是这么来的。这里直接拒绝并指出拆分方式，避免执行侧报成功而事实只做了一半。
	//
	// 用 SplitMongoStatements 而不是简单数分号：换行也是分隔符，而命令里的文档
	// 可以跨行书写，字符串值里也可能有分号。
	if stmts := SplitMongoStatements(input); len(stmts) > 1 {
		return nil, fmt.Errorf("%w: 一次只能写一条命令，当前有 %d 条（多条命令请分行写，平台会按行拆成多个子单）",
			ErrMongoUnsupported, len(stmts))
	}

	// createCollection 是**库级**命令（db 后面直接跟方法名），不是 db.<集合>.<操作>，
	// 正则匹配不到它。它只在 drop 的回滚清单里出现，必须先于下面的正则分支处理，
	// 否则回滚脚本第 1 条就报「期望 db.<集合>.<操作>(...)」，drop 的工单永远回滚不了。
	if ch, ok, err := parseCreateCollection(input); ok || err != nil {
		return ch, err
	}

	m := mongoShellRe.FindStringSubmatch(input)
	if m == nil {
		return nil, fmt.Errorf("%w: 期望 db.<集合>.<操作>(...)，例如 db.users.updateOne({\"_id\": ObjectId(\"...\")}, {\"$set\":{\"a\":1}})", ErrMongoUnsupported)
	}
	coll := m[1]
	if coll == "" {
		coll = m[2]
	}
	opName := strings.ToLower(m[3])
	op, ok := mongoChangeOps[opName]
	if !ok {
		return nil, fmt.Errorf("%w: %s（只支持 insertOne / insertMany / updateOne / updateMany / replaceOne / deleteOne / deleteMany / drop）", ErrMongoUnsupported, m[3])
	}
	if op == MongoCreateColl {
		// createCollection 是库级命令，只有 db.createCollection("x") 一种写法；
		// db.<集合>.createCollection(...) 的语义是「在哪建什么」说不清，直接拒绝。
		return nil, fmt.Errorf("%w: createCollection 请写成 db.createCollection(\"集合名\")", ErrMongoUnsupported)
	}

	// 集合名的拆分：只有**不带引号**的 db.shop.users 形态才把前缀当库。
	// 用 getCollection("sys.log") 显式写出来的名字里，点属于集合名本身
	// （sys.log 是很常见的集合名）。不区分这两种写法的话，
	// 回滚语句会变成 db.sys.log.deleteOne —— 库名拼错，回滚直接失效。
	dbName, collName := "", coll
	if named := m[1]; named == "" {
		var err error
		dbName, collName, err = SplitDBCollection(coll, "")
		if err != nil {
			return nil, err
		}
	}

	args := input[strings.Index(input, m[0])+len(m[0])-1:]
	ch := &MongoChange{Database: dbName, Collection: collName, Op: op, Raw: input}

	switch op {
	case MongoDrop, MongoDropColl:
		// drop() 不带参数；带条件的 drop 不存在。
		if strings.TrimSpace(strings.Trim(args, "() ;")) != "" {
			return nil, fmt.Errorf("%w: drop() 不接受参数", ErrMongoUnsupported)
		}
	case MongoInsertOne:
		doc, err := firstDocArg(args)
		if err != nil {
			return nil, err
		}
		ch.Docs = []string{doc}
	case MongoInsertMany:
		docs, err := docsArrayArg(args)
		if err != nil {
			return nil, err
		}
		ch.Docs = docs
	case MongoUpdateOne, MongoUpdateMany, MongoReplaceOne, MongoDeleteOne, MongoDeleteMany:
		parts := callArgs(args)
		if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[0]) == "{}" {
			// 无条件的 updateMany({}) / deleteMany({}) 会把整个集合改光 / 删光，
			// 与 SQL 侧禁止 DROP TABLE 同一个口径：回滚无从谈起（快照装不下）。
			// 空条件的 updateMany / deleteMany 会改光 / 删光整个集合：回滚要逐条恢复，
			// 几百条就超出快照上限了。整集合级别的改动请用 drop()（回滚是重建集合）。
			return nil, fmt.Errorf("%w: updateMany / deleteMany 必须带查询条件，整集合级别的改动请用 drop()", ErrMongoUnsupported)
		}
		if !strings.HasPrefix(strings.TrimSpace(parts[0]), "{") {
			return nil, fmt.Errorf("查询条件必须是 JSON 对象，例如 {\"_id\": ObjectId(\"...\")}")
		}
		if _, err := mongoDocArg(parts[0]); err != nil {
			return nil, fmt.Errorf("查询条件不合法：%w", err)
		}
		ch.Filter = strings.TrimSpace(parts[0])
		if op == MongoUpdateOne || op == MongoUpdateMany {
			if len(parts) < 2 {
				return nil, fmt.Errorf("updateOne / updateMany 需要第二个参数（更新文档）")
			}
			if _, err := mongoDocArg(parts[1]); err != nil {
				return nil, fmt.Errorf("更新文档不合法：%w", err)
			}
			ch.Update = strings.TrimSpace(parts[1])
		}
		if op == MongoReplaceOne {
			// replaceOne 的第二个参数是**完整文档**（不是 $set 更新文档）：
			// 整条覆盖目标文档，未出现的字段会被删掉。照 update 的解析路径存进
			// Update 字段即可——回滚（按快照 replaceOne 还原）与执行都只把它原样下发。
			if len(parts) < 2 {
				return nil, fmt.Errorf("replaceOne 需要第二个参数（替换后的完整文档）")
			}
			if _, err := mongoDocArg(parts[1]); err != nil {
				return nil, fmt.Errorf("替换文档不合法：%w", err)
			}
			ch.Update = strings.TrimSpace(parts[1])
		}
	}
	// 插入必须自带 _id：MongoDB 的 _id 由驱动生成，插入后平台读不回来，
	// 回滚就无从定位「本次插了哪几条」。在提交时拦下，比事后给一张回滚不了的工单好。
	if op == MongoInsertOne || op == MongoInsertMany {
		for _, d := range ch.Docs {
			if extractDocID(d) == "" {
				return nil, fmt.Errorf("%w: 插入的文档必须显式写 _id（平台据此生成回滚语句），"+
					"例如 insertOne({\"_id\": ObjectId(), ...})", ErrMongoUnsupported)
			}
		}
	}
	return ch, nil
}

// parseCreateCollection 解析 `db.createCollection("名称")`。
//
// 这是**库级**命令：db 后面直接是方法名，没有 `.<集合>.`，mongoShellRe 匹配不到。
// 它由平台在 drop 的回滚清单里生成（第一步重建集合），用户也可以手写。
// 返回 ok=false 表示「不是这个形态」，交回给常规解析路径报错。
//
// 只认「单个字符串参数」：带 options 的 createCollection(名称, {capped:true, size:…})
// 需要重建的集合参数（分片、collation、校验规则）平台不采，猜错不如拒绝——
// 回滚清单里平台只会生成裸名称形态。
func parseCreateCollection(input string) (ch *MongoChange, ok bool, err error) {
	const head = "createCollection"
	rest := input
	dbName := ""

	// 允许 db.createCollection(...)：库由工单目标库决定（回滚与变更在同一个库执行）
	if !strings.HasPrefix(rest, head) {
		const withDB = "db."
		if !strings.HasPrefix(rest, withDB) {
			return nil, false, nil
		}
		rest = rest[len(withDB):]
		if !strings.HasPrefix(rest, head) {
			return nil, false, nil
		}
	}
	rest = rest[len(head):]
	// 与其它命令同一个边界判断：createCollectionX( 不是它
	if rest != "" && (isJSIdentChar(rest[0])) {
		return nil, false, nil
	}
	rest = strings.TrimLeft(rest, " \t\r\n")
	if !strings.HasPrefix(rest, "(") {
		return nil, false, nil
	}
	close := matchBracketParen(rest[1:])
	if close < 0 {
		return nil, true, fmt.Errorf("%s( 的括号未闭合", head)
	}
	inner := strings.TrimSpace(rest[1 : close+1])
	// 带 options 的写法要重建 capped / validator / collation 等参数，平台不采，
	// 与其猜一个默认值不如拒绝——回滚清单里只生成裸名称。
	if strings.ContainsAny(inner, "{}") || len(splitTopLevelArgs(inner)) > 1 {
		return nil, true, fmt.Errorf("createCollection 只支持单个集合名参数，带 options 的写法不支持")
	}
	name := strings.TrimSpace(inner)
	// 必须带引号：裸名（createCollection(orders)）在 mongosh 里是「引用变量 orders」，
	// 那个变量是什么值平台无从得知，照着字面拼出集合名就是猜。
	quoted := len(name) >= 2 && (name[0] == '"' || name[0] == '\'') && name[len(name)-1] == name[0]
	if !quoted {
		return nil, true, fmt.Errorf("createCollection 的参数必须是集合名字符串，例如 db.createCollection(\"orders\")")
	}
	name = name[1 : len(name)-1]
	if name == "" || strings.ContainsAny(name, "\"'") {
		return nil, true, fmt.Errorf("createCollection 的参数必须是集合名字符串，例如 db.createCollection(\"orders\")")
	}
	collName := name
	// 集合名里可以带库前缀（db.createCollection("shop.orders")），按点拆一次
	if dbName, collName, err = SplitDBCollection(name, ""); err != nil {
		return nil, true, err
	}
	return &MongoChange{Database: dbName, Collection: collName, Op: MongoCreateColl, Raw: input}, true, nil
}

// callArgs 取括号内的参数原文，按顶层逗号切成几段。
func callArgs(args string) []string {
	inner := strings.TrimSpace(args)
	if strings.HasPrefix(inner, "(") {
		inner = inner[1:]
	}
	// 只截到第一个配对的右括号：后面可能还有 .limit() 之类的链式调用，
	// 对写操作它们没有意义，直接忽略（不会改变写语义）。
	if end := matchBracketParen(inner); end >= 0 {
		inner = inner[:end]
	}
	if strings.TrimSpace(inner) == "" {
		return nil
	}
	return splitTopLevelArgs(inner)
}

// matchBracketParen 返回与开头 ( 配对的右括号下标（inner 已去掉前导括号）。
func matchBracketParen(s string) int {
	depth := 1
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// firstDocArg 取 insertOne 的文档原文。
func firstDocArg(args string) (string, error) {
	parts := callArgs(args)
	if len(parts) == 0 {
		return "", fmt.Errorf("insertOne 需要一个文档参数")
	}
	if _, err := mongoDocArg(parts[0]); err != nil {
		return "", fmt.Errorf("文档不合法：%w", err)
	}
	return strings.TrimSpace(parts[0]), nil
}

// docsArrayArg 取 insertMany 的文档数组，拆成单个文档原文。
func docsArrayArg(args string) ([]string, error) {
	parts := callArgs(args)
	if len(parts) == 0 {
		return nil, fmt.Errorf("insertMany 需要一个文档数组")
	}
	arr := strings.TrimSpace(parts[0])
	if !strings.HasPrefix(arr, "[") {
		return nil, fmt.Errorf("insertMany 的参数必须是数组，例如 [{...}, {...}]")
	}
	end := matchBracketParen(arr[1:])
	if end < 0 {
		// 数组未闭合：整段当作数组内容，交给下面逐个解析报错
		arr = strings.TrimPrefix(arr, "[")
	} else {
		arr = arr[1 : end+1]
	}
	// 把每个文档单独切出来：用 splitTopLevelArgs 在数组内容上切
	var docs []string
	for _, d := range splitTopLevelArgs(arr) {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if _, err := mongoDocArg(d); err != nil {
			return nil, fmt.Errorf("文档不合法：%w", err)
		}
		docs = append(docs, d)
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("insertMany 的数组不能为空")
	}
	return docs, nil
}

// ---------------------------------------------------------------------------
// 执行
// ---------------------------------------------------------------------------

// MongoExecResult 是一次 MongoDB 变更的执行结果。
type MongoExecResult struct {
	Affected int64
}

// MaxMongoScriptStatements 是一条工单回滚脚本允许的最大命令数。
//
// 与 MaxMongoInsertDocs 同源：insertMany 最多 1000 个文档，回滚就是 1000 条 deleteOne。
// 再往上（例如 drop 的回滚要逐条 insertOne）本来就会被快照上限挡住。
const MaxMongoScriptStatements = 2000

// ExecMongoScript 依次执行一段 mongosh 脚本（多条命令用分号或换行分隔）。
//
// 专门给**回滚**用：回滚语句是「一条命令对应一次改动」的清单（insertMany 的回滚是
// 每个 _id 一条 deleteOne），必须逐条都执行。曾经把整段脚本当成单条命令交给
// ExecMongoChange 解析，ParseMongoChange 只认第一条、后面的全被丢掉——
// 表现就是「insertMany 插了 2 条，回滚只删掉 1 条」，而且执行侧还报成功。
//
// **返回值是受影响的行数（文档数），不是命令条数**（551fa43 之后发现的回归）：
// 一条 `insertMany([{…}, {…}])` 是 1 条命令但插入 2 个文档，工单上「影响行数」
// 显示的是后者。前向语句也走这里（它本来就是单条命令），所以必须按文档数累计。
//
// 与 SQL 侧 execSQL 同一个取舍：中途失败就停下并报告「已执行到第几条」，
// 已跑过的命令不会自动撤回（它们是撤回本身，撤回它们等于再做一次前向变更）。
// 不开启事务：单机 MongoDB 不支持多文档事务，开事务会让这条路径在某些部署上直接不可用。
func ExecMongoScript(ctx context.Context, ad Adapter, database, script string) (int64, error) {
	return execMongoScript(script, func(_ int, ch *MongoChange) (int64, error) {
		return ExecMongoChange(ctx, ad, ch)
	}, database)
}

// SplitChangeCommands 把用户提交的**变更脚本**拆成单条命令（工单的子单粒度）。
//
// 与 SplitMongoStatements 同一套分隔规则（分号 / 换行，括号与字符串内不切），
// 之所以单独给一个名字，是因为这里承载的是「一条语句 = 一个子单」的契约：
// 提交时按它拆成 N 个子单，回滚时按子单逐条还原。
//
// 为什么要拦：ParseMongoChange 只认**第一个** `db.<集合>.<操作>(…)`，
// 后面几行会被静默丢弃。前端把 MongoDB 的内容当成「一条语句」整体提交时，
// 用户写两行 insertOne 只会执行 / 回滚第一行——「两条只回滚一条」正是这么来的。
// 因此提交入口要求拆分后的条数必须等于用户实际写的命令数，不能把多行塞进一个子单。
func SplitChangeCommands(script string) []string { return SplitMongoStatements(script) }

// execMongoScript 是 ExecMongoScript 去掉连接的部分：切分、逐条解析、按文档数累计。
//
// 抽出来是为了让测试能注入「每条命令返回多少个文档」，从而固定计数语义——
// 真连库没法断言「insertMany 的返回值该是几」，而这正是出过两次错的地方。
// run 的入参是命令序号（0 起）与解析后的命令；错误时 run 仍可带回已生效的文档数。
func execMongoScript(script string, run func(i int, ch *MongoChange) (int64, error), database string) (int64, error) {
	stmts := SplitMongoStatements(script)
	if len(stmts) == 0 {
		return 0, nil
	}
	if len(stmts) > MaxMongoScriptStatements {
		return 0, fmt.Errorf("回滚脚本有 %d 条命令，超过上限 %d，请分批手工回滚", len(stmts), MaxMongoScriptStatements)
	}
	var affected, done int64
	for i, stmt := range stmts {
		ch, err := ParseMongoChange(stmt)
		if err != nil {
			return affected, fmt.Errorf("回滚脚本第 %d/%d 条无法解析（已执行 %d 条）：%w", i+1, len(stmts), done, err)
		}
		// 每条命令都按工单的目标库回落：回滚语句里没写库前缀时用父单的 database，
		// 与变更语句同一口径（见 BuildMongoRollback 的 mongoCollectionName）。
		if ch.Database == "" {
			ch.Database = database
		}
		n, err := run(i, ch)
		if err != nil {
			// 部分插入失败时驱动仍会回已写入的 _id（见 ExecMongoChangeOn），
			// 那几条确实进了库，要计入影响行数。
			return affected + n, fmt.Errorf("回滚脚本第 %d/%d 条执行失败（前 %d 条已执行，不再继续）：%w", i+1, len(stmts), done, err)
		}
		affected += n
		done++
	}
	return affected, nil
}

// SplitMongoStatements 把回滚脚本切成单条命令。
//
// 分隔符是分号与换行，但都要在括号 / 字符串之外才算——命令里的文档是 JSON，
// 字符串值里可能有分号（{"note": "a;b"}），文档跨行书写也是常态。
// 只含空白与注释（// 行注释、/* 块注释 */）的片段丢弃：
// BuildMongoRollback 生成的清单里不会有注释，但人手工改过的脚本可能有。
func SplitMongoStatements(script string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	var quote byte

	flush := func() {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		if s != "" {
			out = append(out, s)
		}
	}

	for i := 0; i < len(script); i++ {
		c := script[i]
		switch {
		case quote != 0:
			cur.WriteByte(c)
			if c == '\\' && i+1 < len(script) {
				cur.WriteByte(script[i+1])
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
			cur.WriteByte(c)
		case c == '(' || c == '[' || c == '{':
			depth++
			cur.WriteByte(c)
		case c == ')' || c == ']' || c == '}':
			depth--
			cur.WriteByte(c)
		case c == ';' && depth == 0:
			flush()
		case c == '\n' && depth == 0:
			flush()
		case c == '/' && i+1 < len(script) && script[i+1] == '/':
			// 行注释：跳到行尾（不回写内容）
			for i < len(script) && script[i] != '\n' {
				i++
			}
			flush()
		case c == '/' && i+1 < len(script) && script[i+1] == '*':
			end := strings.Index(script[i+2:], "*/")
			if end < 0 {
				return out
			}
			i += 2 + end + 1
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}

// ChangeTarget 是一次变更要用的连接与集合定位信息。
//
// client 与询查链路不是同一个：数据源可能配了 readPreference=secondary（只读查询
// 挂从库），而**写必须在主节点上执行**。所以变更链路用 DirectClient 另建一个
// 强制 primary 的客户端，用完由调用方 Close。
type ChangeTarget struct {
	Client     *mongo.Client
	Database   string
	Collection string
	// Owned 为 true 表示 Client 是这里新建的，调用方负责 Disconnect。
	Owned bool
}

// Close 释放本次变更专用的客户端。
func (t *ChangeTarget) Close() {
	if t != nil && t.Owned && t.Client != nil {
		_ = t.Client.Disconnect(context.Background())
	}
}

// DirectClient 返回一个「读写都打主节点」的 MongoDB 客户端。
//
// 复用正式连接全部参数（TLS、副本集、认证库、authMechanism），只覆盖读偏好。
// 直接改正式客户端不行：readPreference 配置项是给查询用的。
func (a *mongoAdapter) DirectClient() (*mongo.Client, error) {
	if a.cfg.Options["readPreference"] == "" && a.cfg.Options["directConnection"] == "" {
		// 没有显式配置读偏好：正式客户端本来就是 primary，直接复用，避免每次变更多一条连接。
		return a.client, nil
	}
	cfg := a.cfg
	cfg.Options = map[string]string{}
	for k, v := range a.cfg.Options {
		if k == "readPreference" {
			continue
		}
		cfg.Options[k] = v
	}
	ad, err := newMongo(cfg)
	if err != nil {
		return nil, err
	}
	return ad.(*mongoAdapter).client, nil
}

// MongoChangeTarget 解析一条变更要用的客户端与集合。
func MongoChangeTarget(ad Adapter, database, collection string) (*ChangeTarget, error) {
	m, ok := ad.(*mongoAdapter)
	if !ok {
		return nil, fmt.Errorf("adapter is not a mongo adapter")
	}
	dbName, collName, err := SplitDBCollection(collection, database)
	if err != nil {
		return nil, err
	}
	if dbName == "" {
		dbName = m.dbName
	}
	if dbName == "" {
		return nil, fmt.Errorf("%w: 未指定数据库", ErrTargetDatabase)
	}
	if collName == "" {
		return nil, fmt.Errorf("未指定集合名")
	}
	client, err := m.DirectClient()
	if err != nil {
		return nil, err
	}
	return &ChangeTarget{
		Client:     client,
		Database:   dbName,
		Collection: collName,
		Owned:      client != m.client,
	}, nil
}

// mongoNamespace 解析出「库 + 集合」，库为空时回落数据源默认库。
func mongoNamespace(ad Adapter, database, collection string) (*mongo.Collection, error) {
	m, ok := ad.(*mongoAdapter)
	if !ok {
		return nil, fmt.Errorf("adapter is not a mongo adapter")
	}
	dbName, collName, err := SplitDBCollection(collection, database)
	if err != nil {
		return nil, err
	}
	if dbName == "" {
		dbName = m.dbName
	}
	if dbName == "" {
		return nil, fmt.Errorf("%w: 未指定数据库", ErrTargetDatabase)
	}
	if collName == "" {
		return nil, fmt.Errorf("未指定集合名")
	}
	return m.client.Database(dbName).Collection(collName), nil
}

// ExecMongoChange 执行一条 MongoDB 变更，返回受影响文档数。
//
// 与 ExecChange 同一个口径：这里**不做权限判定**，权限在 handler 与
// changesvc（库级鉴权）里；adapter 只负责连库执行。
func ExecMongoChange(ctx context.Context, ad Adapter, ch *MongoChange) (int64, error) {
	target, err := MongoChangeTarget(ad, ch.Database, ch.Collection)
	if err != nil {
		return 0, err
	}
	defer target.Close()
	return ExecMongoChangeOn(ctx, target, ch)
}

// ExecMongoChangeOn 在指定的客户端上执行变更（调用方负责 Close target）。
func ExecMongoChangeOn(ctx context.Context, target *ChangeTarget, ch *MongoChange) (int64, error) {
	coll := target.Client.Database(target.Database).Collection(target.Collection)
	switch ch.Op {
	case MongoInsertOne:
		doc, err := mongoDocArg(ch.Docs[0])
		if err != nil {
			return 0, err
		}
		if _, err := coll.InsertOne(ctx, doc); err != nil {
			return 0, fmt.Errorf("mongo insertOne: %w", err)
		}
		return 1, nil
	case MongoInsertMany:
		if len(ch.Docs) > MaxMongoInsertDocs {
			return 0, fmt.Errorf("一条工单最多插入 %d 个文档，请拆成多条命令或分批提交", MaxMongoInsertDocs)
		}
		docs := make([]any, 0, len(ch.Docs))
		for _, d := range ch.Docs {
			doc, err := mongoDocArg(d)
			if err != nil {
				return 0, err
			}
			docs = append(docs, doc)
		}
		res, err := coll.InsertMany(ctx, docs)
		if err != nil {
			// 部分插入时驱动仍会回已写入的 _id：把数量带回给调用方，
			// 这样「插入一半失败」时还能按这些 _id 生成回滚（删掉已插入的）。
			n := int64(0)
			if res != nil {
				n = int64(len(res.InsertedIDs))
			}
			return n, fmt.Errorf("mongo insertMany: %w", err)
		}
		return int64(len(res.InsertedIDs)), nil
	case MongoUpdateOne, MongoUpdateMany:
		filter, err := mongoDocArg(ch.Filter)
		if err != nil {
			return 0, err
		}
		update, err := mongoDocArg(ch.Update)
		if err != nil {
			return 0, err
		}
		if ch.Op == MongoUpdateMany {
			res, err := coll.UpdateMany(ctx, filter, update)
			if err != nil {
				return 0, fmt.Errorf("mongo %s: %w", ch.Op, err)
			}
			return res.ModifiedCount, nil
		}
		res, err := coll.UpdateOne(ctx, filter, update)
		if err != nil {
			return 0, fmt.Errorf("mongo %s: %w", ch.Op, err)
		}
		return res.ModifiedCount, nil
	case MongoReplaceOne:
		// 回滚清单走这里：把目标文档整条换成快照里的原样。
		filter, err := mongoDocArg(ch.Filter)
		if err != nil {
			return 0, err
		}
		replacement, err := mongoDocArg(ch.Update)
		if err != nil {
			return 0, err
		}
		// MongoDB 的 replaceOne 要求替换文档里**不能带** $ 开头的操作符字段
		// （会报 "The dollar ($) prefixed field ... is not valid for storage"）。
		// 快照里存的是真实文档，不含操作符；但用户手写时可能误把 $set 塞进来，
		// 这里提前拦下并说清原因，比让驱动回一句英文错误好排错。
		for _, kv := range replacement {
			if strings.HasPrefix(kv.Key, "$") {
				return 0, fmt.Errorf("replaceOne 的第二个参数必须是完整文档（不能带 %q 这类操作符），要局部更新请用 updateOne / updateMany", kv.Key)
			}
		}
		res, err := coll.ReplaceOne(ctx, filter, replacement)
		if err != nil {
			return 0, fmt.Errorf("mongo replaceOne: %w", err)
		}
		return res.ModifiedCount, nil
	case MongoDeleteOne, MongoDeleteMany:
		filter, err := mongoDocArg(ch.Filter)
		if err != nil {
			return 0, err
		}
		if ch.Op == MongoDeleteMany {
			res, err := coll.DeleteMany(ctx, filter)
			if err != nil {
				return 0, fmt.Errorf("mongo %s: %w", ch.Op, err)
			}
			return res.DeletedCount, nil
		}
		res, err := coll.DeleteOne(ctx, filter)
		if err != nil {
			return 0, fmt.Errorf("mongo %s: %w", ch.Op, err)
		}
		return res.DeletedCount, nil
	case MongoDrop, MongoDropColl:
		if err := coll.Drop(ctx); err != nil {
			return 0, fmt.Errorf("mongo drop: %w", err)
		}
		// drop 不返文档数，按 0 记（与 SQL 的 DDL 一致）
		return 0, nil
	case MongoCreateColl:
		// drop 的回滚第一步。集合已存在时 createCollection 会报 NamespaceExists，
		// 但那种情况下回滚整体就是错的状态（目标是「恢复成被删前」），
		// 直接报错比静默忽略更安全：忽略会让后面的 insertOne 往一个「另一个集合」里塞数据。
		if err := target.Client.Database(target.Database).CreateCollection(ctx, target.Collection); err != nil {
			return 0, fmt.Errorf("mongo createCollection: %w", err)
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%w: %s", ErrMongoUnsupported, ch.Op)
}

// ---------------------------------------------------------------------------
// 前置快照
// ---------------------------------------------------------------------------

// MongoDocSnapshot 是一个文档的原样（扩展 JSON）。
type MongoDocSnapshot struct {
	// ID 是文档的 _id，扩展 JSON 形式（ObjectId("..") / 数字 / 字符串）。
	ID string `json:"id"`
	// Doc 是文档全文，扩展 JSON。
	Doc string `json:"doc"`
}

// MongoChangeSnapshot 是一条变更执行前采集到的前置状态。
type MongoChangeSnapshot struct {
	Database   string `json:"database"`
	Collection string `json:"collection"`
	// Filter 是原始查询条件（回滚时用于二次确认，避免 _id 对不上）。
	Filter string `json:"filter"`
	// Docs 是命中的文档（update / delete）。
	Docs []MongoDocSnapshot `json:"docs,omitempty"`
	// Truncated 表示命中文档数超过上限，**无法自动回滚**。
	Truncated bool `json:"truncated,omitempty"`
	// Existed 表示集合原本就存在（drop 的回滚据此决定「重建」还是「什么都不做」）。
	Existed bool `json:"existed"`
	// NoMatchHint 非空表示「按查询条件一条文档都没命中」时给用户的说明，
	// 含剔除部分条件后的试查结果（见 mongoNoMatchHint）。
	// 它解释的是「为什么回滚语句是空的」，不是「为什么不能提交」——
	// 零命中的变更本来就不需要回滚。
	NoMatchHint string `json:"no_match_hint,omitempty"`
	// Indexes 是 drop 前采集的索引（回滚时重建）。
	Indexes []string `json:"indexes,omitempty"`
}

// MaxMongoSnapshotDocs 是一次变更可自动回滚的文档数上限。
//
// 与浏览器端的结果集上限同一个量级：几十万条文档的 updateMany 即便全量快照下来，
// 回滚也要一条条重放，那已经不是「回滚」而是数据恢复，应该走在目标库上做备份。
const MaxMongoSnapshotDocs = 1000

// MaxMongoInsertDocs 是一条 insertMany 允许的文档数。
//
// 插入的回滚是「按 _id 逐个删除」，几十万条插入的回滚要发几十万次 delete：
// 那已经不是回滚，而是批量数据清理。上限与快照上限取同一个量级。
const MaxMongoInsertDocs = 1000

// MongoInsertedIDs 是插入类变更执行后读回的 _id（扩展 JSON），供回滚定位。
type MongoInsertedIDs struct {
	IDs []string `json:"ids,omitempty"`
}

// InsertedIDs 在「执行完插入语句」之后读回本次插入的 _id。
//
// 与 SQL 侧同一思路：主键由数据库生成（MongoDB 的 _id 默认是 ObjectId），
// 只能执行后读回来。这里靠插入时文档是否**自带 _id** 来判断：
//   - 全部自带 → 直接用语句里写的 _id（最准确）
//   - 没有自带 → 无法区分「本次插入的」与「别的进程刚插的」，返回空（提交时已强制要求自带），
//     而不是按时间窗口猜（猜错会删掉别人的数据）
func InsertedIDs(ch *MongoChange) []string {
	var out []string
	for _, d := range ch.Docs {
		if id := extractDocID(d); id != "" {
			out = append(out, id)
		}
	}
	if len(out) != len(ch.Docs) {
		return nil
	}
	return out
}

// extractDocID 从文档原文里取出顶层 _id 的扩展 JSON 形态。
func extractDocID(doc string) string {
	doc = strings.TrimSpace(doc)
	if !strings.HasPrefix(doc, "{") {
		return ""
	}
	// 用与执行一致的解析路径：mongoDocArg 会先把 shell 写法转成扩展 JSON。
	parsed, err := mongoDocArg(doc)
	if err != nil {
		return ""
	}
	for _, kv := range parsed {
		if kv.Key != "_id" {
			continue
		}
		id, err := marshalExtJSONValue(kv.Value)
		if err != nil {
			return ""
		}
		return id
	}
	return ""
}

// SnapshotMongoChange 采集一条变更执行前的前置状态。
func SnapshotMongoChange(ctx context.Context, ad Adapter, ch *MongoChange) (*MongoChangeSnapshot, error) {
	target, err := MongoChangeTarget(ad, ch.Database, ch.Collection)
	if err != nil {
		return nil, err
	}
	defer target.Close()
	return SnapshotMongoChangeOn(ctx, target, ch)
}

// SnapshotMongoChangeOn 在指定客户端上采集前置状态。
func SnapshotMongoChangeOn(ctx context.Context, target *ChangeTarget, ch *MongoChange) (*MongoChangeSnapshot, error) {
	coll := target.Client.Database(target.Database).Collection(target.Collection)
	snap := &MongoChangeSnapshot{Database: ch.Database, Collection: ch.Collection, Filter: ch.Filter}

	// 集合是否存在：不存在的集合上执行 update / delete 是「零行」，回滚也就无事可做；
	// 而 drop 一个不存在的集合，回滚同样应该什么都不做。
	names, err := coll.Database().ListCollectionNames(ctx, bson.M{"name": ch.Collection})
	if err != nil {
		return nil, fmt.Errorf("mongo list collections: %w", err)
	}
	snap.Existed = len(names) > 0
	if !snap.Existed {
		return snap, nil
	}

	switch ch.Op {
	case MongoDrop, MongoDropColl:
		cur, err := coll.Find(ctx, bson.M{}, options.Find().SetLimit(MaxMongoSnapshotDocs+1))
		if err != nil {
			return nil, fmt.Errorf("mongo find: %w", err)
		}
		defer cur.Close(ctx)
		if err := collectMongoDocs(ctx, cur, snap); err != nil {
			return nil, err
		}
		if idx, err := coll.Indexes().List(ctx); err == nil {
			var items []bson.D
			if err := idx.All(ctx, &items); err == nil {
				snap.Indexes = mongoIndexSpecs(items)
			}
		}
	case MongoUpdateOne, MongoUpdateMany, MongoReplaceOne, MongoDeleteOne, MongoDeleteMany:
		filter, err := mongoDocArg(ch.Filter)
		if err != nil {
			return nil, err
		}
		// updateOne / replaceOne / deleteOne 只会动一个文档，多查一个用于确认「命中几条」；
		// updateMany / deleteMany 超出上限就标记不可自动回滚。
		limit := int64(MaxMongoSnapshotDocs + 1)
		if ch.Op == MongoUpdateOne || ch.Op == MongoReplaceOne || ch.Op == MongoDeleteOne {
			limit = 2
		}
		cur, err := coll.Find(ctx, filter, options.Find().SetLimit(limit))
		if err != nil {
			return nil, fmt.Errorf("mongo find: %w", err)
		}
		defer cur.Close(ctx)
		if err := collectMongoDocs(ctx, cur, snap); err != nil {
			return nil, err
		}
		if ch.Op == MongoUpdateOne || ch.Op == MongoReplaceOne || ch.Op == MongoDeleteOne {
			// 只动一条，取触发的那个文档
			if len(snap.Docs) > 1 {
				snap.Docs = snap.Docs[:1]
			}
		} else if len(snap.Docs) > MaxMongoSnapshotDocs {
			snap.Truncated = true
			snap.Docs = nil
		}
		if len(snap.Docs) == 0 && !snap.Truncated {
			// 零命中给出诊断信息：调用方据此把「回滚语句是空的」说成
			// 「这条命令不会改动任何文档」（见 changesvc.SnapshotChange），
			// 而不是笼统的「无法生成回滚语句」——后者让用户以为是语句形态不被支持。
			snap.NoMatchHint = mongoNoMatchHint(ctx, coll, filter)
		}
	}
	return snap, nil
}

// mongoNoMatchHint 解释「按查询条件一条都没命中」，并在条件多于一个键时做拆分试查。
//
// 典型场景：条件里混了一个类型对不上的值（`{"amount": {"$lt": NumberDecimal("1.00")}}`
// 而 amount 实际存的是 double / int），MongoDB 不报错，只是永远匹配不到。
// 逐个剔键试查能把「是哪个条件筛空了」直接说出来，比让用户自己在几百个字段里猜强。
//
// 只做**读**，且只试查有限的两种拆分（剔一个键 / 只留一个键），最坏多 2N 次计数查询，
// 集合上有索引时都是毫秒级；任何一次试查出错都直接放弃提示，不影响提交。
func mongoNoMatchHint(ctx context.Context, coll *mongo.Collection, filter bson.D) string {
	const head = "按查询条件一条文档都没命中，这条命令不会改动任何数据（平台回滚语句是空操作）。"
	if len(filter) == 0 {
		return head
	}

	count := func(f bson.D) (int64, bool) {
		// 用独立短上下文：试查是诊断，不能把工单提交的时限吃光
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		n, err := coll.CountDocuments(c, f)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	full, ok := count(filter)
	if !ok || full > 0 {
		return ""
	}

	var loose, tight []string
	for i := range filter {
		rest := make(bson.D, 0, len(filter)-1)
		rest = append(rest, filter[:i]...)
		rest = append(rest, filter[i+1:]...)
		if n, ok := count(rest); ok && n > 0 {
			loose = append(loose, filter[i].Key)
		}
		one := bson.D{filter[i]}
		if n, ok := count(one); ok && n > 0 {
			tight = append(tight, filter[i].Key)
		}
	}

	switch {
	case len(loose) > 0 && len(tight) == 0:
		// 每个键单独查都有数据，合起来为空：典型的「值与字段类型对不上」
		return head + "查询的每个字段单独都有数据，组合起来却为空——通常是条件值的类型与库里存的不一致" +
			"（例如库里是数字 double / int，条件写成了 NumberDecimal(\"1.00\") 或字符串 \"1\"）。" +
			"请先在查询页用同样的条件查一次，确认类型匹配。"
	case len(loose) > 0:
		return head + fmt.Sprintf("剔除 %s 后能查到数据，问题出在这个条件上（很可能类型或取值不匹配）。",
			strings.Join(loose, "、"))
	case len(tight) > 0:
		// 只有某一个键单独能查到：其余键里至少有一个把结果筛空了
		all := make([]string, 0, len(filter))
		for _, kv := range filter {
			all = append(all, kv.Key)
		}
		return head + fmt.Sprintf("条件里的 %s 至少要同时成立，其中有一部分永远不成立；"+
			"可以逐个去掉字段在查询页试查，确认是哪个条件筛空的结果。", strings.Join(all, "、"))
	}
	return head
}

// collectMongoDocs 把游标里的文档转成快照，_id 单独提取用于回滚定位。
func collectMongoDocs(ctx context.Context, cur *mongo.Cursor, snap *MongoChangeSnapshot) error {
	for cur.Next(ctx) {
		var d bson.D
		if err := cur.Decode(&d); err != nil {
			return fmt.Errorf("mongo decode: %w", err)
		}
		id, full, err := marshalMongoDoc(d)
		if err != nil {
			return err
		}
		snap.Docs = append(snap.Docs, MongoDocSnapshot{ID: id, Doc: full})
	}
	return cur.Err()
}

// marshalMongoDoc 把文档转成扩展 JSON，并单独取出 _id 的写法。
//
// 用扩展 JSON（{"$oid": "..."}）而不是 shell 写法：回滚语句最终要交给
// mongoDocArg 解析，它认识扩展 JSON（也认识 shell 写法）；而快照落库后
// 是给人看的，扩展 JSON 至少是合法 JSON，复制出来不会因为 $oid 语法报警。
func marshalMongoDoc(d bson.D) (id string, full string, err error) {
	b, err := bson.MarshalExtJSON(d, false, false)
	if err != nil {
		return "", "", fmt.Errorf("marshal mongo doc: %w", err)
	}
	var m bson.M
	if err := bson.UnmarshalExtJSON(b, false, &m); err != nil {
		return "", "", fmt.Errorf("unmarshal mongo doc: %w", err)
	}
	if v, ok := m["_id"]; ok {
		if id, err = marshalExtJSONValue(v); err != nil {
			return "", "", err
		}
	}
	return id, string(b), nil
}

// marshalExtJSONValue 把一个值转成扩展 JSON 片段（用于拼回滚语句）。
func marshalExtJSONValue(v any) (string, error) {
	b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: v}}, false, false)
	if err != nil {
		return "", err
	}
	s := string(b)
	const prefix = `{"v":`
	if strings.HasPrefix(s, prefix) && strings.HasSuffix(s, "}") {
		return s[len(prefix) : len(s)-1], nil
	}
	return s, nil
}

// mongoIndexSpecs 从 ListIndexes 结果里取出可重建的索引（跳过 _id_ 默认索引）。
func mongoIndexSpecs(items []bson.D) []string {
	var out []string
	for _, idx := range items {
		var name string
		for _, kv := range idx {
			if kv.Key == "name" {
				name, _ = kv.Value.(string)
			}
		}
		if name == "_id_" {
			continue
		}
		// 只保留 key 定义：name / unique 之外的选项（部分索引的 partialFilterExpression、
		// collation 等）一并带上——丢一个就会让重建出来的索引语义不同。
		keys := bson.D{}
		var opts bson.D
		for _, kv := range idx {
			switch kv.Key {
			case "v", "ns":
				continue
			case "key":
				if sub, ok := kv.Value.(bson.D); ok {
					keys = sub
				}
				continue
			default:
				opts = append(opts, bson.E{Key: kv.Key, Value: kv.Value})
			}
		}
		spec := bson.D{{Key: "key", Value: keys}}
		spec = append(spec, opts...)
		b, err := bson.MarshalExtJSON(spec, false, false)
		if err != nil {
			continue
		}
		out = append(out, string(b))
	}
	return out
}

// BuildMongoRollback 根据前置快照生成回滚命令（mongosh 写法）。
//
// 与 Redis 侧同一个思路：把它们恢复成我动它们之前的样子。
//   - update 的文档：replaceOne({_id}, 原文档) —— 整条覆盖，不怕 $unset / $inc 之类
//   - delete 的文档：insertOne(原文档)
//   - insert 的文档：deleteOne({_id}) —— _id 由平台在执行后从插入结果里补上
//   - drop 的集合：create 集合 + 逐条 insertOne + 重建索引
//
// 返回的 Warning 非空表示无法完全自动回滚。
func BuildMongoRollback(ch *MongoChange, snap *MongoChangeSnapshot, insertedIDs []string) (cmds []string, warning string) {
	if snap == nil {
		return nil, "没有采集到执行前状态，无法自动生成回滚"
	}
	if snap.Truncated {
		return nil, fmt.Sprintf("命中的文档超过 %d 条，超出平台可回滚的上限。请缩小查询条件，让一次工单只改 %d 条以内",
			MaxMongoSnapshotDocs, MaxMongoSnapshotDocs)
	}
	// 回滚语句里的集合写法取**变更命令**里的库前缀（快照里的 Database 只是记录用）。
	coll := ch.Collection
	if coll == "" {
		coll = snap.Collection
	}
	res := mongoCollectionName(ch.Database, coll)

	switch ch.Op {
	case MongoInsertOne, MongoInsertMany:
		if len(insertedIDs) == 0 {
			// 插入语句的回滚只能按 _id 删；没拿到 _id（例如语句没生效）时无事可回滚。
			return nil, ""
		}
		var parts []string
		for _, id := range insertedIDs {
			parts = append(parts, fmt.Sprintf(`db.%s.deleteOne({"_id": %s})`, res, id))
		}
		return parts, ""

	case MongoUpdateOne, MongoUpdateMany, MongoReplaceOne:
		if !snap.Existed {
			return nil, "集合不存在，这条命令没有改动任何数据"
		}
		if len(snap.Docs) == 0 {
			return nil, mongoEmptyDocsWarning(snap, "更新")
		}
		var parts []string
		for _, d := range snap.Docs {
			parts = append(parts, fmt.Sprintf(`db.%s.replaceOne({"_id": %s}, %s)`, res, d.ID, d.Doc))
		}
		return parts, ""

	case MongoDeleteOne, MongoDeleteMany:
		if !snap.Existed {
			return nil, "集合不存在，这条命令没有删除任何数据"
		}
		if len(snap.Docs) == 0 {
			return nil, mongoEmptyDocsWarning(snap, "删除")
		}
		var parts []string
		for _, d := range snap.Docs {
			parts = append(parts, fmt.Sprintf(`db.%s.insertOne(%s)`, res, d.Doc))
		}
		return parts, ""

	case MongoDrop, MongoDropColl:
		if !snap.Existed {
			return nil, "集合不存在，这条命令没有删除任何数据"
		}
		parts := []string{fmt.Sprintf(`db.createCollection("%s")`, snap.Collection)}
		for _, d := range snap.Docs {
			parts = append(parts, fmt.Sprintf(`db.%s.insertOne(%s)`, res, d.Doc))
		}
		for _, spec := range snap.Indexes {
			parts = append(parts, fmt.Sprintf(`db.%s.createIndex(%s)`, res, spec))
		}
		warn := ""
		if len(snap.Docs) >= MaxMongoSnapshotDocs {
			warn = fmt.Sprintf("集合文档数达到快照上限 %d，回滚只能恢复这些文档", MaxMongoSnapshotDocs)
		}
		return parts, warn
	}
	return nil, "这种操作不支持自动生成回滚"
}

// mongoEmptyDocsWarning 是「命中 0 条文档」时的说明。
//
// 为什么不再返回空串：handler 把「回滚语句为空」一律当成「这条变更回滚不了，不能提交」，
// 于是一条本来合法的 update / delete（只是当前没有符合条件的文档）也被拒绝，
// 而且报的是「第 N 条：这条变更无法生成回滚语句」——用户会去改语句形态，
// 而真正的原因是条件筛空了（常见于 NumberDecimal 之类的类型不匹配）或者集合不存在。
// 零命中的变更**不需要**回滚，提交侧按这个 Warning 放行（见 changesvc.SnapshotChange）。
func mongoEmptyDocsWarning(snap *MongoChangeSnapshot, act string) string {
	if snap != nil && snap.NoMatchHint != "" {
		return snap.NoMatchHint
	}
	return fmt.Sprintf("按查询条件没有命中文档，这条命令不会%s任何数据，平台无需生成回滚语句", act)
}

// mongoCollectionName 返回回滚语句里 `db.` 之后的集合写法。
//
// 库名只来自「命令里显式写了 db.shop.users」这一种情况（见 ParseMongoChange）；
// 没写库时用裸集合名 —— 回滚语句与变更语句在同一个数据源、同一个工单目标库下执行，
// 拼一个空库名会变成 db..users.deleteOne，语法就是错的。
func mongoCollectionName(db, coll string) string {
	if db == "" {
		return coll
	}
	return db + "." + coll
}

// ProbeWrite 探测 MongoDB 账号是否有写权限。
//
// 做法是发一个不起作用的写命令：对 admin 库执行 `{ping: 1}` 不能证明写权限，
// 所以用 `db.runCommand({listCollections:1})` 也证明不了。这里用一个
// 明确的空更新：对系统集合 `admin.` 不现实——MongoDB 没有「探测写权限」
// 的只读手段，只能靠 connectionStatus 的 privileges 判断。
//
// connectionStatus 会返回当前认证用户的权限列表（资源 + 动作），
// 检查是否存在任意 insert / update / delete / createCollection 动作。
func (a *mongoAdapter) ProbeWrite(ctx context.Context) error {
	var res struct {
		AuthInfo struct {
			AuthenticatedUsers []struct {
				User string `bson:"user"`
			} `bson:"authenticatedUsers"`
			AuthenticatedUserRoles []struct {
				Role string `bson:"role"`
			} `bson:"authenticatedUserRoles"`
		} `bson:"authInfo"`
	}
	if err := a.client.Database("admin").RunCommand(ctx, bson.D{{Key: "connectionStatus", Value: 1}}).Decode(&res); err != nil {
		return fmt.Errorf("mongo connectionStatus: %w", err)
	}
	// 未开启认证的实例：authInfo 为空，任何人都能写。
	if len(res.AuthInfo.AuthenticatedUsers) == 0 {
		return nil
	}
	roles := map[string]bool{}
	for _, r := range res.AuthInfo.AuthenticatedUserRoles {
		roles[r.Role] = true
	}
	// 内置的写能力角色。自定义角色无法穷举，所以这里只在「明确只有读角色」时拒绝：
	// read / readAnyDatabase / clusterMonitor 之外还可能挂着自定义角色，
	// 那种情况放行，由执行结果兜底（与 MySQL 列级权限的取舍一致）。
	writeRoles := []string{
		"readWrite", "readWriteAnyDatabase", "dbOwner", "dbAdmin", "dbAdminAnyDatabase",
		"userAdmin", "userAdminAnyDatabase", "root", "clusterAdmin", "restore",
	}
	for _, r := range writeRoles {
		if roles[r] {
			return nil
		}
	}
	// 只剩只读角色的情况
	readOnly := []string{"read", "readAnyDatabase", "clusterMonitor"}
	onlyRead := len(roles) > 0
	for r := range roles {
		found := false
		for _, x := range readOnly {
			if r == x {
				found = true
			}
		}
		if !found {
			onlyRead = false
		}
	}
	if onlyRead {
		return ErrReadOnlyAccount
	}
	return nil
}
