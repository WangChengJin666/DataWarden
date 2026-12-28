package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// defaultMaxToolRows 是模型单次能拿到的行数上限的**默认值**。
// 真实上限由 New(deps, maxRows) 注入（来自 config.MCPMaxRows）。
//
// 比网页的 QUERY_ROW_LIMIT（500）更小：模型不需要 500 行，行数越多 token 越贵，
// 也越容易把敏感数据带进对话。
const defaultMaxToolRows = 200

// toolError 是给模型的工具级错误。SDK 会把它包成 isError=true 的结果，
// 模型读到之后可以改参数重试——这与「服务器崩了」必须区分开。
type toolError struct{ msg string }

func (e *toolError) Error() string { return e.msg }

func toolErr(format string, args ...any) error {
	return &toolError{fmt.Sprintf(format, args...)}
}

// clampRows 把请求行数收进 [1, s.maxRows]，0 表示用上限。
//
// 必须是方法而不是包级函数：上限来自配置（MCP_MAX_ROWS），
// 写成包级常量会让配置项形同虚设。
func (s *Server) clampRows(n int) int {
	if n <= 0 || n > s.maxRows {
		return s.maxRows
	}
	return n
}

// ---------- list_datasources ----------

type listDatasourcesIn struct{}

type datasourceOut struct {
	ID              int64    `json:"id"`
	Name            string   `json:"name"`
	Type            string   `json:"type"`
	DefaultDatabase string   `json:"default_database,omitempty"`
	Description     string   `json:"description,omitempty"`
	Databases       []string `json:"databases,omitempty"`
}

type listDatasourcesOut struct {
	Items []datasourceOut `json:"items"`
	Hint  string          `json:"hint"`
}

func (s *Server) listDatasources(ctx context.Context, _ *sdkmcp.CallToolRequest, _ listDatasourcesIn) (*sdkmcp.CallToolResult, listDatasourcesOut, error) {
	id := identityOf(ctx)
	var items []dsBrief
	// 这个工具不涉及具体数据源，dsID 传 0（审计的 object 落到 token 维度）
	err := s.invoke(ctx, "list_datasources", 0, func() error {
		got, e := s.deps.ListDatasources(ctx, id)
		if e != nil {
			return e
		}
		items = make([]dsBrief, 0, len(got))
		for _, b := range got {
			dbs := make([]string, 0, len(b.Scopes))
			for _, sc := range b.Scopes {
				dbs = append(dbs, sc.Database)
			}
			items = append(items, dsBrief{
				ID: b.ID, Name: b.Name, Type: string(b.Type),
				DefaultDatabase: b.Database, Description: b.Description, Databases: dbs,
			})
		}
		return nil
	})
	if err != nil {
		return failureOf(err), listDatasourcesOut{}, err
	}
	out := listDatasourcesOut{
		Items: make([]datasourceOut, 0, len(items)),
		Hint: "这是你有权查询的数据源。按 type 选工具：mysql/postgresql 用 query_sql，" +
			"mongodb 用 query_mongo，redis 用 query_redis。" +
			"写操作只能用 submit_change_ticket，它会生成一张待审批工单。",
	}
	for _, it := range items {
		out.Items = append(out.Items, datasourceOut{
			ID: it.ID, Name: it.Name, Type: it.Type,
			DefaultDatabase: it.DefaultDatabase, Description: it.Description,
			Databases: it.Databases,
		})
	}
	return nil, out, nil
}

// dsBrief 是内部中转结构，避免在工具里直接操作 model 包的类型。
type dsBrief struct {
	ID              int64
	Name            string
	Type            string
	DefaultDatabase string
	Description     string
	Databases       []string
}

// ---------- list_databases ----------

type listDatabasesIn struct {
	DatasourceID int64 `json:"datasource_id" jsonschema:"数据源 ID，来自 list_datasources"`
}

type listDatabasesOut struct {
	Items       []string `json:"items"`
	NonEmpty    []string `json:"non_empty,omitempty"`
	ScanMaxKeys int      `json:"scan_max_keys,omitempty"`
}

func (s *Server) listDatabases(ctx context.Context, _ *sdkmcp.CallToolRequest, in listDatabasesIn) (*sdkmcp.CallToolResult, listDatabasesOut, error) {
	id := identityOf(ctx)
	var res DatabasesResult
	err := s.invoke(ctx, "list_databases", in.DatasourceID, func() error {
		var e error
		res, e = s.deps.ListDatabases(ctx, id, in.DatasourceID)
		return e
	})
	if err != nil {
		return failureOf(err), listDatabasesOut{}, err
	}
	return nil, listDatabasesOut{
		Items: res.Items, NonEmpty: res.NonEmpty, ScanMaxKeys: res.ScanMaxKeys,
	}, nil
}

// ---------- list_schemas ----------

type listSchemasIn struct {
	DatasourceID int64  `json:"datasource_id"`
	Database     string `json:"database" jsonschema:"PostgreSQL 的 database 名，来自 list_databases"`
}

type listSchemasOut struct {
	Items []string `json:"items"`
}

// listSchemas 只对 PostgreSQL 有意义：其它类型返回空列表（没有这一层）。
func (s *Server) listSchemas(ctx context.Context, _ *sdkmcp.CallToolRequest, in listSchemasIn) (*sdkmcp.CallToolResult, listSchemasOut, error) {
	id := identityOf(ctx)
	var items []string
	err := s.invoke(ctx, "list_schemas", in.DatasourceID, func() error {
		var e error
		items, e = s.deps.ListSchemas(ctx, id, in.DatasourceID, in.Database)
		return e
	})
	if err != nil {
		return failureOf(err), listSchemasOut{}, err
	}
	return nil, listSchemasOut{Items: items}, nil
}

// ---------- list_tables ----------

type listTablesIn struct {
	DatasourceID int64  `json:"datasource_id"`
	Database     string `json:"database" jsonschema:"库名；PostgreSQL 是 database 名，Redis 不适用"`
	Schema       string `json:"schema,omitempty" jsonschema:"PostgreSQL 必填：schema 名（先用 list_schemas 查看）；其它类型忽略"`
}

type listTablesOut struct {
	Items []string `json:"items"`
}

func (s *Server) listTables(ctx context.Context, _ *sdkmcp.CallToolRequest, in listTablesIn) (*sdkmcp.CallToolResult, listTablesOut, error) {
	id := identityOf(ctx)
	var items []string
	err := s.invoke(ctx, "list_tables", in.DatasourceID, func() error {
		var e error
		items, e = s.deps.ListTables(ctx, id, in.DatasourceID, in.Database, in.Schema)
		return e
	})
	if err != nil {
		return failureOf(err), listTablesOut{}, err
	}
	return nil, listTablesOut{Items: items}, nil
}

// ---------- describe_table ----------

type describeTableIn struct {
	DatasourceID int64  `json:"datasource_id"`
	Database     string `json:"database"`
	Schema       string `json:"schema,omitempty" jsonschema:"PostgreSQL 必填：schema 名；其它类型忽略"`
	Table        string `json:"table"`
}

type describeTableOut struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
}

func (s *Server) describeTable(ctx context.Context, _ *sdkmcp.CallToolRequest, in describeTableIn) (*sdkmcp.CallToolResult, describeTableOut, error) {
	id := identityOf(ctx)
	var cols []string
	err := s.invoke(ctx, "describe_table", in.DatasourceID, func() error {
		var e error
		cols, e = s.deps.ListColumns(ctx, id, in.DatasourceID, in.Database, in.Schema, in.Table)
		return e
	})
	if err != nil {
		return failureOf(err), describeTableOut{}, err
	}
	return nil, describeTableOut{Table: in.Table, Columns: cols}, nil
}

// ---------- 三个查询工具 ----------

type querySQLIn struct {
	DatasourceID int64  `json:"datasource_id"`
	Database     string `json:"database" jsonschema:"库名，必填；PostgreSQL 是 database 名"`
	Schema       string `json:"schema,omitempty" jsonschema:"PostgreSQL 必填：schema 名（先用 list_schemas 查看）；其它类型忽略"`
	SQL          string `json:"sql" jsonschema:"单条只读 SQL（SELECT / SHOW / EXPLAIN）"`
	RowLimit     int    `json:"row_limit,omitempty" jsonschema:"最多返回行数，上限由服务端配置决定"`
}

type queryMongoIn struct {
	DatasourceID int64  `json:"datasource_id"`
	Database     string `json:"database"`
	// Collection/Filter 是结构化输入；Command 是 mongosh 形态的原生命令，
	// 两者二选一（都填时 command 优先）。排序、限条数都写进命令里。
	Collection string `json:"collection,omitempty" jsonschema:"集合名；用 command 时可不填"`
	Filter     string `json:"filter,omitempty" jsonschema:"JSON 对象形式的过滤条件，省略等价于 {}"`
	Command    string `json:"command,omitempty" jsonschema:"mongosh 只读命令，例如 db.users.find({}).sort({_id:-1}).limit(10)；只支持 find/findOne/countDocuments/distinct/aggregate，链式支持 .sort/.limit/.skip/.batchSize/.comment/.hint/.allowDiskUse 与 .pretty()/.toArray()/.noCursorTimeout() 等壳式辅助（explain/collation/maxTimeMS 会被拒绝），count* 不接受链式 sort/limit/skip，distinct 与 aggregate 支持链式 sort/limit/skip"`
	RowLimit   int    `json:"row_limit,omitempty"`
}

type queryRedisIn struct {
	DatasourceID int64  `json:"datasource_id"`
	DB           int    `json:"db" jsonschema:"Redis 的 db 号，从 0 开始"`
	Key          string `json:"key,omitempty" jsonschema:"精确 key；与 pattern 二选一"`
	Pattern      string `json:"pattern,omitempty" jsonschema:"SCAN 的匹配模式，如 user:1001:*；与 key 二选一"`
	RowLimit     int    `json:"row_limit,omitempty"`
}

type queryOut struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"row_count"`
	Truncated bool     `json:"truncated"`
	ElapsedMs int64    `json:"elapsed_ms"`
	// Note 是给模型的操作提示（例如「已截断，请加 WHERE」）。
	// 它必须放在结构化输出里：单独塞进 content 会把 SDK 的兜底挡掉。
	Note string `json:"note,omitempty"`
}

func (s *Server) querySQL(ctx context.Context, _ *sdkmcp.CallToolRequest, in querySQLIn) (*sdkmcp.CallToolResult, queryOut, error) {
	id := identityOf(ctx)
	var res *QueryOutput
	err := s.invoke(ctx, "query_sql", in.DatasourceID, func() error {
		var e error
		res, e = s.deps.QuerySQL(ctx, id, SQLQuery{
			DatasourceID: in.DatasourceID,
			Database:     in.Database,
			Schema:       in.Schema,
			SQL:          in.SQL,
			RowLimit:     s.clampRows(in.RowLimit),
		})
		return e
	})
	return queryResult(res, err)
}

func (s *Server) queryMongo(ctx context.Context, _ *sdkmcp.CallToolRequest, in queryMongoIn) (*sdkmcp.CallToolResult, queryOut, error) {
	id := identityOf(ctx)
	var res *QueryOutput
	err := s.invoke(ctx, "query_mongo", in.DatasourceID, func() error {
		var e error
		res, e = s.deps.QueryMongo(ctx, id, MongoQuery{
			DatasourceID: in.DatasourceID,
			Database:     in.Database,
			Collection:   in.Collection,
			Filter:       in.Filter,
			Command:      in.Command,
			RowLimit:     s.clampRows(in.RowLimit),
		})
		return e
	})
	return queryResult(res, err)
}

func (s *Server) queryRedis(ctx context.Context, _ *sdkmcp.CallToolRequest, in queryRedisIn) (*sdkmcp.CallToolResult, queryOut, error) {
	id := identityOf(ctx)
	var res *QueryOutput
	err := s.invoke(ctx, "query_redis", in.DatasourceID, func() error {
		var e error
		res, e = s.deps.QueryRedis(ctx, id, RedisQuery{
			DatasourceID: in.DatasourceID,
			DB:           in.DB,
			Key:          in.Key,
			Pattern:      in.Pattern,
			RowLimit:     s.clampRows(in.RowLimit),
		})
		return e
	})
	return queryResult(res, err)
}

func queryResult(out *QueryOutput, err error) (*sdkmcp.CallToolResult, queryOut, error) {
	if err != nil {
		return failureOf(err), queryOut{}, err
	}
	if out == nil {
		// 给一句 note：否则模型收到的是 {"columns":null,"rows":null,...}，
		// 看起来像「查询成功但一条列都没有」，而不是「这次没有结果」。
		return nil, queryOut{Note: "查询没有返回结果"}, nil
	}
	q := queryOut{
		Columns:   out.Columns,
		Rows:      out.Rows,
		RowCount:  out.RowCount,
		Truncated: out.Truncated,
		ElapsedMs: out.ElapsedMs,
	}
	if out.Truncated {
		q.Note = "结果已截断，请用 WHERE / LIMIT 收窄范围后再取"
	}
	return nil, q, nil
}

// ---------- submit_change_ticket ----------

type submitChangeIn struct {
	DatasourceID int64    `json:"datasource_id"`
	Database     string   `json:"database" jsonschema:"目标库；Redis 填 db 号；PostgreSQL 填 schema"`
	DBName       string   `json:"db_name,omitempty" jsonschema:"PostgreSQL 必填：目标 database 名；其它类型不填"`
	Description  string   `json:"description" jsonschema:"变更说明：为什么改、改什么、影响范围。审批人唯一的判断依据"`
	Statements   []string `json:"statements" jsonschema:"变更语句，按执行顺序，1..20 条。回滚语句由平台自动生成，不要填"`
}

type submitChangeOut struct {
	TicketID       int64  `json:"ticket_id"`
	Status         string `json:"status"`
	StatementCount int    `json:"statement_count"`
	Note           string `json:"note"`
}

func (s *Server) submitChange(ctx context.Context, _ *sdkmcp.CallToolRequest, in submitChangeIn) (*sdkmcp.CallToolResult, submitChangeOut, error) {
	id := identityOf(ctx)
	// 参数校验也要过 invoke：它在计时与审计之内，
	// 否则「模型循环提交 21 条」在审计里一条记录都没有——
	// 而那恰恰是最需要事后追「这个令牌在刷什么」的场景。
	var validateErr error
	if len(in.Statements) == 0 {
		validateErr = toolErr("statements 不能为空")
	} else if len(in.Statements) > 20 {
		validateErr = toolErr("一次最多提交 20 条语句，当前 %d 条", len(in.Statements))
	}
	var res *TicketResult
	err := s.invoke(ctx, "submit_change_ticket", in.DatasourceID, func() error {
		if validateErr != nil {
			return validateErr
		}
		var e error
		res, e = s.deps.SubmitChange(ctx, id, CreateTicketInput{
			DatasourceID: in.DatasourceID,
			Database:     in.Database,
			DBName:       in.DBName,
			Description:  in.Description,
			Statements:   in.Statements,
		})
		return e
	})
	if err != nil {
		return failureOf(err), submitChangeOut{}, err
	}
	if res == nil {
		e := toolErr("内部错误：建单没有返回结果")
		return failureOf(e), submitChangeOut{}, e
	}
	note := "工单已提交，等待 DBA 审批。审批通过后由平台自动执行，回滚语句已按提交时的数据快照生成。" +
		"你无法审批或执行，也不要声称已经改完。"
	return nil, submitChangeOut{
		TicketID:       res.TicketID,
		Status:         "pending",
		StatementCount: res.StatementCount,
		Note:           note,
	}, nil
}

// grantNotConfiguredMsg 是四个授权工具在依赖未装配时的统一说法。
//
// 与 httpapi 侧 MCPDeps.grantNotConfigured 的文案保持一致：两层说的必须是同一件事。
// 工具是**无条件注册**的，deps 里的这四个函数却是可选注入的——不判空就是
// 一次 nil 函数调用 panic。
const grantNotConfiguredMsg = "授权申请服务未配置，请到 DataWarden 网页申请授权"

// ---------- 授权申请四件套 ----------

type listApplyableIn struct{}

type applyableOut struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	Description  string `json:"description,omitempty"`
	MaxApplyDays int    `json:"max_apply_days"`
	Applied      bool   `json:"applied"`
	OpenQuery    bool   `json:"open_query"`
}

type listApplyableOut struct {
	Items []applyableOut `json:"items"`
	Hint  string         `json:"hint"`
}

func (s *Server) listApplyable(ctx context.Context, _ *sdkmcp.CallToolRequest, _ listApplyableIn) (*sdkmcp.CallToolResult, listApplyableOut, error) {
	id := identityOf(ctx)
	var got []ApplyableDatasource
	// 不碰具体数据源，dsID 传 0（mcp.call 审计的 object 落到 token 维度）
	err := s.invoke(ctx, "list_applyable_datasources", 0, func() error {
		if s.deps.ListApplyable == nil {
			return toolErr("%s", grantNotConfiguredMsg)
		}
		var e error
		got, e = s.deps.ListApplyable(ctx, id)
		return e
	})
	if err != nil {
		return failureOf(err), listApplyableOut{}, err
	}
	out := listApplyableOut{
		Items: make([]applyableOut, 0, len(got)),
		Hint: "只列出**开放申请**的数据源。applied=true 表示你已经有待审申请或生效授权，" +
			"不要再申请；open_query=true 表示该数据源免申请、直接可查，也不需要申请。" +
			"申请用 request_grant，审批由 DBA 在网页上完成，你无法自行批准。",
	}
	for _, d := range got {
		out.Items = append(out.Items, applyableOut{
			ID: d.ID, Name: d.Name, Type: d.Type, Description: d.Description,
			MaxApplyDays: d.MaxApplyDays, Applied: d.Applied, OpenQuery: d.OpenQuery,
		})
	}
	return nil, out, nil
}

type requestGrantIn struct {
	DatasourceID int64  `json:"datasource_id"`
	Days         int    `json:"days" jsonschema:"申请的有效天数，1..该数据源的 max_apply_days（见 list_applyable_datasources）"`
	Reason       string `json:"reason" jsonschema:"申请理由：为什么要查这个数据源。审批人唯一的判断依据，必填"`
	CanExport    bool   `json:"can_export,omitempty" jsonschema:"是否同时申请「把查询结果导出成 Excel」的权限；不需要就别填"`
}

type requestGrantOut struct {
	RequestID      int64  `json:"request_id"`
	DatasourceName string `json:"datasource_name"`
	Days           int    `json:"days"`
	CanExport      bool   `json:"can_export"`
	Status         string `json:"status"`
	Note           string `json:"note"`
}

func (s *Server) requestGrant(ctx context.Context, _ *sdkmcp.CallToolRequest, in requestGrantIn) (*sdkmcp.CallToolResult, requestGrantOut, error) {
	id := identityOf(ctx)
	// 参数校验也要过 invoke：与 submit_change_ticket 同一理由——
	// 「模型在循环提交」必须在 mcp.call 审计里留痕。
	var validateErr error
	if in.DatasourceID <= 0 {
		validateErr = toolErr("datasource_id 必填，先用 list_applyable_datasources 查可申请的数据源")
	} else if strings.TrimSpace(in.Reason) == "" {
		validateErr = toolErr("reason 必填：审批人只看得见这个理由")
	}
	var res *GrantRequestResult
	err := s.invoke(ctx, "request_grant", in.DatasourceID, func() error {
		if validateErr != nil {
			return validateErr
		}
		if s.deps.RequestGrant == nil {
			return toolErr("%s", grantNotConfiguredMsg)
		}
		var e error
		res, e = s.deps.RequestGrant(ctx, id, GrantRequestInput{
			DatasourceID: in.DatasourceID,
			Days:         in.Days,
			Reason:       in.Reason,
			CanExport:    in.CanExport,
		})
		if e != nil {
			return e
		}
		// nil 检查必须在 invoke **之内**：放在外面的话 mcp.call 已经记下
		// ok=true，模型却收到一条失败结果——审计与实际结果对不上。
		if res == nil {
			return toolErr("内部错误：申请没有返回结果")
		}
		return nil
	})
	if err != nil {
		return failureOf(err), requestGrantOut{}, err
	}
	note := "申请已提交，等待 DBA 审批。审批通过后你才能查询该数据源；" +
		"在通过之前不要声称已经拿到权限，也不要反复重新提交（重复申请会被拒绝）。"
	return nil, requestGrantOut{
		RequestID:      res.RequestID,
		DatasourceName: res.DatasourceName,
		Days:           res.Days,
		CanExport:      res.CanExport,
		Status:         "pending",
		Note:           note,
	}, nil
}

type listGrantRequestsIn struct{}

type grantRequestOut struct {
	ID             int64  `json:"id"`
	DatasourceID   int64  `json:"datasource_id"`
	DatasourceName string `json:"datasource_name"`
	Days           int    `json:"days"`
	Reason         string `json:"reason"`
	CanExport      bool   `json:"can_export"`
	Status         string `json:"status"`
	ReviewComment  string `json:"review_comment,omitempty"`
	CreatedAt      string `json:"created_at"`
}

type listGrantRequestsOut struct {
	Items []grantRequestOut `json:"items"`
	Hint  string            `json:"hint"`
}

func (s *Server) listGrantRequests(ctx context.Context, _ *sdkmcp.CallToolRequest, _ listGrantRequestsIn) (*sdkmcp.CallToolResult, listGrantRequestsOut, error) {
	id := identityOf(ctx)
	var got []GrantRequestItem
	err := s.invoke(ctx, "list_grant_requests", 0, func() error {
		if s.deps.ListGrantRequests == nil {
			return toolErr("%s", grantNotConfiguredMsg)
		}
		var e error
		got, e = s.deps.ListGrantRequests(ctx, id)
		return e
	})
	if err != nil {
		return failureOf(err), listGrantRequestsOut{}, err
	}
	out := listGrantRequestsOut{
		Items: make([]grantRequestOut, 0, len(got)),
		Hint:  "只包含你自己提交的申请单。status=pending 的可以撤销（cancel_grant_request）；approved / rejected / canceled 是终态。",
	}
	for _, r := range got {
		out.Items = append(out.Items, grantRequestOut{
			ID: r.ID, DatasourceID: r.DatasourceID, DatasourceName: r.DatasourceName,
			Days: r.Days, Reason: r.Reason, CanExport: r.CanExport,
			Status: r.Status, ReviewComment: r.ReviewComment,
			CreatedAt: r.CreatedAt.Format(time.RFC3339),
		})
	}
	return nil, out, nil
}

type cancelGrantRequestIn struct {
	RequestID int64 `json:"request_id" jsonschema:"申请单 ID，来自 list_grant_requests"`
}

type cancelGrantRequestOut struct {
	RequestID int64  `json:"request_id"`
	Status    string `json:"status"`
	Note      string `json:"note"`
}

func (s *Server) cancelGrantRequest(ctx context.Context, _ *sdkmcp.CallToolRequest, in cancelGrantRequestIn) (*sdkmcp.CallToolResult, cancelGrantRequestOut, error) {
	id := identityOf(ctx)
	var validateErr error
	if in.RequestID <= 0 {
		validateErr = toolErr("request_id 必填，先用 list_grant_requests 查自己的申请单")
	}
	// 撤销只能按 request_id 定位，mcp.call 审计的 object 落到 token 维度
	err := s.invoke(ctx, "cancel_grant_request", 0, func() error {
		if validateErr != nil {
			return validateErr
		}
		if s.deps.CancelGrantRequest == nil {
			return toolErr("%s", grantNotConfiguredMsg)
		}
		return s.deps.CancelGrantRequest(ctx, id, in.RequestID)
	})
	if err != nil {
		return failureOf(err), cancelGrantRequestOut{}, err
	}
	return nil, cancelGrantRequestOut{
		RequestID: in.RequestID,
		Status:    "canceled",
		Note:      "申请已撤销。撤销的是**申请**，不是已生效的授权——已批下来的权限只能由 DBA 在网页上收回。",
	}, nil
}

// ---------- 公共小工具 ----------

// textResult 生成**只含一行文本**的结果。
//
// ⚠ 只能用在「没有结构化数据」的场合（例如参数错误）。
// 带数据的工具必须用 dataResult：SDK 只在 Content 为空时才把结构化输出
// 兜底塞进 content，一旦这里给了摘要文本，模型就**只剩那句摘要**——
// 「返回 12 行（3 列）」而 12 行是什么它永远看不到。
func textResult(msg string) *sdkmcp.CallToolResult {
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: msg}},
	}
}

// 带数据的工具一律返回 nil 的 CallToolResult：
//
// SDK 在 Content 为空时会把结构化输出（函数的第二个返回值）序列化成 JSON 文本
// 放进 content，这是 MCP 规范建议的形态，也是各家 function-calling 客户端
// 真正会读的地方。一旦自己塞了「返回 12 行（3 列）」这类摘要，
// SDK 就不再兜底（见 sdk mcp/server.go 里 `if res.Content == nil` 那个分支），
// 模型于是**只能看到摘要**，看不到任何一行数据。
//
// 想加提示就写进结构化输出本身（各 Out 类型里的 note / hint 字段），
// 不要单独拼一段文本。

// failureOf 把错误翻译成「模型能行动的」工具结果。
//
// 三类错误分开处理：
//   - toolError：本包自己判定的参数错误，原样给；
//   - UserInputError：下层（querysvc / 建单）判定的「改参数就能解决」，原样给；
//   - 其它（内部故障）：脱敏 + 截断后给，不把目标库的原生报错整段透出去
//     （里面常有库名、表名、主机端口）。
func failureOf(err error) *sdkmcp.CallToolResult {
	var te *toolError
	if errors.As(err, &te) {
		return textResult(te.Error())
	}
	var ue UserInputError
	if errors.As(err, &ue) && ue.UserActionable() {
		return textResult(err.Error())
	}
	return textResult("查询失败：" + truncate(redactNativeError(err.Error()), 200))
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
