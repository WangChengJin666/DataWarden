package adapter

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

// mongoAdapter 实现 Adapter 接口中的探测与元数据能力。
//
// 注意：MongoDB 不支持 SQL，Query 方法会返回错误。真正的查询走
// QueryMongo。这样既满足接口一致性（连接测试、列表都能复用），
// 又不会让人误以为可以把 SQL 丢给 Mongo。
type mongoAdapter struct {
	// cfg 保留连接配置：变更链路需要另建一个「读写偏好 primary」的客户端
	// （见 DirectClient），而正式客户端的构造依赖它。
	cfg    ConnConfig
	client *mongo.Client
	// dbName 是默认库，Ping 时用它做一次权限校验
	dbName string
}

// resolveAuthSource 决定 MongoDB 连接该用哪个认证库。
//
//   - 显式填了就用填的（账号建在业务库时填该库名）
//   - 没填则回落到 admin
//
// 为什么默认 admin 而不是「默认库」：
//
// MongoDB 官方工具的默认值就是 admin。URI 不带 authSource 且路径里有库名时，
// 驱动用的仍然是 admin（路径里的库只决定「连上后默认切到哪个库」，
// 不参与认证）；mongosh 的 --authenticationDatabase 默认值同样是 admin。
//
// 之前这里按「默认库」认证，理由是「与 mongosh 行为一致」——但这个前提是错的。
// 后果很具体：账号建在 admin 的实例，运维凭记忆留空认证库，
// 平台拿业务库去认证 → 服务端回 AuthenticationFailed → 报「密码错」，
// 而 mongosh 用同一套凭据能连上，用户无从判断到底是哪边的问题。
//
// 改成默认 admin 后，两种常见部署都能直接连：
//   - admin 建的全局管理员：留空即可（与官方工具一致）
//   - 业务库建的专属账号：认证库填该库名，界面上有明确提示
//
// 这个函数单独抽出来是为了能直接测：它决定了认证成败，
// 而失败时驱动只会回一句 Authentication failed，很难从集成测试里定位。
func resolveAuthSource(cfgAuthSource, database string) string {
	if cfgAuthSource != "" {
		return cfgAuthSource
	}
	// database 参数保留但不再参与判断：认证库与「默认库」完全解耦。
	// 留着它只为让调用处读起来是「认证库由 (authSource, database) 共同决定」，
	// 避免以后有人又把它当成回落后备。
	_ = database
	return "admin"
}

// mongoAllowedOptions 是允许通过「高级参数」透传的 MongoDB 连接选项。
//
// 用白名单而不是全量透传：这些参数会改变连接语义，
// 让运维能填 replicaSet / tls 是为了连得上，
// 而不是为了让人把连接指向别处（那应该通过 host 配置来做）。
var mongoAllowedOptions = map[string]bool{
	"replicaSet":       true,
	"directConnection": true,
	"tls":              true,
	"tlsCAFile":        true,
	"tlsInsecure":      true,
	"readPreference":   true,
	"authMechanism":    true,
	"appName":          true,
}

// newMongo 构造 MongoDB 适配器。
//
// host 支持逗号分隔的多个节点（副本集的常见形态）：驱动要求把
// 全部成员写进 seed list，只填一个节点在多数情况下也能连上（发现机制会补齐），
// 但当节点恰好不可达时会直接失败，所以允许手写多个。
func newMongo(cfg ConnConfig) (Adapter, error) {
	if cfg.Database == "" {
		return nil, fmt.Errorf("MongoDB 必须填写默认库，否则无法确定要查哪个库")
	}
	if cfg.Port == 0 {
		cfg.Port = 27017
	}

	// 认证库（authSource）决定「账号建在哪个库里」，与要查的库是两回事：
	//   - admin 建的管理员账号：authSource=admin（留空即此值）
	//   - 建在某业务库的专属账号：authSource=该库
	// 认错了库，服务端会回 AuthenticationFailed，
	// 看起来像「密码错」，实际是认证库选错。
	authSource := resolveAuthSource(cfg.AuthSource, cfg.Database)

	hosts, err := parseMongoHosts(cfg.Host, cfg.Port)
	if err != nil {
		return nil, err
	}

	opts := options.Client().
		SetHosts(hosts).
		SetServerSelectionTimeout(8 * time.Second).
		SetConnectTimeout(8 * time.Second)

	// 高级参数：先聚合再应用（见 applyMongoOptions 的说明）。
	// 未知键直接报错而不是静默忽略：用户填了 replicaSet 却没生效，
	// 比明确报「不支持该参数」更难排查。
	if err := applyMongoOptions(opts, cfg.Options); err != nil {
		return nil, err
	}

	if cfg.User != "" {
		cred := options.Credential{
			Username:   cfg.User,
			Password:   cfg.Password,
			AuthSource: authSource,
		}
		// authMechanism 要落在 Credential 上，不是客户端选项
		if m := cfg.Options["authMechanism"]; m != "" {
			cred.AuthMechanism = m
		}
		opts.SetAuth(cred)
	} else if cfg.Password != "" {
		// 无账号但有密码：极少数配置，按无认证处理会静默失败，
		// 明确报错比连不上却看不出原因好。
		return nil, fmt.Errorf("MongoDB 填写了密码但未填账号，请补上账号")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, fmt.Errorf("mongo connect: %w", err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(context.Background())
		// 认证失败时把认证库带上，否则用户只会看到「认证失败」，
		// 根本不知道平台是按哪个库去认证的，也就无从判断该填 admin 还是业务库。
		if isMongoAuthError(err) {
			return nil, fmt.Errorf("mongo ping (authSource=%s): %w", authSource, err)
		}
		return nil, fmt.Errorf("mongo ping: %w", err)
	}

	return &mongoAdapter{cfg: cfg, client: client, dbName: cfg.Database}, nil
}

// parseMongoHosts 把 host 字段拆成驱动的 seed list。
//
// 三种写法都接受：
//
//	10.0.0.1               单机，用配置里的 port
//	10.0.0.1,10.0.0.2      副本集多成员，各自用配置里的 port
//	10.0.0.1:27018         显式端口
//	[::1] / [::1]:27017    IPv6（必须加方括号）
//
// IPv6 必须加方括号：裸写 ::1:27017 无法区分最后一段是端口还是地址的第 8 段，
// 驱动会当成非法地址。之前用 fmt.Sprintf("%s:%d") 拼单地址，IPv6 直接拼不出来。
func parseMongoHosts(host string, port int) ([]string, error) {
	parts := strings.Split(host, ",")
	hosts := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}

		if strings.HasPrefix(p, "[") {
			// 方括号写法：找到 ]，后面要么没东西（补端口），要么是 :port
			end := strings.Index(p, "]")
			if end < 0 {
				return nil, fmt.Errorf("IPv6 地址 %q 缺少右方括号", p)
			}
			rest := p[end+1:]
			switch {
			case rest == "":
				hosts = append(hosts, fmt.Sprintf("%s:%d", p, port))
			case strings.HasPrefix(rest, ":"):
				hosts = append(hosts, p)
			default:
				return nil, fmt.Errorf("IPv6 地址 %q 的端口写法不正确，应为 [地址]:端口", p)
			}
			continue
		}

		// 非方括号写法里冒号多于一个，说明是没加括号的 IPv6
		if strings.Count(p, ":") > 1 {
			return nil, fmt.Errorf(
				"IPv6 地址 %q 需要加方括号，例如 [::1]:%d", p, port)
		}
		if strings.Contains(p, ":") {
			hosts = append(hosts, p) // 已带端口
			continue
		}
		hosts = append(hosts, fmt.Sprintf("%s:%d", p, port))
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("MongoDB 主机不能为空")
	}
	return hosts, nil
}

// applyMongoOptions 应用全部高级参数。
//
// TLS 相关的三个参数必须**先聚合再一次性应用**，不能各自 SetTLSConfig：
// options.ClientOptions.SetTLSConfig 是整体替换，而 map 遍历顺序是随机的。
// 若 tls=true 和 tlsCAFile 同时填了，后者先执行、前者后执行时，
// CA 池会被一个空的 tls.Config 覆盖掉——表现为「限时偶发
// x509: certificate signed by unknown authority」，重启一次可能又好了，
// 是最难排查的一类问题。
//
// 所以这里分两遍：第一遍处理非 TLS 参数并收集 TLS 意图，
// 第二遍合成一个完整 tls.Config 再设置。
func applyMongoOptions(opts *options.ClientOptions, kv map[string]string) error {
	var (
		wantTLS  bool
		tlsSet   bool // 是否显式写了 tls=true/false
		insecure bool
		caFile   string
	)

	for k, v := range kv {
		if v == "" {
			continue
		}
		if !mongoAllowedOptions[k] {
			return fmt.Errorf("不支持的 MongoDB 连接参数 %q", k)
		}
		switch k {
		case "replicaSet":
			opts.SetReplicaSet(v)
		case "directConnection":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("directConnection 需要 true 或 false，当前为 %q", v)
			}
			opts.SetDirect(b)
		case "readPreference":
			rp, err := parseReadPreference(v)
			if err != nil {
				return err
			}
			opts.SetReadPreference(rp)
		case "appName":
			opts.SetAppName(v)
		case "authMechanism":
			// 由 newMongo 直接从 cfg.Options 读进 Credential，这里不处理。
			// 不能在这里"顺便"设置：Credential 在 SetAuth 时整体生效，
			// 而本函数拿不到要修改的 Credential。
		case "tls":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("tls 需要 true 或 false，当前为 %q", v)
			}
			wantTLS, tlsSet = b, true
		case "tlsInsecure":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("tlsInsecure 需要 true 或 false，当前为 %q", v)
			}
			insecure = b
		case "tlsCAFile":
			caFile = v
		}
	}

	// 第二遍：合成 TLS 配置
	if tlsSet && !wantTLS {
		// 显式关闭 TLS。此时若还填了 tlsCAFile / tlsInsecure，
		// 属于配置自相矛盾：静默忽略会让用户以为 CA 生效了。
		if caFile != "" || insecure {
			return fmt.Errorf("tls=false 与 tlsCAFile/tlsInsecure 冲突：" +
				"要启用 TLS 请把 tls 设为 true，或清空其余 TLS 参数")
		}
		opts.SetTLSConfig(nil)
		return nil
	}
	if !tlsSet && caFile == "" && !insecure {
		// 没提到 TLS，保持驱动默认
		return nil
	}

	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: insecure,
	}
	if caFile != "" {
		ca, err := readCACert(caFile)
		if err != nil {
			return fmt.Errorf("读取 CA 证书 %q 失败: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return fmt.Errorf("CA 证书 %q 不是合法的 PEM", caFile)
		}
		cfg.RootCAs = pool
	}
	opts.SetTLSConfig(cfg)
	return nil
}

// applyMongoOption 是单参数入口，保留给测试与一次性调用场景。
// 注意：多次单独调用会互相覆盖 TLS 配置；需要组合 TLS 参数时用 applyMongoOptions。
func applyMongoOption(opts *options.ClientOptions, key, val string) error {
	return applyMongoOptions(opts, map[string]string{key: val})
}

// maxCACertSize 限制 CA 证书文件大小。
//
// 不限制的风险：tlsCAFile 的路径来自数据源配置，而 DBA 可能手滑填成
// /var/log/syslog 或 /dev/zero——前者会把几百 MB 读进内存，
// 后者会一直读下去直到 OOM。证书文件正常都在几十 KB 以内。
const maxCACertSize = 1 << 20 // 1 MiB

// readCACert 有上限地读取 CA 证书文件。
func readCACert(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// 用 LimitReader 而不是先 Stat：Stat 与 Read 之间有 TOCTOU 窗口，
	// 而且对 /proc、管道这类非常规文件 Stat 的 size 不可信。
	limited := io.LimitReader(f, maxCACertSize+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if len(data) > maxCACertSize {
		return nil, fmt.Errorf("文件超过 %d 字节，不像证书", maxCACertSize)
	}
	return data, nil
}

// parseReadPreference 把字符串映射成驱动的读偏好对象。
func parseReadPreference(val string) (*readpref.ReadPref, error) {
	var mode readpref.Mode
	switch strings.ToLower(val) {
	case "primary":
		mode = readpref.PrimaryMode
	case "primarypreferred":
		mode = readpref.PrimaryPreferredMode
	case "secondary":
		mode = readpref.SecondaryMode
	case "secondarypreferred":
		mode = readpref.SecondaryPreferredMode
	case "nearest":
		mode = readpref.NearestMode
	default:
		return nil, fmt.Errorf(
			"readPreference 只支持 primary / primaryPreferred / secondary / secondaryPreferred / nearest，当前为 %q", val)
	}
	rp, err := readpref.New(mode)
	if err != nil {
		return nil, fmt.Errorf("readPreference %q: %w", val, err)
	}
	return rp, nil
}

// isMongoAuthError 判断是否为认证类错误。
//
// 用错误文本匹配而不是类型断言：驱动的 ServerError 有多个包装层级
// （握手错误 → sasl 错误 → ServerError），逐层断言容易随驱动版本失效。
// 这里只用于决定「要不要在错误里补充上下文」，误判也只是多带一个前缀，不影响正确性。
func isMongoAuthError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "authentication failed") ||
		strings.Contains(s, "auth error") ||
		strings.Contains(s, "unauthorized")
}

func (a *mongoAdapter) Ping(ctx context.Context) error {
	if err := a.client.Ping(ctx, nil); err != nil {
		return err
	}
	// Ping 只能证明服务端可达，不能证明有权限：
	// 在开启认证的实例上，未认证的 Ping 依然返回成功，
	// 直到执行真实命令才报 Unauthorized。
	// 所以这里补一次轻量读命令，让「测试连接」的结果可信。
	var res bson.M
	if err := a.client.Database(a.dbName).RunCommand(ctx, bson.D{
		{Key: "listCollections", Value: 1},
		{Key: "nameOnly", Value: true},
	}).Decode(&res); err != nil {
		return fmt.Errorf("mongo permission check: %w", err)
	}
	return nil
}

// ListDatabases 列出所有库名。
func (a *mongoAdapter) ListDatabases(ctx context.Context) ([]string, error) {
	names, err := a.client.ListDatabaseNames(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("mongo list databases: %w", err)
	}
	return names, nil
}

// ListTables 在 MongoDB 里对应集合名。
// db 为空时退回 admin 库，避免空库名导致驱动报错。
func (a *mongoAdapter) ListTables(ctx context.Context, db string) ([]string, error) {
	if db == "" {
		db = "admin"
	}
	names, err := a.client.Database(db).ListCollectionNames(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("mongo list collections: %w", err)
	}
	return names, nil
}

// Query 不支持：MongoDB 没有 SQL 接口。请使用 QueryMongo。
func (a *mongoAdapter) Query(ctx context.Context, sql string, rowLimit int) (*QueryResult, error) {
	return nil, fmt.Errorf("MongoDB 不支持 SQL 查询，请使用集合查询")
}

// QueryWithArgs 同样不支持：MongoDB 没有 SQL，元数据走 QueryMongo 采样。
func (a *mongoAdapter) QueryWithArgs(ctx context.Context, sql string, args []any, rowLimit int) (*QueryResult, error) {
	return nil, fmt.Errorf("MongoDB 不支持 SQL 查询，请使用集合查询")
}

func (a *mongoAdapter) Close() error {
	return a.client.Disconnect(context.Background())
}

// MongoQueryRequest 是一次集合查询请求。
type MongoQueryRequest struct {
	// Database 是目标库，空则用连接时的默认库。
	Database string
	// Collection 是集合名，可带 "db.coll" 前缀。
	Collection string
	// Op 是操作名，空默认为 find。
	Op string
	// Args 是参数原文，如 {"status":"active"}。
	// 若为空且 Op 为 find，则表示查询全部（仍受限行约束）。
	Args string
	// Limit 是最大返回条数。
	Limit int
}

// UserInputError 标记「用户能自己改的报错」（命令写法不对、链式方法不支持、
// 排序方向非法等）。它不携带任何内部拓扑信息，上层可以原样回给用户/模型。
//
// 放在 adapter 而不是 querysvc：错误在解析命令时就产生了，让上层靠文案匹配
// 去猜「哪条属于用户输入、哪条属于内部故障」既脆弱又容易漏。
// 用接口而非具体类型：internal/mcp 的 UserInputError 是另一套接口（含
// UserActionable），httpapi 里做一次桥接即可。
type UserInputError struct {
	Err error
}

func (e *UserInputError) Error() string { return e.Err.Error() }

func (e *UserInputError) Unwrap() error { return e.Err }

// userInputf 构造一条「用户可改」的解析错误。
func userInputf(format string, args ...any) error {
	return &UserInputError{Err: fmt.Errorf(format, args...)}
}

// mongoCallArgs 是 find 系列调用的解析结果。
type mongoCallArgs struct {
	Filter     bson.D
	Projection bson.D
	// Sort 是链式 .sort({...}) 的排序文档；为空表示不排序。
	Sort bson.D
	// Limit 是链式 .limit(n) 指定的条数（0 表示未指定）。
	// 它只是「上限的下限」：最终条数仍不超过请求的 Limit（来自服务端配置/调用方），
	// 链式 limit 不能把行数上限顶破。
	Limit int64
	// Skip 是链式 .skip(n) 指定的跳过条数（0 表示未指定）。
	Skip int64
	// BatchSize 是链式 .batchSize(n) 指定的游标批大小：落到驱动 BatchSize，
	// 只影响游标每批取多少文档，不改变最终返回集合。
	BatchSize int64
	// Comment 是链式 .comment(...) 指定的查询注释（只记录，不影响结果集）。
	Comment string
	// Hint 是链式 .hint(...) 指定的索引提示：文档形式（bson.D）或索引名
	//（用 __hint_name__ 占位 key 包一层，见 hintValue）。落到驱动 SetHint；
	// 索引不存在/写错时由 mongod 报错，平台不猜索引是否存在。
	Hint bson.D
	// AllowDiskUse 来自 .allowDiskUse(true)：find 不消费它（只对聚合有意义），只记录。
	AllowDiskUse bool
	// AuxMethods 是「壳式辅助方法」——pretty / toArray / noCursorTimeout：
	// 只影响展示或游标形态、不改变查询语义，平台**识别但不消费**，记录在案。
	// 语义类方法（explain / collation / maxTimeMS）会被明确拒绝，不在此列。
	AuxMethods []string
	// Pipeline 是 aggregate 的管道数组原文（不含外壳），由 parseMongoPipeline 解析。
	// 只有 op == aggregate 时填充。
	Pipeline string
	// CallArgs 是首个调用的参数原文（不含括号/方括号），供 distinct 取「字段名 + 可选过滤」。
	// 只有 op == distinct 时填充。
	CallArgs string
}

// chainCall 是链式调用里的一段：方法名 + 括号内参数原文（不含外层括号）。
type chainCall struct {
	Name string
	Args string
}

// parseMongoCallArgs 解析 find 系列调用的参数与链式方法。
//
// 支持的写法：
//
//	find({"a":1})                          过滤条件
//	find({"a":1}, {"b":1})                 过滤条件 + 投影
//	find({...}).sort({"_id":-1}).limit(10) 链式 sort / limit / skip / batchSize / comment / hint / allowDiskUse
//	find({...}).sort({"_id":-1}).pretty()  壳式辅助方法（pretty / toArray / noCursorTimeout）会被剥离，不报错
//
// 链式调用必须**保留**而不是截掉：此前直接丢弃 sort，用户写
// .sort({_id:-1}) 得到的仍是无序结果，而且不报错——「按 id 倒序取最新 10 条」
// 这类最常见的诉求会静默失效。
//
// 三种操作对「以什么开头」的参数要求不同（此前全按 find 的 "(" 校验，
// 导致 distinct("city") / aggregate([...]) 的链式校验根本走不到）：
//
//	find / findOne  首个调用必须以 ( 开头（过滤器）
//	distinct        首个调用必须以 ( 开头（字段名、可选过滤）
//	aggregate       首个调用必须以 [ 开头（管道数组），其后可接链式
func parseMongoCallArgsCtx(args, op string) (mongoCallArgs, error) {
	var out mongoCallArgs

	// 先剥掉壳式辅助方法（pretty() / toArray() 等）：它们在 mongosh 里只是
	// 控制输出形态或返回游标全量，不改变查询语义。必须在解析链式之前剥——
	// 用户粘贴 mongosh 命令时 .pretty() 几乎总在最后，不剥就会被当成
	// 「不支持的链式方法」拦下（真实用户就这么踩过：db.coll.find(...).sort(...).pretty()）。
	inner, aux, err := stripAuxChainCalls(strings.TrimSpace(args), op)
	if err != nil {
		return out, err
	}
	out.AuxMethods = aux

	if inner == "" {
		return out, nil
	}

	// 先定首个调用的开头：aggregate 的管道以 [ 开头，其余（find/distinct）以 ( 开头。
	// 找不到对应左括号就给一句能看懂的话，而不是让后面的通用报错说「应以 ( 开头」。
	var callEnd int
	var calls []chainCall
	if op == "aggregate" {
		// 兼容两种形态：ParseMongoQuery 切出来的 "([...]).sort(...)"（管道外包了一层括号，
		// 链式在外层括号之后），以及直接传的 "[...].sort(...)"。
		// 先把「首个调用段」和「之后的链式文本」分开，再在首个调用段里取管道数组。
		var chainTail string
		first := inner
		if strings.HasPrefix(inner, "(") {
			closeAt := matchParen(inner, 0)
			if closeAt < 0 {
				return out, userInputf("聚合管道的括号不配对")
			}
			first = strings.TrimSpace(inner[1:closeAt])
			chainTail = inner[closeAt+1:]
		} else if strings.HasPrefix(inner, "[") {
			if closeAt := matchBracket(inner, 0); closeAt < 0 {
				return out, userInputf("聚合管道的方括号不配对")
			} else {
				first = inner[:closeAt+1]
				chainTail = inner[closeAt+1:]
			}
		} else {
			return out, userInputf("聚合管道必须是数组，形如 db.<集合>.aggregate([{\"$match\":{}}])")
		}
		// first 必须本身就以 [ 开头（管道数组）。不能用 Index 穿透找第一个 "["：
		// `aggregate({"pipeline": [...]})` 这种对象形态会找到管道里的 "[" 并截出来，
		// 把外层文本静默吞掉、报出怪结果，而不是「管道必须是数组」。
		first = strings.TrimSpace(first)
		if !strings.HasPrefix(first, "[") {
			return out, userInputf("聚合管道必须是数组，形如 db.<集合>.aggregate([{\"$match\":{}}])")
		}
		arrEnd := matchBracket(first, 0)
		if arrEnd < 0 {
			return out, userInputf("聚合管道的方括号不配对")
		}
		// inner 保留「数组 + 原样外壳」的文本：后面统一按 inner[1:callEnd] 取管道，
		// 所以让 callEnd 指向「数组右括号在 inner 里的位置」。([...]).sort 形态下
		// 数组外包了一层括号，callEnd 指向数组的 "]"（inner[1:callEnd] 就是数组内容）。
		inner = first[:arrEnd+1]
		callEnd = arrEnd
		// 链式文本 = 数组之后 + 外层括号之后（([...]).sort(...) 形态时后者非空）
		chainText := strings.TrimSpace(first[arrEnd+1:] + chainTail)
		if chainText != "" {
			c, cerr := splitChainText(chainText)
			if cerr != nil {
				return out, cerr
			}
			calls = append(calls, c...)
		}
		// aggregate 的管道原文直接在这里记录（下面统一走 inner[1:callEnd] 取参时
		// 会丢掉方括号，所以 aggregate 单独处理）。
		out.Pipeline = inner
	} else {
		if !strings.HasPrefix(inner, "(") {
			inner = "(" + inner
		}
		callEnd, calls, err = splitMongoChain(inner)
	}
	if err != nil {
		return out, err
	}
	// 链式调用里认不出的方法名一律拒绝：静默忽略比报错更糟——
	// 用户会以为 .skip(100) / .limit(10) 生效了，实际数据完全不是那么回事。
	for _, c := range calls {
		if err := applyMongoChainCall(&out, c); err != nil {
			return out, err
		}
	}

	// aggregate 的管道原文已在上面的分支里记录（包含方括号的完整数组），
	// 不参与下面的「过滤+投影」拆分。
	if op == "aggregate" {
		return out, nil
	}

	// callEnd 指向首个调用的 ")"，里面就是参数原文。
	// 不能像旧实现那样再「取最后一个 ) 之前」：参数里可能有 ObjectId(...) /
	// ISODate(...) 这类括号，切到最后一个会把 ObjectId 的右括号当成外层右括号。
	inner = strings.TrimSpace(inner[1:callEnd])
	if inner == "" {
		return out, nil
	}

	if op == "distinct" {
		// distinct 的首个调用是 ("字段名", {"可选过滤"})：字段名 + 可选过滤文档。
		// find 分支里把 parts[0] 当过滤文档解析会炸（"city" 不是对象），
		// 所以 distinct 单独按「字段名 + 过滤」解析，并填充 CallArgs 供上层取用。
		parts := splitTopLevelArgs(inner)
		if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
			return out, userInputf("distinct 需要指定字段名")
		}
		field := strings.Trim(strings.TrimSpace(parts[0]), `"'`)
		if field == "" {
			return out, userInputf("distinct 需要指定字段名")
		}
		out.CallArgs = field
		if len(parts) > 1 && strings.TrimSpace(parts[1]) != "" {
			doc, err := mongoDocArg(parts[1])
			if err != nil {
				return out, userInputf("过滤条件不是合法的 JSON/BSON：%v", err)
			}
			out.Filter = doc
		}
		return out, nil
	}

	parts := splitTopLevelArgs(inner)
	if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
		doc, err := mongoDocArg(parts[0])
		if err != nil {
			return out, userInputf("过滤条件不是合法的 JSON/BSON：%v", err)
		}
		out.Filter = doc
	}
	if len(parts) > 1 && strings.TrimSpace(parts[1]) != "" {
		doc, err := mongoDocArg(parts[1])
		if err != nil {
			return out, userInputf("投影条件不是合法的 JSON/BSON：%v", err)
		}
		out.Projection = doc
	}
	return out, nil
}

// parseMongoCallArgs 是旧签名（第二个参数为操作名，但老实现忽略它），
// 保留给既有调用点与测试。新代码请用 parseMongoCallArgsCtx（按操作区分开头形态）。
func parseMongoCallArgs(args string, op string) (mongoCallArgs, error) {
	if op == "" {
		op = "find"
	}
	return parseMongoCallArgsCtx(args, op)
}

// applyMongoChainCall 把一段链式调用应用到解析结果上。
// 不认识的方法名一律返回用户可改的错误（不能静默忽略）。
func applyMongoChainCall(out *mongoCallArgs, c chainCall) error {
	switch c.Name {
	case "sort":
		if strings.TrimSpace(c.Args) == "" {
			return userInputf("sort 需要排序文档，如 .sort({\"_id\":-1})")
		}
		sortDoc, err := mongoDocArg(c.Args)
		if err != nil {
			return userInputf("排序条件不是合法的 JSON/BSON：%v", err)
		}
		if len(sortDoc) == 0 {
			return userInputf("sort 的排序文档不能为空")
		}
		for _, kv := range sortDoc {
			if !isSortDirection(kv.Value) {
				return userInputf("排序方向只能是 1 或 -1，字段 %q 给的是 %v", kv.Key, kv.Value)
			}
		}
		out.Sort = sortDoc
	case "limit":
		n, err := strconv.ParseInt(strings.TrimSpace(c.Args), 10, 64)
		if err != nil || n <= 0 {
			return userInputf("limit 需要正整数，得到 %q", strings.TrimSpace(c.Args))
		}
		// 重复出现多次 limit 时取更小的那个（mongosh 里 .limit(10).limit(20)
		// 的最终效果是最小值）；不能放任放大上限。
		if out.Limit == 0 || n < out.Limit {
			out.Limit = n
		}
	case "skip":
		n, err := strconv.ParseInt(strings.TrimSpace(c.Args), 10, 64)
		if err != nil || n < 0 {
			return userInputf("skip 需要非负整数，得到 %q", strings.TrimSpace(c.Args))
		}
		out.Skip = n
	case "batchSize":
		n, err := strconv.ParseInt(strings.TrimSpace(c.Args), 10, 64)
		if err != nil || n <= 0 {
			return userInputf("batchSize 需要正整数，得到 %q", strings.TrimSpace(c.Args))
		}
		out.BatchSize = n
	case "comment":
		// comment 的参数是字符串字面量（给慢查询日志看的标签）。
		// 只接受带引号的字符串：裸值（数字/变量）在 mongosh 里也是合法的，
		// 但平台不擅自解释，避免把 " he llo " 这类带空格的值 Trim 坏。
		raw := strings.TrimSpace(c.Args)
		if len(raw) < 2 || (raw[0] != '"' && raw[0] != '\'') || raw[len(raw)-1] != raw[0] {
			return userInputf("comment 需要字符串字面量，如 .comment(\"slow\")")
		}
		inner := raw[1 : len(raw)-1]
		if raw[0] == '\'' {
			inner = strings.ReplaceAll(inner, `\'`, `'`)
		} else {
			inner = strings.ReplaceAll(inner, `\"`, `"`)
		}
		out.Comment = inner
	case "hint":
		raw := strings.TrimSpace(c.Args)
		if raw == "" {
			return userInputf("hint 需要索引文档或索引名")
		}
		if strings.HasPrefix(raw, "{") {
			doc, err := mongoDocArg(raw)
			if err != nil {
				return userInputf("hint 不是合法的文档：%v", err)
			}
			out.Hint = doc
		} else if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
			// 索引名形式：同样只接受字符串字面量
			out.Hint = bson.D{{Key: "__hint_name__", Value: raw[1 : len(raw)-1]}}
		} else {
			return userInputf("hint 需要索引文档或字符串索引名，如 .hint({a:1}) 或 .hint(\"a_1\")")
		}
	case "allowDiskUse":
		v, err := strconv.ParseBool(strings.TrimSpace(c.Args))
		if err != nil {
			return userInputf("allowDiskUse 需要 true / false，得到 %q", strings.TrimSpace(c.Args))
		}
		out.AllowDiskUse = v
	case "explain", "collation", "maxTimeMS":
		// 这三个方法会改变「返回什么」或「怎么匹配/排」，静默忽略会让用户以为生效
		// 而实际结果语义不同（见 auxChainMethods 的注释）；平台驱动层未接，明确拒绝。
		return userInputf("不支持链式方法 %q：它会改变查询结果语义，平台未支持", c.Name)
	default:
		return userInputf("不支持的链式方法 %q：支持 sort / limit / skip / batchSize / comment / hint / allowDiskUse，以及 pretty / toArray / noCursorTimeout 等壳式辅助", c.Name)
	}
	return nil
}

// hintValue 把解析出的 Hint 还原成驱动 SetHint 需要的形态：
// 文档 → bson.D；索引名 → string（内部用 "__hint_name__" 占位 key 包了一层，
// 这里反向还原，避免与用户真实索引名/字段名冲突）。
func hintValue(hint bson.D) any {
	if len(hint) == 0 {
		return nil
	}
	if len(hint) == 1 && hint[0].Key == "__hint_name__" {
		if name, ok := hint[0].Value.(string); ok && name != "" {
			return name
		}
		return nil
	}
	return hint
}

// auxChainMethods 是「壳式辅助方法」：mongosh 里存在、只影响展示形态或返回游标
// 形态、不改变查询语义与结果集的方法。遇到它们不报错、只记录方法名。
//
//	pretty          —— 格式化输出；平台结果本身就是表格，无意义，直接忽略
//	toArray         —— 把游标转数组；平台天然返回全量（受行数上限约束），直接忽略
//	noCursorTimeout —— mongosh 客户端游标行为，与只读短查询无关
//
// 语义类方法**不在这里**（会被明确拒绝，见 applyMongoChainCall 的 case 分支）：
//
//	explain   —— 返回执行计划而非数据，当成数据返回会误导
//	collation —— 改变匹配/排序语义，驱动层没接，静默忽略会按二进制去匹配
//	             （如中文大小写不敏感匹配可能返回空集）
//	maxTimeMS —— 查询超时会改变结果；平台已有服务端超时
var auxChainMethods = map[string]bool{
	"pretty":          true,
	"toArray":         true,
	"noCursorTimeout": true,
}

// stripAuxChainCalls 从左到右扫描「首个调用 + 链式调用」的文本，
// 把链式里出现且属于 auxChainMethods 的调用整段剪掉（记录方法名），返回剩余文本。
//
// 为什么必须在解析链式之前剪：链式解析器认不出 pretty() 会直接返回
// 「不支持的链式方法」，而 pretty() 在 mongosh 粘贴的命令里几乎总在最后。
// 这里按顶层结构扫描（字符串常量里的括号不参与），不依赖完整解析。
func stripAuxChainCalls(args, op string) (rest string, ignored []string, err error) {
	rest = strings.TrimSpace(args)
	if rest == "" {
		return "", nil, nil
	}
	// 先定位首个调用的结束：find/distinct 首个调用是 (...)（参数里可能有
	// ObjectId("...") / NumberLong("...") 这类内层括号，由 matchParen 按
	// 嵌套深度与字符串跳过后才行）；aggregate 首个调用是 [...]。
	var pos int
	if op == "aggregate" {
		if !strings.HasPrefix(rest, "[") {
			return rest, nil, nil // 让后续按「管道必须是数组」报错
		}
		end := matchBracket(rest, 0)
		if end < 0 {
			return rest, nil, nil // 让后续报「方括号不配对」
		}
		pos = end + 1
	} else {
		if !strings.HasPrefix(rest, "(") {
			return rest, nil, nil // 让后续按「应以 ( 开头」报错
		}
		end := matchParen(rest, 0)
		if end < 0 {
			return rest, nil, nil // 让后续报「括号不配对」
		}
		pos = end + 1
	}

	out := rest[:pos]
	scan := rest[pos:]
	for {
		scan = strings.TrimSpace(scan)
		if scan == "" {
			break
		}
		if !strings.HasPrefix(scan, ".") {
			// 不是链式结构：原样留给后续解析报错
			out += scan
			break
		}
		afterDot := scan[1:]
		j := 0
		for j < len(afterDot) && isJSIdentChar(afterDot[j]) {
			j++
		}
		if j == 0 {
			out += scan
			break
		}
		name := afterDot[:j]
		// 方法名后面紧跟它的参数段：非辅助方法要把「名字 + 参数段」整段原样保留，
		// 不能只留名字（否则 .sort({createTime:1}) 的 ({...}) 会被当成「不是链式结构」
		// 提前中断，.pretty() 留在后面自然也被当成未知链式方法）。
		restAfterName := strings.TrimSpace(afterDot[j:])
		if strings.HasPrefix(restAfterName, "(") {
			closeAt := matchParen(restAfterName, 0)
			if closeAt < 0 {
				return "", nil, userInputf("链式方法 %q 的括号不配对", name)
			}
			if auxChainMethods[name] {
				// 辅助方法：整段剪掉（连同括号里的参数），只记方法名
				ignored = append(ignored, name)
			} else {
				// 非辅助方法：名字 + 整个参数段原样写回，交给链式解析器
				out += "." + afterDot[:j] + restAfterName[:closeAt+1]
			}
			scan = restAfterName[closeAt+1:]
			continue
		}
		if auxChainMethods[name] {
			// 辅助方法写成 .pretty（无括号）：没法确定参数边界，原样留给解析器报错
			out += "." + afterDot[:j]
			scan = afterDot[j:]
			continue
		}
		out += "." + afterDot[:j]
		scan = afterDot[j:]
	}
	return strings.TrimSpace(out), ignored, nil
}

// splitChainText 解析一段「以 . 开头的链式文本」为调用列表（首个调用之外的部分）。
func splitChainText(rest string) ([]chainCall, error) {
	var calls []chainCall
	for {
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}
		if !strings.HasPrefix(rest, ".") {
			return nil, userInputf("无法识别的链式调用：%q", rest)
		}
		rest = strings.TrimSpace(rest[1:])
		j := 0
		for j < len(rest) && isJSIdentChar(rest[j]) {
			j++
		}
		if j == 0 {
			return nil, userInputf("无法识别的链式调用：%q", rest)
		}
		name := rest[:j]
		rest = strings.TrimSpace(rest[j:])
		if !strings.HasPrefix(rest, "(") {
			return nil, userInputf("链式方法 %q 缺少括号", name)
		}
		closeAt := matchParen(rest, 0)
		if closeAt < 0 {
			return nil, userInputf("链式方法 %q 的括号不配对", name)
		}
		calls = append(calls, chainCall{Name: name, Args: rest[1:closeAt]})
		rest = rest[closeAt+1:]
	}
	return calls, nil
}

// splitMongoChain 把 "({...}).sort({...}).limit(10)" 切成
// 「首个调用结束处的下标」与链式调用列表。
//
// 传入的 s 是以 "(" 开头的参数段（ParseMongoQuery 切出来的形态），
// 也可能是集合模式拼出来的 "(filter)"。
func splitMongoChain(s string) (callEnd int, calls []chainCall, err error) {
	if !strings.HasPrefix(s, "(") {
		return 0, nil, userInputf("参数格式错误：应以 ( 开头")
	}
	end := matchParen(s, 0)
	if end < 0 {
		return 0, nil, userInputf("括号不配对")
	}
	rest := s[end+1:]
	for {
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}
		if !strings.HasPrefix(rest, ".") {
			return 0, nil, userInputf("无法识别的链式调用：%q", rest)
		}
		rest = strings.TrimSpace(rest[1:])
		j := 0
		for j < len(rest) && (isJSIdentChar(rest[j])) {
			j++
		}
		if j == 0 {
			return 0, nil, userInputf("无法识别的链式调用：%q", rest)
		}
		name := rest[:j]
		rest = strings.TrimSpace(rest[j:])
		if !strings.HasPrefix(rest, "(") {
			return 0, nil, userInputf("链式方法 %q 缺少括号", name)
		}
		closeAt := matchParen(rest, 0)
		if closeAt < 0 {
			return 0, nil, userInputf("链式方法 %q 的括号不配对", name)
		}
		calls = append(calls, chainCall{Name: name, Args: rest[1:closeAt]})
		rest = rest[closeAt+1:]
	}
	return end, calls, nil
}

// isSortDirection 判断 sort 文档里的方向值是否是 1 / -1。
//
// 库端会自行校验，这里提前挡一层是为了给模型/用户一句能看懂的中文提示，
// 而不是让它拿着底层 BSON 解码错误去猜。
func isSortDirection(v any) bool {
	switch n := v.(type) {
	case int32:
		return n == 1 || n == -1
	case int64:
		return n == 1 || n == -1
	case int:
		return n == 1 || n == -1
	case float64:
		return n == 1 || n == -1
	}
	return false
}

// mongoDocArg 解析一个文档参数，先把 shell 字面量转成扩展 JSON。
//
// 复用 shellExtJSON 而不是直接 UnmarshalExtJSON：find({"projectId":NumberLong("...")})
// 是 mongosh 里最常见的写法，不转换就会报「invalid JSON input」，
// 而报错位置指向的字符往往让人摸不着头脑。
func mongoDocArg(s string) (bson.D, error) {
	extJSON, err := shellExtJSON(strings.TrimSpace(s))
	if err != nil {
		return nil, err
	}
	extJSON, err = quoteBareKeys(extJSON)
	if err != nil {
		return nil, err
	}
	var doc bson.D
	if err := bson.UnmarshalExtJSON([]byte(extJSON), false, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// quoteBareKeys 给不带引号的键名补上双引号，并把单引号字符串改成双引号。
//
// mongosh 用的是 JS 字面量，{ $match: { a: 1 } } 是正常写法，
// 而 UnmarshalExtJSON 只接受严格的 JSON/扩展 JSON，遇到裸键直接报
// 「invalid JSON input. Position: 3. Character: $」——报错位置指向 $，
// 看不出是「键名没加引号」，用户很难自己纠正。
//
// 只处理「键」的位置：{ 或 , 之后、冒号之前的那段 token。
// 值的位置不碰，字符串常量原样透传，所以 'abc' 这类单引号值会被转成 "abc"，
// 但不改变内容。
func quoteBareKeys(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s) + 16)

	inStr := false
	var quote byte
	// expectKey 表示下一个 token 处于键的位置
	expectKey := false

	for i := 0; i < len(s); i++ {
		c := s[i]

		if inStr {
			if c == '\\' && i+1 < len(s) {
				b.WriteByte(c)
				b.WriteByte(s[i+1])
				i++
				continue
			}
			if c == quote {
				b.WriteByte('"')
				inStr = false
				continue
			}
			b.WriteByte(c)
			continue
		}

		switch c {
		case '"', '\'':
			inStr = true
			quote = c
			b.WriteByte('"')
			if expectKey {
				expectKey = false
			}
		case '{':
			b.WriteByte('{')
			expectKey = true
		case ',':
			b.WriteByte(',')
			expectKey = true
		case ':':
			b.WriteByte(':')
			expectKey = false
		case '}', ']', '[', ' ', '\t', '\r', '\n':
			b.WriteByte(c)
		default:
			if expectKey {
				// 读出一个裸键 token 并加引号。
				// 键名允许含点（_id.status 这类嵌套路径是字段名的一部分），
				// 所以用 isBareKeyChar 而不是 isJSIdentChar。
				j := i
				for j < len(s) && isBareKeyChar(s[j]) {
					j++
				}
				if j == i {
					return "", fmt.Errorf("无法识别的字符 %q", string(c))
				}
				b.WriteByte('"')
				b.WriteString(s[i:j])
				b.WriteByte('"')
				i = j - 1
				expectKey = false
				continue
			}
			b.WriteByte(c)
		}
	}
	if inStr {
		return "", fmt.Errorf("字符串未闭合")
	}
	return b.String(), nil
}

// splitTopLevelArgs 按顶层逗号切分参数，忽略 JSON 对象/数组/字符串里的逗号。
func splitTopLevelArgs(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	inStr := false
	var quote rune

	for _, r := range s {
		switch {
		case inStr:
			cur.WriteRune(r)
			if r == quote {
				inStr = false
			}
			continue
		case r == '"' || r == '\'':
			inStr = true
			quote = r
			cur.WriteRune(r)
		case r == '{' || r == '[' || r == '(':
			depth++
			cur.WriteRune(r)
		case r == '}' || r == ']' || r == ')':
			depth--
			cur.WriteRune(r)
		case r == ',' && depth == 0:
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// QueryMongo 执行一次只读查询，返回统一的 QueryResult。
//
// 这里不接收原始命令行，而是接收已解析好的结构化请求：
// 命令的合法性由 ParseMongoQuery 在 HTTP 层校验，避免把解析职责混进适配器。
func QueryMongo(ctx context.Context, ad Adapter, req MongoQueryRequest) (*QueryResult, error) {
	m, ok := ad.(*mongoAdapter)
	if !ok {
		return nil, fmt.Errorf("adapter is not a mongo adapter")
	}

	op := req.Op
	if op == "" {
		op = "find"
	}
	if !mongoReadOps[op] {
		return nil, userInputf("不允许的 MongoDB 操作 %q", op)
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}

	collName := req.Collection
	var dbName string
	// 支持 shop.users 这种带库前缀的写法。
	// 用 SplitDBCollection 而不是就地拆：鉴权层必须按完全相同的规则拆，
	// 否则「鉴权认的库」和「实际查的库」会不一致——那正是越权的入口。
	dbName, collName, err := SplitDBCollection(req.Collection, req.Database)
	if err != nil {
		return nil, err
	}
	if dbName == "" {
		return nil, userInputf("未指定数据库")
	}
	if collName == "" {
		return nil, userInputf("未指定集合名")
	}

	coll := m.client.Database(dbName).Collection(collName)
	start := time.Now()

	// limit+1 用于判断是否被截断
	fetchLimit := int64(limit) + 1

	switch op {
	case "find", "findOne":
		parsed, err := parseMongoCallArgs(req.Args, op)
		if err != nil {
			return nil, err
		}
		filter, projection := parsed.Filter, parsed.Projection
		opts := options.Find().SetLimit(fetchLimit)
		if len(projection) > 0 {
			opts.SetProjection(projection)
		}
		// 链式 .sort({...}) 落到驱动的 Sort 选项上；不设就是自然顺序。
		if len(parsed.Sort) > 0 {
			opts.SetSort(parsed.Sort)
		}
		// 链式 .limit(n) 只作为上限的下限：不能顶破服务端 limit；
		// 并把最终生效的条数回写到 effectiveLimit，避免截断判断用错基准。
		effectiveLimit := limit
		if parsed.Limit > 0 && parsed.Limit < fetchLimit {
			opts.SetLimit(parsed.Limit)
			effectiveLimit = int(parsed.Limit)
		}
		if op == "findOne" {
			effectiveLimit = 1
			opts.SetLimit(1)
		}
		// 链式 .skip(n) 落到驱动 Skip 选项；不设就是从头取。
		// skip 不是「返回条数」，不影响截断判断（截断只跟 limit 有关）。
		if parsed.Skip > 0 {
			opts.SetSkip(parsed.Skip)
		}
		// 链式 .batchSize(n) 落到驱动 BatchSize：只影响游标每批取多少文档，
		// 不改变最终返回集合——纯粹传给 mongod 以贴合 mongosh 用户习惯。
		// int64 → int32 前先夹上限：超范围直接截断会变成负数传给驱动。
		if parsed.BatchSize > 0 {
			bs := parsed.BatchSize
			if bs > math.MaxInt32 {
				return nil, userInputf("batchSize 过大（上限 %d），得到 %d", math.MaxInt32, bs)
			}
			opts.SetBatchSize(int32(bs))
		}
		// 链式 .hint(文档/索引名)：文档形式（{a:1}）直接作 hints 传入；
		// 索引名形式（"a_1"）走 driver 的 SetHint(string)。
		// 索引不存在时 mongod 会报错，由上面的 find 错误包裹成可读信息——
		// 平台不猜索引是否存在（见 applyMongoChainCall 的注释）。
		if h := hintValue(parsed.Hint); h != nil {
			opts.SetHint(h)
		}
		// .comment(...) / .allowDiskUse(...) 对 find 不落到驱动选项：
		// comment 只是给慢查询日志看的标签，allowDiskUse 只对聚合有意义，
		// 两者已在解析阶段记录（parsed.Comment / parsed.AllowDiskUse），
		// 不影响结果集，不做进一步处理。

		cur, err := coll.Find(ctx, filter, opts)
		if err != nil {
			return nil, fmt.Errorf("mongo find: %w", err)
		}
		defer cur.Close(ctx)

		var docs []bson.D
		if err := cur.All(ctx, &docs); err != nil {
			return nil, fmt.Errorf("mongo decode: %w", err)
		}
		return mongoDocsToResult(docs, effectiveLimit, start), nil

	case "countDocuments", "count", "estimatedDocumentCount":
		filter, err := parseMongoCountArgs(req.Args, op)
		if err != nil {
			return nil, err
		}
		n, err := coll.CountDocuments(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("mongo count: %w", err)
		}
		return &QueryResult{
			Columns:   []string{"count"},
			Rows:      [][]interface{}{{n}},
			RowCount:  1,
			ElapsedMs: time.Since(start).Milliseconds(),
		}, nil

	case "distinct":
		field, filter, parsed, err := parseMongoDistinctArgs(req.Args, op)
		if err != nil {
			return nil, err
		}
		var values []interface{}
		if err := coll.Distinct(ctx, field, filter).Decode(&values); err != nil {
			return nil, fmt.Errorf("mongo distinct: %w", err)
		}
		// distinct 的链式 sort / limit / skip（mongosh 里允许）落到去重值列表上：
		// 排序（文档型值按字段、裸值按值本身）、偏移、截断。截断判断用
		// 「链式生效之后还有没有超出服务端 limit」——sort 本身不产生新值。
		values = applyDistinctChain(values, parsed)
		rows := make([][]interface{}, 0, len(values))
		for i, v := range values {
			if i >= limit {
				break
			}
			rows = append(rows, []interface{}{toJSONValue(v)})
		}
		return &QueryResult{
			Columns:   []string{field},
			Rows:      rows,
			RowCount:  len(rows),
			Truncated: len(values) > limit,
			ElapsedMs: time.Since(start).Milliseconds(),
		}, nil

	case "aggregate":
		// aggregate 也走链式解析：管道数组本身 + 可选链式 sort / limit / skip / 辅助方法。
		// parseMongoCallArgsCtx 对 aggregate 要求以 [ 开头（与 parseMongoPipeline 同口径），
		// 并把管道原文放 Pipeline。
		parsed, err := parseMongoCallArgsCtx(req.Args, op)
		if err != nil {
			return nil, err
		}
		pipeline, err := buildAggregatePipeline(parsed.Pipeline, parsed)
		if err != nil {
			return nil, err
		}
		cur, err := coll.Aggregate(ctx, pipeline)
		if err != nil {
			return nil, fmt.Errorf("mongo aggregate: %w", err)
		}
		defer cur.Close(ctx)

		var docs []bson.D
		for cur.Next(ctx) {
			var d bson.D
			if err := cur.Decode(&d); err != nil {
				return nil, fmt.Errorf("mongo decode: %w", err)
			}
			docs = append(docs, d)
			if len(docs) > limit {
				break
			}
		}
		return mongoDocsToResult(docs, limit, start), nil
	}

	return nil, userInputf("不支持的 MongoDB 操作 %q", op)
}

// buildAggregatePipeline 解析聚合管道原文（含方括号的 "[...]"），并把链式
// sort / skip / limit 追加为管道末尾的 $sort / $skip / $limit 阶段。
//
// 抽成纯函数是为了能单测（QueryMongo 首行是 *mongoAdapter 类型断言，
// 单测构造不出真适配器，写在 switch 里等于没有防线）。
// 追加顺序固定为 $sort → $skip → $limit：mongosh 里 aggregate([...]).sort(...)
// .skip(n).limit(n) 就是按链式出现顺序接在管道尾部；用户管道里已有的 $limit
// 与链式 limit 都生效（各自截断），与 mongosh 行为一致。
func buildAggregatePipeline(raw string, parsed mongoCallArgs) (mongo.Pipeline, error) {
	pipeline, err := parseMongoPipeline(raw)
	if err != nil {
		return nil, err
	}
	if len(parsed.Sort) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$sort", Value: parsed.Sort}})
	}
	if parsed.Skip > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$skip", Value: parsed.Skip}})
	}
	if parsed.Limit > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$limit", Value: parsed.Limit}})
	}
	return pipeline, nil
}

// parseMongoCountArgs 解析 count 系列的参数，并拒绝它语义上不接受的写法：
// 链式 sort / limit / skip（排序、截断、偏移对计数没有意义，静默忽略会让
// 用户以为计数是「排序后前 N 条」的结果）、投影（count 不接受投影）。
// 壳式辅助方法（pretty / toArray 等）已被剥离、记录在 AuxMethods 里，不算错。
//
// 抽成纯函数是为了能单测：QueryMongo 开头是 *mongoAdapter 类型断言，
// 单测构造不出真适配器，写在 switch 里等于没有防线。
func parseMongoCountArgs(args, op string) (bson.D, error) {
	parsed, err := parseMongoCallArgsCtx(args, op)
	if err != nil {
		return nil, err
	}
	if len(parsed.Sort) > 0 || parsed.Limit > 0 || parsed.Skip > 0 {
		return nil, userInputf("%s 不支持链式 sort / limit / skip", op)
	}
	if len(parsed.Projection) > 0 {
		return nil, userInputf("%s 不接受投影参数", op)
	}
	return parsed.Filter, nil
}

// parseMongoDistinctArgs 解析 distinct 的参数：字段名 + 可选过滤文档。
// 链式 sort / limit / skip 也接受：distinct 在 mongosh 里能链式，
// 这里把它们返回给调用方，由 QueryMongo 在取到全部值后按链式生效。
//
// 单独抽出来是为了能单测——QueryMongo 开头就做 *mongoAdapter 类型断言，
// 单测构造不出真适配器，直接写在 switch 里等于没有防线。
func parseMongoDistinctArgs(args, op string) (string, bson.D, mongoCallArgs, error) {
	// 空参数直接报「需要指定字段名」（比 splitMongoChain("") 的「应以 ( 开头」直白）。
	if strings.TrimSpace(args) == "" {
		return "", nil, mongoCallArgs{}, userInputf("distinct 需要指定字段名")
	}
	parsed, err := parseMongoCallArgsCtx(args, "distinct")
	if err != nil {
		return "", nil, mongoCallArgs{}, err
	}
	if parsed.CallArgs == "" {
		return "", nil, mongoCallArgs{}, userInputf("distinct 需要指定字段名")
	}
	return parsed.CallArgs, parsed.Filter, parsed, nil
}

// applyDistinctChain 把链式 sort / limit / skip / 辅助方法应用到 distinct 的结果值上。
//
// distinct 返回的是一个「去重后的标量值列表」。mongosh 里的 `.sort({"_id":-1})`
// 对 distinct 结果来说没有字段可排（值是裸值而非文档），因此**只对文档型值**
// （值是 bson.D 或 map）才按 sort 文档比较；裸值（字符串/数字）按值本身
// 的 UTF-8 字符串序排——否则用户写 .sort() 会得到「看起来没生效」。
// limit / skip 落在排序后的列表上。
//
// 返回新的（可能被重排/截断的）值列表；不修改入参。
func applyDistinctChain(values []interface{}, parsed mongoCallArgs) []interface{} {
	if parsed.Skip <= 0 && parsed.Limit <= 0 && len(parsed.Sort) == 0 {
		return values
	}
	out := append([]interface{}(nil), values...)
	// 稳定排序：排序键相等时保持原有相对顺序（去重值的提取顺序本身不稳定，
	// 但这里只对用户显式要求的字段排序，未指定的字段不参与比较）。
	if len(parsed.Sort) > 0 {
		sort.SliceStable(out, func(i, j int) bool {
			for _, s := range parsed.Sort {
				dir := 1
				if isSortNegative(s.Value) {
					dir = -1
				}
				// 排序字段在标量 distinct 结果里没有意义（裸值没有字段），
				// 按「值本身」比较：字符串比较它们，便于 sort({字段:1}) 至少行为稳定。
				ci := distinctSortKey(out[i], s.Key)
				cj := distinctSortKey(out[j], s.Key)
				cmp := compareDistinctKey(ci, cj)
				if cmp != 0 {
					return cmp*dir < 0
				}
			}
			return false
		})
	}
	if parsed.Skip > 0 {
		if parsed.Skip >= int64(len(out)) {
			return []interface{}{}
		}
		out = out[parsed.Skip:]
	}
	if parsed.Limit > 0 && parsed.Limit < int64(len(out)) {
		out = out[:parsed.Limit]
	}
	return out
}

// distinctSortKey 取一个去重值在指定排序字段上的比较键。
// 文档型值（bson.D / map）取字段值；裸值没有字段，返回值本身。
func distinctSortKey(v interface{}, key string) interface{} {
	if d, ok := v.(bson.D); ok {
		for _, kv := range d {
			if kv.Key == key {
				return kv.Value
			}
		}
		return nil
	}
	if m, ok := v.(map[string]interface{}); ok {
		return m[key]
	}
	if m, ok := v.(bson.M); ok {
		return m[key]
	}
	return v
}

// compareDistinctKey 比较两个比较键。
//
// 按 BSON 的常用语义：nil < 数字 < 字符串/其它 < 文档/数组。数字按数值比较
// （覆盖 int/int32/int64/float32/float64/uint 系列），字符串按字典序，
// bson.A（数组）按元素逐位比较（长度作次序），文档型值（排序键取到的是
// 文档、如嵌套字段）按字段名序。排序键类型不统一时（混合类型）按类型档位排，
// 保证排序稳定、结果可复现（mongosh 对混合类型同样有固定的类型序）。
func compareDistinctKey(a, b interface{}) int {
	ra, rb := distinctTypeRank(a), distinctTypeRank(b)
	if ra != rb {
		if ra < rb {
			return -1
		}
		return 1
	}
	switch ra {
	case 0: // nil
		return 0
	case 1: // 数字
		an, _ := asFloat(a)
		bn, _ := asFloat(b)
		switch {
		case an < bn:
			return -1
		case an > bn:
			return 1
		}
		return 0
	case 3: // 数组
		aa, aok := a.(bson.A)
		ba, bok := b.(bson.A)
		if aok && bok {
			n := len(aa)
			if len(ba) < n {
				n = len(ba)
			}
			for i := 0; i < n; i++ {
				if c := compareDistinctKey(aa[i], ba[i]); c != 0 {
					return c
				}
			}
			switch {
			case len(aa) < len(ba):
				return -1
			case len(aa) > len(ba):
				return 1
			}
			return 0
		}
	case 4: // 文档
		da, aok := a.(bson.D)
		db, bok := b.(bson.D)
		if aok && bok {
			n := len(da)
			if len(db) < n {
				n = len(db)
			}
			for i := 0; i < n; i++ {
				if da[i].Key != db[i].Key {
					if da[i].Key < db[i].Key {
						return -1
					}
					return 1
				}
				if c := compareDistinctKey(da[i].Value, db[i].Value); c != 0 {
					return c
				}
			}
			switch {
			case len(da) < len(db):
				return -1
			case len(da) > len(db):
				return 1
			}
			return 0
		}
	}
	// 其它/混合类型：空值 < 字符串/其它 < 数组 < 文档的档位已经过；同档位按文本比较
	as, bs := fmt.Sprint(a), fmt.Sprint(b)
	switch {
	case as < bs:
		return -1
	case as > bs:
		return 1
	}
	return 0
}

// distinctTypeRank 返回比较键的类型档位（mongosh 的排序类型序简化版）：
// nil=0、数字=1、字符串=2、数组=3、文档=4、其它=2。
func distinctTypeRank(v interface{}) int {
	switch v.(type) {
	case nil:
		return 0
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return 1
	case bson.A:
		return 3
	case bson.D:
		return 4
	}
	return 2
}

// asFloat 把常见数字类型转成 float64 用于比较。
func asFloat(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// isSortNegative 判断排序方向是否为 -1。
func isSortNegative(v interface{}) bool {
	if n, ok := asFloat(v); ok {
		return n == -1
	}
	return false
}

// parseMongoPipeline 解析 aggregate 的管道数组。
// 额外再校验一次 $out / $merge，防止绕过 ParseMongoQuery 直接调用适配器。
func parseMongoPipeline(args string) (mongo.Pipeline, error) {
	// 截取管道数组：从第一个 [ 到与之配对的 ]。
	//
	// 不能像 find 那样「去掉末尾的 )」：管道后面还可能跟 options
	// （aggregate([...], {allowDiskUse:true})），截到 ) 会把 options 也带进去；
	// 也不能用 LastIndex("]")，字符串常量里可能有 ]。
	inner := args
	if start := strings.Index(inner, "["); start >= 0 {
		if end := matchBracket(inner, start); end > start {
			inner = inner[start : end+1]
		}
	}
	inner = strings.TrimSpace(inner)
	if !strings.HasPrefix(inner, "[") {
		return nil, userInputf("聚合管道必须是数组，形如 db.<集合>.aggregate([{\"$match\":{}}])")
	}

	// 先把 shell 字面量（NumberLong("...") 等）转成扩展 JSON，再解析。
	// 转换失败要能定位到具体字面量，所以放在关键字扫描之前。
	extJSON, err := shellExtJSON(inner)
	if err != nil {
		return nil, userInputf("聚合管道不是合法的 JSON/BSON：%v", err)
	}
	extJSON, err = quoteBareKeys(extJSON)
	if err != nil {
		// quoteBareKeys 的报错都是用户写法问题（非法字符、字符串未闭合）。
		return nil, userInputf("聚合管道不是合法的 JSON/BSON：%v", err)
	}

	lower := strings.ToLower(extJSON)
	for _, marker := range mongoWriteMarkers {
		if strings.Contains(lower, strings.ToLower(marker)) {
			return nil, userInputf("不允许的聚合阶段 %s：它会写入数据", marker)
		}
	}

	var stages []bson.D
	if err := bson.UnmarshalExtJSON([]byte(extJSON), false, &stages); err != nil {
		// 这一层是驱动对「已经转换过的扩展 JSON」的解码报错：可能带有内部
		// 解析细节，保持原样（交给上层脱敏），不包成 UserInputError。
		return nil, fmt.Errorf("聚合管道不是合法 JSON：%w", err)
	}

	pipeline := make(mongo.Pipeline, 0, len(stages))
	for _, s := range stages {
		pipeline = append(pipeline, s)
	}
	return pipeline, nil
}

// matchBracket 返回 s[open] 处 '[' 配对的 ']' 下标，找不到返回 -1。
// 跳过字符串常量内部的括号并处理反斜杠转义。
func matchBracket(s string, open int) int {
	depth := 0
	inStr := false
	for i := open; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// matchParen 返回 s[open] 处 '(' 配对的 ')' 下标，找不到返回 -1。
func matchParen(s string, open int) int {
	depth := 0
	inStr := false
	for i := open; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// shellExtJSON 把 mongo shell 里常见的字面量调用转成扩展 JSON 字符串。
//
// 为什么需要：平台收到的是 mongosh 里能原样跑的命令，用户自然会写
// NumberLong("...")、ObjectId("...")、ISODate("...")；而底层用
// UnmarshalExtJSON 解析，这些调用既不是严格 JSON 也不是扩展 JSON，
// 报出来的却是「invalid JSON input. Position: 6. Character: $」——
// 位置指向管道里的 $match，真正的问题在那之前的 NumberLong，很容易误判。
//
// 支持的替代（其它形如 Foo(...) 的调用原样保留，交给解析器报错，
// 不擅自猜测语义）：
//
//	NumberLong("123") / NumberLong(123)   → {"$numberLong":"123"}
//	NumberInt(1)                          → {"$numberInt":"1"}
//	NumberDecimal("1.5")                  → {"$numberDecimal":"1.5"}
//	ObjectId("...") / ObjectID("...")     → {"$oid":"..."}
//	ISODate("...")                        → {"$date":"..."}
//	new Date("...") / new Date(毫秒)       → {"$date":...}
//
// 只替换字符串常量之外的调用，字符串里的 NumberLong 字样保持原样。
func shellExtJSON(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s) + 32)

	for i := 0; i < len(s); {
		c := s[i]

		// 字符串常量原样透传
		if c == '"' {
			j := i + 1
			for j < len(s) {
				if s[j] == '\\' {
					j += 2
					continue
				}
				if s[j] == '"' {
					j++
					break
				}
				j++
			}
			if j > len(s) {
				j = len(s)
			}
			b.WriteString(s[i:j])
			i = j
			continue
		}

		// 标识符左边界：避免把 MyNumberLong( 当成 NumberLong(
		if isJSIdentStart(c) && (i == 0 || !isJSIdentChar(s[i-1])) {
			lit, next, ok, err := matchShellLiteral(s, i)
			if err != nil {
				return "", err
			}
			if ok {
				b.WriteString(lit)
				i = next
				continue
			}
		}

		b.WriteByte(c)
		i++
	}
	return b.String(), nil
}

// isJSIdentStart 判断字节能否作为 JS 标识符首字符（含 $）。
// 不复用 adapter.go 的 isIdentChar：那里不含 $，而这里的字面量
// 与聚合字段名都可能带 $。
func isJSIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isJSIdentChar(c byte) bool {
	return isJSIdentStart(c) || (c >= '0' && c <= '9')
}

// isBareKeyChar 判断字节能否出现在裸键名里：标识符字符加点号。
// 点号必须算进去，否则 {"_id.status":1} 会被切成 "_id" + ".status"。
func isBareKeyChar(c byte) bool {
	return isJSIdentChar(c) || c == '.'
}

// matchShellLiteral 尝试从 s[i] 起匹配一个已知的 shell 字面量调用，
// 返回替换文本与调用结束后的下标。
func matchShellLiteral(s string, i int) (lit string, next int, ok bool, err error) {
	type conv struct {
		fn  string
		gen func(string) (string, error)
	}
	convs := []conv{
		{"NumberLong", func(a string) (string, error) { return jsonNumber("$numberLong", a) }},
		{"NumberInt", func(a string) (string, error) { return jsonNumber("$numberInt", a) }},
		{"NumberDecimal", func(a string) (string, error) { return jsonString("$numberDecimal", a, "数字") }},
		{"ObjectId", func(a string) (string, error) { return jsonString("$oid", a, "ObjectId") }},
		{"ObjectID", func(a string) (string, error) { return jsonString("$oid", a, "ObjectId") }},
		{"ISODate", func(a string) (string, error) { return jsonString("$date", a, "日期") }},
		{"Date", matchDate},
	}

	rest := s[i:]
	// new Date(...) 的标识符起点在 new 之后
	nameStart := 0
	if strings.HasPrefix(rest, "new ") {
		nameStart = 4
	}

	for _, c := range convs {
		name := rest[nameStart:]
		if !strings.HasPrefix(name, c.fn) {
			continue
		}
		if after := nameStart + len(c.fn); after < len(rest) && isJSIdentChar(rest[after]) {
			continue
		}
		k := nameStart + len(c.fn)
		for k < len(rest) && (rest[k] == ' ' || rest[k] == '\t' || rest[k] == '\r' || rest[k] == '\n') {
			k++
		}
		if k >= len(rest) || rest[k] != '(' {
			continue
		}
		close := matchParen(rest, k)
		if close < 0 {
			return "", 0, false, fmt.Errorf("%s( 的括号未闭合", c.fn)
		}
		out, cerr := c.gen(strings.TrimSpace(rest[k+1 : close]))
		if cerr != nil {
			return "", 0, false, cerr
		}
		return out, i + close + 1, true, nil
	}
	return "", 0, false, nil
}

// jsonNumber 生成 {"$key":"<整数>"}，兼容 NumberLong("1") 与 NumberLong(1)。
func jsonNumber(key, arg string) (string, error) {
	v := strings.Trim(arg, `"'`)
	if v == "" {
		return "", fmt.Errorf("%s 的参数为空", key)
	}
	for _, r := range v {
		if (r < '0' || r > '9') && r != '-' {
			return "", fmt.Errorf("%s 的参数 %q 不是整数", key, v)
		}
	}
	return `{"` + key + `":"` + v + `"}`, nil
}

// jsonString 生成 {"$key":"<字符串>"}，参数已带引号时去掉。
func jsonString(key, arg, what string) (string, error) {
	v := strings.TrimSpace(arg)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		v = v[1 : len(v)-1]
	}
	if v == "" {
		return "", fmt.Errorf("%s 的参数不是合法的%s", key, what)
	}
	return `{"` + key + `":"` + v + `"}`, nil
}

// matchDate 处理 Date(...) / new Date(...)：空参按当前时间，数字按毫秒时间戳，
// 带引号按 ISO 字符串。多参数写法（年, 月, 日…）语义依赖时区，不猜，直接报错。
func matchDate(arg string) (string, error) {
	v := strings.TrimSpace(arg)
	switch {
	case v == "":
		return `{"$date":{"$numberLong":"§now§"}}`, nil
	case strings.Contains(v, ","):
		return "", fmt.Errorf(`不支持多参数的 Date(...)，请改用 ISODate("2024-01-01T00:00:00Z")`)
	case len(v) >= 2 && (v[0] == '"' || v[0] == '\''):
		return jsonString("$date", v, "日期")
	}
	for _, r := range v {
		if (r < '0' || r > '9') && r != '-' {
			return "", fmt.Errorf("Date(%s) 的参数无法识别，请改用 ISODate 或毫秒时间戳", v)
		}
	}
	return `{"$date":{"$numberLong":"` + v + `"}}`, nil
}

// mongoDocsToResult 把文档列表转成表格形态。
//
// 文档字段不固定，取所有文档键的并集作为列，缺失的填 nil。
func mongoDocsToResult(docs []bson.D, limit int, start time.Time) *QueryResult {
	truncated := false
	if len(docs) > limit {
		docs = docs[:limit]
		truncated = true
	}

	// 保持首次出现顺序收集列名
	seen := map[string]bool{}
	var columns []string
	for _, d := range docs {
		for _, kv := range d {
			if !seen[kv.Key] {
				seen[kv.Key] = true
				columns = append(columns, kv.Key)
			}
		}
	}
	if len(columns) == 0 {
		columns = []string{"_id"}
	}

	rows := make([][]interface{}, 0, len(docs))
	for _, d := range docs {
		row := make([]interface{}, len(columns))
		vals := make(map[string]interface{}, len(d))
		for _, kv := range d {
			vals[kv.Key] = kv.Value
		}
		for i, c := range columns {
			row[i] = toJSONValue(vals[c])
		}
		rows = append(rows, row)
	}

	return &QueryResult{
		Columns:   columns,
		Rows:      rows,
		RowCount:  len(rows),
		Truncated: truncated,
		ElapsedMs: time.Since(start).Milliseconds(),
	}
}

// toJSONValue 把 BSON 值转成前端能直接显示的形式。
// 嵌套文档采用压缩 JSON，避免表格里出现 [object Object]。
func toJSONValue(v interface{}) interface{} {
	switch val := v.(type) {
	case nil:
		return nil
	case bson.D:
		b, err := json.Marshal(dToMap(val))
		if err == nil {
			return string(b)
		}
		return fmt.Sprint(val)
	case bson.A:
		b, err := json.Marshal(aToList(val))
		if err == nil {
			return string(b)
		}
		return fmt.Sprint(val)
	case bson.ObjectID:
		return val.Hex()
	case bson.DateTime:
		return val.Time().Format(time.RFC3339)
	default:
		return val
	}
}

func dToMap(d bson.D) interface{} {
	// 用 json 可序列化的形式
	m := make(map[string]interface{}, len(d))
	for _, kv := range d {
		m[kv.Key] = toPlain(kv.Value)
	}
	return m
}

func aToList(a bson.A) []interface{} {
	out := make([]interface{}, len(a))
	for i, v := range a {
		out[i] = toPlain(v)
	}
	return out
}

func toPlain(v interface{}) interface{} {
	switch val := v.(type) {
	case bson.D:
		return dToMap(val)
	case bson.A:
		return aToList(val)
	case bson.ObjectID:
		return val.Hex()
	case bson.DateTime:
		return val.Time().Format(time.RFC3339)
	default:
		return val
	}
}
