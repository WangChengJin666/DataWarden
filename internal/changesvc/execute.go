package changesvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

// 变更链路对不同数据源的分派。
//
// 四种数据源共用一套「工单 → 审批 → 执行 → 回滚」的状态机，差异只在三件事上：
//   - 语句是什么样（SQL / 命令清单 / 操作文档）
//   - 怎么在执行前采集前置状态
//   - 执行成功之后从返回值里能拿到什么（插入的主键）

// Target 是一次变更的目标数据源与目标库。
type Target struct {
	DatasourceID int64
	// Type 决定语句形态与执行路径。
	Type model.DatasourceType
	// Database 是目标库：MySQL 是库名、PostgreSQL 是 schema、MongoDB 是库名、
	// Redis 是 db 号（空表示数据源配置的那个）。
	Database string
}

// Backend 是变更链路需要的数据源能力。由 httpapi 的工厂按类型装配。
//
// 做成一个结构体而不是接口：四种数据源的实现差异太大，
// 用接口会逼出「Mongo 也要实现 ExecInDatabase」这类空方法。
type Backend struct {
	// SQL 是 MySQL / PostgreSQL 的连接（复用查询那套适配器）。
	SQL adapter.Adapter
	// Redis 是 Redis 的写执行器。
	Redis *adapter.RedisExecutor
}

// Outcome 是一次变更执行 + 回滚推导的结果。
type Outcome struct {
	Affected  int64
	ElapsedMs int64
	// OutcomeUnknown 表示没拿到目标库的结果（超时 / 取消），语句可能已生效。
	OutcomeUnknown bool
	// RollbackSQL 是自动生成的撤销语句；空表示无法自动生成。
	RollbackSQL string
	// Snapshot 是执行前采集的前置状态（落库，供回滚时生成语句与审计）。
	Snapshot *Snapshot
	// RollbackWarning 非空说明为什么没有自动回滚。
	RollbackWarning string
	// Err 是执行错误（已翻译成给用户看的中文，含「没有执行」/「结果未定」前缀）。
	Err error

	// seqBefore / seqRead 是执行 INSERT 时同一条连接 / 同一个序列位置上读到起点（见 insertSeqTarget）。
	// 只在 ExecuteChange 内部用来推自增区间，不落库、不给调用方看。
	seqBefore int64
	seqRead   bool

	// indexUsed 是执行「建索引」时实际建成的索引名与语句里写的名字。
	// 只在 ExecuteChange 内部用来重写回滚语句（见 MongoCreateIndex 分支），不落库。
	indexUsed *adapter.MongoIndexCreation
}

// IndexUsed 返回建索引工单执行后实际建成的索引名（未建索引 / 无回报时为空）。
//
// 给审计用：执行时若发生了改名（集合里已有同名索引），审批人与事后排查都需要知道
// 「库里那个索引到底叫什么」——只看语句会以为建的就是 written 的那个名字。
func (o *Outcome) IndexUsed() (want, use string) {
	if o == nil || o.indexUsed == nil {
		return "", ""
	}
	return o.indexUsed.WantName, o.indexUsed.UseName
}

// Prepare 校验一条变更语句并解释它（给提交时的预览与回滚提示用）。
//
// 只做「能不能执行」与「有没有自动回滚」的判断，不连目标库的结构——
// 需要连库的部分在 Snapshot 阶段（提交工单时同步做，因为签名要当场生成）。
func Prepare(t model.DatasourceType, sqlText string) (normalized string, warning string, err error) {
	switch t {
	case model.TypeRedis:
		cmds, err := redisq.ParseRedisScript(sqlText)
		if err != nil {
			return "", "", err
		}
		lines := make([]string, 0, len(cmds))
		for _, c := range cmds {
			lines = append(lines, c.Line)
		}
		return strings.Join(lines, "\n"), "", nil
	case model.TypeMongoDB:
		if _, err := adapter.ParseMongoChange(sqlText); err != nil {
			return "", "", err
		}
		return strings.TrimSpace(sqlText), "", nil
	default:
		p, err := parseChangeSQL(sqlText, DialectOfType(t))
		if err != nil {
			// 解析不了不等于不能执行：只说明没有自动回滚。
			return strings.TrimSpace(sqlText), err.Error(), nil
		}
		// 解析得了但推导不出回滚（不支持的 DDL、INSERT ... ON DUPLICATE KEY UPDATE 等）：同样只给告警，
		// 真正的拒绝在 SnapshotChange（提交链路）。
		if p.Why != "" {
			return strings.TrimSpace(sqlText), p.Why, nil
		}
		return strings.TrimSpace(sqlText), "", nil
	}
}

// RollbackForDiagnose 按语句与快照生成回滚语句（仅供诊断程序 / 测试使用）。
// dialect 可选：由数据源类型推出（见 DialectOfType），决定截取 WHERE 片段时的注释语法。
func RollbackForDiagnose(sqlText string, snap *Snapshot, dialect ...Dialect) string {
	p, err := parseChangeSQL(sqlText, dialect...)
	if err != nil {
		return ""
	}
	return BuildSQLRollback(p, snap)
}

// IsInsertStatement 判断是不是「执行后才拿得到回滚」的 INSERT（主键由数据库生成）。
// 带 Why 的 INSERT（`INSERT ... ON DUPLICATE KEY UPDATE`）不算：它生成不了回滚，提交时必须按 Why 拒，
// 不能当成「执行后补回滚」的插入放过去。
func IsInsertStatement(sqlText string) bool {
	p, err := parseChangeSQL(sqlText)
	return err == nil && p.Action == actInsert && p.Why == "" && !p.DDL
}

// SnapshotChange 在提交工单时采集前置状态并生成回滚语句。
//
// 为什么在提交时做而不是执行时：回滚语句要跟变更语句一起给审批人看，
// 而且执行阶段必须尽快结束（它跑在审批请求里）。代价是快照与执行之间
// 有一个时间窗口：快照取的是提交那一刻的原值，审批期间这些行若被别人改过，
// 回滚会把它们还原成提交时的样子（而不是执行前一瞬间的样子）。这是「按命中行的前置
// 快照还原」的固有代价，不是行镜像（README 开头的说明）：执行阶段**不**重新取值合并
// （重取会把执行后的现状当成原值）。
func (s *Service) SnapshotChange(ctx context.Context, t Target, b *Backend, sqlText string) (*Snapshot, string) {
	snapCtx, cancel := context.WithTimeout(ctx, s.snapshotTimeout())
	defer cancel()

	switch t.Type {
	case model.TypeRedis:
		cmds, err := redisq.ParseRedisScript(sqlText)
		if err != nil {
			return &Snapshot{Kind: "redis", Warning: err.Error()}, err.Error()
		}
		keys := redisq.KeysTouched(cmds)
		snaps, err := adapter.SnapshotRedis(snapCtx, b.Redis, keys)
		snap := &Snapshot{Kind: "redis", Redis: snaps}
		if err != nil {
			snap.Warning = "执行前读取 Redis 原值失败，无法自动生成回滚：" + err.Error()
			return snap, snap.Warning
		}
		// 客户端根本没装配（见 adapter.SnapshotRedis）时结果为空：这条路没有自动回滚。
		// 必须在这里给出原因——只回一个空字符串的话，调用方报的是「这条变更无法生成
		// 回滚语句」，用户不知道是「语句不支持」还是「连不上」，排错方向完全不同。
		if len(snaps) == 0 {
			snap.Warning = "执行前没能读取 Redis 原值（数据源连接未就绪），无法生成回滚语句"
			return snap, snap.Warning
		}
		// 采到了但**有 key 没采到**时，必须整条判为不可回滚：
		// 半套快照生成的回滚清单看着完整、其实只恢复了其中几个 key——
		// 已有的 key 会被恢复成提交那一刻的样子，没采到的 key 则被「DEL 新建 key」
		// 的规则误判成新建，回滚一执行就把它删了。这正是 set 变更回滚成裸 DEL 的成因。
		if !redisKeysAllCaptured(keys, snaps) {
			snap.Warning = "执行前没读到部分 key 的原值（共涉及 " + fmt.Sprint(len(keys)) +
				" 个 key），无法生成可靠的回滚语句，本次未提交。请检查数据源连接后重试，" +
				"或把这些 key 拆到单独的工单"
			snap.Truncated = true
			return snap, ""
		}
		plan := redisq.BuildRollback(snaps)
		snap.Warning = plan.Warning
		return snap, strings.Join(plan.Commands, "\n")

	case model.TypeMongoDB:
		ch, err := adapter.ParseMongoChange(sqlText)
		if err != nil {
			return &Snapshot{Kind: "mongodb", Warning: err.Error()}, err.Error()
		}
		if b.SQL == nil {
			return &Snapshot{Kind: "mongodb", Warning: "数据源连接未配置"}, "数据源连接未配置"
		}
		snap, err := adapter.SnapshotMongoChange(snapCtx, b.SQL, ch)
		if err != nil {
			w := "执行前读取 MongoDB 原文档失败，无法自动生成回滚：" + err.Error()
			return &Snapshot{Kind: "mongodb", Warning: w}, w
		}
		out := &Snapshot{Kind: "mongodb", Mongo: snap}
		cmds, warn := adapter.BuildMongoRollback(ch, snap, nil)
		// 插入类变更的回滚要等执行后拿到 _id；这里先按语句里自带的 _id 生成
		if len(cmds) == 0 && (ch.Op == adapter.MongoInsertOne || ch.Op == adapter.MongoInsertMany) {
			ids := adapter.InsertedIDs(ch)
			cmds, warn = adapter.BuildMongoRollback(ch, snap, ids)
			if len(ids) == 0 {
				warn = "插入的文档没有自带 _id（由数据库生成），执行后才能读回，提交时无法预先生成回滚；" +
					"执行成功后平台会自动补上回滚语句"
			}
		}
		out.Warning = warn
		return out, strings.Join(cmds, ";\n")

	default:
		if b.SQL == nil {
			return &Snapshot{Kind: "sql", Warning: "数据源连接未配置"}, "数据源连接未配置"
		}
		d := DialectOfType(t.Type)
		snap := s.SnapshotSQL(snapCtx, b.SQL, t.Database, sqlText, d)
		p, perr := parseChangeSQL(sqlText, d)
		if perr != nil {
			return snap, ""
		}
		rb := BuildSQLRollback(p, snap)
		return snap, rb
	}
}

// redisKeysAllCaptured 判断本次涉及的所有 key 都拿到了可用的前置状态。
//
// 「拿到」= 在快照里有这一条，且不是 unknown / Truncated。
// 少一个 key 都不能算数：漏采的 key 在 BuildRollback 里会被当成「原本不存在」，
// 生成的 DEL 会把执行后新建的同名 key 删掉；若它其实早已存在，删掉的就是业务数据。
func redisKeysAllCaptured(keys []string, snaps []redisq.RedisSnapshot) bool {
	got := make(map[string]redisq.RedisSnapshot, len(snaps))
	for _, s := range snaps {
		got[s.Key] = s
	}
	for _, k := range keys {
		s, ok := got[k]
		if !ok || s.Type == "unknown" || s.Truncated {
			return false
		}
	}
	return true
}

// snapshotTimeout 是采集前置状态的时限。读几条行而已，不该等太久。
func (s *Service) snapshotTimeout() time.Duration {
	if s.Timeout > 0 {
		return minDuration(s.Timeout, 30*time.Second)
	}
	return 30 * time.Second
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// ExecuteChange 执行一条变更语句（前向），并补齐「只有执行后才知道」的回滚信息
// （INSERT 生成的主键）与执行前快照的差异。
//
// 返回值里的 RollbackSQL 覆盖了提交时生成的那份：插入类变更在提交时多半拿不到主键。
func (s *Service) ExecuteChange(ctx context.Context, t Target, b *Backend, sqlText string, snap *Snapshot) Outcome {
	out := s.executeRaw(ctx, t, b, sqlText, snap)

	// 执行成功才谈得上「补回滚」：失败时没有任何改动需要撤。
	if out.Err != nil {
		return out
	}
	switch t.Type {
	case model.TypeRedis:
		// 提交时已生成；这里不重算（重算会把「执行后的现状」当成原值，回滚就变成了空操作）
	case model.TypeMongoDB:
		ch, err := adapter.ParseMongoChange(sqlText)
		if err != nil {
			return out
		}
		if ch.Op == adapter.MongoCreateIndex {
			// 回滚语句（dropIndex 名字）在提交时按**提交那一刻**的索引列表生成，而执行期
			// 按**执行那一刻**的列表决定要不要改名（撞名 → `<名字>_dwrollback`）。两者之间
			// 隔着审批，索引被人建了或删了都会对不上：
			//   - 提交时没占用、执行时占用了 → 执行建的是改名后的，落库的回滚却要删原名
			//     → 回滚会删掉别人执行前就有的索引；
			//   - 提交时占用了、执行时又被删了 → 执行建的是原名，回滚却要删改名后的
			//     → IndexNotFound，整单回滚卡死。
			// 所以执行成功后按**实际建成的名字**重写。索引名来自 out.indexUsed，
			// 由 executeRaw 在执行那一刻记下（不能在这里重新执行一次语句）。
			if out.indexUsed == nil {
				// 执行成功了，却拿不到「实际建成的索引名」——这只能说明装配错了
				// （适配器没实现 MongoIndexCreator，于是走了不带回报的路径）。
				// 不能静默保留提交时那份「预览」：那份名字在撞名时一定是错的，
				// 落库后回滚会删错索引。如实报错，让装配问题在第一次执行就暴露。
				// 注：executeRaw 已保证 createIndex 只有命中 MongoIndexCreator 才走那条路，
				// 所以走到这里说明适配器实现与接口约定不一致。
				out.Err = fmt.Errorf("内部错误：建索引执行成功但未回报实际索引名，无法生成可靠的回滚语句；" +
					"请把该数据源的工单标记为「无需回滚」并人工核实索引名")
				out.RollbackWarning = out.Err.Error()
				return out
			}
			// 用实际建成的名字重算回滚。拷一份快照再改，不动调用方传进来的那份
			// （它同时被 handler 拿去落库，改坏了会把「实际名字」当成提交时的状态）。
			msnap := &adapter.MongoChangeSnapshot{}
			if snap != nil && snap.Mongo != nil {
				copied := *snap.Mongo
				msnap = &copied
			}
			if msnap.Collection == "" {
				msnap.Collection = ch.Collection
			}
			if msnap.Database == "" {
				msnap.Database = ch.Database
			}
			msnap.IndexNameUsed = out.indexUsed.UseName
			cmds, warn := adapter.BuildMongoRollback(ch, msnap, nil)
			out.RollbackSQL = strings.Join(cmds, ";\n")
			out.RollbackWarning = warn
			return out
		}
		if ch.Op != adapter.MongoInsertOne && ch.Op != adapter.MongoInsertMany {
			return out
		}
		ids := adapter.InsertedIDs(ch)
		if len(ids) == 0 {
			// 文档没自带 _id：本次插入的 id 读不回来（驱动不回给后续查询），
			// 如实告警而不是拿「最近插入的文档」去猜。
			out.RollbackWarning = "插入的文档没有显式 _id，平台无法确认本次插入了哪几条（提交时应显式写 _id）"
			return out
		}
		if snap == nil || snap.Mongo == nil {
			snap = &Snapshot{}
		}
		om := snap.Mongo
		cmds, warn := adapter.BuildMongoRollback(ch, om, ids)
		if len(cmds) > 0 {
			out.RollbackSQL = strings.Join(cmds, ";\n")
			out.RollbackWarning = warn
		}
	default:
		// 只有 INSERT 的回滚需要「执行后才能知道的东西」（生成的主键）；
		// 其余 SQL 的回滚在提交时就已经生成好了，这里不再重算。
		// 执行阶段拿到的快照来自库里（Meta 不落库），表结构从 StoredMeta 还原。
		var meta *adapter.TableMeta
		if sm := snap.StoredMetaFor(); sm != nil {
			meta = sm.Restore()
		} else if snap != nil {
			meta = snap.MetaFor()
		}
		p, perr := parseChangeSQL(sqlText, DialectOfType(t.Type))
		// 带 Why 的 INSERT（`INSERT ... ON DUPLICATE KEY UPDATE`）生成不了回滚。新工单提交时已拒；存量工单
		// （修复前提交成功的）执行到这里不能静默跳过——把原因写进告警，让审批人 / DBA 看到这条没有回滚。
		if perr == nil && p.Action == actInsert && p.Why != "" {
			out.RollbackWarning = p.Why
			return out
		}
		if perr == nil && p.Action == actInsert {
			if meta == nil && snap != nil {
				return out
			}
			// 显式写了自增主键：不消耗序列，LAST_INSERT_ID 仍是上一条语句的值（真库验证过）。
			// 回滚直接按语句里写的主键删，不需要读任何东西。
			if keys := explicitInsertKeys(p, meta); len(keys) > 0 {
				if snap == nil {
					snap = &Snapshot{Kind: "sql"}
				}
				snap.StoredMeta = storeMeta(meta, dialectOfTable(meta))
				snap.Locator = p.locate(meta)
				snap.InsertedKeys = keys
				if rb := BuildSQLRollback(p, snap); rb != "" {
					out.RollbackSQL = rb
					out.RollbackWarning = ""
					return out
				}
			}
			hint := "这条 INSERT 的主键不是自增列（无法在执行后推出插入了哪些行），请改成先 SELECT 出主键再按主键插入"
			if keys, err := readInsertedKeys(ctx, b.SQL, meta, snap, &out); err == nil && len(keys) > 0 {
				// keys 为空但 err 为 nil：受影响行数为 0，没有行要删，回滚就是「什么都不做」
				if snap == nil {
					snap = &Snapshot{Kind: "sql"}
				}
				snap.StoredMeta = storeMeta(meta, dialectOfTable(meta))
				snap.Locator = p.locate(meta)
				snap.InsertedKeys = keys
				if rb := BuildSQLRollback(p, snap); rb != "" {
					out.RollbackSQL = rb
					out.RollbackWarning = ""
					return out
				}
			} else if err == nil && out.Affected == 0 && out.RollbackSQL == "" {
				// 一行都没插进去（WHERE 不成立 / INSERT ... SELECT 零命中）：Reverting 无需删任何行
				out.RollbackWarning = "本次 INSERT 没有插入任何行，无需回滚"
				return out
			} else if err != nil && errors.Is(err, errSeqUnavailable) {
				hint = "这条 INSERT 的主键不是自增列（无法在执行后推出插入了哪些行），" +
					"平台无法确定插入了哪些行，请拆成「先查出主键，再按主键插入」两条工单"
			}
			out.RollbackWarning = hint
		}
	}
	return out
}

// errSeqUnavailable 表示读不到自增序列（主键不是自增列，或数据源不支持）。
var errSeqUnavailable = errors.New("auto increment sequence is not available")

// readInsertedKeys 推回 INSERT 插进来的主键。
//
// 主键是自增列时只有一条可靠的路：**执行前在同一会话 / 同一序列位置上记下起点**（out.seqBefore，
// 由 adapter.ExecInsertSequencer 在执行的同一条连接上读），执行后按受影响行数推区间
// [起点 + 步长, 起点 + rows × 步长]。三条要点：
//   - 不能执行完再另开连接读 LAST_INSERT_ID：专用连接已经关掉，新连接读到的是 0（老缺陷）。
//   - 不能用 LAST_INSERT_ID 当终点：多行插入时它只是**第一行**，后面的行全部漏掉。
//   - 步长按 auto_increment_increment 算，不能默认 +1（双主部署上会推出一串不存在的主键）。
//
// 受影响行数为 0 时没有行要删，回滚是空操作（返回空切片，调用方按「无需回滚」处理）。
func readInsertedKeys(ctx context.Context, ad adapter.Adapter, meta *adapter.TableMeta, snap *Snapshot, out *Outcome) ([]string, error) {
	if meta == nil || len(meta.Key) != 1 || !out.seqRead {
		return nil, errSeqUnavailable
	}
	rows := out.Affected
	if rows < 0 {
		return nil, errSeqUnavailable
	}
	if rows == 0 {
		return nil, nil
	}
	from := out.seqBefore
	if from < 0 {
		return nil, errSeqUnavailable
	}
	// out.seqBefore 已经是**本次插入第一行**的 id：MySQL 读执行后的 LAST_INSERT_ID，
	// PG 读同一事务连接上的 currval——两者都精确对应本次插入，不受并发插入干扰。
	// 步长只影响随后的行（MySQL 的 auto_increment_increment 在双主部署上不是 1）。
	inc := int64(1)
	if s, ok := ad.(adapter.InsertKeys); ok {
		if step, err := s.InsertStep(ctx, meta.Schema); err == nil && step > 0 {
			inc = step
		}
	}
	first := from
	if first <= 0 {
		// 起点读成 0（不该发生，读不到时 seqRead 已经是 false）：退化成从 1 起，至少不拼空区间
		first = 1
	}
	last := first + (rows-1)*inc
	if snap != nil {
		snap.SeqFrom, snap.SeqTo = first, last
	}
	keys := make([]string, 0, rows)
	for i := int64(0); i < rows; i++ {
		keys = append(keys, fmt.Sprint(first+i*inc))
	}
	return keys, nil
}

// ExecuteRaw 只把语句发到目标库，不做任何回滚推导。
//
// 回滚路径用它：回滚语句必须**原样执行**，不能重新推导——重新推导会
// 以「现在的状态」为原值，生成的语句等于空操作，还会把原来的回滚语句覆盖掉。
func (s *Service) ExecuteRaw(ctx context.Context, t Target, b *Backend, sqlText string) Outcome {
	return s.executeRaw(ctx, t, b, sqlText, nil)
}

// executeRaw 真正把语句发到目标库。
func (s *Service) executeRaw(ctx context.Context, t Target, b *Backend, sqlText string, snap *Snapshot) Outcome {
	start := time.Now()
	execCtx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()

	switch t.Type {
	case model.TypeRedis:
		cmds, err := redisq.ParseRedisScript(sqlText)
		if err != nil {
			return Outcome{Err: err}
		}
		n, err := adapter.ExecRedis(execCtx, b.Redis, cmds)
		return finishOutcome(start, n, err, execCtx)

	case model.TypeMongoDB:
		if b.SQL == nil {
			return Outcome{Err: fmt.Errorf("%w: 数据源连接未配置", adapter.ErrTargetDatabase)}
		}
		// 这里必须**逐条**执行：回滚语句是「一条命令对应一次改动」的清单
		// （insertMany 的回滚是每个 _id 一条 deleteOne）。以前把整段交给
		// ExecMongoChange，而 ParseMongoChange 只认第一条命令、后面的被静默丢弃，
		// 于是「插了 2 条、回滚只删 1 条」，而且执行侧还报成功。
		// 前向路径（ExecuteChange）也走这里，语句本身只有一条，逐条无副作用。
		//
		// 建索引另走一条：适配器若能回报「实际建成的索引名」（MongoIndexCreator），
		// 用它——执行成功后要按那个名字重写回滚语句（见 ExecuteChange）。
		// 取不到回报能力时退回普通路径，回滚保留提交时那份。
		//
		// **只在语句真的是 createIndex 时才走带回报的路径**：那条路径会为每条命令
		// 调一次 MongoChangeTarget，而数据源配了 readPreference 时它每次都 newMongo
		// 造一个新客户端（见 DirectClient）。回滚清单动辄上千条 dropIndex / deleteOne，
		// 无条件走那条路会把回滚变慢几十倍、还可能打满连接。
		var (
			n   int64
			err error
		)
		if mch, perr := adapter.ParseMongoChange(sqlText); perr == nil && mch.Op == adapter.MongoCreateIndex {
			if ic, ok := b.SQL.(adapter.MongoIndexCreator); ok {
				var created *adapter.MongoIndexCreation
				n, created, err = ic.ExecIndexed(execCtx, t.Database, sqlText)
				out := finishOutcome(start, n, err, execCtx)
				out.indexUsed = created
				return out
			}
		}
		n, err = adapter.ExecMongoScript(execCtx, b.SQL, t.Database, sqlText)
		return finishOutcome(start, n, err, execCtx)

	default:
		if b.SQL == nil {
			return Outcome{Err: fmt.Errorf("%w: 数据源连接未配置", adapter.ErrTargetDatabase)}
		}
		// INSERT 要「执行前记自增起点」，必须与执行落在同一个会话 / 序列位置上：
		// 否则执行完再另开连接读 LAST_INSERT_ID 只能拿到 0（老缺陷）。见 adapter.ExecInsertSequencer。
		if seq, ok := insertSeqTarget(sqlText, snap); ok {
			n, before, seqOK, done, err := adapter.ExecInsertAndSeq(execCtx, b.SQL, t.Database, sqlText, seq.schema, seq.table, seq.key)
			if done {
				out := finishOutcome(start, n, err, execCtx)
				if err == nil && seqOK {
					out.seqBefore, out.seqRead = before, true
				}
				return out
			}
		}
		n, err := s.execSQL(execCtx, b.SQL, t, sqlText)
		return finishOutcome(start, n, err, execCtx)
	}
}

// explicitInsertKeys 取出 INSERT 里显式写出的主键值（按列顺序对位）。
//
// 只认「列清单里有自增列、且每一行都给的是字面量」的形态；有任何一行用的是表达式
// （UUID()、NOW()、子查询）就返回空——那种值拿不到，仍走其它路径。
func explicitInsertKeys(p *plan, meta *adapter.TableMeta) []string {
	if meta == nil || len(meta.Key) != 1 || len(p.InsertValues) == 0 {
		return nil
	}
	pos := -1
	for i, col := range p.Columns {
		if strings.EqualFold(strings.Trim(col, "`\"[]"), meta.Key[0]) {
			pos = i
			break
		}
	}
	if pos < 0 {
		return nil
	}
	out := make([]string, 0, len(p.InsertValues))
	for _, row := range p.InsertValues {
		if pos >= len(row) {
			return nil
		}
		// 只接受整数字面量：UUID() / 表达式 / 字符串函数都推不出真实主键
		v := strings.TrimSpace(row[pos])
		if v == "" || !isIntegerLiteral(v) {
			return nil
		}
		out = append(out, v)
	}
	return out
}

// isIntegerLiteral 判断 s 是不是一个（可带负号的）十进制整数字面量。
func isIntegerLiteral(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '-' || s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// insertSeqTarget 判断这条语句是不是「回滚要靠自增区间」的 INSERT，以及区间该按哪张表读。
//
// 只有单列主键的表才有区间可推：复合主键 / 业务主键的插入回滚本来就要按列值删，
// 走不到这里。表结构从快照里还原（Meta 不落库，见 ExecuteChange 的说明）。
func insertSeqTarget(sqlText string, snap *Snapshot) (struct{ schema, table, key string }, bool) {
	var t struct{ schema, table, key string }
	if snap == nil {
		return t, false
	}
	var meta *adapter.TableMeta
	if sm := snap.StoredMetaFor(); sm != nil {
		meta = sm.Restore()
	} else {
		meta = snap.MetaFor()
	}
	if meta == nil || len(meta.Key) != 1 {
		return t, false
	}
	dialect := DialectGeneric
	if dialectOfTable(meta) == "mysql" {
		dialect = DialectMySQL
	}
	p, err := parseChangeSQL(sqlText, dialect)
	if err != nil || p.Action != actInsert || p.Why != "" || p.DDL {
		return t, false
	}
	if !strings.EqualFold(p.Table.Table, meta.Table) {
		// 语句里的表与快照里的表不是同一张（多表 / 写错表名）：不推区间
		return t, false
	}
	// 显式写了自增列（`INSERT INTO t (id, v) VALUES (100, 'x')`）：这条语句不会调用 nextval，
	// LAST_INSERT_ID() 仍是**上一条语句**留下的值。拿它推区间会算出一串与本次插入无关的 id，
	// 回滚要么删 0 行、要么删到别人的行（真库验证：插入 id=1000000 后 LAST_INSERT_ID 仍是上一次的 9）。
	// 这种语句改由「按语句里写的主键删」处理，见 buildInsertRollback 的显式主键分支。
	for _, col := range p.Columns {
		if strings.EqualFold(strings.Trim(col, "`\"[]"), meta.Key[0]) {
			return t, false
		}
	}
	return struct{ schema, table, key string }{meta.Schema, meta.Table, meta.Key[0]}, true
}

// execSQL 把一段 SQL（前向语句，或整段回滚语句）发到目标库。
//
// 前向语句永远只有一条（提交时校验），原样一次发送。
// 回滚语句是逐行一条、用分号连接的，可能上万条：拆成单条后交给支持分批的
// adapter（adapter.BatchExecuter），由它在一个事务里按条执行——整段一次发送
// 在 MySQL 上会报 1064（连接默认不允许一次发多条），中途失败也会留下半截。
// adapter 不支持分批（测试替身）时退回整段一次发送。
func (s *Service) execSQL(ctx context.Context, ad adapter.Adapter, t Target, sqlText string) (int64, error) {
	d := DialectGeneric
	if t.Type == model.TypeMySQL {
		d = DialectMySQL
	}
	stmts := SplitSQLStatements(sqlText, d)
	switch len(stmts) {
	case 0:
		// 只有注释：没有要执行的语句（零命中的回滚就是一条说明）。
		return 0, nil
	case 1:
		return adapter.ExecChange(ctx, ad, t.Database, sqlText)
	}
	if n, ok, err := adapter.ExecMany(ctx, ad, t.Database, stmts); ok {
		return n, err
	}
	return adapter.ExecChange(ctx, ad, t.Database, sqlText)
}

// finishOutcome 按「是否拿到结果」判定执行结果。
//
// 超时 / 取消的判定不只看 errors.Is：不同驱动包装方式不一样（MySQL 驱动在连接被
// 取消时可能回 invalid connection）。只要返回时预算已经用完，这条语句就没有
// 确定的结果——语法错、约束冲突这类错误都是立刻返回的，不会等到超时。
func finishOutcome(start time.Time, n int64, err error, execCtx context.Context) Outcome {
	out := Outcome{Affected: n, ElapsedMs: time.Since(start).Milliseconds()}
	if err != nil {
		out.OutcomeUnknown = errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, context.Canceled) || execCtx.Err() != nil
		// 连不上 / 选不到库是「一条都没发出去」，与「执行了但失败」是两回事：
		// 调用方靠 errors.Is(ErrTargetDatabase) 区分，原文原样保留（用户排错要看）。
		out.Err = err
	}
	return out
}
