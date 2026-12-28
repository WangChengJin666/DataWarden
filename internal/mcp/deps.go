// Package mcp 注册 MCP 工具，把 querysvc / 元数据 / 建单编排暴露给
// AI 客户端。它**不含任何权限判定**：鉴权在 querysvc 与建单函数里，
// 本包只负责「把参数搬过去、把结果搬回来、把错误翻译成模型能读懂的话」。
//
// 刻意不依赖 gin：工具函数收到的是标准 context.Context，
// 这样工具层的测试不需要构造 HTTP 请求。
package mcp

import (
	"context"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
)

// Identity 是已通过令牌鉴权的调用方身份。
type Identity struct {
	UserID   int64
	Username string
	Role     model.Role
	IP       string
	UA       string
}

// Deps 是工具执行所需的全部外部能力。
//
// 字段全是**函数或窄接口**，而不是具体的 *store.Xxx / *httpapi.Xxx：
// 这几个能力分属不同包，直接依赖它们会让 mcp 包与 httpapi 包互相引用
// （httpapi 要装配 MCPHandler，mcp 又要 httpapi 的建单结构 → 循环依赖）。
// 用函数注入也让工具测试可以只造几条假数据，不需要数据库。
type Deps struct {
	// ListDatasources 返回「这个身份能查的数据源」。
	ListDatasources func(ctx context.Context, id Identity) ([]model.DatasourceBrief, error)
	// ListDatabases / ListSchemas / ListTables / ListColumns 是元数据。
	//
	// PostgreSQL 多库（迁移 0042）之后多一层：database（ListDatabases）→
	// schema（ListSchemas）→ table（ListTables）。非 PG 的 ListSchemas 返回空列表。
	ListDatabases func(ctx context.Context, id Identity, datasourceID int64) (DatabasesResult, error)
	ListSchemas   func(ctx context.Context, id Identity, datasourceID int64, database string) ([]string, error)
	ListTables    func(ctx context.Context, id Identity, datasourceID int64, database, schema string) ([]string, error)
	ListColumns   func(ctx context.Context, id Identity, datasourceID int64, database, schema, table string) ([]string, error)
	// QuerySQL / QueryMongo / QueryRedis 是三条查询通道，复用 querysvc。
	QuerySQL   func(ctx context.Context, id Identity, in SQLQuery) (*QueryOutput, error)
	QueryMongo func(ctx context.Context, id Identity, in MongoQuery) (*QueryOutput, error)
	QueryRedis func(ctx context.Context, id Identity, in RedisQuery) (*QueryOutput, error)
	// SubmitChange 复用 httpapi 的共享建单编排。
	SubmitChange func(ctx context.Context, id Identity, in CreateTicketInput) (*TicketResult, error)
	// ---------- 授权申请（提交 / 列表 / 撤销） ----------
	//
	// 为什么这三个能力也进 MCP：模型在 query_* 上撞到「没有查询授权」之后，
	// 唯一能继续推进的动作就是申请授权。如果平台不给它这个能力，模型只能
	// 让用户「去网页上申请」，而用户回到对话里又要重新描述一遍需求——
	// 授权是「人做的动作」这件事并没有变，变的是发起入口。
	//
	// 边界刻意只到「撤销自己的待审单」：审批与吊销仍然只能在网页上由 DBA 完成，
	// 模型既不能批也不能收回任何人的权限。
	//
	// ListApplyable 返回**可申请**的数据源（不含主机 / 端口 / 账号）。
	ListApplyable func(ctx context.Context, id Identity) ([]ApplyableDatasource, error)
	// RequestGrant 提交一张授权申请单。校验与网页同一套（角色 / 免申请开关 /
	// 是否开放申请 / 天数上限 / 重复申请），由 httpapi 侧实现，MCP 不重写。
	RequestGrant func(ctx context.Context, id Identity, in GrantRequestInput) (*GrantRequestResult, error)
	// ListGrantRequests 只返回调用人**自己**的申请单。
	ListGrantRequests func(ctx context.Context, id Identity) ([]GrantRequestItem, error)
	// CancelGrantRequest 撤销自己的待审申请。
	CancelGrantRequest func(ctx context.Context, id Identity, requestID int64) error
	// Record 写一条 mcp.call 审计。实现方必须自己吞掉错误与 panic。
	Record func(ctx context.Context, id Identity, ev CallEvent)
}

// DatabasesResult 是库列表；Redis 才有 NonEmpty 与 ScanMaxKeys。
type DatabasesResult struct {
	Items       []string
	NonEmpty    []string
	ScanMaxKeys int
	IsRedis     bool
}

// SQLQuery / MongoQuery / RedisQuery 是三条通道的入参。
type SQLQuery struct {
	DatasourceID int64
	Database     string
	// Schema 只有 PostgreSQL 用（迁移 0042）。PG 缺了它会被 querysvc 拒绝。
	Schema   string
	SQL      string
	RowLimit int
}

type MongoQuery struct {
	DatasourceID int64
	Database     string
	Collection   string
	Filter       string
	// Command 是 MongoDB 原生命令（如 db.users.find({}).sort({"_id":-1}).limit(10)）。
	// 与 Collection/Filter 二选一，命令行优先——交给 querysvc.NormalizeMongoInput 归一。
	Command  string
	RowLimit int
}

type RedisQuery struct {
	DatasourceID int64
	DB           int
	Key          string
	Pattern      string
	RowLimit     int
}

// QueryOutput 是统一的结果形态。
type QueryOutput struct {
	Columns   []string
	Rows      [][]any
	RowCount  int
	Truncated bool
	ElapsedMs int64
}

// CreateTicketInput / TicketResult 是本包自己的建单入参与结果。
//
// 为什么不在 Deps 里直接写 httpapi.CreateTicketInput：那会让 internal/mcp
// 依赖 internal/httpapi，而 httpapi 又依赖 internal/mcp（装配 MCPHandler），
// 形成循环依赖。用本包的类型，由 httpapi 侧做一次字段搬运——搬运是显式的，
// 字段改名时编译器会当场报错，比隐式转换安全。
type CreateTicketInput struct {
	DatasourceID int64
	Database     string
	// DBName 是 PostgreSQL 的目标 database（迁移 0042）。PG 必填，
	// 其它类型留空——它们的 Database 已经包含库维度。
	DBName      string
	Description string
	Statements  []string
}

// TicketResult 是建单结果里模型需要的那几个字段。
//
// 不含回滚语句与快照：一是体量大（快照是整行数据），二是回滚不该由模型校验
// ——它由平台生成，审批人看得到。给模型看只会诱导它去「修正」回滚。
type TicketResult struct {
	TicketID       int64
	StatementCount int
}

// UserInputError 由「调用方参数问题」类错误实现。
//
// 实现方必须提供 UserActionable()：mcp 包据此决定这条错误是原样交给模型
// （它改了参数就能重试），还是先脱敏再给（内部故障，原文里有库名表名）。
// 用接口而不是具体类型，是因为产生这类错误的地方在 httpapi 包里，
// 而 httpapi 不能反过来依赖 mcp 的私有类型。
type UserInputError interface {
	UserActionable() bool
}

// CallEvent 是一条工具调用审计。
type CallEvent struct {
	Tool         string
	OK           bool
	ElapsedMs    int64
	ErrText      string
	DatasourceID int64
}

// ApplyableDatasource 是「可以申请授权」的数据源在 MCP 侧的精简视图。
//
// 刻意不带 Host / Port / Username：申请页对所有登录用户开放，但那些字段
// 是连接凭据，模型拿它们没有任何用处，只会让它们进入对话记录。
// MaxApplyDays 必须给：模型要靠它填一个不会被拒的 days。
//
// Description 是**管理员写的自由文本**，平台原样带出（与网页申请页同口径）、
// 不做清洗：它可能含连接信息，填写时不要写凭据。
type ApplyableDatasource struct {
	ID           int64
	Name         string
	Type         string
	Description  string
	MaxApplyDays int
	// Applied 表示「已经有待审申请或生效授权」，此时再申请会被拒绝。
	Applied bool
	// OpenQuery 表示该数据源开启了免申请查询（迁移 0040）：直接可查，
	// 申请它只会在审批队列里堆一张 DBA 没法处理的单子。
	OpenQuery bool
}

// GrantRequestInput 是授权申请的入参。
//
// 不含 scope：申请粒度就是整个数据源（与网页同口径），落库值由服务端决定。
type GrantRequestInput struct {
	DatasourceID int64
	Days         int
	Reason       string
	CanExport    bool
}

// GrantRequestResult 是提交成功后模型需要知道的字段。
type GrantRequestResult struct {
	RequestID      int64
	DatasourceName string
	Days           int
	CanExport      bool
}

// GrantRequestItem 是「我的申请单」列表的一行。
type GrantRequestItem struct {
	ID             int64
	DatasourceID   int64
	DatasourceName string
	Days           int
	Reason         string
	CanExport      bool
	Status         string
	ReviewComment  string
	CreatedAt      time.Time
}
