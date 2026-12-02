package adapter

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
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
//	db.users.createIndex({...}[, {...}]) 建索引（新增类结构变更，回滚是删掉这个索引）
//
// replaceOne 必须在白名单里：update 的回滚由平台生成，生成的就是 replaceOne。
// 少了它，回滚脚本会在「解析」阶段就被拒（「replaceOne 不受支持」），
// 而用户提交的 updateOne 是合法的——表现为「变更能执行、回滚一定失败」。
//
// 每个文档的「原样」由执行前采集（见 mongochangesvc），回滚据此生成：
// 更新 / 替换 / 删除的文档按 _id 整套恢复，插入的按 _id 删除，drop 的按原内容重建。
//
// createIndex 与 SQL 的 CREATE INDEX 同一个口径：只有「新增」能提交，回滚是按索引名删除
// （见 BuildMongoRollback）。索引名必须写出来——不写时名字由服务端按「键值拼接」生成，
// 平台拼不出确定的名字就删不掉它；索引已存在时还要另取名字，否则要么报错、要么删掉
// 执行前就在的索引。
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
	// MongoCreateColl / MongoCreateIndex 是 drop 回滚的组成部分
	// （重建集合 → 逐条恢复文档 → 重建索引）。与 replaceOne 同理：
	// 生成侧产出什么，解析白名单里就必须有什么，否则「drop 能提交、点回滚一定失败」。
	//
	// 两者的用户提交口径不同：
	//   - createCollection 用户**不能**提交（建集合属于结构变更，回滚要 drop 整个集合，
	//     与 drop 本身互为逆操作，不在本期范围）；
	//   - createIndex 用户**可以**提交（新增索引能确定地撤销，与 SQL 侧 CREATE INDEX 一致），
	//     但必须显式写索引名，回滚按名字删。
	MongoCreateColl  MongoWriteOp = "createCollection"
	MongoCreateIndex MongoWriteOp = "createIndex"
	// MongoDropIndex 只出现在**平台生成的回滚语句**里（建索引的回滚是删掉这个索引）。
	// 用户不能提交它：删索引属于「改 / 删已有结构」，平台拿不到执行前的索引定义，
	// 回滚重建不出来（与 SQL 侧拒绝 DROP INDEX 同一口径）。
	MongoDropIndex MongoWriteOp = "dropIndex"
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
	// IndexKeys 是 createIndex 的**键定义 + 同层选项**（扁平文档，例如
	// {"status":1,"name":"status_1","unique":true}）。
	// 变更（建索引）与回滚（drop 之后重建索引）用的是同一份形态。
	IndexKeys string
	// IndexName 是 createIndex 建出来的索引名（取自 IndexKeys 的 name 选项）。
	// 回滚要按 DROP <索引名>，集合里本来就有同名索引时还要拼 <索引名>_dwrollback。
	IndexName string
	// Raw 是原始命令，用于审计与展示。
	Raw string
}

// Signature 返回用于列表展示的简短签名。
func (c *MongoChange) Signature() string { return c.Collection + "." + string(c.Op) }

// mongoChangeRe 匹配 db.<collection>.<op>，与 ParseMongoQuery 同一形态。
var mongoChangeOps = map[string]MongoWriteOp{
	"insertone":        MongoInsertOne,
	"insertmany":       MongoInsertMany,
	"updateone":        MongoUpdateOne,
	"replaceone":       MongoReplaceOne,
	"updatemany":       MongoUpdateMany,
	"deleteone":        MongoDeleteOne,
	"deletemany":       MongoDeleteMany,
	"drop":             MongoDrop,
	"dropcollection":   MongoDropColl,
	"createcollection": MongoCreateColl,
	"createindex":      MongoCreateIndex,
	"dropindex":        MongoDropIndex,
}

// ParseMongoChange 解析并校验一条 MongoDB 变更命令。
//
// 这里只做「是什么操作、改哪个集合」的语法解析；过滤条件与更新文档的合法性
// 在真正执行时由驱动解析（此处提前解析一遍，是为了在提交时就指出
// 「JSON 写错了」，而不是等审批通过之后才失败）。
func ParseMongoChange(raw string) (*MongoChange, error) {
	return parseMongoChange(raw, false)
}

// ParseMongoRollback 解析**回滚脚本**里的一条命令。
//
// 与 ParseMongoChange 的唯一区别：额外放行只由平台生成的形态
// （createCollection / dropIndex，以及 drop 回滚里的 createIndex）。
// 用户提交入口（Prepare / SnapshotChange）必须用 ParseMongoChange，
// 否则用户就能手写 dropIndex 删掉执行前就存在的索引（那种改动没有回滚）。
func ParseMongoRollback(raw string) (*MongoChange, error) {
	return parseMongoChange(raw, true)
}

// parseMongoChange 是两者的实现。rollback 为 true 时放行平台生成的回滚专用形态。
func parseMongoChange(raw string, rollback bool) (*MongoChange, error) {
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
		if ok && !rollback && err == nil {
			// 用户提交入口不接受它：createCollection 是 drop 回滚的一环，
			// 由平台生成；用户手写属于结构变更，回滚要 DROP，不在本次设计范围。
			return nil, fmt.Errorf("%w: createCollection 只由平台在 drop 的回滚里生成，不能直接提交", ErrMongoUnsupported)
		}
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
		return nil, fmt.Errorf("%w: %s（只支持 insertOne / insertMany / updateOne / updateMany / replaceOne / deleteOne / deleteMany / drop / createIndex）", ErrMongoUnsupported, m[3])
	}
	if op == MongoCreateColl {
		// 走到这里说明写成了 db.<集合>.createCollection(...)——createCollection 是库级命令，
		// 只有 db.createCollection("x") 一种写法，这种形态的语义说不清，一律拒绝。
		return nil, fmt.Errorf("%w: createCollection 请写成 db.createCollection(\"集合名\")", ErrMongoUnsupported)
	}

	// 集合名的拆分：只有**不带引号**的 db.shop.users 形态才把前缀当库。
	// 用 getCollection("sys.log") 显式写出来的名字里，点属于集合名本身
	// （sys.log 是很常见的集合名）。不区分这两种写法的话，
	// 回滚语句会变成 db.sys.log.deleteOne —— 库名拼错，回滚直接失效。
	dbName, collName := "", coll
	if m[1] != "" {
		// getCollection("...") 形式：**整个字符串就是集合名**，点号属于名字本身
		// （sys.log 是很常见的集合名）。库一律由工单目标库决定。
		//
		// 但「库前缀 + 带点名字」的组合（shop.sys.log）必须拒绝：执行侧拿到的是
		// (Database="", Collection="shop.sys.log")，若哪里再按最后一个点拆一次库，
		// 就会变成「shop.sys 库里的 log」——与回滚语句里的同一个名字解释不同，
		// 两边写到不同的集合。这种歧义在语句层面无法消除，只能要求用户明确。
		// 判据：带点即合法的集合名写法，但名字里出现「两个及以上点」时，
		// 无法判断是不是「库.库.集合」，拒绝并给出明确写法。
		if strings.Count(coll, ".") >= 2 {
			return nil, fmt.Errorf("%w: getCollection(%q) 的名字里有多个点，无法判断是集合名还是「库.集合」；"+
				"请只写集合名（库由工单的目标库决定）", ErrMongoUnsupported, coll)
		}
	}
	if named := m[1]; named == "" {
		var err error
		dbName, collName, err = SplitDBCollection(coll, "")
		if err != nil {
			return nil, err
		}
		// db.a.b.c.op() 有三段以上：谁指库、谁指集合说不清。
		// 回滚会拼成 getCollection("a.b.c")（当成集合名），与执行侧按
		// 「最后一段是集合、前面全是库」拆出来的结果对不上——直接拒绝，
		// 要求用 getCollection("a.b.c") 明确写成「一个集合名」。
		if strings.Contains(dbName, ".") {
			// 不要引导用户改写成 getCollection("a.b.c")：那个形态同样被拒
			// （见上面 m[1] != "" 的分支），改一个仍然失败的写法比不改更糟。
			return nil, fmt.Errorf("%w: %q 有多段库前缀，无法确定是「库.集合」还是集合名本身；"+
				"请只写 db.<集合>.<操作>(...) 并把库留在工单的目标库上", ErrMongoUnsupported, coll)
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
	case MongoCreateIndex:
		// 两种来源：
		//   - 用户提交的建索引：回滚是 DROP INDEX，第二个参数（options）必须落进
		//     IndexKeys 里，否则回滚时重建不了等价索引（见 mergeIndexOptions）；
		//   - drop 回滚清单里的一环：IndexKeys 由快照生成，已经是「键 + 选项同层」。
		parts := callArgs(args)
		if len(parts) == 0 {
			return nil, fmt.Errorf("createIndex 需要索引键定义参数，例如 db.users.createIndex({\"a\":1}, {\"name\":\"a_1\"})")
		}
		// 第三个参数只能是写进 JSON 的 commitQuorum（mongosh 的签名是
		// createIndex(keys, options, commitQuorum)）。以前只取前两段、其余静默丢弃：
		// `createIndex({"a":1}, {"name":"ia"}, {"unique":true})` 会当成普通索引建出来，
		// 用户以为建了唯一索引——多写的参数必须报出来，而不是猜它想表达什么。
		// 老式 Node callback（function () {...}）同样属于「写了但不生效」，一并拒绝。
		if len(parts) > 2 {
			return nil, fmt.Errorf("%w: createIndex 只接受两个参数（索引键定义、选项），多出来的第 %d 个参数会被忽略；"+
				"选项请并进第二个参数，例如 db.users.createIndex({\"a\":1}, {\"name\":\"ia\", \"unique\":true})",
				ErrMongoUnsupported, len(parts)-1)
		}
		// 两条分支都要过 mongoIndexKeys：它除了规范化键定义，还校验「键的取值」
		// （只认 1 / -1 / "text" / "hashed"）。合并分支只把选项拼进去就 break，
		// 会把 {"status": 0} 这种服务端不认的写法放过去。
		var spec string
		if len(parts) > 1 {
			merged, err := mergeIndexOptions(parts[0], parts[1])
			if err != nil {
				return nil, err
			}
			spec = merged
		} else {
			spec = parts[0]
		}
		keys, err := mongoIndexKeys(spec, rollback, optionFieldNames(parts[1:]))
		if err != nil {
			return nil, err
		}
		ch.IndexKeys = keys
		// IndexKeys 是「键 + 选项同层」的扁平文档，mongoIndexKeys 的处理决定了哪个 name
		// 才是索引名（例如 {"name":1,"name":"idx"} 里键名的那个不算）。交给它一并取出，
		// 不在这里重新 findMongoDocKey——两处各判一次迟早会分叉。
		ch.IndexName = mongoIndexNameOf(keys)
	case MongoDropIndex:
		// 建索引的回滚。只认「一个字符串参数」的写法：
		//   db.users.dropIndex("idx_status")
		// 不认 dropIndex({"status":1})（按键定义删）—— 那是用户口径，回滚清单里不会生成，
		// 而且按键删会连带删掉「另一个名字、同一组键」的索引。
		if !rollback {
			return nil, fmt.Errorf("%w: dropIndex 只由平台在「建索引」工单的回滚里生成，不能直接提交；"+
				"要删索引请让 DBA 在目标库上执行", ErrMongoUnsupported)
		}
		parts := callArgs(args)
		if len(parts) == 0 {
			return nil, fmt.Errorf("dropIndex 需要一个索引名参数，例如 db.users.dropIndex(\"idx_status\")")
		}
		lit := strings.TrimSpace(parts[0])
		if len(lit) < 2 || (lit[0] != '"' && lit[0] != '\'') || lit[len(lit)-1] != lit[0] {
			return nil, fmt.Errorf("dropIndex 的参数必须是索引名字符串，例如 db.users.dropIndex(\"idx_status\")")
		}
		name, uerr := unquoteJSString(lit)
		if uerr != nil {
			return nil, uerr
		}
		if name == "" {
			return nil, fmt.Errorf("dropIndex 的索引名不能为空")
		}
		ch.IndexName = name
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
	if op == MongoCreateIndex {
		// IndexName 已在 case MongoCreateIndex 里由 mongoIndexKeys 的同一份解析取出
		// （见 mongoIndexNameOf），这里只做「必须显式写名字」的策略判断。
		//
		// 用户提交必须显式写 name：不写时服务端按「字段_方向」拼默认名（status_1），
		// 平台算得出名字却算不准——text / hashed / 嵌套字段的默认名规则各不相同，
		// 集合里已有同名索引时服务端还会另起名字。回滚是按名字删的，
		// 名字不确定就删不掉，甚至可能删掉执行前就在的同名索引。
		// 与 SQL 侧「索引必须显式写名字」同一口径。
		//
		// name 类型不对（数字 / 布尔 / 空串）已在 mongoIndexKeys 的
		// validateMongoIndexOptions 里报过（那里对回滚路径同样生效），这里不再重复判断。
		//
		// 回滚路径（rollback=true）不要求：drop 的回滚清单里 name 来自快照，
		// 早期采集的快照可能没有 name，那时只能由服务端自动命名。
		if ch.IndexName == "" && !rollback {
			return nil, fmt.Errorf("%w: createIndex 必须显式写索引名 name，例如 "+
				"db.users.createIndex({\"status\": 1}, {\"name\": \"idx_users_status\"})："+
				"平台靠索引名生成回滚语句，让服务端自动命名会带上服务端的后缀，回滚时无法确定删哪个",
				ErrMongoUnsupported)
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
	rest := strings.TrimSpace(input)

	// 必须写成 db.createCollection(...)：库级命令，库由工单目标库决定。
	// 允许 db. 与方法名之间有空白（db . createCollection("x") 在 JS 里合法）。
	if !strings.HasPrefix(rest, "db") {
		return nil, false, nil
	}
	rest = strings.TrimLeft(rest[2:], " \t\r\n")
	if !strings.HasPrefix(rest, ".") {
		return nil, false, nil
	}
	rest = strings.TrimLeft(rest[1:], " \t\r\n")
	if !strings.HasPrefix(rest, head) {
		return nil, false, nil
	}
	rest = rest[len(head):]
	// 与其它命令同一个边界判断：createCollectionX( 不是它
	if rest != "" && isJSIdentChar(rest[0]) {
		return nil, false, nil
	}
	rest = strings.TrimLeft(rest, " \t\r\n")
	if !strings.HasPrefix(rest, "(") {
		return nil, false, nil
	}
	// rest[1:] 已去掉开头的括号，matchBracketParen 从这里找配对的右括号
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
	// 必须带引号：裸名（createCollection(orders)）在 mongosh 里是「引用变量 orders」，
	// 那个变量是什么值平台无从得知，照着字面拼出集合名就是猜。
	name := strings.TrimSpace(inner)
	if len(name) < 2 || (name[0] != '"' && name[0] != '\'') || name[len(name)-1] != name[0] {
		return nil, true, fmt.Errorf("createCollection 的参数必须是集合名字符串，例如 db.createCollection(\"orders\")")
	}
	// 解转义：mongosh 建的是解析后的名字（"\u006frders" 就是 orders），
	// 平台记录的名字必须与之一致，否则回滚会去建一个别人看不见的集合。
	unq, uerr := unquoteJSString(name)
	if uerr != nil {
		return nil, true, uerr
	}
	if unq == "" {
		return nil, true, fmt.Errorf("createCollection 的集合名不能为空")
	}
	// **不按点拆库**：带引号的写法在 mongosh 里就是一个完整的集合名字面量，
	// 点号属于名字本身（sys.log 是很常见的集合名，见 ParseMongoChange 的同款处理），
	// MongoDB 也没有「库.集合」这种命名空间写法——createCollection("shop.orders")
	// 建的是名字里带点的集合，不是 shop 库里的 orders。库一律由工单目标库决定。
	return &MongoChange{Collection: unq, Op: MongoCreateColl, Raw: input}, true, nil
}

// mergeIndexOptions 把 mongosh 的第二个参数（options）并进第一个参数（键定义）。
//
// mongosh 有两种写法都能建出同一个索引：
//
//	db.c.createIndex({"status": 1}, {"name": "st", "unique": true})
//	db.c.createIndex({"status": 1, "name": "st", "unique": true})
//
// 平台内部只存后一种（扁平文档，见 mongoIndexSpecsWithSkipped），所以这里把前者
// 收敛成后者。**不能像以前那样直接忽略第二个参数**：被忽略的 name / unique /
// expireAfterSeconds 都在改变索引语义，用户建了唯一索引、回滚出来的却是普通索引。
//
// 同一个选项在两处都写时一律拒绝：两处取值是否一致要逐个类型比，
// 而「安静地选一个」在它们不一致时就是静默改变语义。
func mergeIndexOptions(keysArg, optsArg string) (string, error) {
	keys, err := mongoDocArg(keysArg)
	if err != nil {
		return "", fmt.Errorf("索引键定义不合法：%w", err)
	}
	opts, err := mongoDocArg(optsArg)
	if err != nil {
		return "", fmt.Errorf("索引选项不合法：%w", err)
	}
	seenOpts := make(map[string]bool, len(opts))
	for _, kv := range opts {
		if strings.HasPrefix(kv.Key, "$") {
			return "", fmt.Errorf("索引选项里不能有 %s 这类操作符，只支持 name / unique / sparse / hidden / expireAfterSeconds / partialFilterExpression", kv.Key)
		}
		if isKnownUnsupportedIndexOption(kv.Key) {
			return "", fmt.Errorf("索引选项 %s 暂不支持（会改变索引语义，平台无法在回滚时重建等价索引）；"+
				"请去掉该选项，或由 DBA 在目标库上直接建索引", kv.Key)
		}
		if !isMongoIndexOption(kv.Key) {
			return "", fmt.Errorf("不支持的索引选项 %s：只支持 name / unique / sparse / hidden / expireAfterSeconds / partialFilterExpression",
				kv.Key)
		}
		if _, dup := findMongoDocKey(keys, kv.Key); dup {
			// 绝大多数是「同一个选项写了两遍」。但有一类写法也走到这里：
			// createIndex({"name":1}, {"name":"idx"})——用户要索引的字段本身就叫 name。
			// 平台分不出这两种意图，只能要求二选一，并给出后者的出路。
			return "", fmt.Errorf("索引选项 %s 同时写在了键定义与选项里，请只保留一处"+
				"（若你要索引的字段本身就叫 %s，平台无法区分它和索引选项，请由 DBA 在目标库上直接建）",
				kv.Key, kv.Key)
		}
		if !seenOpts[kv.Key] {
			seenOpts[kv.Key] = true
			continue
		}
		// 选项**自身**重复（{"name":"x","name":"y"}）：上面的检查只比「键定义 vs 选项」，
		// 抓不到这一种。mongosh 的对象字面量取最后一个，平台按 findMongoDocKey 取第一个，
		// 两边对同一个名字的理解不同——执行建的与回滚删的可能不是一个索引。
		return "", fmt.Errorf("索引选项 %s 写了多次，无法判断以哪个为准，请只保留一处", kv.Key)
	}
	merged := make(bson.D, 0, len(keys)+len(opts))
	merged = append(merged, keys...)
	merged = append(merged, opts...)
	b, err := bson.MarshalExtJSON(merged, false, false)
	if err != nil {
		return "", fmt.Errorf("索引定义序列化失败：%w", err)
	}
	return string(b), nil
}

// findMongoDocKey 在文档里查找某个字段。
func findMongoDocKey(doc bson.D, key string) (bson.E, bool) {
	for _, kv := range doc {
		if kv.Key == key {
			return kv, true
		}
	}
	return bson.E{}, false
}

// mongoIndexNameOf 从「键 + 选项同层」的扁平文档里取**索引名**：每个 name 字段里，
// 取值是字符串的那个才是索引选项里的 name。
//
// 不能简单地取第一个 name 字段：createIndex({"name":1,"name":"idx"}) 里第一个 name
// 是**键名**（取值 1），第二个才是索引名。按「取值必须是字符串」区分与 mongosh 的
// 解析一致——JS 对象字面量里同名键后者覆盖前者，所以最终生效的 name 就是那个字符串。
//
// 调用方保证文档已经过 mongoIndexKeys（重复 / 类型都校验过），这里只取不校验。
func mongoIndexNameOf(keys string) string {
	doc, err := mongoDocArg(keys)
	if err != nil {
		return ""
	}
	for _, kv := range doc {
		if kv.Key != "name" {
			continue
		}
		if s, ok := kv.Value.(string); ok {
			return s
		}
	}
	return ""
}

// optionFieldNames 收集「来自选项参数」的字段名，供 mongoIndexKeys 区分同名歧义。
//
// 合并之后的文档、来源信息已经丢失，所以必须在合并前记下来。
// 解析失败时返回空集合：那种情况由 mergeIndexOptions 自己报错，不会走到同名判定。
func optionFieldNames(optArgs []string) map[string]bool {
	out := map[string]bool{}
	if len(optArgs) == 0 {
		return out
	}
	doc, err := mongoDocArg(optArgs[0])
	if err != nil {
		return out
	}
	for _, kv := range doc {
		out[kv.Key] = true
	}
	return out
}

// mongoIndexKeys 把 createIndex 的第一个参数规范成**索引键定义文档**的文本。
//
// 要处理两种形态：
//   - 新的：`{"status":1,"name":"status_1","unique":true}`（键与选项在同一层）
//   - 历史的：`{"key":{"status":1},"name":"status_1"}`（mongoIndexSpecs 修正之前的旧快照，
//     以及 ListIndexes 原始形态）。旧快照会一直留在已提交的工单里，
//     不兼容它等于让那些工单点回滚就失败。
//
// 历史形态里以 "key" 字段的形式给出键定义；新形态里没有 key 字段，整段就是键定义。
// 两种都还原成「键定义 + 同级选项」的扁平文档，执行时直接喂给 Indexes().CreateOne。
//
// 返回值是**规范化后的扁平文档文本**。索引名必须从这里取（见 mongoIndexNameOf）：
// 键名恰好叫 name 时（{"name":1,"name":"idx"}）原始文本里有两个 name，只有这里
// 知道哪个是键、哪个是选项。
//
// rollback 为 true 时才接受历史形态：{"key":…} 只会由旧快照生成，用户提交这种写法
// 说明他是从 getIndexes() 的输出里抄来的，而 ListIndexes 的形态里还有 v / ns / key
// 这些**不是键也不是选项**的字段——照着摊平会把它们当成被索引的字段建出错索引。
// 用户提交一律按「键 + 选项同层」校验，历史兼容只留给回滚。
// fromOptions 是**第二个参数（选项）带来的字段名**。
//
// 只有它能区分两种同名情况：
//   - `createIndex({"name": 1}, {"name": "x"})`：第一个参数想要索引一个叫 name 的字段，
//     第二个参数给索引起名 —— 语义有歧义，拒绝（见下面的 hasKey 分支）；
//   - `createIndex({}, {"name": "x"})`：第一个参数空着，name 只来自选项 ——
//     那是「键定义为空」的普通错误，必须报「没有可索引的字段」，不能报同名字段。
//
// 合并之后的文档丢失了这个来源信息，所以由调用方传进来。
func mongoIndexKeys(arg string, rollback bool, fromOptions map[string]bool) (string, error) {
	doc, err := mongoDocArg(arg)
	if err != nil {
		return "", fmt.Errorf("索引键定义不合法：%w", err)
	}
	if len(doc) == 0 {
		return "", fmt.Errorf("索引键定义不能为空，例如 {\"status\":1}")
	}
	keys := doc
	if doc[0].Key == "key" {
		if !rollback {
			return "", fmt.Errorf("%w: createIndex 的键定义请直接写字段，不要套一层 {\"key\": …}"+
				"（那是 ListIndexes 的输出形态），例如 db.users.createIndex({\"status\": 1}, {\"name\": \"idx\"})",
				ErrMongoUnsupported)
		}
		if sub, ok := doc[0].Value.(bson.D); ok {
			rest := doc[1:]
			out := make(bson.D, 0, len(sub)+len(rest))
			out = append(out, sub...)
			out = append(out, rest...)
			// 摊平后可能出现同名字段（{"key":{"a":1},"a":1}），bson.D 允许重复 key，
			// 而服务端按「重复字段」报错；在下面统一查重。
			keys = out
		}
	}
	// bson.D 允许重复 key（UnmarshalExtJSON 不报），而 createIndex 的服务端不接受
	// 重复字段。用户提交的 {"a":1,"a":-1} 若放过，执行时报英文错误；更糟的是
	// 平台各处 findMongoDocKey 取第一个、mongosh 取最后一个，两边理解不同。
	seenKeys := make(map[string]bool, len(keys))
	// optionNames 记下「被当成选项跳过的那些字段名」。hasKey 为 false 时用它区分
	// 两种不同的原因：「压根只写了选项」与「要索引的字段恰好叫 name / unique …」。
	optionNames := make([]string, 0, len(keys))
	// keyFieldNames 只记「来自键定义参数、但名字与选项同名」的字段。
	// 必须排除 fromOptions 里的：那是第二个参数里的真选项，合并后与键定义同处一层，
	// 不排除就会把 createIndex({}, {"name":"x"}) 误报成「字段名叫 name」。
	keyFieldNames := make([]string, 0, len(keys))
	// 校验：至少要有一个非选项字段（键定义），否则 createIndex 会报「no keys」
	hasKey := false
	for _, kv := range keys {
		if strings.HasPrefix(kv.Key, "$") || isMongoIndexOption(kv.Key) {
			optionNames = append(optionNames, kv.Key)
			// 只有「取值像键」的才算歧义：{"name": 1} 是「想索引一个叫 name 的字段」，
			// 而 {"name": "idx_x"} 是用户写了索引名（本该放第二个参数或同层），
			// 后者报「没有可索引的字段」并提示补上字段，比报「同名字段」更贴切。
			if !fromOptions[kv.Key] && mongoIndexValues()[indexKeyValueText(kv.Value)] {
				keyFieldNames = append(keyFieldNames, kv.Key)
			}
			continue
		}
		// 历史形态摊平后用户可能重复写同一个键（{"key":{"a":1},"a":1}）；
		// ListIndexes 的每个文档本来就不带重复字段，这里只是防御。
		if seenKeys[kv.Key] {
			return "", fmt.Errorf("索引键定义里字段 %s 写了多次，无法判断以哪个为准，请只保留一处", kv.Key)
		}
		seenKeys[kv.Key] = true
		// 键的取值也校验：服务端只认 1 / -1 / "text" / "hashed"，写错时在这里给中文提示，
		// 而不是等执行时报 "Values in the index key pattern cannot be 0"。
		if !mongoIndexValues()[indexKeyValueText(kv.Value)] {
			return "", fmt.Errorf("索引类型不支持：字段 %s 的取值只能是 1 / -1 / \"text\" / \"hashed\"，例如 {\"status\":1}", kv.Key)
		}
		hasKey = true
	}
	if !hasKey {
		// 字段名与选项同名：这个键在「键 / 选项划分」里必然被当成选项，平台根区分不了
		// 用户是要「索引一个叫 name 的字段」还是「给索引起名叫 name」。按取值猜类型更危险
		// （{"name":"text"} 本意是给 name 字段建 text 索引，会被读成索引名 "text"，
		// 建出一个语义完全不同的索引），所以这里明确拒绝并交出出路。
		//
		// 注意这条对**回滚重建**同样生效：原集合上「字段名叫 name 的单字段索引」在 drop
		// 的回滚里会进 IndexesSkipped（有告警，不会静默丢），需要 DBA 手工补。
		// 判据只有一条：**键定义参数**里出现了与选项同名的字段（且取值像键，见上面的
		// 收集条件）。不再额外要求「同时写了索引名」——`{"name": 1}` 这种单参数写法，
		// 用户就是想索引一个叫 name 的字段，平台同样分不清，必须给出同样的出路。
		// 而 `createIndex({}, {"name":"x"})` 的 name 全来自选项参数，不会被收集，
		// 自然走下面的「键定义里没有可索引的字段」。
		if len(keyFieldNames) > 0 {
			// 出路按取值分两种：数字方向（1/-1）改写成嵌套路径仍能表达同样的语义，
			// 而 text / hashed 是对字段本身的处理，改名就等于换了一个索引，不能这样引导。
			hint := "或改用嵌套路径如 {\"a.name\": 1}"
			for _, kv := range keys {
				if !isMongoIndexOption(kv.Key) {
					continue
				}
				if _, ok := kv.Value.(string); ok && mongoIndexValues()[indexKeyValueText(kv.Value)] {
					hint = "（text / hashed 不能靠改字段名绕过，请直接由 DBA 在目标库上建）"
					break
				}
			}
			return "", fmt.Errorf("字段名与索引选项同名（%s）时，平台无法区分它是键还是选项，因此不能在本平台建这个索引；"+
				"请由 DBA 在目标库上直接建（这类索引的 drop 回滚也不会自动重建，需要手工补）%s",
				strings.Join(keyFieldNames, " / "), hint)
		}
		// 这个报错绝大多数来自「只写了选项」的文档（{"name":"x"}），但有一类合法写法
		// 会走到这里：顶层只有一个 { "$**": 1 } 的通配索引。**已知限制**：`$**` 以 `$`
		// 开头，被上面的循环当成操作符跳过，于是判成「没有可索引的字段」。
		// 不放开它是因为 keyValueFrom 判不出 `$**` 与普通字段的边界，放开就得为
		// 「哪些 $ 开头的字段算键」再写一套规则——写错会把 wildcardProjection 之类
		// 的真选项当成键。需要通配索引请让 DBA 在目标库上建。
		return "", fmt.Errorf("索引键定义里没有可索引的字段，例如 {\"status\":1}" +
			"（通配索引 {\"$**\": 1} 暂不支持，请由 DBA 在目标库上直接创建）")
	}
	// 选项的**取值**也要在提交时校验：unique:"false"、expireAfterSeconds:"3600" 这类写法
	// 在服务端必报错，但以前要到执行时由 splitMongoIndexModel 才发现——审批通过之后才失败。
	// 这里复用执行侧同一个函数，保证「提交时能过的，执行时不会因为选项形状失败」。
	if err := validateMongoIndexOptions(keys); err != nil {
		return "", err
	}
	b, err := bson.MarshalExtJSON(keys, false, false)
	if err != nil {
		return "", fmt.Errorf("索引键定义序列化失败：%w", err)
	}
	return string(b), nil
}

// mongoIndexValues 是索引键定义里允许出现的值。
//
// 只认 1 / -1 / "text" / "hashed"：createIndex 对其它取值（以及拼错的 "asc"、"desc"）
// 会在服务端报错，而这里提前拒绝能给出「索引类型写错了」的提示。
// 2dsphere / 2d / geoHaystack 不在其列：地理索引需要额外选项（bits / min / max），
// 那些选项执行侧不支持重建（见 isKnownUnsupportedIndexOption），一并拒绝。
func mongoIndexValues() map[string]bool {
	return map[string]bool{"1": true, "-1": true, "text": true, "hashed": true}
}

// indexKeyValueText 把索引键的 BSON 取值规范成文本，用于比对 mongoIndexValues。
//
// 数字只认整数值（mongosh 里写 1 是 int32、1.0 是 double，createIndex 两者都接受）；
// 字符串原样返回（"text" / "hashed"）。其它类型（对象、数组、布尔）返回不可能命中的
// 文本，由调用方按「索引类型不支持」拒绝。
func indexKeyValueText(v any) string {
	switch x := v.(type) {
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if math.Trunc(x) != x {
			return ""
		}
		return strconv.FormatInt(int64(x), 10)
	case string:
		return x
	}
	return ""
}

// splitMongoIndexModel 把「键 + 选项同层」的索引文档拆成 IndexModel 的两部分。
//
// mongosh: db.c.createIndex({"status":1, "name":"st", "unique":true})
// 驱动:    IndexModel{Keys: {"status":1}, Options: {name:"st", unique:true}}
// 两者必须分开——把 name 当成键，建出来的就是 status_1_name_1_unique_true 这种错索引。
func splitMongoIndexModel(spec string) (keys bson.D, opts *options.IndexOptionsBuilder, err error) {
	doc, err := mongoDocArg(spec)
	if err != nil {
		return nil, nil, fmt.Errorf("索引键定义不合法：%w", err)
	}
	optDoc := bson.D{}
	for _, kv := range doc {
		if isMongoIndexOption(kv.Key) {
			optDoc = append(optDoc, kv)
			continue
		}
		if isKnownUnsupportedIndexOption(kv.Key) {
			return nil, nil, fmt.Errorf("索引选项 %s 暂不支持自动重建（会改变索引语义），请手工重建该索引", kv.Key)
		}
		keys = append(keys, kv)
	}
	if len(keys) == 0 {
		return nil, nil, fmt.Errorf("索引键定义里没有可索引的字段")
	}
	if len(optDoc) == 0 {
		return keys, nil, nil
	}
	// **每一个选项都必须被设置上去**：静默丢掉一个（比如 TTL 的 expireAfterSeconds、
	// 部分索引的 partialFilterExpression），重建出来的索引语义就变了，
	// 而且不会有任何报错——用户以为索引回来了，其实是个残次品。
	// 所以下面的 default 分支一律报错，宁可不回滚成功，也不静默建错。
	opts = options.Index()
	for _, kv := range optDoc {
		switch kv.Key {
		case "name":
			v, ok := kv.Value.(string)
			if !ok || v == "" {
				return nil, nil, fmt.Errorf("索引选项 name 必须是字符串")
			}
			opts.SetName(v)
		case "unique":
			v, ok := kv.Value.(bool)
			if !ok {
				return nil, nil, fmt.Errorf("索引选项 unique 必须是布尔值")
			}
			opts.SetUnique(v)
		case "sparse":
			v, ok := kv.Value.(bool)
			if !ok {
				return nil, nil, fmt.Errorf("索引选项 sparse 必须是布尔值")
			}
			opts.SetSparse(v)
		case "hidden":
			v, ok := kv.Value.(bool)
			if !ok {
				return nil, nil, fmt.Errorf("索引选项 hidden 必须是布尔值")
			}
			opts.SetHidden(v)
		case "expireAfterSeconds":
			// BSON 数字可能是 int32 / int64 / double（mongosh 里写 3600 是 int32，
			// 但扩展 JSON 反序列化后可能是 int32 或 int64），三种都要认
			var secs int64
			switch v := kv.Value.(type) {
			case int32:
				secs = int64(v)
			case int64:
				secs = v
			case float64:
				// 驱动只接受 int32；小数秒与超范围都是「静默改变语义」，直接拒
				if math.Trunc(v) != v {
					return nil, nil, fmt.Errorf("索引选项 expireAfterSeconds 必须是整数秒")
				}
				secs = int64(v)
			default:
				return nil, nil, fmt.Errorf("索引选项 expireAfterSeconds 必须是数字")
			}
			if secs < math.MinInt32 || secs > math.MaxInt32 {
				return nil, nil, fmt.Errorf("索引选项 expireAfterSeconds=%d 超出范围，请手工重建该索引", secs)
			}
			opts.SetExpireAfterSeconds(int32(secs))
		case "partialFilterExpression":
			v, ok := kv.Value.(bson.D)
			if !ok {
				return nil, nil, fmt.Errorf("索引选项 partialFilterExpression 必须是文档")
			}
			opts.SetPartialFilterExpression(v)
		default:
			return nil, nil, fmt.Errorf("索引选项 %s 暂不支持自动重建（会改变索引语义，不能静默丢弃）", kv.Key)
		}
	}
	return keys, opts, nil
}

// validateMongoIndexOptions 校验「键 + 选项同层」文档里每一个选项的取值。
//
// 与 splitMongoIndexModel 的 switch **必须一一对应**：那边是执行时真正下发的代码，
// 这边是提交时的提前拦截。以前只有那边校验，导致 unique:"false"、
// expireAfterSeconds:"3600" 这类写法提交能过、审批通过后执行必败。
//
// 复用方式不是直接调 splitMongoIndexModel：那边顺带拆键、构造 options.Index()，
// 而解析阶段只需要「能不能过」。两边判据（类型 / 整数 / int32 范围）保持一致。
func validateMongoIndexOptions(doc bson.D) error {
	for _, kv := range doc {
		if !isMongoIndexOption(kv.Key) {
			continue
		}
		switch kv.Key {
		case "name":
			if v, ok := kv.Value.(string); !ok || v == "" {
				return fmt.Errorf("索引选项 name 必须是非空字符串")
			}
		case "unique", "sparse", "hidden":
			if _, ok := kv.Value.(bool); !ok {
				return fmt.Errorf("索引选项 %s 必须是布尔值（true / false），例如 {\"%s\": true}", kv.Key, kv.Key)
			}
		case "expireAfterSeconds":
			var secs int64
			switch v := kv.Value.(type) {
			case int32:
				secs = int64(v)
			case int64:
				secs = v
			case float64:
				if math.Trunc(v) != v {
					return fmt.Errorf("索引选项 expireAfterSeconds 必须是整数秒")
				}
				secs = int64(v)
			default:
				return fmt.Errorf("索引选项 expireAfterSeconds 必须是数字（秒），例如 {\"expireAfterSeconds\": 3600}")
			}
			if secs < 0 {
				// TTL 语义要求非负：负数服务端不接受，也不存在「过期时间在过去的合法索引」
				return fmt.Errorf("索引选项 expireAfterSeconds 不能是负数")
			}
			if secs > math.MaxInt32 {
				return fmt.Errorf("索引选项 expireAfterSeconds=%d 超出范围（最大 %d）", secs, math.MaxInt32)
			}
		case "partialFilterExpression":
			if _, ok := kv.Value.(bson.D); !ok {
				return fmt.Errorf("索引选项 partialFilterExpression 必须是文档，例如 {\"status\": {\"$exists\": true}}")
			}
		}
	}
	return nil
}

// unquoteJSString 解掉一个 JS 字符串字面量的引号并处理常见转义。
//
// 只处理 \\ \" \' \n \t \r \uXXXX：这是 mongosh 里集合名可能出现的全部形态。
// 不做成完整的 JS 词法器——用不到，而漏解 \uXXXX 会让平台记录的名字与
// mongosh 实际建出来的不一致（"\u006frders" 实际是 orders）。
func unquoteJSString(lit string) (string, error) {
	if len(lit) < 2 {
		return "", fmt.Errorf("不是合法的字符串字面量")
	}
	quote := lit[0]
	if quote != '"' && quote != '\'' {
		return "", fmt.Errorf("不是合法的字符串字面量")
	}
	if lit[len(lit)-1] != quote {
		return "", fmt.Errorf("字符串未闭合")
	}
	body := lit[1 : len(lit)-1]
	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' {
			// 未转义的另一种引号视为出错：引号本身必须转义
			if c == quote {
				return "", fmt.Errorf("字符串里有未转义的 %q", string(quote))
			}
			b.WriteByte(c)
			continue
		}
		if i+1 >= len(body) {
			return "", fmt.Errorf("字符串以反斜杠结尾")
		}
		i++
		switch body[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '\\', '"', '\'', '`':
			b.WriteByte(body[i])
		case 'u':
			if i+4 >= len(body) {
				return "", fmt.Errorf("\\u 转义不完整")
			}
			v, err := strconv.ParseUint(body[i+1:i+5], 16, 32)
			if err != nil {
				return "", fmt.Errorf("\\u 转义不合法：%w", err)
			}
			b.WriteRune(rune(v))
			i += 4
		default:
			// 其它转义（\x41、\0 等）不猜，原样保留反斜杠
			b.WriteByte('\\')
			b.WriteByte(body[i])
		}
	}
	return b.String(), nil
}

// jsQuote 把一个字符串写成 mongosh 里的双引号字面量（转义反斜杠与双引号）。
//
// 生成 drop 回滚的 createCollection 参数用：集合名可能含点号、空格甚至引号，
// 直接 fmt.Sprintf("%s") 拼进去会生成语法错误的语句。
func jsQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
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
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// isMongoIndexOption 判断字段名是不是 createIndex 的**选项**而非被索引的键。
//
// 这决定了「索引里到底有哪些键」：options 字段不能被当成键去建索引，
// 否则重建出来的索引与原来的语义不同（例如把 name:"status_1" 当成一个键）。
//
// 只列**执行侧真的会重建**的选项（见 splitMongoIndexModel 的 switch）。
// 不认识的字段不要塞进这个名单：塞进来等于「识别为选项 → 执行时 default 分支报错」
// 或者（更糟）漏进 keys 变成被索引的字段。两边保持一一对应。
func isMongoIndexOption(k string) bool {
	switch k {
	case "name", "unique", "sparse", "hidden", "expireAfterSeconds", "partialFilterExpression":
		return true
	}
	return false
}

// isKnownUnsupportedIndexOption 是「确实是索引选项、但执行侧不重建」的字段。
//
// 必须单独认出来再拒绝：漏进 keys 会把 collation / weights 当成被索引的字段，
// 建出一个完全不同的索引；而静默丢弃又会让索引语义变样。所以遇到就报错。
func isKnownUnsupportedIndexOption(k string) bool {
	switch k {
	case "collation", "weights", "default_language", "language_override", "textIndexVersion",
		"storageEngine", "wildcardProjection", "bits", "min", "max", "2dsphereIndexVersion",
		"background":
		return true
	}
	return false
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

// MongoIndexCreation 是一次「建索引」执行后才知道的事实。
//
// 为什么要回报：索引名可能与语句里写的**不一样**——集合里已有同名索引时执行侧会
// 改名为 `<名字>_dwrollback`（见 mongoFreeIndexName）。而回滚语句（`dropIndex 名字`）
// 在提交时就已经生成并落库了，那时用的是提交时的快照，与执行那一刻的索引列可能不同
// （审批期间别人建了 / 删了同名索引）。不回报的话，回滚可能删掉别人的索引，或因为
// 名字对不上而失败、把整单卡死在回滚上。
//
// 所以执行成功后由调用方用 UseName 重新生成回滚语句（见 changesvc.ExecuteChange），
// 与 INSERT 执行后补主键是同一套机制。
type MongoIndexCreation struct {
	// WantName 是语句里写的索引名（快照里记的那个）。
	WantName string
	// UseName 是执行时实际建成的索引名。与 WantName 不同即说明发生了改名。
	UseName string
}

// Renamed 表示执行时发生了改名。
func (c *MongoIndexCreation) Renamed() bool {
	return c != nil && c.WantName != "" && c.UseName != "" && c.WantName != c.UseName
}

// MongoIndexCreator 是「执行变更时能回报实际索引名」的可选能力。
//
// 做成可选接口而不是改 ExecMongoChangeOn 的签名：那条签名被四个地方共用
// （前向执行、回滚脚本逐条执行、测试替身），加返回值要全改一遍，而只有
// 「用户提交的建索引」这一个场景需要这份信息。
//
// 实现方是具体的 mongo 适配器（它自己知道怎么建连接）；changesvc 拿到 Backend 后
// 用类型断言取它，取不到就退回原路径「执行完不回报」（回滚保留提交时那份）。
type MongoIndexCreator interface {
	// ExecIndexed 执行一条脚本，并回报「建索引」那次的实际索引名。
	// 脚本里没有建索引命令时 created 为 nil。
	ExecIndexed(ctx context.Context, database, script string) (int64, *MongoIndexCreation, error)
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
	n, _, err := ExecMongoScriptIndexed(ctx, ad, database, script)
	return n, err
}

// ExecMongoScriptIndexed 与 ExecMongoScript 相同，但额外回报执行时产生的索引名。
//
// 只有「前向执行一条建索引命令」会带回 created（回滚脚本里的命令都没有它）。
// 单独开一个函数而不是加参数：ExecMongoScript 还被回滚路径与测试用着，
// 它们不关心索引名，也没有理由被迫传一个 nil。
func ExecMongoScriptIndexed(ctx context.Context, ad Adapter, database, script string) (int64, *MongoIndexCreation, error) {
	var created *MongoIndexCreation
	n, err := execMongoScript(script, func(_ int, ch *MongoChange) (int64, error) {
		target, terr := MongoChangeTarget(ad, ch.Database, ch.Collection)
		if terr != nil {
			return 0, terr
		}
		defer target.Close()
		if ch.Op == MongoCreateIndex {
			n, c, cerr := ExecMongoChangeIndexedOn(ctx, target, ch)
			if c != nil {
				created = c
			}
			return n, cerr
		}
		return execMongoChangeCore(ctx, target, ch)
	}, database)
	if err != nil {
		return n, nil, err
	}
	return n, created, nil
}

// ExecIndexed 实现 MongoIndexCreator：在 mongoAdapter 自身上建连接并执行脚本。
//
// 直接复用 ExecMongoScriptIndexed（它除了「回报索引名」与普通执行完全相同）。
// 不在这里另写一份执行循环：两条路径一旦分叉，「前向执行」与「回滚执行」
// 对同一条命令的处理迟早会不一致。
func (a *mongoAdapter) ExecIndexed(ctx context.Context, database, script string) (int64, *MongoIndexCreation, error) {
	return ExecMongoScriptIndexed(ctx, a, database, script)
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
		ch, err := ParseMongoRollback(stmt)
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
	// 入参**已经是拆好的**库与集合（调用方给的是 ch.Database / ch.Collection，
	// 那是 ParseMongoChange 拆完的结果）。这里再 SplitDBCollection 一次会把
	// 集合名里的点当库前缀再拆一遍：名为 "sys.log" 的集合被改成「sys 库里的 log」，
	// 变更与快照都落到错误的库，而回滚语句写的是 sys.log——两边指向不同集合。
	dbName, collName := database, collection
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
	// 同上：入参已是拆好的库与集合，不能再按点拆（集合名里的点属于名字本身）
	dbName, collName := database, collection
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
	if ch.Op == MongoCreateIndex {
		// 建索引走带回报的那条路径，丢掉回报（这里没有调用方需要它）
		n, _, err := ExecMongoChangeIndexedOn(ctx, target, ch)
		return n, err
	}
	return execMongoChangeCore(ctx, target, ch)
}

// ExecMongoChangeIndexedOn 执行一条变更，并在建索引时回报**实际使用的索引名**。
//
// 只有 MongoCreateIndex 会带回报（其余操作 affected 之外没有「执行后才知道」的事实）。
// 抽成独立入口是为了让 changesvc 在前向执行成功后能按真实索引名重写回滚语句。
func ExecMongoChangeIndexedOn(ctx context.Context, target *ChangeTarget, ch *MongoChange) (int64, *MongoIndexCreation, error) {
	if ch.Op != MongoCreateIndex {
		n, err := execMongoChangeCore(ctx, target, ch)
		return n, nil, err
	}
	coll := target.Client.Database(target.Database).Collection(target.Collection)
	// mongosh 的 createIndex 与驱动的 Indexes().CreateOne 参数形态不同：前者是
	// **一个**「键 + 选项同层」的文档，后者要求把「键」与「选项」拆到
	// IndexModel.Keys / IndexModel.Options 两处。直接整段塞进 Keys 会把
	// name / unique 当成被索引的字段（建出来的索引是错的），所以这里先拆。
	keys, opts, err := splitMongoIndexModel(ch.IndexKeys)
	if err != nil {
		return 0, nil, err
	}
	// 名字被占用时改名，否则 CreateOne 报 IndexOptionsConflict / IndexKeySpecsConflict，
	// 整条工单失败。**改名的结果必须回报**：回滚是按名字删的，名字变了回滚就得跟着变。
	useName, err := mongoFreeIndexName(ctx, coll, ch.IndexName, keys)
	if err != nil {
		return 0, nil, err
	}
	if useName != "" {
		// 必须覆盖而不是新加选项——opts 可能是 nil，SetName 会自己建。
		if opts == nil {
			opts = options.Index()
		}
		opts.SetName(useName)
	} else {
		useName = ch.IndexName
	}
	if _, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: keys, Options: opts}); err != nil {
		return 0, nil, fmt.Errorf("mongo createIndex: %w", err)
	}
	// 建索引不改文档，按 0 记（与 SQL 的 DDL 一致）
	return 0, &MongoIndexCreation{WantName: ch.IndexName, UseName: useName}, nil
}

// execMongoChangeCore 是除建索引之外的执行实现。
func execMongoChangeCore(ctx context.Context, target *ChangeTarget, ch *MongoChange) (int64, error) {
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
	case MongoCreateIndex:
		// 已在 ExecMongoChangeIndexedOn 里处理（它要回报实际索引名）。
		// 走到这里说明调用方绕过了那个入口，属于编码错误，不能静默当成成功。
		return 0, fmt.Errorf("内部错误：createIndex 必须走 ExecMongoChangeIndexedOn")
	case MongoDropIndex:
		// 建索引工单的回滚。按名字删：本次建出来的就是这个名字
		// （撞名时执行侧已改名，回滚语句在执行后会用实际名字重写，见 changesvc.ExecuteChange）。
		if ch.IndexName == "" {
			return 0, fmt.Errorf("dropIndex 缺少索引名")
		}
		if err := coll.Indexes().DropOne(ctx, ch.IndexName); err != nil {
			// 索引已经不在了（被别人删了 / 上一次回滚已成功）时按成功处理：
			// 「把这个索引删掉」的目标已经达成，再报错会让整单回滚停在这里，
			// 前面已撤的子单不受影响、后面的子单撤不掉。与 MongoDrop 对
			// 「drop 一个不存在的集合」的容忍口径一致（那边靠驱动吞 NamespaceNotFound）。
			// **只容忍这一种**：权限不足、网络错误仍然照常报出来。
			if mongoIndexNotFound(err) {
				// 记一条日志：这是「回滚报成功、但其实什么都没删」的唯一线索。
				// 不改成返回错误（会重新引入整单卡死），也不塞进 affected（0 已经表达
				// 「没删到东西」）；DBA 看到 affected=0 且这条日志，就知道索引早已不在。
				log.Printf("mongo dropIndex %s: 索引已不存在，按成功处理（回滚目标已达成）", ch.IndexName)
				return 0, nil
			}
			return 0, fmt.Errorf("mongo dropIndex %s: %w", ch.IndexName, err)
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%w: %s", ErrMongoUnsupported, ch.Op)
}

// mongoIndexNotFound 判断错误是不是「索引不存在」（服务端错误码 27 IndexNotFound）。
//
// 不能用字符串匹配错误文案：驱动与服务端的英文措辞会随版本变。
func mongoIndexNotFound(err error) bool {
	var de mongo.CommandError
	if errors.As(err, &de) {
		return de.Code == 27 || de.Name == "IndexNotFound"
	}
	return false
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
	// Indexes 是 drop 前采集、且**能在回滚里重建**的索引（扁平文档：键 + 选项同层）。
	// 采集到但重建不了的（collation / weights 等不支持的选项、没有键定义的坏索引）
	// 不在这个列表里，而是记进 IndexesSkipped 并告警，避免回滚跑到那条才失败。
	Indexes []string `json:"indexes,omitempty"`
	// IndexesSkipped 是**没能采集到**的索引名（例如只有选项没有键的坏索引）。
	// 非空时回滚会少建这几个索引，必须告警，不能静默「成功」。
	IndexesSkipped []string `json:"indexes_skipped,omitempty"`
	// IndexNameUsed 是**执行时实际建成的索引名**。
	//
	// 提交阶段它是空的（那时还没执行，也不知道会不会撞名）；执行成功后由
	// changesvc.ExecuteChange 填入实际名字并据此重写回滚语句（见 MongoIndexCreation）。
	// 落库后这一份就是审计与回滚的唯一依据：回滚删的是这个名字，不是语句里写的那个。
	//
	// 以前的 IndexNameTaken 只记「提交时有没有同名索引」这个布尔值，执行期却按
	// 执行那一刻的列表重新判定，两边隔着审批会对不上——那个字段已删除。
	IndexNameUsed string `json:"index_name_used,omitempty"`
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
				snap.Indexes, snap.IndexesSkipped = mongoIndexSpecsWithSkipped(items)
			}
		}
	case MongoCreateIndex:
		// 建索引不动文档，也不需要在提交时判断会不会撞名。
		//
		// 撞名判定必须发生在**执行那一刻**（见 mongoFreeIndexName）：提交到执行隔着
		// 审批，期间别人建了 / 删了同名索引都很正常，提交时的判定到执行时已经过期。
		// 所以快照里不记这个布尔值，IndexNameUsed 留空，等执行成功后由
		// changesvc.ExecuteChange 用实际建成的名字填上并重写回滚语句。
		//
		// 这里仍然把索引列表读一遍并记进 Indexes：审批人需要知道「执行前这个集合上
		// 已经有哪些索引」，否则看到执行后多出一个 `_dwrollback` 会以为是建错了。
		cur, err := coll.Indexes().List(ctx)
		if err != nil {
			return nil, fmt.Errorf("mongo list indexes: %w", err)
		}
		defer cur.Close(ctx)
		var items []bson.D
		if err := cur.All(ctx, &items); err != nil {
			return nil, fmt.Errorf("mongo list indexes: %w", err)
		}
		snap.Indexes, snap.IndexesSkipped = mongoIndexSpecsWithSkipped(items)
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
	// 试查是**诊断**，不能拖慢提交：零命中恰恰意味着用不上索引（COLLSCAN），
	// 逐键试查是 1+2N 次全表扫描。所以既限总预算，也限条件个数——
	// 条件多到 4 个以上时，拆分结果对用户也没多大指导意义。
	const (
		hintBudget   = 800 * time.Millisecond
		hintMaxKeys  = 3
		hintPerQuery = 300 * time.Millisecond
	)
	budget := time.Now().Add(hintBudget)
	count := func(f bson.D) (int64, bool) {
		if time.Now().After(budget) {
			return 0, false
		}
		c, cancel := context.WithTimeout(ctx, hintPerQuery)
		defer cancel()
		n, err := coll.CountDocuments(c, f)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	// 条件多时不做拆分试查：结果对用户也没有指导意义，还白花预算
	if len(filter) > hintMaxKeys {
		return head + "条件里有多个字段，建议逐个去掉后在查询页试查，确认是哪个条件筛空的结果。"
	}
	full, ok := count(filter)
	if !ok {
		// 试查没跑完（超预算 / 报错）：不要把它说成「确认没命中」，改为建议手工核对
		return head + "集合较大或条件较复杂，平台没能在限定时间内逐字段试查，请到查询页确认条件是否筛空。"
	}
	if full > 0 {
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

// mongoIndexSpecsWithSkipped 从 ListIndexes 结果里取出可重建的索引（跳过 _id_ 默认索引），
// 并返回**重建不了或采集不到**的索引名。
//
// 这些索引在回滚里不会被重建，而回滚本身会「成功」——用户以为集合恢复了，
// 其实少了几个索引。所以上层必须拿这个列表给出告警，不能静默跳过。
//
// 「重建不了」在生成侧就判掉（复用 splitMongoIndexModel 试跑）：否则回滚脚本会带着
// 一条执行时必失败的 createIndex，跑到那里才中止，前面的文档已恢复、后面的索引一个不建。
func mongoIndexSpecsWithSkipped(items []bson.D) (specs []string, skipped []string) {
	out := specs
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
		// 只保留键定义：name / unique 之外的选项（部分索引的 partialFilterExpression、
		// collation 等）一并带上——丢一个就会让重建出来的索引语义不同。
		//
		// 输出形态是 **一个扁平的文档**（键 + 选项同一层，如 {"status":1,"unique":true}），
		// 因为它直接对应 mongosh 的 `db.x.createIndex({...})`；早先在这里包了一层
		// {"key":{...},"name":"..."}，生成的回滚语句就变成了
		// `createIndex({"key":{...}})`——把 key / name 当成被索引的字段，重建出的索引是错的。
		spec := bson.D{}
		for _, kv := range idx {
			switch kv.Key {
			case "v", "ns":
				// v 是索引格式版本、ns 是命名空间：createIndex 不接受它们（也不会改变语义）
				continue
			case "key":
				// ListIndexes 把键定义放在 key 字段里，摊平到顶层
				if sub, ok := kv.Value.(bson.D); ok {
					spec = append(spec, sub...)
				}
				continue
			default:
				spec = append(spec, bson.E{Key: kv.Key, Value: kv.Value})
			}
		}
		if len(spec) == 0 {
			skipped = append(skipped, name)
			continue
		}
		b, err := bson.MarshalExtJSON(spec, false, false)
		if err != nil {
			skipped = append(skipped, name)
			continue
		}
		text := string(b)
		// **生成侧必须与执行侧共用同一个判定**：采到的索引里有些形态执行时一定重建不了
		// （不支持的选项如 collation / weights / 2dsphereIndexVersion，或者压根没有键定义）。
		// 以前这里不判，回滚脚本照样生成，等到执行到那条才报错——而 execMongoScript 是
		// 「解析失败即中止」，前面的文档已经恢复了、后面的索引一个都不建，
		// 整单标成回滚失败，集合停在「有数据、缺索引」的半残状态。
		// 现在在这里就过滤掉并记进 skipped，由调用方告警。
		if _, _, rerr := splitMongoIndexModel(text); rerr != nil {
			skipped = append(skipped, name)
			continue
		}
		out = append(out, text)
	}
	return out, skipped
}

// BuildMongoRollback 根据前置快照生成回滚命令（mongosh 写法）。
//
// 与 Redis 侧同一个思路：把它们恢复成我动它们之前的样子。
//   - update 的文档：replaceOne({_id}, 原文档) —— 整条覆盖，不怕 $unset / $inc 之类
//   - delete 的文档：insertOne(原文档)
//   - insert 的文档：deleteOne({_id}) —— _id 由平台在执行后从插入结果里补上
//   - drop 的集合：create 集合 + 逐条 insertOne + 重建索引
//   - createIndex 建的索引：dropIndex(名字) —— 名字被占用时执行侧会改名，
//     这里按**执行时实际建成的**那个名字删（snap.IndexNameUsed，执行后由
//     changesvc.ExecuteChange 填好并重算）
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

	if ch.Op == MongoCreateIndex {
		return buildCreateIndexRollback(ch, res, snap)
	}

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
		if !snap.Existed || len(snap.Docs) == 0 {
			return mongoNoopRollback(ch, res, snap, "更新")
		}
		var parts []string
		for _, d := range snap.Docs {
			parts = append(parts, fmt.Sprintf(`db.%s.replaceOne({"_id": %s}, %s)`, res, d.ID, d.Doc))
		}
		return parts, ""

	case MongoDeleteOne, MongoDeleteMany:
		if !snap.Existed || len(snap.Docs) == 0 {
			return mongoNoopRollback(ch, res, snap, "删除")
		}
		var parts []string
		for _, d := range snap.Docs {
			parts = append(parts, fmt.Sprintf(`db.%s.insertOne(%s)`, res, d.Doc))
		}
		return parts, ""

	case MongoDrop, MongoDropColl:
		if !snap.Existed {
			// **不能复用 mongoNoopRollback**：它的空操作是 deleteMany，
			// 而 deleteMany / insertOne 作用在不存在的集合上会**隐式创建空集合**——
			// 「回滚」反而造出一个原本不存在的集合。
			//
			// updateMany 不带 upsert（见 ExecMongoChangeOn 的 MongoUpdateMany 分支），
			// 匹配 0 条时不建集合、不改数据。
			//
			// 更新文档用 `{"$set": {}}` 而不是 `{}`：后者一个操作符都没有，服务端会报
			// "Update document requires atomic operators"；`{"$set": {}}` 带操作符、能通过
			// 语法校验，而条件 `$in: []` 恒 0 命中，永远不会真正写字段。
			return []string{fmt.Sprintf(`db.%s.updateMany({"_id": {"$in": []}}, {"$set": {}})`, res)},
				"执行前集合不存在，这条命令没有删除任何数据（平台回滚语句是空操作）。"
		}
		// createCollection 的参数是**集合名**，不是命名空间：库由工单目标库决定，
		// 名字里的点属于名字本身。所以这里用 snap.Collection / ch.Collection 的
		// 纯名字，不能把 db. 前缀拼进去（拼了会建出 "shop.orders" 这种名字）。
		collName := snap.Collection
		if collName == "" && ch != nil {
			collName = ch.Collection
		}
		parts := []string{fmt.Sprintf(`db.createCollection(%s)`, jsQuote(collName))}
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
		if len(snap.IndexesSkipped) > 0 {
			// 少建索引也要说出来：回滚会「成功」，但集合不是原来的样子
			extra := "以下索引没能采集到定义，回滚不会重建它们，请执行后手工重建：" + strings.Join(snap.IndexesSkipped, "、")
			if warn != "" {
				warn += "；" + extra
			} else {
				warn = extra
			}
		}
		return parts, warn
	}
	return nil, "这种操作不支持自动生成回滚"
}

// mongoRollbackIndexSuffix 是「索引名被占用」时追加的后缀。
//
// 执行侧建索引与 drop 的回滚重建索引都会用到它。历史上 drop 的回滚直接用快照里的
// 原名字（那时回滚是先把集合删掉再重建，名字必然空着），现在多了「集合里本来就有
// 同名索引」的可能（同名索引与回滚重建的索引定义不同，或用户建索引时撞名），
// 沿用原名字会直接冲突。
const mongoRollbackIndexSuffix = "_dwrollback"

// 回滚要删的索引名**不由快照推断**：MongoChangeSnapshot.IndexNameUsed 由执行期回报，
// 提交时生成的那一份只是预览（名字取语句里写的那个）。
//
// 为什么不推断——这里踩过坑：以前按提交时快照的 IndexNameTaken 推，而执行期按执行
// 那一刻的索引列表重新判定要不要改名（mongoFreeIndexName）。两者隔着审批：
//   - 提交时没占用、执行前别人建了同名索引 → 执行建成 `<名字>_dwrollback`，
//     而落库的回滚仍写原名 → **删掉别人执行前就有的索引**；
//   - 提交时占用了、执行前又被删掉 → 执行建成原名，回滚却写 `<名字>_dwrollback`
//     → IndexNotFound，整单回滚卡死。
// 现在由执行期回报实际名字（MongoIndexCreation），changesvc.ExecuteChange 在执行
// 成功后重写回滚语句，与 INSERT 执行后补主键是同一套机制。

// freeIndexNameFrom 由「这个名字是否已被占用」推出第 1 个候选索引名。
//
// 只是 indexNameCandidate(want, 1) 的布尔包装，留作单测与「只有一个候选」的调用方
// 使用。**真正的分配逻辑在 mongoFreeIndexName**（它会继续往后找空闲名）。
func freeIndexNameFrom(taken bool, want string) string {
	if want == "" || !taken {
		return want
	}
	return indexNameCandidate(want, 1)
}

// buildCreateIndexRollback 生成「建索引」这条变更的回滚：删掉本次建的那个索引。
//
// 删哪个名字由 snap.IndexNameUsed 决定（执行成功后由 changesvc.ExecuteChange 填入
// 实际建成的名字），而不是在这里用提交时的快照重新推断——提交时快照里的占用情况
// 与执行那一刻可能不同（审批期间别人建了 / 删了同名索引），推断出来的名字会与
// 执行结果对不上：轻则回滚 IndexNotFound 卡死整单，重则把别人执行前就有的索引删掉。
//
// **为什么不比较键定义**：用户名下只有一个索引名，删掉它就是把结构恢复成执行前
// 的样子；同名索引若在执行前就存在，执行侧会改名（mongoFreeIndexName），
// 本次建出来的就是改名后的那个，这里删的也正是它。
func buildCreateIndexRollback(ch *MongoChange, res string, snap *MongoChangeSnapshot) ([]string, string) {
	name := ""
	if snap != nil {
		name = snap.IndexNameUsed
	}
	if name == "" {
		// 没有实际索引名：提交时生成的这一份只是「预览」，执行后会被真实名字覆盖
		// （见 changesvc.ExecuteChange）。预览用语句里写的名字，与实际不一致时
		// 由执行后的重写纠正。
		name = ch.IndexName
	}
	if name == "" {
		// 连语句里都没写名字（只可能来自早期快照生成的回滚清单）：删不了，如实告警。
		return nil, "这条建索引命令没有记录索引名，平台无法生成回滚语句"
	}
	cmd := fmt.Sprintf(`db.%s.dropIndex(%s)`, res, jsQuote(name))
	warn := ""
	if snap != nil && snap.IndexNameUsed != "" && ch.IndexName != "" && snap.IndexNameUsed != ch.IndexName {
		// 执行时改了名——审批人看到的是「执行后的索引名与语句里写的不一样」，
		// 这件事必须说出来，否则会以为建错了、或者以为回滚删错了索引。
		warn = fmt.Sprintf("执行前集合里已有名为 %s 的索引，本次建成的是 %s，回滚删除的是 %s",
			ch.IndexName, snap.IndexNameUsed, snap.IndexNameUsed)
	}
	return []string{cmd}, warn
}

// mongoFreeIndexName 返回本次 CreateOne 应该用的索引名。
//
// 返回空串表示「按 IndexKeys 里原有的名字建」——集合里没有同名索引时保持原样，
// 这是绝大多数情况（drop 的回滚重建、用户建一个全新的索引）。
//
// 名字已被占用时依次试 `<名字>_dwrollback`、`<名字>_dwrollback_2`…
// （拼接规则见 indexNameCandidate，与执行侧共用）。
//
// **为什么不能直接报错**：drop 的回滚会先 createCollection 再重建索引，
// 若中途失败后重试（或集合被别的进程抢先建出来并带了同名索引），报错会让整单
// 回滚失败；改名能建出一个语义等价的索引，且回滚语句里写的是「执行时用的名字」，
// 再回滚时删的正是这一个，不会误删原有的同名索引。
//
// **为什么候选名本身也要查**：`<名字>_dwrollback` 可能已经存在（上一张撞名工单
// 执行过还没回滚、或 DBA 手工建过）。以前只加一次后缀，这种情况 CreateOne 直接
// 冲突、整单失败；而且建不成时回滚仍指向那个名字，会把别人原有的索引删掉。
//
// 占位者与本次**键相同**时**不改名**：那种情况下用户的意图是「确认/补一个同名索引」，
// 让 CreateOne 走服务端语义——键与选项都一致就幂等成功（返回已有索引），选项不同则
// 报 IndexOptionsConflict 暴露给 DBA。改名建出来的会是一个**键完全相同的重复索引**
// （MongoDB 允许，额外占用存储与写放大），而用户以为自己只是确认了一下。
// 只有键不同才是「别人的索引」，才需要改名避开。
func mongoFreeIndexName(ctx context.Context, coll *mongo.Collection, want string, keys bson.D) (string, error) {
	if want == "" {
		// 没写名字（老快照）：交给服务端自动命名。若它也要撞名，那只能由执行错误兜底。
		return "", nil
	}
	cur, err := coll.Indexes().List(ctx)
	if err != nil {
		// 读不到索引列表就**不能**猜「名字没被占用」：猜错的后果是 CreateOne 冲突
		// （整单失败）或建成原名、而回滚指向改名后的名字（回滚必失败）。
		// 如实报错，让 DBA 看到「读不到索引列表」而不是一句莫名其妙的 IndexOptionsConflict。
		// 之前这里静默返回空串，签名里的 error 永远为 nil、调用方的判断是死代码。
		return "", fmt.Errorf("读取集合索引列表失败（无法判断索引名是否被占用，可能是账号缺少 listIndexes 权限或连接超时）：%w", err)
	}
	defer cur.Close(ctx)
	var items []bson.D
	if err := cur.All(ctx, &items); err != nil {
		return "", fmt.Errorf("读取集合索引列表失败（无法判断索引名是否被占用）：%w", err)
	}
	taken := make(map[string]bool, len(items))
	// sameKeys 记下「名字相同且键也相同」的索引：这类不改名（见函数头注释）。
	sameKeys := make(map[string]bool, 1)
	for _, idx := range items {
		kv, ok := findMongoDocKey(idx, "name")
		if !ok {
			continue
		}
		name, ok := kv.Value.(string)
		if !ok {
			continue
		}
		taken[name] = true
		if keyDoc, ok := findMongoDocKey(idx, "key"); ok {
			if sub, ok := keyDoc.Value.(bson.D); ok && mongoKeysEqual(sub, keys) {
				sameKeys[name] = true
			}
		}
	}
	if sameKeys[want] {
		// 同键同名：交给 CreateOne 走服务端语义（幂等成功或报选项冲突），不改名
		return "", nil
	}
	if !taken[want] {
		return "", nil
	}
	// 候选名同样要查：连 `<名字>_dwrollback` 都被占用时继续往后找。
	for i := 1; ; i++ {
		cand := indexNameCandidate(want, i)
		if !taken[cand] {
			return cand, nil
		}
		// 上限只是保险：集合里不可能有无限多个同名候选，正常几次就命中。
		// 真到了这里说明集合上有上百个 `_dwrollback` 系列索引，那是数据异常，
		// 报错比继续猜更安全（建一个名字怪异的索引反而更难排查）。
		if i > 100 {
			return "", fmt.Errorf("集合里已有过多与 %s 同名的回滚索引，无法为本次建索引分配名字；请先清理这些索引后重试", want)
		}
	}
}

// mongoKeysEqual 判断两个索引键定义是否等价（顺序敏感、方向值按数值比较）。
//
// 为什么按数值比而不是按字节比：服务端存的 `key: {"a": 1}` 读回来可能是 int32、
// 用户写的是 int64（或 1.0 double），三者语义完全一样。按字节比会把它们判成不同键，
// 于是「明明同键」的索引被当成撞名改名，建出一个重复索引。
func mongoKeysEqual(a, b bson.D) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key {
			return false
		}
		if indexKeyValueText(a[i].Value) != indexKeyValueText(b[i].Value) {
			return false
		}
	}
	return true
}

// indexNameCandidate 返回撞名时第 i 个候选索引名（i 从 1 起）。
//
// 与回滚生成侧共用：执行期算出的名字会被回报并写进回滚语句，两边若各写一份
// 拼接规则，改一边漏一边就是「执行建了 X、回滚删 Y」。
func indexNameCandidate(want string, i int) string {
	if i <= 1 {
		return want + mongoRollbackIndexSuffix
	}
	return fmt.Sprintf("%s%s_%d", want, mongoRollbackIndexSuffix, i)
}

// mongoNoopRollback 生成「零命中 / 集合不存在」时的回滚：**一条无害的空操作语句**。
//
// 为什么不返回空清单（这是与 SQL 侧对齐的关键）：
// 平台上「回滚语句为空」是一个有语义的哨兵——`RollbackNone + 空串` 表示
// 「这条没有回滚手段」，提交会被拒；就算放行，整单回滚走到这一条时也没有语句可执行，
// 父单会被算成「已回滚」而这一条的改动不会撤回。**绝不能把「当前没命中」当成「永远没命中」**：
// 提交到审批可能隔几小时，期间别人插入了符合条件的数据，执行时就会真的删改 N 条，
// 那时的空回滚等于「数据被删了、回滚还报成功」。
//
// SQL 侧（sqlsnapshot.go 的 BuildSQLRollback）对同一情况的处理是产出一条注释
// `-- 执行前没有命中任何行…`：非空、可读、执行时无害。MongoDB 没有注释语法，
// 所以产出一条**保证匹配不到任何文档**的 deleteMany：
//
//	db.<集合>.deleteMany({"_id": {"$in": []}})
//
// 它在解析白名单内（deleteOne/deleteMany 本来就认），执行时影响 0 条，
// 且不会像注释那样在 SplitMongoStatements 里被当成空片段丢掉。
//
// Warning 仍然返回给审批人：它解释了「为什么这条回滚是空操作」。
func mongoNoopRollback(ch *MongoChange, res string, snap *MongoChangeSnapshot, act string) ([]string, string) {
	why := ""
	if snap != nil && snap.NoMatchHint != "" {
		why = snap.NoMatchHint
	} else if snap != nil && !snap.Existed {
		why = fmt.Sprintf("执行前集合不存在，这条命令不会%s任何数据（平台回滚语句是空操作）。", act)
	} else {
		why = fmt.Sprintf("按查询条件没有命中文档，这条命令不会%s任何数据（平台回滚语句是空操作）。", act)
	}
	// 集合写法直接复用调用方算好的 res（= mongoCollectionName(ch.Database, coll)）：
	// 自己再拼一遍就会漏掉「带点集合名要走 getCollection」那条分支，
	// 拼出 db.sys.log.deleteMany 这种指向了别的库的语句。
	return []string{fmt.Sprintf(`db.%s.deleteMany({"_id": {"$in": []}})`, res)}, why
}

// mongoCollectionName 返回回滚语句里 `db.` 之后的集合写法。
//
// 库名只来自「命令里显式写了 db.shop.users」这一种情况（见 ParseMongoChange）；
// 没写库时用裸集合名 —— 回滚语句与变更语句在同一个数据源、同一个工单目标库下执行，
// 拼一个空库名会变成 db..users.deleteOne，语法就是错的。
//
// **集合名带点时不能写 db.a.b.op()**：ParseMongoChange 会把最后一段当集合、
// 前面的当库（这是 db.shop.users 的既定语义），于是名为 "sys.log" 的集合
// 会被回滚成「sys 库里的 log」——建到错误的库、写到别的库。带点的名字必须用
// getCollection("sys.log") 这种显式写法，它与 db.<集合> 同为合法形态且不会被拆。
func mongoCollectionName(db, coll string) string {
	// 先看**集合名本身**是否需要显式写法：带点 / 非标识符字符时，
	// db.<名> 会被解析成「库.集合」，必须走 getCollection。
	if coll == "" || strings.Contains(coll, ".") || !isBareMongoName(coll) {
		return fmt.Sprintf("getCollection(%s)", jsQuote(joinNamespace(db, coll)))
	}
	if db == "" {
		return coll
	}
	return db + "." + coll
}

// joinNamespace 拼出「库.集合」的完整名字（getCollection 的参数形态）。
func joinNamespace(db, coll string) string {
	if db == "" {
		return coll
	}
	return db + "." + coll
}

// isBareMongoName 判断名字能否直接写在 db. 之后（只含标识符字符与连字符）。
//
// 比 mongoShellRe 的 `[\w.\-]+` **更严**：额外把点号判为「不能裸写」——
// 因为 db.a.b.op() 里前面的 a 会被当成库名（见 mongoCollectionName 的注释），
// 所以带点的名字只能走 getCollection("...")。
func isBareMongoName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c == '-' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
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
