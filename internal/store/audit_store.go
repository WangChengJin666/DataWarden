package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// AuditStore 读取 audit_log。
//
// 只读，没有 Insert / Update / Delete：写入走 internal/audit.Logger
// （querysvc.Auditor 的实现）。
//
// **表上没有防篡改触发器**（迁移 0022 已移除，且明确要求不要再加回来）：
// 真正的保护是数据库账号权限——业务账号不给 audit_log 的 UPDATE/DELETE/TRUNCATE。
// 触发器挡不住 TRUNCATE，只会给运维添堵并制造虚假的安全感，理由见 0022 头注释。
// 这里刻意不提供任何「清理历史审计」的能力——审计表的价值就在于
// 谁都不能改它，包括平台自己的管理员。
type AuditStore struct {
	pool *pgxpool.Pool
}

func NewAuditStore(pool *pgxpool.Pool) *AuditStore {
	return &AuditStore{pool: pool}
}

// AuditFilter 是审计日志的查询条件。零值表示「不限」。
//
// 每项都刻意留空即忽略：这个页面是排查工具，用户通常是
// 「记得大概是昨天下午、谁动的某个数据源」，先给一两个条件就出结果，
// 逼他填满全部字段只会让人干脆不用。
type AuditFilter struct {
	// Action 是精确匹配的审计动作（如 change.execute）。不做前缀匹配：
	// 动作名是枚举值，前缀匹配会让 "change." 这类输入把整类混在一起，
	// 而分类浏览本来就是前端下拉的职责。
	Action string
	// Actor 按操作人匹配，空则不限。数字走 actor_id 精确匹配，
	// 其它按 actor_name **或操作人当前姓名**精确匹配——用模糊匹配会让 "li" 命中一堆人。
	//
	// 为什么要认姓名：列表「操作人」列优先显示姓名（钉钉建出来的账号 actor_name
	// 是手机号），用户照着屏幕上的字填进来却搜不到，等于筛选坏了。
	// 姓名取联表的**当前**值，actor_name 是写入时的快照，任一命中即可。
	Actor string
	// Object 按审计对象匹配，两种写法都支持：
	//   "datasource:"  前缀匹配——一次捞出所有数据源相关的动作（旧口径）
	//   "datasource:14" 精确匹配——只查这一个对象
	//
	// 精确匹配走 object_type/object_id 两列（迁移 0021），而不是 LIKE 原串：
	// "datasource:1%" 会同时命中 1 和 14，而用户输入 "datasource:14" 时
	// 他要的显然只有 14。
	//
	// 不含冒号的输入（如「订单库」）按**主体名**匹配 subject 与 detail：
	// 用户知道的是数据源叫什么，而不是它编到几号。subject 是写入时的名字快照
	// （迁移 0021），所以改名不会让历史记录搜不到；历史记录 subject 为空，
	// 再兜一层 detail 文本，保证旧记录也能被名字捞出来。
	Object string
	// Source 按来源入口过滤（web / mcp）。取 detail->>'source'，
	// 不是独立列：这个值是 querysvc 自己写在 detail 里的，没有别的来源。
	// 用 jsonb 的 ->> 而不是 detail::text LIKE：后者会把 "source": "web"
	// 里的 web 也算命中，而这里要的是「这个字段等于 web」。
	Source string
	// Result 按「结果维度」过滤，取值 success / failed / denied：
	//   denied  → action 带 *_denied 后缀，**或** detail.result = "denied"
	//   failed  → action 带 *_failed 后缀，**或** detail.result = "failed"
	//   success → 其余全部
	//
	// 为什么要看 detail.result：有一批 action 成功与失败/拒绝**共用一个不带后缀的
	// 动作名**（元数据四件套 datasource.*，以及 change.promote 的变体）。action 是
	// 审计检索的主键，不能为了筛选维度改它——改名会让同一个动作出现在两个检索词下、
	// 还会让历史记录分裂。于是失败/拒绝的写入点自己在 detail 里写 result。
	//
	// 缺失该键时**回落旧规则**（只看后缀）：历史记录没有这个键，必须行为不变。
	//
	// ⚠ 两条判据是 **OR**：一条记录若同时满足「action 带 _denied 后缀」与
	// 「detail.result = failed」，会同时出现在 denied 与 failed 两个维度里，
	// 于是「三档之和 > 记录数」。当前没有任何写入点同时写后缀与 detail.result
	// （detail.result 只在 metadata_handler 与 mcp_handler 那几个无后缀 action 上写），
	// 所以不可达；但新增写入点时别把两者都写上。
	//
	// 放在后端而不是让前端在下拉里逐个挑 *.failed：动作名是新增最频繁的东西，
	// 每加一个动作前端就要多一条前缀逻辑，而「只看失败的」这个诉求是稳定的。
	Result string
	// Keyword 在 detail（JSONB 文本）与 object 里做不区分大小写的包含匹配。
	// 用 ILIKE 而不是全文检索：审计量在生产上不大，而 ILIKE 能直接命中
	// 用户在工单号 / 库名 / 对象 ID 上的随手搜索。
	Keyword string
	// IP 按来源 IP 匹配：含冒号（IPv6）或含点（IPv4）时整体前缀匹配，
	// 便于按网段 / 内网前缀批量看；也接受完整值精确命中。
	//
	// IP 是独立列而不是塞进 Keyword：排查「某台机器做过什么」时，
	// 关键字搜 ip 会连 detail 里出现同一串数字的记录一起捞出来（误报）。
	IP string
	// Since / Until 是左闭右开的时间区间，零值表示不限。
	Since time.Time
	Until time.Time
	// Limit / Offset 是分页。Limit 由调用方归一（见 AuditStore.List）。
	Limit  int
	Offset int
}

// auditPageLimit 是单页上限。审计详情里有 SQL 片段与工单内容，
// 一页取太多既拖慢响应，也让浏览器渲染成一张没法看的表。
const auditPageLimit = 200

// 结果维度的取值。与 AuditFilter.Result 的注释一一对应。
//
// 这三个常量是 HTTP 查询参数的契约，前端 AuditLogPage 的下拉值必须一致；
// 改了这里要同步改 web/src/pages/AuditLogPage.tsx。
const (
	auditResultSuccess = "success"
	auditResultFailed  = "failed"
	auditResultDenied  = "denied"
)

// List 按条件分页查询审计日志，同时返回符合条件的总数（用于分页器）。
//
// 返回顺序是最新在前：审计日志几乎总是「找刚发生的事」，
// 按 id 倒序即按写入顺序倒序（id 是 BIGSERIAL，比 created_at 更能
// 保证同一毫秒内的先后关系——批量写入时 created_at 可能完全相同）。
func (s *AuditStore) List(ctx context.Context, f AuditFilter) ([]model.AuditLog, int, error) {
	// 单页上限在这里统一兜住，不指望每个调用方都记得。
	if f.Limit <= 0 || f.Limit > auditPageLimit {
		f.Limit = auditPageLimit
	}
	if f.Offset < 0 {
		f.Offset = 0
	}

	// 条件按位置参数动态拼接。**值一律走 $n 绑定**，
	// 不把任何用户输入拼进 SQL 文本。
	//
	// 关键字里的 % / _ 必须转义：用户搜 "a_b" 时不该命中 "axb"，
	// 搜 "%" 时也不该把整张表捞出来。用反斜杠转义 + ESCAPE 声明，
	// 与 PostgreSQL LIKE 的默认转义字符一致。
	where := make([]string, 0, 5)
	args := make([]any, 0, 8)

	if a := strings.TrimSpace(f.Action); a != "" {
		args = append(args, a)
		where = append(where, fmt.Sprintf("a.action = $%d", len(args)))
	}
	if a := strings.TrimSpace(f.Actor); a != "" {
		// 纯数字按 id 匹配：页面上「操作人」列同时显示名字和 id，
		// 用户复制过来的是哪个都能查。
		if isDigits(a) {
			args = append(args, a)
			where = append(where, fmt.Sprintf("a.actor_id = $%d::bigint", len(args)))
		} else {
			// 登录名快照与**当前姓名**任一命中即可。两者都走精确匹配：
			// 模糊匹配会让 "li" 命中一堆人，而这一列是排查工具，宁可少命中也不能满屏噪音。
			//
			// u.display_name 来自 LEFT JOIN，账号不存在时是 NULL，
			// `NULL = $n` 恒为 NULL（不命中），不需要额外 coalesce。
			args = append(args, a)
			where = append(where, fmt.Sprintf("(a.actor_name = $%d OR u.display_name = $%d)", len(args), len(args)))
		}
	}
	if o := strings.TrimSpace(f.Object); o != "" {
		if kind, raw, hasID := strings.Cut(o, ":"); hasID && isDigits(raw) {
			// 精确到编号：优先用新列（历史记录这两列为空，所以补一个
			// object = 原串 的兜底，否则迁移前的记录一条都搜不到）
			args = append(args, kind, raw, o)
			where = append(where, fmt.Sprintf(
				"((a.object_type = $%d AND a.object_id = $%d::bigint) OR a.object = $%d)",
				len(args)-2, len(args)-1, len(args)))
		} else {
			// 两种写法走不同的列：
			//   "datasource:" / "user:" 这种以冒号结尾的类型标识 —— 原 object
			//     的**前缀**，语义是「这个类型的所有对象」。注意不能顺手让它
			//     也去 LIKE subject：类型串不是名字，匹配不到任何东西，
			//     但代价是这条最简单、最常用的查询多走一条 OR 分支。
			//   其它（含「订单库」这种名字）—— subject 与 detail 文本包含匹配，
			//     让用户可以按「叫什么」查，而不是必须知道它编到几号。
			args = append(args, escapeLike(o)+"%")
			n := len(args)
			if strings.HasSuffix(o, ":") {
				where = append(where, fmt.Sprintf("a.object LIKE $%d ESCAPE '\\'", n))
			} else {
				kw := "%" + escapeLike(o) + "%"
				args = append(args, kw)
				where = append(where, fmt.Sprintf(
					"(a.object LIKE $%d ESCAPE '\\' OR a.subject ILIKE $%d ESCAPE '\\' OR a.detail::text ILIKE $%d ESCAPE '\\')",
					n, len(args), len(args)))
			}
		}
	}
	if src := strings.TrimSpace(f.Source); src != "" {
		args = append(args, src)
		where = append(where, fmt.Sprintf("(a.detail->>'source') = $%d", len(args)))
	}
	switch strings.TrimSpace(f.Result) {
	case auditResultDenied:
		where = append(where,
			`(a.action LIKE '%\_denied' ESCAPE '\' OR a.detail->>'result' = 'denied')`)
	case auditResultFailed:
		where = append(where,
			`(a.action LIKE '%\_failed' ESCAPE '\' OR a.detail->>'result' = 'failed')`)
	case auditResultSuccess:
		// 「成功」= 既不是 denied 也不是 failed。用 NOT LIKE 而不是枚举动作名：
		// 动作名会一直增加，而这两个后缀是全站统一的约定。
		// COALESCE 兜住历史记录（没有 result 键）：它们必须继续按后缀判，
		// 否则这条语句会把旧记录全部踢出「成功」。
		where = append(where, `(a.action NOT LIKE '%\_denied' ESCAPE '\' AND a.action NOT LIKE '%\_failed' ESCAPE '\' AND COALESCE(a.detail->>'result', '') NOT IN ('denied', 'failed'))`)
	}
	if ip := strings.TrimSpace(f.IP); ip != "" {
		args = append(args, escapeLike(ip)+"%")
		where = append(where, fmt.Sprintf("a.ip LIKE $%d ESCAPE '\\'", len(args)))
	}
	if k := strings.TrimSpace(f.Keyword); k != "" {
		pat := "%" + escapeLike(k) + "%"
		args = append(args, pat)
		where = append(where, fmt.Sprintf("(a.detail::text ILIKE $%d ESCAPE '\\' OR a.object ILIKE $%d ESCAPE '\\')", len(args), len(args)))
	}
	if !f.Since.IsZero() {
		args = append(args, f.Since)
		where = append(where, fmt.Sprintf("a.created_at >= $%d", len(args)))
	}
	if !f.Until.IsZero() {
		args = append(args, f.Until)
		where = append(where, fmt.Sprintf("a.created_at < $%d", len(args)))
	}

	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	// count 必须带**同一份** JOIN：Actor 过滤会用到 u.display_name，
	// 少了 JOIN 这条 SQL 会直接报「列 u.display_name 不存在」而 500。
	// LEFT JOIN 不会让行数翻倍（app_user.id 是主键，每个 actor_id 至多匹配一行）。
	if err := s.pool.QueryRow(ctx,
		"SELECT count(*) FROM audit_log a LEFT JOIN app_user u ON u.id = a.actor_id"+cond,
		args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count audit log: %w", err)
	}

	// LIMIT / OFFSET 拼成位置参数而不是格式化整数：两者已在上面归一为
	// 非负整数，但仍走绑定，保持「SQL 文本里不出现任何变量」这条纪律。
	pageArgs := append(append([]any{}, args...), f.Limit, f.Offset)
	// 联表有两个用途，都只用 app_user 这一张表：
	//   - 带出操作人**当前**的姓名，纯粹是展示；
	//   - 让 Actor 过滤能按姓名命中（见上面那个分支）。
	// LEFT JOIN 而不是内连接：账号被删（甚至手工清掉）时记录仍要能查出来，
	// 内连接会让「人已经不在了」的那批审计整页消失。
	// count 与列表用同一份 JOIN，所以分页总数与列表口径一致。
	// actor_name 仍是写入时的快照，姓名只是让人认得出号码式的登录名。
	q := "SELECT a.id, a.actor_id, a.actor_name, coalesce(u.display_name, ''), a.actor_role, a.action, a.object, " +
		"a.object_type, coalesce(a.object_id, 0), a.subject, a.summary, a.detail, a.ip, a.user_agent, a.created_at " +
		"FROM audit_log a LEFT JOIN app_user u ON u.id = a.actor_id" + cond +
		fmt.Sprintf(" ORDER BY a.id DESC LIMIT $%d OFFSET $%d", len(args)+1, len(args)+2)

	rows, err := s.pool.Query(ctx, q, pageArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query audit log: %w", err)
	}
	defer rows.Close()

	out := []model.AuditLog{}
	for rows.Next() {
		var a model.AuditLog
		if err := rows.Scan(&a.ID, &a.ActorID, &a.ActorName, &a.ActorDisplayName, &a.ActorRole, &a.Action, &a.Object,
			&a.ObjectType, &a.ObjectID, &a.Subject, &a.Summary,
			&a.Detail, &a.IP, &a.UserAgent, &a.CreatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan audit log: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate audit log: %w", err)
	}
	return out, total, nil
}

// Actions 返回出现过的审计动作清单，供前端下拉使用。
//
// 从数据里取而不是在代码里维护一份常量表：动作名散落在各 handler 里
// （query.execute / change.rollback / grant.set_export…），
// 手工维护的清单一定会漏，而漏掉的项在页面上表现为
// 「这个动作的记录搜不到」。这里取的是事实，代码里有没有登记都算。
func (s *AuditStore) Actions(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT action FROM audit_log ORDER BY action`)
	if err != nil {
		return nil, fmt.Errorf("list audit actions: %w", err)
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, fmt.Errorf("scan audit action: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DatasourceNames 返回 id → 名称，用于把审计里的 datasource:14 翻译成
// 「数据源 #14（订单库）」。
//
// 为什么不在 List 的 SQL 里 JOIN datasource：审计记录的 object 是自由格式字符串
// （datasource:3 / user:7 / group:2 / notify:1 / system），JOIN 只能覆盖其中一类，
// 而 datasource 表里的行**可能已被删除**——这是审计最需要看的历史，
// JOIN 会让「数据源已删」的记录凭空消失。所以单独一次小查询做名称映射，
// 查不到的 id 由前端显示成「#14（已删除）」。
//
// 只取 id 与 name：审计页不需要 host/port 等连接信息，
// 多带一列就多一份扩散到前端的可能。
func (s *AuditStore) DatasourceNames(ctx context.Context) (map[int64]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name FROM datasource`)
	if err != nil {
		return nil, fmt.Errorf("list datasource names: %w", err)
	}
	defer rows.Close()

	out := map[int64]string{}
	for rows.Next() {
		var (
			id   int64
			name string
		)
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("scan datasource name: %w", err)
		}
		out[id] = name
	}
	return out, rows.Err()
}

// isDigits 判断是否全为十进制数字（用于区分 actor 的 id 与用户名）。
//
// LIKE 元字符的转义复用 user_store.go 里的 escapeLike（只此一份，
// 两处各写一遍迟早会有一处忘了转反斜杠）。
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// AuditNamer 为审计写入提供主体名快照（实现 audit.NameResolver）。
//
// 单独一个类型而不是把方法挂到 AuditStore 上：读写是两件事，
// 而且写侧只需要这两个查询——把它们和「列表 / 计数 / 动作清单」
// 混在同一个类型上，会让人误以为审计读取的权限口径也适用于写入。
//
// 失败的语义是「返回空串」而不是返回 error：名称只影响记录的可读性，
// 查不到（对象已被删除）恰恰是正常情况，不能因此让整条审计写不进去。
type AuditNamer struct {
	pool *pgxpool.Pool
}

func NewAuditNamer(pool *pgxpool.Pool) *AuditNamer {
	return &AuditNamer{pool: pool}
}

// DatasourceName 返回数据源名称，不存在时返回空串。
func (n *AuditNamer) DatasourceName(ctx context.Context, id int64) string {
	ctx, cancel := context.WithTimeout(ctx, auditNameTimeout)
	defer cancel()
	var name string
	err := n.pool.QueryRow(ctx, `SELECT name FROM datasource WHERE id = $1`, id).Scan(&name)
	if err != nil {
		return ""
	}
	return name
}

// Username 返回用户名，不存在时返回空串。
//
// **不排除已删除账号**：删除是逻辑删除（status='deleted'、用户名改成
// "原名#deleted#id"），而审计要回答的是「当时是谁」。这里返回库里当前的名字，
// 已删除的用户会带上 #deleted# 后缀——那正是它现在的真实身份，
// 比显示成空、让记录看起来「系统做的」要准确。
func (n *AuditNamer) Username(ctx context.Context, id int64) string {
	ctx, cancel := context.WithTimeout(ctx, auditNameTimeout)
	defer cancel()
	var name string
	err := n.pool.QueryRow(ctx, `SELECT username FROM app_user WHERE id = $1`, id).Scan(&name)
	if err != nil {
		return ""
	}
	return name
}

// auditNameTimeout 是单次名称查询的上限。审计写入发生在业务已生效之后，
// 任何额外等待都直接变成用户等待，所以给一个很短的预算。
const auditNameTimeout = 2 * time.Second
